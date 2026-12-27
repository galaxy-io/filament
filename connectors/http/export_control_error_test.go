package httpapi

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/connectors/http/manifest"
)

func TestExportControlChecksDeclaredAPIErrors(t *testing.T) {
	for _, stage := range []string{"creation", "poll"} {
		for _, code := range []string{"40118", `"NO_ACCESS"`, `"https://example.com/download?signature=private"`, `"secret-api-key"`} {
			t.Run(stage+"/"+code, func(t *testing.T) {
				var starts, polls atomic.Int32
				src, _ := exportSource(t, func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/exports":
						starts.Add(1)
						if stage == "creation" {
							fmt.Fprintf(w, `{"error":{"code":%s,"message":"secret-api-key https://example.com/download?signature=private"}}`, code)
							return
						}
						w.WriteHeader(http.StatusAccepted)
						fmt.Fprint(w, `{"id":"job-1","url":"https://example.com/download?signature=private"}`)
					case "/exports/job-1":
						polls.Add(1)
						fmt.Fprintf(w, `{"error":{"code":%s,"message":"secret-api-key https://example.com/download?signature=private"}}`, code)
					default:
						t.Errorf("unexpected request to %s", r.URL.Path)
						w.WriteHeader(http.StatusNotFound)
					}
				}, func(s string) string {
					return strings.Replace(s, "resources:\n", `defaults:
  response:
    error: {path: error, message_path: error.message, code_path: error.code}
resources:
`, 1)
				})
				var sink collectSink
				err := src.Extract(t.Context(), &sink, filament.ExtractOpts{})
				if err == nil || !strings.Contains(err.Error(), "API error") {
					t.Fatalf("error = %v, want declared API error before job capture/status parsing", err)
				}
				for _, secret := range []string{"secret-api-key", "https://", "signature=private"} {
					if strings.Contains(err.Error(), secret) {
						t.Fatalf("control error leaked sensitive response content: %v", err)
					}
				}
				if code == "40118" && !strings.Contains(err.Error(), "40118") {
					t.Fatalf("numeric provider code missing: %v", err)
				}
				if code == `"NO_ACCESS"` && !strings.Contains(err.Error(), "NO_ACCESS") {
					t.Fatalf("string provider code missing: %v", err)
				}
				if starts.Load() != 1 || (stage == "creation" && polls.Load() != 0) || (stage == "poll" && polls.Load() != 1) {
					t.Fatalf("unexpected replay/poll: starts=%d polls=%d", starts.Load(), polls.Load())
				}
				if len(sink.records) != 0 {
					t.Fatal("error response emitted records")
				}
			})
		}
	}
}

func TestExportControlSuppressesSecretBearingCodes(t *testing.T) {
	for _, code := range []string{"secret-api-key", "prefix-secret-api-key-suffix", "abcdef"} {
		t.Run(code, func(t *testing.T) {
			src, _ := exportSource(t, func(http.ResponseWriter, *http.Request) {
				t.Fatal("error-rule check must not make requests")
			}, func(s string) string {
				return strings.Replace(s, "resources:\n", "defaults:\n  response:\n    error: {path: error, code_path: error.code}\nresources:\n", 1)
			})
			src.connector.manifest.Config["short_secret"] = manifest.ConfigSpec{Type: "secret"}
			src.connector.manifest.Config["long_secret"] = manifest.ConfigSpec{Type: "secret"}
			src.connector.creds["short_secret"] = "abc"
			src.connector.creds["long_secret"] = "abcdef"
			body := []byte(fmt.Sprintf(`{"error":{"code":%q}}`, code))
			err := src.connector.checkExportAPIError("items", body)
			if err == nil || err.Error() != "export items: API error response" {
				t.Fatalf("secret-bearing code must use the generic error: %v", err)
			}
		})
	}
}
