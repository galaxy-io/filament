// Package access connects the server to Latchkey per LATCHKEY_MODE: who
// decides access, and where roles live.
package access

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"golang.org/x/mod/semver"

	"github.com/galaxy-io/latchkey"
	"github.com/galaxy-io/latchkey/api/latchkey/v1/latchkeyv1connect"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/identity"
	"github.com/galaxy-io/filament/server"
	"github.com/galaxy-io/filament/version"
)

// Access is the server's side of Latchkey for one mode.
type Access struct {
	// Mode is LATCHKEY_MODE.
	Mode latchkey.Mode
	// Roles is where roles live: the identity provider's grants in off and
	// shadow mode, Latchkey in remote mode.
	Roles identity.Roles

	reg     *latchkey.Registration
	remote  *latchkey.Remote // nil in off mode
	domains latchkeyv1connect.DomainServiceClient
}

// getenv reads the environment with LATCHKEY_MODE defaulting to off, so an
// upgrade with an identity provider and no Latchkey keeps today's behavior.
func getenv(key string) string {
	if key == "LATCHKEY_MODE" {
		return cmp.Or(os.Getenv(key), "off")
	}
	return os.Getenv(key)
}

// FromEnv reads LATCHKEY_MODE and, in shadow and remote mode, LATCHKEY_ADDR
// and LATCHKEY_TOKEN_FILE, the token filament calls Latchkey with as its own
// service. Filament does not embed Latchkey, so embedded mode is refused.
func FromEnv() (*Access, error) {
	cfg, err := latchkey.ConfigFromEnv(getenv, os.Getenv("AUTH_PROVIDER") != "")
	if err != nil {
		return nil, err
	}
	reg, err := server.NewLatchkeyRegistration(registrationVersion(version.Version))
	if err != nil {
		return nil, err
	}
	a := &Access{Mode: cfg.Mode, Roles: identity.ProviderRoles{}, reg: reg}
	switch cfg.Mode {
	case latchkey.ModeOff:
		return a, nil
	case latchkey.ModeEmbedded:
		return nil, errors.New("LATCHKEY_MODE: filament does not embed Latchkey, so run the Latchkey service with remote")
	}
	path := os.Getenv("LATCHKEY_TOKEN_FILE")
	if path == "" {
		return nil, fmt.Errorf("LATCHKEY_TOKEN_FILE: must be set in %s mode", cfg.Mode)
	}
	if _, err := os.ReadFile(path); err != nil {
		return nil, fmt.Errorf("LATCHKEY_TOKEN_FILE: %w", err)
	}
	client := &http.Client{Transport: bearerFile{path: path, next: http.DefaultTransport}}
	a.remote = latchkey.NewRemote(client, cfg.Addr)
	a.domains = latchkeyv1connect.NewDomainServiceClient(client, cfg.Addr)
	if cfg.Mode == latchkey.ModeRemote {
		a.Roles = identity.LatchkeyRoles{Tenants: latchkeyv1connect.NewTenantServiceClient(client, cfg.Addr)}
	}
	return a, nil
}

// Start returns the server option that checks the API in a's mode. In
// shadow and remote mode it also starts two goroutines that stop when ctx
// ends: one registers filament's kinds, retrying until Latchkey accepts them,
// and one purges the bindings of deleted resources.
func (a *Access) Start(ctx context.Context, store filament.DataStore) (server.Option, error) {
	if a.remote == nil {
		ic, err := server.NewLatchkeyInterceptor(a.reg, latchkey.ModeOff, nil, nil, store)
		if err != nil {
			return nil, err
		}
		return server.WithLatchkey(ic, latchkey.ModeOff), nil
	}
	ic, err := server.NewLatchkeyInterceptor(a.reg, a.Mode, a.remote, a.remote, store)
	if err != nil {
		return nil, err
	}
	go a.reg.PushUntilDone(ctx, a.domains)
	go ic.Run(ctx)
	return server.WithLatchkey(ic, a.Mode), nil
}

// Ready is the server's readiness check. In remote mode the server is ready
// once Latchkey has filament's kinds, since until then its checks deny.
// Shadow mode never holds traffic back.
func (a *Access) Ready(context.Context) error {
	if a.Mode != latchkey.ModeRemote || a.reg.Ready() {
		return nil
	}
	return errors.New("latchkey has not accepted filament's kinds yet")
}

// registrationVersion is the build's version as Latchkey orders pushes by
// it, or 0.0.0 for a development build, which never overrides a release.
func registrationVersion(v string) string {
	if full := "v" + strings.TrimPrefix(v, "v"); semver.Canonical(full) == full {
		return v
	}
	return "0.0.0"
}

// bearerFile authenticates each request with the token in a file. It reads
// the file every time, since the platform rotates the token in place.
type bearerFile struct {
	path string
	next http.RoundTripper
}

// RoundTrip sends r with the file's token.
func (b bearerFile) RoundTrip(r *http.Request) (*http.Response, error) {
	token, err := os.ReadFile(b.path)
	if err != nil {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, fmt.Errorf("read LATCHKEY_TOKEN_FILE: %w", err)
	}
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	return b.next.RoundTrip(r)
}
