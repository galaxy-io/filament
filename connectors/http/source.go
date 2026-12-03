package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apache/arrow-go/v18/arrow/decimal128"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/checkpoint"
	"github.com/galaxy-io/filament/connectors/http/internal/atomicwatermark"
	"github.com/galaxy-io/filament/connectors/http/internal/export"
	"github.com/galaxy-io/filament/connectors/http/internal/scalar"
	"github.com/galaxy-io/filament/connectors/http/internal/timestamps"
	"github.com/galaxy-io/filament/connectors/http/manifest"
	"github.com/galaxy-io/filament/connectors/http/pagination"
	"github.com/galaxy-io/filament/oauth"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/webhooks/stream"
)

const providerName = "httpapi"

var genericConfig = filament.ConfigSchema{Fields: []filament.ConfigField{
	{Name: "manifest_path", Type: filament.FieldString, Required: true, Scope: filament.ScopeConnection, Help: "Path to a v1 HTTP API connector manifest"},
}}

type selectorToken struct {
	Kind string `json:"kind,omitempty"`
	ID   string `json:"id"`
}

// Source adapts the manifest-driven HTTP connector to ingestion's source API.
type Source struct {
	// Link attaches webhook resources to the inbox. It is unused when the
	// manifest declares no webhooks.
	stream.Link
	oauthStore           oauth.Store
	connector            *Connector
	name                 string
	displayName          string
	description          string
	darkLogoURL          string
	lightLogoURL         string
	apiVersion           string
	registeredAPIVersion string
	config               filament.ConfigSchema
	embeddedManifest     *manifest.Manifest
	manifestErr          error
	dynamicResources     map[string]string
	// incrementalResources is populated by PlanIncremental for the resources in
	// the current run. It keeps durable watermark extraction distinct from
	// ordinary within-run pagination resume.
	incrementalResources map[string]manifest.IncrementalSpec
	incrementalLookbacks map[string]int
	// ingestionMode is how the configured connection reads the source.
	ingestionMode string
}

var (
	_ filament.Source               = (*Source)(nil)
	_ filament.Discoverable         = (*Source)(nil)
	_ filament.LiveValidatable      = (*Source)(nil)
	_ filament.Resumable            = (*Source)(nil)
	_ filament.ResumePlanner        = (*Source)(nil)
	_ filament.IncrementalPlanner   = (*Source)(nil)
	_ filament.ResourcePlanner      = (*Source)(nil)
	_ filament.SchemaProvider       = (*Source)(nil)
	_ filament.CursorColumnProvider = (*Source)(nil)
)

// New returns the generic manifest-path-configured HTTP source.
func New() *Source {
	return &Source{name: providerName, displayName: "HTTP API", config: genericConfig}
}

// NewManifest returns a Source whose identity, presentation metadata, and
// configuration schema are all declared by the embedded manifest.
func NewManifest(manifestData []byte) *Source {
	m, err := manifest.Parse(manifestData)
	if err != nil {
		return &Source{embeddedManifest: m, manifestErr: err}
	}
	return &Source{
		name: m.Name, displayName: m.DisplayName, description: m.Description,
		darkLogoURL: m.DarkLogoURL, lightLogoURL: m.LightLogoURL, apiVersion: m.APIVersion,
		config: configSchemaFromManifest(m), embeddedManifest: m,
	}
}

// Spec reports the source's capabilities and configuration surface.
func (s *Source) Spec() filament.ConnectorSpec {
	modes := []filament.ReadMode{filament.ModeFull}
	policies := []filament.IngestionType{
		filament.IngestionFullReplace,
		filament.IngestionFullUpsert,
		filament.IngestionFullAppend,
	}
	if s.canDeclareIncremental() {
		modes = append(modes, filament.ModeIncremental)
		policies = append(policies,
			filament.IngestionIncrementalAppend,
			filament.IngestionIncrementalUpsert,
		)
	}
	// A source that only receives webhooks has nothing to read on request,
	// so it advertises no bounded modes and the server offers only a stream.
	if m := s.webhookManifest(); m != nil && m.OnlyWebhooks() {
		modes, policies = nil, nil
	}
	version := s.registeredAPIVersion
	if version == "" {
		version = "1"
	}
	return filament.ConnectorSpec{
		Name:           s.name,
		DisplayName:    s.displayName,
		Description:    s.description,
		DarkLogoURL:    s.darkLogoURL,
		LightLogoURL:   s.lightLogoURL,
		Version:        version,
		APIVersion:     s.apiVersion,
		Modes:          modes,
		SourcePolicies: filament.SourcePolicies(policies...),
		Config:         s.config,
		Resources:      filament.ResourceCapabilities{Discoverable: true, PerResourceCursor: true},
		Webhook:        webhookSpec(s.webhookManifest()),
		Stream:         webhookStreamCapabilities(s.webhookManifest()),
	}
}

// canDeclareIncremental is optimistic for the generic manifest-path source,
// whose manifest is unavailable until configuration. Embedded connectors only
// advertise incremental mode when at least one resource actually declares a
// durable watermark.
func (s *Source) canDeclareIncremental() bool {
	if s.connector != nil && s.connector.manifest != nil {
		for _, resource := range s.connector.manifest.Resources {
			if resource.Incremental != nil {
				return true
			}
		}
		return false
	}
	if s.embeddedManifest == nil {
		// A nil manifest with no parse error is the generic manifest-path source.
		// Its capabilities are unknown until it is configured.
		if s.manifestErr != nil {
			return false
		}
		return true
	}
	for _, resource := range s.embeddedManifest.Resources {
		if resource.Incremental != nil {
			return true
		}
	}
	return false
}

