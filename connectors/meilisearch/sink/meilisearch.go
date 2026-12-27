// Package sink implements the filament.Sink interface for Meilisearch.
// It streams Arrow batches as NDJSON directly into Meilisearch indexes,
// leveraging Meilisearch's internal task queue, auto-batching, and optional
// gzip compression for high-performance ingestion.
package sink

import (
	"context"
	"fmt"
	"hash/crc32"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/apache/arrow-go/v18/arrow"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	jsonencoder "github.com/galaxy-io/filament/connectors/internal/json"
	"github.com/galaxy-io/filament/internal/sinkstate"
	"github.com/galaxy-io/filament/rowmodel"
)

type indexMeta struct {
	UID           string
	PrimaryKey    string
	PrimaryKeyIdx int
}

// Sink writes Arrow record batches into Meilisearch indexes.
type Sink struct {
	sinkstate.SingleWrite
	mu       sync.Mutex
	cfg      Config
	client   *Client
	run      filament.RunID
	policies map[string]filament.WritePolicy
	indexes  map[string]*indexMeta
	cleared  map[string]struct{}
	enc      map[*arrow.Schema]*jsonencoder.Encoder
	buf      []byte
	tasks    []int64
	written  atomic.Int64
	aborted  bool
}

// New returns an unconfigured Meilisearch sink.
func New() *Sink {
	return &Sink{
		indexes: make(map[string]*indexMeta),
		enc:     make(map[*arrow.Schema]*jsonencoder.Encoder),
	}
}

var (
	_ filament.Sink              = (*Sink)(nil)
	_ filament.ConfigValidatable = (*Sink)(nil)
	_ filament.LiveValidatable   = (*Sink)(nil)
	_ filament.Schematized       = (*Sink)(nil)
)

// Spec describes the sink's capabilities, write policies, and configuration schema.
func (s *Sink) Spec() filament.SinkSpec {
	return filament.SinkSpec{
		Name:         "meilisearch",
		DisplayName:  "Meilisearch",
		Description:  "Search engine for building search into websites and applications, combining typo-tolerant full-text search with semantic search over indexed documents.",
		DarkLogoURL:  "https://cdn.getgalaxy.io/sources/source-icon-meilisearch-dark.svg",
		LightLogoURL: "https://cdn.getgalaxy.io/sources/source-icon-meilisearch-light.svg",
		Version:      "1",
		Types:        jsonencoder.TypeProfile(),
		Config:       ConfigSchema(),
		Capabilities: filament.SinkCapabilities{
			Schematized:        true,
			EncodedIntegrity:   true,
			PreferredBatchRows: defaultBatchSize,
			WritePolicies: commitDurableCapabilities(
				filament.IngestionFullReplace,
				filament.IngestionFullAppend,
				filament.IngestionFullUpsert,
				filament.IngestionIncrementalUpsert,
				filament.IngestionCDCMerge,
				filament.IngestionCDCAppend,
			),
		},
		SchemaField: "index_prefix",
	}
}

var crcTable = crc32.MakeTable(crc32.Castagnoli)

// commitDurableCapabilities declares every mode durable after Commit and
// visible per batch: documents are searchable as each task finishes, and
// replace clears the live index rather than swapping a staged one.
func commitDurableCapabilities(types ...filament.IngestionType) []filament.WritePolicyCapability {
	capabilities := filament.WriteCapabilities(types...)
	for i := range capabilities {
		capabilities[i].Durability = filament.DurabilityAfterCommit
		capabilities[i].Atomicity = filament.AtomicityBatch
	}
	return capabilities
}

// modeFor returns the write mode governing one resource: its bound policy, or
// the run-wide policy for runs with no explicit resource list.
func (s *Sink) modeFor(resource string) filament.WriteMode {
	if p, ok := s.policies[resource]; ok {
		return p.Capability.Mode
	}
	return s.policies[""].Capability.Mode
}

// Name identifies this sink implementation.
func (s *Sink) Name() string { return "meilisearch" }

// Validate checks connection configuration syntax without making network requests.
func (s *Sink) Validate(cfg filament.Config) error {
	_, err := ParseConfig(cfg)
	return err
}

// TestConnection verifies connectivity to the Meilisearch server by calling /health.
func (s *Sink) TestConnection(ctx context.Context, cfg filament.Config) error {
	parsed, err := ParseConfig(cfg)
	if err != nil {
		return err
	}
	client := NewClient(parsed.URL, parsed.APIKey, false)
	return client.Health(ctx)
}

