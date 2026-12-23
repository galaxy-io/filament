package manifest

import (
	"fmt"
	"maps"
	"net/textproto"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/galaxy-io/filament/connectors/http/errs"
	"github.com/galaxy-io/filament/connectors/http/internal/timestamps"
	"github.com/galaxy-io/filament/connectors/http/template"
)

// Default values applied by Normalize. Documented here rather than scattered
// across schema comments so the source of truth is the code.
const (
	DefaultMode         = "paginated"
	DefaultResponseRoot = "object"
)

// Normalize fills in declared defaults. Run before validate so subsequent
// checks see resolved values rather than empty fields.
func (m *Manifest) Normalize() {
	for i := range m.Resources {
		r := &m.Resources[i]
		m.normalizeResourceFields(r)
		if r.Mode == ModeWebhook {
			normalizeWebhookResource(r)
			continue
		}
		// Export requests have their own HTTP and decoding settings. Resource
		// defaults must not accidentally paginate a job or change its payload.
		if r.Mode == "export" {
			if r.ForEach != "" {
				if r.Parent == nil {
					r.Parent = &ParentRef{}
				}
				if r.Parent.Resource == "" {
					r.Parent.Resource = r.ForEach
				}
			}
			continue
		}
		for name, ref := range r.Params {
			r.Path = strings.ReplaceAll(r.Path, "{"+name+"}", referenceTemplate(ref))
		}
		if r.Method == "" {
			r.Method = m.Defaults.Method
		}
		r.Headers = mergeStringDefaults(m.Defaults.Headers, r.Headers)
		r.Query = mergeStringDefaults(m.Defaults.Query, r.Query)
		if r.Response.Root == "" {
			r.Response.Root = m.Defaults.Response.Root
		}
		if r.Response.RecordsPath == "" {
			r.Response.RecordsPath = m.Defaults.Response.RecordsPath
		}
		if r.Response.Cardinality == "" {
			r.Response.Cardinality = m.Defaults.Response.Cardinality
		}
		if r.Response.PollPending == nil {
			r.Response.PollPending = m.Defaults.Response.PollPending
		}
		if r.Response.Error == nil {
			r.Response.Error = m.Defaults.Response.Error
		}
		if r.Response.Records == "" && r.Records == "" {
			r.Response.Records = m.Defaults.Response.Records
		}
		if r.Response.Pagination == nil && r.Pagination.Type == "" {
			r.Response.Pagination = m.Defaults.Response.Pagination
		}
		if r.Response.Pagination != nil {
			r.Pagination = *r.Response.Pagination
		}
		// A missing records envelope cannot certify an empty scan.
		if r.Pagination.VerifyBoundary {
			r.Response.StrictRecords = true
		}
		if r.Response.Records != "" {
			r.Records = r.Response.Records
		}
		if r.Pagination.Type == "" {
			r.Pagination = m.Defaults.Pagination
		}
		if r.Records != "" {
			if r.Records == "$" {
				r.Response.Root = "array"
				r.Response.RecordsPath = ""
			} else {
				r.Response.Root = "object"
				r.Response.RecordsPath = strings.TrimPrefix(r.Records, "$.")
			}
		}
		if r.ForEach != "" {
			if r.Parent == nil {
				r.Parent = &ParentRef{}
			}
			if r.Parent.Resource == "" {
				r.Parent.Resource = r.ForEach
			}
		}
		if r.Pagination.Type == "none" {
			r.Pagination.Type = ""
		}
		if r.Mode == "" {
			r.Mode = DefaultMode
		}
		if r.Response.Root == "" {
			r.Response.Root = DefaultResponseRoot
		}
	}
}

func mergeStringDefaults(defaults, local map[string]string) map[string]string {
	if len(defaults) == 0 {
		return local
	}
	out := make(map[string]string, len(defaults)+len(local))
	for k, v := range defaults {
		out[k] = v
	}
	for k, v := range local {
		out[k] = v
	}
	return out
}

