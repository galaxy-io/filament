package access

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/galaxy-io/latchkey"

	"github.com/galaxy-io/filament/identity"
)

func TestFromEnv(t *testing.T) {
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("t1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		env       map[string]string
		mode      latchkey.Mode
		latchkey  bool   // roles live in Latchkey
		provision bool   // new tenants are provisioned in Latchkey
		err       string // part of the error, when it fails
	}{
		"no identity provider": {env: map[string]string{}, mode: latchkey.ModeOff},
		"off":                  {env: map[string]string{"AUTH_PROVIDER": "zitadel", "LATCHKEY_MODE": "off"}, mode: latchkey.ModeOff},
		"unset with an identity provider": {
			env: map[string]string{"AUTH_PROVIDER": "zitadel"}, mode: latchkey.ModeOff,
		},
		"embedded": {
			env: map[string]string{"AUTH_PROVIDER": "zitadel", "LATCHKEY_MODE": "embedded"}, err: "embedded",
		},
		"remote with no token": {
			env: map[string]string{"AUTH_PROVIDER": "zitadel", "LATCHKEY_MODE": "remote", "LATCHKEY_ADDR": "http://latchkey"},
			err: "LATCHKEY_TOKEN_FILE",
		},
		"shadow keeps the provider's roles and provisions tenants": {
			env:  map[string]string{"AUTH_PROVIDER": "zitadel", "LATCHKEY_MODE": "shadow", "LATCHKEY_ADDR": "http://latchkey", "LATCHKEY_TOKEN_FILE": token},
			mode: latchkey.ModeShadow, provision: true,
		},
		"remote moves roles to Latchkey": {
			env:  map[string]string{"AUTH_PROVIDER": "proxy", "LATCHKEY_MODE": "remote", "LATCHKEY_ADDR": "http://latchkey", "LATCHKEY_TOKEN_FILE": token},
			mode: latchkey.ModeRemote, latchkey: true, provision: true,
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
			provider, _ := a.Roles.(identity.ProviderRoles)
			provisions := inLatchkey || provider.Tenants != nil
			if a.Mode != tc.mode || inLatchkey != tc.latchkey || provisions != tc.provision {
				t.Errorf("mode %v, roles %+v, want %v, Latchkey %v and provisioning %v", a.Mode, a.Roles, tc.mode, tc.latchkey, tc.provision)
			}
		})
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
