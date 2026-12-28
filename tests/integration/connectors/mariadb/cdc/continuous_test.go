//go:build integration

package cdc_test

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/galaxy-io/filament"
	mysqlsource "github.com/galaxy-io/filament/connectors/mysql/source"
	"github.com/galaxy-io/filament/tests/integration/cdcsuite"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

type collector struct {
	testutil.CollectSink
	controls []filament.Control
}

func (c *collector) Control(_ context.Context, control filament.Control) error {
	c.controls = append(c.controls, control)
	return nil
}

// stream is one continuous stream without a baseline, kept across sessions.
type stream struct {
	t       *testing.T
	ctx     context.Context
	db      *testcontainers.MariaDB
	src     *mysqlsource.Source
	opts    filament.StreamOpenOpts
	out     *collector
	session filament.StreamSession
}

func newStream(t *testing.T, db *testcontainers.MariaDB, tables ...string) *stream {
	t.Helper()
	return newStreamWithSnapshot(t, db, "none", tables...)
}

func newStreamWithSnapshot(t *testing.T, db *testcontainers.MariaDB, snapshotMode string, tables ...string) *stream {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	src := mysqlsource.NewMariaDB()
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "snapshot_mode": snapshotMode, "server_id": int(serverIDs.Add(1))})); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Teardown(context.Background()) })
	return &stream{t: t, ctx: ctx, db: db, src: src, opts: filament.StreamOpenOpts{
		Resources:      tables,
		Attempt:        filament.AttemptRef{RunID: "run", ExecutionID: "execution", StreamID: tables[0], Generation: 1, Token: 1},
		CheckAuthority: func(context.Context) error { return nil },
	}}
}

// exec runs statements in one session of an account that may do anything.
func (s *stream) exec(statements ...string) {
	s.t.Helper()
	conn, err := s.db.RootDB.Conn(s.ctx)
	if err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	for _, statement := range append([]string{"USE test"}, statements...) {
		if _, err := conn.ExecContext(s.ctx, statement); err != nil {
			s.t.Fatalf("%s: %v", statement, err)
		}
	}
}

func (s *stream) tryOpen() error {
	s.t.Helper()
	s.close()
	s.out = &collector{}
	s.t.Cleanup(s.out.Release)
	session, err := s.src.OpenStream(s.ctx, s.opts)
	if err != nil {
		return err
	}
	s.session = session
	s.t.Cleanup(func() { _ = session.Close(context.Background()) })
	return nil
}

func (s *stream) open() {
	s.t.Helper()
	if err := s.tryOpen(); err != nil {
		s.t.Fatal(err)
	}
}

func (s *stream) close() {
	if s.session != nil {
		_ = s.session.Close(s.ctx)
		s.session = nil
	}
}

// read reads until want more rows arrived and were covered, and returns them
// with the last boundary, which it leaves unacknowledged.
func (s *stream) read(want int) ([]string, filament.Coverage) {
	s.t.Helper()
	before := len(testutil.DataRecords(s.out.Records))
	var covered filament.Coverage
	var got []string
	for range 40 {
		// A session reads on once its last boundary is acknowledged.
		if len(covered.Positions) > 0 {
			if err := s.session.Acknowledge(s.ctx, covered); err != nil {
				s.t.Fatal(err)
			}
			covered = filament.Coverage{}
		}
		coverage, err := s.session.Read(s.ctx, s.out, filament.Boundary{MaxRecords: 1, MaxWait: 500 * time.Millisecond})
		if err != nil {
			s.t.Fatal(err)
		}
		if len(coverage.Positions) > 0 {
			covered = coverage
		}
		got = got[:0]
		for _, r := range testutil.DataRecords(s.out.Records)[before:] {
			got = append(got, r.Resource+" "+r.ID)
		}
		if len(got) >= want && len(covered.Positions) > 0 {
			break
		}
	}
	if len(got) != want {
		s.t.Fatalf("rows = %v, want %d", got, want)
	}
	return got, covered
}

func (s *stream) acknowledge(covered filament.Coverage) {
	s.t.Helper()
	if err := s.session.Acknowledge(s.ctx, covered); err != nil {
		s.t.Fatal(err)
	}
	s.opts.CommittedPositions = covered.Positions
}

