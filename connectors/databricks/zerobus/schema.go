package zerobus

import (
	"context"
	"errors"
	"fmt"

	"github.com/apache/arrow-go/v18/arrow"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/connectors/databricks/internal/protorow"
)

// EnsureSchema builds the Arrow schema for a resource and opens its Zerobus
// stream. Zerobus validates the Arrow schema strictly against the destination
// Delta table, so the table must already exist (or be created here, with its
// schema and grants, when create_table is enabled) with a matching column
// layout before the stream opens. Zerobus binds the table name into the
// stream's authorization at creation time.
//
// With exactly_once delivery the Arrow stream opens as well, because its open
// is the only check of the schema against the table: Zerobus rounds a decimal
// record value with more scale than its column instead of refusing it.
func (s *Sink) EnsureSchema(ctx context.Context, resource string, schema filament.RecordSchema) error {
	if s.client == nil {
		return fmt.Errorf("databrickszerobus sink: ensure schema before open")
	}
	table := s.qualify(resource)
	if s.create {
		if err := s.createTable(ctx, resource, schema); err != nil {
			return err
		}
	}
	arrowSchema := arrowbatch.Schema(schema)
	var enc encoders
	if s.persistent != nil {
		var err error
		if enc.proto, err = protorow.New(arrowSchema); errors.Is(err, protorow.ErrColumnName) {
			enc.noProto = err
		} else if err != nil {
			return fmt.Errorf("databrickszerobus sink: %s: %w", table, err)
		}
		if enc.json, err = newRowEncoder(arrowSchema); err != nil {
			return fmt.Errorf("databrickszerobus sink: %s: %w", table, err)
		}
	}
	if err := s.openArrowStream(ctx, resource, conformSchema(arrowSchema)); err != nil {
		return err
	}
	if s.persistent != nil {
		s.persistent.mu.Lock()
		s.persistent.encoders[resource] = enc
		s.persistent.mu.Unlock()
	}
	return nil
}

// openArrowStream records a resource's conformed schema and opens its Arrow
// Flight stream. Once a continuous run moved the write to persistent streams,
// the stream closes again right away, as it only checked the schema.
func (s *Sink) openArrowStream(ctx context.Context, resource string, schema *arrow.Schema) error {
	table := s.qualify(resource)
	ipc, err := schemaIPC(schema)
	if err != nil {
		return fmt.Errorf("databrickszerobus sink: schema ipc for %q: %w", resource, err)
	}
	s.arrowMu.Lock()
	defer s.arrowMu.Unlock()
	s.schemas[resource] = schema
	stream, err := s.client.OpenStream(ctx, table, ipc)
	if err != nil {
		return s.withSetupErrors(fmt.Errorf("databrickszerobus sink: open stream for %s: %w", table, err))
	}
	if s.exactlyOnce() != nil {
		_ = stream.Close()
		return nil
	}
	s.streams[resource] = stream
	return nil
}

// closeArrowStreams closes the Arrow streams EnsureSchema opened, once the
// write moves to persistent streams.
func (s *Sink) closeArrowStreams() {
	s.arrowMu.Lock()
	defer s.arrowMu.Unlock()
	for resource, stream := range s.streams {
		_ = stream.Close()
		delete(s.streams, resource)
	}
}

// arrowStream returns a resource's Arrow Flight stream and conformed schema.
func (s *Sink) arrowStream(resource string) (ingestStream, *arrow.Schema, error) {
	s.arrowMu.Lock()
	defer s.arrowMu.Unlock()
	stream, ok := s.streams[resource]
	if !ok {
		return nil, nil, fmt.Errorf("databrickszerobus sink: no schema ensured for resource %q", resource)
	}
	return stream, s.schemas[resource], nil
}

// qualify renders the fully qualified Unity Catalog table name for a resource.
func (s *Sink) qualify(resource string) string {
	return s.catalog + "." + s.schema + "." + resource
}
