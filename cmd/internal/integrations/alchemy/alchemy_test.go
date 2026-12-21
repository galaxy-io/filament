package alchemy

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestFromEnvDisabledWithoutURL(t *testing.T) {
	t.Setenv("GALAXY_ALCHEMY_SERVER_URL", "")
	t.Setenv("GALAXY_ALCHEMY_URL", "")
	cfg, err := FromEnv()
	if err != nil || cfg.Client != nil || cfg.Functions != nil {
		t.Fatalf("FromEnv() = %+v, %v; want a disabled config with nil Functions", cfg, err)
	}
}

func TestFromEnvToken(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("workload-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GALAXY_ALCHEMY_SERVER_URL", srv.URL)

	for name, tc := range map[string]struct {
		file string
		want string
	}{
		"with GALAXY_ALCHEMY_TOKEN_FILE":    {token, "Bearer workload-token"},
		"without GALAXY_ALCHEMY_TOKEN_FILE": {"", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("GALAXY_ALCHEMY_TOKEN_FILE", tc.file)
			cfg, err := FromEnv()
			if err != nil {
				t.Fatal(err)
			}
			got = "unset"
			_, _ = cfg.Client.Describe(t.Context(), "", "fn")
			if got != tc.want {
				t.Fatalf("Authorization = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFromEnvTokenNotRedirected(t *testing.T) {
	elsewhere := false
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		elsewhere = true
		http.NotFound(w, r)
	}))
	t.Cleanup(other.Close)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A 302 is followed even for a POST, so only CheckRedirect stops it.
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("workload-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GALAXY_ALCHEMY_SERVER_URL", srv.URL)
	t.Setenv("GALAXY_ALCHEMY_TOKEN_FILE", token)

	cfg, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Client.Describe(t.Context(), "", "fn"); err == nil {
		t.Fatal("a redirect answered the call")
	}
	if elsewhere {
		t.Fatal("the client followed the redirect, token and all")
	}
}

func TestRequireOneTenant(t *testing.T) {
	token := func(env map[string]string) map[string]string {
		env["GALAXY_ALCHEMY_TOKEN_FILE"] = "/t"
		env["GALAXY_ALCHEMY_SERVER_URL"] = "http://alchemy"
		return env
	}
	for name, tc := range map[string]struct {
		env     map[string]string
		refused bool
	}{
		"no token file, any provider": {env: map[string]string{"AUTH_PROVIDER": "keycloak", "GALAXY_ALCHEMY_SERVER_URL": "http://alchemy"}},
		"token file, alchemy off":     {env: map[string]string{"AUTH_PROVIDER": "keycloak", "GALAXY_ALCHEMY_TOKEN_FILE": "/t"}},
		"authentication off":          {env: token(map[string]string{})},
		"proxy pinned to a tenant":    {env: token(map[string]string{"AUTH_PROVIDER": "proxy", "AUTH_PROXY_TENANT": "tenant-1"})},
		"proxy serving every tenant":  {refused: true, env: token(map[string]string{"AUTH_PROVIDER": "proxy"})},
		"keycloak":                    {refused: true, env: token(map[string]string{"AUTH_PROVIDER": "keycloak"})},
		"zitadel":                     {refused: true, env: token(map[string]string{"AUTH_PROVIDER": "zitadel"})},
	} {
		t.Run(name, func(t *testing.T) {
			err := RequireOneTenant(func(k string) string { return tc.env[k] })
			if (err != nil) != tc.refused {
				t.Fatalf("err = %v, refused want %v", err, tc.refused)
			}
		})
	}
}

// TestFromEnvTokenNeedsServerURL checks the token goes only to the API address
// the operator set, never to the UI address it would otherwise fall back to.
func TestFromEnvTokenNeedsServerURL(t *testing.T) {
	for name, tc := range map[string]struct {
		serverURL, uiURL, token string
		refused                 bool
	}{
		"token with the server URL":     {serverURL: "http://10.0.0.5:8780", token: "/t"},
		"token with only the UI URL":    {uiURL: "https://alchemy.example.com", token: "/t", refused: true},
		"no token with only the UI URL": {uiURL: "https://alchemy.example.com"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("GALAXY_ALCHEMY_SERVER_URL", tc.serverURL)
			t.Setenv("GALAXY_ALCHEMY_URL", tc.uiURL)
			t.Setenv("GALAXY_ALCHEMY_TOKEN_FILE", tc.token)
			if _, err := FromEnv(); (err != nil) != tc.refused {
				t.Fatalf("FromEnv err = %v, refused want %v", err, tc.refused)
			}
		})
	}
}
