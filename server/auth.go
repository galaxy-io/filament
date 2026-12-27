package server

import (
	"context"

	"github.com/galaxy-io/modules/identity"

	"github.com/galaxy-io/filament"
)

// tenantFromContext returns the tenant the auth interceptor placed on ctx.
// Its absence is an authentication failure.
func tenantFromContext(ctx context.Context) (filament.TenantID, error) {
	tenant, err := identity.RequireTenant(ctx)
	return filament.TenantID(tenant), err
}

// directory resolves the identity provider's tenants and users onto
// filament's own rows for the auth interceptor.
type directory struct {
	store filament.DataStore
}

func (d directory) ResolveTenant(ctx context.Context, externalID, name string) (string, error) {
	tenant, err := d.store.ResolveTenant(ctx, externalID, name)
	return string(tenant), err
}

func (d directory) EnsureUser(ctx context.Context, tenant, userID string) (string, error) {
	user, err := d.store.EnsureUser(ctx, filament.TenantID(tenant), userID)
	return string(user), err
}

var _ identity.Directory = directory{}
