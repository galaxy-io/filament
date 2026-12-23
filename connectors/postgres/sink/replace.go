package postgres

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
)

var _ filament.ResourceCommitPreparer = (*Sink)(nil)

// Session-local stages survive autocommitted COPYs. Only publication
// opens a transaction spanning multiple resources.
type replacementWrite struct {
	conn   *pgxpool.Conn
	tx     pgx.Tx
	tables map[string]*replacement
}

type replacement struct {
	target    *table
	stage     string
	rows      int64
	published bool
}

// IsolatesResources permits resource failures during a bounded snapshot.
// Append and key-based batch writes are already durable. Transactional
// epochs, on the other hand, must be aborted as a unit.
func (t *Sink) IsolatesResources() bool {
	return !t.transactionalWrites && t.replacements.tables != nil
}

// AbortResource runs after Apply has drained. Excluding a failed destination
// from publication also protects it when the very first batch was rejected.
func (t *Sink) AbortResource(_ context.Context, resource string) error {
	if !t.IsolatesResources() {
		return errors.New("postgres sink: resource isolation unavailable")
	}
	if err := t.session.lifecycle.CheckApply(); err != nil {
		return err
	}
	if r := t.replacements.tables[resource]; r != nil && r.published {
		return fmt.Errorf("postgres sink: cannot exclude published replacement %q", resource)
	}
	delete(t.replacements.tables, resource)
	return nil
}

// finish ends the private session, dropping even quarantined stages. Never
// return a session carrying temporary tables to another pool borrower.
func (w *replacementWrite) finish(ctx context.Context) error {
	clear(w.tables)
	if w.conn == nil {
		return nil
	}
	var err error
	if w.tx != nil {
		err = w.tx.Rollback(ctx)
		if errors.Is(err, pgx.ErrTxClosed) {
			err = nil
		}
		w.tx = nil
	}
	conn := w.conn.Hijack()
	w.conn = nil
	return errors.Join(err, conn.Close(ctx))
}

func (t *Sink) replacementConn(ctx context.Context) (*pgx.Conn, error) {
	w := &t.replacements
	if w.conn == nil {
		conn, err := t.pool.Acquire(ctx)
		if err != nil {
			return nil, err
		}
		w.conn = conn
	}
	return w.conn.Conn(), nil
}

func (t *Sink) publicationTx(ctx context.Context) (pgx.Tx, error) {
	w := &t.replacements
	if w.tx != nil {
		return w.tx, nil
	}
	conn, err := t.replacementConn(ctx)
	if err != nil {
		return nil, err
	}
	w.tx, err = conn.Begin(ctx)
	return w.tx, err
}

// Only data and integrity errors are local, and only once the failed
// statement or publication savepoint has rolled back.
func replacementError(ctx context.Context, name string, err error) error {
	var pgErr *pgconn.PgError
	if ctx.Err() == nil && errors.As(err, &pgErr) && (strings.HasPrefix(pgErr.Code, "22") || strings.HasPrefix(pgErr.Code, "23")) {
		return &filament.ResourceError{Resource: name, Err: err}
	}
	return err
}

func replacementSavepoint(ctx context.Context, tx pgx.Tx, name string, write func(pgx.Tx) error) error {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	if err := write(sp); err != nil {
		if rollback := sp.Rollback(ctx); rollback != nil {
			return errors.Join(err, rollback)
		}
		return replacementError(ctx, name, err)
	}
	return sp.Commit(ctx)
}

func (t *Sink) stageReplacement(ctx context.Context, tbl *table, b *arrowbatch.Batch) (filament.WriteReceipt, error) {
	c, err := tbl.copierFor(b.Rows(), true)
	if err != nil {
		return filament.WriteReceipt{}, &filament.ResourceError{Resource: b.Resource, Err: err}
	}
	payload, crc := c.encode(b.Rows(), 0, b.NumRows(), false, nil)
	if err := verifyCopyChecksum(payload, crc); err != nil {
		return filament.WriteReceipt{}, copyError("verify copy", b.Resource, b.Seq, err)
	}

	// Encoding remains parallel. Only the temporary table COPYs share a connection.
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	r := t.replacements.tables[b.Resource]
	if r == nil || r.target != tbl {
		return filament.WriteReceipt{}, fmt.Errorf("postgres sink: replacement not prepared for %q", b.Resource)
	}
	if t.replacements.tx != nil {
		return filament.WriteReceipt{}, errors.New("postgres sink: replacement publication already started")
	}
	conn, err := t.replacementConn(ctx)
	if err != nil {
		return filament.WriteReceipt{}, err
	}
	if r.stage == "" {
		// If a proxy switches backends, never match another run's stage.
		stage := "pg_temp.filament_replace_" + rand.Text()
		if err := tbl.createStage(ctx, conn, stage); err != nil {
			return filament.WriteReceipt{}, replacementError(ctx, b.Resource, fmt.Errorf("stage %q: %w", b.Resource, err))
		}
		r.stage = stage
	}
	tag, err := conn.PgConn().CopyFrom(ctx, bytes.NewReader(payload), c.sql(r.stage, tbl.idents))
	if err != nil {
		return filament.WriteReceipt{}, replacementError(ctx, b.Resource, copyError("stage copy", b.Resource, b.Seq, err))
	}
	if tag.RowsAffected() != int64(b.NumRows()) {
		return filament.WriteReceipt{}, fmt.Errorf("postgres sink: staged row count mismatch for %q", b.Resource)
	}
	r.rows += tag.RowsAffected()
	return t.receipt(b, b.NumRows(), int64(len(payload)), writeIntegrity{arrow: b.IntegrityCRC(), encoded: crc}), nil
}

