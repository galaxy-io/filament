//go:build integration

package cdc_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	mysqlsource "github.com/galaxy-io/filament/connectors/mysql/source"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// MySQL omits trailing 0x00 bytes from BINARY(N) values in the binlog while
// the snapshot returns all N bytes. A key ending in 00 must still match its
// snapshot row, so the CDC update and delete carry the same 16-byte key as
// the baseline.
func TestMySQLContinuousBinaryKeysMatchSnapshot(t *testing.T) {
	db := testcontainers.SharedMySQL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	exec := func(statements ...string) {
		t.Helper()
		for _, statement := range statements {
			if _, err := db.DB.ExecContext(ctx, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
	}
	updated := []byte{
		0x01, 0x9a, 0x3c, 0x10, 0x7b, 0x11, 0x72, 0x22,
		0x83, 0x33, 0x94, 0x44, 0xa5, 0x55, 0xb6, 0x00,
	}
	deleted := []byte{
		0x01, 0x9a, 0x3c, 0x10, 0x7b, 0x11, 0x72, 0x22,
		0x83, 0x33, 0x94, 0x44, 0xa5, 0x55, 0xb5, 0x00,
	}
	deletedFF := []byte{
		0x01, 0x9a, 0x3c, 0x10, 0x7b, 0x11, 0x72, 0x22,
		0x83, 0x33, 0x94, 0x44, 0xa5, 0x55, 0xb6, 0xff,
	}
	exec(
		`CREATE TABLE binary_keys (id binary(16) PRIMARY KEY, value varchar(20) NOT NULL)`,
		`INSERT INTO binary_keys VALUES (X'019A3C107B11722283339444A555B600', 'before')`,
		`INSERT INTO binary_keys VALUES (X'019A3C107B11722283339444A555B500', 'before-b5')`,
		`INSERT INTO binary_keys VALUES (X'019A3C107B11722283339444A555B6FF', 'before-ff')`,
	)
	src := mysqlsource.New()
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "page_size": 1})); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(context.Background()) }()
	session, err := src.OpenStream(ctx, filament.StreamOpenOpts{
		Resources:          []string{"binary_keys"},
		Membership:         map[string]filament.ReplicationStreamResourceStatus{"binary_keys": filament.ReplicationStreamResourcePending},
		MembershipRevision: 1,
		Attempt:            filament.AttemptRef{RunID: "run", ExecutionID: "execution", StreamID: "binary-keys", Generation: 1, Token: 1},
		CheckAuthority:     func(context.Context) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close(context.Background()) }()
	out := &collector{}
	defer out.Release()
	read := func() filament.Coverage {
		t.Helper()
		coverage, err := session.Read(ctx, out, filament.Boundary{MaxRecords: 100000, MaxWait: time.Second, MaxAge: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		if len(coverage.Positions) > 0 {
			if err := session.Acknowledge(ctx, coverage); err != nil {
				t.Fatal(err)
			}
		}
		return coverage
	}

	activated := false
	for range 100 {
		coverage := read()
		if len(coverage.Activated) > 0 {
			activated = true
			break
		}
	}
	if !activated {
		t.Fatal("the baseline never finished")
	}
	baseline := map[string]bool{}
	for _, record := range testutil.DataRecords(out.Records) {
		if record.Resource == "binary_keys" && record.LSN == "" {
			baseline[record.ID] = true
		}
	}
	for _, key := range [][]byte{updated, deleted, deletedFF} {
		id := base64.StdEncoding.EncodeToString(key)
		if !baseline[id] {
			t.Fatalf("baseline sent %v, want key %s", baseline, id)
		}
	}

	before := len(out.Records)
	exec(
		`UPDATE binary_keys SET value = 'after' WHERE id = X'019A3C107B11722283339444A555B600'`,
		`DELETE FROM binary_keys WHERE id = X'019A3C107B11722283339444A555B500'`,
		`DELETE FROM binary_keys WHERE id = X'019A3C107B11722283339444A555B6FF'`,
	)
	type event struct {
		op  filament.Operation
		key []byte
	}
	var seen []event
	for range 100 {
		read()
		seen = seen[:0]
		for _, record := range testutil.DataRecords(out.Records[before:]) {
			if record.Resource != "binary_keys" || record.LSN == "" || (record.Op != filament.OpUpdate && record.Op != filament.OpDelete) {
				continue
			}
			key, err := base64.StdEncoding.DecodeString(record.ID)
			if err != nil {
				t.Fatalf("record key %q: %v", record.ID, err)
			}
			seen = append(seen, event{record.Op, key})
		}
		if len(seen) == 3 {
			break
		}
	}
	for _, want := range []struct {
		op  filament.Operation
		key []byte
	}{
		{filament.OpUpdate, updated},
		{filament.OpDelete, deleted},
		{filament.OpDelete, deletedFF},
	} {
		matched := false
		for _, got := range seen {
			if got.op == want.op && bytes.Equal(got.key, want.key) {
				matched = true
				break
			}
		}
		if !matched {
			t.Errorf("no %v with key %x (snapshot length %d); got %x", want.op, want.key, len(want.key), seen)
		}
	}
}
