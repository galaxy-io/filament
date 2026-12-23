// Package s3 implements a resource-partitioned object sink for Amazon S3 and
// compatible object stores.
//
// Resource objects land at <prefix>/<resource>/<partition>/<run>.<NNNN>.<ext>
// so one table per resource can point at <prefix>/<resource>/. A resource
// rolls into the next numbered object once the current one reaches
// max_file_size_mib. The partition directories are templated; the resource
// root, filename, and manifest are not. Apply streams full multipart parts and
// Commit completes every object, then publishes
// <prefix>/_runs/<run>/_SUCCESS.json last.
package s3

import (
	"bytes"
	"context"
	"fmt"
	"hash/crc32"
	"sync"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/connectors/internal/encoder"
	object "github.com/galaxy-io/filament/connectors/object/internal"
	"github.com/galaxy-io/filament/internal/sinkstate"
)

type sinkState uint8

const (
	stateNew sinkState = iota
	stateOpen
	stateCommitting
	stateCommitted
	stateAborted
)

// Sink adapts Filament batches and lifecycle calls to one multipart session.
type Sink struct {
	sinkstate.SingleWrite
	mu          sync.Mutex
	state       sinkState
	bucket      string
	layout      object.Layout
	session     *multipartSession
	applyWG     sync.WaitGroup
	drained     bool
	format      encoder.FileFormat
	compression encoder.Compression
	maxFileSize int64
	enc         map[string]*resourceEncoder
	commitBytes map[string]int64 // bytes appended outside receipts; see CommitBytes
	isolation   *object.Isolation
}

var _ filament.CommitBytesReporter = (*Sink)(nil)

// New returns an unconfigured sink.
func New() *Sink { return &Sink{state: stateNew, enc: make(map[string]*resourceEncoder)} }

var (
	_ filament.Sink              = (*Sink)(nil)
	_ filament.LiveValidatable   = (*Sink)(nil)
	_ filament.ConfigValidatable = (*Sink)(nil)
)

// Name identifies this sink implementation.
func (s *Sink) Name() string { return "s3" }

// Validate performs pure connector-specific validation and no network I/O.
func (s *Sink) Validate(cfg filament.Config) error {
	_, err := parseConfig(cfg)
	return err
}

// TestConnection performs a read-only bucket access check.
func (s *Sink) TestConnection(ctx context.Context, cfg filament.Config) error {
	parsed, err := parseConfig(cfg)
	if err != nil {
		return err
	}
	store, err := newAWSStore(ctx, parsed)
	if err != nil {
		return err
	}
	if err := store.HeadBucket(ctx, parsed.bucket); err != nil {
		return fmt.Errorf("s3 sink: access bucket %q: %w", parsed.bucket, err)
	}
	return nil
}

// Open creates the S3 transport and starts a fresh multipart session.
func (s *Sink) Open(ctx context.Context, run filament.RunSpec) error {
	cfg, err := parseConfig(filament.NewConfig(run.Sink.Config))
	if err != nil {
		return err
	}
	store, err := newAWSStore(ctx, cfg)
	if err != nil {
		return err
	}
	if err := s.open(ctx, run, cfg, store); err != nil {
		return err
	}
	sweepOnOpen(ctx, store, cfg, string(run.Run))
	return nil
}

func (s *Sink) open(ctx context.Context, run filament.RunSpec, cfg sinkConfig, store multipartStore) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == stateOpen || s.state == stateCommitting {
		return fmt.Errorf("s3 sink: a run is already open")
	}
	if s.session != nil {
		s.session.Cancel()
	}

	s.state = stateOpen
	s.bucket = cfg.bucket
	options := encoder.Options{FileFormat: cfg.fileFormat, Compression: cfg.compression}
	s.layout = object.NewLayout(cfg.prefix, cfg.partition, options.Extension(), run)
	s.format = cfg.fileFormat
	s.compression = cfg.compression
	s.maxFileSize = cfg.maxFileSize
	s.session = newMultipartSession(ctx, store, cfg.bucket, cfg.partSize, cfg.uploadWorkers, objectMetadata{
		contentType: cfg.fileFormat.ContentType(), contentEncoding: cfg.compression.ContentEncoding(),
	})
	s.applyWG = sync.WaitGroup{}
	s.drained = false
	s.enc = make(map[string]*resourceEncoder)
	s.commitBytes = nil
	s.isolation = object.NewIsolation(run.Options.IsolateResourceFailures)
	return nil
}

// Commit completes every resource object and publishes _SUCCESS.json last.
// Resources aborted by AbortResource are neither completed nor listed, so the
// manifest names exactly the objects this run published.
func (s *Sink) Commit(ctx context.Context) error {
	session, bucket, layout, err := s.beginCommit()
	if err != nil {
		return err
	}
	if err := s.currentIsolation().Failure(); err != nil {
		session.Cancel()
		return fmt.Errorf("s3 sink: commit after failed write: %w", err)
	}
	stop := context.AfterFunc(ctx, session.Cancel)
	defer stop()

	for name, cause := range s.isolation.ResourceFailures() {
		if !s.isolation.Aborted(name) {
			return fmt.Errorf("s3 sink: %s failed without abort: %w", name, cause)
		}
	}
	if !s.drained {
		if err := s.finalizeEncoders(ctx, session, nil); err != nil {
			return err
		}
	}
	results, err := session.Complete(ctx)
	if err != nil {
		return err
	}
	body, err := object.EncodeManifest(layout.Run(), "s3", bucket, results)
	if err != nil {
		return fmt.Errorf("s3 sink: encode success manifest: %w", err)
	}
	manifestCRC := crc32.Checksum(body, crc32cTable)
	if err := session.PutObject(ctx, layout.Success(), objectMetadata{contentType: object.ManifestContentType}, bytes.NewReader(body), int64(len(body)), manifestCRC); err != nil {
		return fmt.Errorf("s3 sink: publish success marker: %w", err)
	}

	s.mu.Lock()
	s.state = stateCommitted
	s.mu.Unlock()
	session.Cancel()
	return nil
}

// Abort cancels in-flight requests and abandons every incomplete multipart upload.
func (s *Sink) Abort(ctx context.Context) error {
	s.mu.Lock()
	if s.state == stateAborted || s.state == stateCommitted {
		s.mu.Unlock()
		return nil
	}
	s.state = stateAborted
	session := s.session
	s.mu.Unlock()
	if session == nil {
		return nil
	}
	session.Cancel()
	s.applyWG.Wait()
	return session.Abort(ctx)
}

// Begin checks that the object publication is ready. Repeated publications
// require distinct object and manifest names before continuous can be advertised.
func (s *Sink) Begin(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != stateOpen {
		return fmt.Errorf("object sink: no open write boundary")
	}
	return s.SingleWrite.Begin(ctx)
}

// Close releases local session resources without reverting durable writes.
func (s *Sink) Close(ctx context.Context) error { return s.Abort(ctx) }
