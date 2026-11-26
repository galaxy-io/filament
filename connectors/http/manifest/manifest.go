// Package manifest defines the v1 YAML connector manifest schema and loader
// for the generic HTTP connector. A manifest describes the connection,
// authentication, rate limits, and a set of resources (endpoints) to extract.
//
// A manifest MUST set `version: 1`. Any other value is rejected.
//
// # Worked example
//
// Minimal Notion-style cursor-paginated manifest:
//
//	version: 1
//	name: notion
//	display_name: Notion
//	description: Workspace knowledge and collaboration
//	dark_logo_url: https://cdn.example.com/notion-dark.svg
//	light_logo_url: https://cdn.example.com/notion-light.svg
//	connection:
//	  base_url: https://api.notion.com/v1
//	  auth: { type: bearer, token: "{{ config.api_key }}" }
//	resources:
//	  - name: databases
//	    path: /databases
//	    method: GET
//	    primary_key: [id]
//	    response: { root: object, records_path: results }
//	    pagination:
//	      type: cursor
//	      cursor_path: next_cursor
//	      cursor_param: start_cursor
//	      has_more_path: has_more
//	      inject_into: query
//
//	m, err := manifest.Load("manifest.yaml")
//
// # Validation
//
// Load runs schema check, YAML decode, version gate, Normalize (defaults),
// then validateSemantics (every issue surfaced in one error). Aggregated errors
// are wrapped in errs.ErrManifestValidate so callers can dispatch with
// errors.Is and inspect issues via errors.As to a *errs.ManifestErrors.
//
// # Failure modes
//
//   - File missing / unreadable     → "read manifest: ..."
//   - JSON-schema mismatch          → "manifest schema: ..."
//   - YAML parse error              → "parse manifest: ..."
//   - Wrong version                 → "unsupported manifest version N (want 1)"
//   - Required-field/template/cycle → wrapped errs.ErrManifestValidate with
//     all issues listed (see validateSemantics)
package manifest

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// SupportedVersion is the manifest schema version this package accepts.
const SupportedVersion = 1

// Manifest is the root document describing one HTTP API connector.
type Manifest struct {
	Includes     []string              `yaml:"includes,omitempty"`
	Version      int                   `yaml:"version"`
	Name         string                `yaml:"name"`
	DisplayName  string                `yaml:"display_name,omitempty"`
	Description  string                `yaml:"description,omitempty"`
	DarkLogoURL  string                `yaml:"dark_logo_url,omitempty"`
	LightLogoURL string                `yaml:"light_logo_url,omitempty"`
	APIVersion   string                `yaml:"api_version,omitempty"`
	Config       map[string]ConfigSpec `yaml:"config,omitempty"`
	Defaults     Defaults              `yaml:"defaults,omitempty"`
	FieldSets    map[string]FieldList  `yaml:"field_sets,omitempty"`
	Connection   Connection            `yaml:"connection"`
	Resources    []Resource            `yaml:"resources"`
	// Discovery, when set, lets the connector enumerate user-toggleable
	// resources by reusing existing extraction streams. Each entry projects a
	// distinct resource Kind (e.g. notion exposes both "database" and "page"
	// as togglable). Enabled selections are then injected back into other
	// streams via each entry's Scope.
	Discovery DiscoverySpec `yaml:"discovery,omitempty"`
	// Webhook, when set, lets connections receive the provider's webhooks.
	// Resources with mode: webhook read the deliveries.
	Webhook *WebhookSpec `yaml:"webhook,omitempty"`
}

// DiscoverySpec chooses stable manifest resources or dynamically projected
// upstream objects. Static discovery performs no HTTP requests.
type DiscoverySpec struct {
	Mode             string      `yaml:"mode"` // static | dynamic
	Include          []string    `yaml:"include,omitempty"`
	Resources        []Discovery `yaml:"resources,omitempty"`
	DefaultResources []string    `yaml:"default_resources,omitempty"` // nil selects all; empty selects none
}

// ConfigCondition controls field visibility based on another field's selected value.
type ConfigCondition struct {
	Field  string   `yaml:"field"`
	Values []string `yaml:"values"`
}

// ConfigSpec declares one user-facing connector configuration field. Enum is
// the ordered set of choices for enum and list fields.
type ConfigSpec struct {
	Order    int      `yaml:"order,omitempty"` // positive display order, before unordered fields
	Pattern  string   `yaml:"pattern,omitempty"`
	Format   string   `yaml:"format,omitempty"`
	Minimum  *int     `yaml:"minimum,omitempty"`
	Maximum  *int     `yaml:"maximum,omitempty"`
	Requires []string `yaml:"requires,omitempty"`
	Before   string   `yaml:"before,omitempty"`

	VisibleWhen *ConfigCondition  `yaml:"visible_when,omitempty"`
	Type        string            `yaml:"type"`
	Required    bool              `yaml:"required,omitempty"`
	Default     any               `yaml:"default,omitempty"`
	Enum        []string          `yaml:"enum,omitempty"`
	EnumLabels  map[string]string `yaml:"enum_labels,omitempty"`
	Help        string            `yaml:"help,omitempty"`
	Scope       string            `yaml:"scope,omitempty"`
}