// validateSemantics runs every cross-field check and aggregates issues into a
// single error so manifest authors see all problems on one run instead of
// fixing them one at a time. Pairs with ValidateGrammar (shape/enum) — this
// runs after decode, against the typed Manifest, and enforces rules the
// grammar can't express (parent cycles, key collisions, scope-restricted
// templates).
//
//nolint:gocyclo,funlen // linear sequence of independent field validations
func (m *Manifest) validateSemantics() error {
	var agg errs.ManifestErrors
	if m.Defaults.Response.Empty != nil {
		_ = agg.Addf("defaults.response.empty", "must be declared on individual resources")
	}

	for name, spec := range m.Config {
		if spec.Order < 0 {
			_ = agg.Addf("config."+name+".order", "must be nonnegative")
		}
		for value := range spec.EnumLabels {
			if (spec.Type != "enum" && spec.Type != "list") || !slices.Contains(spec.Enum, value) {
				_ = agg.Addf("config."+name+".enum_labels", "label references unknown enum option %q", value)
			}
		}
		if spec.VisibleWhen == nil {
			continue
		}
		condition := spec.VisibleWhen
		controller, ok := m.Config[condition.Field]
		if !ok || condition.Field == name || controller.Type != "enum" || controller.VisibleWhen != nil || (controller.Scope == "pipeline") != (spec.Scope == "pipeline") {
			_ = agg.Addf("config."+name+".visible_when", "must reference an unconditional enum field in the same scope")
			continue
		}
		for _, value := range condition.Values {
			if !slices.Contains(controller.Enum, value) {
				_ = agg.Addf("config."+name+".visible_when", "unknown option %q", value)
			}
		}
	}

	if m.Name == "" {
		_ = agg.Addf("name", "is required")
	}
	// A manifest that only receives webhooks makes no request, so a
	// connection block would configure nothing and its auth could demand
	// credentials no request sends.
	c := m.Connection
	switch {
	case !m.OnlyWebhooks():
		if c.BaseURL == "" {
			_ = agg.Addf("connection.base_url", "is required")
		}
	case c.BaseURL != "" || c.BaseURLField != "" || len(c.BaseURLs) > 0 || len(c.Headers) > 0 || (c.Auth.Type != "" && c.Auth.Type != "none"):
		_ = agg.Addf("connection", "a manifest with only webhook resources makes no request: omit connection")
	}

	// Connection-level templated fields. Headers run per-request (full scope
	// available); base_url and auth params run at connection scope only —
	// `parent` and `cursor` make no sense there and a referenced scope that
	// won't ever resolve must surface at load time, not as a 401 on first
	// request. base_url is rendered once at Configure, so it shares auth's
	// scope set; regional APIs use it to select a host from config.
	for k, v := range m.Connection.Headers {
		validateTemplate(&agg, fmt.Sprintf("connection.headers[%q]", k), v)
	}
	validateTemplateScopes(&agg, "connection.base_url", m.Connection.BaseURL, template.AuthScopes)
	validateVersionHeaders(&agg, m)
	validateAuthParams(&agg, "connection.auth", m.Connection.Auth.Params)
	validateManagedAuth(&agg, m, m.Connection.Auth)
	for name, spec := range m.Config {
		if spec.Pattern != "" {
			if _, err := regexp.Compile(spec.Pattern); err != nil {
				_ = agg.Addf("config."+name+".pattern", "invalid regular expression")
			}
		}
		if spec.Minimum != nil && spec.Maximum != nil && *spec.Minimum > *spec.Maximum {
			_ = agg.Addf("config."+name, "minimum exceeds maximum")
		}
		for _, key := range spec.Requires {
			if _, ok := m.Config[key]; !ok {
				_ = agg.Addf("config."+name+".requires", "unknown config field %s", key)
			}
		}
		if spec.Before != "" && (spec.Format != "date" || m.Config[spec.Before].Format != "date") {
			_ = agg.Addf("config."+name+".before", "requires date fields")
		}
	}
	if (m.Connection.BaseURLField == "") != (len(m.Connection.BaseURLs) == 0) {
		_ = agg.Addf("connection.base_urls", "base_url_field and base_urls must be supplied together")
	}
	for key, value := range m.Connection.BaseURLs {
		validateTemplateScopes(&agg, "connection.base_urls."+key, value, template.AuthScopes)
	}

	names := make(map[string]struct{}, len(m.Resources))
	byName := make(map[string]*Resource, len(m.Resources))
	for i := range m.Resources {
		r := &m.Resources[i]
		path := fmt.Sprintf("resources[%d]", i)
		if r.Name == "" {
			_ = agg.Addf(path+".name", "is required")
			continue
		}
		byName[r.Name] = r
		path = fmt.Sprintf("resources[%q]", r.Name)
		for j, fieldSet := range r.UseFields {
			if _, ok := m.FieldSets[fieldSet]; !ok {
				_ = agg.Addf(fmt.Sprintf("%s.use_fields[%d]", path, j), "unknown field set %q", fieldSet)
			}
		}
		if _, dup := names[r.Name]; dup {
			_ = agg.Addf(path, "duplicate resource name")
		}
		names[r.Name] = struct{}{}

		if r.Path == "" && r.Mode != "export" && r.Mode != ModeWebhook {
			_ = agg.Addf(path+".path", "is required")
		}
		if r.Parent != nil && r.Parent.Resource == "" {
			_ = agg.Addf(path+".parent.resource", "is required")
		}
		if r.CaptureOnly {
			if len(r.Capture) == 0 {
				_ = agg.Addf(path+".capture_only", "requires a capture block")
			}
			if r.Incremental != nil {
				_ = agg.Addf(path+".capture_only", "cannot be combined with incremental")
			}
			if r.Mode == "stream" {
				_ = agg.Addf(path+".capture_only", "is not supported for stream resources")
			}
		}

		validateTemplate(&agg, path+".emit_as", r.EmitAs)
		validateTemplate(&agg, path+".path", r.Path)
		validateExport(&agg, path, *r)
		validateResourceWrites(&agg, m, path, r)

		if r.Response.Unwrap != nil && r.Response.Unwrap.Tag == r.Response.Unwrap.Remainder {
			_ = agg.Addf(path+".response.unwrap", "tag and remainder must name distinct fields")
		}
		for field, expected := range r.Response.Match {
			validateTemplateScopes(&agg, path+".response.match."+field, expected, []string{"config", "parent"})
		}
		for _, key := range r.RequiredConfig {
			if _, ok := m.Config[key]; !ok {
				_ = agg.Addf(path+".required_config", "unknown config field %s", key)
			}
		}
		if r.ForEachConfig != "" {
			if _, ok := m.Config[r.ForEachConfig]; !ok {
				_ = agg.Addf(path+".for_each_config", "unknown config field")
			}
			if r.Parent != nil || r.Incremental != nil || r.Mode != "paginated" {
				_ = agg.Addf(path+".for_each_config", "requires a top-level full-read paginated resource")
			}
		}
		if r.Incremental != nil && r.Incremental.CommitOnComplete && (r.EmitAs != "" || r.Mode != "paginated" || r.Incremental.ResponseCursor != "") {
			_ = agg.Addf(path+".incremental.commit_on_complete", "requires a paginated row cursor without emit_as")
		}
		if r.Pagination.PageSizeFrom != "" && m.Config[r.Pagination.PageSizeFrom].Type != "int" {
			_ = agg.Addf(path+".pagination", "page_size_from must name an integer config field")
		}
		fieldNames := make(map[string]struct{}, len(r.Fields))
		for j, f := range r.Fields {
			fieldPath := fmt.Sprintf("%s.fields[%d]", path, j)
			if f.Name == "" {
				_ = agg.Addf(fieldPath+".name", "is required")
			}
			if _, dup := fieldNames[f.Name]; f.Name != "" && dup {
				_ = agg.Addf(fieldPath+".name", "duplicate field name %q", f.Name)
			}
			fieldNames[f.Name] = struct{}{}
			if f.Precision != 0 || f.Scale != 0 {
				if f.Type != "decimal" || f.Precision < 1 || f.Precision > 38 || f.Scale < 0 || f.Scale > f.Precision {
					_ = agg.Addf(fieldPath, "precision and scale require a valid decimal128 declaration")
				}
			}
			if f.Unit != "" && ((f.Type != "timestamp" && f.Type != "timestamptz") || !timestamps.ValidUnit(f.Unit)) {
				_ = agg.Addf(fieldPath+".unit", "requires a timestamp or timestamptz with seconds, milliseconds or microseconds")
			}
			if f.Rounding != "" && (f.Rounding != "half_even" || f.Type != "decimal" || f.Precision == 0) {
				_ = agg.Addf(fieldPath+".rounding", "requires a fixed decimal with half_even rounding")
			}
			if f.Value != nil {
				validateTemplateScopes(&agg, fieldPath+".value", *f.Value, []string{"config", "parent"})
				if len(f.Tuple) > 0 || len(f.Shape) > 0 || f.Mode != "" || f.MaxString != "" {
					_ = agg.Addf(fieldPath, "value cannot be combined with another projection")
				}
			}
			if len(f.Tuple) > 0 && (f.Type != "string" || len(f.Shape) > 0 || f.Mode != "" || f.MaxString != "") {
				_ = agg.Addf(fieldPath, "tuple requires a string field without another projection")
			}
			if f.Type == "" {
				_ = agg.Addf(fieldPath+".type", "is required")
			}
			if f.Path == "" && len(f.Shape) == 0 && f.Delivery == "" {
				_ = agg.Addf(fieldPath+".path", "either path or shape is required")
			}
			if f.Mode != "" && f.Mode != "raw" && f.Mode != "remainder" {
				_ = agg.Addf(fieldPath+".mode", "must be raw or remainder")
			}
			if f.Mode == "remainder" && f.Type != "json" {
				_ = agg.Addf(fieldPath+".mode", "remainder is only supported for json fields")
			}
			if f.MaxString != "" && (f.Type != "string" || !f.Nullable || len(f.Shape) > 0 || f.Mode != "") {
				_ = agg.Addf(path+".fields", "max_string requires a nullable string field without shape or mode")
			}
			if len(f.Shape) > 0 && f.Type != "json" {
				_ = agg.Addf(fieldPath+".shape", "shape is only supported for json fields")
			}
			if len(f.Shape) > 0 && f.Mode == "remainder" {
				_ = agg.Addf(fieldPath+".shape", "shape cannot be combined with remainder mode")
			}
		}
		for _, override := range r.FieldOverrides {
			if _, ok := fieldNames[override.Name]; !ok {
				_ = agg.Addf(path+".field_overrides", "unknown field %q", override.Name)
			}
		}
		for _, pk := range r.PrimaryKey {
			if len(r.Fields) > 0 {
				if _, ok := fieldNames[pk]; !ok {
					_ = agg.Addf(path+".primary_key", "field %q must be declared in fields", pk)
				}
			}
		}
		for k, v := range r.Query {
			validateTemplate(&agg, fmt.Sprintf("%s.query[%q]", path, k), v)
		}
		for k, v := range r.Headers {
			validateTemplate(&agg, fmt.Sprintf("%s.headers[%q]", path, k), v)
		}
		validateTemplateAny(&agg, path+".body.template", r.Body.Template)

		// Enum membership. KnownFields catches unknown field names; these
		// catch unknown values for known fields. Empty string is permitted
		// for fields that have a Normalize-applied default; Normalize ran
		// before validateSemantics so any "" still here means the manifest
		// authors intentionally cleared it.
		if err := checkEnum(r.Method, ValidHTTPMethods); err != nil {
			_ = agg.Addf(path+".method", "%v", err)
		}
		if err := checkEnum(r.Mode, ValidModes); err != nil {
			_ = agg.Addf(path+".mode", "%v", err)
		}
		if err := checkEnum(r.Body.Encoding, ValidBodyEncodings); err != nil {
			_ = agg.Addf(path+".body.encoding", "%v", err)
		}
		if err := checkEnum(r.Response.Root, ValidResponseRoots); err != nil {
			_ = agg.Addf(path+".response.root", "%v", err)
		}
		if r.Response.Cardinality != "" && r.Response.Cardinality != "many" && r.Response.Cardinality != "one" {
			_ = agg.Addf(path+".response.cardinality", "must be many or one")
		}
		if empty := r.Response.Empty; empty != nil {
			if empty.Status < 400 || empty.Status > 499 {
				_ = agg.Addf(path+".response.empty.status", "must be a 4xx status")
			}
			if empty.StatusOnly {
				if empty.Status != 404 || empty.BodyPath != "" || empty.BodyEquals != nil {
					_ = agg.Addf(path+".response.empty", "status_only requires status 404 without body_path or body_equals")
				}
			} else if empty.BodyPath == "" || len(empty.BodyEquals) == 0 || slices.Contains(empty.BodyEquals, "") {
				_ = agg.Addf(path+".response.empty", "requires a body_path and a nonempty array of messages in body_equals")
			}
		}
		if err := checkEnum(r.Pagination.Type, ValidPaginationTypes); err != nil {
			_ = agg.Addf(path+".pagination.type", "%v", err)
		}
		if err := checkEnum(r.Pagination.InjectInto, ValidPaginationInject); err != nil {
			_ = agg.Addf(path+".pagination.inject_into", "%v", err)
		}
		if r.Pagination.Type == "last_record" {
			if r.Pagination.LastRecordField == "" {
				_ = agg.Addf(path+".pagination.last_record_field", "is required")
			}
			if r.Pagination.InjectInto != "query" && r.Pagination.InjectInto != "body" && r.Pagination.InjectInto != "header" {
				_ = agg.Addf(path+".pagination.inject_into", "last_record requires query, body, or header")
			}
			if r.Pagination.CursorParam == "" {
				_ = agg.Addf(path+".pagination.cursor_param", "is required")
			}
			if r.Pagination.PageSize <= 0 {
				_ = agg.Addf(path+".pagination.page_size", "must be greater than 0")
			}
		}
		if r.Pagination.Strict && (r.Pagination.Type != "cursor" || r.Pagination.HasMorePath == "" || r.Response.RecordsPath == "") {
			_ = agg.Addf(path+".pagination", "strict cursor pagination requires more and records paths")
		}
		if r.Incremental != nil && r.Incremental.ResponseCursor != "" {
			spec := r.Incremental
			if spec.CursorField != "" || spec.Comparator != "" || spec.OverlapSeconds != 0 || spec.EndParam != "" {
				_ = agg.Addf(path+".incremental", "response_cursor cannot use a row cursor, comparator, overlap, or end_param")
			}
			if r.Parent != nil || r.Stream != nil || r.EmitAs != "" || r.CaptureOnly {
				_ = agg.Addf(path+".incremental", "response_cursor requires a top-level, non-streaming resource")
			}
			if r.Pagination.Type != "cursor" || r.Pagination.CursorPath != spec.ResponseCursor || r.Pagination.CursorParam != spec.StartParam || r.Pagination.InjectInto != spec.InjectInto || r.Pagination.HasMorePath == "" || r.Response.RecordsPath == "" {
				_ = agg.Addf(path+".incremental", "response_cursor requires matching cursor pagination with an explicit more path and records path")
			}
		}
		if p := r.Pagination; p.VerifyBoundary {
			field := path + ".response.pagination.offset.verify_boundary"
			if p.NextOffsetPath == "" || p.PageSize < 2 || p.PageSizeFrom != "" {
				_ = agg.Addf(field, "requires next and a fixed page_size of at least 2")
			}
			if r.Mode != "paginated" || r.Parent != nil || !r.RestartOnResume || len(r.PrimaryKey) == 0 {
				_ = agg.Addf(field, "requires a top-level paginated resource with restart_on_resume and a primary key")
			}
			if r.Incremental != nil && !r.Incremental.CommitOnComplete {
				_ = agg.Addf(field, "requires commit_on_complete for incremental reads")
			}
		}
		if spec := r.Incremental; spec != nil && spec.BodyValue != nil {
			field := path + ".incremental.body_value"
			if r.Pagination.Type == "next_url" || r.Pagination.Type == "link_header" {
				_ = agg.Addf(field, "cannot use next_url or link pagination because continuation URLs bypass watermark injection")
			}
			body, object := r.Body.Template.(map[string]any)
			if spec.InjectInto != "body" || spec.ResponseCursor != "" || !object || r.Body.Encoding != "json" || r.Mode != "paginated" {
				_ = agg.Addf(field, "requires a paginated field watermark injected into a JSON object body")
			}
			if _, exists := body[spec.StartParam]; exists {
				_ = agg.Addf(field, "would overwrite the existing body parameter %q", spec.StartParam)
			}
			// A constant filter would silently ignore the checkpoint.
			a, err := spec.RenderBodyValue("first")
			b, _ := spec.RenderBodyValue("second")
			if err != nil {
				_ = agg.Addf(field, "%v", err)
			} else if reflect.DeepEqual(a, b) {
				_ = agg.Addf(field, "must reference {{ state.value }}")
			}
		}
		if r.Incremental != nil && r.Incremental.ResponseCursor == "" {
			if r.Incremental.CursorField == "" {
				_ = agg.Addf(path+".incremental.cursor_field", "is required")
			}
			if r.Incremental.StartParam == "" {
				_ = agg.Addf(path+".incremental.start_param", "is required")
			}
			if err := checkEnum(r.Incremental.InjectInto, ValidIncrementalInject); err != nil {
				_ = agg.Addf(path+".incremental.inject_into", "%v", err)
			}
			if err := checkEnum(r.Incremental.Comparator, ValidComparators); err != nil {
				_ = agg.Addf(path+".incremental.comparator", "%v", err)
			}
			if r.Incremental.OverlapSeconds > 0 && r.Incremental.Comparator != "time" && r.Incremental.Comparator != "numeric" {
				_ = agg.Addf(path+".incremental.overlap_seconds", "requires comparator time or numeric")
			}
			if r.Incremental.ValueDateFormat != "" && r.Incremental.Comparator != "time" {
				_ = agg.Addf(path+".incremental.value_date_format", "requires comparator time")
			}
			if err := ValidateValueDateFormat(r.Incremental.ValueDateFormat); err != nil {
				_ = agg.Addf(path+".incremental.value_date_format", "%v", err)
			}
			cursor, found := IncrementalCursorField(*r)
			if err := validateIncrementalInitial(*r.Incremental, cursor.Unit); err != nil {
				_ = agg.Addf(path+".incremental.initial", "%v", err)
			}
			if !found {
				_ = agg.Addf(path+".incremental.cursor_field", "field %q must be declared and projected in fields", r.Incremental.CursorField)
			} else {
				if cursor.Nullable {
					_ = agg.Addf(path+".incremental.cursor_field", "field %q must be non-nullable", cursor.Name)
				}
				if !incrementalTypeCompatible(r.Incremental.Comparator, cursor.Type) {
					_ = agg.Addf(path+".incremental.comparator", "comparator %q is incompatible with cursor field %q type %q", comparatorName(r.Incremental.Comparator), cursor.Name, cursor.Type)
				}
			}
			if paginationInjectionCollides(r.Pagination, *r.Incremental) {
				_ = agg.Addf(path+".incremental.start_param", "conflicts with the pagination injection target %s.%s", r.Incremental.InjectInto, r.Incremental.StartParam)
			}
			if r.Incremental.EndLagSeconds != 0 && r.Incremental.EndParam == "" {
				_ = agg.Addf(path+".incremental.end_lag_seconds", "requires end_param")
			}
			if end := r.Incremental.EndParam; end != "" {
				if r.Incremental.Comparator != "time" {
					_ = agg.Addf(path+".incremental.end_param", "requires comparator time")
				}
				if r.Mode == "export" {
					_ = agg.Addf(path+".incremental.end_param", "is not supported by export resources")
				}
				if end == r.Incremental.StartParam {
					_ = agg.Addf(path+".incremental.end_param", "must differ from start_param")
				}
				endSpec := *r.Incremental
				endSpec.StartParam = end
				if paginationInjectionCollides(r.Pagination, endSpec) {
					_ = agg.Addf(path+".incremental.end_param", "conflicts with the pagination injection target %s.%s", r.Incremental.InjectInto, end)
				}
			}
		}
		if r.Stream != nil {
			if err := checkEnum(r.Stream.Type, ValidStreamTypes); err != nil {
				_ = agg.Addf(path+".stream.type", "%v", err)
			}
		}
	}

	seenKinds := make(map[string]struct{}, len(m.Discovery.Resources))
	if m.Discovery.Mode == "" {
		m.Discovery.Mode = "static"
	}
	if m.Discovery.Mode != "static" && m.Discovery.Mode != "dynamic" {
		_ = agg.Addf("discovery.mode", "must be static or dynamic")
	}
	if m.Discovery.Mode == "static" && len(m.Discovery.Resources) > 0 {
		_ = agg.Addf("discovery.resources", "must be empty in static mode")
	}
	if m.Discovery.Mode == "dynamic" && len(m.Discovery.Resources) == 0 {
		_ = agg.Addf("discovery.resources", "must not be empty in dynamic mode")
	}
	for i, name := range m.Discovery.Include {
		if _, ok := names[name]; !ok {
			_ = agg.Addf(fmt.Sprintf("discovery.include[%d]", i), "unknown resource %q", name)
		} else if byName[name].CaptureOnly {
			_ = agg.Addf(fmt.Sprintf("discovery.include[%d]", i), "resource %q is capture_only", name)
		} else if byName[name].IsWebhook() {
			_ = agg.Addf(fmt.Sprintf("discovery.include[%d]", i), "resource %q receives webhooks and is discovered from the webhook block", name)
		}
	}
	if m.Discovery.Mode == "dynamic" && len(m.Discovery.Include) > 0 {
		_ = agg.Addf("discovery.include", "is only supported in static mode")
	}
	if m.Discovery.Mode != "static" && m.Discovery.DefaultResources != nil {
		_ = agg.Addf("discovery.default_resources", "is only supported in static mode")
	}
	for i, name := range m.Discovery.DefaultResources {
		path := fmt.Sprintf("discovery.default_resources[%d]", i)
		_, known := names[name]
		switch {
		case !known:
			_ = agg.Addf(path, "unknown resource %q", name)
		case byName[name].CaptureOnly:
			_ = agg.Addf(path, "resource %q is capture_only", name)
		case byName[name].IsWebhook():
			_ = agg.Addf(path, "resource %q receives webhooks and is discovered from the webhook block", name)
		case len(m.Discovery.Include) > 0 && !slices.Contains(m.Discovery.Include, name):
			_ = agg.Addf(path, "resource %q is not in discovery.include", name)
		}
	}
	for i := range m.Discovery.Resources {
		path := fmt.Sprintf("discovery[%d]", i)
		validateDiscovery(&agg, path, &m.Discovery.Resources[i], names)
		d := m.Discovery.Resources[i]
		if byName[d.From] != nil && byName[d.From].Mode == "export" {
			_ = agg.Addf(path+".from", "exports cannot be used for dynamic discovery")
		}
		for _, target := range d.Scope.AppliesTo {
			if byName[target] != nil && byName[target].Mode == "export" {
				_ = agg.Addf(path+".scope", "export scope injection is not supported")
			}
		}
		kind := m.Discovery.Resources[i].Map.Kind
		if kind == "" {
			continue
		}
		if _, dup := seenKinds[kind]; dup {
			_ = agg.Addf(path+".map.kind", "duplicate kind %q across discovery entries", kind)
		}
		seenKinds[kind] = struct{}{}
	}

	if m.Connection.RateLimit.Burst < 0 {
		_ = agg.Addf("connection.rate_limit.burst", "must be non-negative")
	}
	if m.Connection.RateLimit.Dynamic != nil {
		if err := checkEnum(m.Connection.RateLimit.Dynamic.ResetFormat, ValidRateLimitResetFormats); err != nil {
			_ = agg.Addf("connection.rate_limit.dynamic.reset_format", "%v", err)
		}
	}

	// Parent reference resolution.
	for _, r := range m.Resources {
		if r.Parent == nil {
			continue
		}
		parent, ok := byName[r.Parent.Resource]
		if !ok {
			_ = agg.Addf(fmt.Sprintf("resources[%q].parent.resource", r.Name),
				"unknown parent %q", r.Parent.Resource)
			continue
		}
		if r.Export != nil {
			for _, key := range r.Export.ParentKey {
				if _, ok := parent.Capture[key]; !ok {
					_ = agg.Addf(fmt.Sprintf("resources[%q].export.parent_key", r.Name), "%q is not captured by the parent", key)
				}
			}
		}
		if r.Export != nil {
			visited := map[string]bool{}
			for ancestor := parent; ancestor != nil && !visited[ancestor.Name]; {
				visited[ancestor.Name] = true
				if ancestor.Incremental != nil || ancestor.Mode == "stream" {
					_ = agg.Addf(fmt.Sprintf("resources[%q].parent", r.Name), "export ancestors must be finite full-read indexes without incremental filters")
					break
				}
				if ancestor.Parent == nil {
					break
				}
				// Cycles are checked below; bound this walk independently.
				ancestor = byName[ancestor.Parent.Resource]
			}
		}
		if parent.Mode == "export" {
			_ = agg.Addf(fmt.Sprintf("resources[%q].parent", r.Name), "export resources cannot supply parent captures")
		}
		if r.Parent.Since == "" {
			continue
		}
		if r.Incremental == nil {
			_ = agg.Addf(fmt.Sprintf("resources[%q].parent.since", r.Name), "requires an incremental block")
		}
		if _, captured := parent.Capture[r.Parent.Since]; !captured {
			_ = agg.Addf(fmt.Sprintf("resources[%q].parent.since", r.Name),
				"field %q is not captured by parent %q", r.Parent.Since, r.Parent.Resource)
		}
	}

	validateAfter(&agg, m.Resources, byName)

	// Cycle detection on parent refs. A two-cycle (A → B → A) would crash
	// SortResources with a stack overflow; a longer cycle would loop
	// forever in extract. Catch at load.
	if cycle := detectParentCycle(m.Resources); cycle != nil {
		_ = agg.Addf("resources",
			"parent reference cycle: %s", formatCycle(cycle))
	}

	// CheckpointKey collisions silently destroy each other's persisted
	// cursor. Reject at load with both owners named.
	seen := map[string]string{}
	for _, r := range m.Resources {
		if r.Incremental == nil {
			continue
		}
		key := r.Incremental.DurableCheckpointKey()
		if owner, dup := seen[key]; dup {
			_ = agg.Addf(fmt.Sprintf("resources[%q].incremental.checkpoint_key", r.Name),
				"key %q collides with resources[%q]", key, owner)
		}
		seen[key] = r.Name
	}
	validateWebhook(&agg, m)

	return agg.AsError()
}

