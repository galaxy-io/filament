package httpapi

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/connectors/http/internal/scalar"
	"github.com/galaxy-io/filament/connectors/http/manifest"
	"github.com/galaxy-io/filament/connectors/http/template"
)

// Sink is the generic Tier-2 HTTP write destination. It is driven by the same
// v1 manifest as Source: a resource becomes writable by declaring a `writes`
// block (see manifest.ResourceWrites), and this sink renders one HTTP request
// per incoming row against the manifest's declared write operation.
//
// v1 scope: upsert only, one request per row. Batch/concurrency knobs
// declared on the manifest (WriteBatch) are not yet honored - see Apply.
type Sink struct {
	conn *Connector
}

// NewSink returns an unconfigured sink. Call SetManifestPath or
// SetManifestData, then Open.
func NewSink() *Sink {
	return &Sink{conn: &Connector{}}
}

// NewSinkManifest returns a sink pre-loaded with manifest bytes (embedded
// connectors call this from an init-time []byte, same as NewManifest for
// sources).
func NewSinkManifest(manifestData []byte) *Sink {
	s := NewSink()
	s.conn.SetManifestData(manifestData)
	return s
}

// SetManifestPath sets the path to the manifest file this sink loads on Open.
func (s *Sink) SetManifestPath(path string) { s.conn.SetManifestPath(path) }

// SetManifestData sets raw manifest bytes this sink loads on Open, in place of a file path.
func (s *Sink) SetManifestData(data []byte) { s.conn.SetManifestData(data) }

// Name returns the connector name, "http".
func (s *Sink) Name() string { return "http" }

var _ filament.Sink = (*Sink)(nil)

// Spec describes config schema and the single write policy this v1 sink
// supports. Writable resources (ones with a `writes` block) aren't known
// until the manifest loads in Open, same constraint Source.Spec documents for
// its read side. The catalog calls Spec() on fresh instances without calling
// Open first, so the manifest is parsed here too (not just cached from Open).
func (s *Sink) Spec() filament.SinkSpec {
	var cfg filament.ConfigSchema
	if m, err := s.conn.loadManifestForSpec(); err == nil && m != nil {
		cfg = configSchemaFromManifest(m)
	}
	policies := filament.WriteCapabilities(filament.IngestionFullUpsert)
	for i := range policies {
		// Record, not Batch: each row becomes visible independently as its
		// own request completes, so a later row failing does not roll back
		// earlier ones. Durability stays after_apply (the default) — nothing
		// is staged, so there's nothing to wait for at Commit.
		policies[i].Atomicity = filament.AtomicityRecord
	}
	return filament.SinkSpec{
		Name:        "http",
		DisplayName: "HTTP (manifest write)",
		Description: "Writes records to a REST API destination described by a v1 HTTP manifest's writes block.",
		Version:     "1",
		Config:      cfg,
		Capabilities: filament.SinkCapabilities{
			WritePolicies: policies,
		},
	}
}

// Open loads the manifest and builds the same request.Builder + retrying
// HTTP client Source uses, keyed by the sink-side config/credentials in
// run.Sink.Config.
func (s *Sink) Open(ctx context.Context, run filament.RunSpec) error {
	if s.conn.manifest == nil && s.conn.manifestPath == "" && len(s.conn.manifestData) == 0 {
		return fmt.Errorf("http sink: manifest not set")
	}
	// Configure needs specs to resolve defaults; a first pass parses the
	// manifest (cheap, local) so credentialsFromConfig has them before the
	// real Configure call validates everything else.
	m, err := s.conn.loadManifestForSpec()
	if err != nil {
		return fmt.Errorf("http sink: open: %w", err)
	}
	s.conn.SetCredentials(credentialsFromConfig(filament.NewConfig(run.Sink.Config), m.Config))
	if err := s.conn.Configure(ctx); err != nil {
		return fmt.Errorf("http sink: open: %w", err)
	}
	// A write silently becoming a GET on redirect (301/302/303 drop the
	// body and change the method) would make Apply report rows as written
	// when they were not. 307/308 preserve method+body and are left alone.
	// This only touches this Sink's own *Connector/*http.Client instance —
	// Source builds a separate Connector, so its redirect behavior for reads
	// is untouched.
	s.conn.client.CheckRedirect = rejectMethodChangingRedirect
	return nil
}

// rejectMethodChangingRedirect refuses a redirect that changes the request
// method. Go's client already rewrites the method to GET itself for
// 301/302/303 before calling this, so comparing against the original
// request's method is enough to detect and reject it.
func rejectMethodChangingRedirect(req *http.Request, via []*http.Request) error {
	if len(via) == 0 {
		return nil
	}
	if req.Method != via[0].Method {
		return fmt.Errorf("http sink: refusing redirect that changes method %s -> %s", via[0].Method, req.Method)
	}
	return nil
}

func (s *Sink) manifestResource(name string) (manifest.Resource, bool) {
	for i := range s.conn.manifest.Resources {
		if s.conn.manifest.Resources[i].Name == name {
			return s.conn.manifest.Resources[i], true
		}
	}
	return manifest.Resource{}, false
}

// Begin is a no-op: nothing is staged ahead of a write, so there is no
// per-boundary setup.
func (s *Sink) Begin(ctx context.Context) error { return nil }

