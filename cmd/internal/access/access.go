// Package access connects the server to Latchkey per LATCHKEY_MODE: who
// decides access, and where roles live.
package access

import (
	"cmp"
	"context"
	"os"
	"strings"

	"golang.org/x/mod/semver"

	"github.com/galaxy-io/latchkey"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/identity"
	"github.com/galaxy-io/filament/server"
	"github.com/galaxy-io/filament/version"
)

// Access is the server's side of Latchkey for one mode.
type Access struct {
	// Mode is LATCHKEY_MODE.
	Mode latchkey.Mode
	// Roles is where roles live: Latchkey in remote mode, the identity
	// provider's grants in off and shadow mode, which do not enforce. Shadow
	// still provisions tenants in Latchkey.
	Roles identity.Roles

	svc *latchkey.Service
}

// getenv reads the environment with LATCHKEY_MODE defaulting to off, so an
// identity provider with no Latchkey keeps today's behavior.
func getenv(key string) string {
	if key == "LATCHKEY_MODE" {
		return cmp.Or(os.Getenv(key), "off")
	}
	return os.Getenv(key)
}

// FromEnv reads LATCHKEY_MODE and, in shadow and remote mode, LATCHKEY_ADDR
// and LATCHKEY_TOKEN_FILE, as latchkey.ServiceFromEnv does. Filament does
// not embed Latchkey, so embedded mode is refused.
func FromEnv() (*Access, error) {
	reg, err := server.NewLatchkeyRegistration(registrationVersion(version.Version))
	if err != nil {
		return nil, err
	}
	svc, err := latchkey.ServiceFromEnv(reg, getenv, os.Getenv("AUTH_PROVIDER") != "")
	if err != nil {
		return nil, err
	}
	a := &Access{Mode: svc.Mode, svc: svc}
	switch svc.Mode {
	case latchkey.ModeRemote:
		a.Roles = identity.LatchkeyRoles{Tenants: svc.Tenants()}
	case latchkey.ModeShadow:
		// Shadow provisions tenants too, so its decisions match remote's.
		a.Roles = identity.ProviderRoles{Tenants: svc.Tenants()}
	default:
		a.Roles = identity.ProviderRoles{}
	}
	return a, nil
}

// Start returns the server option that checks the API in a's mode. It also
// starts two goroutines that stop when ctx ends: one registers filament's
// kinds until Latchkey accepts them, and one purges the bindings of deleted
// resources. In off mode both return at once.
func (a *Access) Start(ctx context.Context, store filament.DataStore) (server.Option, error) {
	ic, err := a.svc.Interceptor(server.LatchkeyCaller, server.LatchkeyOptions(store)...)
	if err != nil {
		return nil, err
	}
	go a.svc.Run(ctx)
	go ic.Run(ctx)
	return server.WithLatchkey(ic), nil
}

// Ready is the server's readiness check. In remote mode the server is ready
// once Latchkey has filament's kinds, since until then its checks deny.
func (a *Access) Ready(context.Context) error { return a.svc.Ready() }

// registrationVersion is the build's version as Latchkey orders pushes by
// it, or 0.0.0 for a development build, which never overrides a release.
func registrationVersion(v string) string {
	if full := "v" + strings.TrimPrefix(v, "v"); semver.Canonical(full) == full {
		return v
	}
	return "0.0.0"
}