// Validate checks that all required config fields are present and non-empty.
func (s *Source) Validate(cfg filament.Config) error {
	if s.manifestErr != nil {
		return fmt.Errorf("%s source: parse manifest: %w", s.name, s.manifestErr)
	}
	for _, field := range s.config.Fields {
		if condition := field.VisibleWhen; condition != nil {
			value := cfg.String(condition.Field)
			if !cfg.Has(condition.Field) {
				for _, controller := range s.config.Fields {
					if controller.Name == condition.Field {
						value, _ = controller.Default.(string)
						break
					}
				}
			}
			if !slices.Contains(condition.Values, value) {
				continue
			}
		}
		if field.Type == filament.FieldEnum && cfg.Has(field.Name) {
			found := false
			for _, option := range field.Enum {
				if cfg.String(field.Name) == option.Value {
					found = true
					break
				}
			}
			if !found {
				return fmt.Errorf("%s source: invalid value for %s", s.name, field.Name)
			}
		}
		if field.Required && !cfg.Has(field.Name) {
			return fmt.Errorf("%s source: %s is required", s.name, field.Name)
		}
		if field.Required && field.Type == filament.FieldString && cfg.String(field.Name) == "" {
			return fmt.Errorf("%s source: %s is required", s.name, field.Name)
		}
		if field.Required && field.Type == filament.FieldSecret && cfg.Secret(field.Name) == "" {
			return fmt.Errorf("%s source: %s is required", s.name, field.Name)
		}
		if field.Required && field.Type == filament.FieldList && listLen(cfg.Raw()[field.Name]) == 0 {
			return fmt.Errorf("%s source: %s is required", s.name, field.Name)
		}
	}
	if s.embeddedManifest != nil && s.ingestion(cfg) != filament.IngestionWebhooks {
		creds := credentialsFromConfig(cfg, s.embeddedManifest.Config)
		if err := s.validateConfigConstraints(creds); err != nil {
			return err
		}
		_, err := buildAuth(s.embeddedManifest.Connection.Auth, credentialsFromConfig(cfg, s.embeddedManifest.Config), processEnvironment())
		return err
	}
	return nil
}

func (s *Source) validateConfigConstraints(creds map[string]string) error {
	for name, spec := range s.embeddedManifest.Config {
		value := creds[name]
		if value == "" {
			continue
		}
		if spec.Pattern != "" {
			match, err := regexp.MatchString(spec.Pattern, value)
			if err != nil || !match {
				return fmt.Errorf("%s source: invalid %s", s.name, name)
			}
		}
		if spec.Format == "date" {
			if _, err := time.Parse(time.DateOnly, value); err != nil {
				return fmt.Errorf("%s must be YYYY-MM-DD", name)
			}
		}
		if spec.Minimum != nil || spec.Maximum != nil {
			n, err := strconv.Atoi(value)
			if err != nil || (spec.Minimum != nil && n < *spec.Minimum) || (spec.Maximum != nil && n > *spec.Maximum) {
				return fmt.Errorf("%s is outside its allowed range", name)
			}
		}
		for _, required := range spec.Requires {
			if creds[required] == "" {
				return fmt.Errorf("%s requires %s", name, required)
			}
		}
		if spec.Before != "" && creds[spec.Before] != "" && value >= creds[spec.Before] {
			return fmt.Errorf("%s must precede %s", name, spec.Before)
		}
	}
	return nil
}

func listLen(value any) int {
	switch value := value.(type) {
	case []string:
		return len(value)
	case []any:
		return len(value)
	case string: // Backward compatibility for previously comma-separated values.
		count := 0
		for _, item := range strings.Split(value, ",") {
			if strings.TrimSpace(item) != "" {
				count++
			}
		}
		return count
	default:
		return 0
	}
}

func configSchemaFromManifest(m *manifest.Manifest) filament.ConfigSchema {
	names := make([]string, 0, len(m.Config))
	for name := range m.Config {
		names = append(names, name)
	}
	sort.Strings(names)
	sort.SliceStable(names, func(i, j int) bool {
		left, right := m.Config[names[i]].Order, m.Config[names[j]].Order
		if left == 0 || right == 0 {
			return left != 0 && right == 0
		}
		return left < right
	})
	controllers := map[string]bool{}
	for _, spec := range m.Config {
		if spec.VisibleWhen != nil {
			controllers[spec.VisibleWhen.Field] = true
		}
	}
	// Put selectors before their dependents so form defaults and visibility
	// resolve in one pass, as they do for native connectors.
	sort.SliceStable(names, func(i, j int) bool { return controllers[names[i]] && !controllers[names[j]] })
	fields := make([]filament.ConfigField, 0, len(names))
	for _, name := range names {
		spec := m.Config[name]
		fieldType := filament.FieldString
		switch spec.Type {
		case "int":
			fieldType = filament.FieldInt
		case "bool":
			fieldType = filament.FieldBool
		case "duration":
			fieldType = filament.FieldDuration
		case "enum":
			fieldType = filament.FieldEnum
		case "object":
			fieldType = filament.FieldObject
		case "list":
			fieldType = filament.FieldList
		case "secret":
			fieldType = filament.FieldSecret
		}
		scope := filament.ScopeConnection
		if spec.Scope == "pipeline" {
			scope = filament.ScopePipeline
		}
		options := make([]filament.EnumOption, len(spec.Enum))
		for i, value := range spec.Enum {
			label := spec.EnumLabels[value]
			if label == "" {
				label = value
			}
			options[i] = filament.EnumOption{Value: value, Label: label}
		}
		var visibleWhen *filament.FieldCondition
		switch {
		case spec.VisibleWhen != nil:
			visibleWhen = &filament.FieldCondition{Field: spec.VisibleWhen.Field, Values: append([]string(nil), spec.VisibleWhen.Values...)}
		case m.Webhook != nil && !m.OnlyWebhooks() && scope == filament.ScopeConnection:
			// A pipeline-scoped field cannot see the connection's ingestion
			// choice. It configures API resources, which a webhook-only
			// connection does not offer.
			condition := apiVisibleWhen
			condition.Values = slices.Clone(condition.Values)
			visibleWhen = &condition
		}
		fields = append(fields, filament.ConfigField{
			Name: name, Type: fieldType, Required: spec.Required, Default: spec.Default,
			Enum: options, Help: spec.Help, Scope: scope, Secret: spec.Type == "secret", VisibleWhen: visibleWhen,
		})
	}
	if m.Webhook != nil && !m.OnlyWebhooks() {
		// The ingestion field controls every other field, so it comes first.
		fields = append([]filament.ConfigField{ingestionField(m)}, fields...)
	}
	return filament.ConfigSchema{Fields: fields}
}

// Configure validates cfg and builds the underlying connector.
func (s *Source) Configure(ctx context.Context, cfg filament.Config) error {
	if err := s.Validate(cfg); err != nil {
		return err
	}
	c, err := s.connectorForConfig(cfg)
	if err != nil {
		return err
	}
	if err := c.Validate(); err != nil {
		return fmt.Errorf("httpapi source: validate connector: %w", err)
	}
	s.ingestionMode = s.ingestion(cfg)
	// A webhook-only connection makes no requests and has no API
	// credentials to build a client from. Deliveries need only the manifest.
	if s.ingestionMode != filament.IngestionWebhooks {
		if err := c.Configure(ctx); err != nil {
			return fmt.Errorf("httpapi source: configure connector: %w", err)
		}
	}
	s.connector = c
	return nil
}

