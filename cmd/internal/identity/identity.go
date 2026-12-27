// Package identity selects the authentication provider.
package identity

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/galaxy-io/modules/identity"
	"github.com/galaxy-io/modules/identity/keycloak"
	"github.com/galaxy-io/modules/identity/proxy"
	"github.com/galaxy-io/modules/identity/zitadel"
)

// FromEnv selects the authenticator per AUTH_PROVIDER. Unset leaves filament
// unauthenticated: a nil authenticator is the disabled state, not an error.
// Every provider takes AUTH_ISSUER and AUTH_UI_ORIGIN, the origin the UI is
// served from; an https origin marks the session cookie Secure.
//
// AUTH_BOOTSTRAP_TENANT is converged on every boot. AUTH_BOOTSTRAP_ADMIN_EMAIL
// and AUTH_BOOTSTRAP_ADMIN_PASSWORD administer it and close sign-up:
// registration is refused. roles says where the providers that manage
// members keep their roles.
func FromEnv(ctx context.Context, roles identity.Roles) (identity.Authenticator, error) {
	switch provider := os.Getenv("AUTH_PROVIDER"); provider {
	case "":
		return nil, nil
	// Verifies the assertion an authenticating gateway signs for each call.
	// Sign-in happens at the gateway. See proxyOptions for the variables.
	case "proxy":
		opts, err := proxyOptions(os.Getenv)
		if err != nil {
			return nil, err
		}
		return proxy.New(ctx, opts)
	// The machine-user token in AUTH_PAT.
	case "zitadel":
		pat := os.Getenv("AUTH_PAT")
		if pat == "" {
			return nil, errors.New("identity: AUTH_PAT is required for AUTH_PROVIDER=zitadel")
		}
		return zitadel.New(ctx, zitadel.Options{
			App:      app,
			Issuer:   os.Getenv("AUTH_ISSUER"),
			PAT:      pat,
			UIOrigin: uiOrigin(),
			Bootstrap: zitadel.Bootstrap{
				Tenant:        os.Getenv("AUTH_BOOTSTRAP_TENANT"),
				AdminEmail:    os.Getenv("AUTH_BOOTSTRAP_ADMIN_EMAIL"),
				AdminPassword: os.Getenv("AUTH_BOOTSTRAP_ADMIN_PASSWORD"),
			},
			Roles: roles,
		})
	// AUTH_ISSUER is the realm URL and filament's client is AUTH_CLIENT_ID and
	// AUTH_CLIENT_SECRET. With the admin in AUTH_ADMIN_USERNAME and
	// AUTH_ADMIN_PASSWORD it creates the realm and client itself. The
	// bootstrap tenant also takes an admin service account in
	// AUTH_BOOTSTRAP_CLIENT_ID and AUTH_BOOTSTRAP_CLIENT_SECRET.
	case "keycloak":
		clientID, clientSecret := os.Getenv("AUTH_CLIENT_ID"), os.Getenv("AUTH_CLIENT_SECRET")
		if clientID == "" || clientSecret == "" {
			return nil, errors.New("identity: AUTH_CLIENT_ID and AUTH_CLIENT_SECRET are required for AUTH_PROVIDER=keycloak")
		}
		return keycloak.New(ctx, keycloak.Options{
			App:           app,
			Issuer:        os.Getenv("AUTH_ISSUER"),
			ClientID:      clientID,
			ClientSecret:  clientSecret,
			UIOrigin:      uiOrigin(),
			AdminUsername: os.Getenv("AUTH_ADMIN_USERNAME"),
			AdminPassword: os.Getenv("AUTH_ADMIN_PASSWORD"),
			Bootstrap: keycloak.Bootstrap{
				Tenant:        os.Getenv("AUTH_BOOTSTRAP_TENANT"),
				ClientID:      os.Getenv("AUTH_BOOTSTRAP_CLIENT_ID"),
				ClientSecret:  os.Getenv("AUTH_BOOTSTRAP_CLIENT_SECRET"),
				AdminEmail:    os.Getenv("AUTH_BOOTSTRAP_ADMIN_EMAIL"),
				AdminPassword: os.Getenv("AUTH_BOOTSTRAP_ADMIN_PASSWORD"),
			},
			Roles: roles,
		})
	default:
		return nil, fmt.Errorf("identity: unknown AUTH_PROVIDER %q (zitadel, keycloak, proxy)", provider)
	}
}