// Defaults are inherited by resources when the corresponding resource field
// is omitted. Resource-local values always win.
type Defaults struct {
	Method     string            `yaml:"method,omitempty"`
	Headers    map[string]string `yaml:"headers,omitempty"`
	Query      map[string]string `yaml:"query,omitempty"`
	Response   ResponseSpec      `yaml:"response,omitempty"`
	Pagination PaginationSpec    `yaml:"pagination,omitempty"`
}

// Discovery declares how to enumerate togglable resources from a manifest. It
// reuses an existing Resource (named by From) as the discovery query, so no
// new HTTP plumbing is required.
type Discovery struct {
	From  string      `yaml:"from"`  // name of the Resource that lists togglable items
	Map   ResourceMap `yaml:"map"`   // projection from a record to a discoverable resource
	Scope ScopeSpec   `yaml:"scope"` // how enabled selections filter extraction
}

// ResourceMap projects a JSON record (from the Discovery.From stream) to
// discoverable-resource fields. Paths are JSONPath-style ($.foo.bar).
type ResourceMap struct {
	Kind         string `yaml:"kind"` // literal value, e.g. "channel"
	IDPath       string `yaml:"id"`   // required
	NamePath     string `yaml:"name"` // single path OR alias; see NamePaths
	ParentIDPath string `yaml:"parent_id,omitempty"`
	// NamePaths is an ordered list of fallback paths; the first non-empty
	// resolution wins. Use it when upstream response variants expose the same
	// label at different paths. When set, it takes precedence over NamePath;
	// either field individually is sufficient.
	NamePaths      []string          `yaml:"name_paths,omitempty"`
	DefaultEnabled string            `yaml:"default_enabled,omitempty"`
	Metadata       map[string]string `yaml:"metadata,omitempty"`
	// GroupPath resolves to a string used as the picker's group bucket
	// label (e.g. the parent database title for a Notion page). Empty =
	// ungrouped.
	GroupPath string `yaml:"group_path,omitempty"`
}

// ScopeSpec describes how the enabled resource set filters extraction of OTHER
// streams. For fan-out scopes (e.g. one request per enabled channel id) the
// runtime issues N requests substituting {{ .scope.<Field> }} per id.
type ScopeSpec struct {
	Field      string   `yaml:"field"`       // e.g. "channel_id"
	InjectInto string   `yaml:"inject_into"` // query | path | body | header
	AppliesTo  []string `yaml:"applies_to"`  // resource names that require this scope
	FanOut     bool     `yaml:"fan_out"`     // true = one request per enabled id
}

// Connection configures the base URL, auth, rate limit, and shared headers.
type Connection struct {
	BaseURLField   string            `yaml:"base_url_field,omitempty"`
	BaseURLs       map[string]string `yaml:"base_urls,omitempty"`
	BaseURL        string            `yaml:"base_url"`
	Auth           AuthSpec          `yaml:"auth"`
	RateLimit      RateLimit         `yaml:"rate_limit"`
	Headers        map[string]string `yaml:"headers"`
	TimeoutSeconds int               `yaml:"timeout_seconds"`
}

// AuthSpec is a loose, strategy-keyed auth descriptor. The `type` field selects
// an authenticator implementation (bearer|header|query|basic|json_login|oauth2_cc|hmac|chain);
// all other fields are passed through to the implementation as params.
type AuthSpec struct {
	Type   string         `yaml:"type"`
	Params map[string]any `yaml:",inline"`
}