// TestConnection builds the manifest connector and performs a single,
// authenticated API request without extracting or persisting any records.
func (s *Source) TestConnection(ctx context.Context, cfg filament.Config) error {
	if err := s.Validate(cfg); err != nil {
		return err
	}
	// Deliveries are authenticated by their signatures, not by a request.
	if s.ingestion(cfg) == filament.IngestionWebhooks {
		return nil
	}
	c, err := s.connectorForConfig(cfg)
	if err != nil {
		return err
	}
	if err := c.Configure(ctx); err != nil {
		return fmt.Errorf("%s source: configure connection probe: %w", s.name, err)
	}
	defer func() { _ = c.Teardown(ctx) }()
	if field, _ := s.OAuthRefreshConfig(cfg); field != "" && s.oauthStore == nil {
		return nil
	}
	if err := c.TestConnection(ctx); err != nil {
		return fmt.Errorf("%s source: %w", s.name, err)
	}
	return nil
}

func (s *Source) connectorForConfig(cfg filament.Config) (*Connector, error) {
	c := &Connector{oauthStore: s.oauthStore}
	if s.manifestErr != nil {
		return nil, fmt.Errorf("%s source: parse manifest: %w", s.name, s.manifestErr)
	}
	parsed := s.embeddedManifest
	if parsed == nil {
		path := cfg.String("manifest_path")
		var err error
		parsed, err = manifest.Load(path)
		if err != nil {
			return nil, fmt.Errorf("%s source: load manifest: %w", s.name, err)
		}
		// Only a catalog manifest receives webhooks, so this one could
		// neither read nor stream anything.
		if parsed.OnlyWebhooks() {
			return nil, fmt.Errorf("%s source: %s has only webhook resources, which only a catalog manifest can receive", s.name, path)
		}
		c.SetManifestPath(path)
	}
	c.SetManifest(parsed)
	c.SetCredentials(credentialsFromConfig(cfg, parsed.Config))
	return c, nil
}

// Discover enumerates selectable resources, falling back to the manifest's
// static resource list when the manifest declares no discovery spec.
func (s *Source) Discover(ctx context.Context, opts filament.DiscoverOpts) (filament.DiscoverResult, error) {
	switch s.ingestionMode {
	case filament.IngestionWebhooks:
		return filament.DiscoverResult{Resources: s.webhookResources(ctx, s.webhookManifest())}, nil
	case filament.IngestionBoth:
		res, err := s.discover(ctx, opts)
		if err != nil {
			return res, err
		}
		res.Resources = append(res.Resources, s.webhookResources(ctx, s.webhookManifest())...)
		return res, nil
	}
	return s.discover(ctx, opts)
}

func (s *Source) discover(ctx context.Context, _ filament.DiscoverOpts) (filament.DiscoverResult, error) {
	if s.connector == nil || s.connector.manifest == nil {
		return filament.DiscoverResult{}, fmt.Errorf("httpapi source: discover before configure")
	}
	res, err := s.connector.Discover(ctx)
	if err != nil {
		return filament.DiscoverResult{}, err
	}
	if len(res.Resources) == 0 {
		staticResources := listableResources(s.connector.manifest.Resources)
		if include := s.connector.manifest.Discovery.Include; len(include) > 0 {
			byName := make(map[string]manifest.Resource, len(staticResources))
			for _, resource := range staticResources {
				byName[resource.Name] = resource
			}
			staticResources = make([]manifest.Resource, 0, len(include))
			for _, name := range include {
				if resource, ok := byName[name]; ok {
					staticResources = append(staticResources, resource)
				}
			}
		}
		out := make([]filament.Resource, 0, len(staticResources))
		for _, r := range staticResources {
			schema, _ := s.Schema(ctx, r.Name)
			var metadata map[string]string
			if defaults := s.connector.manifest.Discovery.DefaultResources; defaults != nil {
				metadata = map[string]string{"default_resources": strconv.FormatBool(slices.Contains(defaults, r.Name))}
			}
			out = append(out, filament.Resource{
				Name:       r.Name,
				Selector:   r.Name,
				Selectable: true,
				PrimaryKey: append([]string(nil), r.PrimaryKey...),
				Schema:     &schema,
				Metadata:   metadata,
			})
		}
		return filament.DiscoverResult{Resources: out}, nil
	}
	return res, nil
}

// Extract runs a full extraction into sink.
func (s *Source) Extract(ctx context.Context, sink arrowbatch.Inlet, opts filament.ExtractOpts) error {
	s.incrementalResources = nil
	s.incrementalLookbacks = nil
	return s.extract(ctx, sink, opts, nil, nil, nil)
}

// ExtractFrom resumes extraction from per-resource keyset checkpoints,
// decoding them into resume cursors and watermarks.
func (s *Source) ExtractFrom(ctx context.Context, sink arrowbatch.Inlet, opts filament.ExtractOpts, prev map[string]filament.Checkpoint) error {
	resumeExports := make(map[string]string)
	resumeStates := make(map[string]pagination.State, len(prev))
	resumeWatermarks := make(map[string]map[string]string, len(prev))
	for resource, cp := range prev {
		ks, ok := checkpoint.ParseKeyset(cp)
		if res, found := s.manifestResource(resource); found && res.Mode == "export" {
			if export.Scoped(res) {
				inc := ks.Mode == checkpoint.ModeIncremental
				if _, err := s.exportPlanState(res, cp, inc); err != nil {
					return err
				}
				if inc && (res.Incremental == nil || s.incrementalResources[resource].CursorField == "") {
					return fmt.Errorf("export %s requires incremental planning before extraction", resource)
				}
			} else if !ok || ks.Mode != checkpoint.ModeKeyset || !slices.Equal(ks.Cols, []string{"export_state"}) || len(ks.Shards) != 1 {
				return fmt.Errorf("export %s: incompatible checkpoint", resource)
			}
		}
		if !ok || len(ks.Shards) == 0 || len(ks.Shards[0].Key) == 0 {
			continue
		}
		key := ks.Shards[0].Key
		if res, ok := s.manifestResource(resource); ok && res.Mode == "export" {
			resumeExports[resource] = key[0]
			continue
		}
		if ks.Mode == checkpoint.ModeIncremental {
			for i, checkpointKey := range ks.Cols {
				if i >= len(key) || key[i] == "" {
					continue
				}
				if resumeWatermarks[resource] == nil {
					resumeWatermarks[resource] = map[string]string{}
				}
				resumeWatermarks[resource][checkpointKey] = key[i]
			}
			continue
		}
		state, err := pagination.ResumeFrom(key[0])
		if err != nil {
			return fmt.Errorf("httpapi source: resume %q: %w", resource, err)
		}
		resumeStates[resource] = state
		for i, checkpointKey := range ks.Cols[1:] {
			if i+1 >= len(key) || key[i+1] == "" {
				continue
			}
			if resumeWatermarks[resource] == nil {
				resumeWatermarks[resource] = map[string]string{}
			}
			resumeWatermarks[resource][checkpointKey] = key[i+1]
		}
	}
	return s.extract(ctx, sink, opts, resumeStates, resumeWatermarks, resumeExports)
}

