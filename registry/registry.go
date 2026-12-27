// Package registry maps provider names to Source and Sink factories for per-run
// resolution. The dynamic-provider routing key (connector_name / sink_name) in a
// run request is looked up here to produce a fresh provider instance per run.
package registry

import (
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"sync"

	"github.com/galaxy-io/filament"
)

// ErrUnknownProvider is returned by Resolve when no factory is registered.
var ErrUnknownProvider = errors.New("registry: unknown provider")

type registration[P any] struct {
	factory   func() P
	isPreview bool
	isCustom  bool
}

type providerRegistry[P, S any] struct {
	kind       string
	mu         sync.RWMutex
	factories  map[string]registration[P]
	aliases    map[string]string
	specOf     func(P) S
	setPreview func(*S, bool)
	// contracts reports a capability the spec declares but the type does not
	// implement. Registration refuses it so spec readers never need the instance.
	contracts func(P) error
}

func newProviderRegistry[P, S any](
	kind string,
	specOf func(P) S,
	setPreview func(*S, bool),
	contracts func(P) error,
) *providerRegistry[P, S] {
	return &providerRegistry[P, S]{
		kind:       kind,
		factories:  make(map[string]registration[P]),
		aliases:    make(map[string]string),
		specOf:     specOf,
		setPreview: setPreview,
		contracts:  contracts,
	}
}

func (r *providerRegistry[P, S]) register(name string, isPreview bool, factory func() P) {
	if factory == nil {
		panic("registry: nil " + r.kind + " factory for " + name)
	}
	if r.contracts != nil {
		if err := r.contracts(factory()); err != nil {
			panic("registry: " + r.kind + " " + name + ": " + err.Error())
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.factories[name]; dup {
		panic("registry: " + r.kind + " already registered: " + name)
	}
	if _, dup := r.aliases[name]; dup {
		panic("registry: " + r.kind + " already registered: " + name)
	}
	r.factories[name] = registration[P]{factory: factory, isPreview: isPreview}
}

func (r *providerRegistry[P, S]) resolve(name string) (P, error) {
	r.mu.RLock()
	if target, ok := r.aliases[name]; ok {
		name = target
	}
	registration, ok := r.factories[name]
	r.mu.RUnlock()
	if !ok {
		var zero P
		return zero, fmt.Errorf("%w: %s %q", ErrUnknownProvider, r.kind, name)
	}
	return registration.factory(), nil
}

func (r *providerRegistry[P, S]) spec(name string) (S, error) {
	r.mu.RLock()
	if target, ok := r.aliases[name]; ok {
		name = target
	}
	registration, ok := r.factories[name]
	r.mu.RUnlock()
	if !ok {
		var zero S
		return zero, fmt.Errorf("%w: %s %q", ErrUnknownProvider, r.kind, name)
	}
	spec := r.specOf(registration.factory())
	r.setPreview(&spec, registration.isPreview)
	return spec, nil
}

func (r *providerRegistry[P, S]) specs() []S {
	registrations := r.snapshot()
	out := make([]S, len(registrations))
	for i, registration := range registrations {
		out[i] = r.specOf(registration.factory())
		r.setPreview(&out[i], registration.isPreview)
	}
	return out
}

// only copies into fresh what each name selects: the registration of that
// name, every name@version registration, and an alias of that name with its
// target. A versioned name or one that selects nothing is an error.
func (r *providerRegistry[P, S]) only(fresh *providerRegistry[P, S], names []string) error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, name := range names {
		if name == "" || strings.Contains(name, "@") {
			return fmt.Errorf("registry: %s %q is not an unversioned connector name", r.kind, name)
		}
		selected := false
		for registered, registration := range r.factories {
			if registered == name || strings.HasPrefix(registered, name+"@") {
				fresh.factories[registered] = registration
				selected = true
			}
		}
		if target, ok := r.aliases[name]; ok {
			fresh.aliases[name] = target
			fresh.factories[target] = r.factories[target]
			selected = true
		}
		if !selected {
			return fmt.Errorf("%w: %s %q", ErrUnknownProvider, r.kind, name)
		}
	}
	return nil
}

// configured copies every registration into fresh with a factory that passes
// each new provider through configure.
func (r *providerRegistry[P, S]) configured(fresh *providerRegistry[P, S], configure func(P)) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for name, registered := range r.factories {
		fresh.factories[name] = registration[P]{isPreview: registered.isPreview, isCustom: registered.isCustom, factory: func() P {
			provider := registered.factory()
			configure(provider)
			return provider
		}}
	}
	maps.Copy(fresh.aliases, r.aliases)
}

