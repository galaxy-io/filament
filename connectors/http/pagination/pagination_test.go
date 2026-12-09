package pagination

import (
	"net/http"
	"testing"

	"github.com/galaxy-io/filament/connectors/http/manifest"
)

// countOnlyPaginator stands in for a custom paginator registered against the
// original Next contract: it only ever sees a record count.
type countOnlyPaginator struct {
	seenCount int
}

func (p *countOnlyPaginator) Initial() State { return State{} }

func (p *countOnlyPaginator) Apply(_ *http.Request, _ State) (map[string]any, error) {
	return nil, nil
}

func (p *countOnlyPaginator) Next(_ *http.Response, _ map[string]any, recordCount int) (State, error) {
	p.seenCount = recordCount
	return State{Done: true}, nil
}

func TestAdvancePassesCountToPlainPaginators(t *testing.T) {
	p := &countOnlyPaginator{}
	records := []map[string]any{{"id": "a"}, {"id": "b"}, {"id": "c"}}
	next, err := Advance(p, nil, nil, records)
	if err != nil || !next.Done {
		t.Fatalf("next=%+v err=%v, want Done", next, err)
	}
	if p.seenCount != len(records) {
		t.Fatalf("seenCount=%d, want %d", p.seenCount, len(records))
	}
}

func TestAdvancePassesRecordsToRecordPaginators(t *testing.T) {
	p, err := newLastRecord(manifest.PaginationSpec{
		Type: "last_record", LastRecordField: "id", CursorParam: "before",
		InjectInto: "query", PageSize: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	next, err := Advance(p, nil, nil, []map[string]any{{"id": "first"}, {"id": "last-id"}})
	if err != nil || next.Done || next.Cursor != "last-id" {
		t.Fatalf("next=%+v err=%v, want Cursor last-id", next, err)
	}
	next, err = Advance(p, nil, nil, []map[string]any{{"id": "only"}})
	if err != nil || !next.Done {
		t.Fatalf("next=%+v err=%v, want Done on a short page", next, err)
	}
}

func TestLastRecordNextCountOnly(t *testing.T) {
	p, err := newLastRecord(manifest.PaginationSpec{
		Type: "last_record", LastRecordField: "id", CursorParam: "before",
		InjectInto: "query", PageSize: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	next, err := p.Next(nil, nil, 1)
	if err != nil || !next.Done {
		t.Fatalf("next=%+v err=%v, want Done on a short page", next, err)
	}
	if _, err := p.Next(nil, nil, 2); err == nil {
		t.Fatal("want an error when a full page cannot advance without the records")
	}
}