// PlanResources resolves requested resources and selectors to manifest resource names.
func (s *Source) PlanResources(_ context.Context, resources, selectors []string) ([]string, error) {
	if s.connector == nil || s.connector.manifest == nil {
		return nil, fmt.Errorf("httpapi source: plan resources before configure")
	}
	if s.connector.manifest.Discovery.Mode == "static" {
		selected := append(slices.Clone(resources), selectors...)
		if len(selected) == 0 {
			selected = slices.Clone(s.connector.manifest.Discovery.DefaultResources)
		}
		if selected != nil {
			slices.Sort(selected)
			selected = slices.Compact(selected)
			for _, name := range selected {
				res, ok := s.manifestResource(name)
				if !ok || res.CaptureOnly {
					return nil, fmt.Errorf("unknown resource %q", name)
				}
				for _, field := range res.RequiredConfig {
					if strings.TrimSpace(s.connector.creds[field]) == "" {
						return nil, fmt.Errorf("%s requires %s", name, field)
					}
				}
			}
			return selected, nil
		}
	}
	planned, err := s.planResources(resources, selectors)
	if err != nil {
		return nil, err
	}
	if len(resources) == 0 && len(selectors) == 0 && s.connector.manifest.Discovery.DefaultResources != nil {
		planned = slices.Clone(s.connector.manifest.Discovery.DefaultResources)
	}
	for _, name := range planned {
		if res, ok := s.manifestResource(s.baseResourceName(name)); ok {
			for _, field := range res.RequiredConfig {
				if strings.TrimSpace(s.connector.creds[field]) == "" {
					return nil, fmt.Errorf("%s requires %s", name, field)
				}
			}
		}
	}
	return planned, nil
}

// PlanResume builds per-resource pagination checkpoints for a full read.
// Durable watermarks belong exclusively to PlanIncremental.
func (s *Source) PlanResume(_ context.Context, resources []string, prev map[string]filament.Checkpoint) (map[string]filament.Checkpoint, error) {
	if s.connector == nil || s.connector.manifest == nil {
		return nil, fmt.Errorf("httpapi source: plan resume before configure")
	}
	resources, err := s.planResources(resources, nil)
	if err != nil {
		return nil, err
	}
	plan := make(map[string]filament.Checkpoint, len(resources))
	for _, resource := range resources {
		if res, ok := s.manifestResource(resource); ok && res.RestartOnResume {
			continue
		}
		if res, ok := s.manifestResource(resource); ok && export.Scoped(res) {
			state, err := s.exportPlanState(res, prev[resource], false)
			if err != nil {
				return nil, err
			}
			cp, err := export.Checkpoint(resource, state)
			if err != nil {
				return nil, err
			}
			plan[resource] = cp
			continue
		}
		cols := []string{"pagination_state"}
		if res, ok := s.manifestResource(resource); ok && res.Mode == "export" {
			cols = []string{"export_state"}
		}
		if cols[0] == "export_state" {
			if previous, exists := prev[resource]; exists {
				previousState, valid := checkpoint.ParseKeyset(previous)
				if !valid || previousState.Mode == checkpoint.ModeIncremental || !slices.Equal(previousState.Cols, cols) || len(previousState.Shards) != 1 {
					return nil, fmt.Errorf("export %s: incompatible checkpoint", resource)
				}
			}
		}
		types := make([]string, len(cols))
		for i := range types {
			types[i] = "string"
		}
		if ks, ok := checkpoint.ParseKeyset(prev[resource]); ok && len(ks.Shards) > 0 {
			ks.Cols = cols
			ks.Types = types
			if len(ks.Shards[0].Key) > len(cols) {
				ks.Shards[0].Key = ks.Shards[0].Key[:len(cols)]
			}
			ks.ResetShardSeq() // batch sequences restart each run
			plan[resource] = ks.ToCheckpoint(resource)
			continue
		}
		plan[resource] = checkpoint.KeysetCheckpoint{
			Cols:   cols,
			Types:  types,
			Shards: []checkpoint.KeysetShard{{}},
		}.ToCheckpoint(resource)
	}
	return plan, nil
}

// Schema returns the declared record schema for a resource.
func (s *Source) Schema(_ context.Context, resource string) (rowmodel.Schema, error) {
	if s.connector == nil || s.connector.manifest == nil {
		return rowmodel.Schema{}, fmt.Errorf("httpapi source: schema before configure")
	}
	base := s.baseResourceName(resource)
	for _, res := range s.connector.manifest.Resources {
		if res.Name != base || res.CaptureOnly {
			continue
		}
		return rowmodel.Schema{Resource: resource, Fields: schemaFields(res), PrimaryKey: append([]string(nil), res.PrimaryKey...)}, nil
	}
	return rowmodel.Schema{}, fmt.Errorf("httpapi source: unknown resource %q", resource)
}

// listableResources drops capture-only resources, which exist to drive
// children and are never discovered, selected, or emitted, and webhook
// resources, which only a continuous run reads.
func listableResources(resources []manifest.Resource) []manifest.Resource {
	out := make([]manifest.Resource, 0, len(resources))
	for _, res := range resources {
		if !res.CaptureOnly && !res.IsWebhook() {
			out = append(out, res)
		}
	}
	return out
}