func (r *providerRegistry[P, S]) snapshot() []registration[P] {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.factories))
	for n := range r.factories {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]registration[P], len(names))
	for i, n := range names {
		out[i] = r.factories[n]
	}
	return out
}

// Sources is the source-provider registry.
type Sources struct {
	providers *providerRegistry[filament.Source, filament.ConnectorSpec]
}

// NewSources returns an empty source registry.
func NewSources() *Sources {
	return &Sources{providers: newProviderRegistry(
		"source",
		func(source filament.Source) filament.ConnectorSpec { return source.Spec() },
		func(spec *filament.ConnectorSpec, isPreview bool) { spec.IsPreview = isPreview },
		sourceContracts,
	)}
}

// sourceContracts requires a source that declares stream capabilities to
// implement the native stream session and planning contracts.
func sourceContracts(source filament.Source) error {
	if source.Spec().Stream == nil {
		return nil
	}
	if _, ok := source.(filament.StreamSource); !ok {
		return errors.New("declares stream capabilities but does not implement filament.StreamSource")
	}
	if _, ok := source.(filament.ReplicationStreamPlanner); !ok {
		return errors.New("declares stream capabilities but does not implement filament.ReplicationStreamPlanner")
	}
	return nil
}

var _ filament.SourceRegistry = (*Sources)(nil)

// WithOverrides returns an independent registry with additional concrete sources
// and replacement default aliases. It rejects concrete registration collisions
// and changes between concrete and alias registrations so existing pins retain
// their implementations. Unmentioned registrations are retained.
// Neither input is mutated, and source factories still produce fresh instances.
func (r *Sources) WithOverrides(overrides *Sources) (*Sources, error) {
	merged := NewSources()
	for i, sources := range []*Sources{r, overrides} {
		if sources == nil {
			return nil, errors.New("registry: nil source registry")
		}
		p := sources.providers
		p.mu.RLock()
		for name, registration := range p.factories {
			if _, concrete := merged.providers.factories[name]; concrete {
				p.mu.RUnlock()
				return nil, fmt.Errorf("registry: cannot replace concrete source %q; use a distinct connector name", name)
			}
			if _, alias := merged.providers.aliases[name]; alias {
				p.mu.RUnlock()
				return nil, fmt.Errorf("registry: cannot replace source alias %q with a concrete registration", name)
			}
			registration.isCustom = registration.isCustom || i == 1
			merged.providers.factories[name] = registration
		}
		for name, target := range p.aliases {
			if _, concrete := merged.providers.factories[name]; concrete {
				p.mu.RUnlock()
				return nil, fmt.Errorf("registry: cannot replace concrete source %q with an alias", name)
			}
			merged.providers.aliases[name] = target
		}
		p.mu.RUnlock()
	}
	for name, target := range merged.providers.aliases {
		if _, exists := merged.providers.factories[target]; !exists {
			return nil, fmt.Errorf("registry: override leaves source alias %q without concrete target %q", name, target)
		}
	}
	return merged, nil
}

// Only returns an independent registry holding the sources names select. A
// name keeps its alias and every name@version registration. The receiver is
// not mutated, and source factories still produce fresh instances.
func (r *Sources) Only(names []string) (*Sources, error) {
	only := NewSources()
	if err := r.providers.only(only.providers, names); err != nil {
		return nil, err
	}
	return only, nil
}

// Configured returns an independent registry whose sources each pass through
// configure when they are created, for a spec as well as for a run. The
// receiver is not mutated.
func (r *Sources) Configured(configure func(filament.Source)) *Sources {
	configured := NewSources()
	r.providers.configured(configured.providers, configure)
	return configured
}

// Register adds a factory under name. It panics on a nil factory or a duplicate
func (r *Sources) Register(name string, factory filament.SourceFactory) {
	r.RegisterWithPreview(name, true, factory)
}

// RegisterWithPreview adds a source factory and its catalog preview flag under
// name. It panics on a nil factory or a duplicate name.
func (r *Sources) RegisterWithPreview(name string, isPreview bool, factory filament.SourceFactory) {
	r.providers.register(name, isPreview, factory)
}

