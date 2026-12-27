package identity

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/galaxy-io/modules/identity"
	"github.com/galaxy-io/modules/identity/proxy"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestProxyOptions(t *testing.T) {
	base := map[string]string{
		"AUTH_ISSUER":         "https://edge.example",
		"AUTH_PROXY_JWKS_URL": "https://edge.example/.well-known/jwks.json",
		"AUTH_PROXY_AUDIENCE": "filament",
		"AUTH_PROXY_TENANT":   "tenant-1",
	}
	env := func(overrides map[string]string) func(string) string {
		return func(name string) string {
			if v, ok := overrides[name]; ok {
				return v
			}
			return base[name]
		}
	}

	opts, err := proxyOptions(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	want := proxy.Options{
		Gateway:    proxy.Issuer{URL: "https://edge.example", Keys: "https://edge.example/.well-known/jwks.json"},
		Audience:   "filament",
		Tenant:     "tenant-1",
		Procedures: true,
	}
	if opts.Gateway != want.Gateway || opts.Audience != want.Audience || opts.Tenant != want.Tenant || opts.Procedures != want.Procedures || opts.Services != nil {
		t.Fatalf("proxyOptions = %+v, want %+v", opts, want)
	}

	if opts, err := proxyOptions(env(map[string]string{"AUTH_PROXY_PROCEDURES": "false"})); err != nil || opts.Procedures {
		t.Fatalf("AUTH_PROXY_PROCEDURES=false: Procedures %v, err %v", opts.Procedures, err)
	}
	if _, err := proxyOptions(env(map[string]string{"AUTH_PROXY_PROCEDURES": "sometimes"})); err == nil {
		t.Fatal("AUTH_PROXY_PROCEDURES=sometimes: want an error")
	}
	for _, name := range []string{"AUTH_ISSUER", "AUTH_PROXY_JWKS_URL", "AUTH_PROXY_AUDIENCE"} {
		_, err := proxyOptions(env(map[string]string{name: ""}))
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("without %s: err %v, want it named", name, err)
		}
	}

	services := map[string]string{
		"AUTH_PROXY_SERVICES_ISSUER":   "https://oidc.example/id/1",
		"AUTH_PROXY_SERVICES_JWKS_URL": "https://oidc.example/id/1/keys",
		"AUTH_PROXY_SERVICES_ALLOWED":  " system:serviceaccount:t1:data-lake, ,system:serviceaccount:t1:other,",
	}
	opts, err = proxyOptions(env(services))
	if err != nil {
		t.Fatal(err)
	}
	if opts.Services == nil || opts.Services.Issuer != (proxy.Issuer{URL: "https://oidc.example/id/1", Keys: "https://oidc.example/id/1/keys"}) ||
		strings.Join(opts.Services.Allowed, "|") != "system:serviceaccount:t1:data-lake|system:serviceaccount:t1:other" {
		t.Fatalf("Services = %+v", opts.Services)
	}
	for name := range services {
		partial := map[string]string{}
		for k, v := range services {
			partial[k] = v
		}
		partial[name] = ""
		if _, err := proxyOptions(env(partial)); err == nil {
			t.Errorf("without %s: want an error, the three are set together", name)
		}
	}
	if _, err := proxyOptions(env(map[string]string{
		"AUTH_PROXY_SERVICES_ISSUER": "https://oidc.example/id/1", "AUTH_PROXY_SERVICES_JWKS_URL": "https://oidc.example/id/1/keys", "AUTH_PROXY_SERVICES_ALLOWED": " , ",
	})); err == nil {
		t.Error("an allowed list with no subjects: want an error")
	}
}

// TestProxyServices sends workload tokens past the gateway, as a service in
// the deployment's namespace does, and checks only listed subjects get in.
func TestProxyServices(t *testing.T) {
	gateway(t)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keys := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: pub, KeyID: "w1", Algorithm: string(jose.EdDSA), Use: "sig"}}})
	}))
	t.Cleanup(keys.Close)
	const issuer = "https://oidc.example/id/1"
	t.Setenv("AUTH_PROXY_SERVICES_ISSUER", issuer)
	t.Setenv("AUTH_PROXY_SERVICES_JWKS_URL", keys.URL)
	t.Setenv("AUTH_PROXY_SERVICES_ALLOWED", "system:serviceaccount:tenant-1:data-lake")
	auth, err := FromEnv(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: jose.JSONWebKey{Key: priv, KeyID: "w1"}}, (&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		t.Fatal(err)
	}
	bearer := func(subject, audience string) http.Header {
		now := time.Now()
		raw, err := jwt.Signed(signer).Claims(jwt.Claims{
			Issuer: issuer, Subject: subject, Audience: jwt.Audience{audience},
			IssuedAt: jwt.NewNumericDate(now), Expiry: jwt.NewNumericDate(now.Add(time.Hour)),
		}).Serialize()
		if err != nil {
			t.Fatal(err)
		}
		return http.Header{"Authorization": {"Bearer " + raw}}
	}

	caller, err := auth.Authenticate(t.Context(), bearer("system:serviceaccount:tenant-1:data-lake", "filament"))
	if err != nil {
		t.Fatalf("listed workload: %v", err)
	}
	if caller.Service != "system:serviceaccount:tenant-1:data-lake" || caller.TenantExternalID != "tenant-1" || caller.UserID != "" {
		t.Fatalf("listed workload: caller %+v", caller)
	}
	for name, tc := range map[string]struct {
		header http.Header
		code   connect.Code
	}{
		"an unlisted workload": {bearer("system:serviceaccount:tenant-1:other", "filament"), connect.CodePermissionDenied},
		"another audience":     {bearer("system:serviceaccount:tenant-1:data-lake", "alchemy"), connect.CodeUnauthenticated},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := auth.Authenticate(t.Context(), tc.header)
			if connect.CodeOf(err) != tc.code {
				t.Fatalf("err %v, want %v", err, tc.code)
			}
		})
	}
}