func (s *Source) extract(ctx context.Context, sink arrowbatch.Inlet, opts filament.ExtractOpts, resumeStates map[string]pagination.State, resumeWatermarks map[string]map[string]string, resumeExports map[string]string) error {
	if s.connector == nil || s.connector.manifest == nil {
		return fmt.Errorf("httpapi source: extract before configure")
	}
	if s.connector.manifest.OnlyWebhooks() {
		return fmt.Errorf("%s source: this source reads only webhooks and runs continuously", s.name)
	}
	if s.ingestionMode == filament.IngestionWebhooks {
		return fmt.Errorf("%s source: this connection reads only webhooks; set %s to %q or %q to read the API", s.name, manifest.IngestionField, filament.IngestionAPI, filament.IngestionBoth)
	}

	if s.connector.manifest.Discovery.Mode == "static" {
		planned, err := s.PlanResources(ctx, opts.Resources, opts.Selectors)
		if err != nil {
			return err
		}
		opts.Resources, opts.Selectors = planned, nil
		if len(planned) == 0 {
			return nil
		}
	}
	reducingSink := &incrementalRecordSink{
		sink:    newRowSink(ctx, s, sink),
		reducer: newIncrementalRecordReducer(s, resumeWatermarks),
	}
	return s.connector.Extract(ctx, reducingSink, extractOptions{
		Limit:                opts.Limit,
		Observe:              opts.Observe,
		Resources:            s.connectorResources(opts.Resources),
		EnabledResources:     enabledResources(opts.Selectors),
		ResumeExports:        resumeExports,
		ResumeStates:         resumeStates,
		ResumeWatermarks:     resumeWatermarks,
		IncrementalLookbacks: s.incrementalLookbacks,
		IncrementalResources: s.incrementalResourceSet(),
		Failures:             failureReporter(sink),
	})
}

func (s *Source) incrementalResourceSet() map[string]bool {
	out := make(map[string]bool, len(s.incrementalResources))
	for resource := range s.incrementalResources {
		out[resource] = true
	}
	return out
}

func (s *Source) connectorResources(resources []string) []string {
	if len(resources) == 0 {
		return nil
	}
	out := make([]string, 0, len(resources))
	seen := map[string]struct{}{}
	for _, resource := range resources {
		base := s.baseResourceName(resource)
		if _, ok := seen[base]; ok {
			continue
		}
		seen[base] = struct{}{}
		out = append(out, base)
	}
	return out
}

func (s *Source) planResources(resources, selectors []string) ([]string, error) {
	if len(resources) > 0 && len(selectors) == 0 {
		return resources, nil
	}
	// Static discovery uses the resource name itself as its selector. Only
	// encoded selectors carry dynamic discovery semantics; otherwise a single
	// static edge would fall through below and plan every manifest resource.
	hasDynamicSelector := false
	for _, selector := range selectors {
		if _, ok := decodeSelector(selector); ok {
			hasDynamicSelector = true
			break
		}
	}
	if len(resources) > 0 && !hasDynamicSelector {
		return resources, nil
	}
	sorted := manifest.SortResources(listableResources(s.connector.manifest.Resources))
	out := make([]string, 0, len(sorted)+len(selectors))
	seen := map[string]struct{}{}
	add := func(resource string) {
		if resource == "" {
			return
		}
		if _, ok := seen[resource]; ok {
			return
		}
		seen[resource] = struct{}{}
		out = append(out, resource)
	}
	s.dynamicResources = map[string]string{}
	if len(selectors) == 0 {
		for _, res := range sorted {
			add(res.Name)
		}
		return out, nil
	}
	refs := enabledResources(selectors)
	for _, res := range sorted {
		if res.Parent == nil || res.EmitAs == "" {
			add(res.Name)
			continue
		}
		for _, parent := range s.syntheticParentsFor(res, refs) {
			name, err := emittedResourceName(res, parent, s.connector.env)
			if err != nil {
				return nil, err
			}
			add(name)
			s.dynamicResources[name] = res.Name
		}
	}
	return out, nil
}

func (s *Source) syntheticParentsFor(res manifest.Resource, refs []resourceRef) []Capture {
	if res.Parent == nil {
		return nil
	}
	parent, ok := s.manifestResource(res.Parent.Resource)
	if !ok {
		return nil
	}
	var out []Capture
	for _, disc := range s.connector.manifest.Discovery.Resources {
		if disc.From != parent.Name {
			continue
		}
		for _, ref := range refs {
			if ref.Kind != "" && ref.Kind != disc.Map.Kind {
				continue
			}
			parentCapture := Capture{"id": ref.ID}
			for field, path := range parent.Capture {
				if path == disc.Map.IDPath {
					parentCapture[field] = ref.ID
				}
			}
			out = append(out, parentCapture)
		}
	}
	return out
}

func (s *Source) manifestResource(name string) (manifest.Resource, bool) {
	for _, res := range s.connector.manifest.Resources {
		if res.Name == name {
			return res, true
		}
	}
	return manifest.Resource{}, false
}

func (s *Source) baseResourceName(resource string) string {
	if base := s.dynamicResources[resource]; base != "" {
		return base
	}
	for _, res := range s.connector.manifest.Resources {
		if res.Name == resource {
			return resource
		}
		if res.EmitAs == "" {
			continue
		}
		if prefix := dynamicNamePrefix(res.EmitAs); prefix != "" && strings.HasPrefix(resource, prefix) {
			return res.Name
		}
	}
	return resource
}

func dynamicNamePrefix(tmpl string) string {
	if i := strings.Index(tmpl, "{{"); i >= 0 {
		return tmpl[:i]
	}
	return tmpl
}

// Teardown releases the underlying connector's resources.
func (s *Source) Teardown(ctx context.Context) error {
	s.Close()
	if s.connector == nil {
		return nil
	}
	return s.connector.Teardown(ctx)
}

func credentialsFromConfig(cfg filament.Config, specs map[string]manifest.ConfigSpec) map[string]string {
	creds := map[string]string{}
	values := make(map[string]any, len(cfg.Raw())+len(specs))
	for key, value := range cfg.Raw() {
		values[key] = value
	}
	for name, spec := range specs {
		if _, exists := values[name]; !exists && spec.Default != nil {
			values[name] = spec.Default
		}
	}
	for k, v := range values {
		if k == "manifest_path" {
			continue
		}
		switch value := v.(type) {
		case fmt.Stringer:
			creds[k] = value.String()
		case []string:
			creds[k] = strings.Join(value, ",")
		case []any:
			items := make([]string, 0, len(value))
			for _, item := range value {
				if text, ok := item.(string); ok {
					items = append(items, text)
				}
			}
			creds[k] = strings.Join(items, ",")
		default:
			if text, ok := scalar.String(value); ok {
				creds[k] = text
			}
		}
	}
	return creds
}

