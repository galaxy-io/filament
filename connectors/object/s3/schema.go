package s3

import (
	"context"
	"fmt"
	"sync"

	"github.com/apache/arrow-go/v18/arrow"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/connectors/internal/encoder"
	object "github.com/galaxy-io/filament/connectors/object/internal"
	"github.com/galaxy-io/filament/rowmodel"
)

// resourceEncoder serializes the stateful byte stream for one resource. The
// stream is written to numbered objects; file is the object currently open and
// fileBytes the encoded bytes already appended to it. hasRows is per object.
type resourceEncoder struct {
	mu        sync.Mutex
	schema    *arrow.Schema
	encoder   encoder.Encoder
	hasRows   bool
	file      int
	fileBytes int64
}

// EnsureSchema prepares a resource encoder with the declared schema before
// extraction, so a batch whose schema differs is rejected. A resource that
// receives no rows still produces no object and no manifest entry.
func (s *Sink) EnsureSchema(_ context.Context, resource string, schema rowmodel.Schema) error {
	if resource == "" {
		return fmt.Errorf("s3 sink: resource is required")
	}
	_, err := s.encoderFor(resource, arrowbatch.Schema(schema))
	return err
}

func (s *Sink) encoderFor(resource string, schema *arrow.Schema) (*resourceEncoder, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != stateOpen && s.state != stateCommitting {
		return nil, fmt.Errorf("s3 sink: encoder requires an open run")
	}
	if s.isolation.Aborted(resource) {
		return nil, fmt.Errorf("s3 sink: encode %s: %w", resource, object.ErrResourceAborted)
	}
	if enc := s.enc[resource]; enc != nil {
		if !schema.Equal(enc.schema) {
			return nil, object.ResourceScoped(fmt.Errorf("s3 sink: schema changed for resource %q", resource))
		}
		return enc, nil
	}
	stream, err := object.NewEncoder(s.format, s.compression, schema)
	if err != nil {
		return nil, fmt.Errorf("s3 sink: create %s/%s encoder for %s: %w", s.format, s.compression, resource, object.ResourceScoped(err))
	}
	enc := &resourceEncoder{schema: schema, encoder: stream}
	s.enc[resource] = enc
	return enc, nil
}