// failure reads until the session fails.
func (s *stream) failure(want string) {
	s.t.Helper()
	for range 20 {
		covered, err := s.session.Read(s.ctx, s.out, filament.Boundary{MaxRecords: 1000, MaxWait: 500 * time.Millisecond})
		if err == nil && len(covered.Positions) > 0 {
			err = s.session.Acknowledge(s.ctx, covered)
		}
		if err != nil {
			if !strings.Contains(err.Error(), want) {
				s.t.Fatalf("error = %v, want %q", err, want)
			}
			return
		}
	}
	s.t.Fatalf("the stream did not fail, want %q", want)
}

func position(t *testing.T, covered filament.Coverage) string {
	t.Helper()
	for _, p := range covered.Positions {
		if p.Codec != mysqlsource.MariaDBPositionCodec {
			t.Fatalf("position codec = %s", p.Codec)
		}
		return string(p.Value)
	}
	t.Fatal("nothing covered")
	return ""
}

// A stream reads committed transactions whole, replays what was not certified,
// and ends once a table changes under it.
func TestMariaDBContinuousTransactionsAndResume(t *testing.T) {
	forEachVersion(t, func(t *testing.T, db *testcontainers.MariaDB) {
		s := newStream(t, db, "resumed")
		s.exec("CREATE TABLE resumed (id bigint PRIMARY KEY, name text NOT NULL)", "INSERT INTO resumed VALUES (1, 'before')")
		s.open()
		// Two rows exceed the one-record target and stay in one boundary.
		s.exec("INSERT INTO resumed VALUES (2, 'first'), (3, 'first')")
		_, first := s.read(2)
		if len(s.out.controls) < 2 || s.out.controls[0].Kind != filament.TxnBegin || s.out.controls[1].Kind != filament.TxnEnd {
			t.Fatalf("transaction controls = %#v", s.out.controls)
		}
		s.acknowledge(first)
		s.exec("UPDATE resumed SET name = 'second' WHERE id = 2")
		_, second := s.read(1)
		// Leave this boundary uncertified, as if its destination commit failed.
		s.open()
		_, replay := s.read(1)
		if a, b := position(t, replay), position(t, second); a != b {
			t.Fatalf("replay position %s, want %s", a, b)
		}
		s.acknowledge(replay)
		if coverage, err := s.session.Read(s.ctx, s.out, filament.Boundary{MaxRecords: 1, MaxWait: time.Second}); err != nil || len(coverage.Positions) != 0 {
			t.Fatalf("idle read = %v, %v", coverage.Positions, err)
		}
		s.exec("ALTER TABLE resumed ADD COLUMN note text NULL")
		s.failure("changed during the session")
		s.open()
		s.exec("INSERT INTO resumed VALUES (4, 'fourth', 'n')")
		s.read(1)
	})
}

// Every replication domain keeps a position of its own.
func TestMariaDBContinuousSeveralDomains(t *testing.T) {
	forEachVersion(t, func(t *testing.T, db *testcontainers.MariaDB) {
		s := newStream(t, db, "domains")
		s.exec("CREATE TABLE domains (id int PRIMARY KEY)")
		s.open()
		s.exec("INSERT INTO domains VALUES (1)", "SET SESSION gtid_domain_id = 7", "INSERT INTO domains VALUES (2)", "SET SESSION gtid_domain_id = 0", "INSERT INTO domains VALUES (3)")
		_, covered := s.read(3)
		s.acknowledge(covered)
		if at := position(t, covered); !strings.Contains(at, "7-1-") || !strings.Contains(at, "0-1-") {
			t.Fatalf("position = %s, want both domains", at)
		}
		s.close()
		s.exec("SET SESSION gtid_domain_id = 7", "INSERT INTO domains VALUES (4)", "SET SESSION gtid_domain_id = 0", "INSERT INTO domains VALUES (5)")
		s.open()
		got, _ := s.read(2)
		if want := []string{"domains 4", "domains 5"}; !slices.Equal(got, want) {
			t.Fatalf("rows = %v, want %v", got, want)
		}
	})
}

