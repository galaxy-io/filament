package iceberg

import (
	"encoding/json"
	"errors"

	iceberg "github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"

	"github.com/galaxy-io/filament/rowmodel"
)

// A resource may have committed while the shared source checkpoint did
// not. Keep a table-local watermark in the same transaction as the rows.
// It never authorizes a source acknowledgement.
const mutationProperty = "filament.merge.position"

type mutationReplay struct {
	seen          bool
	previous      string
	durable, next rowmodel.MutationPosition
}

// observe compares every batch with the durable position, never with the
// staged one. A transaction may span multiple batches and is never split
// across epochs. A new baseline gets a fresh ID even on an idle source.
func (r *mutationReplay) observe(tbl *table.Table, pos rowmodel.MutationPosition) (bool, error) {
	if !r.seen {
		r.seen = true
		r.next = pos
		if pos.Baseline != "" {
			r.previous = tbl.Properties()[mutationProperty]
			if r.previous != "" {
				if err := json.Unmarshal([]byte(r.previous), &r.durable); err != nil || r.durable.Baseline == "" || r.durable.Commit == 0 {
					return false, errors.New("iceberg sink: invalid committed mutation position")
				}
			}
		}
	}
	if r.next.Baseline != pos.Baseline || pos.Commit < r.next.Commit || (pos.Commit == 0) != (pos.Baseline == "") {
		return false, errors.New("iceberg sink: inconsistent mutation positions")
	}
	r.next = pos
	return pos.Baseline != "" && pos.Baseline == r.durable.Baseline && pos.Commit <= r.durable.Commit, nil
}

func (r *mutationReplay) validate(tbl *table.Table) error {
	if r.next.Baseline != "" && tbl.Properties()[mutationProperty] != r.previous {
		return errors.New("iceberg sink: mutation position changed during staging")
	}
	return nil
}

// The catalog must not rebase a read-modify-write over a different snapshot.
func (m *mutation) pin(txn *table.Transaction) error {
	pos := m.rb.replay.next
	if pos.Baseline == "" && m.inherited.file == nil {
		return nil
	}
	if err := txn.AssertRefSnapshotID(""); err != nil {
		return err
	}
	if pos.Baseline == "" {
		return nil
	}
	data, err := json.Marshal(pos)
	if err != nil {
		return err
	}
	return txn.SetProperties(iceberg.Properties{mutationProperty: string(data)})
}
