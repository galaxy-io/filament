package httpapi

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"

	"github.com/galaxy-io/filament/connectors/http/manifest"
)

func (s *Source) responseCursorConfig() map[string]string {
	config := map[string]string{}
	for key, value := range s.connector.creds {
		if s.connector.manifest.Config[key].Type != "secret" {
			config[key] = value
		}
	}
	return config
}

// The JSON keys are persisted protocol. Select request and continuation inputs
// explicitly so unrelated additions to manifest structs cannot reset an export.
func (s *Source) responseCursorIdentity(res manifest.Resource) string {
	conn := s.connector.manifest.Connection
	base := conn.BaseURL
	if conn.BaseURLField != "" {
		base = conn.BaseURLs[s.connector.creds[conn.BaseURLField]]
	}
	p := res.Pagination
	inc := res.Incremental
	data, err := json.Marshal(map[string]any{
		"version":            1,
		"resource":           res.Name,
		"base_url":           base,
		"config":             s.responseCursorConfig(),
		"connection_headers": conn.Headers,
		"method":             res.Method,
		"path":               res.Path,
		"query":              res.Query,
		"omit_empty_query":   res.OmitEmptyQuery,
		"headers":            res.Headers,
		"body_encoding":      res.Body.Encoding,
		"body_template":      res.Body.Template,
		"records_path":       res.Response.RecordsPath,
		"pagination":         p.Type,
		"cursor_path":        p.CursorPath,
		"cursor_param":       p.CursorParam,
		"inject_into":        p.InjectInto,
		"has_more_path":      p.HasMorePath,
		"strict":             p.Strict,
		"null_terminates":    p.AllowNullTerminates,
		"initial":            inc.Initial,
	})
	if err != nil {
		return ""
	}
	return fmt.Sprintf("v1:%x", sha256.Sum256(data))
}

// Before v1, checkpoints hashed the complete Go resource as JSON. Preserve
// the historical member order and nested shapes, including both copies of
// pagination. RawMessage keeps template values and numbers byte-exact.
type legacyCursorResource struct {
	RestartOnResume, OmitEmptyQuery, RequiredConfig, ForEachConfig json.RawMessage
	Name, EmitAs, Path, Method, Mode, Events, PrimaryKey           json.RawMessage
	Fields, FieldOverrides                                         []legacyCursorField
	UseFields, ExcludeFields, Records, ForEach                     json.RawMessage
	Params, Capture, CaptureOnly, Query, Headers                   json.RawMessage
	Body                                                           struct{ Encoding, Template json.RawMessage }
	Response                                                       struct {
		Match, RequiredObjects, StrictRecords, EmptyObject json.RawMessage
		Unwrap, Root, RecordsPath                          json.RawMessage
		Cardinality, PollPending, Error, Empty, Records    json.RawMessage
		Pagination                                         *legacyCursorPagination
	}
	Pagination  legacyCursorPagination
	Incremental struct {
		CommitOnComplete, ValueSuffix, ResponseCursor, CursorField json.RawMessage
		CursorPath                                                 json.RawMessage
		StartParam, InjectInto, Initial, CheckpointKey             json.RawMessage
		Comparator, OverlapSeconds, ValuePrefix, ValueDateFormat   json.RawMessage
	}
	Parent, After, Stream, Export json.RawMessage
	Writes                        json.RawMessage `json:",omitempty"`
}

type legacyCursorField struct {
	Value, Tuple, Precision, Scale, Rounding, MaxString json.RawMessage
	Delivery                                            json.RawMessage `json:",omitempty"`
	Name, Path, Type, Shape, Mode, Nullable             json.RawMessage
}

type legacyCursorPagination struct {
	Start, PageSizeFrom, Strict, Type, InjectInto             json.RawMessage
	HasMorePath, CursorPath, CursorParam, AllowNullTerminates json.RawMessage
	OffsetParam, LimitParam, PageSize, OffsetInjectInto       json.RawMessage
	PageParam, SizeParam, TotalPagesPath                      json.RawMessage
	ZeroBasedPages                                            json.RawMessage `json:",omitempty"`
	Rel, NextURLPath                                          json.RawMessage
	LastRecordField                                           json.RawMessage `json:",omitempty"`
}

func (s *Source) matchesLegacyResponseCursor(res manifest.Resource, saved string) bool {
	if len(saved) != sha256.Size*2 {
		return false
	}
	var resource legacyCursorResource
	data, err := json.Marshal(res)
	if err != nil || json.Unmarshal(data, &resource) != nil {
		return false
	}
	config := s.responseCursorConfig()
	matches := func() bool {
		data, err := json.Marshal(struct {
			Resource legacyCursorResource
			BaseURL  string
			Config   map[string]string
		}{resource, s.connector.manifest.Connection.BaseURL, config})
		return err == nil && fmt.Sprintf("%x", sha256.Sum256(data)) == saved
	}
	// v0.66 added resource writes, field delivery and zero-based pages.
	if matches() {
		return true
	}
	resource.Writes = nil
	for _, fields := range [][]legacyCursorField{resource.Fields, resource.FieldOverrides} {
		for i := range fields {
			fields[i].Delivery = nil
		}
	}
	resource.Pagination.ZeroBasedPages = nil
	if resource.Response.Pagination != nil {
		resource.Response.Pagination.ZeroBasedPages = nil
	}
	// v0.61 added last-record pagination.
	if matches() {
		return true
	}
	resource.Pagination.LastRecordField = nil
	if resource.Response.Pagination != nil {
		resource.Response.Pagination.LastRecordField = nil
	}
	return matches() // v0.60
}