// Use the physical types of existing columns, including enums and arrays.
// Only replicate selected columns, so defaults and triggers run at publication.
func (tbl *table) createStage(ctx context.Context, conn *pgx.Conn, stage string) error {
	columns := make([]string, len(tbl.idents))
	for i, id := range tbl.idents {
		columns[i] = id + " " + tbl.types[i]
	}
	if len(tbl.addColumns) > 0 {
		rows, err := conn.Query(ctx, `SELECT attname, pg_catalog.format_type(atttypid,atttypmod)
 FROM pg_catalog.pg_attribute WHERE attrelid=$1::regclass AND attnum>0 AND NOT attisdropped`, tbl.qualified)
		if err != nil {
			return err
		}
		defer rows.Close()
		live := make(map[string]string)
		for rows.Next() {
			var name, typ string
			if err := rows.Scan(&name, &typ); err != nil {
				return err
			}
			live[pgx.Identifier{name}.Sanitize()] = typ
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for i, id := range tbl.idents {
			if typ, ok := live[id]; ok {
				columns[i] = id + " " + typ
			}
		}
	}
	_, err := conn.Exec(ctx, "CREATE TEMP TABLE "+stage+" ("+strings.Join(columns, ", ")+") ON COMMIT PRESERVE ROWS")
	return err
}

// PrepareResourceCommit checks constraints on the real tables while the
// runner can still quarantine a rejected destination. Nothing is durable yet.
func (t *Sink) PrepareResourceCommit(ctx context.Context) ([]filament.ResourceError, error) {
	if err := t.session.lifecycle.CheckApply(); err != nil {
		return nil, err
	}
	w := &t.replacements
	if len(w.tables) == 0 {
		return nil, nil
	}
	tx, err := t.publicationTx(ctx)
	if err != nil {
		t.session.lifecycle.Fail(err)
		return nil, err
	}
	var failures []filament.ResourceError
	for _, name := range slices.Sorted(maps.Keys(w.tables)) {
		r := w.tables[name]
		if r.published {
			continue
		}
		if err := t.session.lifecycle.ResourceFailure(name); err != nil {
			return nil, err
		}
		err := replacementSavepoint(ctx, tx, name, func(sp pgx.Tx) error {
			return t.publishReplacement(ctx, sp, r)
		})
		if err == nil {
			r.published = true
			continue
		}
		var local *filament.ResourceError
		if !errors.As(err, &local) {
			t.session.lifecycle.Fail(err)
			return nil, err
		}
		_ = t.session.lifecycle.FailResource(name, local.Err)
		failures = append(failures, *local)
	}
	return failures, nil
}

func (t *Sink) commitReplacements(ctx context.Context) error {
	w := &t.replacements
	if len(w.tables) == 0 {
		return nil
	}
	tx, err := t.publicationTx(ctx)
	if err != nil {
		return err
	}
	// Lock in deterministic order. A failure publishing any table rolls back
	// every truncation, including those of intentionally empty sources.
	for _, name := range slices.Sorted(maps.Keys(w.tables)) {
		if err := t.session.lifecycle.ResourceFailure(name); err != nil {
			return err
		}
		if w.tables[name].published {
			continue
		}
		if err := t.publishReplacement(ctx, tx, w.tables[name]); err != nil {
			return fmt.Errorf("publish replacement %q: %w", name, err)
		}
	}
	err = tx.Commit(ctx)
	w.tx = nil
	return err
}

func (t *Sink) publishReplacement(ctx context.Context, tx pgx.Tx, r *replacement) error {
	tbl := r.target
	if _, err := tx.Exec(ctx, "LOCK TABLE "+tbl.qualified+" IN ACCESS EXCLUSIVE MODE"); err != nil {
		return err
	}
	if err := t.validateTable(ctx, tx, tbl); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "TRUNCATE "+tbl.qualified); err != nil {
		return err
	}
	if len(tbl.addColumns) > 0 {
		if _, err := tx.Exec(ctx, "ALTER TABLE "+tbl.qualified+" ADD COLUMN IF NOT EXISTS "+strings.Join(tbl.addColumns, ", ADD COLUMN IF NOT EXISTS ")); err != nil {
			return err
		}
	}
	if r.stage == "" {
		return nil
	}
	columns := strings.Join(tbl.idents, ", ")
	tag, err := tx.Exec(ctx, "INSERT INTO "+tbl.qualified+" ("+columns+") SELECT "+columns+" FROM "+r.stage)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != r.rows {
		return fmt.Errorf("published %d of %d staged rows", tag.RowsAffected(), r.rows)
	}
	return nil
}
