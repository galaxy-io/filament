package zerobus

import (
	"context"
	"fmt"

	"github.com/apache/arrow-go/v18/arrow"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
)

// EnsureSchema builds the Arrow schema for a resource and opens its Zerobus
// stream. Zerobus validates the Arrow schema strictly against the destination
// Delta table, so the table must already exist (or be created here, with its
// schema and grants, when create_table is enabled) with a matching column
// layout before the stream opens. Zerobus binds the table name into the
// stream's authorization at creation time.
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
	arrowSchema := conformSchema(arrowbatch.Schema(schema))
	s.arrowMu.Lock()
	defer s.arrowMu.Unlock()
	s.schemas[resource] = arrowSchema
	if s.persistent != nil {
		// EnsureSchema runs before ResumeEvidence, so whether this write is
		// continuous is not known yet. Either stream opens on the resource's
		// first Apply: persistent once ResumeEvidence says whether to resume
		// one, Arrow Flight otherwise.
		enc, err := newRowEncoder(arrowbatch.Schema(schema))
		if err != nil {
			return fmt.Errorf("databrickszerobus sink: %s: %w", table, err)
		}
		s.persistent.mu.Lock()
		s.persistent.encoders[resource] = enc
		s.persistent.mu.Unlock()
		return nil
	}
	return s.openArrowStream(ctx, resource)
}

// openArrowStream opens the Arrow Flight stream of a resource whose schema
// was ensured. The caller holds arrowMu.
func (s *Sink) openArrowStream(ctx context.Context, resource string) error {
	table := s.qualify(resource)
	ipc, err := schemaIPC(s.schemas[resource])
	if err != nil {
		return fmt.Errorf("databrickszerobus sink: schema ipc for %q: %w", resource, err)
	}
	stream, err := s.client.OpenStream(ctx, table, ipc)
	if err != nil {
		return s.withSetupErrors(fmt.Errorf("databrickszerobus sink: open stream for %s: %w", table, err))
	}
	s.streams[resource] = stream
	return nil
}

// arrowStream returns a resource's Arrow Flight stream and conformed schema.
// With exactly_once delivery in a bounded run the stream opens on the first
// Apply. Lookup, opening and registration hold arrowMu together, so
// concurrent first batches of a resource share one stream.
func (s *Sink) arrowStream(ctx context.Context, resource string) (ingestStream, *arrow.Schema, error) {
	s.arrowMu.Lock()
	defer s.arrowMu.Unlock()
	schema, ensured := s.schemas[resource]
	if stream, ok := s.streams[resource]; ok {
		return stream, schema, nil
	}
	if !ensured || s.persistent == nil {
		return nil, nil, fmt.Errorf("databrickszerobus sink: no schema ensured for resource %q", resource)
	}
	if err := s.openArrowStream(ctx, resource); err != nil {
		return nil, nil, err
	}
	return s.streams[resource], schema, nil
}

// qualify renders the fully qualified Unity Catalog table name for a resource.
func (s *Sink) qualify(resource string) string {
	return s.catalog + "." + s.schema + "." + resource
}