// proxyOptions reads the proxy provider's settings with getenv. AUTH_ISSUER
// is the gateway's issuer, AUTH_PROXY_JWKS_URL its signing keys and
// AUTH_PROXY_AUDIENCE the audience every assertion must carry, all required.
// AUTH_PROXY_TENANT, when set, pins the one tenant this deployment serves and
// refuses any other. AUTH_PROXY_PROCEDURES, true unless set to false, requires
// each assertion to name the procedure it is used for.
//
// Workloads that call directly, past the gateway, present a token from
// AUTH_PROXY_SERVICES_ISSUER, whose keys are at AUTH_PROXY_SERVICES_JWKS_URL,
// for one of the comma-separated subjects in AUTH_PROXY_SERVICES_ALLOWED. The
// three are set together or not at all.
func proxyOptions(getenv func(string) string) (proxy.Options, error) {
	opts := proxy.Options{
		Gateway:    proxy.Issuer{URL: getenv("AUTH_ISSUER"), Keys: getenv("AUTH_PROXY_JWKS_URL")},
		Audience:   getenv("AUTH_PROXY_AUDIENCE"),
		Tenant:     getenv("AUTH_PROXY_TENANT"),
		Procedures: true,
	}
	for _, name := range []string{"AUTH_ISSUER", "AUTH_PROXY_JWKS_URL", "AUTH_PROXY_AUDIENCE"} {
		if getenv(name) == "" {
			return proxy.Options{}, fmt.Errorf("identity: %s is required for AUTH_PROVIDER=proxy", name)
		}
	}
	if v := getenv("AUTH_PROXY_PROCEDURES"); v != "" {
		procedures, err := strconv.ParseBool(v)
		if err != nil {
			return proxy.Options{}, fmt.Errorf("identity: AUTH_PROXY_PROCEDURES: %w", err)
		}
		opts.Procedures = procedures
	}
	services, err := proxyServices(getenv)
	if err != nil {
		return proxy.Options{}, err
	}
	opts.Services = services
	return opts, nil
}

// proxyServices reads the direct callers proxyOptions describes, nil when
// none are configured.
func proxyServices(getenv func(string) string) (*proxy.Services, error) {
	issuer, keys, allowed := getenv("AUTH_PROXY_SERVICES_ISSUER"), getenv("AUTH_PROXY_SERVICES_JWKS_URL"), getenv("AUTH_PROXY_SERVICES_ALLOWED")
	if issuer == "" && keys == "" && allowed == "" {
		return nil, nil
	}
	var subjects []string
	for s := range strings.SplitSeq(allowed, ",") {
		if s = strings.TrimSpace(s); s != "" {
			subjects = append(subjects, s)
		}
	}
	if issuer == "" || keys == "" || len(subjects) == 0 {
		return nil, errors.New("identity: AUTH_PROXY_SERVICES_ISSUER, AUTH_PROXY_SERVICES_JWKS_URL and AUTH_PROXY_SERVICES_ALLOWED are set together")
	}
	return &proxy.Services{Issuer: proxy.Issuer{URL: issuer, Keys: keys}, Allowed: subjects}, nil
}

// app names filament to the providers, which derive the session cookie,
// stored attributes and project names from it.
const app = "filament"

func uiOrigin() string {
	if origin := os.Getenv("AUTH_UI_ORIGIN"); origin != "" {
		return origin
	}
	return "http://localhost:5173"
}
