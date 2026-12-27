package sqlserver

import (
	"bytes"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/rowmodel"
)

func TestOrderKeyIntegers(t *testing.T) {
	values := []string{"-9223372036854775808", "-2", "-1", "0", "1", "255", "9223372036854775807"}
	var last []byte
	for _, v := range values {
		k, err := orderKey([]keyKind{keySigned}, []string{v})
		if err != nil {
			t.Fatal(err)
		}
		if last != nil && bytes.Compare(last, k) >= 0 {
			t.Fatalf("%s does not order after the value before it", v)
		}
		last = k
	}
}

// SQL Server compares a uniqueidentifier's last six bytes first, then the two
// before them, and so on back to the first four.
func TestOrderKeyGUIDs(t *testing.T) {
	ordered := []string{
		"01000000-0000-0000-0000-000000000000",
		"00000001-0000-0000-0000-000000000000",
		"00000000-0100-0000-0000-000000000000",
		"00000000-0001-0000-0000-000000000000",
		"00000000-0000-0100-0000-000000000000",
		"00000000-0000-0001-0000-000000000000",
		"00000000-0000-0000-0001-000000000000",
		"00000000-0000-0000-0100-000000000000",
		"00000000-0000-0000-0000-000000000001",
		"00000000-0000-0000-0000-010000000000",
	}
	keys := make([][]byte, len(ordered))
	for i, v := range ordered {
		var err error
		if keys[i], err = orderKey([]keyKind{keyGUID}, []string{v}); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.IsSortedFunc(keys, bytes.Compare) {
		t.Fatalf("uniqueidentifiers out of SQL Server order: %x", keys)
	}
	if _, err := orderKey([]keyKind{keyGUID}, []string{"not-a-guid"}); err == nil {
		t.Fatal("accepted a malformed uniqueidentifier")
	}
}

func TestKeyKinds(t *testing.T) {
	if kinds := keyKinds([]column{{typeName: "int"}, {typeName: "uniqueidentifier"}}); !slices.Equal(kinds, []keyKind{keySigned, keyGUID}) {
		t.Fatalf("kinds = %v", kinds)
	}
	for _, typ := range []string{"nvarchar", "varbinary", "binary", "datetime2", "decimal"} {
		if kinds := keyKinds([]column{{typeName: "int"}, {typeName: typ}}); kinds != nil {
			t.Fatalf("%s orders in Go: %v", typ, kinds)
		}
	}
}

func TestBaselineOwnership(t *testing.T) {
	table := &baselineTable{ct: &cdcTable{t: cdcTestTable("id")}, name: "a", kinds: []keyKind{keySigned}}
	since := lsn{9: 5}
	c := baselineCursor{baselineProgress: baselineProgress{Next: []string{"10"}, Hi: []string{"20"}, Since: since.String()}}
	if err := table.plan(c); err != nil {
		t.Fatal(err)
	}
	after, at := lsn{9: 6}, lsn{9: 5}

	if fate, _ := table.owns(rowmodel.OpUpdate, []string{"15"}, after, false); fate != changeDropped {
		t.Fatalf("unanchored update kept: %v", fate)
	}
	table.retains = true
	if fate, _ := table.owns(rowmodel.OpDelete, []string{"15"}, after, false); fate != changeKeyOnly {
		t.Fatalf("unanchored delete to a retained destination: %v", fate)
	}
	table.cursor = &c
	cases := []struct {
		key       string
		txn       lsn
		replaying bool
		fate      changeFate
		changed   bool
	}{
		{"5", after, false, changeKept, false},     // landed
		{"10", after, false, changeKept, false},    // the last key landed
		{"15", after, false, changeKept, true},     // the planned window
		{"20", after, false, changeKept, true},     // its last key
		{"21", after, false, changeDropped, false}, // a later window reads it
		{"16", at, true, changeDropped, false},     // before the plan, read again
		{"17", after, true, changeDropped, true},   // after the plan, read again
	}
	for _, tc := range cases {
		fate, err := table.owns(rowmodel.OpUpdate, []string{tc.key}, tc.txn, tc.replaying)
		if err != nil {
			t.Fatal(err)
		}
		k, _ := orderKey(table.kinds, []string{tc.key})
		if fate != tc.fate || table.changed[string(k)] != tc.changed {
			t.Errorf("key %s at %s replaying %v: fate %v changed %v, want %v %v", tc.key, tc.txn, tc.replaying, fate, table.changed[string(k)], tc.fate, tc.changed)
		}
	}
	if _, err := table.owns(rowmodel.OpUpdate, nil, after, false); err == nil {
		t.Fatal("owned a change whose key is in another type")
	}
}

func TestSwitchStatement(t *testing.T) {
	for command, want := range map[string]bool{
		"ALTER TABLE dbo.s SWITCH TO dbo.s_out":                                      true,
		"alter table [dbo].[s] switch partition 2 to dbo.archive":                    true,
		"ALTER TABLE dbo.s\n  SWITCH TO dbo.s_out":                                   true,
		"ALTER TABLE dbo.s ADD switch_flag int NULL":                                 false,
		"CREATE INDEX ix ON dbo.s (switch)":                                          false,
		"ALTER TABLE dbo.s ALTER COLUMN v varchar(40) NOT NULL":                      false,
		"ALTER TABLE dbo.s ADD [switch] int NULL":                                    false,
		"ALTER TABLE dbo.s ADD switch int NULL":                                      false,
		"ALTER TABLE dbo.s SWITCH PARTITION $PARTITION.fn(5) TO dbo.out PARTITION 2": true,
		// The history holds the whole statement, past any length.
		"ALTER TABLE dbo.s /* " + strings.Repeat("x", 500) + " */ SWITCH TO dbo.s_out": true,
	} {
		if got := switchStatement.MatchString(command); got != want {
			t.Errorf("%q: %v, want %v", command, got, want)
		}
	}
}

// A poller polls quickly only while a window waits for a position it has not
// reached.
func TestPollerWait(t *testing.T) {
	p := &changePoller{interval: pollInterval, awaited: new(atomic.Pointer[lsn])}
	p.position[9] = 5
	if got := p.wait(); got != pollInterval {
		t.Fatalf("no window waits: %v, want %v", got, pollInterval)
	}
	at := p.position.next()
	p.awaited.Store(&at)
	if got := p.wait(); got != awaitInterval {
		t.Fatalf("a window waits ahead: %v, want %v", got, awaitInterval)
	}
	p.position = at
	if got := p.wait(); got != pollInterval {
		t.Fatalf("the window's position was reached: %v, want %v", got, pollInterval)
	}
}

// window_mib raises what a window of wide rows holds, past the fewest rows a
// window reads.
func TestHeldRowsFollowWindowMiB(t *testing.T) {
	wide := &baselineTable{rowBytes: 1 << 20}
	if got := (&Source{shardRows: 1000}).heldRows(wide); got != minHeldRows {
		t.Errorf("rows of a MiB in default windows: %d, want %d", got, minHeldRows)
	}
	if got := (&Source{shardRows: 1000, windowMiB: 256}).heldRows(wide); got != 256 {
		t.Errorf("rows of a MiB in 256 MiB windows: %d, want 256", got)
	}
}

func TestValidateWindowMiB(t *testing.T) {
	for mib, ok := range map[int]bool{-1: false, 0: false, 1: true, 256: true} {
		cfg := filament.NewConfig(map[string]any{"connection_method": "url", "dsn": "sqlserver://u:p@localhost/db", "window_mib": mib})
		if err := New().Validate(cfg); (err == nil) != ok {
			t.Errorf("window_mib %d: %v", mib, err)
		}
	}
}
