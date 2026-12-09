package identity

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"
	latchkeyv1 "github.com/galaxy-io/latchkey/api/latchkey/v1"

	authv1 "github.com/galaxy-io/filament/api/auth/v1"
)

// Roles says where a tenant's roles live, for the providers that manage
// members and service accounts. ProviderRoles keeps them in the identity
// provider's grants. LatchkeyRoles leaves them to Latchkey and grants only
// MemberKey. The server picks one at startup.
type Roles interface {
	// RequireAdmin returns PermissionDenied unless c may manage the
	// tenant's members and service accounts.
	RequireAdmin(c Caller) error
	// CanManage is what ListMembers and ListServiceAccounts report as
	// can_manage for c.
	CanManage(c Caller) bool
	// Grant is the key a new member or service account is granted for role.
	// InvalidArgument when the role is needed and missing.
	Grant(role authv1.Role) (string, error)
	// SetRole is the key SetMemberRole grants for role. InvalidArgument when
	// the role is missing, FailedPrecondition when roles are not set here.
	SetRole(role authv1.Role) (string, error)
	// TenantCreated is called once admin, a person or service account who
	// was just granted Grant(ROLE_ADMIN), exists in a tenant, on every boot
	// for a bootstrap tenant. It must be safe to repeat.
	TenantCreated(ctx context.Context, admin Caller) error
}

// ProviderRoles are the identity provider's Admin, Creator and Viewer
// grants, enforced by filament itself.
type ProviderRoles struct{}

var _ Roles = ProviderRoles{}

// RequireAdmin allows a caller granted Admin.
func (ProviderRoles) RequireAdmin(c Caller) error {
	if !c.IsAdmin() {
		return connect.NewError(connect.CodePermissionDenied, errors.New("only admins can manage the team"))
	}
	return nil
}

// CanManage reports whether c is an Admin.
func (ProviderRoles) CanManage(c Caller) bool { return c.IsAdmin() }

// Grant is role's key.
func (ProviderRoles) Grant(role authv1.Role) (string, error) {
	key := RoleKey(role)
	if key == "" {
		return "", connect.NewError(connect.CodeInvalidArgument, errors.New("role is required"))
	}
	return key, nil
}

// SetRole is role's key, as for Grant.
func (r ProviderRoles) SetRole(role authv1.Role) (string, error) { return r.Grant(role) }

// TenantCreated does nothing: the admin's grant is the whole of it.
func (ProviderRoles) TenantCreated(context.Context, Caller) error { return nil }

// tenantTimeout bounds each EnsureTenant, which boot and sign-up wait on.
const tenantTimeout = 10 * time.Second

// TenantService provisions a tenant in Latchkey with its first Admin.
// latchkeyv1connect.TenantServiceClient satisfies it.
type TenantService interface {
	EnsureTenant(context.Context, *connect.Request[latchkeyv1.EnsureTenantRequest]) (*connect.Response[latchkeyv1.EnsureTenantResponse], error)
}

// LatchkeyRoles leave roles to Latchkey. The interceptor has already checked
// every request against Latchkey, so nothing is checked again here, and the
// identity provider grants only MemberKey.
type LatchkeyRoles struct {
	// Tenants is called as filament's own service, which owns its domain.
	Tenants TenantService
}

var _ Roles = LatchkeyRoles{}

// RequireAdmin allows everyone the interceptor let through.
func (LatchkeyRoles) RequireAdmin(Caller) error { return nil }

// CanManage is false: the UI asks CheckAccess instead.
func (LatchkeyRoles) CanManage(Caller) bool { return false }

// Grant is MemberKey, whatever role was asked for.
func (LatchkeyRoles) Grant(authv1.Role) (string, error) { return MemberKey, nil }

// SetRole refuses, since Latchkey holds the roles.
func (LatchkeyRoles) SetRole(authv1.Role) (string, error) {
	return "", connect.NewError(connect.CodeFailedPrecondition, errors.New("roles are managed in Latchkey"))
}

// TenantCreated makes admin the tenant's first Admin in Latchkey. A tenant
// Latchkey already has keeps its Admins.
func (r LatchkeyRoles) TenantCreated(ctx context.Context, admin Caller) error {
	ctx, cancel := context.WithTimeout(ctx, tenantTimeout)
	defer cancel()
	_, err := r.Tenants.EnsureTenant(ctx, connect.NewRequest(&latchkeyv1.EnsureTenantRequest{
		Tenant:     admin.TenantExternalID,
		FirstAdmin: admin.LatchkeySubject(),
	}))
	return err
}
