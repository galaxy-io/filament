//go:build integration

package edgecorpus_test

// The shared edge corpus (internal/edgecorpus, #872) driven through a real
// Postgres source and sink, following Leon's direction on #818: the cases
// live under tests/integration/connectors and run on testcontainers. Each
// live case that makes sense at this level is seeded in Postgres, extracted
// by the Postgres source, applied by the Postgres sink into a second
// schema, and read back exactly. Cases whose Pending marker names an open
// PR (#756 epoch units, #844 transform literal fit, #833 composite key
// folding) are skipped here the same way the unit-level consumers skip
// them, and join when those PRs land.

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	pgsink "github.com/galaxy-io/filament/connectors/postgres/sink"
	pgsource "github.com/galaxy-io/filament/connectors/postgres/source"
	"github.com/galaxy-io/filament/internal/edgecorpus"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// roundTrip extracts one table with the Postgres source and applies the
// batches to the sink, mirroring the snapshot and CDC suites. It returns
// the record IDs rebuilt from the Arrow rows and the key text the source
// itself rendered for each record, so both are asserted before the sink
// is involved. The two are not interchangeable: the ID is rebuilt by the
// test helper from the Arrow column, so a source that renders
// 9007199254740993 as 9007199254740992 while keeping the Arrow value
// exact passes an ID comparison and fails the key comparison. The
// keyset extraction this drives stamps every row with its rendered key;
// a record without one means the extraction path changed, which is a
// failure here rather than a silent skip.
func roundTrip(t *testing.T, ctx context.Context, src *pgsource.Source, dst *pgsink.Sink, table, key string) (ids []string, keys [][]string) {
	t.Helper()
	plan, err := src.PlanResume(ctx, []string{table}, nil)
	if err != nil {
		t.Fatalf("plan %s: %v", table, err)
	}
	collected := &testutil.CollectSink{}
	defer collected.Release()
	if err := src.ExtractFrom(ctx, collected, filament.ExtractOpts{Resources: []string{table}, Parallelism: 4}, plan); err != nil {
		t.Fatalf("extract %s: %v", table, err)
	}
	schema, err := src.Schema(ctx, table)
	if err != nil {
		t.Fatalf("schema %s: %v", table, err)
	}
	if err := dst.EnsureSchema(ctx, table, schema); err != nil {
		t.Fatalf("ensure schema %s: %v", table, err)
	}
	policy := filament.WritePolicyForIngestion(filament.IngestionFullReplace)
	policy.Resource, policy.Keys = table, []string{key}
	if err := testutil.ApplyAll(ctx, dst, collected.BatchesFor(table), policy); err != nil {
		t.Fatalf("apply %s: %v", table, err)
	}
	for _, record := range testutil.DataRecords(collected.Records) {
		if len(record.Key) == 0 {
			t.Fatalf("extract %s: record %q carries no source key", table, record.ID)
		}
		ids = append(ids, record.ID)
		keys = append(keys, record.Key)
	}
	return ids, keys
}

// equalKeys compares two sets of rendered keys part by part, in any
// order. Parts are compared as slices, never folded into one string:
// folding is how two different keys collide into one.
func equalKeys(got, want [][]string) bool {
	g, w := slices.Clone(got), slices.Clone(want)
	slices.SortFunc(g, slices.Compare)
	slices.SortFunc(w, slices.Compare)
	return slices.EqualFunc(g, w, slices.Equal)
}