// Open prepares the sink for a run.
func (s *Sink) Open(ctx context.Context, run filament.RunSpec) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	parsed, err := ParseConfig(filament.NewConfig(run.Sink.Config))
	if err != nil {
		return fmt.Errorf("meilisearch sink: open: %w", err)
	}

	s.cfg = parsed
	s.client = NewClient(parsed.URL, parsed.APIKey, parsed.Gzip)
	s.run = run.Run
	s.policies = run.WritePolicies
	s.indexes = make(map[string]*indexMeta)
	s.cleared = make(map[string]struct{})
	s.enc = make(map[*arrow.Schema]*jsonencoder.Encoder)
	s.tasks = nil
	s.aborted = false

	return nil
}

// EnsureSchema ensures destination index exists in Meilisearch and prepares primary key metadata.
func (s *Sink) EnsureSchema(ctx context.Context, resource string, schema rowmodel.Schema) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.client == nil {
		return fmt.Errorf("meilisearch sink: ensure schema before open")
	}

	indexUID := s.cfg.Index
	if indexUID == "" {
		indexUID = sanitizeIndexUID(s.cfg.IndexPrefix, resource)
	}

	primaryKey := s.cfg.PrimaryKey
	if primaryKey == "" {
		if len(schema.PrimaryKey) == 1 {
			primaryKey = schema.PrimaryKey[0]
		} else {
			names := make([]string, len(schema.Fields))
			for i, f := range schema.Fields {
				names[i] = f.Name
			}
			primaryKey = guessPrimaryKey(names)
			// Fallback to first field
			if primaryKey == "" && len(schema.Fields) > 0 {
				primaryKey = schema.Fields[0].Name
			}
		}
	}

	pkIdx := -1
	for i, f := range schema.Fields {
		if f.Name == primaryKey {
			pkIdx = i
			break
		}
	}

	// Check if index already exists
	existing, err := s.client.GetIndex(ctx, indexUID)
	if err != nil && !errorsIs(err, ErrIndexNotFound) {
		return fmt.Errorf("meilisearch sink: check index %q: %w", indexUID, err)
	}

	if existing == nil {
		// Create index with resolved primary key
		task, err := s.client.CreateIndex(ctx, indexUID, primaryKey)
		if err != nil {
			return fmt.Errorf("meilisearch sink: create index %q: %w", indexUID, err)
		}
		if task != nil && task.TaskUID > 0 {
			s.tasks = append(s.tasks, task.TaskUID)
		}
	} else if existing.PrimaryKey != "" {
		primaryKey = existing.PrimaryKey
		// Re-resolve pkIdx for existing index primary key
		for i, f := range schema.Fields {
			if f.Name == primaryKey {
				pkIdx = i
				break
			}
		}
	}

	// Replace clears the index once per run. Tasks run in queue order, so the
	// clear lands before this run's documents.
	if _, done := s.cleared[indexUID]; !done && existing != nil && s.modeFor(resource) == filament.WriteReplace {
		task, err := s.client.DeleteAllDocuments(ctx, indexUID)
		if err != nil {
			return fmt.Errorf("meilisearch sink: clear index %q: %w", indexUID, err)
		}
		if task != nil && task.TaskUID > 0 {
			s.tasks = append(s.tasks, task.TaskUID)
		}
	}
	s.cleared[indexUID] = struct{}{}

	s.indexes[resource] = &indexMeta{
		UID:           indexUID,
		PrimaryKey:    primaryKey,
		PrimaryKeyIdx: pkIdx,
	}

	return nil
}

// guessPrimaryKey picks a field named "id", else the first non-reserved
// field ending in _id or Id. It returns "" when nothing matches.
func guessPrimaryKey(names []string) string {
	for _, n := range names {
		if strings.EqualFold(n, "id") {
			return n
		}
	}
	for _, n := range names {
		if rowmodel.IsReservedColumn(n) {
			continue
		}
		if strings.HasSuffix(strings.ToLower(n), "_id") || strings.HasSuffix(n, "Id") {
			return n
		}
	}
	return ""
}

