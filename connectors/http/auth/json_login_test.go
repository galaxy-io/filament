package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/galaxy-io/filament/connectors/http/template"
)

func TestJSONLoginRotation(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			var body map[string]string
			if r.Method != "POST" || r.URL.RequestURI() != "/login?type=1" || json.NewDecoder(r.Body).Decode(&body) != nil || body["pass"] != "a&b" {
				t.Error("invalid login")
			}
		} else {
			q := r.URL.Query()
			if r.Method != "GET" || r.URL.Path != "/refresh" || q.Get("user") != "u+" || q.Get("access_token") != fmt.Sprintf("a%d", n-1) || q.Get("refresh_token") != fmt.Sprintf("r+%d", n-1) {
				t.Error("invalid refresh")
			}
		}
		fmt.Fprintf(w, `{"result":{"access_token":"a%d","refresh_token":"r+%d","expires_in":3600}}`, n, n)
	}))
	defer srv.Close()
	params := map[string]any{
		"login_url":     srv.URL + "/login?type=1",
		"refresh_url":   srv.URL + "/refresh",
		"token_field":   "result",
		"body":          map[string]any{"pass": "{{ config.password }}"},
		"refresh_query": map[string]any{"user": "{{ config.username }}"},
	}
	scope := template.Scope{Config: map[string]string{"password": "a&b", "username": "u+"}}
	auth, err := Build("json_login", params, scope.Config)
	if err != nil {
		t.Fatal(err)
	}
	a := auth.(*jsonLogin)
	a.client.Transport = srv.Client().Transport
	ctx := context.Background()
	apply := func(want string) {
		req := httptest.NewRequest("GET", "/", nil)
		if err := a.Apply(ctx, req, scope); err != nil || req.Header.Get("Authorization") != "Bearer "+want {
			t.Errorf("unexpected session, err %v", err)
		}
	}
	apply("a1")
	apply("a1")
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if ok, err := RefreshRejected(ctx, a, "a1"); !ok || err != nil {
				t.Errorf("renewal failed: %v", err)
			}
			apply("a2")
		})
	}
	wg.Wait()
	a.expiry = time.Now().Add(-time.Second)
	apply("a3")
	if calls.Load() != 3 {
		t.Fatal("unexpected token exchange count")
	}
	srv.Close()
	if _, err := RefreshRejected(ctx, a, "a3"); err == nil || strings.Contains(err.Error(), "r+3") || strings.Contains(err.Error(), "access_token") {
		t.Errorf("unsafe transport error: %v", err)
	}
}

func TestJSONLoginInvalid(t *testing.T) {
	for _, endpoint := range []string{"http://example.com", "https://{{ config.host }}", "https://user:pass@example.com"} {
		if _, err := newJSONLogin(map[string]any{"login_url": endpoint, "body": map[string]any{"user": "u"}, "refresh_url": "https://example.com"}); err == nil {
			t.Fatal("accepted invalid endpoint")
		}
	}
}

func TestJSONLoginFailedRotation(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1, 3:
			if r.Method != "POST" {
				t.Error("replayed a spent refresh token")
			}
			fmt.Fprint(w, `{"access_token":"a","refresh_token":"r","expires_in":600}`)
		case 2:
			fmt.Fprint(w, `{"access_token":"sensitive","expires_in":600}`)
		default:
			t.Error("unexpected token exchange")
		}
	}))
	defer srv.Close()
	a := &jsonLogin{client: *srv.Client(), params: map[string]any{
		"login_url": srv.URL, "refresh_url": srv.URL, "body": map[string]any{"user": "u"},
	}}
	req := httptest.NewRequest("GET", "/", nil)
	if err := a.Apply(t.Context(), req, template.Scope{}); err != nil {
		t.Fatal(err)
	}
	if _, err := RefreshRejected(t.Context(), a, "a"); err == nil || strings.Contains(err.Error(), "sensitive") {
		t.Fatal("missing rotation token was accepted or leaked")
	}
	if err := a.Apply(t.Context(), req, template.Scope{}); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 3 {
		t.Fatal("expected new login after incomplete renewal")
	}
}