// RenderBodyValue preserves the scalar injection used by default. A structured
// value only has access to the formatted lower bound.
func (s IncrementalSpec) RenderBodyValue(value string) (any, error) {
	if s.BodyValue == nil {
		return value, nil
	}
	return template.RenderAny(s.BodyValue, template.Scope{State: map[string]string{"value": value}})
}

// IncrementalCursorField resolves the declared, projectable cursor field for a
// resource. Validation and extraction share this resolver so they cannot
// disagree about parent-scoped or missing fields.
func IncrementalCursorField(resource Resource) (FieldSpec, bool) {
	if resource.Incremental == nil {
		return FieldSpec{}, false
	}
	for _, field := range resource.Fields {
		if field.Name == resource.Incremental.CursorField {
			if strings.HasPrefix(field.Path, "parent.") {
				return FieldSpec{}, false
			}
			return field, true
		}
	}
	return FieldSpec{}, false
}

func comparatorName(name string) string {
	if name == "" {
		return "lex"
	}
	return name
}

func incrementalTypeCompatible(comparator, fieldType string) bool {
	typ := strings.ToLower(strings.TrimSpace(fieldType))
	switch comparatorName(comparator) {
	case "numeric":
		switch typ {
		case "string", "int", "int16", "int32", "int64", "float", "float32", "float64", "decimal", "number":
			return true
		}
	case "time":
		return typ == "string" || typ == "timestamp" || typ == "timestamptz"
	case "lex":
		switch typ {
		case "string", "uuid", "date", "time", "timestamp", "timestamptz":
			return true
		}
	}
	return false
}

