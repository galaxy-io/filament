package salesforce

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/oauth"
)

// Source owns one run's HTTP client + additional replication spec details
type Source struct {
	client        *client
	fields        map[string][]string
	replicateable bool
	queryable     bool
	now           func() time.Time
}

// New returns an unconfigured source.
func New() *Source { return &Source{} }

type apiVersion struct {
	Version string `json:"version"`
}

// checks that org supports specified API version
// https://developer.salesforce.com/docs/platform/api-rest/guide/dome-versions.html
func (c *client) checkVersion(ctx context.Context) error {
	var versions []apiVersion
	if err := c.request(ctx, "", http.MethodGet, "/services/data/", nil, &versions); err != nil {
		return err
	}
	for _, v := range versions {
		if v.Version == c.apiVersion {
			return nil
		}
	}
	return fmt.Errorf("salesforce source: this org does not support API version %s", c.apiVersion)
}

// validate client credentials for oauth client credentials flow
func validateClientCredentials(cfg filament.Config) error {
	if strings.TrimSpace(cfg.Secret("client_id")) == "" {
		return errors.New("salesforce source: client_id is required")
	}
	if strings.TrimSpace(cfg.Secret("client_secret")) == "" {
		return errors.New("salesforce source: client_secret is required")
	}
	return nil
}

func (s *Source) Validate(cfg filament.Config) error {
	switch method := cfg.String("auth_method"); method {
	case authClientCredentials, "":
		return validateClientCredentials(cfg)
	default:
		return fmt.Errorf("salesforce source: auth_method %q is not supported", method)
	}
}

// Configure creates the client. The first API request fetches the access token.
func (s *Source) Configure(_ context.Context, cfg filament.Config) error {
	domain := strings.TrimSpace(cfg.String("domain_name"))
	apiVersion := strings.TrimSpace(cfg.String("api_version"))
	baseURL := "https://" + domain

	auth, err := oauth.NewSource(oauth.Config{
		TokenURL:     baseURL + "/services/oauth2/token",
		ClientID:     cfg.Secret("client_id"),
		ClientSecret: cfg.Secret("client_secret"),
		GrantType:    oauth.ClientCredentials,
	}, nil)
	if err != nil {
		return err
	}

	s.client = newClient(baseURL, "v"+apiVersion, auth)
	s.fields = make(map[string][]string)
	return nil
}

// Extract reads the selected objects.
func (s *Source) Extract(_ context.Context, _ arrowbatch.Inlet, _ filament.ExtractOpts) error {
	return errors.New("salesforce source: extract is not implemented")
}

// Teardown releases idle HTTP connections.
func (s *Source) Teardown(context.Context) error {
	if s.client != nil {
		s.client.http.CloseIdleConnections()
		s.client = nil
	}
	return nil
}
