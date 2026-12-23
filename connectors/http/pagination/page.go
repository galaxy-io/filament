package pagination

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/galaxy-io/filament/connectors/http/errs"
	"github.com/galaxy-io/filament/connectors/http/internal/paths"
	"github.com/galaxy-io/filament/connectors/http/manifest"
)

// pagePaginator increments a page number that starts at 1, or at 0 when the
// manifest sets start: 0. Stops on a short page or
// when total_pages is reached (if total_pages_path is configured). An explicit
// has_more_path takes precedence over page length and total_pages.
type pagePaginator struct {
	pageParam      string
	sizeParam      string
	pageSize       int
	firstPage      int
	totalPagesPath string
	lastPage       int
	injectInto     string
	lastPagePath   string
	hasMorePath    string
}

func newPage(spec manifest.PaginationSpec) (*pagePaginator, error) {
	if spec.PageParam == "" {
		return nil, fmt.Errorf("page pagination: page_param is required")
	}
	if spec.PageSize <= 0 {
		return nil, fmt.Errorf("page pagination: page_size > 0 is required")
	}
	firstPage := 1
	if spec.ZeroBasedPages {
		firstPage = 0
	}
	return &pagePaginator{
		firstPage:      firstPage,
		pageParam:      spec.PageParam,
		injectInto:     spec.InjectInto,
		lastPagePath:   spec.LastPagePath,
		hasMorePath:    spec.HasMorePath,
		sizeParam:      spec.SizeParam,
		pageSize:       spec.PageSize,
		totalPagesPath: spec.TotalPagesPath,
	}, nil
}

func (p *pagePaginator) Initial() State { return State{Page: p.firstPage} }

func (p *pagePaginator) Apply(req *http.Request, s State) (map[string]any, error) {
	p.lastPage = s.Page
	if p.injectInto == "body" {
		out := map[string]any{p.pageParam: s.Page}
		if p.sizeParam != "" {
			out[p.sizeParam] = p.pageSize
		}
		return out, nil
	}
	q := req.URL.Query()
	q.Set(p.pageParam, strconv.Itoa(s.Page))
	if p.sizeParam != "" {
		q.Set(p.sizeParam, strconv.Itoa(p.pageSize))
	}
	req.URL.RawQuery = q.Encode()
	return nil, nil
}

func (p *pagePaginator) Next(_ *http.Response, body map[string]any, recordCount int) (State, error) {
	if p.lastPagePath != "" {
		last, err := lastPage(body, p.lastPagePath, recordCount)
		if err != nil || last {
			return State{Done: last}, err
		}
		return State{Page: p.lastPage + 1}, nil
	}
	if p.hasMorePath != "" {
		more, err := hasMore(body, p.hasMorePath)
		if err != nil {
			return State{}, fmt.Errorf("page pagination: has_more_path %q: %w", p.hasMorePath, err)
		}
		if !more {
			return State{Done: true}, nil
		}
		return State{Page: p.lastPage + 1}, nil
	}
	if recordCount == 0 || recordCount < p.pageSize {
		return State{Done: true}, nil
	}
	if p.totalPagesPath != "" {
		total, err := paths.Int(body, p.totalPagesPath)
		switch {
		case errors.Is(err, errs.ErrPathMissing), errors.Is(err, errs.ErrPathNull):
			// Manifest declared total_pages_path but the server didn't
			// include it; without this value the loop has no termination
			// condition.
			return State{}, fmt.Errorf(
				"page pagination: total_pages_path %q not present in response (would loop forever)",
				p.totalPagesPath)
		case err != nil:
			return State{}, fmt.Errorf("page pagination: total_pages_path %q: %w", p.totalPagesPath, err)
		}
		if int64(p.lastPage-p.firstPage+1) >= total {
			return State{Done: true}, nil
		}
	}
	return State{Page: p.lastPage + 1}, nil
}