func validateIncrementalInitial(spec IncrementalSpec, unit string) error {
	if spec.Initial == "" {
		return nil
	}
	switch comparatorName(spec.Comparator) {
	case "numeric":
		if _, err := strconv.ParseFloat(spec.Initial, 64); err != nil {
			return fmt.Errorf("must be numeric")
		}
	case "time":
		if _, err := timestamps.NormalizeCursor(spec.Initial, unit); err != nil {
			return fmt.Errorf("must be a timestamp")
		}
	}
	return nil
}

func paginationInjectionCollides(pagination PaginationSpec, incremental IncrementalSpec) bool {
	target, param := "", ""
	switch pagination.Type {
	case "cursor", "last_record":
		target, param = pagination.InjectInto, pagination.CursorParam
	case "offset":
		if pagination.OffsetParam == incremental.StartParam {
			target, param = pagination.OffsetInjectInto, pagination.OffsetParam
		} else {
			target, param = pagination.OffsetInjectInto, pagination.LimitParam
		}
	case "page":
		target = pagination.InjectInto
		if target == "" {
			target = "query"
		}
		if pagination.PageParam == incremental.StartParam {
			param = pagination.PageParam
		} else {
			param = pagination.SizeParam
		}
	}
	if target != incremental.InjectInto {
		return false
	}
	// Header names are case-insensitive, so canonicalize both sides before
	// comparing; query and body names stay exact.
	if target == "header" {
		return textproto.CanonicalMIMEHeaderKey(param) == textproto.CanonicalMIMEHeaderKey(incremental.StartParam)
	}
	return param == incremental.StartParam
}

