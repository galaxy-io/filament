package mysql

import (
	"slices"
	"testing"

	"github.com/go-mysql-org/go-mysql/replication"

	"github.com/galaxy-io/filament"
)

func TestImageAdmission(t *testing.T) {
	s := Source{snapshotMode: filament.SnapshotInitial}
	opts := filament.StreamOpenOpts{PartialUpdates: map[string]bool{"events": true}}
	if !s.partialAllowed(opts, "events") || s.partialAllowed(opts, "other") {
		t.Fatal("wrong per-resource negotiation")
	}
	opts.Appends = map[string]bool{"events": true}
	if s.partialAllowed(opts, "events") {
		t.Fatal("admitted an append")
	}
	opts.Appends = nil
	s.snapshotMode = filament.SnapshotNone
	if s.partialAllowed(opts, "events") {
		t.Fatal("admitted a stream without an initial copy")
	}
}

func TestPrepareImages(t *testing.T) {
	dec := &rowDecoder{pks: []pkColumn{{name: "tenant"}, {name: "id"}}}
	images := func() *replication.RowsEvent {
		return &replication.RowsEvent{
			Table:          &replication.TableMapEvent{ColumnName: [][]byte{[]byte("tenant"), []byte("note"), []byte("id"), []byte("body"), []byte("code")}, ColumnType: make([]byte, 5)},
			Rows:           [][]any{{1, "old", 2, nil, "prior"}, {nil, nil, nil, nil, nil}},
			SkippedColumns: [][]int{{3}, {0, 2, 3, 4}},
		}
	}
	const update = replication.UPDATE_ROWS_EVENTv2
	e := images()
	if err := prepareImages(dec, update, e); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(e.Rows[1], []any{1, nil, 2, nil, "prior"}) || !slices.Equal(e.SkippedColumns[1], []int{3}) {
		t.Fatalf("after %v inherited %v", e.Rows[1], e.SkippedColumns[1])
	}
	for _, tc := range []struct {
		name   string
		mutate func(*replication.RowsEvent)
	}{
		{"odd pair", func(e *replication.RowsEvent) { e.Rows = e.Rows[:1]; e.SkippedColumns = e.SkippedColumns[:1] }},
		{"invalid offset", func(e *replication.RowsEvent) { e.SkippedColumns[1] = []int{5} }},
		{"missing key", func(e *replication.RowsEvent) { e.Rows[0][2] = nil; e.SkippedColumns[0] = []int{2, 3} }},
		{"key move", func(e *replication.RowsEvent) { e.Rows[1][2] = 7; e.SkippedColumns[1] = []int{0, 3, 4} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := images()
			tc.mutate(e)
			if err := prepareImages(dec, update, e); err == nil {
				t.Fatal("accepted incomplete update")
			}
		})
	}
	if err := prepareImages(dec, replication.WRITE_ROWS_EVENTv2, images()); err == nil {
		t.Fatal("incomplete insert")
	}
}