func enabledResources(selectors []string) []resourceRef {
	if len(selectors) == 0 {
		return nil
	}
	out := make([]resourceRef, 0, len(selectors))
	for _, selector := range selectors {
		ref, ok := decodeSelector(selector)
		if !ok {
			ref.ID = selector
		}
		out = append(out, ref)
	}
	return out
}

func encodeSelector(kind, id string) string {
	if id == "" {
		return ""
	}
	b, err := json.Marshal(selectorToken{Kind: kind, ID: id})
	if err != nil {
		return id
	}
	return string(b)
}

func decodeSelector(selector string) (resourceRef, bool) {
	var token selectorToken
	if err := json.Unmarshal([]byte(selector), &token); err != nil || token.ID == "" {
		return resourceRef{}, false
	}
	return resourceRef(token), true
}

func newHTTPRecord(resource string, keyJSON, dataJSON []byte, projected bool) record {
	out := record{
		Resource: resource,
		ID:       recordID(keyJSON),
		Op:       rowmodel.OpInsert,
		Data:     dataJSON,
	}
	if !projected {
		out.Data = recordData(keyJSON, dataJSON)
	}
	return out
}

// decodeKey decodes a record key with numbers kept as json.Number, so a
// primary key above 2^53 keeps its exact digits instead of rounding
// through float64 the way the paginators' decodeBody already avoids.
func decodeKey(keyJSON []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(keyJSON))
	dec.UseNumber()
	var key map[string]any
	err := dec.Decode(&key)
	return key, err
}

func recordData(keyJSON, dataJSON []byte) []byte {
	key, err := decodeKey(keyJSON)
	if err != nil {
		return dataJSON
	}
	var payload json.RawMessage
	if err := json.Unmarshal(dataJSON, &payload); err != nil {
		return dataJSON
	}
	out := make(map[string]any, len(key)+1)
	for k, v := range key {
		out[k] = v
	}
	out["data"] = payload
	b, err := json.Marshal(out)
	if err != nil {
		return dataJSON
	}
	return b
}

func recordID(keyJSON []byte) string {
	if len(keyJSON) == 0 {
		return ""
	}
	key, err := decodeKey(keyJSON)
	if err != nil || len(key) != 1 {
		return string(keyJSON)
	}
	for _, v := range key {
		switch value := v.(type) {
		case string:
			return value
		case json.Number:
			return value.String()
		case float64:
			return strconv.FormatFloat(value, 'f', -1, 64)
		case bool:
			return strconv.FormatBool(value)
		default:
			b, err := json.Marshal(value)
			if err != nil {
				return string(keyJSON)
			}
			return string(b)
		}
	}
	return string(keyJSON)
}

// rowSink converts the connector's private JSON records into typed Arrow rows.
type rowSink struct {
	ctx     context.Context
	source  *Source
	sink    arrowbatch.Inlet
	writers map[string]*resourceWriter
	// checkers parse records into a discard writer, to test them unwritten.
	checkers map[string]*resourceWriter
}

// resourceWriter is one resource's writer with its schema-ordered field parsers.
type resourceWriter struct {
	w       arrowbatch.RowWriter
	fields  []rowmodel.Field
	parsers []valueParser
}

func newRowSink(ctx context.Context, source *Source, sink arrowbatch.Inlet) *rowSink {
	return &rowSink{ctx: ctx, source: source, sink: sink, writers: map[string]*resourceWriter{}, checkers: map[string]*resourceWriter{}}
}

func (r *rowSink) writer(resource string) (*resourceWriter, error) {
	if rw := r.writers[resource]; rw != nil {
		return rw, nil
	}
	schema, err := r.source.Schema(r.ctx, resource)
	if err != nil {
		return nil, err
	}
	w, err := r.sink.Builder(resource, 0, schema)
	if err != nil {
		return nil, err
	}
	rw := r.resourceWriter(resource, w, schema)
	r.writers[resource] = rw
	return rw, nil
}

func (r *rowSink) checker(resource string) (*resourceWriter, error) {
	if rw := r.checkers[resource]; rw != nil {
		return rw, nil
	}
	schema, err := r.source.Schema(r.ctx, resource)
	if err != nil {
		return nil, err
	}
	rw := r.resourceWriter(resource, discardRow{}, schema)
	r.checkers[resource] = rw
	return rw, nil
}

func (r *rowSink) resourceWriter(resource string, w arrowbatch.RowWriter, schema rowmodel.Schema) *resourceWriter {
	rw := &resourceWriter{w: w, fields: schema.Fields, parsers: make([]valueParser, len(schema.Fields))}
	roundings := make(map[string]string)
	if res, ok := r.source.manifestResource(r.source.baseResourceName(resource)); ok {
		for _, field := range res.Fields {
			if field.Rounding != "" {
				roundings[field.Name] = field.Rounding
			}
		}
	}
	for i, f := range schema.Fields {
		rw.parsers[i] = typeFor(f, roundings[f.Name])
	}
	return rw
}

// Check parses one record according to its resource schema without writing
// it, so a caller can reject a record before any of its batch is written.
func (r *rowSink) Check(rec record) error {
	rw, err := r.checker(rec.Resource)
	if err != nil {
		return err
	}
	return rw.fill(rec)
}

// Push parses one connector record according to its resource schema.
func (r *rowSink) Push(rec record) error {
	rw, err := r.writer(rec.Resource)
	if err != nil {
		return err
	}
	if err := rw.fill(rec); err != nil {
		return err
	}
	return rw.w.EndRow(rowmodel.Meta{Op: rec.Op, Key: rec.Key, Stream: rec.Stream})
}

// fill writes a record's fields, in schema order, to the current row.
func (rw *resourceWriter) fill(rec record) error {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(rec.Data, &obj); err != nil {
		return resourceScoped(fmt.Errorf("httpapi %q: record is not a JSON object: %w", rec.Resource, err))
	}
	for i, f := range rw.fields {
		raw, ok := obj[f.Name]
		if !ok || len(raw) == 0 || string(raw) == "null" {
			rw.w.Null()
			continue
		}
		if err := rw.parsers[i](rw.w, raw); err != nil {
			return resourceScoped(fmt.Errorf("httpapi %q field %q: %w", rec.Resource, f.Name, err))
		}
	}
	return nil
}

// discardRow accepts values and writes nothing, for Check.
type discardRow struct{}

