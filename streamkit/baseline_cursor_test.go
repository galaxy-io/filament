package streamkit

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/galaxy-io/filament/rowmodel"
)

const testBaselineCodec = "test.baseline.cursor"

func baselinePosition(t *testing.T, c BaselineCursor) rowmodel.Position {
	t.Helper()
	p, err := c.Position(testBaselineCodec)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestBaselineCursorOrdersByGenerationThenEpoch(t *testing.T) {
	codec := BaselineCursorCodec{Name: testBaselineCodec}
	anchor := json.RawMessage(`{"lsn":"0/10"}`)
	steps := []BaselineCursor{
		{Generation: 1, Seq: 1, Anchor: anchor, Token: json.RawMessage(`{"next":64}`), Owed: true},
		{Generation: 1, Seq: 2, Anchor: anchor, Token: json.RawMessage(`{"next":64}`)},
		{Generation: 1, Seq: 3, Anchor: anchor, Token: json.RawMessage(`{"next":128}`), Done: true},
		// A new anchor restarts the epochs under a later generation.
		{Generation: 2, Seq: 1, Anchor: json.RawMessage(`{"lsn":"0/20"}`), Token: json.RawMessage(`{"next":64}`)},
	}
	for i := 1; i < len(steps); i++ {
		order, err := codec.Compare(baselinePosition(t, steps[i-1]), baselinePosition(t, steps[i]))
		if err != nil || order != rowmodel.PositionBefore {
			t.Fatalf("step %d = %v %v, want before", i, order, err)
		}
		order, err = codec.Compare(baselinePosition(t, steps[i]), baselinePosition(t, steps[i-1]))
		if err != nil || order != rowmodel.PositionAfter {
			t.Fatalf("step %d reversed = %v %v, want after", i, order, err)
		}
	}
	// Whitespace in the source's JSON does not change the cursor.
	spaced := steps[1]
	spaced.Anchor = json.RawMessage(`{ "lsn" : "0/10" }`)
	if order, err := codec.Compare(baselinePosition(t, steps[1]), baselinePosition(t, spaced)); err != nil || order != rowmodel.PositionEqual {
		t.Fatalf("equal cursors = %v %v", order, err)
	}
	otherAnchor := steps[2]
	otherAnchor.Anchor = json.RawMessage(`{"lsn":"0/11"}`)
	if order, _ := codec.Compare(baselinePosition(t, steps[1]), baselinePosition(t, otherAnchor)); order != rowmodel.PositionIncomparable {
		t.Fatalf("one generation under two anchors = %v, want incomparable", order)
	}
	otherToken := steps[1]
	otherToken.Token = json.RawMessage(`{"next":65}`)
	if order, _ := codec.Compare(baselinePosition(t, steps[1]), baselinePosition(t, otherToken)); order != rowmodel.PositionIncomparable {
		t.Fatalf("one epoch with two tokens = %v, want incomparable", order)
	}
}

func TestBaselineCursorValidation(t *testing.T) {
	codec := BaselineCursorCodec{Name: testBaselineCodec}
	anchor := json.RawMessage(`{"lsn":"0/10"}`)
	for name, c := range map[string]BaselineCursor{
		"no generation":  {Anchor: anchor},
		"negative seq":   {Generation: 1, Seq: -1, Anchor: anchor},
		"no anchor":      {Generation: 1},
		"done with owed": {Generation: 1, Seq: 1, Anchor: anchor, Owed: true, Done: true},
	} {
		if _, err := c.Position(testBaselineCodec); !errors.Is(err, ErrInvalidBaselineCursor) {
			t.Errorf("%s: encoded %+v (%v)", name, c, err)
		}
	}
	for name, raw := range map[string]string{
		"unknown field": `{"generation":1,"seq":0,"anchor":{},"extra":1}`,
		"bad token":     `{"generation":1,"seq":0,"anchor":{},"token":"x`,
	} {
		if err := codec.Validate(rowmodel.Position{Codec: testBaselineCodec, Value: []byte(raw)}); err == nil {
			t.Errorf("%s: accepted %s", name, raw)
		}
	}
	valid := baselinePosition(t, BaselineCursor{Generation: 1, Anchor: anchor})
	valid.Codec = "other"
	if err := codec.Validate(valid); err == nil {
		t.Error("accepted another codec's cursor")
	}
	if !(BaselineCursor{Generation: 1, Anchor: anchor}).Truncates() {
		t.Error("a generation's first epoch must truncate")
	}
}

// A planned cursor whose empty fields were encoded is the same cursor.
func TestPlannedBaselineCursorIsCanonical(t *testing.T) {
	encoded := BaselineCursor{Anchor: json.RawMessage("null"), Token: json.RawMessage("null")}
	order, err := (BaselineCursorCodec{Name: testBaselineCodec}).Compare(baselinePosition(t, BaselineCursor{}), baselinePosition(t, encoded))
	if err != nil || order != rowmodel.PositionEqual {
		t.Fatalf("compare = %v %v, want equal", order, err)
	}
}