func TestPostgresEdgeCorpusRoundTrip(t *testing.T) {
	ctx := context.Background()
	pg := testcontainers.SharedPostgres(t)

	// Epoch instants: the live, exact corpus cases. The pending ones are
	// the declared-unit spellings #756 makes true; a timestamptz column
	// stores the instant itself, so what is under test here is that the
	// source and sink move the instant without shifting it.
	var epochCases []edgecorpus.EpochCase
	for _, c := range edgecorpus.Epochs {
		if c.Pending == "" && c.Expect == edgecorpus.Exact {
			epochCases = append(epochCases, c)
		}
	}
	if len(epochCases) == 0 {
		t.Fatal("no live exact epoch cases in the corpus")
	}
	if _, err := pg.Pool().Exec(ctx, `CREATE TABLE edge_epochs (id bigint PRIMARY KEY, at timestamptz NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for i, c := range epochCases {
		if _, err := pg.Pool().Exec(ctx, `INSERT INTO edge_epochs (id, at) VALUES ($1, $2)`, int64(i+1), time.UnixMicro(c.Micros).UTC()); err != nil {
			t.Fatalf("seed epoch %q: %v", c.Name, err)
		}
	}

	// Fixed decimals at their declared precision and scale: the live,
	// exact corpus cases, all declared (5,2). The loud cases stay at unit
	// level: Postgres itself rounds on write, so the column cannot hold
	// the unrounded value for the connector to reject.
	var decimalCases []edgecorpus.DecimalCase
	for _, c := range edgecorpus.Decimals {
		if c.Pending == "" && c.Expect == edgecorpus.Exact {
			decimalCases = append(decimalCases, c)
		}
	}
	if len(decimalCases) == 0 {
		t.Fatal("no live exact decimal cases in the corpus")
	}
	if _, err := pg.Pool().Exec(ctx, `CREATE TABLE edge_decimals (id bigint PRIMARY KEY, amount numeric(5,2) NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for i, c := range decimalCases {
		if c.Precision != 5 || c.Scale != 2 {
			t.Fatalf("decimal case %q is declared (%d,%d), table is (5,2)", c.Name, c.Precision, c.Scale)
		}
		if _, err := pg.Pool().Exec(ctx, fmt.Sprintf(`INSERT INTO edge_decimals (id, amount) VALUES (%d, %s)`, i+1, c.Text)); err != nil {
			t.Fatalf("seed decimal %q: %v", c.Name, err)
		}
	}

	// Integer keys at the float64 exactness boundary and the int64 ends:
	// the storage-level half of the #840 class. A float anywhere in the
	// chain turns 2^53+1 into 2^53 and the row count still looks right,
	// so the values themselves are compared three ways: as the key text
	// the source rendered, as the IDs rebuilt from the Arrow rows, and
	// as read back from the destination. The source text is the one a
	// float rendering corrupts first, while the Arrow value and the
	// destination stay exact.
	keyValues := []int64{1<<53 - 1, 1 << 53, 1<<53 + 1, 1<<53 + 2, math.MaxInt64, math.MinInt64}
	if _, err := pg.Pool().Exec(ctx, `CREATE TABLE edge_keys (id bigint PRIMARY KEY, note text NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, v := range keyValues {
		if _, err := pg.Pool().Exec(ctx, `INSERT INTO edge_keys (id, note) VALUES ($1, 'k')`, v); err != nil {
			t.Fatalf("seed key %d: %v", v, err)
		}
	}

	// Text keys holding the separator byte from the #817 collision pair,
	// as single-column keys. No folding exists on this path, so every
	// value must survive as its own row; the composite cases themselves
	// stay pending on #833 in the corpus.
	textKeys := []string{"a\x1fb", "a\x1f", "\x1fb", "a", "b"}
	if _, err := pg.Pool().Exec(ctx, `CREATE TABLE edge_text_keys (k text PRIMARY KEY, note text NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, k := range textKeys {
		if _, err := pg.Pool().Exec(ctx, `INSERT INTO edge_text_keys (k, note) VALUES ($1, 'k')`, k); err != nil {
			t.Fatalf("seed text key %q: %v", k, err)
		}
	}

	src := pgsource.New()
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": pg.DSN()})); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(ctx) }()

	tables := []string{"edge_epochs", "edge_decimals", "edge_keys", "edge_text_keys"}
	policies := map[string]filament.WritePolicy{}
	for _, table := range tables {
		key := "id"
		if table == "edge_text_keys" {
			key = "k"
		}
		policy := filament.WritePolicyForIngestion(filament.IngestionFullReplace)
		policy.Resource, policy.Keys = table, []string{key}
		policies[table] = policy
	}
	dst := pgsink.New()
	if err := dst.Open(ctx, filament.RunSpec{
		Run: "edge-corpus", Resources: tables,
		Sink:          filament.Ref{Config: map[string]any{"dsn": pg.DSN(), "schema": "edge_dst"}},
		WritePolicies: policies,
	}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dst.Close(context.Background()) }()
	if err := dst.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	ids := map[string][]string{}
	keys := map[string][][]string{}
	for _, table := range tables {
		key := "id"
		if table == "edge_text_keys" {
			key = "k"
		}
		ids[table], keys[table] = roundTrip(t, ctx, src, dst, table, key)
	}
	if err := dst.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	// Epochs read back on the same microsecond instant.
	rows, err := pg.Pool().Query(ctx, `SELECT at FROM edge_dst.edge_epochs ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var gotMicros []int64
	for rows.Next() {
		var at time.Time
		if err := rows.Scan(&at); err != nil {
			t.Fatal(err)
		}
		gotMicros = append(gotMicros, at.UnixMicro())
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	wantMicros := make([]int64, len(epochCases))
	for i, c := range epochCases {
		wantMicros[i] = c.Micros
	}
	if !slices.Equal(gotMicros, wantMicros) {
		t.Fatalf("epoch instants = %v, want %v", gotMicros, wantMicros)
	}

	// Decimals read back at exactly the corpus value.
	decRows, err := pg.Pool().Query(ctx, `SELECT amount::text FROM edge_dst.edge_decimals ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer decRows.Close()
	var gotDecimals []string
	for decRows.Next() {
		var text string
		if err := decRows.Scan(&text); err != nil {
			t.Fatal(err)
		}
		gotDecimals = append(gotDecimals, text)
	}
	if err := decRows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(gotDecimals) != len(decimalCases) {
		t.Fatalf("decimal rows = %d, want %d", len(gotDecimals), len(decimalCases))
	}
	for i, c := range decimalCases {
		got, ok := new(big.Rat).SetString(gotDecimals[i])
		if !ok {
			t.Fatalf("decimal %q: destination text %q does not parse", c.Name, gotDecimals[i])
		}
		want, _ := new(big.Rat).SetString(c.Text)
		if got.Cmp(want) != 0 {
			t.Fatalf("decimal %q = %s, want %s", c.Name, gotDecimals[i], c.Text)
		}
	}

	// Integer keys: the source rendered each one exactly, the Arrow
	// rows rebuild the same IDs, and the destination holds the same
	// set.
	var wantIDs []string
	var wantSrcKeys [][]string
	for _, v := range keyValues {
		text := strconv.FormatInt(v, 10)
		wantIDs = append(wantIDs, text)
		wantSrcKeys = append(wantSrcKeys, []string{text})
	}
	if !equalKeys(keys["edge_keys"], wantSrcKeys) {
		t.Fatalf("source keys = %v, want %v", keys["edge_keys"], wantSrcKeys)
	}
	slices.Sort(wantIDs)
	gotIDs := slices.Clone(ids["edge_keys"])
	slices.Sort(gotIDs)
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("source key ids = %v, want %v", gotIDs, wantIDs)
	}
	keyRows, err := pg.Pool().Query(ctx, `SELECT id FROM edge_dst.edge_keys`)
	if err != nil {
		t.Fatal(err)
	}
	defer keyRows.Close()
	var gotKeys []int64
	for keyRows.Next() {
		var v int64
		if err := keyRows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		gotKeys = append(gotKeys, v)
	}
	if err := keyRows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(gotKeys)
	wantKeys := slices.Clone(keyValues)
	slices.Sort(wantKeys)
	if !slices.Equal(gotKeys, wantKeys) {
		t.Fatalf("destination keys = %v, want %v", gotKeys, wantKeys)
	}

	// Text keys: the source rendered every value byte for byte, and
	// every value survived at the destination as its own row.
	var wantTextSrcKeys [][]string
	for _, k := range textKeys {
		wantTextSrcKeys = append(wantTextSrcKeys, []string{k})
	}
	if !equalKeys(keys["edge_text_keys"], wantTextSrcKeys) {
		t.Fatalf("source text keys = %q, want %q", keys["edge_text_keys"], wantTextSrcKeys)
	}
	textRows, err := pg.Pool().Query(ctx, `SELECT k FROM edge_dst.edge_text_keys`)
	if err != nil {
		t.Fatal(err)
	}
	defer textRows.Close()
	var gotText []string
	for textRows.Next() {
		var k string
		if err := textRows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		gotText = append(gotText, k)
	}
	if err := textRows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(gotText)
	wantText := slices.Clone(textKeys)
	slices.Sort(wantText)
	if !slices.Equal(gotText, wantText) {
		t.Fatalf("destination text keys = %q, want %q", gotText, wantText)
	}
}