// UnmarshalYAML compiles concise authentication declarations into the
// runtime strategy descriptor.
func (a *AuthSpec) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode || len(node.Content) != 2 {
		return fmt.Errorf("auth must contain exactly one strategy")
	}
	strategy, value := node.Content[0].Value, node.Content[1]
	a.Params = map[string]any{}
	switch strategy {
	case "none":
		a.Type = ""
	case "bearer":
		a.Type = "bearer"
		if value.Kind != yaml.ScalarNode {
			return fmt.Errorf("auth.bearer must be a reference")
		}
		a.Params["token"] = referenceTemplate(value.Value)
	case "header":
		a.Type = "header"
		var spec struct {
			Name  string `yaml:"name"`
			Value string `yaml:"value"`
		}
		if err := value.Decode(&spec); err != nil {
			return err
		}
		a.Params["name"], a.Params["value"] = spec.Name, referenceTemplate(spec.Value)
	case "basic":
		a.Type = "basic"
		var spec struct {
			Username string `yaml:"username"`
			Password string `yaml:"password"`
		}
		if err := value.Decode(&spec); err != nil {
			return err
		}
		a.Params["user"] = referenceTemplate(spec.Username)
		a.Params["pass"] = referenceTemplate(spec.Password)
	case "select":
		a.Type = "select"
		return a.decodeSelect(value)
	case "json_login":
		a.Type = strategy
		return value.Decode(&a.Params)
	case "oauth2":
		a.Type = "oauth2_cc"
		var spec struct {
			TokenURL       string            `yaml:"token_url"`
			ManagedRefresh bool              `yaml:"managed_refresh"`
			Binding        []string          `yaml:"binding"`
			FallbackToken  string            `yaml:"fallback_token"`
			ClientID       string            `yaml:"client_id"`
			ClientSecret   string            `yaml:"client_secret"`
			ClientAuth     string            `yaml:"client_auth"`
			Scope          string            `yaml:"scope"`
			GrantType      string            `yaml:"grant_type"`
			RefreshToken   string            `yaml:"refresh_token"`
			HeaderPrefix   string            `yaml:"header_prefix"`
			Params         map[string]string `yaml:"params"`
		}
		if err := value.Decode(&spec); err != nil {
			return err
		}
		a.Params["managed_refresh"] = spec.ManagedRefresh
		a.Params["binding"] = spec.Binding
		a.Params["fallback_token"] = referenceTemplate(spec.FallbackToken)
		a.Params["token_url"] = spec.TokenURL
		a.Params["client_id"] = referenceTemplate(spec.ClientID)
		a.Params["client_secret"] = referenceTemplate(spec.ClientSecret)
		a.Params["client_auth"] = spec.ClientAuth
		a.Params["scope"] = spec.Scope
		a.Params["grant_type"] = spec.GrantType
		a.Params["refresh_token"] = referenceTemplate(spec.RefreshToken)
		a.Params["header_prefix"] = spec.HeaderPrefix
		extra := map[string]any{}
		for k, v := range spec.Params {
			extra[k] = v
		}
		a.Params["params"] = extra
	default:
		return fmt.Errorf("unknown auth strategy %q", strategy)
	}
	return nil
}

func (a *AuthSpec) decodeSelect(value *yaml.Node) error {
	var spec struct {
		Field string `yaml:"field"`
		Cases map[string]struct {
			Required []string `yaml:"required"`
			Auth     AuthSpec `yaml:"auth"`
		} `yaml:"cases"`
	}
	if err := value.Decode(&spec); err != nil {
		return err
	}
	cases := map[string]any{}
	for name, choice := range spec.Cases {
		required := make([]any, len(choice.Required))
		for i, field := range choice.Required {
			required[i] = field
		}
		cases[name] = map[string]any{"type": choice.Auth.Type, "params": choice.Auth.Params, "required": required}
	}
	a.Params["field"], a.Params["cases"] = spec.Field, cases
	return nil
}

func referenceTemplate(value string) string {
	if strings.Contains(value, "{{") || !strings.Contains(value, ".") {
		return value
	}
	return "{{ " + value + " }}"
}

// RateLimit configures the request rate ceiling, optionally header-driven.
type RateLimit struct {
	Burst             int                 `yaml:"burst,omitempty"` // zero retains the default two-second burst
	RequestsPerSecond float64             `yaml:"requests_per_second"`
	Dynamic           *DynamicLimit       `yaml:"dynamic,omitempty"`
	Responses         []RateLimitResponse `yaml:"responses,omitempty"`
}

// RateLimitResponse identifies throttling. All configured conditions must match.
type RateLimitResponse struct {
	Status         int    `yaml:"status"`
	Header         string `yaml:"header,omitempty"`
	HeaderValue    string `yaml:"header_value,omitempty"`
	BodyPath       string `yaml:"body_path,omitempty"`
	BodyContains   string `yaml:"body_contains,omitempty"`
	BackoffSeconds int    `yaml:"backoff_seconds,omitempty"`
}

// DynamicLimit configures rate adjustment from response rate-limit headers.
type DynamicLimit struct {
	RemainingHeader string  `yaml:"remaining_header"`
	ResetHeader     string  `yaml:"reset_header"`
	ResetFormat     string  `yaml:"reset_format"` // unix_seconds | seconds_from_now | http_date
	MinFloorRPS     float64 `yaml:"min_floor_rps"`
}