// Statements that move no rows are read past, and the changes of a compressed
// binlog are read like any other.
func TestMariaDBContinuousReadsPast(t *testing.T) {
	forEachVersion(t, func(t *testing.T, db *testcontainers.MariaDB) {
		s := newStream(t, db, "kept")
		// A table the stream does not read must not stop it, whatever its
		// format.
		s.exec("SET GLOBAL mysql56_temporal_format = OFF", "CREATE TABLE ancient (id int PRIMARY KEY, d datetime(6), t time(3), s timestamp(2))", "SET GLOBAL mysql56_temporal_format = ON")
		s.exec("CREATE TABLE kept (id int PRIMARY KEY, body text)", "CREATE TABLE aside (id int PRIMARY KEY) ENGINE=MyISAM")
		t.Cleanup(func() { _, _ = db.RootDB.ExecContext(context.Background(), "SET GLOBAL log_bin_compress = OFF") })
		s.open()
		s.exec(
			"INSERT INTO ancient VALUES (1, '2026-01-02 03:04:05.123456', '01:02:03.456', '2026-01-02 03:04:05.12')",
			"CREATE TABLE copied AS SELECT * FROM kept",
			"CREATE OR REPLACE TABLE copied (id int)",
			"GRANT SELECT ON test.kept TO 'test'@'%'",
			"INSERT INTO aside VALUES (1)",
			"TRUNCATE TABLE aside",
			"XA START 'aside'", "INSERT INTO copied VALUES (1)", "XA END 'aside'", "XA PREPARE 'aside'", "XA COMMIT 'aside'",
			"BEGIN", "INSERT INTO kept VALUES (1, 'x')", "SAVEPOINT a", "INSERT INTO kept VALUES (2, 'x')", "ROLLBACK TO a", "COMMIT",
			"SET GLOBAL log_bin_compress = ON",
		)
		s.exec("INSERT INTO kept VALUES (3, REPEAT('compressible ', 100))")
		got, _ := s.read(2)
		if want := []string{"kept 1", "kept 3"}; !slices.Equal(got, want) {
			t.Fatalf("rows = %v, want %v", got, want)
		}
	})
}

// A stream fails rather than skip or alter a change it cannot read.
func TestMariaDBContinuousRefusesUnreadableChanges(t *testing.T) {
	mysqldriver.RegisterReaderHandler("stream_rows", func() io.Reader { return strings.NewReader("8\n") })
	t.Cleanup(func() { mysqldriver.DeregisterReaderHandler("stream_rows") })
	forEachVersion(t, func(t *testing.T, db *testcontainers.MariaDB) {
		for _, tc := range []struct {
			table   string
			changes []string
			want    string
		}{
			{"truncated", []string{"TRUNCATE TABLE truncated"}, "was truncated"},
			{"dropped", []string{"DROP TABLE dropped"}, "was dropped"},
			{"replaced", []string{"CREATE OR REPLACE TABLE replaced (id int PRIMARY KEY)"}, "CREATE OR REPLACE TABLE"},
			{"ignored", []string{"INSERT INTO ignored VALUES (2, 7), (3, 7)", "ALTER IGNORE TABLE ignored ADD UNIQUE KEY (note)"}, "ALTER IGNORE TABLE"},
			{"prepared", []string{"XA START 'p'", "INSERT INTO prepared (id) VALUES (7)", "XA END 'p'", "XA PREPARE 'p'", "XA COMMIT 'p'"}, "XA transaction"},
			{"partial", []string{"SET SESSION binlog_row_image = 'MINIMAL'", "DELETE FROM partial"}, "leaves out some of its columns"},
			{"stated", []string{"SET SESSION binlog_format = 'STATEMENT'", "INSERT INTO stated (id) VALUES (8)"}, "statement-based change"},
			{"loaded", []string{"SET SESSION binlog_format = 'STATEMENT'", "LOAD DATA LOCAL INFILE 'Reader::stream_rows' INTO TABLE loaded (id)"}, "statement-based change"},
			{"called", []string{"CREATE FUNCTION add_called() RETURNS int DETERMINISTIC MODIFIES SQL DATA BEGIN INSERT INTO called (id) VALUES (9); RETURN 1; END", "SET SESSION binlog_format = 'STATEMENT'", "SELECT add_called()"}, "statement-based change"},
			{"commented", []string{"ALTER TABLE commented /*M!100000 ORDER BY id */", "/*M!100000 TRUNCATE TABLE commented */"}, "was truncated"},
		} {
			s := newStream(t, db, tc.table)
			// A second column, so that a minimal row image leaves one out.
			s.exec("CREATE TABLE "+tc.table+" (id int PRIMARY KEY, note int)", "INSERT INTO "+tc.table+" (id) VALUES (1)")
			s.open()
			s.exec(tc.changes...)
			s.failure(tc.want)
			s.close()
		}
	})
}

