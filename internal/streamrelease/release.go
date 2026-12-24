// Package streamrelease drops the source-side consumers of retired replication
// streams, such as a Postgres replication slot that would otherwise retain WAL
// for good.
package streamrelease

import (
	"context"
	"errors"
	"fmt"

	"github.com/galaxy-io/filament"
)

// ErrCredentialsGone means the stream's source connection was deleted along
// with its secrets, so no later attempt can reach the source.
var ErrCredentialsGone = errors.New("source connection was deleted with its credentials")

// Store is what releasing needs from the datastore.
type Store interface {
	filament.ReplicationStreamReleaseStore
	LoadConnection(ctx context.Context, tenant filament.TenantID, id string) (filament.Connection, error)
}

// Releaser drops consumers through the worker, which carries the drivers.
type Releaser struct {
	Store  Store
	Worker filament.Worker
	// Config returns a connection's config with its secrets resolved.
	Config func(context.Context, filament.Connection) (map[string]any, error)
}

// Release drops a retired stream's consumer on its source and records it gone.
// It reports false for a source that keeps no consumers.
func (r Releaser) Release(ctx context.Context, stream filament.ReplicationStream) (bool, error) {
	connection, err := r.Store.LoadConnection(ctx, stream.Tenant, stream.SourceConnectionID)
	if err != nil {
		return false, fmt.Errorf("load source connection: %w", err)
	}
	released, err := r.cleanup(ctx, connection, stream)
	if err != nil {
		return false, err
	}
	if err := r.Store.MarkReplicationStreamCleaned(ctx, stream.ID); err != nil {
		return false, fmt.Errorf("record release: %w", err)
	}
	return released, nil
}

// KeepsConsumers reports whether a connector's streams hold consumers on the
// source. It asks with no config and no consumer name: a source that keeps
// none answers without them, and one that does rejects the missing config.
func (r Releaser) KeepsConsumers(ctx context.Context, connector string) (bool, error) {
	released, err := r.Worker.CleanupReplicationStream(ctx, connector, filament.NewConfig(nil), filament.ReplicationStream{})
	if errors.Is(err, filament.ErrConfigure) {
		return true, nil
	}
	return released, err
}

func (r Releaser) cleanup(ctx context.Context, connection filament.Connection, stream filament.ReplicationStream) (bool, error) {
	config, err := r.Config(ctx, connection)
	if err != nil {
		if connection.DeletedAt == 0 || !errors.Is(err, filament.ErrNotFound) {
			return false, fmt.Errorf("resolve source config: %w", err)
		}
		keeps, probeErr := r.KeepsConsumers(ctx, connection.Connector)
		switch {
		case probeErr != nil:
			return false, fmt.Errorf("release consumer: %w", probeErr)
		case keeps:
			return false, fmt.Errorf("%w: %w", ErrCredentialsGone, err)
		}
		return false, nil
	}
	released, err := r.Worker.CleanupReplicationStream(ctx, connection.Connector, filament.NewConfig(config), stream)
	if err != nil {
		return false, fmt.Errorf("release consumer: %w", err)
	}
	return released, nil
}