// Resource declares one extractable endpoint and how to page, decode, and
// incrementally track it.
type Resource struct {
	RestartOnResume bool     `yaml:"restart_on_resume,omitempty"`
	OmitEmptyQuery  bool     `yaml:"omit_empty_query,omitempty"`
	RequiredConfig  []string `yaml:"required_config,omitempty"`
	ForEachConfig   string   `yaml:"for_each_config,omitempty"`
	Name            string   `yaml:"name"`
	EmitAs          string   `yaml:"emit_as,omitempty"`
	Path            string   `yaml:"path"`
	Method          string   `yaml:"method"`
	Mode            string   `yaml:"mode"` // paginated | stream | export | webhook (default paginated)
	// Events lists the event types a webhook resource reads when the
	// manifest routes deliveries by type. See WebhookSpec.Route.
	Events         []string  `yaml:"events,omitempty"`
	PrimaryKey     []string  `yaml:"primary_key"`
	Fields         FieldList `yaml:"fields,omitempty"`
	FieldOverrides FieldList `yaml:"field_overrides,omitempty"`
	UseFields      []string  `yaml:"use_fields,omitempty"`
	ExcludeFields  []string  `yaml:"exclude_fields,omitempty"`
	// Records is concise syntax for response.root + response.records_path.
	// "$" means an array at the document root; "$.data.items" selects a path.
	Records string `yaml:"records,omitempty"`
	// ForEach is concise syntax for parent.resource.
	ForEach string            `yaml:"for_each,omitempty"`
	Params  map[string]string `yaml:"params,omitempty"`
	Capture map[string]string `yaml:"capture,omitempty"`
	// CaptureOnly resources are walked for their captures and never emitted,
	// listed, or selectable. They exist to drive children.
	CaptureOnly bool              `yaml:"capture_only,omitempty"`
	Query       map[string]string `yaml:"query,omitempty"`
	Headers     map[string]string `yaml:"headers,omitempty"`
	Body        BodySpec          `yaml:"body,omitempty"`
	Response    ResponseSpec      `yaml:"response"`
	Pagination  PaginationSpec    `yaml:"pagination"`
	Incremental *IncrementalSpec  `yaml:"incremental,omitempty"`
	Parent      *ParentRef        `yaml:"parent,omitempty"`
	// After lists top-level resources that must finish before this one starts.
	// A header read after its line items holds every header its lines name,
	// so a sync never lands a line whose header arrives only in the next one.
	// Names not selected for a run are ignored.
	After  []string    `yaml:"after,omitempty"`
	Stream *StreamSpec `yaml:"stream,omitempty"`
	Export *ExportSpec `yaml:"export,omitempty"`
	// Writes declares this resource's write operations, making it selectable as a sink destination.
	// Nil for read-only resources.
	Writes *ResourceWrites `yaml:"writes,omitempty"`
}

// FieldSpec maps a response path to a typed output field.
type FieldSpec struct {
	Value     *string  `yaml:"value,omitempty"`
	Tuple     []string `yaml:"tuple,omitempty"`
	Precision int      `yaml:"precision,omitempty"`
	Scale     int      `yaml:"scale,omitempty"`
	Rounding  string   `yaml:"rounding,omitempty"`
	Unit      string   `yaml:"unit,omitempty"`

	MaxString string `yaml:"max_string,omitempty"` // maximum nonempty string child of an array
	// Delivery names delivery metadata a webhook resource's field reads in
	// place of a body path: id, provider_id or received_at.
	Delivery string            `yaml:"delivery,omitempty"`
	Name     string            `yaml:"name"`
	Path     string            `yaml:"path"`
	Type     string            `yaml:"type"`
	Shape    map[string]string `yaml:"shape,omitempty"`
	Mode     string            `yaml:"mode,omitempty"` // raw | remainder (json fields only)
	Nullable bool              `yaml:"nullable,omitempty"`
}

// FieldList is the v1 map-based field declaration. YAML mapping order is
// retained so schemas remain stable and readable.
type FieldList []FieldSpec

// UnmarshalYAML accepts `field: type?` or an expanded value with path, type,
// shape, mode, and nullable. The old list syntax is intentionally rejected.
func (fields *FieldList) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("fields must be a mapping")
	}
	out := make(FieldList, 0, len(node.Content)/2)
	for i := 0; i < len(node.Content); i += 2 {
		name := node.Content[i].Value
		value := node.Content[i+1]
		field := FieldSpec{Name: name, Path: name}
		if value.Kind == yaml.ScalarNode {
			field.Nullable = strings.HasSuffix(value.Value, "?")
			field.Type = strings.TrimSuffix(value.Value, "?")
		} else {
			type valueSpec struct {
				Value     *string  `yaml:"value,omitempty"`
				Tuple     []string `yaml:"tuple,omitempty"`
				Precision int      `yaml:"precision,omitempty"`
				Scale     int      `yaml:"scale,omitempty"`
				Rounding  string   `yaml:"rounding,omitempty"`
				Unit      string   `yaml:"unit,omitempty"`

				MaxString string            `yaml:"max_string,omitempty"`
				Delivery  string            `yaml:"delivery,omitempty"`
				Path      string            `yaml:"path"`
				Type      string            `yaml:"type"`
				Shape     map[string]string `yaml:"shape,omitempty"`
				Mode      string            `yaml:"mode,omitempty"`
				Nullable  bool              `yaml:"nullable,omitempty"`
			}
			var spec valueSpec
			if err := value.Decode(&spec); err != nil {
				return fmt.Errorf("field %q: %w", name, err)
			}
			field.Value, field.Tuple, field.Precision, field.Scale, field.Rounding = spec.Value, spec.Tuple, spec.Precision, spec.Scale, spec.Rounding
			field.Unit = spec.Unit
			field.MaxString, field.Delivery = spec.MaxString, spec.Delivery
			field.Path, field.Type, field.Shape, field.Mode, field.Nullable = spec.Path, spec.Type, spec.Shape, spec.Mode, spec.Nullable
			// A delivery field reads no body path, so it gets no default one.
			if field.Path == "" && len(field.Shape) == 0 && field.Delivery == "" {
				field.Path = name
			}
		}
		out = append(out, field)
	}
	*fields = out
	return nil
}