// Apply encodes an Arrow batch into NDJSON and sends it to Meilisearch.
func (s *Sink) Apply(ctx context.Context, b *arrowbatch.Batch, opts filament.ApplyOptions) (filament.WriteReceipt, error) {
	if s.client == nil {
		return filament.WriteReceipt{}, fmt.Errorf("meilisearch sink: write before open")
	}

	s.mu.Lock()
	meta := s.indexes[b.Resource]
	s.mu.Unlock()

	if meta == nil {
		// Auto-derive index metadata if EnsureSchema was not invoked.
		uid := s.cfg.Index
		if uid == "" {
			uid = sanitizeIndexUID(s.cfg.IndexPrefix, b.Resource)
		}

		primaryKey := s.cfg.PrimaryKey

		// 1. Resolve from existing destination index in Meilisearch if present.
		existing, err := s.client.GetIndex(ctx, uid)
		if err != nil && !errorsIs(err, ErrIndexNotFound) {
			return filament.WriteReceipt{}, fmt.Errorf("meilisearch sink: check index %q: %w", uid, err)
		}
		if existing != nil && existing.PrimaryKey != "" {
			primaryKey = existing.PrimaryKey
		}

		// 2. Use declared write policy key if configured.
		if primaryKey == "" && len(opts.Policy.Keys) == 1 {
			primaryKey = opts.Policy.Keys[0]
		}

		// 3. Fallback to schema field name heuristics ("id", *_id, *Id).
		fields := b.Rows().Schema().Fields()
		if primaryKey == "" {
			names := make([]string, len(fields))
			for i, f := range fields {
				names[i] = f.Name
			}
			primaryKey = guessPrimaryKey(names)
		}

		pkIdx := -1
		if primaryKey != "" {
			for i, f := range fields {
				if f.Name == primaryKey {
					pkIdx = i
					break
				}
			}
		}

		s.mu.Lock()
		if existingMeta, ok := s.indexes[b.Resource]; ok {
			meta = existingMeta
		} else {
			meta = &indexMeta{
				UID:           uid,
				PrimaryKey:    primaryKey,
				PrimaryKeyIdx: pkIdx,
			}
			s.indexes[b.Resource] = meta
		}
		s.mu.Unlock()
	}

	switch opts.Policy.Capability.Mode {
	case filament.WriteReplace:
		if err := opts.Policy.ValidateBatch(b.Resource, b); err != nil {
			return filament.WriteReceipt{}, fmt.Errorf("meilisearch sink: %w", err)
		}
		return s.writeBatch(ctx, meta, b, false)

	case filament.WriteAppend:
		if err := opts.Policy.ValidateBatch(b.Resource, b); err != nil {
			return filament.WriteReceipt{}, fmt.Errorf("meilisearch sink: %w", err)
		}
		return s.writeBatch(ctx, meta, b, false)

	case filament.WriteUpsert:
		if err := opts.Policy.ValidateBatch(b.Resource, b); err != nil {
			return filament.WriteReceipt{}, fmt.Errorf("meilisearch sink: %w", err)
		}
		return s.writeBatch(ctx, meta, b, false)

	case filament.WriteMerge:
		if err := opts.Policy.ValidateBatch(b.Resource, b); err != nil {
			return filament.WriteReceipt{}, fmt.Errorf("meilisearch sink: %w", err)
		}
		return s.writeMerge(ctx, meta, b)

	default:
		return filament.WriteReceipt{}, fmt.Errorf("meilisearch sink: write policy %q is not implemented", opts.Policy.Capability.Mode)
	}
}

func (s *Sink) writeBatch(ctx context.Context, meta *indexMeta, b *arrowbatch.Batch, isUpdate bool) (filament.WriteReceipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rows := b.Rows()
	enc := s.enc[rows.Schema()]
	if enc == nil {
		enc = jsonencoder.NewEncoder(rows.Schema())
		s.enc[rows.Schema()] = enc
	}

	buf, encodedCRC, err := enc.EncodeBatch(s.buf[:0], rows)
	if err != nil {
		return filament.WriteReceipt{}, fmt.Errorf("meilisearch: serialize %s: %w", b.Resource, err)
	}
	s.buf = buf

	arrowCRC := b.IntegrityCRC()

	task, err := s.client.AddDocumentsNDJSON(ctx, meta.UID, meta.PrimaryKey, buf, isUpdate)
	if err != nil {
		return filament.WriteReceipt{}, err
	}
	if task != nil && task.TaskUID > 0 {
		s.tasks = append(s.tasks, task.TaskUID)
	}

	nbytes := int64(len(buf))
	s.written.Add(int64(b.NumRows()))

	return filament.WriteReceipt{
		URI:        fmt.Sprintf("meilisearch://%s/%s", s.cfg.URL, meta.UID),
		Bytes:      nbytes,
		Rows:       b.NumRows(),
		WriteCRC:   arrowCRC,
		EncodedCRC: &encodedCRC,
	}, nil
}