// validateTemplate parses s and records any syntax/semantic issue against
// the supplied path. Pure-text strings (no `{{`) are skipped so simple
// values aren't paid for.
func validateTemplate(agg *errs.ManifestErrors, path, s string) {
	validateTemplateScopes(agg, path, s, template.AllowedScopes)
}

// validateTemplateScopes is validateTemplate with caller-restricted scopes.
// Use the narrowest set legal at the position so a template that names a
// scope unavailable in its context fails at load.
func validateTemplateScopes(agg *errs.ManifestErrors, path, s string, allowed []string) {
	if s == "" {
		return
	}
	if err := template.Validate(s, allowed); err != nil {
		_ = agg.Addf(path, "%v", err)
	}
}

// validateAuthParams walks every templated string leaf in auth params and
// validates against the auth scope subset. Mirrors auth.validateLeaf's
// recursion so chain step bodies are checked too.
func validateAuthParams(agg *errs.ManifestErrors, path string, v any) {
	switch x := v.(type) {
	case string:
		validateTemplateScopes(agg, path, x, template.AuthScopes)
	case map[string]any:
		for k, val := range x {
			validateAuthParams(agg, path+"."+k, val)
		}
	case []any:
		for i, val := range x {
			validateAuthParams(agg, fmt.Sprintf("%s[%d]", path, i), val)
		}
	}
}

