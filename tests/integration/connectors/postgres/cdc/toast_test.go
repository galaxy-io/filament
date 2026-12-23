//go:build integration

package cdc_test

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	pgsource "github.com/galaxy-io/filament/connectors/postgres/source"
	"github.com/galaxy-io/filament/streamkit"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// PostgreSQL logs no value for a TOAST column an update leaves as it is. These
// tests make such updates on a real server, with and without an old row to
// take the value from.

// missingTOAST is what the error for an unchanged TOAST value says.
const missingTOAST = "unchanged TOAST column"

// createTOASTTable makes a table whose body is always stored out of line, and
// fills it with ids 1 to 3.
func createTOASTTable(t *testing.T, pg *testcontainers.PG, table, identity string) {
	t.Helper()
	ident := pgx.Identifier{table}.Sanitize()
	for _, sql := range []string{
		`CREATE TABLE ` + ident + ` (id bigint PRIMARY KEY, body text, note text NOT NULL DEFAULT '')`,
		`ALTER TABLE ` + ident + ` ALTER COLUMN body SET STORAGE EXTERNAL`,
		`ALTER TABLE ` + ident + ` REPLICA IDENTITY ` + identity,
		`INSERT INTO ` + ident + ` (id, body) SELECT g, repeat('body ' || g, 2000) FROM generate_series(1, 3) g`,
	} {
		if _, err := pg.Pool().Exec(t.Context(), sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
}

// renderRow is a row as both the destination and the source print it.
func renderRow(columns map[string]string, names []string) string {
	parts := make([]string, len(names))
	for i, name := range names {
		parts[i] = columns[name]
	}
	return strings.Join(parts, "|")
}

// foldBatches applies change batches to a keyed table, in order.
func foldBatches(t *testing.T, rows map[string]string, batches []*arrowbatch.Batch, columns []string) {
	t.Helper()
	for _, batch := range batches {
		data, ops := batch.Rows(), batch.Operations()
		for i := range int(data.NumRows()) {
			values := map[string]string{}
			for c, field := range data.Schema().Fields() {
				values[field.Name] = data.Column(c).ValueStr(i)
			}
			id := values["id"]
			if ops.Len() != 0 && ops.At(i) == filament.OpDelete {
				delete(rows, id)
				continue
			}
			rows[id] = renderRow(values, columns)
		}
	}
}

func sourceRows(t *testing.T, pg *testcontainers.PG, table string, columns []string) map[string]string {
	t.Helper()
	exprs := make([]string, len(columns))
	for i, name := range columns {
		exprs[i] = `coalesce(` + pgx.Identifier{name}.Sanitize() + `::text, '(null)')`
	}
	rows, err := pg.Pool().Query(t.Context(), `SELECT id::text, concat_ws('|', `+strings.Join(exprs, ", ")+`) FROM `+pgx.Identifier{table}.Sanitize())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, row string
		if err := rows.Scan(&id, &row); err != nil {
			t.Fatal(err)
		}
		out[id] = row
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// sameRows compares tables without printing their large values.
func sameRows(t *testing.T, table string, got, want map[string]string) {
	t.Helper()
	for id, row := range want {
		if held, ok := got[id]; !ok {
			t.Errorf("%s: row %s is missing", table, id)
		} else if held != row {
			t.Errorf("%s: row %s = %.40q (%d bytes), want %.40q (%d bytes)", table, id, held, len(held), row, len(row))
		}
	}
	for id := range got {
		if _, ok := want[id]; !ok {
			t.Errorf("%s: row %s is not in the source", table, id)
		}
	}
}

// toastStream drives a continuous stream into tables that commit by epoch, and
// keeps certified positions the way the runner's store does.
type toastStream struct {
	t         *testing.T
	ctx       context.Context
	pg        *testcontainers.PG
	id        string
	config    map[string]any
	columns   map[string][]string
	src       *pgsource.Source
	opts      filament.StreamOpenOpts
	session   filament.StreamSession
	out       *continuousCollector
	applied   map[string]int
	committed filament.DomainPositions
	rows      map[string]map[string]string
}

func newTOASTStream(t *testing.T, pg *testcontainers.PG, id string, retains bool, tables ...string) *toastStream {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	s := &toastStream{
		t: t, ctx: ctx, pg: pg, id: id, columns: map[string][]string{}, committed: filament.DomainPositions{}, rows: map[string]map[string]string{},
		config: map[string]any{"dsn": pg.DSN(), "replication": "cdc", "max_conns": 1},
		opts: filament.StreamOpenOpts{
			Resources: tables, Membership: map[string]filament.ReplicationStreamResourceStatus{}, MembershipRevision: 1,
			Attempt:        filament.AttemptRef{RunID: "run", ExecutionID: "execution", StreamID: id, Generation: 1, Token: 1},
			CheckAuthority: func(context.Context) error { return nil },
		},
	}
	if retains {
		s.opts.Retains = map[string]bool{}
	}
	for _, table := range tables {
		s.rows[table] = map[string]string{}
		s.opts.Membership[table] = filament.ReplicationStreamResourceActive
		if retains {
			s.opts.Retains[table] = true
		}
	}
	t.Cleanup(func() {
		s.close()
		clean := context.WithoutCancel(ctx)
		waitSlotReleased(t, clean, pg, s.slot())
		_, _ = pg.Pool().Exec(clean, `SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name = $1`, s.slot())
		_, _ = pg.Pool().Exec(clean, `DROP PUBLICATION IF EXISTS `+pgx.Identifier{s.slot()}.Sanitize())
		cancel()
	})
	return s
}

func (s *toastStream) slot() string { return "filament_" + s.id }

func (s *toastStream) exec(sql string) {
	s.t.Helper()
	if _, err := s.pg.Pool().Exec(s.ctx, sql); err != nil {
		s.t.Fatalf("%s: %v", sql, err)
	}
}

// open starts an attempt from the committed positions, as a new worker does.
func (s *toastStream) open() {
	s.t.Helper()
	s.close()
	s.src = pgsource.New()
	if err := s.src.Configure(s.ctx, filament.NewConfig(s.config)); err != nil {
		s.t.Fatal(err)
	}
	if err := s.src.SelectColumns(s.columns); err != nil {
		s.t.Fatal(err)
	}
	s.out, s.applied = &continuousCollector{}, map[string]int{}
	s.opts.CommittedPositions = maps.Clone(s.committed)
	s.opts.Attempt.Token++
	session, err := s.src.OpenStream(s.ctx, s.opts)
	if err != nil {
		s.t.Fatal(err)
	}
	s.session = session
}

func (s *toastStream) close() {
	if s.session != nil {
		_ = s.session.Close(context.WithoutCancel(s.ctx))
		s.session = nil
	}
	if s.src != nil {
		_ = s.src.Teardown(context.WithoutCancel(s.ctx))
		s.src = nil
	}
	if s.out != nil {
		s.out.Release()
		s.out = nil
	}
}

// land commits what the last read wrote to the destination.
func (s *toastStream) land() {
	s.t.Helper()
	for _, control := range s.out.controls {
		if control.Kind == filament.Truncate && !s.opts.Retains[control.Resource] {
			clear(s.rows[control.Resource])
		}
	}
	for _, table := range s.opts.Resources {
		batches := s.out.BatchesFor(table)
		columns := []string{"body", "note"}
		if selected, ok := s.columns[table]; ok {
			columns = selected
		}
		foldBatches(s.t, s.rows[table], batches[s.applied[table]:], columns)
		s.applied[table] = len(batches)
	}
}

func (s *toastStream) certify(coverage filament.Coverage) {
	maps.Copy(s.committed, coverage.Positions)
	for _, table := range coverage.Activated {
		s.opts.Membership[table] = filament.ReplicationStreamResourceActive
	}
}

func (s *toastStream) read() (filament.Coverage, error) {
	s.out.controls = nil
	return s.session.Read(s.ctx, s.out, filament.Boundary{MaxRecords: 1, MaxWait: 200 * time.Millisecond, MaxAge: 200 * time.Millisecond})
}

// step reads, lands, certifies and acknowledges one epoch. A failed read
// lands what it wrote and is neither certified nor acknowledged, so a test
// sees a row the stream wrote before it stopped.
func (s *toastStream) step() error {
	s.t.Helper()
	coverage, err := s.read()
	if err != nil {
		s.land()
		return err
	}
	if len(coverage.Positions) == 0 {
		return nil
	}
	s.land()
	s.certify(coverage)
	return s.session.Acknowledge(s.ctx, coverage)
}

// wedged reads until the stream fails, and returns the error.
func (s *toastStream) wedged() error {
	s.t.Helper()
	for range 50 {
		if err := s.step(); err != nil {
			return err
		}
	}
	s.t.Fatal("the stream read past an update whose value it does not have")
	return nil
}

// settle reads until every table equals its source.
func (s *toastStream) settle() {
	s.t.Helper()
	equal := func() bool {
		for _, table := range s.opts.Resources {
			if s.opts.Membership[table] == filament.ReplicationStreamResourcePending || !maps.Equal(s.rows[table], s.want(table)) {
				return false
			}
		}
		return true
	}
	for range 60 {
		if err := s.step(); err != nil {
			s.t.Fatal(err)
		}
		if equal() {
			return
		}
	}
	for _, table := range s.opts.Resources {
		sameRows(s.t, table, s.rows[table], s.want(table))
	}
	s.t.Fatalf("the stream never caught up, membership %v", s.opts.Membership)
}

func (s *toastStream) want(table string) map[string]string {
	s.t.Helper()
	columns := []string{"body", "note"}
	if selected, ok := s.columns[table]; ok {
		columns = selected
	}
	return sourceRows(s.t, s.pg, table, columns)
}

// resync marks a table to be read again, as a run that names it in
// resync_resources does.
func (s *toastStream) resync(table string) {
	s.opts.Membership[table] = filament.ReplicationStreamResourcePending
	s.opts.MembershipRevision++
	streamkit.DropBaselineCursors(s.committed, []string{table})
}

func (s *toastStream) confirmed() string {
	s.t.Helper()
	var lsn string
	if err := s.pg.Pool().QueryRow(s.ctx, `SELECT confirmed_flush_lsn::text FROM pg_replication_slots WHERE slot_name = $1`, s.slot()).Scan(&lsn); err != nil {
		s.t.Fatal(err)
	}
	return lsn
}

// wedge lands the baselines, then makes an update to the bad table that the
// stream cannot read, between changes to the good one.
func (s *toastStream) wedge(bad, good string) {
	s.t.Helper()
	s.open()
	s.settle()
	s.exec(`INSERT INTO ` + good + ` (id, body, note) VALUES (4, 'small', 'before')`)
	s.settle()
	s.exec(`UPDATE ` + bad + ` SET note = 'touched' WHERE id = 1`)
	s.exec(`INSERT INTO ` + good + ` (id, body, note) VALUES (5, 'small', 'after')`)
	s.exec(`DELETE FROM ` + good + ` WHERE id = 2`)
	err := s.wedged()
	for _, want := range []string{missingTOAST, `"body"`, "public." + bad} {
		if !strings.Contains(err.Error(), want) {
			s.t.Fatalf("error = %v, want it to name %s", err, want)
		}
	}
	if strings.Contains(err.Error(), "body 1") {
		s.t.Fatalf("error carries a row's value: %v", err)
	}
}

// A changed key comes with an old tuple that holds the key and nulls. Those
// nulls must not be taken for the unchanged column's value.
func TestPostgresContinuousKeyChangeKeepsUnchangedTOAST(t *testing.T) {
	pg := testcontainers.SharedPostgresCDC(t)
	t.Run("default", func(t *testing.T) {
		const table = "toast_rekey_default"
		createTOASTTable(t, pg, table, "DEFAULT")
		s := newTOASTStream(t, pg, table, false, table)
		s.open()
		s.settle()
		before := maps.Clone(s.rows[table])
		s.exec(`UPDATE ` + table + ` SET id = 10 WHERE id = 1`)
		if err := s.wedged(); !strings.Contains(err.Error(), missingTOAST) {
			t.Fatalf("error = %v, want the missing value", err)
		}
		// Neither the delete of row 1 nor the insert of row 10 landed.
		sameRows(t, table, s.rows[table], before)
	})
	t.Run("full", func(t *testing.T) {
		const table = "toast_rekey_full"
		createTOASTTable(t, pg, table, "FULL")
		s := newTOASTStream(t, pg, table, false, table)
		s.open()
		s.settle()
		s.exec(`UPDATE ` + table + ` SET id = 10 WHERE id = 1`)
		s.exec(`UPDATE ` + table + ` SET note = 'touched' WHERE id = 2`)
		s.settle()
	})
}

// A bounded run shares the decoder, so it must stop on the same update.
func TestPostgresCDCKeyChangeKeepsUnchangedTOAST(t *testing.T) {
	pg := testcontainers.SharedPostgresCDC(t)
	for _, identity := range []string{"DEFAULT", "FULL"} {
		t.Run(identity, func(t *testing.T) {
			table := "toast_bounded_rekey_" + strings.ToLower(identity)
			createTOASTTable(t, pg, table, identity)
			b := newTOASTCycles(t, pg, table)
			if err := b.run(nil, table); err != nil {
				t.Fatal(err)
			}
			before := maps.Clone(b.rows[table])
			if _, err := pg.Pool().Exec(t.Context(), `UPDATE `+table+` SET id = 10 WHERE id = 1`); err != nil {
				t.Fatal(err)
			}
			err := b.run(nil, table)
			if identity == "FULL" {
				if err != nil {
					t.Fatal(err)
				}
				sameRows(t, table, b.rows[table], sourceRows(t, pg, table, []string{"body", "note"}))
				return
			}
			if err == nil || !strings.Contains(err.Error(), missingTOAST) {
				t.Fatalf("error = %v, want the missing value", err)
			}
			// Neither the delete of row 1 nor the insert of row 10 landed.
			sameRows(t, table, b.rows[table], before)
		})
	}
}

// toastCycles runs bounded CDC cycles into keyed tables.
type toastCycles struct {
	t           *testing.T
	pg          *testcontainers.PG
	slot        string
	checkpoints map[string]filament.Checkpoint
	rows        map[string]map[string]string
}

func newTOASTCycles(t *testing.T, pg *testcontainers.PG, name string) *toastCycles {
	b := &toastCycles{t: t, pg: pg, slot: "filament_" + name, checkpoints: map[string]filament.Checkpoint{}, rows: map[string]map[string]string{}}
	t.Cleanup(func() {
		ctx := context.Background()
		waitSlotReleased(t, ctx, pg, b.slot)
		_, _ = pg.Pool().Exec(ctx, `SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name = $1`, b.slot)
		_, _ = pg.Pool().Exec(ctx, `DROP PUBLICATION IF EXISTS `+pgx.Identifier{b.slot}.Sanitize())
	})
	return b
}

// run extracts one cycle. A failed cycle lands what it wrote and keeps the
// checkpoints it started from.
func (b *toastCycles) run(selected map[string][]string, tables ...string) error {
	b.t.Helper()
	ctx, cancel := context.WithTimeout(b.t.Context(), 30*time.Second)
	defer cancel()
	src := pgsource.New()
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": b.pg.DSN(), "slot_name": b.slot})); err != nil {
		b.t.Fatal(err)
	}
	defer func() { _ = src.Teardown(context.WithoutCancel(ctx)) }()
	if err := src.SelectColumns(selected); err != nil {
		b.t.Fatal(err)
	}
	checkpoints := map[string]filament.Checkpoint{}
	for _, table := range tables {
		if cp := b.checkpoints[table]; cp != nil {
			checkpoints[table] = cp
		}
	}
	if err := src.AcknowledgeChanges(ctx, checkpoints); err != nil {
		b.t.Fatal(err)
	}
	out := &testutil.CollectSink{}
	defer out.Release()
	err := src.ExtractChanges(ctx, out, filament.ChangeExtractOpts{Resources: tables, Checkpoints: checkpoints})
	for _, table := range tables {
		if b.rows[table] == nil {
			b.rows[table] = map[string]string{}
		}
		columns := []string{"body", "note"}
		if names, ok := selected[table]; ok {
			columns = names
		}
		foldBatches(b.t, b.rows[table], out.BatchesFor(table), columns)
	}
	if err != nil {
		return err
	}
	for _, table := range tables {
		b.checkpoints[table] = testutil.StreamCheckpoint(b.t, out.Records, table)
	}
	return nil
}

// A bounded pipeline gets past the update once its table is excluded, read
// again, or read without the column.
func TestPostgresCDCRecoversFromMissingTOASTValue(t *testing.T) {
	pg := testcontainers.SharedPostgresCDC(t)
	columns := []string{"body", "note"}
	setup := func(t *testing.T, name string) (b *toastCycles, bad, good string) {
		t.Helper()
		bad, good = "toast_cycle_"+name, "toast_cycle_"+name+"_ok"
		createTOASTTable(t, pg, bad, "DEFAULT")
		createTOASTTable(t, pg, good, "DEFAULT")
		b = newTOASTCycles(t, pg, bad)
		if err := b.run(nil, bad, good); err != nil {
			t.Fatal(err)
		}
		for _, sql := range []string{
			`UPDATE ` + bad + ` SET note = 'touched' WHERE id = 1`,
			`INSERT INTO ` + good + ` (id, body) VALUES (4, 'small')`,
			`DELETE FROM ` + good + ` WHERE id = 2`,
		} {
			if _, err := pg.Pool().Exec(t.Context(), sql); err != nil {
				t.Fatal(err)
			}
		}
		for range 2 {
			if err := b.run(nil, bad, good); err == nil || !strings.Contains(err.Error(), missingTOAST) {
				t.Fatalf("error = %v, want the missing value", err)
			}
		}
		return b, bad, good
	}
	t.Run("exclude", func(t *testing.T) {
		b, _, good := setup(t, "exclude")
		if err := b.run(nil, good); err != nil {
			t.Fatal(err)
		}
		sameRows(t, good, b.rows[good], sourceRows(t, pg, good, columns))
	})
	t.Run("resync", func(t *testing.T) {
		b, bad, good := setup(t, "resync")
		if _, err := pg.Pool().Exec(t.Context(), `ALTER TABLE `+bad+` REPLICA IDENTITY FULL`); err != nil {
			t.Fatal(err)
		}
		delete(b.checkpoints, bad)
		if err := b.run(nil, bad, good); err != nil {
			t.Fatal(err)
		}
		if _, err := pg.Pool().Exec(t.Context(), `UPDATE `+bad+` SET note = 'again' WHERE id = 2`); err != nil {
			t.Fatal(err)
		}
		if err := b.run(nil, bad, good); err != nil {
			t.Fatal(err)
		}
		for _, table := range []string{bad, good} {
			sameRows(t, table, b.rows[table], sourceRows(t, pg, table, columns))
		}
	})
	t.Run("deselect", func(t *testing.T) {
		b, bad, good := setup(t, "deselect")
		selected := map[string][]string{bad: {"id", "note"}}
		if err := b.run(selected, bad, good); err != nil {
			t.Fatal(err)
		}
		sameRows(t, good, b.rows[good], sourceRows(t, pg, good, columns))
		if got := b.rows[bad]["1"]; got != "1|touched" {
			t.Fatalf("row 1 = %q, want the update without its body", got)
		}
	})
}

// A worker that meets the update fails the same way each time it starts, and
// neither the stream's position nor its slot moves past it.
func TestPostgresContinuousMissingTOASTValueHoldsPosition(t *testing.T) {
	pg := testcontainers.SharedPostgresCDC(t)
	const bad, good = "toast_hold", "toast_hold_ok"
	createTOASTTable(t, pg, bad, "DEFAULT")
	createTOASTTable(t, pg, good, "DEFAULT")
	s := newTOASTStream(t, pg, bad, false, bad, good)
	s.wedge(bad, good)
	committed, landed, confirmed := maps.Clone(s.committed), maps.Clone(s.rows[good]), s.confirmed()
	for range 3 {
		s.open()
		if err := s.wedged(); !strings.Contains(err.Error(), missingTOAST) {
			t.Fatalf("error = %v, want the missing value", err)
		}
	}
	for domain, position := range committed {
		if got := s.committed[domain]; string(got.Value) != string(position.Value) {
			t.Fatalf("position of %v moved from %s to %s", domain, position.Value, got.Value)
		}
	}
	if len(s.committed) != len(committed) {
		t.Fatalf("committed %d positions, want %d", len(s.committed), len(committed))
	}
	if got := s.confirmed(); got != confirmed {
		t.Fatalf("slot moved from %s to %s", confirmed, got)
	}
	sameRows(t, good, s.rows[good], landed)
}

// A wedged stream goes on once the table leaves it, is read again, or is read
// without the column. The other table misses nothing and repeats nothing.
func TestPostgresContinuousRecoversFromMissingTOASTValue(t *testing.T) {
	pg := testcontainers.SharedPostgresCDC(t)
	setup := func(t *testing.T, name string, retains bool) (s *toastStream, bad, good string) {
		t.Helper()
		bad, good = "toast_"+name, "toast_"+name+"_ok"
		createTOASTTable(t, pg, bad, "DEFAULT")
		createTOASTTable(t, pg, good, "DEFAULT")
		s = newTOASTStream(t, pg, bad, retains, bad, good)
		s.wedge(bad, good)
		return s, bad, good
	}
	t.Run("exclude", func(t *testing.T) {
		s, bad, good := setup(t, "exclude", false)
		s.opts.Resources = []string{good}
		delete(s.opts.Membership, bad)
		s.opts.MembershipRevision++
		s.open()
		s.settle()
		if got := len(s.out.BatchesFor(good)); got != 2 {
			t.Fatalf("the other table got %d changes, want the insert and the delete once each", got)
		}
		if got := s.out.BatchesFor(bad); len(got) != 0 {
			t.Fatalf("the excluded table still sent %d changes", len(got))
		}
	})
	for _, retains := range []bool{false, true} {
		for _, crash := range []string{"none", "landed", "lost"} {
			name := fmt.Sprintf("resync_%s_retains_%v", crash, retains)
			t.Run(name, func(t *testing.T) {
				s, bad, good := setup(t, name, retains)
				s.exec(`DELETE FROM ` + bad + ` WHERE id = 3`)
				s.exec(`ALTER TABLE ` + bad + ` REPLICA IDENTITY FULL`)
				s.resync(bad)
				if crash != "none" {
					// The worker dies over every epoch once, before or after
					// its rows committed, and never certifies it first.
					for range 4 {
						s.open()
						coverage, err := s.read()
						if err != nil {
							t.Fatal(err)
						}
						if crash == "landed" && len(coverage.Positions) > 0 {
							s.land()
						}
						s.open()
						if err := s.step(); err != nil {
							t.Fatal(err)
						}
					}
				}
				s.open()
				s.settle()
				s.exec(`UPDATE ` + bad + ` SET note = 'later' WHERE id = 1`)
				s.exec(`UPDATE ` + bad + ` SET id = 20 WHERE id = 2`)
				s.exec(`UPDATE ` + good + ` SET body = 'new' WHERE id = 1`)
				s.settle()
			})
		}
	}
	t.Run("deselect", func(t *testing.T) {
		s, bad, good := setup(t, "deselect", false)
		s.columns[bad] = []string{"id", "note"}
		// A changed selection reads the table again.
		s.resync(bad)
		s.open()
		s.settle()
		s.exec(`UPDATE ` + bad + ` SET note = 'later' WHERE id = 2`)
		s.exec(`UPDATE ` + good + ` SET body = 'new' WHERE id = 1`)
		s.settle()
	})
	// Without FULL a table read again goes on only until the next such update.
	t.Run("resync_default", func(t *testing.T) {
		s, bad, _ := setup(t, "resync_default", false)
		s.resync(bad)
		s.open()
		s.settle()
		s.exec(`UPDATE ` + bad + ` SET note = 'later' WHERE id = 1`)
		if err := s.wedged(); !strings.Contains(err.Error(), missingTOAST) {
			t.Fatalf("error = %v, want the missing value", err)
		}
	})
}

// An update logged before a table's baseline is in the baseline. A destination
// that keeps its rows still needs the changes from before it, so the stream
// stops there until the table is read again.
func TestPostgresContinuousUpdateBeforeBaseline(t *testing.T) {
	pg := testcontainers.SharedPostgresCDC(t)
	for _, retains := range []bool{false, true} {
		t.Run(fmt.Sprintf("retains_%v", retains), func(t *testing.T) {
			table := fmt.Sprintf("toast_early_%v", retains)
			createTOASTTable(t, pg, table, "DEFAULT")
			s := newTOASTStream(t, pg, table, retains, table)
			s.open()
			s.exec(`UPDATE ` + table + ` SET note = 'early' WHERE id = 1`)
			if retains {
				if err := s.wedged(); !strings.Contains(err.Error(), missingTOAST) {
					t.Fatalf("error = %v, want the missing value", err)
				}
				s.exec(`ALTER TABLE ` + table + ` REPLICA IDENTITY FULL`)
				s.resync(table)
				s.open()
			}
			s.settle()
			s.exec(`INSERT INTO ` + table + ` (id, body) VALUES (4, 'small')`)
			s.settle()
		})
	}
}

// A stream of changes only has no baseline to read a table again with. The
// table has to leave the stream until the log is read past the update.
func TestPostgresContinuousChangesOnlyRecoversByExclusion(t *testing.T) {
	pg := testcontainers.SharedPostgresCDC(t)
	const bad, good = "toast_changes", "toast_changes_ok"
	createTOASTTable(t, pg, bad, "DEFAULT")
	createTOASTTable(t, pg, good, "DEFAULT")
	s := newTOASTStream(t, pg, bad, false, bad, good)
	s.config["snapshot_mode"] = "none"
	for _, table := range []string{bad, good} {
		s.rows[table] = sourceRows(t, pg, table, []string{"body", "note"})
	}
	s.open()
	s.exec(`UPDATE ` + bad + ` SET note = 'touched' WHERE id = 1`)
	s.exec(`INSERT INTO ` + good + ` (id, body) VALUES (4, 'small')`)
	s.exec(`ALTER TABLE ` + bad + ` REPLICA IDENTITY FULL`)
	s.resync(bad)
	for range 2 {
		if err := s.wedged(); !strings.Contains(err.Error(), missingTOAST) {
			t.Fatalf("error = %v, want the missing value", err)
		}
		s.open()
	}
	s.opts.Resources = []string{good}
	delete(s.opts.Membership, bad)
	s.opts.MembershipRevision++
	s.open()
	s.settle()

	s.opts.Resources = []string{bad, good}
	s.resync(bad)
	s.open()
	s.exec(`UPDATE ` + bad + ` SET note = 'later' WHERE id = 1`)
	s.settle()
}

// A changes-only pipeline whose only table stopped can't drop that table, so
// it is created again. The new pipeline's slot starts past the update.
func TestPostgresContinuousChangesOnlyOneTableStartsOver(t *testing.T) {
	pg := testcontainers.SharedPostgresCDC(t)
	const table = "toast_changes_one"
	createTOASTTable(t, pg, table, "DEFAULT")
	old := newTOASTStream(t, pg, table, false, table)
	old.config["snapshot_mode"] = "none"
	old.rows[table] = sourceRows(t, pg, table, []string{"body", "note"})
	old.open()
	old.exec(`UPDATE ` + table + ` SET note = 'touched' WHERE id = 1`)
	if err := old.wedged(); !strings.Contains(err.Error(), missingTOAST) {
		t.Fatalf("error = %v, want the missing value", err)
	}
	old.close()

	s := newTOASTStream(t, pg, table+"_again", false, table)
	s.config["snapshot_mode"] = "none"
	s.rows[table] = maps.Clone(old.rows[table])
	s.open()
	s.exec(`ALTER TABLE ` + table + ` REPLICA IDENTITY FULL`)
	s.exec(`UPDATE ` + table + ` SET note = 'later' WHERE id = 1`)
	s.exec(`UPDATE ` + table + ` SET note = 'later' WHERE id = 2`)
	s.settle()
}

// Each partition keeps an identity of its own. FULL on the parent alone leaves
// the partitions to stop the stream again after a resync. FULL on each
// partition lets it go on.
func TestPostgresContinuousPartitionsNeedTheirOwnIdentity(t *testing.T) {
	pg := testcontainers.SharedPostgresCDC(t)
	const table = "toast_parts"
	s := newTOASTStream(t, pg, table, false, table)
	s.exec(`CREATE TABLE ` + table + ` (id bigint PRIMARY KEY, body text, note text NOT NULL DEFAULT '') PARTITION BY RANGE (id)`)
	s.exec(`ALTER TABLE ` + table + ` ALTER COLUMN body SET STORAGE EXTERNAL`)
	s.exec(`CREATE TABLE ` + table + `_1 PARTITION OF ` + table + ` FOR VALUES FROM (0) TO (100)`)
	s.exec(`CREATE TABLE ` + table + `_2 PARTITION OF ` + table + ` DEFAULT`)
	s.exec(`INSERT INTO ` + table + ` (id, body) SELECT g, repeat('body ' || g, 2000) FROM generate_series(1, 3) g`)
	s.open()
	s.settle()
	stops := func(update string) {
		t.Helper()
		s.exec(update)
		if err := s.wedged(); !strings.Contains(err.Error(), missingTOAST) || !strings.Contains(err.Error(), "public."+table) {
			t.Fatalf("error = %v, want the missing value in %s", err, table)
		}
	}
	stops(`UPDATE ` + table + ` SET note = 'touched' WHERE id = 1`)
	s.exec(`ALTER TABLE ` + table + ` REPLICA IDENTITY FULL`)
	s.resync(table)
	s.open()
	s.settle()
	stops(`UPDATE ` + table + ` SET note = 'again' WHERE id = 2`)

	s.exec(`ALTER TABLE ` + table + `_1 REPLICA IDENTITY FULL`)
	s.exec(`ALTER TABLE ` + table + `_2 REPLICA IDENTITY FULL`)
	s.resync(table)
	s.open()
	s.settle()
	s.exec(`UPDATE ` + table + ` SET note = 'later' WHERE id = 3`)
	s.exec(`UPDATE ` + table + ` SET id = 200 WHERE id = 1`)
	s.settle()
}

// A run names the tables an update can stop it on, and their columns.
func TestPostgresCDCWarnsOfTOASTRisks(t *testing.T) {
	pg := testcontainers.SharedPostgresCDC(t)
	tables := []string{"risk_default", "risk_full", "risk_narrow", "risk_plain", "risk_index", "risk_include", "risk_key_include", "risk_selected", "risk_unselected", "risk_parts", "risk_parts_full", "risk_parts_parent", "risk_spread"}
	for _, sql := range []string{
		`CREATE TABLE risk_default (id text PRIMARY KEY, body text, doc jsonb, n int, gone text)`,
		`ALTER TABLE risk_default DROP COLUMN gone`,
		`CREATE TABLE risk_full (id bigint PRIMARY KEY, body text)`,
		`ALTER TABLE risk_full REPLICA IDENTITY FULL`,
		`CREATE TABLE risk_narrow (id bigint PRIMARY KEY, code varchar(10))`,
		`CREATE TABLE risk_plain (id bigint PRIMARY KEY, body text)`,
		`ALTER TABLE risk_plain ALTER COLUMN body SET STORAGE PLAIN`,
		`CREATE TABLE risk_index (id bigint PRIMARY KEY, code text NOT NULL, body text)`,
		`CREATE UNIQUE INDEX risk_index_code ON risk_index (id, code)`,
		`ALTER TABLE risk_index REPLICA IDENTITY USING INDEX risk_index_code`,
		// An identity index logs its key columns, not its INCLUDE columns.
		`CREATE TABLE risk_include (id bigint PRIMARY KEY, code int NOT NULL, body text)`,
		`CREATE UNIQUE INDEX risk_include_code ON risk_include (code) INCLUDE (body)`,
		`ALTER TABLE risk_include REPLICA IDENTITY USING INDEX risk_include_code`,
		`CREATE TABLE risk_key_include (id text, body text, PRIMARY KEY (id) INCLUDE (body))`,
		`CREATE TABLE risk_selected (id bigint PRIMARY KEY, body text, doc text)`,
		`CREATE TABLE risk_unselected (id bigint PRIMARY KEY, body text, n int)`,
		`CREATE TABLE risk_parts (id bigint PRIMARY KEY, body text) PARTITION BY RANGE (id)`,
		`CREATE TABLE risk_parts_1 PARTITION OF risk_parts FOR VALUES FROM (0) TO (10)`,
		`CREATE TABLE risk_parts_2 PARTITION OF risk_parts DEFAULT`,
		`ALTER TABLE risk_parts_1 REPLICA IDENTITY FULL`,
		`CREATE TABLE risk_parts_full (id bigint PRIMARY KEY, body text) PARTITION BY RANGE (id)`,
		`CREATE TABLE risk_parts_full_1 PARTITION OF risk_parts_full DEFAULT`,
		`ALTER TABLE risk_parts_full_1 REPLICA IDENTITY FULL`,
		// A parent's identity does not reach its partitions, even new ones.
		`CREATE TABLE risk_parts_parent (id bigint PRIMARY KEY, body text) PARTITION BY RANGE (id)`,
		`CREATE TABLE risk_parts_parent_1 PARTITION OF risk_parts_parent FOR VALUES FROM (0) TO (10)`,
		`ALTER TABLE risk_parts_parent REPLICA IDENTITY FULL`,
		`CREATE TABLE risk_parts_parent_2 PARTITION OF risk_parts_parent DEFAULT`,
		// A leaf outside the source schema is named with its schema, so two
		// leaves with one name are both listed, each once though two columns
		// are at risk. Leaves of a sub-partition are listed under the root.
		`CREATE SCHEMA risk_archive`,
		`CREATE TABLE risk_spread (id bigint PRIMARY KEY, body text, doc jsonb) PARTITION BY RANGE (id)`,
		`CREATE TABLE risk_spread_1 PARTITION OF risk_spread FOR VALUES FROM (0) TO (10)`,
		`CREATE TABLE risk_archive.risk_spread_1 PARTITION OF risk_spread FOR VALUES FROM (10) TO (20)`,
		`CREATE TABLE risk_archive.risk_spread_2 PARTITION OF risk_spread FOR VALUES FROM (20) TO (30) PARTITION BY RANGE (id)`,
		`CREATE TABLE "Risk_Spread_3" PARTITION OF risk_archive.risk_spread_2 FOR VALUES FROM (20) TO (25)`,
		`CREATE TABLE risk_archive.risk_spread_4 PARTITION OF risk_archive.risk_spread_2 FOR VALUES FROM (25) TO (30)`,
		`ALTER TABLE risk_archive.risk_spread_4 REPLICA IDENTITY FULL`,
		`CREATE TABLE risk_outside (id bigint PRIMARY KEY, body text)`,
	} {
		if _, err := pg.Pool().Exec(t.Context(), sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	selected := map[string][]string{"risk_selected": {"id", "doc"}, "risk_unselected": {"id", "n"}}
	want := []string{
		"risk_default [body doc]", "risk_include [body]", "risk_index [body]", "risk_key_include [body]",
		"risk_parts [body] partitions [risk_parts_2]", "risk_parts_parent [body] partitions [risk_parts_parent_1 risk_parts_parent_2]", "risk_selected [doc]",
		"risk_spread [body doc] partitions [Risk_Spread_3 risk_spread_1 risk_archive.risk_spread_1]",
	}

	warned := captureRisks(t)
	b := newTOASTCycles(t, pg, "toast_risks")
	if err := b.run(selected, tables...); err != nil {
		t.Fatal(err)
	}
	if got := warned(); !slices.Equal(got, want) {
		t.Fatalf("bounded run warned of %v, want %v", got, want)
	}
	s := newTOASTStream(t, pg, "toast_risks_stream", false, tables...)
	s.columns = selected
	s.open()
	if got := warned(); !slices.Equal(got, want) {
		t.Fatalf("continuous run warned of %v, want %v", got, want)
	}
}

// riskLog is a log handler that keeps the TOAST risks it is given.
type riskLog struct {
	slog.Handler
	mu    sync.Mutex
	risks []string
}

func (*riskLog) Enabled(context.Context, slog.Level) bool { return true }

func (l *riskLog) Handle(_ context.Context, r slog.Record) error {
	attrs := map[string]slog.Value{}
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value
		return true
	})
	if attrs["event.name"].String() == "postgres.cdc.toast_risk" && r.Level == slog.LevelWarn {
		l.mu.Lock()
		defer l.mu.Unlock()
		risk := fmt.Sprintf("%v %v", attrs["table"], attrs["columns"])
		if partitions, ok := attrs["partitions"]; ok {
			risk += fmt.Sprintf(" partitions %v", partitions)
		}
		l.risks = append(l.risks, risk)
	}
	return nil
}

// captureRisks returns a function that takes the risks logged since it was last
// called.
func captureRisks(t *testing.T) func() []string {
	t.Helper()
	previous, l := slog.Default(), &riskLog{Handler: slog.DiscardHandler}
	slog.SetDefault(slog.New(l))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return func() []string {
		l.mu.Lock()
		defer l.mu.Unlock()
		risks := l.risks
		l.risks = nil
		return risks
	}
}

// A key can be stored out of line too. Postgres then sends it in the old
// tuple when it is part of the identity, as a primary key is by default, so an
// update that leaves it alone is readable.
func TestPostgresContinuousReadsUnchangedTOASTKey(t *testing.T) {
	pg := testcontainers.SharedPostgresCDC(t)
	for _, identity := range []string{"DEFAULT", "FULL"} {
		t.Run(identity, func(t *testing.T) {
			table := "toast_key_" + strings.ToLower(identity)
			s := newTOASTStream(t, pg, table, false, table)
			s.exec(`CREATE TABLE ` + table + ` (id text PRIMARY KEY, body text, note text NOT NULL DEFAULT '')`)
			s.exec(`ALTER TABLE ` + table + ` ALTER COLUMN id SET STORAGE EXTERNAL`)
			s.exec(`ALTER TABLE ` + table + ` REPLICA IDENTITY ` + identity)
			s.exec(`INSERT INTO ` + table + ` (id, body) SELECT repeat(g::text, 2400), 'small' FROM generate_series(1, 3) g`)
			s.open()
			s.settle()
			s.exec(`UPDATE ` + table + ` SET note = 'touched' WHERE id LIKE '1%'`)
			s.exec(`UPDATE ` + table + ` SET id = repeat('4', 2400) WHERE id LIKE '2%'`)
			s.exec(`DELETE FROM ` + table + ` WHERE id LIKE '3%'`)
			s.settle()
			if got := slices.Sorted(maps.Values(s.rows[table])); !slices.Equal(got, []string{"small|", "small|touched"}) {
				t.Fatalf("rows = %v", got)
			}
		})
	}
}