// writeMerge walks the batch as ordered runs of deletes and upserts. Tasks run
// in queue order, so a key deleted and re-inserted in one batch settles correctly.
func (s *Sink) writeMerge(ctx context.Context, meta *indexMeta, b *arrowbatch.Batch) (filament.WriteReceipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rows := b.Rows()
	if meta.PrimaryKey != "" && (meta.PrimaryKeyIdx < 0 || meta.PrimaryKeyIdx >= int(rows.NumCols()) || rows.Schema().Field(meta.PrimaryKeyIdx).Name != meta.PrimaryKey) {
		meta.PrimaryKeyIdx = -1
		for i, f := range rows.Schema().Fields() {
			if f.Name == meta.PrimaryKey {
				meta.PrimaryKeyIdx = i
				break
			}
		}
	}

	if meta.PrimaryKeyIdx < 0 || meta.PrimaryKeyIdx >= int(rows.NumCols()) {
		if meta.PrimaryKey == "" {
			return filament.WriteReceipt{}, fmt.Errorf("meilisearch sink: merge on %q: no primary key configured or detected in schema", b.Resource)
		}
		return filament.WriteReceipt{}, fmt.Errorf("meilisearch sink: merge on %q: primary key %q is not in the schema", b.Resource, meta.PrimaryKey)
	}
	pkCol := rows.Column(meta.PrimaryKeyIdx)

	enc := s.enc[rows.Schema()]
	if enc == nil {
		enc = jsonencoder.NewEncoder(rows.Schema())
		s.enc[rows.Schema()] = enc
	}

	var (
		nbytes     int64
		encodedCRC uint32
	)
	n := b.NumRows()
	for lo := 0; lo < n; {
		deleting := b.Op(lo) == filament.OpDelete
		hi := lo + 1
		for hi < n && (b.Op(hi) == filament.OpDelete) == deleting {
			hi++
		}

		var (
			task *TaskResponse
			err  error
		)
		if deleting {
			ids := make([]string, 0, hi-lo)
			for i := lo; i < hi; i++ {
				if !pkCol.IsNull(i) {
					ids = append(ids, FormatDocumentID(pkCol.ValueStr(i)))
				}
			}
			task, err = s.client.DeleteDocumentsBatch(ctx, meta.UID, ids)
			if err != nil {
				return filament.WriteReceipt{}, fmt.Errorf("meilisearch: cdc delete: %w", err)
			}
		} else {
			slice := rows.NewSlice(int64(lo), int64(hi))
			buf, _, encErr := enc.EncodeBatch(s.buf[:0], slice)
			slice.Release()
			if encErr != nil {
				return filament.WriteReceipt{}, fmt.Errorf("meilisearch: serialize %s: %w", b.Resource, encErr)
			}
			s.buf = buf
			task, err = s.client.AddDocumentsNDJSON(ctx, meta.UID, meta.PrimaryKey, buf, false)
			if err != nil {
				return filament.WriteReceipt{}, err
			}
			nbytes += int64(len(buf))
			encodedCRC = crc32.Update(encodedCRC, crcTable, buf)
		}
		if task != nil && task.TaskUID > 0 {
			s.tasks = append(s.tasks, task.TaskUID)
		}
		lo = hi
	}

	s.written.Add(int64(n))

	return filament.WriteReceipt{
		URI:        fmt.Sprintf("meilisearch://%s/%s", s.cfg.URL, meta.UID),
		Bytes:      nbytes,
		Rows:       n,
		WriteCRC:   b.IntegrityCRC(),
		EncodedCRC: &encodedCRC,
	}, nil
}

// Commit waits for all enqueued Meilisearch indexing tasks to finish if WaitForTasks is enabled.
func (s *Sink) Commit(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.client == nil || s.aborted {
		return nil
	}

	if s.cfg.WaitForTasks && len(s.tasks) > 0 {
		if err := s.client.WaitForTasks(ctx, s.tasks, s.cfg.TaskTimeout); err != nil {
			return fmt.Errorf("meilisearch sink commit: %w", err)
		}
	}

	s.tasks = nil
	return nil
}

// Abort marks the run aborted and discards tracked tasks.
func (s *Sink) Abort(_ context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.aborted = true
	s.tasks = nil
	return nil
}

func sanitizeIndexUID(prefix, resource string) string {
	raw := resource
	if prefix != "" {
		if !strings.HasSuffix(prefix, "_") && !strings.HasSuffix(prefix, "-") &&
			!strings.HasPrefix(resource, "_") && !strings.HasPrefix(resource, "-") {
			raw = prefix + "_" + resource
		} else {
			raw = prefix + resource
		}
	}
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	s := strings.Trim(b.String(), "_-")
	if s == "" {
		return "default"
	}
	return s
}

func errorsIs(err, target error) bool {
	return err == target || (err != nil && target != nil && err.Error() == target.Error())
}

// Close releases local session resources without reverting durable writes.
func (s *Sink) Close(ctx context.Context) error { return nil }