// A window's snapshot matches its binlog position for InnoDB rows only, so a
// table on another engine is not copied.
func TestMariaDBContinuousRefusesToCopyAnotherEngine(t *testing.T) {
	forEachVersion(t, func(t *testing.T, db *testcontainers.MariaDB) {
		s := newStreamWithSnapshot(t, db, "initial", "copied")
		s.exec("CREATE TABLE copied (id int PRIMARY KEY) ENGINE=MyISAM")
		if err := s.tryOpen(); err == nil || !strings.Contains(err.Error(), "needs InnoDB") {
			t.Fatalf("open = %v, want a refusal of the engine", err)
		}
	})
}

// A window can try to read an altered table before the log reaches the ALTER.
// The ALTER must also stop the log when a different table is being copied.
func TestMariaDBContinuousRefusesEngineChangeDuringBaseline(t *testing.T) {
	forEachVersion(t, func(t *testing.T, db *testcontainers.MariaDB) {
		for _, tc := range []struct {
			name, altered string
			tables        []string
		}{
			{name: "window", altered: "window_copy", tables: []string{"window_copy"}},
			{name: "binlog", altered: "pending_copy", tables: []string{"first_copy", "pending_copy"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s := newStreamWithSnapshot(t, db, "initial", tc.tables...)
				for _, table := range tc.tables {
					s.exec("CREATE TABLE "+table+" (id int PRIMARY KEY) ENGINE=InnoDB", "INSERT INTO "+table+" VALUES (1)")
				}
				s.open()
				covered, err := s.session.Read(s.ctx, s.out, filament.Boundary{MaxRecords: 1, MaxWait: time.Second})
				if err != nil {
					t.Fatal(err)
				}
				s.acknowledge(covered)
				s.exec("ALTER TABLE " + tc.altered + " ENGINE=MyISAM")
				s.failure(fmt.Sprintf("%q uses the MyISAM engine", tc.altered))
				if records := testutil.DataRecords(s.out.Records); len(records) != 0 {
					t.Fatalf("baseline emitted %d rows after the engine change", len(records))
				}
			})
		}
	})
}

// The binlog keeps what a transaction rolled back once it also wrote a table
// that cannot roll back. Only what committed is delivered.
func TestMariaDBContinuousSkipsRolledBackChanges(t *testing.T) {
	forEachVersion(t, func(t *testing.T, db *testcontainers.MariaDB) {
		s := newStream(t, db, "undone")
		s.exec("CREATE TABLE undone (id int PRIMARY KEY, body longtext)", "CREATE TABLE loose (id int) ENGINE=MyISAM")
		s.open()
		defer s.close()
		s.exec(
			"BEGIN", "SAVEPOINT a", "INSERT INTO undone (id) VALUES (1)", "INSERT INTO loose VALUES (1)", "ROLLBACK TO a", "ROLLBACK",
			"BEGIN", "INSERT INTO undone (id) VALUES (4)", "SAVEPOINT a", "INSERT INTO undone (id) VALUES (5)", "INSERT INTO loose VALUES (2)", "ROLLBACK TO a", "INSERT INTO undone (id) VALUES (6)", "COMMIT",
			// Larger than what is held in memory, on both sides of the savepoint.
			"BEGIN", "INSERT INTO undone SELECT seq, REPEAT('k', 1000000) FROM seq_101_to_120", "SAVEPOINT a",
			"INSERT INTO undone SELECT seq, REPEAT('g', 1000000) FROM seq_201_to_220", "INSERT INTO loose VALUES (3)", "ROLLBACK TO a", "COMMIT",
		)
		want := []string{"undone 4", "undone 6"}
		for id := 101; id <= 120; id++ {
			want = append(want, fmt.Sprintf("undone %d", id))
		}
		if got, _ := s.read(len(want)); !slices.Equal(got, want) {
			t.Fatalf("rows = %v, want %v", got, want)
		}
	})
}

