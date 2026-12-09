package server

import (
	"context"
	"errors"
	"sync"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/galaxy-io/latchkey"
	latchkeyv1 "github.com/galaxy-io/latchkey/api/latchkey/v1"

	"github.com/galaxy-io/filament"
	authv1 "github.com/galaxy-io/filament/api/auth/v1"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	metricsv1 "github.com/galaxy-io/filament/api/metrics/v1"
	"github.com/galaxy-io/filament/identity"
)

// Latchkey names Filament's domain and the kinds the server checks in code.
const (
	LatchkeyDomain = "filament"
	pipelineKind   = "filament.pipeline"
	// RunKind is the child kind whose parent RunParent resolves.
	RunKind = "filament.run"
)

// LatchkeyServices are the Connect services the server mounts. Each one is
// registered with Latchkey, so the interceptor checks every RPC they serve.
func LatchkeyServices() []protoreflect.ServiceDescriptor {
	return []protoreflect.ServiceDescriptor{
		ingestionv1.File_ingestion_v1_service_proto.Services().ByName("IngestionService"),
		metricsv1.File_metrics_v1_metrics_proto.Services().ByName("MetricsService"),
		authv1.File_auth_v1_service_proto.Services().ByName("AuthService"),
	}
}

// NewLatchkeyRegistration compiles the annotations on LatchkeyServices for
// the build's version. An error lists every wrong annotation, and the server
// refuses to start on one.
func NewLatchkeyRegistration(version string) (*latchkey.Registration, error) {
	return latchkey.NewRegistration(LatchkeyDomain, version, LatchkeyServices())
}

// NewLatchkeyInterceptor builds the interceptor for mode with filament's
// run parent resolver, which every mode needs. az and purger are nil in off
// mode.
func NewLatchkeyInterceptor(reg *latchkey.Registration, mode latchkey.Mode, az latchkey.Authorizer, purger latchkey.Purger, store filament.DataStore) (*latchkey.Interceptor, error) {
	opts := []latchkey.InterceptorOption{latchkey.WithParentResolver(RunKind, RunParent(store))}
	if purger != nil {
		opts = append(opts, latchkey.WithPurger(purger))
	}
	return reg.Interceptor(mode, az, LatchkeyCaller, opts...)
}

// offRegistration is compiled once, for every Server built without
// WithLatchkey.
var offRegistration = sync.OnceValues(func() (*latchkey.Registration, error) {
	return NewLatchkeyRegistration("0.0.0")
})

// offLatchkey checks nothing, for a Server built without WithLatchkey. It
// fails only on a wrong annotation, which TestLatchkeyRegistration catches,
// so it panics as regexp.MustCompile does.
func offLatchkey(store filament.DataStore) *latchkey.Interceptor {
	reg, err := offRegistration()
	if err != nil {
		panic(err)
	}
	ic, err := NewLatchkeyInterceptor(reg, latchkey.ModeOff, nil, nil, store)
	if err != nil {
		panic(err)
	}
	return ic
}

// LatchkeyCaller is the latchkey.CallerFunc for requests the auth
// interceptor admitted: the identity provider's tenant id, which Latchkey's
// tenants are provisioned by, and the caller's subject.
func LatchkeyCaller(ctx context.Context) (string, *latchkeyv1.Subject, bool) {
	c, ok := identity.CallerFrom(ctx)
	if !ok || c.TenantExternalID == "" {
		return "", nil, false
	}
	return c.TenantExternalID, c.LatchkeySubject(), true
}

// RunParent resolves a run to its pipeline, the parent its checks run on.
// It reads the run in the request's own tenant, so a run of another tenant
// resolves to nothing.
func RunParent(store filament.DataStore) latchkey.ParentResolver {
	return func(ctx context.Context, _, runID string) (string, error) {
		tenant, ok := identity.TenantFrom(ctx)
		if !ok {
			return "", errors.New("request tenant is unavailable")
		}
		state, err := store.LoadRun(ctx, tenant, filament.RunID(runID))
		if err != nil {
			return "", err
		}
		return state.Request.PipelineID, nil
	}
}

// CheckAccess answers for the caller's own access, so the UI can disable
// what the caller may not do.
func (a *Server) CheckAccess(ctx context.Context, req *connect.Request[ingestionv1.CheckAccessRequest]) (*connect.Response[ingestionv1.CheckAccessResponse], error) {
	in := req.Msg.GetChecks()
	checks := make([]latchkey.Check, len(in))
	for i, c := range in {
		checks[i] = latchkey.Check{Kind: c.GetKind(), Action: c.GetAction(), ResourceID: c.GetResourceId()}
	}
	allowed, err := a.latchkey.Allowed(ctx, checks)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&ingestionv1.CheckAccessResponse{Allowed: allowed, Enforced: a.enforced}), nil
}

// requireScheduleInvoke refuses a schedule on a pipeline being created unless
// the caller may invoke every pipeline, since a schedule runs it later. id is
// the pipeline's new id, which no binding names yet.
func (a *Server) requireScheduleInvoke(ctx context.Context, id string) error {
	allowed, err := a.latchkey.Allowed(ctx, []latchkey.Check{{Kind: pipelineKind, Action: latchkeyv1.Action_ACTION_INVOKE, ResourceID: id}})
	if err != nil {
		return err
	}
	if !allowed[0] {
		return connect.NewError(connect.CodePermissionDenied, errors.New("a schedule runs the pipeline, so it needs invoke on every pipeline"))
	}
	return nil
}
