package firestore

import (
	"context"
	"errors"
	"fmt"

	"cloud.google.com/go/firestore"
	"google.golang.org/api/iterator"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/checkpoint"
)

// pageSize is how many documents one query returns. Each page is a separate
// query, so a long read never holds one stream open for the whole collection.
const pageSize = 500

// Discover lists the database's top-level collections. Row counts are not
// estimated, because a count query is billed as document reads.
func (s *Source) Discover(ctx context.Context, _ filament.DiscoverOpts) (filament.DiscoverResult, error) {
	names, err := s.collections(ctx)
	if err != nil {
		return filament.DiscoverResult{}, err
	}
	resources := make([]filament.Resource, 0, len(names))
	for _, name := range names {
		sc := schema(name)
		resources = append(resources, filament.Resource{
			Name:       name,
			Selectable: true,
			PrimaryKey: sc.PrimaryKey,
			Schema:     &sc,
		})
	}
	return filament.DiscoverResult{Resources: resources}, nil
}

// Extract reads every document of each requested collection from the start.
// With no resources named it reads every top-level collection.
func (s *Source) Extract(ctx context.Context, sink arrowbatch.Inlet, opts filament.ExtractOpts) error {
	return s.ExtractFrom(ctx, sink, opts, nil)
}

// ExtractFrom reads each requested collection from its plan. An incremental
// plan reads forward from its watermark. Any other plan continues after the
// document ID it records, and a resource with no plan is read from the start.
func (s *Source) ExtractFrom(ctx context.Context, sink arrowbatch.Inlet, opts filament.ExtractOpts, plans map[string]filament.Checkpoint) error {
	if s.client == nil {
		return errors.New("firestore source: Extract called before Configure")
	}
	resources := opts.Resources
	if len(resources) == 0 {
		var err error
		if resources, err = s.collections(ctx); err != nil {
			return err
		}
	}
	remaining := opts.Limit
	for _, resource := range resources {
		n, err := s.readPlanned(ctx, sink, resource, plans[resource], remaining)
		if err != nil {
			return err
		}
		if opts.Limit > 0 {
			if remaining -= n; remaining <= 0 {
				return nil
			}
		}
	}
	return nil
}

func (s *Source) readPlanned(ctx context.Context, sink arrowbatch.Inlet, resource string, plan filament.Checkpoint, limit int) (int, error) {
	if ks, ok := checkpoint.ParseKeyset(plan); ok && ks.Mode == checkpoint.ModeIncremental {
		return s.readIncremental(ctx, sink, resource, ks, limit)
	}
	after, err := resumeAfter(plan)
	if err != nil {
		return 0, fmt.Errorf("firestore source: collection %q: %w", resource, err)
	}
	return s.readCollection(ctx, sink, resource, after, limit)
}

// readCollection writes up to limit documents (0 for all) after the document
// ID after (empty for the start) and returns how many it wrote. Pages are
// ordered by document ID, which within one collection is the same order as the
// document path.
func (s *Source) readCollection(ctx context.Context, sink arrowbatch.Inlet, resource, after string, limit int) (int, error) {
	w, err := sink.Builder(resource, 0, schema(resource))
	if err != nil {
		return 0, err
	}
	base := s.client.Collection(resource).OrderBy(firestore.DocumentID, firestore.Asc)
	var (
		last    *firestore.DocumentSnapshot
		written int
	)
	for {
		size := pageSize
		if limit > 0 && limit-written < size {
			size = limit - written
		}
		q := base.Limit(size)
		switch {
		case last != nil:
			q = q.StartAfter(last)
		case after != "":
			q = q.StartAfter(after)
		}
		docs, err := q.Documents(ctx).GetAll()
		if err != nil {
			return written, fmt.Errorf("firestore source: read collection %q: %w", resource, err)
		}
		for _, doc := range docs {
			if err := ctx.Err(); err != nil {
				return written, err
			}
			if err := writeDocument(w, doc, doc.Data(), []string{doc.Ref.ID}); err != nil {
				return written, fmt.Errorf("firestore source: collection %q: %w", resource, err)
			}
			written++
		}
		if len(docs) < size || (limit > 0 && written >= limit) {
			return written, nil
		}
		last = docs[len(docs)-1]
	}
}

// collections returns the IDs of the top-level collections.
func (s *Source) collections(ctx context.Context) ([]string, error) {
	if s.client == nil {
		return nil, errors.New("firestore source: not configured")
	}
	var names []string
	it := s.client.Collections(ctx)
	for {
		ref, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return names, nil
		}
		if err != nil {
			return nil, fmt.Errorf("firestore source: list collections: %w", err)
		}
		names = append(names, ref.ID)
	}
}