// validateTemplateAny recursively descends body.Template (which is `any`)
// and validates each string leaf. Non-string scalars pass through.
func validateTemplateAny(agg *errs.ManifestErrors, path string, v any) {
	switch x := v.(type) {
	case string:
		validateTemplate(agg, path, x)
	case map[string]any:
		for k, val := range x {
			validateTemplateAny(agg, fmt.Sprintf("%s.%s", path, k), val)
		}
	case []any:
		for i, val := range x {
			validateTemplateAny(agg, fmt.Sprintf("%s[%d]", path, i), val)
		}
	case map[string]string:
		for k, val := range x {
			validateTemplate(agg, fmt.Sprintf("%s.%s", path, k), val)
		}
	}
}

// validateAfter checks read-order dependencies. Both ends must be top-level
// resources, since children already run after every top-level read, and the
// awaited resource must finish, so a stream can never be awaited. A cycle would
// deadlock extraction.
func validateAfter(agg *errs.ManifestErrors, resources []Resource, byName map[string]*Resource) {
	edges := make(map[string][]string, len(resources))
	for _, r := range resources {
		if len(r.After) == 0 {
			continue
		}
		path := fmt.Sprintf("resources[%q].after", r.Name)
		if r.Parent != nil {
			_ = agg.Addf(path, "is only supported on top-level resources")
		}
		for i, name := range r.After {
			at := fmt.Sprintf("%s[%d]", path, i)
			dep, ok := byName[name]
			switch {
			case !ok:
				_ = agg.Addf(at, "unknown resource %q", name)
				continue
			case name == r.Name:
				_ = agg.Addf(at, "a resource cannot wait on itself")
				continue
			case dep.Parent != nil:
				_ = agg.Addf(at, "resource %q is a child and already runs after every top-level resource", name)
			case dep.Mode == "stream":
				_ = agg.Addf(at, "resource %q is a stream and never finishes", name)
			}
			edges[r.Name] = append(edges[r.Name], name)
		}
	}
	if cycle := detectAfterCycle(resources, edges); cycle != nil {
		_ = agg.Addf("resources", "after cycle: %s", formatCycle(cycle))
	}
}

// detectAfterCycle returns a cycle in the after graph, or nil.
func detectAfterCycle(resources []Resource, edges map[string][]string) []string {
	const (
		white = iota
		gray
		black
	)
	color := make(map[string]int, len(resources))
	var cycle []string
	var dfs func(name string, path []string) bool
	dfs = func(name string, path []string) bool {
		switch color[name] {
		case gray:
			for i, p := range path {
				if p == name {
					cycle = append(append([]string{}, path[i:]...), name)
					break
				}
			}
			return true
		case black:
			return false
		}
		color[name] = gray
		path = append(path, name)
		for _, next := range edges[name] {
			if dfs(next, path) {
				return true
			}
		}
		color[name] = black
		return false
	}
	for _, r := range resources {
		if color[r.Name] == white && dfs(r.Name, nil) {
			return cycle
		}
	}
	return nil
}

