package pagination

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"

	"github.com/galaxy-io/filament/connectors/http/errs"
	"github.com/galaxy-io/filament/connectors/http/internal/paths"
	"github.com/galaxy-io/filament/connectors/http/manifest"
)

// offsetPaginator follows a server-provided next offset when configured.
// Otherwise it advances by page size until a short page or an explicit
// has-more signal indicates the end.
//
// Single-threaded per resource extraction: lastOffset tracks the offset most
// recently injected by Apply so that Next can advance it.
type offsetPaginator struct {
	start          int
	offsetParam    string
	limitParam     string
	pageSize       int
	injectInto     string
	lastOffset     int
	lastPagePath   string
	hasMorePath    string
	nextOffsetPath string
	verifyBoundary bool
}

func newOffset(spec manifest.PaginationSpec) (*offsetPaginator, error) {
	if spec.OffsetParam == "" {
		return nil, fmt.Errorf("offset pagination: offset_param is required")
	}
	if spec.PageSize <= 0 {
		return nil, fmt.Errorf("offset pagination: page_size > 0 is required")
	}
	return &offsetPaginator{
		start:          spec.Start,
		offsetParam:    spec.OffsetParam,
		lastPagePath:   spec.LastPagePath,
		hasMorePath:    spec.HasMorePath,
		nextOffsetPath: spec.NextOffsetPath,
		verifyBoundary: spec.VerifyBoundary,
		limitParam:     spec.LimitParam,
		pageSize:       spec.PageSize,
		injectInto:     spec.OffsetInjectInto,
	}, nil
}

func (p *offsetPaginator) Initial() State { return State{Offset: p.start} }

func (p *offsetPaginator) Apply(req *http.Request, s State) (map[string]any, error) {
	p.lastOffset = s.Offset
	if p.injectInto == "state" {
		return nil, nil
	}
	if p.injectInto == "body" {
		out := map[string]any{p.offsetParam: s.Offset}
		if p.limitParam != "" {
			out[p.limitParam] = p.pageSize
		}
		return out, nil
	}
	q := req.URL.Query()
	q.Set(p.offsetParam, strconv.Itoa(s.Offset))
	if p.limitParam != "" {
		q.Set(p.limitParam, strconv.Itoa(p.pageSize))
	}
	req.URL.RawQuery = q.Encode()
	return nil, nil
}

func (p *offsetPaginator) Next(_ *http.Response, body map[string]any, recordCount int) (State, error) {
	if path := p.nextOffsetPath; path != "" {
		// Only an explicit null ends the walk. Missing metadata could mean a
		// changed response envelope, so fail instead of committing a partial read.
		next, err := paths.Int(body, path)
		if errors.Is(err, errs.ErrPathNull) {
			return State{Done: true}, nil
		}
		if err != nil {
			return State{}, fmt.Errorf("offset pagination next %q: %w", path, err)
		}
		if next <= int64(p.lastOffset) || next > math.MaxInt {
			return State{}, fmt.Errorf("offset pagination next %q must advance beyond %d and fit in int", path, p.lastOffset)
		}
		if p.verifyBoundary {
			// Re-read the final row at its original position. A jump would
			// leave a gap and a single-row page would never advance.
			if recordCount < 2 || next-int64(p.lastOffset) != int64(recordCount) {
				return State{}, fmt.Errorf("offset pagination cannot verify boundary after %d rows at offset %d with next %d", recordCount, p.lastOffset, next)
			}
			next--
		}
		return State{Offset: int(next)}, nil
	}
	if p.lastOffset > math.MaxInt-p.pageSize {
		return State{}, fmt.Errorf("offset pagination overflow")
	}
	if p.lastPagePath != "" {
		last, err := lastPage(body, p.lastPagePath, recordCount)
		if err != nil || last {
			return State{Done: last}, err
		}
		return State{Offset: p.lastOffset + recordCount}, nil
	}
	if p.hasMorePath != "" {
		more, err := hasMore(body, p.hasMorePath)
		if err != nil {
			return State{}, fmt.Errorf("offset pagination: has_more_path %q: %w", p.hasMorePath, err)
		}
		if !more {
			return State{Done: true}, nil
		}
		return State{Offset: p.lastOffset + p.pageSize}, nil
	}
	if recordCount < p.pageSize {
		return State{Done: true}, nil
	}
	return State{Offset: p.lastOffset + p.pageSize}, nil
}
