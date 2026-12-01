package sqlserver

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"

	"github.com/apache/arrow-go/v18/arrow"
	mssql "github.com/microsoft/go-mssqldb"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
)

// Apply validates the batch against the run's write policy, then routes it:
// replace and append bulk load into the table, upsert and merge fold through a
// temp table.
func (t *Sink) Apply(ctx context.Context, b *arrowbatch.Batch, opts filament.ApplyOptions) (filament.WriteReceipt, error) {
	if t.db == nil {
		return filament.WriteReceipt{}, t.errorf("write before open")
	}
	tbl := t.tables[b.Resource]
	if tbl == nil {
		return filament.WriteReceipt{}, t.errorf("no schema ensured for resource %q", b.Resource)
	}
	policy := opts.Policy
	switch policy.Capability.Mode {
	case filament.WriteReplace:
		policy.Capability.AcceptsOps = []filament.Operation{filament.OpInsert}
	case filament.WriteAppend, filament.WriteUpsert, filament.WriteMerge:
	default:
		return filament.WriteReceipt{}, t.errorf("write policy %q is not implemented", policy.Capability.Mode)
	}
	if err := policy.ValidateBatch(b.Resource, b); err != nil {
		return filament.WriteReceipt{}, t.errorf("%w", err)
	}
	if err := tbl.check(b.Rows().Schema()); err != nil {
		return filament.WriteReceipt{}, t.errorf("%s seq %d: %w", b.Resource, b.Seq, err)
	}
	var (
		rows int
		crc  uint32
		err  error
	)
	switch policy.Capability.Mode {
	case filament.WriteUpsert:
		rows, crc, err = t.fold(ctx, tbl, b, tbl.foldSQL, policy.Capability.RequiresOrder)
	case filament.WriteMerge:
		rows, crc, err = t.fold(ctx, tbl, b, tbl.foldDeleteSQL, policy.Capability.RequiresOrder)
	default:
		rows, crc, err = t.load(ctx, tbl, b)
	}
	if err != nil {
		return filament.WriteReceipt{}, t.errorf("%s seq %d: %w", b.Resource, b.Seq, err)
	}
	t.written.Add(int64(rows))
	return filament.WriteReceipt{
		URI:        fmt.Sprintf("%s://%s.%s.%s", t.Name(), t.database, t.schema, b.Resource),
		Bytes:      b.Bytes(),
		Rows:       rows,
		WriteCRC:   b.IntegrityCRC(),
		EncodedCRC: &crc,
	}, nil
}

// check verifies the batch's columns are the ones EnsureSchema prepared.
func (tbl *table) check(schema *arrow.Schema) error {
	if schema.NumFields() != len(tbl.names) {
		return fmt.Errorf("batch has %d columns, table has %d", schema.NumFields(), len(tbl.names))
	}
	for i, f := range schema.Fields() {
		if f.Name != tbl.names[i] {
			return fmt.Errorf("batch column %d is %q, table column is %q", i, f.Name, tbl.names[i])
		}
	}
	return nil
}

