//go:build integration

package cdc_test

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/streamkit"
)

// A text key reads in merged windows, each after the last key landed in the
// key's collation. Changing the collation mid-baseline, while a session runs
// or while none does, moves keys behind the last one landed, so the table is
// copied again under the new order. Keys a0000 on sort after every K key by
// bytes and before them case-insensitively.
func TestSQLServerContinuousMergedKeyCollationChange(t *testing.T) {
	t.Parallel()
	ms := cdcServer(t)
	for _, down := range []bool{false, true} {
		t.Run(fmt.Sprintf("down=%v", down), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
			defer cancel()
			table := fmt.Sprintf("collated_%v", down)
			exec(t, ctx, ms.DB,
				fmt.Sprintf("CREATE TABLE dbo.%s (id varchar(20) COLLATE Latin1_General_BIN2 NOT NULL CONSTRAINT %s_pk PRIMARY KEY, v varchar(200) NOT NULL, rid int IDENTITY NOT NULL CONSTRAINT %s_rid UNIQUE)", table, table, table),
				fmt.Sprintf(`WITH n AS (SELECT TOP (2000) ROW_NUMBER() OVER (ORDER BY (SELECT NULL)) AS n FROM sys.all_columns a CROSS JOIN sys.all_columns b)
INSERT INTO dbo.%s (id, v) SELECT 'K' + RIGHT('0000' + CAST(n AS varchar(10)), 5), 'old' FROM n
UNION ALL SELECT 'a' + RIGHT('0000' + CAST(n AS varchar(10)), 4), 'old' FROM n WHERE n <= 500`, table),
				// Capture holds the index it identifies rows by, so it uses
				// another one, and the key's can be rebuilt.
				fmt.Sprintf("EXEC sys.sp_cdc_enable_table @source_schema = N'dbo', @source_name = N'%s', @role_name = NULL, @index_name = N'%s_rid'", table, table))
			if err := awaitInstance(ctx, ms.DB, table); err != nil {
				t.Fatal(err)
			}
			src := newSource(t, ctx, ms.DSN, map[string]any{"shard_rows": 300})
			opts := streamOpts(table, table)
			out := &collector{}
			defer out.Release()
			session, err := src.OpenStream(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = session.Close(context.Background()) }()
			var generation int
			for cursor := (streamkit.BaselineCursor{}); cursor.Seq < 3; {
				coverage := readEpoch(t, ctx, session, out)
				maps.Copy(opts.CommittedPositions, coverage.Positions)
				if c, ok := baselineCursor(t, coverage.Positions); ok && !c.Planned() {
					cursor, generation = c, c.Generation
				}
				if len(coverage.Activated) > 0 {
					t.Fatal("the baseline finished before the collation changed")
				}
			}
			if down {
				_ = session.Close(ctx)
			}
			exec(t, ctx, ms.DB,
				fmt.Sprintf("ALTER TABLE dbo.%s DROP CONSTRAINT %s_pk", table, table),
				fmt.Sprintf("ALTER TABLE dbo.%s ALTER COLUMN id varchar(20) COLLATE Latin1_General_CI_AS NOT NULL", table),
				fmt.Sprintf("ALTER TABLE dbo.%s ADD CONSTRAINT %s_pk PRIMARY KEY (id)", table, table),
				fmt.Sprintf("UPDATE dbo.%s SET v = 'new' WHERE id IN ('K00001', 'a0001', 'K01999')", table))
			if !down {
				// The window's own check or the statement's stops it,
				// whichever comes first.
				err := readUntilFailure(t, ctx, session, out)
				if err == nil || !strings.Contains(err.Error(), "collation of") && !strings.Contains(err.Error(), "changed the columns") {
					t.Fatalf("read across the collation change = %v", err)
				}
				_ = session.Close(ctx)
			}
			opts.Attempt.Token++
			opts.CommittedPositions = maps.Clone(opts.CommittedPositions)
			session, err = src.OpenStream(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			positions := filament.DomainPositions{}
			readBaseline(t, ctx, session, out, positions)
			maps.Copy(opts.CommittedPositions, positions)
			if c, ok := baselineCursor(t, opts.CommittedPositions); !ok || c.Generation <= generation {
				t.Fatalf("the baseline was not anchored again: generation %d after %d", c.Generation, generation)
			}
			awaitSource(t, ctx, ms.DB, table, session, out)
		})
	}
}
