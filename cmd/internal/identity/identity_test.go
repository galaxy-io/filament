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
	auth, err := FromEnv(t.Context())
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
	auth, err := FromEnv(t.Context())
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
