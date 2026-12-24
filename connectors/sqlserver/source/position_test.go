package sqlserver

import (
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/streamkit"
)

func TestLSNCodec(t *testing.T) {
	a := filament.Position{Codec: PositionCodec, Value: []byte("0000002B00000F380001")}
	b := filament.Position{Codec: PositionCodec, Value: []byte("0x0000002b00000f380002")}
	var c LSNCodec
	if order, err := c.Compare(a, b); err != nil || order != filament.PositionBefore {
		t.Fatalf("compare = %v %v", order, err)
	}
	canon, err := c.Canonicalize(b)
	if err != nil || string(canon.Value) != "0000002b00000f380002" {
		t.Fatalf("canonical = %s %v", canon.Value, err)
	}
	if err := c.Validate(filament.Position{Codec: PositionCodec, Value: []byte("00")}); err == nil {
		t.Fatal("accepted a short LSN")
	}
	if _, err := (&Source{}).Lookup(BaselineCodec, 0); err != nil {
		t.Fatal(err)
	}
}

func TestBaselineCursorRoundTrip(t *testing.T) {
	c := baselineCursor{
		Generation: 2, Seq: 3, baselineAnchor: baselineAnchor{ID: "a", Keys: []string{"id"}, Types: []string{"bigint"}},
		baselineProgress: baselineProgress{Next: []string{"4"}, Hi: []string{"9"}, Since: lsn{9: 1}.String()},
	}
	g, err := c.generic()
	if err != nil {
		t.Fatal(err)
	}
	p, err := g.Position(BaselineCodec)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := streamkit.ParseBaselineCursor(BaselineCodec, p)
	if err != nil {
		t.Fatal(err)
	}
	back, err := cursorFrom(parsed)
	if err != nil || back.Since != c.Since || back.Hi[0] != "9" || back.ID != "a" {
		t.Fatalf("round trip = %+v %v", back, err)
	}
	for name, bad := range map[string]streamkit.BaselineCursor{
		"owed":        {Generation: 1, Seq: 1, Anchor: []byte(`{"id":"a","keys":["id"],"types":["int"]}`), Token: []byte(`{"since":"00000000000000000001"}`), Owed: true},
		"since":       {Generation: 1, Seq: 1, Anchor: []byte(`{"id":"a","keys":["id"],"types":["int"]}`), Token: []byte(`{"since":"zz"}`)},
		"merge":       {Generation: 1, Seq: 1, Anchor: []byte(`{"id":"a","keys":["id"],"types":["int"],"merge":true}`), Token: []byte(`{"since":"00000000000000000001"}`)},
		"key":         {Generation: 1, Seq: 1, Anchor: []byte(`{"id":"a","keys":["id"],"types":["int"]}`), Token: []byte(`{"next":["1","2"],"since":"00000000000000000001"}`)},
		"field":       {Generation: 1, Seq: 1, Anchor: []byte(`{"id":"a","keys":["id"],"types":["int"],"x":1}`), Token: []byte(`{"since":"00000000000000000001"}`)},
		"stop":        {Generation: 1, Seq: 1, Anchor: []byte(`{"id":"a","keys":["id"],"types":["int"]}`), Token: []byte(`{"stop":["1","2"],"since":"00000000000000000001"}`)},
		"merged stop": {Generation: 1, Seq: 1, Anchor: []byte(`{"id":"a","keys":["id"],"types":["int"],"merge":true}`), Token: []byte(`{"stop":["1"]}`)},
	} {
		if _, err := cursorFrom(bad); err == nil {
			t.Fatalf("accepted a cursor with a bad %s", name)
		}
	}
}