// detectParentCycle returns the cycle path (slice of resource names ending
// with the same name it started with) when one exists, else nil. Uses
// iterative-coloring DFS — white, gray (in-progress), black (done) — so a
// gray-to-gray edge identifies the cycle.
func detectParentCycle(resources []Resource) []string {
	const (
		white = 0
		gray  = 1
		black = 2
	)
	color := make(map[string]int, len(resources))
	parent := make(map[string]string, len(resources))
	for _, r := range resources {
		color[r.Name] = white
		if r.Parent != nil {
			parent[r.Name] = r.Parent.Resource
		}
	}

	var cycle []string
	var dfs func(name string, path []string) bool
	dfs = func(name string, path []string) bool {
		switch color[name] {
		case gray:
			for i, p := range path {
				if p == name {
					cycle = append(append([]string{}, path[i:]...), name)
					return true
				}
			}
			return true
		case black:
			return false
		}
		color[name] = gray
		path = append(path, name)
		if p, ok := parent[name]; ok {
			if _, exists := color[p]; exists {
				if dfs(p, path) {
					return true
				}
			}
		}
		color[name] = black
		return false
	}

	for _, r := range resources {
		if color[r.Name] == white {
			if dfs(r.Name, nil) {
				return cycle
			}
		}
	}
	return nil
}

// validateDiscovery enforces shape rules the grammar cannot express:
// Discovery.From must reference an existing resource, required projection
// paths must be non-empty, and the scope spec must name an injection target
// and at least one applies_to resource (otherwise the scope is dead code).
func validateDiscovery(agg *errs.ManifestErrors, path string, d *Discovery, names map[string]struct{}) {
	if d.From == "" {
		_ = agg.Addf(path+".from", "is required")
	} else if _, ok := names[d.From]; !ok {
		_ = agg.Addf(path+".from", "unknown resource %q", d.From)
	}
	if d.Map.Kind == "" {
		_ = agg.Addf(path+".map.kind", "is required")
	}
	if d.Map.IDPath == "" {
		_ = agg.Addf(path+".map.id", "is required")
	}
	if d.Map.NamePath == "" && len(d.Map.NamePaths) == 0 {
		_ = agg.Addf(path+".map.name", "either map.name or map.name_paths is required")
	}
	if d.Map.DefaultEnabled != "" {
		validateTemplate(agg, path+".map.default_enabled", d.Map.DefaultEnabled)
	}

	// Scope is OPTIONAL. Some discovery entries (e.g. notion pages discovered
	// to filter the parent-capture set) don't need per-request injection
	// because filtering happens against captured parent ids before child
	// fan-out. If any scope subfield is set, all of the required ones must be.
	if d.Scope.Field == "" && d.Scope.InjectInto == "" && len(d.Scope.AppliesTo) == 0 {
		return
	}
	if d.Scope.Field == "" {
		_ = agg.Addf(path+".scope.field", "is required when scope is set")
	}
	if d.Scope.InjectInto == "" {
		_ = agg.Addf(path+".scope.inject_into", "is required when scope is set")
	} else if err := checkEnum(d.Scope.InjectInto, ValidPaginationInject); err != nil {
		_ = agg.Addf(path+".scope.inject_into", "%v", err)
	}
	if len(d.Scope.AppliesTo) == 0 {
		_ = agg.Addf(path+".scope.applies_to", "must list at least one resource when scope is set")
	}
	for i, target := range d.Scope.AppliesTo {
		if _, ok := names[target]; !ok {
			_ = agg.Addf(fmt.Sprintf("%s.scope.applies_to[%d]", path, i),
				"unknown resource %q", target)
		}
	}
}

func formatCycle(cycle []string) string {
	if len(cycle) == 0 {
		return ""
	}
	out := cycle[0]
	for _, n := range cycle[1:] {
		out += " → " + n
	}
	return out
}

// validateVersionHeaders requires api_version to match any pinned version
// header. Header names compare case-insensitively per RFC 9110.
func validateVersionHeaders(agg *errs.ManifestErrors, m *Manifest) {
	for name, value := range m.Connection.Headers {
		if !slices.ContainsFunc(VersionHeaders, func(h string) bool { return strings.EqualFold(h, name) }) {
			continue
		}
		if m.APIVersion == "" {
			_ = agg.Addf("api_version", "is required when %s is pinned", name)
		} else if value != m.APIVersion {
			_ = agg.Addf("api_version", "%q does not match %s %q", m.APIVersion, name, value)
		}
	}
}

func (m *Manifest) normalizeResourceFields(r *Resource) {
	if len(r.UseFields) > 0 {
		var inherited FieldList
		for _, name := range r.UseFields {
			inherited = append(inherited, m.FieldSets[name]...)
		}
		r.Fields = append(inherited, r.Fields...)
	}
	for _, override := range r.FieldOverrides {
		for i, field := range r.Fields {
			if field.Name == override.Name {
				r.Fields[i] = override
				break
			}
		}
	}
	if len(r.ExcludeFields) > 0 {
		excluded := make(map[string]struct{}, len(r.ExcludeFields))
		for _, name := range r.ExcludeFields {
			excluded[name] = struct{}{}
		}
		fields := r.Fields[:0]
		for _, field := range r.Fields {
			if _, skip := excluded[field.Name]; !skip {
				fields = append(fields, field)
			}
		}
		r.Fields = fields
	}
}

