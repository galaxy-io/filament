package sink

import (
	"context"
	"errors"
)

// Begin starts a finite write boundary.
func (s *Sink) Begin(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.lifecycle.MarkBegun()
}

// Commit confirms all published messages in the current write boundary.
func (s *Sink) Commit(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.lifecycle.CheckApply(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return s.fail(err)
	}
	return s.lifecycle.MarkCommitted()
}

// Abort ends the write boundary. Previously acknowledged SQS batches remain in the queue.
func (s *Sink) Abort(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.lifecycle.CheckAbort(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.lifecycle.MarkAborted()
}

// Close ends the sink session and reports any uncertain partial publication.
func (s *Sink) Close(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.lifecycle.Opened() {
		return nil
	}
	if closed, err := s.lifecycle.Closed(); closed {
		return err
	}
	var err error
	if s.uncertain != nil {
		err = errors.Join(errors.New("sqs sink: destination quiescence is unproven"), s.uncertain)
	}
	err = errors.Join(err, ctx.Err())
	s.lifecycle.MarkClosed(err)
	return err
}
