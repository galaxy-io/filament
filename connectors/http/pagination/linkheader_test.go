package pagination

import (
	"net/http"
	"testing"

	"github.com/galaxy-io/filament/connectors/http/manifest"
)

func TestLinkHeaderNextSpellings(t *testing.T) {
	cases := []struct {
		name    string
		headers []string
		rel     string
		want    string
	}{
		{"standard", []string{`<https://api.example.com/items?page=2>; rel="next"`}, "", "https://api.example.com/items?page=2"},
		{"param order", []string{`<https://api.example.com/items?page=2>; type="application/json"; rel="next"`}, "", "https://api.example.com/items?page=2"},
		{"unquoted", []string{`<https://api.example.com/items?page=2>; rel=next`}, "", "https://api.example.com/items?page=2"},
		{"two links", []string{`<https://api.example.com/items?page=2>; rel="next", <https://api.example.com/items?page=9>; rel="last"`}, "", "https://api.example.com/items?page=2"},
		{"next is second link", []string{`<https://api.example.com/items?page=9>; rel="last", <https://api.example.com/items?page=2>; rel="next"`}, "", "https://api.example.com/items?page=2"},
		{"rel list", []string{`<https://api.example.com/items?page=2>; rel="next alternate"`}, "", "https://api.example.com/items?page=2"},
		{"rel list reversed", []string{`<https://api.example.com/items?page=2>; rel="alternate next"`}, "", "https://api.example.com/items?page=2"},
		{"rel list with tab", []string{"<https://api.example.com/items?page=2>; rel=\"next\talternate\""}, "", "https://api.example.com/items?page=2"},
		{"rel case", []string{`<https://api.example.com/items?page=2>; rel="Next"`}, "", "https://api.example.com/items?page=2"},
		{"rel param case", []string{`<https://api.example.com/items?page=2>; REL="next"`}, "", "https://api.example.com/items?page=2"},
		{"spaces around equals", []string{`<https://api.example.com/items?page=2>; rel = "next"`}, "", "https://api.example.com/items?page=2"},
		{"comma in quoted title before rel", []string{`<https://api.example.com/items?page=2>; title="a,b"; rel="next"`}, "", "https://api.example.com/items?page=2"},
		{"semicolon in quoted title before rel", []string{`<https://api.example.com/items?page=2>; title="a;b"; rel="next"`}, "", "https://api.example.com/items?page=2"},
		{"escaped quote in title before rel", []string{`<https://api.example.com/items?page=2>; title="a\"b"; rel="next"`}, "", "https://api.example.com/items?page=2"},
		{"comma in target query", []string{`<https://api.example.com/items?ids=1,2&page=2>; rel="next"`}, "", "https://api.example.com/items?ids=1,2&page=2"},
		{"repeated fields next in second", []string{`<https://api.example.com/items?page=9>; rel="last"`, `<https://api.example.com/items?page=2>; rel="next"`}, "", "https://api.example.com/items?page=2"},
		{"relative target", []string{`</items?page=2>; rel="next"`}, "", "/items?page=2"},
		{"custom rel", []string{`<https://api.example.com/items?page=2>; rel="more"`}, "more", "https://api.example.com/items?page=2"},
		{"custom rel in list", []string{`<https://api.example.com/items?page=2>; rel="alternate more"`}, "more", "https://api.example.com/items?page=2"},
		{"uri rel exact", []string{`<https://api.example.com/items?page=2>; rel="https://example.com/rel/next"`}, "https://example.com/rel/next", "https://api.example.com/items?page=2"},
		{"first rel param wins match", []string{`<https://api.example.com/items?page=2>; rel="next"; rel="last"`}, "", "https://api.example.com/items?page=2"},
		{"first rel param wins miss", []string{`<https://api.example.com/items?page=2>; rel="last"; rel="next"`}, "", ""},
		{"rel token substring is not a match", []string{`<https://api.example.com/items?page=2>; rel="nextpage"`}, "", ""},
		{"uri rel path case differs", []string{`<https://api.example.com/items?page=2>; rel="https://example.com/rel/Next"`}, "https://example.com/rel/next", "https://api.example.com/items?page=2"},
		{"urn rel case differs", []string{`<https://api.example.com/items?page=2>; rel="URN:EXAMPLE:NEXT"`}, "urn:example:next", "https://api.example.com/items?page=2"},
		{"uri rel different path", []string{`<https://api.example.com/items?page=2>; rel="https://example.com/rel/last"`}, "https://example.com/rel/next", ""},
		{"urn rel different name", []string{`<https://api.example.com/items?page=2>; rel="urn:example:last"`}, "urn:example:next", ""},
		{"no rel", []string{`<https://api.example.com/items?page=2>; type="application/json"`}, "", ""},
		{"empty header", []string{``}, "", ""},
		{"malformed no brackets", []string{`https://api.example.com/items?page=2; rel="next"`}, "", ""},
		{"malformed unterminated target", []string{`<https://api.example.com/items?page=2; rel="next"`}, "", ""},
		{"malformed unterminated quote", []string{`<https://api.example.com/items?page=2>; rel="next`}, "", ""},
		{"escaped space in rel list", []string{`<https://api.example.com/items?page=2>; rel="next\ alternate"`}, "", "https://api.example.com/items?page=2"},
		{"empty target before real next", []string{`<>; rel="next", <https://api.example.com/items?page=2>; rel="next"`}, "", "https://api.example.com/items?page=2"},
		{"garbage before link", []string{`junk, <https://api.example.com/items?page=2>; rel="next"`}, "", "https://api.example.com/items?page=2"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pag, err := New(manifest.PaginationSpec{Type: "link_header", Rel: c.rel})
			if err != nil {
				t.Fatal(err)
			}
			resp := &http.Response{Header: http.Header{}}
			for _, h := range c.headers {
				resp.Header.Add("Link", h)
			}
			state, err := pag.Next(resp, nil, 2)
			if err != nil {
				t.Fatal(err)
			}
			if c.want == "" {
				if !state.Done || state.NextURL != "" {
					t.Fatalf("state = %+v, want Done with no NextURL", state)
				}
				return
			}
			if state.Done || state.NextURL != c.want {
				t.Fatalf("state = %+v, want NextURL %q", state, c.want)
			}
		})
	}
}
