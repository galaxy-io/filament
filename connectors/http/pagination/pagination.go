// Package pagination implements pluggable pagination strategies for the HTTP
// connector.
//
// Caller pattern:
//
//	p, err := New(spec)
//	state := p.Initial()
//	for !state.Done {
//	    bodyOverrides, err := p.Apply(req, state)
//	    ...merge overrides into body template, send req...
//	    state, err = pagination.Advance(p, resp, body, records)
//	}
//
// # Adding a new strategy
//
// Implement the Paginator interface and call Register from an init() in
// your package:
//
//	func init() {
//	    pagination.Register("my_strategy", func(spec manifest.PaginationSpec) (pagination.Paginator, error) {
//	        return &myPaginator{...}, nil
//	    })
//	}
//
// Strategies that page off the contents of the records (rather than their
// count) also implement the optional RecordPaginator interface; the engine
// calls its NextRecords method instead of Next.
//
// The manifest's `pagination.type` field then accepts the new name. The
// JSON schema in manifest/schema.json must also be updated to allow the
// new value.
package pagination

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"

	"github.com/galaxy-io/filament/connectors/http/errs"
	"github.com/galaxy-io/filament/connectors/http/internal/paths"
	"github.com/galaxy-io/filament/connectors/http/manifest"
)

// State carries pagination progress between requests. Strategies populate the
// fields they care about; others stay zero-valued.
type State struct {
	Cursor  string `json:"cursor,omitempty"`
	NextURL string `json:"next_url,omitempty"` // absolute URL - overrides req.URL when non-empty
	Page    int    `json:"page,omitempty"`
	Offset  int    `json:"offset,omitempty"`
	Done    bool   `json:"done,omitempty"`
}

const stateCheckpointVersion = 1

// Checkpoint encodes the complete paginator position into the record key used
// by the engine's checkpoint coordinator. Keeping the shape opaque to the
// engine lets every pagination strategy resume without adding strategy-specific
// checkpoint columns.
func (s State) Checkpoint() string {
	b, _ := json.Marshal(struct {
		Version int `json:"version"`
		State
	}{Version: stateCheckpointVersion, State: s})
	return string(b)
}

// ResumeFrom decodes a paginator checkpoint. Plain strings are accepted as
// legacy cursor-only checkpoints so runs started before complete state was
// introduced remain resumable.
func ResumeFrom(value string) (State, error) {
	if value == "" {
		return State{}, nil
	}
	var encoded struct {
		Version int `json:"version"`
		State
	}
	if err := json.Unmarshal([]byte(value), &encoded); err != nil {
		return State{Cursor: value}, nil
	}
	if encoded.Version != stateCheckpointVersion {
		return State{}, fmt.Errorf("pagination: unsupported checkpoint version %d", encoded.Version)
	}
	return encoded.State, nil
}

// Paginator advances through pages of an HTTP API.
type Paginator interface {
	// Initial returns the starting State (before the first request).
	Initial() State

	// Apply mutates req to carry the current pagination state. For body-inject
	// strategies, returns a body overrides map to be merged into the request
	// body template before encoding.
	Apply(req *http.Request, state State) (map[string]any, error)

	// Next consumes a response and returns the next State. When no more pages
	// remain, the returned State has Done == true. recordCount is the number
	// of records on the page; strategies that stop on a short page compare
	// it against their page size.
	Next(resp *http.Response, body map[string]any, recordCount int) (State, error)
}

// RecordPaginator is an optional interface for paginators that page off the
// contents of the records on a page rather than their count (for example
// last_record, which takes its cursor from a field of the last record).
// The engine calls NextRecords when the paginator implements it and falls
// back to Next otherwise, so custom paginators registered against the
// original Next contract keep working unchanged.
type RecordPaginator interface {
	Paginator

	// NextRecords consumes a response and the page's decoded records and
	// returns the next State. When no more pages remain, the returned State
	// has Done == true.
	NextRecords(resp *http.Response, body map[string]any, records []map[string]any) (State, error)
}

// Advance moves p to the next page. Paginators that implement
// RecordPaginator receive the decoded records; every other paginator
// receives only the record count, matching the original Next contract.
func Advance(p Paginator, resp *http.Response, body map[string]any, records []map[string]any) (State, error) {
	if rp, ok := p.(RecordPaginator); ok {
		return rp.NextRecords(resp, body, records)
	}
	return p.Next(resp, body, len(records))
}

// Factory builds a Paginator from a spec. Returned by registry lookups and
// passed to Register by third-party packages.
type Factory func(spec manifest.PaginationSpec) (Paginator, error)

var (
	registryMu sync.RWMutex
	registry   = map[string]Factory{
		"cursor":      func(s manifest.PaginationSpec) (Paginator, error) { return newCursor(s) },
		"offset":      func(s manifest.PaginationSpec) (Paginator, error) { return newOffset(s) },
		"page":        func(s manifest.PaginationSpec) (Paginator, error) { return newPage(s) },
		"link_header": func(s manifest.PaginationSpec) (Paginator, error) { return newLinkHeader(s), nil },
		"next_url":    func(s manifest.PaginationSpec) (Paginator, error) { return newNextURL(s) },
		"last_record": func(s manifest.PaginationSpec) (Paginator, error) { return newLastRecord(s) },
	}
)

// Register adds (or replaces) a Factory for the named pagination type. Safe
// to call from init(). Names are case-sensitive and must match what the
// manifest's `pagination.type` will carry.
//
// Replacing a built-in strategy is permitted but discouraged outside tests -
// it makes manifest behavior depend on init order.
func Register(name string, f Factory) {
	if f == nil {
		panic("pagination.Register: factory is nil for " + name)
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	registry[name] = f
}

// Registered returns the names of all currently-registered strategies, in
// no particular order. Useful for error messages and tooling.
func Registered() []string {
	registryMu.RLock()
	defer registryMu.RUnlock()
	out := make([]string, 0, len(registry))
	for k := range registry {
		out = append(out, k)
	}
	return out
}

// New constructs the Paginator for a given spec.
//
// An empty spec.Type means the resource declares no pagination - New returns
// (nil, nil) and the connector issues a single request. Non-empty unknown
// types are an error. There is no "none" strategy.
func New(spec manifest.PaginationSpec) (Paginator, error) {
	if spec.Type == "" {
		return nil, nil
	}
	registryMu.RLock()
	f, ok := registry[spec.Type]
	registryMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("pagination: unknown type %q (registered: %v)",
			spec.Type, Registered())
	}
	return f(spec)
}

// ResumeWith returns a State pre-seeded with a legacy cursor checkpoint.
func ResumeWith(cursor string) State { return State{Cursor: cursor} }

// hasMore treats missing and null continuation signals as false, matching
// the existing cursor pagination contract. Non-boolean values are errors.
func hasMore(body map[string]any, path string) (bool, error) {
	more, err := paths.Bool(body, path)
	if errors.Is(err, errs.ErrPathMissing) || errors.Is(err, errs.ErrPathNull) {
		return false, nil
	}
	return more, err
}

// A missing last-page marker is ambiguous. Treating it as false could loop
// forever, and treating it as true could silently truncate a snapshot.
func lastPage(body map[string]any, path string, count int) (bool, error) {
	last, err := paths.Bool(body, path)
	if err != nil {
		return false, fmt.Errorf("pagination last %q: %w", path, err)
	}
	if !last && count == 0 {
		return false, fmt.Errorf("pagination last %q is false on an empty page", path)
	}
	return last, nil
}