func (discardRow) Null()                      {}
func (discardRow) Bool(bool)                  {}
func (discardRow) Int16(int16)                {}
func (discardRow) Int32(int32)                {}
func (discardRow) Int64(int64)                {}
func (discardRow) Float32(float32)            {}
func (discardRow) Float64(float64)            {}
func (discardRow) Decimal(decimal128.Num)     {}
func (discardRow) String(string)              {}
func (discardRow) StringBytes([]byte)         {}
func (discardRow) Bytes([]byte)               {}
func (discardRow) Date(int32)                 {}
func (discardRow) Time(int64)                 {}
func (discardRow) Timestamp(int64)            {}
func (discardRow) EndRow(rowmodel.Meta) error { return nil }
func (discardRow) Flush() error               { return nil }
func (discardRow) Drain(rowmodel.Meta) error  { return nil }
func (discardRow) Close() error               { return nil }

func (r *rowSink) PushBatch(records []record) error {
	for _, rec := range records {
		if err := r.Push(rec); err != nil {
			return err
		}
	}
	return nil
}

// CursorColumns exposes the manifest-declared watermark as the one durable
// cursor for a resource. HTTP cursor selection is declarative rather than
// inferred: changing it requires changing the manifest contract.
func (s *Source) CursorColumns(_ context.Context, resource string) ([]filament.CursorColumn, error) {
	if s.connector == nil || s.connector.manifest == nil {
		return nil, fmt.Errorf("httpapi source: cursor columns before configure")
	}
	res, ok := s.manifestResource(s.baseResourceName(resource))
	if !ok {
		return nil, fmt.Errorf("httpapi source: unknown resource %q", resource)
	}
	if res.Incremental == nil || res.Incremental.ResponseCursor != "" {
		return nil, nil
	}
	field, ok := manifest.IncrementalCursorField(res)
	if !ok {
		return nil, fmt.Errorf("httpapi source: incremental %q cursor field %q is not projected", resource, res.Incremental.CursorField)
	}
	return []filament.CursorColumn{{
		SchemaField: rowmodel.Field{
			Name: field.Name, Nullable: field.Nullable,
			Logical: logicalType(field.Type), Native: field.Type,
		},
		PrimaryKey:       slices.Contains(res.PrimaryKey, field.Name),
		Eligible:         true,
		Recommended:      true,
		Rank:             1,
		Configurable:     false,
		SupportsLookback: res.Incremental.Comparator == "time" || res.Incremental.Comparator == "numeric",
		Warning:          incrementalCursorWarning(res),
	}}, nil
}

// PlanIncremental creates either a row watermark or an opaque export-token
// checkpoint. Ordinary pagination state is never carried between scheduled runs.
func (s *Source) PlanIncremental(_ context.Context, resources []string, prev map[string]filament.Checkpoint, cursors map[string]filament.ResourceCursorConfig) (map[string]filament.Checkpoint, error) {
	if s.connector == nil || s.connector.manifest == nil {
		return nil, fmt.Errorf("httpapi source: plan incremental before configure")
	}
	planned, err := s.planResources(resources, nil)
	if err != nil {
		return nil, err
	}
	s.incrementalResources = make(map[string]manifest.IncrementalSpec, len(planned))
	lookbacks := make(map[string]int, len(planned))
	plan := make(map[string]filament.Checkpoint, len(planned))
	for _, resource := range planned {
		base := s.baseResourceName(resource)
		res, ok := s.manifestResource(base)
		if !ok {
			return nil, fmt.Errorf("httpapi source: unknown incremental resource %q", resource)
		}
		if res.Incremental == nil {
			return nil, fmt.Errorf("httpapi source: resource %q has no incremental watermark in its manifest", resource)
		}
		if res.Incremental.ResponseCursor != "" {
			cp, err := s.planResponseCursor(resource, res, prev[resource], cursors[resource])
			if err != nil {
				return nil, err
			}
			plan[resource] = cp
			continue
		}
		field, ok := manifest.IncrementalCursorField(res)
		if !ok {
			return nil, fmt.Errorf("httpapi source: incremental %q cursor field %q is not projected", resource, res.Incremental.CursorField)
		}
		config, exactConfig := cursors[resource]
		baseConfig := cursors[base]
		if !exactConfig {
			config = baseConfig
		} else if config.Field == "" {
			config.Field = baseConfig.Field
		}
		if config.Field != "" && !strings.EqualFold(config.Field, field.Name) {
			return nil, fmt.Errorf("httpapi source: incremental %q cursor is fixed by the manifest as %q, got %q", resource, field.Name, config.Field)
		}
		spec := *res.Incremental
		if config.LookbackSeconds < 0 {
			return nil, fmt.Errorf("httpapi source: incremental %q lookback must be non-negative", resource)
		}
		if config.LookbackSeconds > 0 {
			if spec.Comparator != "time" && spec.Comparator != "numeric" {
				return nil, fmt.Errorf("httpapi source: incremental %q lookback requires comparator time or numeric", resource)
			}
			spec.OverlapSeconds = int(config.LookbackSeconds)
		}
		s.incrementalResources[resource] = spec
		lookbacks[resource] = spec.OverlapSeconds

		if res.Mode == "export" {
			cp, err := s.planExportIncremental(res, prev[resource])
			if err != nil {
				return nil, err
			}
			plan[resource] = cp
			continue
		}

		checkpointKey := spec.DurableCheckpointKey()
		cols := []string{checkpointKey}
		types := []string{field.Type}
		seed := spec.Initial
		if old, ok := checkpoint.ParseKeyset(prev[resource]); ok && len(old.Shards) > 0 {
			if old.Mode == checkpoint.ModeIncremental && slices.Equal(old.Cols, cols) && len(old.Shards) == 1 {
				old.Types = types
				old.ResetShardSeq() // batch sequences restart each run
				plan[resource] = old.ToCheckpoint(resource)
				continue
			}
		}
		plan[resource] = checkpoint.KeysetCheckpoint{
			Mode: checkpoint.ModeIncremental, Cols: cols, Types: types,
			Shards: []checkpoint.KeysetShard{{Key: watermarkKey(seed)}},
		}.ToCheckpoint(resource)
	}
	s.incrementalLookbacks = lookbacks
	return plan, nil
}

func watermarkKey(value string) []string {
	if value == "" {
		return nil
	}
	return []string{value}
}

func incrementalCursorWarning(resource manifest.Resource) string {
	var warnings []string
	if resource.Incremental.Comparator == "lex" || resource.Incremental.Comparator == "" {
		warnings = append(warnings, "Lexical cursors must have a representation whose byte ordering matches source ordering")
	}
	if resource.Parent != nil && resource.Mode != "export" {
		warnings = append(warnings, "Fan-out resources use one aggregate watermark; configure a lookback large enough to cover late arrivals during extraction")
	}
	return strings.Join(warnings, "; ")
}

