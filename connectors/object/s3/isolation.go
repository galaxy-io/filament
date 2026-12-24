package s3

import (
	"context"
	"errors"
	"fmt"

	"github.com/galaxy-io/filament"
	object "github.com/galaxy-io/filament/connectors/object/internal"
	"github.com/galaxy-io/filament/internal/sinkstate"
)

var _ filament.ResourceIsolatingSink = (*Sink)(nil)

// IsolatesResources reports whether this session contains a failed resource.
// Every resource streams to its own multipart upload and nothing is visible
// before Commit, so any session opened with isolation can drop one resource.
func (s *Sink) IsolatesResources() bool { return s.currentIsolation().Enabled() }

// AbortResource discards one resource before Commit. It drops the resource's
// encoder and buffered bytes and aborts its multipart upload. The object was
// never completed, so nothing visible is deleted. An abort that S3 rejects or
// that cannot finish within ctx returns an error, because the upload may
// remain.
func (s *Sink) AbortResource(ctx context.Context, resource string) error {
	s.mu.Lock()
	isolation, session := s.isolation, s.session
	if !isolation.Enabled() || s.state != stateOpen || session == nil {
		s.mu.Unlock()
		return sinkstate.ErrState
	}
	isolation.MarkAborted(resource)
	delete(s.enc, resource)
	delete(s.commitBytes, resource)
	s.mu.Unlock()
	if err := session.AbortResource(ctx, resource); err != nil {
		return fmt.Errorf("s3 sink: abort %s: %w", resource, err)
	}
	return nil
}

func (s *Sink) currentIsolation() *object.Isolation {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.isolation
}

// objectScopedCodes are S3 error codes that describe one object or one
// multipart upload. Access, credential, bucket, throttling and server errors
// can reach every resource and stay session-wide.
var objectScopedCodes = map[string]bool{
	"KeyTooLongError": true,
	"EntityTooLarge":  true,
	"NoSuchUpload":    true,
}

// resourceScoped reports whether a failed Apply concerns only its resource:
// the batch's policy, schema or encoding, its key, the part limit of its
// upload, or an S3 error code confined to its object.
func resourceScoped(err error) bool {
	if object.IsResourceScoped(err) {
		return true
	}
	var coded interface{ ErrorCode() string }
	return errors.As(err, &coded) && objectScopedCodes[coded.ErrorCode()]
}

// publishable returns the uploads Commit completes, excluding aborted ones.
func (s *multipartSession) publishable() []*objectWriter {
	all := s.snapshot()
	// AbortResource fences the whole resource before waiting for any file's
	// append lock. That fence survives a cleanup timeout.
	s.mu.Lock()
	defer s.mu.Unlock()
	out := all[:0]
	for _, upload := range all {
		if !s.aborted[upload.resource] {
			out = append(out, upload)
		}
	}
	return out
}

// AbortResource discards every object for the resource, including rolled files.
func (s *multipartSession) AbortResource(ctx context.Context, resource string) error {
	s.mu.Lock()
	s.aborted[resource] = true
	s.mu.Unlock()
	var failures []error
	for _, upload := range s.snapshot() {
		if upload.resource == resource {
			if err := s.abortUpload(ctx, upload); err != nil {
				failures = append(failures, err)
			}
		}
	}
	return errors.Join(failures...)
}

func (s *multipartSession) abortUpload(ctx context.Context, upload *objectWriter) error {
	if err := upload.lockAppend(ctx); err != nil {
		return err
	}
	defer upload.unlockAppend()
	upload.mu.Lock()
	upload.aborted = true
	upload.closed = true
	upload.mu.Unlock()

	waited := make(chan struct{})
	go func() {
		upload.inflight.Wait()
		close(waited)
	}()
	select {
	case <-waited:
	case <-ctx.Done():
		return fmt.Errorf("wait for in-flight parts: %w", ctx.Err())
	}

	upload.mu.Lock()
	uploadID, completed, discarded := upload.uploadID, upload.completed, upload.discarded
	upload.buffer.Release()
	upload.buffer = nil
	upload.mu.Unlock()
	if completed {
		return fmt.Errorf("object %s was already completed", upload.key)
	}
	if uploadID == "" || discarded {
		return nil
	}
	opCtx, done := s.operationContext(ctx)
	defer done()
	if err := s.withSlot(opCtx, func(ctx context.Context) error {
		return s.discardMultipart(ctx, upload.key, uploadID)
	}); err != nil {
		return fmt.Errorf("abort multipart upload %s: %w", upload.key, err)
	}
	upload.mu.Lock()
	upload.discarded = true
	upload.mu.Unlock()
	return nil
}

// DrainResourceWrites finishes encoding and waits for asynchronous parts.
// No object is completed until the runner has discarded failed resources.
func (s *Sink) DrainResourceWrites(ctx context.Context) (map[string]error, error) {
	s.mu.Lock()
	if s.state != stateOpen || s.drained || !s.isolation.Enabled() {
		s.mu.Unlock()
		return nil, sinkstate.ErrState
	}
	s.drained = true
	session, iso := s.session, s.isolation
	s.mu.Unlock()
	stop := context.AfterFunc(ctx, session.Cancel)
	defer stop()
	s.applyWG.Wait()
	if err := iso.Failure(); err != nil {
		return nil, err
	}
	failed := iso.ResourceFailures()
	if failed == nil {
		failed = make(map[string]error)
	}
	if err := s.finalizeEncoders(ctx, session, failed); err != nil {
		return nil, err
	}
	uploads := session.publishable()
	// Dispatch pending tails before waiting for the workers. Objects without
	// an upload ID stay on the single PutObject path until publication.
	for _, u := range uploads {
		u.mu.Lock()
		pending := u.uploadID != "" && u.buffer != nil && u.buffer.Len() > 0
		u.mu.Unlock()
		if !pending || failed[u.resource] != nil {
			continue
		}
		if err := session.Seal(ctx, u.key); err != nil {
			if !resourceScoped(err) {
				return nil, fmt.Errorf("s3 sink: seal %s: %w", u.resource, err)
			}
			failed[u.resource] = err
		}
	}
	for _, u := range uploads {
		u.inflight.Wait()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		u.mu.Lock()
		err := u.err
		u.mu.Unlock()
		if err == nil {
			continue
		}
		if !resourceScoped(err) {
			return nil, fmt.Errorf("s3 sink: upload %s: %w", u.resource, err)
		}
		failed[u.resource] = err
	}
	for name, err := range failed {
		_ = iso.Settle(name, err, resourceScoped)
	}
	return failed, ctx.Err()
}
