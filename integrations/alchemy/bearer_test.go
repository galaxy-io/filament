package alchemy

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// recorder answers every request and keeps the last one it was sent.
type recorder struct{ sent *http.Request }

func (r *recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	r.sent = req
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
}

// closeTracker records whether the transport closed the request body.
type closeTracker struct {
	io.Reader
	closed bool
}

func (c *closeTracker) Close() error {
	c.closed = true
	return nil
}

func TestBearerFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	write := func(s string) {
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	send := func(b BearerFile) (*http.Request, *recorder, error) {
		rec := &recorder{}
		b.Base = rec
		req, err := http.NewRequest(http.MethodPost, "http://alchemy/functions.v1.FunctionsService/Invoke", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		_, err = b.RoundTrip(req)
		return req, rec, err
	}

	t.Run("sends the token without changing the caller's request", func(t *testing.T) {
		write("token-1\n")
		req, rec, err := send(BearerFile{Path: path})
		if err != nil {
			t.Fatal(err)
		}
		if got := rec.sent.Header.Get("Authorization"); got != "Bearer token-1" {
			t.Fatalf("Authorization = %q", got)
		}
		if got := req.Header.Get("Authorization"); got != "" {
			t.Fatalf("caller's request now carries %q", got)
		}
	})

	t.Run("reads a rotated token on the next request", func(t *testing.T) {
		write("token-1")
		if _, _, err := send(BearerFile{Path: path}); err != nil {
			t.Fatal(err)
		}
		write("token-2")
		_, rec, err := send(BearerFile{Path: path})
		if err != nil {
			t.Fatal(err)
		}
		if got := rec.sent.Header.Get("Authorization"); got != "Bearer token-2" {
			t.Fatalf("after rotation Authorization = %q", got)
		}
	})

	for name, setup := range map[string]func() string{
		"missing file": func() string { return filepath.Join(t.TempDir(), "absent") },
		"empty file":   func() string { write(" \n"); return path },
	} {
		t.Run("sends nothing with a "+name, func(t *testing.T) {
			b := BearerFile{Path: setup()}
			rec := &recorder{}
			b.Base = rec
			body := &closeTracker{Reader: strings.NewReader("{}")}
			req, err := http.NewRequest(http.MethodPost, "http://alchemy/x", body)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := b.RoundTrip(req); err == nil {
				t.Fatal("want an error")
			}
			if rec.sent != nil {
				t.Fatal("the request was sent")
			}
			if !body.closed {
				t.Fatal("the request body was left open")
			}
		})
	}
}
