// Package alchemy builds the alchemy client from ALCHEMY_* variables.
package alchemy

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/galaxy-io/filament"
	alchemysource "github.com/galaxy-io/filament/connectors/alchemy"
	"github.com/galaxy-io/filament/integrations/alchemy"
	"github.com/galaxy-io/filament/pipeline"
	"github.com/galaxy-io/filament/transform"
)

// Config is what a binary needs for the alchemy source and steps; Functions is nil, not a nil client, when disabled.
type Config struct {
	Client        *alchemy.Client
	Functions     transform.FunctionService
	FunctionBatch pipeline.FunctionBatch
}

// Worker answers live questions about alchemy sources in this process; disabled leaves next as it is.
func (c Config) Worker(next filament.Worker) filament.Worker {
	if c.Client == nil {
		return next
	}
	return alchemysource.Worker(next, c.Client)
}

// FromEnv reads GALAXY_ALCHEMY_SERVER_URL, else GALAXY_ALCHEMY_URL (neither
// disables alchemy), ALCHEMY_BATCH_MAX_BYTES and ALCHEMY_MAX_IN_FLIGHT. With
// GALAXY_ALCHEMY_TOKEN_FILE set, every call carries that file's token, such as
// a projected service account token Alchemy's proxy provider trusts.
func FromEnv() (Config, error) {
	url := cmp.Or(os.Getenv("GALAXY_ALCHEMY_SERVER_URL"), os.Getenv("GALAXY_ALCHEMY_URL"))
	if url == "" {
		return Config{}, nil
	}
	batch, err := batchFromEnv()
	if err != nil {
		return Config{}, err
	}
	transport := http.DefaultTransport
	if path := os.Getenv("GALAXY_ALCHEMY_TOKEN_FILE"); path != "" {
		if err := checkTokenURL(url); err != nil {
			return Config{}, err
		}
		transport = alchemy.BearerFile{Path: path, Base: transport}
	}
	httpClient := &http.Client{
		Transport: otelhttp.NewTransport(transport),
		// Alchemy never redirects, and following one would carry the token
		// to whatever host it names.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	client, err := alchemy.New(alchemy.Config{URL: url, HTTPClient: httpClient})
	if err != nil {
		return Config{}, err
	}
	return Config{Client: client, Functions: client, FunctionBatch: batch}, nil
}

// RequireOneTenant refuses GALAXY_ALCHEMY_TOKEN_FILE with Alchemy configured
// unless this deployment serves one tenant: authentication off, or
// AUTH_PROVIDER=proxy pinned by AUTH_PROXY_TENANT. Alchemy answers a token's caller in the one tenant it
// serves, so calls for any other tenant would land there. The server reads
// the authentication variables, so it checks this for every process.
func RequireOneTenant(getenv func(string) string) error {
	if getenv("GALAXY_ALCHEMY_TOKEN_FILE") == "" || cmp.Or(getenv("GALAXY_ALCHEMY_SERVER_URL"), getenv("GALAXY_ALCHEMY_URL")) == "" {
		return nil
	}
	switch provider := getenv("AUTH_PROVIDER"); {
	case provider == "":
		return nil
	case provider == "proxy" && getenv("AUTH_PROXY_TENANT") != "":
		return nil
	default:
		return errors.New("alchemy: GALAXY_ALCHEMY_TOKEN_FILE needs a deployment that serves one tenant: authentication off, or AUTH_PROVIDER=proxy with AUTH_PROXY_TENANT")
	}
}

func batchFromEnv() (pipeline.FunctionBatch, error) {
	var batch pipeline.FunctionBatch
	if v := os.Getenv("ALCHEMY_BATCH_MAX_BYTES"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 || n > alchemy.DefaultMaxPayloadBytes {
			return batch, fmt.Errorf("alchemy: ALCHEMY_BATCH_MAX_BYTES must be a byte count from 1 to %d, got %q", alchemy.DefaultMaxPayloadBytes, v)
		}
		batch.MaxBytes = n
	}
	if v := os.Getenv("ALCHEMY_MAX_IN_FLIGHT"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return batch, fmt.Errorf("alchemy: ALCHEMY_MAX_IN_FLIGHT must be a positive integer, got %q", v)
		}
		batch.MaxInFlight = n
	}
	return batch, nil
}
