package firestore

import (
	"math"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/genproto/googleapis/type/latlng"

	"github.com/galaxy-io/filament/rowmodel"
)

func TestDocumentJSON(t *testing.T) {
	ts := time.Date(2026, 11, 30, 12, 0, 0, 123456789, time.FixedZone("IST", 5*3600+1800))
	fields := map[string]any{
		"name":     "Ada",
		"age":      int64(36),
		"score":    9.5,
		"active":   true,
		"missing":  nil,
		"joined":   ts,
		"avatar":   []byte{0xde, 0xad, 0xbe, 0xef},
		"location": &latlng.LatLng{Latitude: 51.5, Longitude: -0.12},
		"manager":  &firestore.DocumentRef{ID: "u2", Path: "projects/p/databases/(default)/documents/users/u2"},
		"embedding": firestore.Vector64{
			0.5, 1,
		},
		"weird": []any{math.NaN(), math.Inf(1), math.Inf(-1)},
		"address": map[string]any{
			"city":    "London",
			"updated": ts,
		},
	}
	got, err := documentJSON(fields)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"active":true,"address":{"city":"London","updated":"2026-11-30T06:30:00.123456789Z"},"age":36,"avatar":"3q2+7w==","embedding":[0.5,1],"joined":"2026-11-30T06:30:00.123456789Z","location":{"latitude":51.5,"longitude":-0.12},"manager":"users/u2","missing":null,"name":"Ada","score":9.5,"weird":["NaN","Infinity","-Infinity"]}`
	if string(got) != want {
		t.Fatalf("documentJSON\n got: %s\nwant: %s", got, want)
	}
}

func TestDocumentJSONEmptyAndNil(t *testing.T) {
	if got, err := documentJSON(map[string]any{}); err != nil || string(got) != "{}" {
		t.Fatalf("empty document = %q, %v; want {}", got, err)
	}
	if got, err := documentJSON(nil); err != nil || got != nil {
		t.Fatalf("nil document = %q, %v; want nil", got, err)
	}
}

func TestToJSONValueNilPointers(t *testing.T) {
	if got := toJSONValue((*latlng.LatLng)(nil)); got != nil {
		t.Errorf("nil GeoPoint = %v", got)
	}
	if got := toJSONValue((*firestore.DocumentRef)(nil)); got != nil {
		t.Errorf("nil reference = %v", got)
	}
}

func TestRelativePath(t *testing.T) {
	for in, want := range map[string]string{
		"projects/p/databases/(default)/documents/users/u1":          "users/u1",
		"projects/p/databases/analytics/documents/users/u1/orders/o": "users/u1/orders/o",
		"users/u1": "users/u1",
	} {
		if got := relativePath(in); got != want {
			t.Errorf("relativePath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSchema(t *testing.T) {
	sc := schema("users")
	if sc.Resource != "users" || len(sc.PrimaryKey) != 1 || sc.PrimaryKey[0] != colDocumentPath {
		t.Fatalf("schema identity = %+v", sc)
	}
	want := []struct {
		name    string
		logical rowmodel.LogicalType
	}{
		{colDocumentID, rowmodel.LogicalString},
		{colDocumentPath, rowmodel.LogicalString},
		{colCreateTime, rowmodel.LogicalTimestampTZ},
		{colUpdateTime, rowmodel.LogicalTimestampTZ},
		{colData, rowmodel.LogicalJSON},
	}
	if len(sc.Fields) != len(want) {
		t.Fatalf("got %d fields, want %d", len(sc.Fields), len(want))
	}
	for i, f := range sc.Fields {
		if f.Name != want[i].name || f.Logical != want[i].logical {
			t.Errorf("field %d = %s %s, want %s %s", i, f.Name, f.Logical, want[i].name, want[i].logical)
		}
	}
}
