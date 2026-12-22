package alchemy

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
)

// BearerFile authenticates each request with the bearer token in Path, such
// as a projected Kubernetes service account token. It reads the file on every
// request, since the platform rotates the token in place, and never sends a
// request without a token. The caller's request is left unchanged.
type BearerFile struct {
	Path string
	// Base sends the request; nil means http.DefaultTransport.
	Base http.RoundTripper
}

var _ http.RoundTripper = BearerFile{}

// RoundTrip sends r with the file's token, or fails without sending it when
// the file cannot be read or holds no token.
func (b BearerFile) RoundTrip(r *http.Request) (*http.Response, error) {
	raw, err := os.ReadFile(b.Path)
	token := strings.TrimSpace(string(raw))
	if err == nil && token == "" {
		err = errors.New("no token in the file")
	}
	if err != nil {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, fmt.Errorf("alchemy token %s: %w", b.Path, err)
	}
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+token)
	base := b.Base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(r)
}
