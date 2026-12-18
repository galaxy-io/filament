package sink

import (
	"errors"
	"math"
	"testing"

	"github.com/rabbitmq/rabbitmq-stream-go-client/pkg/stream"
)

func TestWatermarkTreatsMissingSequenceAsUnset(t *testing.T) {
	got, err := watermarkFromQuery(0, stream.OffsetNotFoundError)
	if err != nil || got != -1 {
		t.Fatalf("missing sequence: %d %v", got, err)
	}
	got, err = watermarkFromQuery(0, nil)
	if err != nil || got != 0 {
		t.Fatalf("stored zero: %d %v", got, err)
	}
	got, err = watermarkFromQuery(7, nil)
	if err != nil || got != 7 {
		t.Fatalf("stored id: %d %v", got, err)
	}
	if _, err := watermarkFromQuery(0, errors.New("offline")); err == nil {
		t.Fatal("query error ignored")
	}
}

func TestAssignPublishingIDs(t *testing.T) {
	ids, err := assignPublishingIDs(-1, 3)
	if err != nil || !sameIDs(ids, []int64{0, 1, 2}) {
		t.Fatalf("fresh producer: %v %v", ids, err)
	}
	ids, err = assignPublishingIDs(0, 2)
	if err != nil || !sameIDs(ids, []int64{1, 2}) {
		t.Fatalf("stored zero: %v %v", ids, err)
	}
	ids, err = assignPublishingIDs(100, 2)
	if err != nil || !sameIDs(ids, []int64{101, 102}) {
		t.Fatalf("continued watermark: %v %v", ids, err)
	}
	if _, err := assignPublishingIDs(math.MaxInt64, 1); err == nil {
		t.Fatal("exhausted id space accepted")
	}
}

func sameIDs(got, want []int64) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}