// BodySpec configures the request body encoding and template.
type BodySpec struct {
	Encoding string `yaml:"encoding"` // json | form | multipart | raw | none
	Template any    `yaml:"template,omitempty"`
}

// ResponseSpec configures where records live in the response body.
type ResponseSpec struct {
	Match           map[string]string `yaml:"match,omitempty"`
	RequiredObjects []string          `yaml:"required_objects,omitempty"`
	StrictRecords   bool              `yaml:"strict_records,omitempty"`
	EmptyObject     string            `yaml:"empty_object,omitempty"`
	Unwrap          *UnwrapSpec       `yaml:"unwrap,omitempty"`

	Root        string             `yaml:"root"` // array | object (default object)
	RecordsPath string             `yaml:"records_path"`
	Cardinality string             `yaml:"cardinality,omitempty"`  // many (default) | one
	PollPending *bool              `yaml:"poll_pending,omitempty"` // retry HTTP 202 until ready
	Error       *ErrorSpec         `yaml:"error,omitempty"`
	Empty       *EmptyResponseSpec `yaml:"empty,omitempty"`
	Records     string             `yaml:"records,omitempty"`
	Pagination  *PaginationSpec    `yaml:"pagination,omitempty"`
}

// UnwrapSpec flattens exactly one tagged object while retaining wrapper fields.
type UnwrapSpec struct {
	Variants  []string `yaml:"variants"`
	Tag       string   `yaml:"tag"`
	Remainder string   `yaml:"remainder"`
}

// EmptyResponseSpec matches a resource's empty-result error by status and
// exact messages. StatusOnly explicitly accepts any body for a 404.
type EmptyResponseSpec struct {
	Status     int      `yaml:"status"`
	StatusOnly bool     `yaml:"status_only,omitempty"`
	BodyPath   string   `yaml:"body_path,omitempty"`
	BodyEquals []string `yaml:"body_equals,omitempty"`
}

// ErrorSpec configures detection of errors wrapped in 200 responses.
type ErrorSpec struct {
	Path        string `yaml:"path"`
	WhenPresent bool   `yaml:"when_present"`
	MessagePath string `yaml:"message_path,omitempty"`
	CodePath    string `yaml:"code_path,omitempty"`
}

// PaginationSpec configures how list endpoints are paged.
type PaginationSpec struct {
	Start        int    `yaml:"start,omitempty"`
	PageSizeFrom string `yaml:"page_size_from,omitempty"`

	Strict bool   `yaml:"strict,omitempty"` // require an explicit cursor envelope, including terminal pages
	Type   string `yaml:"type"`             // cursor | offset | page | link_header | next_url | none

	// Shared by cursor, offset, and page pagination.
	InjectInto   string `yaml:"inject_into,omitempty"` // body | query | header (cursor only)
	LastPagePath string `yaml:"last_page_path,omitempty" json:",omitempty"`
	HasMorePath  string `yaml:"has_more_path,omitempty"`

	// cursor
	CursorPath  string `yaml:"cursor_path,omitempty"`
	CursorParam string `yaml:"cursor_param,omitempty"`
	// AllowNullTerminates, when true, treats an explicit JSON null at
	// cursor_path as "no more pages" rather than an error. Default false:
	// null is rejected so that an API silently changing its termination
	// signal from missing to null doesn't masquerade as the end of data.
	// Opt in only when the upstream contract documents null-as-terminator.
	AllowNullTerminates bool `yaml:"allow_null_terminates,omitempty"`
	// StopOnEmpty, when true, ends cursor pagination when a page's records
	// array is empty, before the cursor is read. Missing or null records do
	// not end it. Default false. Opt in for APIs that keep returning a cursor
	// on the final, empty page (for example Intercom's scroll endpoints),
	// where following it would request a page that no longer exists.
	StopOnEmpty bool `yaml:"stop_on_empty,omitempty"`

	// offset
	OffsetParam      string `yaml:"offset_param,omitempty"`
	LimitParam       string `yaml:"limit_param,omitempty"`
	PageSize         int    `yaml:"page_size,omitempty"`
	OffsetInjectInto string `yaml:"offset_inject_into,omitempty"`
	VerifyBoundary   bool   `yaml:"verify_boundary,omitempty"`
	NextOffsetPath   string `yaml:"next_offset_path,omitempty"`

	// page-number
	PageParam      string `yaml:"page_param,omitempty"`
	SizeParam      string `yaml:"size_param,omitempty"`
	TotalPagesPath string `yaml:"total_pages_path,omitempty"`
	// ZeroBasedPages numbers the first page 0 instead of 1.
	ZeroBasedPages bool `yaml:"zero_based_pages,omitempty"`

	// link_header
	Rel string `yaml:"rel,omitempty"`

	// next_url
	NextURLPath string `yaml:"next_url_path,omitempty"`

	// last_record
	LastRecordField string `yaml:"last_record_field,omitempty"`
}

