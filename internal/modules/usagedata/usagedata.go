// Package usagedata sends Filament's anonymous daily usage report through the
// shared usage module. It runs in the control plane or the standalone process,
// each a single process, so it keeps the last day sent in memory and takes no
// lease. A restart sends that day again, and the event's fixed ID makes
// PostHog count it once. Every field is listed in
// docs/pages/guides/deployment/usage-data.mdx.
package usagedata

import (
	"context"
	"log/slog"
	"time"

	"github.com/galaxy-io/modules/usage"

	"github.com/galaxy-io/modules/secret"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/eventbus/host"
	"github.com/galaxy-io/filament/module"
	"github.com/galaxy-io/filament/version"
)

// Module is the daily report timer.
type Module struct {
	process  string
	setup    Setup
	store    filament.UsageDataStore
	worker   filament.Worker
	reported string
}

// New returns an unmounted reporter for process, control-plane or
// standalone, which dispatches runs with dispatch.
func New(process, dispatch string) *Module {
	return &Module{process: process, setup: Setup{Dispatch: dispatch}}
}

var (
	_ module.Module = (*Module)(nil)
	_ usage.Store   = (*Module)(nil)
)

// Name identifies this module.
func (m *Module) Name() string { return "usagedata" }

// Subscriptions returns none; the reporter is timer-driven.
func (m *Module) Subscriptions() []host.Subscription { return nil }

// Mount captures the datastore and the worker, whose catalog names the
// connectors. A datastore without the usage capability leaves the module idle.
func (m *Module) Mount(_ context.Context, d module.Deps) error {
	m.store, _ = d.DataStore.(filament.UsageDataStore)
	m.worker = d.Worker
	m.setup.Datastore = datastoreName(d.DataStore)
	m.setup.Secrets = secretsName(d.Secrets)
	return nil
}

// Start reports any finished day now and then hourly, until ctx is cancelled.
// USAGE_DATA turns it off or into a log line.
func (m *Module) Start(ctx context.Context) {
	if m.store == nil || m.worker == nil {
		return
	}
	usage.New(usage.Config{
		Product: "filament",
		Version: version.Version,
		Process: m.process,
		Mode:    usage.ModeFromEnv(),
		Log:     slog.Default(),
	}, m, m.build).Start(ctx)
}

// LoadInstall returns the install row and the last day this process sent.
func (m *Module) LoadInstall(ctx context.Context) (usage.Install, error) {
	install, err := m.store.LoadUsageInstall(ctx)
	return usage.Install{ID: install.ID, CreatedAt: install.CreatedAt, ReportedOn: m.reported}, err
}

// ClaimDay always succeeds: one process sends the report.
func (m *Module) ClaimDay(context.Context, string, time.Time) (bool, error) { return true, nil }

// CompleteDay remembers day so the hourly tick does not send it again.
func (m *Module) CompleteDay(_ context.Context, day string) error {
	m.reported = day
	return nil
}

func (m *Module) build(ctx context.Context, _ usage.Install, day usage.Day) (any, error) {
	counts, err := m.store.CountUsage(ctx, day.Start, day.End)
	if err != nil {
		return nil, err
	}
	catalog, err := m.worker.Describe(ctx)
	if err != nil {
		return nil, err
	}
	return Build(counts, CatalogOf(catalog), m.setup), nil
}

func datastoreName(store filament.DataStore) string {
	if store == nil {
		return "none"
	}
	switch name := store.Name(); name {
	case "postgres", "sqlite":
		return name
	default:
		return "other"
	}
}

func secretsName(secrets secret.Secrets) string {
	if secrets == nil {
		return "none"
	}
	switch secrets.Name() {
	case "postgres", "sqlite":
		return "datastore"
	case "env", "local":
		return "local"
	case "aws-secrets-manager":
		return "aws"
	case "gcp-secret-manager":
		return "gcp"
	default:
		return "other"
	}
}