// Apply sends one upsert HTTP request per row in the batch, in order, against
// the destination resource's `writes.upsert` operation.
//
// v1 limitation, called out rather than silently ignored: rows are sent one
// request at a time. WriteBatch.MaxRows/Concurrency on the manifest are
// parsed but not yet applied — batching multiple rows into one request body
// depends on the destination's API shape and is left for a follow-up PR.
func (s *Sink) Apply(ctx context.Context, b *arrowbatch.Batch, opts filament.ApplyOptions) (filament.WriteReceipt, error) {
	if s.conn.manifest == nil || s.conn.builder == nil {
		return filament.WriteReceipt{}, fmt.Errorf("http sink: apply before open")
	}
	if opts.Policy.Capability.Mode != filament.WriteUpsert {
		return filament.WriteReceipt{}, fmt.Errorf("http sink: write mode %q is not implemented (v1 supports upsert only)", opts.Policy.Capability.Mode)
	}

	res, ok := s.manifestResource(b.Resource)
	if !ok || res.Writes == nil {
		return filament.WriteReceipt{}, fmt.Errorf("http sink: resource %q has no writes block", b.Resource)
	}
	op, ok := res.Writes.Ops["upsert"]
	if !ok {
		return filament.WriteReceipt{}, fmt.Errorf("http sink: resource %q declares no upsert operation", b.Resource)
	}

	// A synthetic read-shaped Resource carries the write op through the same
	// Builder/doRequest machinery Source uses - they only care about
	// method/path/query/headers/body/name, which a write op has too.
	writeRes := manifest.Resource{
		Name:    res.Name,
		Method:  op.Method,
		Path:    op.Path,
		Query:   op.Query,
		Headers: op.Headers,
		Body:    op.Body,
	}

	rows := b.Rows()
	n := b.NumRows()
	var bytesWritten int64
	var lastURI string
	for i := 0; i < n; i++ {
		row := stringifyRow(rows, i)
		scope := template.Scope{Config: s.conn.creds, Env: s.conn.env, Row: row}

		build := func(ctx context.Context) (*http.Request, error) {
			return s.conn.builder.Build(ctx, writeRes, scope)
		}
		resp, body, err := s.conn.doRequest(ctx, build, writeRes)
		if err != nil {
			return filament.WriteReceipt{}, fmt.Errorf("http sink: row %d: %w", i, err)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return filament.WriteReceipt{}, fmt.Errorf("http sink: row %d: upsert %s %s: status %d: %s",
				i, op.Method, op.Path, resp.StatusCode, formatHTTPErrorBody(body))
		}
		// Count the request payload we actually sent, not the response body
		// (e.g. a 204 with a nonempty request would otherwise count as 0
		// bytes written).
		if resp.Request != nil && resp.Request.ContentLength > 0 {
			bytesWritten += resp.Request.ContentLength
		}
		if resp.Request != nil && resp.Request.URL != nil {
			lastURI = resp.Request.URL.String()
		}
	}

	return filament.WriteReceipt{
		URI:      lastURI,
		Bytes:    bytesWritten,
		Rows:     n,
		WriteCRC: b.IntegrityCRC(),
	}, nil
}

// Commit is a no-op: every row in Apply is already durable at the
// destination the moment its request succeeds (matches the default
// after_apply durability declared in Spec).
func (s *Sink) Commit(ctx context.Context) error { return nil }

// Abort is a no-op: there is nothing staged to discard. Rows already applied
// before an abort remain written — same caveat Sink's doc comment makes for
// every sink under this durability model.
func (s *Sink) Abort(ctx context.Context) error { return nil }

// Close releases no additional resources beyond what Connector already holds.
func (s *Sink) Close(ctx context.Context) error { return nil }

// stringifyRow reads row i of rec into a flat map[string]string for the `row`
// template scope. Numeric/boolean values use the connector's canonical
// scalar.String conversion so the text sent over the wire matches what's
// used elsewhere in this connector (e.g. JSON decoding). Unsupported types
// fall back to a Go %v format.
func stringifyRow(rec arrow.RecordBatch, i int) map[string]string {
	out := make(map[string]string, int(rec.NumCols()))
	for c := 0; c < int(rec.NumCols()); c++ {
		col := rec.Column(c)
		name := rec.Schema().Field(c).Name
		if col.IsNull(i) {
			// Render as empty string rather than dropping the key: dropping
			// it makes an op's {{row.x}} (with no default) fail the whole
			// row with ErrTemplateMissingKey, which is worse than sending an
			// empty value. NOTE: this does not yet distinguish null from ""
			// in a JSON body — both render the same. Representing a true
			// JSON null needs Scope.Row to carry presence/nullness instead
			// of plain strings, which is a template-package change; tracked
			// as a follow-up, not done here.
			out[name] = ""
			continue
		}
		switch v := col.(type) {
		case *array.String:
			out[name] = v.Value(i)
		case *array.Boolean:
			out[name], _ = scalar.String(v.Value(i))
		case *array.Int64:
			out[name], _ = scalar.String(v.Value(i))
		case *array.Int32:
			out[name], _ = scalar.String(v.Value(i))
		case *array.Float64:
			out[name], _ = scalar.String(v.Value(i))
		case *array.Binary:
			out[name] = base64.StdEncoding.EncodeToString(v.Value(i))
		case *array.FixedSizeBinary:
			out[name] = base64.StdEncoding.EncodeToString(v.Value(i))
		default:
			out[name] = fmt.Sprintf("%v", col.GetOneForMarshal(i))
		}
	}
	return out
}