// UnmarshalYAML accepts concise pagination strategies while retaining a
// strategy-neutral runtime representation.
func (p *PaginationSpec) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		if node.Value != "none" {
			return fmt.Errorf("pagination scalar must be none")
		}
		p.Type = "none"
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("pagination must be a strategy mapping")
	}
	// Internal explicit form remains useful to generated test manifests.
	for i := 0; i < len(node.Content); i += 2 {
		if node.Content[i].Value != "type" {
			continue
		}
		type plain PaginationSpec
		var out plain
		if err := node.Decode(&out); err != nil {
			return err
		}
		*p = PaginationSpec(out)
		return nil
	}
	if len(node.Content) != 2 {
		return fmt.Errorf("pagination must contain exactly one strategy")
	}
	strategy, value := node.Content[0].Value, node.Content[1]
	switch strategy {
	case "link":
		p.Type = "link_header"
		return value.Decode(&p.Rel)
	case "next_url":
		p.Type = "next_url"
		return value.Decode(&p.NextURLPath)
	case "cursor":
		if err := p.decodeCursor(value); err != nil {
			return err
		}
	case "last_record":
		if err := p.decodeLastRecord(value); err != nil {
			return err
		}
	case "offset":
		if err := p.decodeOffset(value); err != nil {
			return err
		}
	case "page":
		if err := p.decodePage(value); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown pagination strategy %q", strategy)
	}
	return nil
}

func (p *PaginationSpec) decodeCursor(value *yaml.Node) error {
	var spec struct {
		Response       string `yaml:"response"`
		Request        string `yaml:"request"`
		More           string `yaml:"more"`
		NullTerminates bool   `yaml:"null_terminates"`
		StopOnEmpty    bool   `yaml:"stop_on_empty"`
		Strict         bool   `yaml:"strict"`
	}
	if err := value.Decode(&spec); err != nil {
		return err
	}
	target, param, err := splitRequestTarget(spec.Request, "cursor")
	if err != nil {
		return err
	}
	p.Strict = spec.Strict
	p.StopOnEmpty = spec.StopOnEmpty
	p.Type, p.CursorPath, p.InjectInto, p.CursorParam, p.HasMorePath, p.AllowNullTerminates = "cursor", spec.Response, target, param, spec.More, spec.NullTerminates
	return nil
}

func (p *PaginationSpec) decodeLastRecord(value *yaml.Node) error {
	var spec struct {
		Field    string `yaml:"field"`
		Request  string `yaml:"request"`
		PageSize int    `yaml:"page_size"`
	}
	if err := value.Decode(&spec); err != nil {
		return err
	}
	target, param, err := splitRequestTarget(spec.Request, "last_record")
	if err != nil {
		return err
	}
	p.Type, p.LastRecordField, p.InjectInto, p.CursorParam, p.PageSize = "last_record", spec.Field, target, param, spec.PageSize
	return nil
}

func (p *PaginationSpec) decodeOffset(value *yaml.Node) error {
	var spec struct {
		Last           string `yaml:"last"`
		Start          int    `yaml:"start"`
		PageSizeFrom   string `yaml:"page_size_from"`
		More           string `yaml:"more"`
		VerifyBoundary bool   `yaml:"verify_boundary"`
		Next           string `yaml:"next"`
		Offset         string `yaml:"offset"`
		Limit          string `yaml:"limit"`
		PageSize       int    `yaml:"page_size"`
	}
	if err := value.Decode(&spec); err != nil {
		return err
	}
	if spec.Last != "" && (spec.More != "" || spec.Next != "") {
		return fmt.Errorf("pagination cannot combine last with another continuation signal")
	}
	p.LastPagePath = spec.Last
	offsetTarget, offsetParam := paginationTarget(spec.Offset)
	limitTarget, limitParam := paginationTarget(spec.Limit)
	if offsetTarget != limitTarget || (offsetTarget != "query" && offsetTarget != "body" && offsetTarget != "state") {
		return fmt.Errorf("offset pagination fields must share a query, body, or state target")
	}
	p.Start, p.PageSizeFrom = spec.Start, spec.PageSizeFrom
	if spec.More != "" && spec.Next != "" {
		return fmt.Errorf("offset pagination cannot combine more and next")
	}
	p.VerifyBoundary = spec.VerifyBoundary
	p.HasMorePath, p.NextOffsetPath = spec.More, spec.Next
	p.Type, p.OffsetParam, p.LimitParam, p.PageSize, p.OffsetInjectInto = "offset", offsetParam, limitParam, spec.PageSize, offsetTarget
	return nil
}