// load bulk loads the whole batch into the table as one INSERT BULK
// statement in a transaction. The transaction commits only when the server
// counts every row, so a short count leaves nothing behind for a replay of the
// batch to append again. It returns the rows and the CRC-32C of the encoded
// rows sent.
func (t *Sink) load(ctx context.Context, tbl *table, b *arrowbatch.Batch) (int, uint32, error) {
	n := b.NumRows()
	var crc uint32
	err := t.withConn(ctx, func(c *mssql.Conn) error {
		tx, err := c.BeginTx(ctx, driver.TxOptions{})
		if err != nil {
			return fmt.Errorf("begin: %w", err)
		}
		// CheckConstraints keeps the table's CHECK and foreign key constraints
		// enforced and trusted, which a bulk load otherwise skips.
		opts := mssql.BulkOptions{KeepNulls: true, CheckConstraints: true, RowsPerBatch: n, Tablock: t.tableLock}
		landed, sent, err := bulkLoad(ctx, c, tbl.qualified, tbl.liveNames, opts, tbl, b, false)
		crc = sent
		if err == nil && landed != int64(n) {
			err = fmt.Errorf("server reported %d of %d rows loaded; none were committed", landed, n)
		}
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	return n, crc, nil
}

// fold bulk loads the batch into the session's temp table and folds it into
// the destination by key in one transaction. Staging runs concurrently. Only
// the fold into the destination takes the table's turn.
func (t *Sink) fold(ctx context.Context, tbl *table, b *arrowbatch.Batch, foldSQL string, ordered bool) (int, uint32, error) {
	if foldSQL == "" {
		return 0, 0, errors.New("keyed write on a resource without a primary key")
	}
	var crc uint32
	n := b.NumRows()
	repeats := tbl.repeatedKeys(b)
	err := t.withConn(ctx, func(c *mssql.Conn) error {
		// The temp table belongs to this session and needs no transaction. A
		// failure discards the connection and the table with it.
		if err := execOn(ctx, c, tbl.stageDDL); err != nil {
			return fmt.Errorf("temp table: %w", err)
		}
		opts := mssql.BulkOptions{KeepNulls: true, RowsPerBatch: n, Tablock: true}
		landed, sent, err := bulkLoad(ctx, c, stageTable, tbl.stageNames, opts, tbl, b, true)
		crc = sent
		if err != nil {
			return err
		}
		if landed != int64(n) {
			return fmt.Errorf("%d of %d rows staged", landed, n)
		}
		if repeats {
			if err := execOn(ctx, c, tbl.dedupeSQL); err != nil {
				return fmt.Errorf("collapse repeated keys: %w", err)
			}
		}

		tbl.fold.Lock()
		defer tbl.fold.Unlock()
		// The runner hands an ordered write one batch at a time. Should batches
		// of one part ever fold out of sequence, an earlier update could
		// recreate a row a later delete removed, so the stale batch fails.
		if last, ok := tbl.folded[b.Part]; ordered && ok && b.Seq < last {
			return fmt.Errorf("batch seq %d would fold after seq %d of the same part; an ordered write must apply in sequence", b.Seq, last)
		}
		tx, err := c.BeginTx(ctx, driver.TxOptions{})
		if err != nil {
			return fmt.Errorf("begin: %w", err)
		}
		if err := execOn(ctx, c, foldSQL); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("fold: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit: %w", err)
		}
		if ordered {
			tbl.folded[b.Part] = b.Seq
		}
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	return n, crc, nil
}

// withConn runs f on a pooled driver connection. A failed f may leave the
// session mid bulk load or inside a transaction, so its connection is
// discarded rather than returned to the pool.
func (t *Sink) withConn(ctx context.Context, f func(*mssql.Conn) error) error {
	conn, err := t.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer func() { _ = conn.Close() }()
	var ferr error
	err = conn.Raw(func(dc any) error {
		c, ok := dc.(*mssql.Conn)
		if !ok {
			return fmt.Errorf("unexpected driver connection %T", dc)
		}
		if ferr = f(c); ferr != nil {
			return driver.ErrBadConn
		}
		return nil
	})
	if ferr != nil {
		return ferr
	}
	return err
}

// execOn runs a statement batch without parameters on a driver connection.
func execOn(ctx context.Context, c *mssql.Conn, query string) error {
	stmt, err := c.PrepareContext(ctx, query)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	_, err = stmt.(driver.StmtExecContext).ExecContext(ctx, nil)
	return err
}

// bulkLoad streams the batch's rows into target with INSERT BULK and returns
// the row count the server reports and the CRC-32C of the encoded rows as they
// were handed to the connection. staged appends each row's operation and
// position, the temp table's bookkeeping columns.
func bulkLoad(ctx context.Context, c *mssql.Conn, target string, names []string, opts mssql.BulkOptions, tbl *table, b *arrowbatch.Batch, staged bool) (int64, uint32, error) {
	rows := b.Rows()
	cols := rows.Columns()
	fields := rows.Schema().Fields()
	rb := c.CreateRawBulk(ctx, target, names, opts)
	dst, err := rb.Begin()
	if err != nil {
		return 0, 0, fmt.Errorf("bulk load: %w", err)
	}
	if len(dst) != len(names) {
		return 0, 0, fmt.Errorf("bulk load: destination has %d of %d columns", len(dst), len(names))
	}
	enc := make([]encodeFn, len(cols))
	for i, f := range fields {
		enc[i] = encoderFor(f, tbl.fields[i].Logical, dst[i])
	}
	for r := range b.NumRows() {
		for i, col := range cols {
			if col.IsNull(r) {
				rb.Null()
				continue
			}
			if err := enc[i](rb, col, r); err != nil {
				return 0, 0, fmt.Errorf("row %d column %q: %w", r, fields[i].Name, err)
			}
		}
		if staged {
			rb.Int(int64(b.Op(r)))
			rb.Int(int64(r))
		}
		if err := rb.EndRow(); err != nil {
			return 0, 0, fmt.Errorf("bulk load row %d: %w", r, err)
		}
	}
	n, err := rb.Done()
	if err != nil {
		return 0, 0, fmt.Errorf("bulk load: %w", err)
	}
	return n, rb.EncodedCRC(), nil
}