// RegisterAlias adds a lookup name for an existing concrete source registration.
// Aliases appear in Specs under their lookup names. Resolution preserves the
// target's concrete identity so new connections can pin the selected version.
// It panics on collisions or targets that are missing or themselves aliases.
func (r *Sources) RegisterAlias(name, target string) {
	p := r.providers
	p.mu.Lock()
	defer p.mu.Unlock()
	if name == "" {
		panic("registry: empty source alias")
	}
	if _, exists := p.factories[name]; exists {
		panic("registry: source already registered: " + name)
	}
	if _, exists := p.aliases[name]; exists {
		panic("registry: source already registered: " + name)
	}
	if _, exists := p.factories[target]; !exists {
		panic("registry: source alias target is not registered: " + target)
	}
	p.aliases[name] = target
}

// Resolve constructs a fresh source instance for name.
func (r *Sources) Resolve(name string) (filament.Source, error) {
	return r.providers.resolve(name)
}

// Spec returns one registered source's catalog spec with its preview flag.
func (r *Sources) Spec(name string) (filament.ConnectorSpec, error) {
	return r.providers.spec(name)
}

// Specs returns concrete sources and aliases, sorted by name. Alias specs keep
// their lookup names and expose AliasTarget so catalog consumers can distinguish
// aliases from concrete registrations and validate saved unversioned refs.
func (r *Sources) Specs() []filament.ConnectorSpec {
	p := r.providers
	p.mu.RLock()
	registrations := make(map[string]registration[filament.Source], len(p.factories)+len(p.aliases))
	aliases := make(map[string]string, len(p.aliases))
	for name, registration := range p.factories {
		registrations[name] = registration
	}
	for name, target := range p.aliases {
		registrations[name] = p.factories[target]
		aliases[name] = target
	}
	p.mu.RUnlock()

	names := make([]string, 0, len(registrations))
	for name := range registrations {
		names = append(names, name)
	}
	sort.Strings(names)
	specs := make([]filament.ConnectorSpec, 0, len(names))
	for _, name := range names {
		registration := registrations[name]
		spec := registration.factory().Spec()
		spec.Name = name
		spec.AliasTarget = aliases[name]
		spec.IsPreview = registration.isPreview
		spec.IsCustom = registration.isCustom
		specs = append(specs, spec)
	}
	return specs
}

// Sinks is the sink-provider registry.
type Sinks struct {
	providers *providerRegistry[filament.Sink, filament.SinkSpec]
}

// NewSinks returns an empty sink registry.
func NewSinks() *Sinks {
	return &Sinks{providers: newProviderRegistry(
		"sink",
		func(sink filament.Sink) filament.SinkSpec { return sink.Spec() },
		func(spec *filament.SinkSpec, isPreview bool) { spec.IsPreview = isPreview },
		sinkContracts,
	)}
}

var _ filament.SinkRegistry = (*Sinks)(nil)

// Only returns an independent registry holding the named sinks.
func (r *Sinks) Only(names []string) (*Sinks, error) {
	only := NewSinks()
	if err := r.providers.only(only.providers, names); err != nil {
		return nil, err
	}
	return only, nil
}

// Configured returns an independent registry whose sinks each pass through
// configure when they are created, for a spec as well as for a run.
func (r *Sinks) Configured(configure func(filament.Sink)) *Sinks {
	configured := NewSinks()
	r.providers.configured(configured.providers, configure)
	return configured
}

// Register adds a factory under name. Panics on nil factory or duplicate name.
func (r *Sinks) Register(name string, factory filament.SinkFactory) {
	r.RegisterWithPreview(name, true, factory)
}

// RegisterWithPreview adds a sink factory and its catalog preview flag under name.
// It panics on a nil factory, or a duplicate name.
func (r *Sinks) RegisterWithPreview(name string, isPreview bool, factory filament.SinkFactory) {
	r.providers.register(name, isPreview, factory)
}

// Resolve constructs a fresh sink instance for name.
func (r *Sinks) Resolve(name string) (filament.Sink, error) {
	return r.providers.resolve(name)
}

// Spec returns one registered sink's catalog spec with its preview flag.
func (r *Sinks) Spec(name string) (filament.SinkSpec, error) {
	return r.providers.spec(name)
}

// Specs returns every registered sink's spec, sorted by name.
func (r *Sinks) Specs() []filament.SinkSpec {
	return r.providers.specs()
}

func sinkContracts(s filament.Sink) error {
	if s.Spec().Capabilities.ReusableSession {
		if _, single := s.(interface{ SingleWriteOnly() }); single {
			return fmt.Errorf("reusable session capability requires repeatable write boundaries")
		}
	}
	return nil
}