func (p *PaginationSpec) decodePage(value *yaml.Node) error {
	var spec struct {
		Number     string `yaml:"number"`
		Size       string `yaml:"size"`
		PageSize   int    `yaml:"page_size"`
		Last       string `yaml:"last"`
		TotalPages string `yaml:"total_pages"`
		More       string `yaml:"more"`
		Start      *int   `yaml:"start"`
	}
	if err := value.Decode(&spec); err != nil {
		return err
	}
	if spec.Last != "" && (spec.More != "" || spec.TotalPages != "") {
		return fmt.Errorf("pagination cannot combine last with another continuation signal")
	}
	p.LastPagePath = spec.Last
	numberTarget, numberParam := paginationTarget(spec.Number)
	sizeTarget, sizeParam := paginationTarget(spec.Size)
	if numberTarget != sizeTarget || (numberTarget != "query" && numberTarget != "body") {
		return fmt.Errorf("page pagination fields must share a query or body target")
	}
	p.Type, p.PageParam, p.SizeParam, p.PageSize, p.TotalPagesPath = "page", numberParam, sizeParam, spec.PageSize, spec.TotalPages
	p.InjectInto, p.HasMorePath = numberTarget, spec.More
	if spec.Start != nil {
		if *spec.Start != 0 && *spec.Start != 1 {
			return fmt.Errorf("page pagination start must be 0 or 1")
		}
		p.ZeroBasedPages = *spec.Start == 0
	}
	return nil
}

func splitRequestTarget(request, strategy string) (string, string, error) {
	target, param, ok := strings.Cut(request, ".")
	if !ok || (target != "query" && target != "body" && target != "header") {
		return "", "", fmt.Errorf("%s.request must be query.<name>, body.<path>, or header.<name>", strategy)
	}
	return target, param, nil
}

// paginationTarget defaults bare page and offset parameter names to query
// targets. Only known injection targets act as prefixes, so a dotted query
// parameter name like pagination.page passes through verbatim.
func paginationTarget(field string) (string, string) {
	for _, target := range []string{"query", "body", "header", "state"} {
		if param, ok := strings.CutPrefix(field, target+"."); ok {
			return target, param
		}
	}
	return "query", field
}

// IncrementalSpec configures watermark-based incremental extraction.
type IncrementalSpec struct {
	// BodyValue wraps a watermark in a JSON object or array at StartParam.
	// Omit the entire parameter until a lower bound is available.
	BodyValue        any    `yaml:"body_value,omitempty"`
	CommitOnComplete bool   `yaml:"commit_on_complete,omitempty"`
	ValueSuffix      string `yaml:"value_suffix,omitempty"`
	// ResponseCursor persists an opaque terminal response token across runs.
	ResponseCursor string `yaml:"response_cursor,omitempty"`
	CursorField    string `yaml:"cursor_field"`
	// CursorPath is resolved from the projected field declaration after parsing.
	// It is runtime-only; manifests continue to name the output cursor field.
	CursorPath string `yaml:"-"`
	CursorUnit string `yaml:"-"`
	StartParam string `yaml:"start_param"`
	// EndParam names the request parameter that receives the extraction's
	// upper bound, the time the extraction started. It goes to the same
	// target as start_param, rendered with value_date_format and without the
	// value prefix or suffix. Mixpanel's raw export, for example, rejects a
	// window without an end date and one that ends after today.
	EndParam string `yaml:"end_param,omitempty" json:",omitempty"`
	// EndLagSeconds moves the end_param bound back from the run start. APIs
	// that reject an end date after "today" in an account time zone, such as
	// Mixpanel, take 86400 so a run just after midnight UTC never asks for
	// tomorrow in a zone behind UTC.
	EndLagSeconds int    `yaml:"end_lag_seconds,omitempty" json:",omitempty"`
	InjectInto    string `yaml:"inject_into"` // query | body | header
	Initial       string `yaml:"initial,omitempty"`
	CheckpointKey string `yaml:"checkpoint_key,omitempty"`
	// Comparator selects watermark-advance ordering. lex (default) compares as
	// strings; numeric parses both sides as float64; time parses timestamps
	// with the layouts APIs commonly emit, and cursor values are normalized
	// to RFC3339 first, so colon-less offsets (Jira) are accepted.
	Comparator string `yaml:"comparator,omitempty"` // lex | numeric | time
	// OverlapSeconds re-fetches a sliding window before a time or numeric
	// timestamp cursor to tolerate retroactive updates behind the max.
	OverlapSeconds int `yaml:"overlap_seconds,omitempty"`
	// ValuePrefix is prepended to the watermark value when it is injected
	// into the request (query, header, or body). The stored checkpoint and
	// all comparisons keep the raw value; only the wire representation is
	// prefixed. FHIR search needs `_lastUpdated=ge<ts>` — a bare timestamp
	// carries `eq` semantics and would silently return the wrong result set.
	ValuePrefix string `yaml:"value_prefix,omitempty"`
	// ValueDateFormat reformats a time-comparator watermark before it is
	// injected, so APIs that reject RFC3339 can still be filtered. It is a
	// Go time layout (for example "2006-01-02 15:04") or the special value
	// "epoch_millis" / "epoch_seconds", which renders the watermark as
	// Unix time. The stored checkpoint and all comparisons keep the
	// normalized RFC3339 value; only the wire representation changes. Jira JQL date
	// fields accept an unquoted epoch-milliseconds number, which no raw
	// RFC3339 watermark can express.
	ValueDateFormat string `yaml:"value_date_format,omitempty"`
}

