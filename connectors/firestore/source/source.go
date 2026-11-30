// Package firestore reads Google Cloud Firestore documents through Filament's
// native source contracts. Each top-level collection is one resource and each
// document is one row.
package firestore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"

	"github.com/galaxy-io/filament"
)

// Source owns one run's Firestore client and incremental lookbacks.
type Source struct {
	settings  settings
	client    *firestore.Client
	lookbacks map[string]time.Duration
}

// New returns an unconfigured source.
func New() *Source { return &Source{} }

var (
	_ filament.Source          = (*Source)(nil)
	_ filament.LiveValidatable = (*Source)(nil)
	_ filament.Discoverable    = (*Source)(nil)
	_ filament.SchemaProvider  = (*Source)(nil)
	_ filament.Resumable       = (*Source)(nil)
	_ filament.ResumePlanner   = (*Source)(nil)

	_ filament.IncrementalPlanner   = (*Source)(nil)
	_ filament.CursorColumnProvider = (*Source)(nil)
)

// Validate checks configuration without making network requests.
func (s *Source) Validate(cfg filament.Config) error {
	_, err := parseSettings(cfg)
	return err
}

// Configure opens the Firestore client for the run.
func (s *Source) Configure(ctx context.Context, cfg filament.Config) error {
	set, err := parseSettings(cfg)
	if err != nil {
		return err
	}
	client, err := newClient(ctx, set)
	if err != nil {
		return err
	}
	s.settings, s.client = set, client
	return nil
}

// TestConnection opens a client and lists one collection, which needs the
// same read permission as extraction.
func (s *Source) TestConnection(ctx context.Context, cfg filament.Config) error {
	set, err := parseSettings(cfg)
	if err != nil {
		return err
	}
	client, err := newClient(ctx, set)
	if err != nil {
		return err
	}
	if _, err := client.Collections(ctx).Next(); err != nil && !errors.Is(err, iterator.Done) {
		return errors.Join(
			fmt.Errorf("firestore source: list collections in %s/%s: %w", set.projectID, set.databaseID, err),
			client.Close(),
		)
	}
	return client.Close()
}

// Teardown closes the Firestore client.
func (s *Source) Teardown(context.Context) error {
	if s.client == nil {
		return nil
	}
	err := s.client.Close()
	s.client = nil
	return err
}

// newClient opens a client for set. The SDK honors FIRESTORE_EMULATOR_HOST,
// which the integration tests use.
func newClient(ctx context.Context, set settings) (*firestore.Client, error) {
	var opts []option.ClientOption
	if len(set.credentials) > 0 {
		opts = append(opts, option.WithAuthCredentialsJSON(option.ServiceAccount, set.credentials))
	}
	client, err := firestore.NewClientWithDatabase(ctx, set.projectID, set.databaseID, opts...)
	if err != nil {
		return nil, fmt.Errorf("firestore source: open client: %w", err)
	}
	return client, nil
}
