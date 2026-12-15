package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/galaxy-io/filament"
)

// A JSON null is valid JSON but not a record. Each stream reader decodes one
// into a nil map without an error, which used to be projected into a row with
// a null primary key. The paginated path skips non-object records, so streams
// skip them too.
func TestStreamResourceSkipsNullRecords(t *testing.T) {
	cases := []struct {
		name   string
		stream string
		body   string
	}{
		{
			name:   "ndjson",
			stream: "type: ndjson",
			body:   "null\n{\"id\":\"a\"}\nnull\n{\"id\":\"b\"}\nnull\n",
		},
		{
			name:   "sse",
			stream: "type: sse",
			body:   "data: null\n\ndata: {\"id\":\"a\"}\n\ndata: null\n\ndata: {\"id\":\"b\"}\n\ndata: null\n\n",
		},
		{
			name:   "chunked_array",
			stream: "type: chunked_array",
			body:   `[null,{"id":"a"},null,{"id":"b"},null]`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, tc.body)
			}))
			defer api.Close()

			manifest := fmt.Sprintf(`version: 1
name: test_http
display_name: Test HTTP
description: Test HTTP connector.
dark_logo_url: https://cdn.example.com/http-dark.svg
light_logo_url: https://cdn.example.com/http-light.svg
connection:
  base_url: %s
resources:
  - name: events
    path: /events
    mode: stream
    primary_key: [id]
    stream:
      %s
`, api.URL, tc.stream)

			src := NewManifest([]byte(manifest))
			ctx := t.Context()
			if err := src.Configure(ctx, filament.NewConfig(nil)); err != nil {
				t.Fatal(err)
			}
			defer src.Teardown(ctx)

			var sink collectSink
			if err := src.Extract(ctx, &sink, filament.ExtractOpts{Resources: []string{"events"}, Parallelism: 1}); err != nil {
				t.Fatalf("extract: %v", err)
			}
			if len(sink.records) != 2 {
				t.Fatalf("records = %d, want 2: %#v", len(sink.records), sink.records)
			}
			for i, want := range []string{"a", "b"} {
				if got := sink.records[i].ID; got != want {
					t.Errorf("record %d id = %q, want %q", i, got, want)
				}
			}
		})
	}
}