// MyISAM changes survive rollback, including updates from a statement that
// also changes InnoDB rows. MariaDB logs those changes in their own group.
func TestMariaDBContinuousKeepsNonTransactionalChangesAcrossRollback(t *testing.T) {
	forEachVersion(t, func(t *testing.T, db *testcontainers.MariaDB) {
		s := newStream(t, db, "steady", "stays")
		s.exec("CREATE TABLE steady (id int PRIMARY KEY, val int) ENGINE=InnoDB",
			"CREATE TABLE stays (id int PRIMARY KEY, val int) ENGINE=MyISAM",
			"INSERT INTO steady VALUES (1, 0), (2, 0)", "INSERT INTO stays VALUES (1, 0), (2, 0)")
		s.open()
		s.exec(
			"BEGIN", "INSERT INTO steady VALUES (3, 3)", "INSERT INTO stays VALUES (3, 3)", "ROLLBACK",
			"BEGIN", "UPDATE steady JOIN stays USING (id) SET steady.val=11, stays.val=11 WHERE steady.id=1", "ROLLBACK",
			"BEGIN", "UPDATE steady SET val=14 WHERE id=1", "SAVEPOINT a",
			"UPDATE steady JOIN stays USING (id) SET steady.val=22, stays.val=22 WHERE steady.id=2", "ROLLBACK TO a", "COMMIT",
		)
		got, coverage := s.read(4)
		if want := []string{"stays 3", "stays 1", "stays 2", "steady 1"}; !slices.Equal(got, want) {
			t.Fatalf("rows = %v, want %v", got, want)
		}
		s.acknowledge(coverage)
		s.open()
		s.exec("INSERT INTO steady VALUES (4, 4)")
		if got, _ := s.read(1); !slices.Equal(got, []string{"steady 4"}) {
			t.Fatalf("rows after reopen = %v, want [steady 4]", got)
		}
	})
}

// A merge sink that takes partial updates changes nothing for MariaDB. The
// documented grants stay enough through the copy and a restart, and a change
// without all its columns is still refused.
func TestMariaDBContinuousIntoAPartialUpdateSink(t *testing.T) {
	forEachVersion(t, func(t *testing.T, db *testcontainers.MariaDB) {
		reader := *db
		reader.DSN = fmt.Sprintf("stream_reader:secret@tcp(%s:%s)/test", db.Host, db.Port)
		s := newStreamWithSnapshot(t, db, "none", "inherited")
		s.exec(
			"CREATE OR REPLACE USER 'stream_reader'@'%' IDENTIFIED BY 'secret'",
			"GRANT SELECT, LOCK TABLES ON test.* TO 'stream_reader'@'%'",
			"GRANT REPLICATION SLAVE ON *.* TO 'stream_reader'@'%'",
			"CREATE TABLE inherited (id int PRIMARY KEY, val int, note text)", "INSERT INTO inherited VALUES (1, 0, 'kept')")
		s = newStreamWithSnapshot(t, &reader, "initial", "inherited")
		s.opts.PartialUpdates = map[string]bool{"inherited": true}
		s.opts.Retains = map[string]bool{"inherited": true}
		s.opts.CommittedPositions = filament.DomainPositions{}
		certify := func(want string) {
			t.Helper()
			before := len(testutil.DataRecords(s.out.Records))
			for range 40 {
				covered, err := s.session.Read(s.ctx, s.out, filament.Boundary{MaxRecords: 1, MaxWait: 500 * time.Millisecond})
				if err != nil {
					t.Fatal(err)
				}
				if len(covered.Positions) == 0 {
					continue
				}
				if err := s.session.Acknowledge(s.ctx, covered); err != nil {
					t.Fatal(err)
				}
				maps.Copy(s.opts.CommittedPositions, covered.Positions)
				if got := testutil.DataRecords(s.out.Records)[before:]; len(got) > 0 {
					if len(got) != 1 || got[0].ID != want {
						t.Fatalf("rows = %v, want inherited %s", got, want)
					}
					return
				}
			}
			t.Fatalf("inherited %s never arrived", want)
		}

		s.open()
		certify("1")
		s.exec("INSERT INTO inherited VALUES (2, 0, 'streamed')")
		certify("2")
		s.open()
		s.exec("INSERT INTO inherited VALUES (3, 0, 'restarted')")
		certify("3")
		s.exec("SET SESSION binlog_row_image = 'MINIMAL'", "UPDATE inherited SET val = 1 WHERE id = 1")
		s.failure("leaves out some of its columns")
	})
}