// incrementalRecordReducer makes record keys monotonic even when a manifest
// resource internally fans out concurrent HTTP requests. The outer pipeline is
// ordered, so persisting the last emitted key then persists the maximum value
// observed before it.
type incrementalRecordReducer struct {
	source *Source
	seeds  map[string]map[string]string
	marks  map[string]*atomicwatermark.Watermark
}

func newIncrementalRecordReducer(source *Source, seeds map[string]map[string]string) *incrementalRecordReducer {
	return &incrementalRecordReducer{source: source, seeds: seeds, marks: map[string]*atomicwatermark.Watermark{}}
}

func (r *incrementalRecordReducer) record(rec record) (record, error) {
	if r.source.connector != nil && r.source.connector.manifest != nil {
		if res, ok := r.source.manifestResource(r.source.baseResourceName(rec.Resource)); ok && res.Mode == "export" {
			return rec, nil
		}
	}

	spec, ok := r.source.incrementalResources[rec.Resource]
	if !ok {
		base := r.source.baseResourceName(rec.Resource)
		spec, ok = r.source.incrementalResources[base]
	}
	if !ok || spec.ResponseCursor != "" || spec.CommitOnComplete {
		return rec, nil
	}
	checkpointKey := spec.DurableCheckpointKey()
	mark := r.marks[rec.Resource]
	if mark == nil {
		cmp, err := atomicwatermark.ForName(spec.Comparator)
		if err != nil {
			return record{}, err
		}
		seed := r.seeds[rec.Resource][checkpointKey]
		if seed == "" {
			seed = r.seeds[r.source.baseResourceName(rec.Resource)][checkpointKey]
		}
		// Normalize a time seed to RFC3339, so a checkpoint written
		// before cursor normalization (for example Jira's colon-less
		// offset) still loads instead of failing the comparator.
		if spec.Comparator == "time" && seed != "" {
			normalized, err := timestamps.Normalize(seed)
			if err != nil {
				return record{}, fmt.Errorf("incremental %q watermark: seed %q is not a timestamp: %w", rec.Resource, seed, err)
			}
			seed = normalized
		}
		mark, err = atomicwatermark.New(cmp, seed)
		if err != nil {
			return record{}, err
		}
		r.marks[rec.Resource] = mark
	}
	if value := firstKey(rec.Key); value != "" {
		if spec.Comparator == "time" {
			normalized, err := timestamps.Normalize(value)
			if err != nil {
				return record{}, fmt.Errorf("incremental %q watermark: %q is not a timestamp: %w", rec.Resource, value, err)
			}
			value = normalized
		}
		if _, err := mark.Observe(value); err != nil {
			return record{}, fmt.Errorf("incremental %q watermark: %w", rec.Resource, err)
		}
	}
	rec.Key = watermarkKey(mark.Current())
	return rec, nil
}

func firstKey(key []string) string {
	if len(key) == 0 {
		return ""
	}
	return key[0]
}

type incrementalRecordSink struct {
	mu      sync.Mutex
	sink    recordSink
	reducer *incrementalRecordReducer
}

func (s *incrementalRecordSink) Push(rec record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	converted, err := s.reducer.record(rec)
	if err != nil {
		return err
	}
	return s.sink.Push(converted)
}

func (s *incrementalRecordSink) PushBatch(records []record) error {
	for _, rec := range records {
		if err := s.Push(rec); err != nil {
			return err
		}
	}
	return nil
}

// ManagedIncremental reports resources whose continuation is not a row value.
func (s *Source) ManagedIncremental(resource string) bool {
	if s.connector == nil || s.connector.manifest == nil {
		return false
	}
	res, ok := s.manifestResource(s.baseResourceName(resource))
	return ok && res.Incremental != nil && res.Incremental.ResponseCursor != ""
}

type responseCheckpointSink interface {
	Checkpoint(resource, token string) error
}

func (r *rowSink) Checkpoint(resource, token string) error {
	rw, err := r.writer(resource)
	if err != nil {
		return err
	}
	return rw.w.Drain(rowmodel.Meta{Key: []string{token}})
}

func (s *incrementalRecordSink) Checkpoint(resource, token string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	target, ok := s.sink.(responseCheckpointSink)
	if !ok {
		return fmt.Errorf("response cursor requires a checkpoint-capable sink")
	}
	return target.Checkpoint(resource, token)
}

// Bind opaque state to the manifest and non-secret connection identity. Token
// credentials may rotate without invalidating a tenant's export continuation.
func (s *Source) responseCursorIdentity(res manifest.Resource) string {
	config := map[string]string{}
	for key, value := range s.connector.creds {
		if s.connector.manifest.Config[key].Type != "secret" {
			config[key] = value
		}
	}
	data, _ := json.Marshal(struct {
		Resource manifest.Resource
		BaseURL  string
		Config   map[string]string
	}{res, s.connector.manifest.Connection.BaseURL, config})
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func (s *Source) planResponseCursor(resource string, res manifest.Resource, previous filament.Checkpoint, config filament.ResourceCursorConfig) (filament.Checkpoint, error) {
	if config.Field != "" || config.LookbackSeconds != 0 {
		return nil, fmt.Errorf("incremental %q uses source-managed state", resource)
	}
	spec := *res.Incremental
	s.incrementalResources[resource] = spec
	cols := []string{spec.DurableCheckpointKey()}
	// Bind saved tokens to the exact request and continuation contract.
	identity := s.responseCursorIdentity(res)
	cp := checkpoint.KeysetCheckpoint{Mode: checkpoint.ModeIncremental, Cols: cols, Types: []string{"string"}, Meta: map[string]string{"response_cursor": identity}, Shards: []checkpoint.KeysetShard{{Key: watermarkKey(spec.Initial)}}}
	if old, ok := checkpoint.ParseKeyset(previous); ok && old.Mode == checkpoint.ModeIncremental && slices.Equal(old.Cols, cols) && len(old.Shards) == 1 && old.Meta["response_cursor"] == identity {
		cp.Shards = old.Shards
		cp.ResetShardSeq() // batch sequences restart each run
	}
	return cp.ToCheckpoint(resource), nil
}

// SetOAuthStore binds token storage for one authorization before configuration.
// Both extraction and connection testing use it. Nil keeps in-memory tokens.
func (s *Source) SetOAuthStore(store oauth.Store) { s.oauthStore = store }
