package dbprofile

import (
	"testing"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

func TestColumnBounds(t *testing.T) {
	var d conform.Destination
	Column{Name: "id", Type: "custom", Key: true}.Add(&d)
	Column{Name: "amount", Type: "DECIMAL(10,2)", Precision: 10, Scale: 2, Nullable: true}.Add(&d)
	Column{Name: "name", Type: "nvarchar", UTF16: 10, Bytes: 20}.Add(&d)
	Column{Name: "ts", Type: "datetime2", Scale: 3}.Add(&d)
	if len(d.PrimaryKey) != 1 || d.PrimaryKey[0] != "id" || d.Fields[0].Nullable {
		t.Fatalf("missing protections for unknown type: %+v", d)
	}
	if f := d.Fields[1]; f.Logical != rowmodel.LogicalDecimal || f.Precision != 10 || f.Scale != 2 || !f.Nullable {
		t.Fatalf("decimal metadata: %+v", f)
	}
	if c := d.Extra["name"][0].(conform.Text); c.MaxUTF16 != 10 || c.MaxBytes != 20 {
		t.Fatalf("text limits: %+v", c)
	}
	if d.Fields[3].Resolution != 1000 {
		t.Fatalf("timestamp resolution: %d", d.Fields[3].Resolution)
	}
}