// ValidateValueDateFormat reports whether format is a usable wire format
// for a time watermark. The empty format leaves the RFC3339 value alone,
// epoch_millis and epoch_seconds render Unix time, and anything else must
// be a Go time layout that renders at least one time-dependent element.
// A layout with no reference-time element, such as YYYY-MM-DD, would
// render the same literal string for every watermark, so it is rejected.
func ValidateValueDateFormat(format string) error {
	switch format {
	case "", "epoch_millis", "epoch_seconds":
		return nil
	}
	first := time.Date(2006, time.January, 2, 15, 4, 5, 0, time.UTC)
	second := time.Date(2007, time.March, 4, 16, 5, 6, 0, time.UTC)
	if first.Format(format) == second.Format(format) {
		return fmt.Errorf("value_date_format %q renders the same value for every watermark, use a Go time layout (for example %q) or epoch_millis/epoch_seconds", format, "2006-01-02")
	}
	return nil
}

// DurableCheckpointKey returns the stable storage key for this watermark.
func (s IncrementalSpec) DurableCheckpointKey() string {
	if s.CheckpointKey != "" {
		return s.CheckpointKey
	}
	if s.ResponseCursor != "" {
		return "response_token:" + s.ResponseCursor
	}
	return s.CursorField
}

// ParentRef declares a child resource's dependency on a parent. The parent's
// `capture` block dictates which fields land in the `parent.*` template scope
// of child requests; ParentRef carries no field list of its own.
type ParentRef struct {
	Resource    string `yaml:"resource"`
	Concurrency int    `yaml:"concurrency,omitempty"`
	// Since names a captured parent field that gates fan-out. Parents whose
	// value is empty are skipped; on an incremental run, parents whose value
	// sorts before the child's effective start are skipped too.
	Since string `yaml:"since,omitempty"`
}

// StreamSpec configures streaming-mode decoding of a resource's response.
type StreamSpec struct {
	Type        string `yaml:"type"` // ndjson | sse | chunked_array
	EventFilter string `yaml:"event_filter,omitempty"`
	// ArrayPath (chunked_array only) is a dot-path to the wrapping array
	// inside the response body. Example: `data.items` for `{"data":{"items":[...]}}`.
	// Empty string means the array is at the document root.
	ArrayPath string `yaml:"array_path,omitempty"`
	// MaxElementBytes caps per-element size for chunked_array. Zero means
	// no cap (relies on the connector-level response size cap).
	MaxElementBytes int `yaml:"max_element_bytes,omitempty"`
}

// Load reads, parses, validates, and version-checks a manifest at path.
func Load(path string) (*Manifest, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("read manifest: %w", err)
	}
	defer func() { _ = root.Close() }()
	return LoadFS(root.FS(), filepath.Base(path))
}

// Parse validates + decodes a YAML manifest byte slice. Two-phase validation:
// grammar (shape + enum membership) before decode, semantics (cross-field
// rules) after. Semantic errors are aggregated — every problem found in one
// pass is reported, not just the first. The returned error wraps
// errs.ErrManifestValidate.
func Parse(data []byte) (*Manifest, error) {
	if err := ValidateGrammar(data); err != nil {
		return nil, fmt.Errorf("manifest grammar: %w", err)
	}
	var m Manifest
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("parse manifest: %w", err)
	}
	if len(m.Includes) > 0 {
		return nil, fmt.Errorf("manifest includes require Load or LoadFS with a filesystem")
	}
	if m.Version != SupportedVersion {
		return nil, fmt.Errorf("unsupported manifest version %d (want %d)", m.Version, SupportedVersion)
	}
	m.Normalize()
	if err := m.validateSemantics(); err != nil {
		return nil, err
	}
	return &m, nil
}
