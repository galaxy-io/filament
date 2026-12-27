// Package sqlfoldtest supplies partial CDC inputs for warehouse connector tests.
package sqlfoldtest

import (
	"testing"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

type capture struct{ batch *arrowbatch.Batch }

func (c *capture) Chunk(b *arrowbatch.Batch) error { c.batch = b; return nil }
func (*capture) Drained(rowmodel.Meta, int) error  { return nil }

// Patch emits a two-column update with an inherited second field.
func Patch(t testing.TB, model rowmodel.Schema) *arrowbatch.Batch {
	t.Helper()
	var c capture
	b := arrowbatch.NewBuilder(arrowbatch.Schema(model), nil, arrowbatch.Options{MaxRows: 1}, &c)
	defer func() {
		if err := b.Close(); err != nil {
			t.Error(err)
		}
	}()
	b.Int64(1)
	b.Null()
	if err := b.EndRow(rowmodel.Meta{Op: rowmodel.OpUpdate, Unchanged: []int{1}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.batch.Release)
	return c.batch
}
