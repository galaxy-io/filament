package gcs

import (
	"context"
	"fmt"

	"github.com/galaxy-io/filament"
	object "github.com/galaxy-io/filament/connectors/object/internal"
	"github.com/galaxy-io/filament/internal/sinkstate"
)

var _ filament.ResourceIsolatingSink = (*Sink)(nil)

// IsolatesResources reports whether this session contains a failed resource.
// Every resource streams to its own resumable upload, finalized only at
// Commit, so any session opened with isolation can drop one resource.
//
// Only local failures are resource-scoped: the batch's policy, schema or
// encoding and its key. A failed resumable write cancels the whole upload
// session, and GCS status codes do not separate one object from the bucket
// or the credentials, so every remote error still fails the run.
func (s *Sink) IsolatesResources() bool { return s.currentIsolation().Enabled() }

// AbortResource discards one resource before Commit. It drops the resource's
// encoder and cancels its resumable upload without finalizing it, so the
// object never becomes visible. It returns an error when the upload does not
// stop within ctx, or when the object was somehow already finalized.
func (s *Sink) AbortResource(ctx context.Context, resource string) error {
	s.mu.Lock()
	isolation, session := s.isolation, s.session
	if !isolation.Enabled() || s.state != stateOpen || session == nil {
		s.mu.Unlock()
		return sinkstate.ErrState
	}
	isolation.MarkAborted(resource)
	delete(s.enc, resource)
	s.mu.Unlock()
	if err := session.AbortResource(ctx, resource); err != nil {
		return fmt.Errorf("gcs sink: abort %s: %w", resource, err)
	}
	return nil
}

func (s *Sink) currentIsolation() *object.Isolation {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.isolation
}

func (w *objectWriter) isAborted() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.aborted
}

// publishable returns the writers Commit finalizes, excluding aborted ones.
func (s *uploadSession) publishable() []*objectWriter {
	all := s.snapshot()
	out := all[:0]
	for _, writer := range all {
		if !writer.isAborted() {
			out = append(out, writer)
		}
	}
	return out
}

// AbortResource stops one resource's upload goroutine without closing its
// writer, which is what keeps a GCS object unpublished.
func (s *uploadSession) AbortResource(ctx context.Context, resource string) error {
	s.mu.Lock()
	s.aborted[resource] = true
	writer := s.resources[resource]
	s.mu.Unlock()
	if writer == nil {
		return nil
	}
	// Append may be waiting on the uploader while holding appendMu. Only
	// closeInput closes requests. Abort signals its own channel instead.
	writer.finish.Do(func() {
		writer.mu.Lock()
		writer.closed = true
		writer.aborted = true
		writer.mu.Unlock()
		close(writer.abort)
	})

	if !writer.isAborted() {
		// Complete already closed the input; the object may be finalized.
		return fmt.Errorf("object %s is already being finalized", writer.key)
	}
	writer.writer.Abort(object.ErrResourceAborted)
	select {
	case <-writer.done:
	case <-ctx.Done():
		return fmt.Errorf("wait for upload to stop: %w", ctx.Err())
	}
	writer.mu.Lock()
	completed := writer.completed
	writer.mu.Unlock()
	if completed {
		return fmt.Errorf("object %s was already finalized", writer.key)
	}
	return nil
}