// A stream refuses a position whose changes the server can no longer send.
func TestMariaDBContinuousRefusesALostPosition(t *testing.T) {
	forEachVersion(t, func(t *testing.T, db *testcontainers.MariaDB) {
		s := newStream(t, db, "lost")
		s.exec("CREATE TABLE lost (id int PRIMARY KEY)")
		s.open()
		s.exec("INSERT INTO lost VALUES (1)")
		_, covered := s.read(1)
		s.acknowledge(covered)
		s.close()

		s.exec("INSERT INTO lost VALUES (2)", "FLUSH BINARY LOGS", "INSERT INTO lost VALUES (3)")
		s.exec("PURGE BINARY LOGS TO '" + lastLog(t, db.RootDB) + "'")
		if err := s.tryOpen(); err != nil {
			t.Fatal(err)
		}
		s.failure("Could not find GTID state")
	})
}

// A position taken before the server logged anything is empty. It covers
// nothing, so it must not resume once changes after it are purged.
func TestMariaDBContinuousRefusesALostEmptyPosition(t *testing.T) {
	forEachVersion(t, func(t *testing.T, db *testcontainers.MariaDB) {
		s := newStream(t, db, "lostempty")
		s.exec("CREATE TABLE lostempty (id int PRIMARY KEY)", "RESET MASTER")
		s.open()
		_, covered := s.read(0)
		if got := position(t, covered); got != "" {
			t.Fatalf("position = %q, want it empty", got)
		}
		s.acknowledge(covered)
		s.close()

		s.exec("INSERT INTO lostempty VALUES (1)", "FLUSH BINARY LOGS", "INSERT INTO lostempty VALUES (2)")
		s.exec("PURGE BINARY LOGS TO '" + lastLog(t, db.RootDB) + "'")
		if err := s.tryOpen(); err != nil {
			t.Fatal(err)
		}
		s.failure("Could not find GTID state")
	})
}

// A GTID sequence that goes back would read as nothing new, so it ends a
// stream and keeps the next one from opening.
func TestMariaDBContinuousRefusesASequenceThatGoesBack(t *testing.T) {
	forEachVersion(t, func(t *testing.T, db *testcontainers.MariaDB) {
		s := newStream(t, db, "back")
		s.exec("CREATE TABLE back (id int PRIMARY KEY)")
		s.open()
		s.exec("INSERT INTO back VALUES (1)", "INSERT INTO back VALUES (2)")
		_, covered := s.read(2)
		s.acknowledge(covered)

		s.exec("SET SESSION gtid_seq_no = 1", "INSERT INTO back VALUES (3)")
		s.failure("sequence went back")
		if err := s.tryOpen(); err == nil || !strings.Contains(err.Error(), "does not cover the checkpoint") {
			t.Fatalf("open after the sequence went back = %v", err)
		}
	})
}

// lastLog flushes the binlog and returns the file that follows.
func lastLog(t *testing.T, db *sql.DB) string {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), "FLUSH BINARY LOGS"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.QueryContext(t.Context(), "SHOW BINARY LOGS")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var file string
	var size int64
	for rows.Next() {
		if err := rows.Scan(&file, &size); err != nil {
			t.Fatal(err)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return file
}

// Without column names in the binlog a resumed stream could not tell a change
// logged before a column change from one after it.
func TestMariaDBContinuousRequiresRowMetadata(t *testing.T) {
	forEachVersion(t, func(t *testing.T, db *testcontainers.MariaDB) {
		s := newStream(t, db, "unnamed")
		s.exec("CREATE TABLE unnamed (id int PRIMARY KEY)", "SET GLOBAL binlog_row_metadata = NO_LOG")
		t.Cleanup(func() {
			_, _ = db.RootDB.ExecContext(context.Background(), "SET GLOBAL binlog_row_metadata = FULL")
		})
		if err := s.tryOpen(); err == nil || !strings.Contains(err.Error(), "binlog_row_metadata is NO_LOG") {
			t.Fatalf("open = %v", err)
		}
	})
}

// A MariaDB binary collation orders a key by its bytes, so a window lands new
// keys and need not merge.
func TestMariaDBContinuousBinaryTextKeyWindows(t *testing.T) {
	forEachVersion(t, func(t *testing.T, db *testcontainers.MariaDB) {
		initial := mariadbAdapter{db: db, key: "varchar(20) COLLATE utf8mb4_nopad_bin", idOf: "LPAD(%s, 12, '0')", pageSize: 2}
		resumed := initial
		resumed.pageSize = 1
		cdcsuite.RunWindowResize(t, initial, resumed, 200)
	})
}
