package pagination

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/galaxy-io/filament/connectors/http/manifest"
)

func TestOffsetPaginatorInjectsBodyFields(t *testing.T) {
	paginator, err := newOffset(manifest.PaginationSpec{
		Type:             "offset",
		OffsetParam:      "offset",
		LimitParam:       "limit",
		PageSize:         500,
		OffsetInjectInto: "body",
	})
	if err != nil {
		t.Fatalf("new offset paginator: %v", err)
	}
	req, _ := http.NewRequest(http.MethodPost, "https://example.com/query", nil)
	overrides, err := paginator.Apply(req, State{Offset: 500})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if overrides["offset"] != 500 || overrides["limit"] != 500 {
		t.Fatalf("overrides = %#v, want offset and limit in body", overrides)
	}
	if req.URL.RawQuery != "" {
		t.Fatalf("query = %q, want empty", req.URL.RawQuery)
	}
}

func TestOffsetContinuationAcrossShortPages(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		spec := manifest.PaginationSpec{OffsetParam: "offset", LimitParam: "limit", PageSize: 50}
		if explicit {
			spec.HasMorePath = "meta.has_more"
		}
		p, err := newOffset(spec)
		if err != nil {
			t.Fatal(err)
		}
		state := p.Initial()
		for _, count := range []int{50, 0, 3} {
			req, _ := http.NewRequest(http.MethodGet, "https://example.com?status=completed", nil)
			_, err = p.Apply(req, state)
			if err != nil || req.URL.Query().Get("status") != "completed" || req.URL.Query().Get("limit") != "50" {
				t.Fatalf("request=%v err=%v", req, err)
			}
			next, err := p.Next(nil, map[string]any{"meta": map[string]any{"has_more": true}}, count)
			if err != nil {
				t.Fatal(err)
			}
			if explicit || count == 50 {
				if next.Done || next.Offset != state.Offset+50 {
					t.Fatalf("next=%+v, previous=%+v", next, state)
				}
			} else if !next.Done {
				t.Fatalf("default pagination must stop on short pages: %+v", next)
			}
			state = next
		}
	}
}

func TestOffsetFollowsServerPosition(t *testing.T) {
	p, err := newOffset(manifest.PaginationSpec{OffsetParam: "start", LimitParam: "size", PageSize: 50, Start: 1, OffsetInjectInto: "body", NextOffsetPath: "meta.next"})
	if err != nil {
		t.Fatal(err)
	}
	first, err := p.Apply(nil, p.Initial())
	if err != nil || first["start"] != 1 {
		t.Fatalf("initial: %v, %v", first, err)
	}
	body := func(next any) map[string]any { return map[string]any{"meta": map[string]any{"next": next}} }
	state, err := p.Next(nil, body(json.Number("12")), 3)
	if err != nil || state.Done || state.Offset != 12 {
		t.Fatalf("short page: %+v, %v", state, err)
	}
	request, err := p.Apply(nil, state)
	if err != nil || request["start"] != 12 || request["size"] != 50 {
		t.Fatalf("continuation: %v, %v", request, err)
	}
	for _, invalid := range []map[string]any{nil, {"meta": map[string]any{}}, body(0), body(9), body(12), body(12.5), body(true), body(json.Number("9223372036854775808"))} {
		if _, err := p.Next(nil, invalid, 50); err == nil {
			t.Errorf("accepted invalid offset in %v", invalid)
		}
	}
	if end, err := p.Next(nil, body(nil), 50); err != nil || !end.Done {
		t.Fatalf("full final page: %+v, %v", end, err)
	}
}