// validateResourceWrites checks a resource's writes block: operation and
// method keys are enum-checked the same way the read side is, primary_key is
// required and resolves against the writes block's own field set
// (use_fields, falling back to the resource's read-side fields when
// use_fields is omitted, minus exclude_fields), and every {{row.x}}
// reference in the path/query/headers/body resolves against that same set.
func validateResourceWrites(agg *errs.ManifestErrors, m *Manifest, path string, r *Resource) {
	if r.Writes == nil {
		return
	}
	writesPath := path + ".writes"

	var fields FieldList
	if len(r.Writes.UseFields) == 0 {
		fields = append(fields, r.Fields...)
	}
	for j, fieldSet := range r.Writes.UseFields {
		set, ok := m.FieldSets[fieldSet]
		if !ok {
			_ = agg.Addf(fmt.Sprintf("%s.use_fields[%d]", writesPath, j), "unknown field set %q", fieldSet)
			continue
		}
		fields = append(fields, set...)
	}
	if len(fields) == 0 {
		_ = agg.Addf(writesPath, "needs a field set: declare fields or use_fields on the resource, or use_fields inside writes")
	}

	declared := make(map[string]struct{}, len(fields))
	for _, field := range fields {
		declared[field.Name] = struct{}{}
	}
	excluded := make(map[string]struct{}, len(r.Writes.ExcludeFields))
	for _, name := range r.Writes.ExcludeFields {
		excluded[name] = struct{}{}
	}
	known := make(map[string]struct{}, len(declared))
	for name := range declared {
		if _, skip := excluded[name]; !skip {
			known[name] = struct{}{}
		}
	}

	for j, key := range r.Writes.PrimaryKey {
		if msg := fieldStatus(key, declared, known); msg != "" {
			_ = agg.Addf(fmt.Sprintf("%s.primary_key[%d]", writesPath, j), "%s", msg)
		}
	}
	if len(r.Writes.PrimaryKey) == 0 {
		_ = agg.Addf(writesPath+".primary_key", "is required")
	}

	if len(r.Writes.Ops) == 0 {
		_ = agg.Addf(writesPath, "must declare at least one write operation")
	}
	for op, write := range r.Writes.Ops {
		opPath := fmt.Sprintf("%s.%s", writesPath, op)
		if err := checkEnum(op, ValidWriteOps); err != nil {
			_ = agg.Addf(opPath, "%v", err)
		}
		if err := checkEnum(write.Method, ValidWriteMethods); err != nil {
			_ = agg.Addf(opPath+".method", "%v", err)
		}
		validateWriteString(agg, opPath+".path", write.Path, declared, known)
		for _, key := range slices.Sorted(maps.Keys(write.Query)) {
			validateWriteString(agg, opPath+".query."+key, write.Query[key], declared, known)
		}
		for _, key := range slices.Sorted(maps.Keys(write.Headers)) {
			validateWriteString(agg, opPath+".headers."+key, write.Headers[key], declared, known)
		}
		if write.Body.Encoding == "none" && write.Body.Template != nil {
			_ = agg.Addf(opPath+".body.template", "is set but body.encoding is \"none\"")
		}
		validateWriteBodyFields(agg, opPath+".body", normalizeForJSONSchema(write.Body.Template), declared, known)
	}
}

// fieldStatus returns a human error fragment for a field reference that
// isn't currently writable, or "" when it's fine. Distinguishes a field
// excluded via exclude_fields (declared, then deliberately removed) from one
// that was never declared at all — the two call for a different fix in the
// manifest, so they get different messages.
func fieldStatus(name string, declared, known map[string]struct{}) string {
	if _, ok := known[name]; ok {
		return ""
	}
	if _, ok := declared[name]; ok {
		return fmt.Sprintf("field %q is excluded by exclude_fields", name)
	}
	return fmt.Sprintf("unknown field %q", name)
}

// writeTemplateScopes lists the scopes a write operation's templates may
// reference: config/env as usual, plus row for the incoming record.
var writeTemplateScopes = []string{"config", "env", "row"}

// validateWriteString validates one templated string in a write operation:
// syntax/scopes, and that every {{row.x}} reference names a declared,
// non-excluded field.
func validateWriteString(agg *errs.ManifestErrors, path, s string, declared, known map[string]struct{}) {
	validateTemplateScopes(agg, path, s, writeTemplateScopes)
	validateRowReferences(agg, path, s, declared, known)
}

// validateRowReferences finds every {{row.x}} placeholder in s (including
// ones with a default filter) and checks x against the resolved field set.
// A multi-segment reference like {{row.a.b}} is rejected outright: the
// writes grammar only supports a single flat segment per row reference.
func validateRowReferences(agg *errs.ManifestErrors, path, s string, declared, known map[string]struct{}) {
	for _, match := range rowReferencePattern.FindAllStringSubmatch(s, -1) {
		ref := match[1]
		if strings.Contains(ref, ".") {
			_ = agg.Addf(path, "nested row reference %q is not supported, row fields must be a single segment", ref)
			continue
		}
		if msg := fieldStatus(ref, declared, known); msg != "" {
			_ = agg.Addf(path, "%s", msg)
		}
	}
}

// validateWriteBodyFields walks a write op's body template (already passed
// through normalizeForJSONSchema, so map[any]any keys from yaml.v3 are
// already map[string]any) and validates every string leaf the same way
// validateWriteString does.
func validateWriteBodyFields(agg *errs.ManifestErrors, path string, node any, declared, known map[string]struct{}) {
	switch v := node.(type) {
	case string:
		validateWriteString(agg, path, v, declared, known)
	case map[string]any:
		for key, value := range v {
			validateWriteBodyFields(agg, path+"."+key, value, declared, known)
		}
	case []any:
		for i, value := range v {
			validateWriteBodyFields(agg, fmt.Sprintf("%s[%d]", path, i), value, declared, known)
		}
	}
}

// rowReferencePattern matches {{row.field}}, {{row.field | default "..."}},
// and multi-segment/hyphenated references like {{row.a-b.c}} — mirroring
// the template parser's own key grammar ([A-Za-z0-9_-]+ joined by "."), so
// anything the parser would accept gets checked here too. A matched
// reference containing "." is then rejected explicitly in
// validateRowReferences, since the writes grammar doesn't support nested
// row paths.
var rowReferencePattern = regexp.MustCompile(`\{\{\s*row\.([A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)*)\s*(?:\|[^}]*)?\}\}`)

func validateManagedAuth(agg *errs.ManifestErrors, m *Manifest, spec AuthSpec) {
	if spec.Type == "select" {
		cases, _ := spec.Params["cases"].(map[string]any)
		for _, value := range cases {
			choice, _ := value.(map[string]any)
			kind, _ := choice["type"].(string)
			params, _ := choice["params"].(map[string]any)
			validateManagedAuth(agg, m, AuthSpec{Type: kind, Params: params})
		}
	}
	if spec.Params["managed_refresh"] != true {
		return
	}
	ref, _ := spec.Params["refresh_token"].(string)
	field := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(ref, "{{"), "}}"))
	name := strings.TrimPrefix(field, "config.")
	if spec.Params["grant_type"] != "refresh_token" || !strings.HasPrefix(field, "config.") || m.Config[name].Type != "secret" {
		_ = agg.Addf("connection.auth.oauth2", "managed_refresh requires a refresh_token grant and direct config secret reference")
	}
	binding, _ := spec.Params["binding"].([]string)
	if len(binding) == 0 {
		_ = agg.Addf("connection.auth.oauth2.binding", "managed_refresh requires authorization binding components")
	}
	for _, value := range binding {
		validateTemplateScopes(agg, "connection.auth.oauth2.binding", value, []string{"config"})
	}
}
