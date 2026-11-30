package postgres

import (
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

func TestCDCLeapDayBC(t *testing.T) {
	for _, tc := range []struct {
		name    string
		oid     uint32
		logical rowmodel.LogicalType
		text    string
		want    int64
	}{
		{"date", pgtype.DateOID, rowmodel.LogicalDate, "0001-02-29 BC", -719469},
		{"timestamp", pgtype.TimestampOID, rowmodel.LogicalTimestamp, "0001-02-29 12:34:56.123456 BC", time.Date(0, 2, 29, 12, 34, 56, 123456000, time.UTC).UnixMicro()},
		{"timestamptz", pgtype.TimestamptzOID, rowmodel.LogicalTimestampTZ, "0001-02-29 12:34:56.123456+02 BC", time.Date(0, 2, 29, 10, 34, 56, 123456000, time.UTC).UnixMicro()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			field := rowmodel.Field{Name: tc.name, Logical: tc.logical}
			pt, _ := typeFor(tc.oid, field)
			rel := cdcRelation{
				message: &pglogrepl.RelationMessage{
					Namespace: "public", RelationName: "historical_records",
					Columns: []*pglogrepl.RelationMessageColumn{{Name: field.Name, DataType: tc.oid}},
				},
				cols:    []int{0},
				parsers: []func(arrowbatch.RowWriter, []byte) error{pt.fromText},
			}
			tuple := &pglogrepl.TupleData{Columns: []*pglogrepl.TupleDataColumn{
				{DataType: pglogrepl.TupleDataTypeText, Data: []byte(tc.text)},
			}}
			c := &collect{}
			builder := arrowbatch.NewBuilder(arrowbatch.Schema(rowmodel.Schema{Fields: []rowmodel.Field{field}}), nil, arrowbatch.Options{MaxRows: 10}, c)
			if err := rel.appendTuple(builder, tuple, nil, rowmodel.OpInsert); err != nil {
				t.Fatal(err)
			}
			if err := builder.EndRow(rowmodel.Meta{}); err != nil {
				t.Fatal(err)
			}
			if err := builder.Flush(); err != nil {
				t.Fatal(err)
			}
			defer c.chunks[0].Release()
			var got int64
			switch col := c.chunks[0].Rows().Column(0).(type) {
			case *array.Date32:
				got = int64(col.Value(0))
			case *array.Timestamp:
				got = int64(col.Value(0))
			default:
				t.Fatalf("unexpected column type %T", col)
			}
			if got != tc.want {
				t.Fatalf("decoded value = %d, want %d", got, tc.want)
			}
		})
	}
}
