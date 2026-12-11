package alchemy

import (
	"context"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/registry"
	"github.com/galaxy-io/filament/transform"
	"github.com/galaxy-io/filament/worker"
)

// Worker answers the live questions about an alchemy source in this process, which holds the function service
// and the caller's tenant, and leaves everything else to next.
func Worker(next filament.Worker, fns transform.FunctionService) filament.Worker {
	only := registry.NewSources()
	only.RegisterWithPreview(Name, false, func() filament.Source {
		source := New()
		source.UseFunctions(fns)
		return source
	})
	return routed{Worker: next, local: worker.Local(only, registry.NewSinks())}
}

type routed struct {
	filament.Worker
	local filament.Worker
}

func (r routed) TestConnection(ctx context.Context, ref filament.ConnectorRef, cfg filament.Config) error {
	if ref.Kind == filament.ConnectorKindSource && ref.Name == Name {
		return r.local.TestConnection(ctx, ref, cfg)
	}
	return r.Worker.TestConnection(ctx, ref, cfg)
}

func (r routed) Discover(ctx context.Context, source string, cfg filament.Config, opts filament.DiscoverOpts) ([]filament.Resource, error) {
	if source == Name {
		return r.local.Discover(ctx, source, cfg, opts)
	}
	return r.Worker.Discover(ctx, source, cfg, opts)
}

func (r routed) Inspect(ctx context.Context, source string, cfg filament.Config, resources []string) ([]filament.Inspection, error) {
	if source == Name {
		return r.local.Inspect(ctx, source, cfg, resources)
	}
	return r.Worker.Inspect(ctx, source, cfg, resources)
}
