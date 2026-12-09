package access

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/galaxy-io/latchkey"

	"github.com/galaxy-io/filament/identity"
)

func tokenFile(t *testing.T, token string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestFromEnv(t *testing.T) {
	token := tokenFile(t, "t1")
	for name, tc := range map[string]struct {
		env      map[string]string
		mode     latchkey.Mode
		latchkey bool   // roles live in Latchkey
		err      string // part of the error, when it fails
	}{
		"no identity provider": {env: map[string]string{}, mode: latchkey.ModeOff},
		"off":                  {env: map[string]string{"AUTH_PROVIDER": "zitadel", "LATCHKEY_MODE": "off"}, mode: latchkey.ModeOff},
		"unset with an identity provider": {
			env: map[string]string{"AUTH_PROVIDER": "zitadel"}, mode: latchkey.ModeOff,
		},
		"embedded": {
			env: map[string]string{"AUTH_PROVIDER": "zitadel", "LATCHKEY_MODE": "embedded"}, err: "does not embed",
		},
		"remote with no token": {
			env: map[string]string{"AUTH_PROVIDER": "zitadel", "LATCHKEY_MODE": "remote", "LATCHKEY_ADDR": "http://latchkey"},
			err: "LATCHKEY_TOKEN_FILE",
		},
		"remote with a missing token file": {
			env: map[string]string{"AUTH_PROVIDER": "zitadel", "LATCHKEY_MODE": "remote", "LATCHKEY_ADDR": "http://latchkey", "LATCHKEY_TOKEN_FILE": filepath.Join(t.TempDir(), "none")},
			err: "LATCHKEY_TOKEN_FILE",
		},
		"shadow keeps the provider's roles": {
			env:  map[string]string{"AUTH_PROVIDER": "zitadel", "LATCHKEY_MODE": "shadow", "LATCHKEY_ADDR": "http://latchkey", "LATCHKEY_TOKEN_FILE": token},
			mode: latchkey.ModeShadow,
		},
		"remote moves roles to Latchkey": {
			env:  map[string]string{"AUTH_PROVIDER": "proxy", "LATCHKEY_MODE": "remote", "LATCHKEY_ADDR": "http://latchkey", "LATCHKEY_TOKEN_FILE": token},
			mode: latchkey.ModeRemote, latchkey: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, k := range []string{"AUTH_PROVIDER", "LATCHKEY_MODE", "LATCHKEY_ADDR", "LATCHKEY_TOKEN_FILE"} {
				t.Setenv(k, tc.env[k])
			}
			a, err := FromEnv()
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("FromEnv: %v, want an error naming %s", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			_, inLatchkey := a.Roles.(identity.LatchkeyRoles)
			if a.Mode != tc.mode || inLatchkey != tc.latchkey {
				t.Errorf("mode %v, roles %T, want %v and Latchkey %v", a.Mode, a.Roles, tc.mode, tc.latchkey)
			}
		})
	}
}

// Each request carries the file's token as it is now, since the platform
// rotates it in place.
func TestBearerFile(t *testing.T) {
	path := tokenFile(t, "first")
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("Authorization"))
	}))
	t.Cleanup(srv.Close)
	client := &http.Client{Transport: bearerFile{path: path, next: http.DefaultTransport}}
	get := func() error {
		resp, err := client.Get(srv.URL)
		if err == nil {
			_ = resp.Body.Close()
		}
		return err
	}
	if err := get(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := get(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"Bearer first", "Bearer second"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("Authorization = %v, want %v", got, want)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := get(); err == nil {
		t.Error("a missing token file sent the request")
	}
}

func TestRegistrationVersion(t *testing.T) {
	for in, want := range map[string]string{
		"1.4.2":       "1.4.2",
		"v1.4.2":      "v1.4.2",
		"v1.4.2-rc.1": "v1.4.2-rc.1",
		"v1.4":        "0.0.0",
		"1.4.2+build": "0.0.0",
		"dev":         "0.0.0",
		"":            "0.0.0",
	} {
		if got := registrationVersion(in); got != want {
			t.Errorf("registrationVersion(%q) = %q, want %q", in, got, want)
		}
	}
}
