package source

import (
	"math"
	"testing"
)

func TestOffsetContractRoundTrip(t *testing.T) {
	values := []int64{
		0,
		1,
		42,
		1024,
		math.MaxInt64,
	}

	for _, want := range values {
		p := position(want)

		got, err := offset(p)
		if err != nil {
			t.Fatalf("offset %d: %v", want, err)
		}

		if got != want {
			t.Fatalf("got %d, want %d", got, want)
		}
	}
}

func TestOffsetContractRejectNegative(t *testing.T) {
	if _, err := offset(position(-1)); err == nil {
		t.Fatal("negative offset accepted")
	}
}

func TestOffsetContractLookup(t *testing.T) {
	src := New()

	codec, err := src.Lookup(PositionCodec, 0)
	if err != nil {
		t.Fatal(err)
	}

	if codec == nil {
		t.Fatal("nil codec")
	}

	if err := codec.Validate(position(42)); err != nil {
		t.Fatal(err)
	}
}

func TestOffsetContractLookupInvalid(t *testing.T) {
	src := New()

	if _, err := src.Lookup("unknown", 0); err == nil {
		t.Fatal("unknown codec accepted")
	}

	if _, err := src.Lookup(PositionCodec, 1); err == nil {
		t.Fatal("unsupported codec version accepted")
	}
}