// gateway serves a signing key set, points FromEnv's proxy variables at it
// and returns a function that signs an assertion with it.
func gateway(t *testing.T) func(audience, tenant, rpc string) string {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keys := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: pub, KeyID: "k1", Algorithm: string(jose.EdDSA), Use: "sig"}}})
	}))
	t.Cleanup(keys.Close)
	const issuer = "https://edge.example"
	t.Setenv("AUTH_PROVIDER", "proxy")
	t.Setenv("AUTH_ISSUER", issuer)
	t.Setenv("AUTH_PROXY_JWKS_URL", keys.URL)
	t.Setenv("AUTH_PROXY_AUDIENCE", "filament")
	t.Setenv("AUTH_PROXY_TENANT", "tenant-1")
	t.Setenv("AUTH_PROXY_PROCEDURES", "")
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: jose.JSONWebKey{Key: priv, KeyID: "k1"}}, (&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		t.Fatal(err)
	}
	return func(audience, tenant, rpc string) string {
		now := time.Now()
		raw, err := jwt.Signed(signer).Claims(jwt.Claims{
			Issuer:   issuer,
			Subject:  "user-1",
			Audience: jwt.Audience{audience},
			IssuedAt: jwt.NewNumericDate(now),
			Expiry:   jwt.NewNumericDate(now.Add(time.Minute)),
		}).Claims(map[string]any{"tenant": tenant, "rpc": rpc}).Serialize()
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
}

// TestProxyVerifiesAssertions runs FromEnv's proxy provider against a gateway
// that signs with its own key, so the variables reach the verifier as meant.
func TestProxyVerifiesAssertions(t *testing.T) {
	sign := gateway(t)
	auth, err := FromEnv(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	const procedure = "/ingestion.v1.IngestionService/ListPipelines"
	header := func(audience, tenant, rpc string) http.Header {
		return http.Header{proxy.AssertionHeader: {sign(audience, tenant, rpc)}}
	}
	ctx := proxy.WithProcedure(context.Background(), procedure)

	caller, err := auth.Authenticate(ctx, header("filament", "tenant-1", procedure))
	if err != nil {
		t.Fatalf("valid assertion: %v", err)
	}
	if caller.UserID != "user-1" || caller.TenantExternalID != "tenant-1" || caller.Service != "" {
		t.Fatalf("valid assertion: caller %+v", caller)
	}

	for name, tc := range map[string]struct {
		header http.Header
		code   connect.Code
	}{
		"another audience": {header("alchemy", "tenant-1", procedure), connect.CodeUnauthenticated},
		"another tenant":   {header("filament", "tenant-2", procedure), connect.CodePermissionDenied},
		"another procedure": {
			header("filament", "tenant-1", "/ingestion.v1.IngestionService/DeletePipeline"), connect.CodeUnauthenticated,
		},
		"no assertion": {http.Header{}, connect.CodeUnauthenticated},
		"the old gateway headers": {
			http.Header{"X-Forwarded-User": {"user-1"}, "X-Forwarded-Tenant": {"tenant-1"}}, connect.CodeUnauthenticated,
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := auth.Authenticate(ctx, tc.header)
			var cerr *connect.Error
			if !errors.As(err, &cerr) || cerr.Code() != tc.code {
				t.Fatalf("err %v, want %v", err, tc.code)
			}
		})
	}
}

// directory hands out ids without storing anything.
type directory struct{}

func (directory) ResolveTenant(_ context.Context, externalID, _ string) (string, error) {
	return "t-" + externalID, nil
}

func (directory) EnsureUser(_ context.Context, _, userID string) (string, error) {
	return "u-" + userID, nil
}

// TestProxyProcedureThroughConnect calls a real Connect handler behind the
// identity interceptor, so the procedure the proxy checks comes from Connect
// itself. Procedures is on by default, so without it every call is refused.
func TestProxyProcedureThroughConnect(t *testing.T) {
	sign := gateway(t)
	auth, err := FromEnv(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	const procedure = "/test.v1.Test/Ping"
	mux := http.NewServeMux()
	mux.Handle(procedure, connect.NewUnaryHandler(procedure,
		func(context.Context, *connect.Request[emptypb.Empty]) (*connect.Response[emptypb.Empty], error) {
			return connect.NewResponse(&emptypb.Empty{}), nil
		},
		connect.WithInterceptors(identity.NewInterceptor(auth, directory{}, "")),
	))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client := connect.NewClient[emptypb.Empty, emptypb.Empty](srv.Client(), srv.URL+procedure)
	call := func(rpc string) error {
		req := connect.NewRequest(&emptypb.Empty{})
		req.Header().Set(proxy.AssertionHeader, sign("filament", "tenant-1", rpc))
		_, err := client.CallUnary(t.Context(), req)
		return err
	}

	if err := call(procedure); err != nil {
		t.Fatalf("assertion for the procedure called: %v", err)
	}
	if err := call("/test.v1.Test/Other"); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("assertion for another procedure: err %v, want unauthenticated", err)
	}
}
