package s3

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"

	object "github.com/galaxy-io/filament/connectors/object/internal"
)

// Complete finishes every object and returns immutable manifest input, one
// result per object.
func (s *multipartSession) Complete(ctx context.Context) ([]object.ResourceResult, error) {
	resources := s.publishable()
	if err := s.completeResources(ctx, resources); err != nil {
		return nil, err
	}
	results := make([]object.ResourceResult, len(resources))
	for i, upload := range resources {
		results[i] = upload.result()
	}
	return results, nil
}

func (s *multipartSession) completeResources(ctx context.Context, resources []*objectWriter) error {
	if len(resources) == 0 {
		return nil
	}
	type job struct {
		index  int
		upload *objectWriter
	}
	jobs := make(chan job)
	errs := make([]error, len(resources))
	completeCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wg sync.WaitGroup
	for range min(s.workers, len(resources)) {
		wg.Go(func() {
			for job := range jobs {
				if err := s.completeResource(completeCtx, job.upload); err != nil {
					errs[job.index] = fmt.Errorf("s3 sink: commit %s: %w", job.upload.resource, err)
					cancel()
					s.Cancel()
				}
			}
		})
	}

sendLoop:
	for i, upload := range resources {
		select {
		case jobs <- job{index: i, upload: upload}:
		case <-completeCtx.Done():
			break sendLoop
		}
	}
	close(jobs)
	wg.Wait()
	for _, err := range errs {
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
	}
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return completeCtx.Err()
}

func (s *multipartSession) completeResource(ctx context.Context, upload *objectWriter) error {
	upload.inflight.Wait()
	upload.mu.Lock()
	defer upload.mu.Unlock()
	upload.closed = true
	if upload.err != nil {
		return upload.err
	}
	if upload.uploadID == "" {
		var body io.ReadSeeker = bytes.NewReader(nil)
		var size int64
		if upload.buffer != nil {
			body = upload.buffer
			size = int64(upload.buffer.Len())
		}
		if err := s.PutObject(ctx, upload.key, s.metadata, body, size, upload.crc32c); err != nil {
			return err
		}
		upload.completed = true
		upload.buffer.Release()
		upload.buffer = nil
		return nil
	}
	if upload.buffer != nil && upload.buffer.Len() > 0 {
		number, err := upload.nextPartNumber()
		if err != nil {
			return err
		}
		token, crc, err := s.uploadPart(ctx, upload.key, upload.uploadID, number, upload.buffer)
		if err != nil {
			return fmt.Errorf("upload tail part %d: %w", number, err)
		}
		upload.parts = append(upload.parts, completedPart{number: number, token: token, crc32c: crc})
	}
	sort.Slice(upload.parts, func(i, j int) bool { return upload.parts[i].number < upload.parts[j].number })
	// The object checksum is the one the manifest publishes, accumulated from
	// the encoder's per-batch checksums, so the store's check ties the manifest
	// to the bytes it actually stored.
	if err := s.completeMultipart(ctx, upload.key, upload.uploadID, upload.parts, upload.crc32c); err != nil {
		return err
	}
	upload.completed = true
	upload.buffer.Release()
	upload.buffer = nil
	return nil
}

func (u *objectWriter) result() object.ResourceResult {
	u.mu.Lock()
	defer u.mu.Unlock()
	return object.ResourceResult{Resource: u.resource, Key: u.key, Rows: u.rows, Bytes: u.bytes, CRC32C: u.crc32c}
}

func (s *multipartSession) uploadPart(ctx context.Context, key, uploadID string, number int32, body *partBuffer) (string, uint32, error) {
	opCtx, done := s.operationContext(ctx)
	defer done()
	var token string
	size, crc := int64(body.Len()), body.CRC32C()
	err := s.withSlot(opCtx, func(ctx context.Context) error {
		var err error
		token, err = s.store.UploadPart(ctx, s.bucket, key, uploadID, number, body, size, crc)
		return err
	})
	return token, crc, err
}

func (s *multipartSession) completeMultipart(ctx context.Context, key, uploadID string, parts []completedPart, crc32c uint32) error {
	opCtx, done := s.operationContext(ctx)
	defer done()
	return s.withSlot(opCtx, func(ctx context.Context) error {
		return s.store.CompleteMultipart(ctx, s.bucket, key, uploadID, parts, crc32c)
	})
}

// PutObject shares the session-wide request limit with multipart operations.
func (s *multipartSession) PutObject(ctx context.Context, key string, metadata objectMetadata, body io.ReadSeeker, size int64, crc32c uint32) error {
	opCtx, done := s.operationContext(ctx)
	defer done()
	return s.withSlot(opCtx, func(ctx context.Context) error {
		return s.store.PutObject(ctx, s.bucket, key, metadata, body, size, crc32c)
	})
}

func (s *multipartSession) snapshot() []*objectWriter {
	s.mu.Lock()
	resources := make([]*objectWriter, 0, len(s.objects))
	for _, upload := range s.objects {
		resources = append(resources, upload)
	}
	s.mu.Unlock()
	sort.Slice(resources, func(i, j int) bool { return resources[i].key < resources[j].key })
	return resources
}

// Cancel stops session-owned asynchronous work without touching remote state.
func (s *multipartSession) Cancel() { s.cancel() }

// Abort cancels local work and abandons every incomplete multipart upload.
func (s *multipartSession) Abort(ctx context.Context) error {
	s.Cancel()
	resources := s.snapshot()
	var errs []error
	for _, upload := range resources {
		upload.inflight.Wait()
		upload.mu.Lock()
		upload.closed = true
		uploadID, completed, discarded := upload.uploadID, upload.completed, upload.discarded
		upload.buffer.Release()
		upload.buffer = nil
		upload.mu.Unlock()
		if uploadID == "" || completed || discarded {
			continue
		}
		if err := s.withSlot(ctx, func(ctx context.Context) error {
			return s.discardMultipart(ctx, upload.key, uploadID)
		}); err != nil {
			errs = append(errs, fmt.Errorf("s3 sink: abort %s: %w", upload.key, err))
		}
	}
	return errors.Join(errs...)
}

func (s *multipartSession) discardMultipart(ctx context.Context, key, id string) error {
	err := s.store.AbortMultipart(ctx, s.bucket, key, id)
	var coded interface{ ErrorCode() string }
	if errors.As(err, &coded) && coded.ErrorCode() == "NoSuchUpload" {
		return nil
	}
	return err
}