func TestJSONLoginCustomExchange(t *testing.T) {
	for _, method := range []string{"POST", "PUT"} {
		t.Run(method, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				var payload map[string]any
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Error(err)
					return
				}
				switch n {
				case 1:
					if r.Method != "PUT" || r.URL.Path != "/login" || payload["secret"] != "p" {
						t.Error("incorrect credentials request")
					}
				case 2:
					if r.Method != method || r.URL.Path != "/renew" || r.URL.RawQuery != "tenant=red" || payload["renewal"] != "r1" || payload["client"] != "red" || payload["rotate"] != true {
						t.Error("incorrect session renewal")
					}
					if _, ok := payload["access_token"]; ok {
						t.Error("unexpected access token")
					}
				default:
					t.Error("unexpected exchange")
				}
				w.WriteHeader(http.StatusCreated)
				fmt.Fprintf(w, `{"data":{"session":{"keys":{"id":"t%d","renew":"r%d"},"ttl":300}}}`, n, n)
			}))
			defer srv.Close()
			params := map[string]any{
				"login_url":          srv.URL + "/login",
				"login_method":       "PUT",
				"body":               map[string]any{"secret": "{{ config.password }}"},
				"refresh_url":        srv.URL + "/renew",
				"refresh_method":     method,
				"refresh_query":      map[string]any{"tenant": "{{ config.tenant }}"},
				"refresh_body":       map[string]any{"client": "{{ config.tenant }}", "rotate": true},
				"refresh_tokens":     map[string]any{"refresh_token": "renewal"},
				"token_field":        "data.session",
				"access_token_path":  "keys.id",
				"refresh_token_path": "keys.renew",
				"expires_in_path":    "ttl",
				"header_prefix":      "Token",
			}
			scope := template.Scope{Config: map[string]string{"password": "p", "tenant": "red"}}
			a, err := Build("json_login", params, scope.Config)
			if err != nil {
				t.Fatal(err)
			}
			a.(*jsonLogin).client.Transport = srv.Client().Transport
			req := httptest.NewRequest("GET", "/", nil)
			for _, tok := range []string{"t1", "t2"} {
				if err := a.Apply(t.Context(), req, scope); err != nil {
					t.Fatal(err)
				}
				if req.Header.Get("Authorization") != "Token "+tok {
					t.Fatal("unexpected authorization")
				}
				if tok == "t1" {
					if handled, err := RefreshRejected(t.Context(), a, tok); !handled || err != nil {
						t.Fatalf("rejection: %v", err)
					}
				}
			}
		})
	}
}

func TestJSONLoginWithoutRefreshEndpoint(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/login" {
			t.Error("expected login")
		}
		fmt.Fprintf(w, `{"access_token":"a%d","expires_in":600}`, calls.Add(1))
	}))
	defer srv.Close()
	auth, err := newJSONLogin(map[string]any{"login_url": srv.URL + "/login", "body": map[string]any{"name": "u"}})
	if err != nil {
		t.Fatal(err)
	}
	a := auth.(*jsonLogin)
	a.client.Transport = srv.Client().Transport
	req := httptest.NewRequest("GET", "/", nil)
	for i := 1; i <= 3; i++ {
		if err := a.Apply(t.Context(), req, template.Scope{}); err != nil {
			t.Fatal(err)
		}
		if req.Header.Get("Authorization") != fmt.Sprintf("Bearer a%d", i) {
			t.Fatal("stale token")
		}
		switch i {
		case 1:
			a.expiry = time.Now().Add(-time.Second)
		case 2:
			if handled, err := RefreshRejected(t.Context(), a, "a2"); !handled || err != nil {
				t.Fatal("expected login on replay")
			}
		}
	}
}

func TestJSONLoginTokenMappings(t *testing.T) {
	for _, tc := range []struct {
		method          string
		fields          map[string]any
		access, refresh string
	}{
		{"GET", nil, "access_token", "refresh_token"},
		{"POST", nil, "", "refresh_token"},
		{"GET", map[string]any{"refresh_token": "renew"}, "", "renew"},
		{"PUT", map[string]any{"access_token": "old", "refresh_token": "renew"}, "old", "renew"},
	} {
		params := map[string]any{"refresh_method": tc.method}
		if tc.fields != nil {
			params["refresh_tokens"] = tc.fields
		}
		if a, r := sessionTokenNames(params); a != tc.access || r != tc.refresh {
			t.Fatalf("%s got %q %q", tc.method, a, r)
		}
	}
	for _, params := range []map[string]any{
		{"refresh_tokens": map[string]any{"refresh_token": "token", "access_token": "token"}},
		{"refresh_method": "POST", "refresh_body": map[string]any{"refresh_token": "conflict"}},
		{"refresh_query": map[string]any{"access_token": "conflict"}},
	} {
		params["body"] = map[string]any{"user": "u"}
		params["login_url"] = "https://example.com/login"
		params["refresh_url"] = "https://example.com/renew"
		if _, err := newJSONLogin(params); err == nil {
			t.Fatal("accepted conflicting token fields")
		}
	}
}
