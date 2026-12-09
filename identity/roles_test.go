package identity

import (
	"context"
	"errors"
	"slices"
	"testing"

	"connectrpc.com/connect"
	latchkeyv1 "github.com/galaxy-io/latchkey/api/latchkey/v1"

	authv1 "github.com/galaxy-io/filament/api/auth/v1"
)

func TestGranted(t *testing.T) {
	for name, tc := range map[string]struct {
		keys   []string
		roles  []authv1.Role
		signIn bool
	}{
		"nothing":        {},
		"a stranger key": {keys: []string{"owner"}},
		"a role":         {keys: []string{"viewer"}, roles: []authv1.Role{authv1.Role_ROLE_VIEWER}, signIn: true},
		"member alone":   {keys: []string{MemberKey}, signIn: true},
		"member and a role": {
			keys: []string{MemberKey, "admin"}, roles: []authv1.Role{authv1.Role_ROLE_ADMIN}, signIn: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			roles, signIn := Granted(tc.keys)
			if !slices.Equal(roles, tc.roles) || signIn != tc.signIn {
				t.Errorf("Granted(%v) = %v, %v, want %v, %v", tc.keys, roles, signIn, tc.roles, tc.signIn)
			}
		})
	}
}

func TestProviderRoles(t *testing.T) {
	var r ProviderRoles
	admin := Caller{Roles: []authv1.Role{authv1.Role_ROLE_ADMIN}}
	viewer := Caller{Roles: []authv1.Role{authv1.Role_ROLE_VIEWER}}
	if r.RequireAdmin(admin) != nil || !r.CanManage(admin) {
		t.Error("an Admin may not manage the team")
	}
	if connect.CodeOf(r.RequireAdmin(viewer)) != connect.CodePermissionDenied || r.CanManage(viewer) {
		t.Error("a Viewer may manage the team")
	}
	if key, err := r.Grant(authv1.Role_ROLE_CREATOR); key != "creator" || err != nil {
		t.Errorf("Grant(Creator) = %q, %v", key, err)
	}
	if _, err := r.Grant(authv1.Role_ROLE_UNSPECIFIED); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("Grant with no role: %v, want InvalidArgument", err)
	}
	if key, err := r.SetRole(authv1.Role_ROLE_VIEWER); key != "viewer" || err != nil {
		t.Errorf("SetRole(Viewer) = %q, %v", key, err)
	}
	if err := r.TenantCreated(t.Context(), admin); err != nil {
		t.Errorf("TenantCreated: %v", err)
	}
}

type tenants struct {
	got []*latchkeyv1.EnsureTenantRequest
	err error
}

func (f *tenants) EnsureTenant(_ context.Context, req *connect.Request[latchkeyv1.EnsureTenantRequest]) (*connect.Response[latchkeyv1.EnsureTenantResponse], error) {
	f.got = append(f.got, req.Msg)
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&latchkeyv1.EnsureTenantResponse{}), nil
}

// With Latchkey the identity provider only lets people in: every grant is
// member, nothing is checked here, roles are not set here and a new
// tenant's first admin becomes its Admin in Latchkey.
func TestLatchkeyRoles(t *testing.T) {
	f := &tenants{}
	r := LatchkeyRoles{Tenants: f}
	viewer := Caller{Roles: []authv1.Role{authv1.Role_ROLE_VIEWER}}
	if r.RequireAdmin(viewer) != nil {
		t.Error("RequireAdmin checked what the interceptor already did")
	}
	if r.CanManage(Caller{Roles: []authv1.Role{authv1.Role_ROLE_ADMIN}}) {
		t.Error("CanManage = true, but the UI asks CheckAccess")
	}
	for _, role := range []authv1.Role{authv1.Role_ROLE_UNSPECIFIED, authv1.Role_ROLE_ADMIN, authv1.Role_ROLE_VIEWER} {
		if key, err := r.Grant(role); key != MemberKey || err != nil {
			t.Errorf("Grant(%v) = %q, %v, want member", role, key, err)
		}
	}
	if _, err := r.SetRole(authv1.Role_ROLE_ADMIN); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("SetRole: %v, want FailedPrecondition", err)
	}

	if err := r.TenantCreated(t.Context(), Caller{TenantExternalID: "acme", UserID: "u1"}); err != nil {
		t.Fatal(err)
	}
	if err := r.TenantCreated(t.Context(), Caller{TenantExternalID: "acme", UserID: "m1", Machine: true}); err != nil {
		t.Fatal(err)
	}
	want := []string{"acme user u1", "acme service m1"}
	if len(f.got) != len(want) {
		t.Fatalf("%d EnsureTenant calls, want %d", len(f.got), len(want))
	}
	for i, req := range f.got {
		got := req.GetTenant() + " " + map[latchkeyv1.SubjectType]string{
			latchkeyv1.SubjectType_SUBJECT_TYPE_USER:    "user",
			latchkeyv1.SubjectType_SUBJECT_TYPE_SERVICE: "service",
		}[req.GetFirstAdmin().GetType()] + " " + req.GetFirstAdmin().GetId()
		if got != want[i] {
			t.Errorf("EnsureTenant %d = %s, want %v", i, got, want)
		}
	}
	f.err = errors.New("down")
	if err := r.TenantCreated(t.Context(), Caller{TenantExternalID: "acme", UserID: "u1"}); err == nil {
		t.Error("a failed EnsureTenant was not reported")
	}
}
