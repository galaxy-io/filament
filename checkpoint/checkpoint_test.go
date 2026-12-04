package checkpoint

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/galaxy-io/filament"
)

func TestResetCheckpointMarker(t *testing.T) {
	marker := NewResetCheckpoint("orders")
	if !IsResetCheckpoint(marker) {
		t.Fatalf("IsResetCheckpoint(NewResetCheckpoint) = false, want true")
	}
	raw, err := json.Marshal(marker.Raw())
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if !IsResetCheckpoint(&filament.CheckpointData{ResourceName: "orders", Cursor: decoded}) {
		t.Fatalf("IsResetCheckpoint after JSON round trip = false, want true")
	}
	if IsResetCheckpoint(nil) || IsResetCheckpoint(NewStreamDelta("orders", "0/1", 1)) {
		t.Fatalf("IsResetCheckpoint matched a non-marker checkpoint")
	}
	if _, ok := ParseKeyset(marker); ok {
		t.Fatalf("ParseKeyset accepted the reset marker as a keyset plan")
	}
	if _, _, ok := ParseStream(marker); ok {
		t.Fatalf("ParseStream accepted the reset marker as a stream position")
	}
}

func TestMergeStream(t *testing.T) {
	row := NewStreamDelta("orders", "0/1D753D8", 3)
	mark := NewStreamDelta("orders", "0/1D75498", 4)
	for _, tt := range []struct {
		name              string
		base, delta, want filament.Checkpoint
	}{
		{"initial", nil, row, row},
		{"newer marker", row, mark, mark},
		{"late row", mark, row, mark},
		{"tie keeps delta", row, NewStreamDelta("orders", "opaque", 3), NewStreamDelta("orders", "opaque", 3)},
		{"nil delta", row, nil, row},
		{"invalid delta", row, NewShardDelta("orders", 0, nil, 0), row},
		{"non-stream base", NewShardDelta("orders", 0, nil, 0), row, row},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := MergeStream(tt.base, tt.delta); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("MergeStream = %#v, want %#v", got, tt.want)
			}
		})
	}
}

// TestKeysetCheckpointRoundTrip checks the keyset cursor survives both an in-process
// pass and a JSON round-trip, since ParseKeyset must tolerate both []string and []any encodings.
func TestKeysetCheckpointRoundTrip(t *testing.T) {
	in := KeysetCheckpoint{
		Mode:  ModeKeyset,
		Cols:  []string{"id"},
		Types: []string{"bigint"},
		Shards: []KeysetShard{
			{Lo: nil, Hi: []string{"500"}, Key: []string{"123"}},
			{Lo: []string{"500"}, Hi: nil, Key: nil},
		},
	}
	cp := in.ToCheckpoint("orders")

	got, ok := ParseKeyset(cp)
	if !ok {
		t.Fatal("ParseKeyset: not recognized as keyset")
	}
	if !reflect.DeepEqual(got, in) {
		t.Fatalf("in-process round-trip: got %+v, want %+v", got, in)
	}

	// JSON round-trip (DataStore persistence) then parse.
	raw, err := json.Marshal(cp.Raw())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	got2, ok := ParseKeyset(&filament.CheckpointData{ResourceName: "orders", Cursor: decoded})
	if !ok {
		t.Fatal("ParseKeyset after JSON: not recognized")
	}
	if !reflect.DeepEqual(got2, in) {
		t.Fatalf("JSON round-trip: got %+v, want %+v", got2, in)
	}
}

func TestDecodeDeltaKinds(t *testing.T) {
	tests := []struct {
		name string
		cp   filament.Checkpoint
		kind DeltaKind
	}{
		{name: "shard", cp: NewShardDelta("users", 2, []string{"42"}, 7), kind: DeltaShard},
		{name: "stream", cp: NewStreamDelta("users", "0/16B6C50", 8), kind: DeltaStream},
		{name: "coarse", cp: NewCoarseDone("users", 2, 10), kind: DeltaCoarse},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := DecodeDelta(tt.cp); got.Kind != tt.kind {
				t.Fatalf("kind = %v, want %v", got.Kind, tt.kind)
			}
		})
	}
}

// TestMergeShardDelta advances one shard's cursor without disturbing the layout or other
// shards, and ignores a delta for an out-of-range part.
func TestMergeShardDelta(t *testing.T) {
	base := KeysetCheckpoint{
		Cols:  []string{"id"},
		Types: []string{"bigint"},
		Shards: []KeysetShard{
			{Hi: []string{"500"}},
			{Lo: []string{"500"}},
		},
	}.ToCheckpoint("orders")

	merged := MergeShardDelta(base, NewShardDelta("orders", 1, []string{"742"}, 0))
	ks, ok := ParseKeyset(merged)
	if !ok {
		t.Fatal("merged not keyset")
	}
	if got := ks.Shards[1].Key; !reflect.DeepEqual(got, []string{"742"}) {
		t.Fatalf("shard 1 key = %v, want [742]", got)
	}
	if ks.Shards[0].Key != nil {
		t.Fatalf("shard 0 key disturbed: %v", ks.Shards[0].Key)
	}
	if !reflect.DeepEqual(ks.Shards[1].Lo, []string{"500"}) {
		t.Fatalf("shard 1 lower bound lost: %v", ks.Shards[1].Lo)
	}

	// Out-of-range part is a no-op.
	same := MergeShardDelta(merged, NewShardDelta("orders", 9, []string{"x"}, 0))
	if !reflect.DeepEqual(same.Raw(), merged.Raw()) {
		t.Fatal("out-of-range delta mutated the checkpoint")
	}

	// A delta onto a base with no layout is dropped (no shards invented).
	if got := MergeShardDelta(nil, NewShardDelta("orders", 0, []string{"1"}, 0)); got != nil {
		t.Fatalf("merge onto nil base = %v, want nil", got)
	}
}

// TestMergeShardDeltaOutOfOrder folds shard deltas the way parallel writers
// deliver them: completion order, not read order. The shard key must only
// advance over the contiguous sequence, so it never passes a batch that has
// not landed and never moves backwards.
func TestMergeShardDeltaOutOfOrder(t *testing.T) {
	base := KeysetCheckpoint{
		Cols: []string{"id"}, Types: []string{"bigint"}, Shards: []KeysetShard{{}},
	}.ToCheckpoint("orders")

	keyOf := func(cp filament.Checkpoint) []string {
		t.Helper()
		ks, ok := ParseKeyset(cp)
		if !ok {
			t.Fatal("checkpoint not keyset")
		}
		return ks.Shards[0].Key
	}

	// The batch ending at 200 (seq 1) folds before the batch ending at 100
	// (seq 0). The key must not jump to 200 while seq 0 is missing.
	merged := MergeShardDelta(base, NewShardDelta("orders", 0, []string{"200"}, 1))
	if got := keyOf(merged); got != nil {
		t.Fatalf("key after out-of-order fold = %v, want nil (seq 0 has not landed)", got)
	}

	// Seq 0 lands: the key advances over it and the buffered seq 1 delta
	// replays from the checkpoint, landing on 200.
	merged = MergeShardDelta(merged, NewShardDelta("orders", 0, []string{"100"}, 0))
	if got := keyOf(merged); !reflect.DeepEqual(got, []string{"200"}) {
		t.Fatalf("key after seq 0 = %v, want [200] (buffered seq 1 replays)", got)
	}
	merged = MergeShardDelta(merged, NewShardDelta("orders", 0, []string{"200"}, 1))
	if got := keyOf(merged); !reflect.DeepEqual(got, []string{"200"}) {
		t.Fatalf("key after replayed seq 1 = %v, want [200]", got)
	}

	// A redelivered seq 0 delta changes nothing.
	merged = MergeShardDelta(merged, NewShardDelta("orders", 0, []string{"100"}, 0))
	if got := keyOf(merged); !reflect.DeepEqual(got, []string{"200"}) {
		t.Fatalf("key after redelivered seq 0 = %v, want [200]", got)
	}
}

// TestMergeShardDeltaBuffersOutOfOrder pins the durable half of the shard
// fold: an out-of-order delta is buffered inside the checkpoint itself, so
// persisting the checkpoint makes the buffered delta recoverable after a
// restart. When the missing predecessor folds, the buffered delta replays
// without the caller resending it.
func TestMergeShardDeltaBuffersOutOfOrder(t *testing.T) {
	base := KeysetCheckpoint{
		Cols: []string{"id"}, Types: []string{"bigint"}, Shards: []KeysetShard{{}},
	}.ToCheckpoint("orders")

	merged := MergeShardDelta(base, NewShardDelta("orders", 0, []string{"200"}, 1))
	ks, ok := ParseKeyset(merged)
	if !ok {
		t.Fatal("merged not keyset")
	}
	if ks.Shards[0].Key != nil {
		t.Fatalf("key after buffering seq 1 = %v, want nil (seq 0 has not landed)", ks.Shards[0].Key)
	}
	if got := ks.Shards[0].Pending[1]; !reflect.DeepEqual(got, []string{"200"}) {
		t.Fatalf("pending after buffering seq 1 = %v, want [200] stored in the checkpoint", got)
	}

	merged = MergeShardDelta(merged, NewShardDelta("orders", 0, []string{"100"}, 0))
	ks, ok = ParseKeyset(merged)
	if !ok {
		t.Fatal("merged not keyset")
	}
	if got := ks.Shards[0].Key; !reflect.DeepEqual(got, []string{"200"}) {
		t.Fatalf("key after seq 0 = %v, want [200] (buffered seq 1 replays from the checkpoint)", got)
	}
	if len(ks.Shards[0].Pending) != 0 {
		t.Fatalf("pending after replay = %v, want empty", ks.Shards[0].Pending)
	}
}

// TestMergeShardDeltaShardsIndependent pins per-shard sequencing: a gap
// on one shard buffers only that shard's deltas and never blocks another
// shard's fold.
func TestMergeShardDeltaShardsIndependent(t *testing.T) {
	base := KeysetCheckpoint{
		Cols: []string{"id"}, Types: []string{"bigint"},
		Shards: []KeysetShard{{Hi: []string{"500"}}, {Lo: []string{"500"}}},
	}.ToCheckpoint("orders")

	merged := MergeShardDelta(base, NewShardDelta("orders", 1, []string{"900"}, 1))
	merged = MergeShardDelta(merged, NewShardDelta("orders", 0, []string{"100"}, 0))
	ks, ok := ParseKeyset(merged)
	if !ok {
		t.Fatal("merged not keyset")
	}
	if got := ks.Shards[0].Key; !reflect.DeepEqual(got, []string{"100"}) {
		t.Fatalf("shard 0 key = %v, want [100] (shard 1 gap must not block it)", got)
	}
	if ks.Shards[1].Key != nil {
		t.Fatalf("shard 1 key = %v, want nil (its seq 0 has not landed)", ks.Shards[1].Key)
	}

	merged = MergeShardDelta(merged, NewShardDelta("orders", 1, []string{"700"}, 0))
	ks, ok = ParseKeyset(merged)
	if !ok {
		t.Fatal("merged not keyset")
	}
	if got := ks.Shards[1].Key; !reflect.DeepEqual(got, []string{"900"}) {
		t.Fatalf("shard 1 key = %v, want [900] (buffered seq 1 replays)", got)
	}
}

// TestDrainShardPending covers the completion drain: buffered deltas
// apply in sequence order across a sequence that never folded (its fact
// was acked before a restart), and a sequence-only buffered delta does
// not clear the key.
func TestDrainShardPending(t *testing.T) {
	ks := KeysetCheckpoint{
		Cols: []string{"id"}, Types: []string{"bigint"},
		Shards: []KeysetShard{{
			Key: []string{"100"}, Seq: 1,
			Pending: map[uint64][]string{3: {"400"}, 2: nil},
		}},
	}
	if !ks.DrainShardPending() {
		t.Fatal("drain reported no change with pending deltas buffered")
	}
	shard := ks.Shards[0]
	if !reflect.DeepEqual(shard.Key, []string{"400"}) {
		t.Fatalf("key after drain = %v, want [400]", shard.Key)
	}
	if shard.Seq != 4 {
		t.Fatalf("seq after drain = %d, want 4", shard.Seq)
	}
	if len(shard.Pending) != 0 {
		t.Fatalf("pending after drain = %v, want empty", shard.Pending)
	}
	if ks.DrainShardPending() {
		t.Fatal("second drain reported a change with nothing pending")
	}
}

// TestMergeShardDeltaSeqOnly covers a chunk that carries no key of its own
// (a source that keys only its final row). Its delta advances the sequence
// so the fold can move past the chunk once it lands, and it must never
// clear the shard key a predecessor already set.
func TestMergeShardDeltaSeqOnly(t *testing.T) {
	base := KeysetCheckpoint{
		Cols: []string{"id"}, Types: []string{"bigint"}, Shards: []KeysetShard{{}},
	}.ToCheckpoint("orders")

	merged := MergeShardDelta(base, NewShardDelta("orders", 0, []string{"100"}, 0))
	merged = MergeShardDelta(merged, NewShardDelta("orders", 0, nil, 1))
	ks, ok := ParseKeyset(merged)
	if !ok {
		t.Fatal("merged not keyset")
	}
	if got := ks.Shards[0].Key; !reflect.DeepEqual(got, []string{"100"}) {
		t.Fatalf("key after seq-only delta = %v, want [100] preserved", got)
	}
	if ks.Shards[0].Seq != 2 {
		t.Fatalf("seq after seq-only delta = %d, want 2", ks.Shards[0].Seq)
	}
}

// TestTentativeShardState covers the pre-commit persisted form: the
// resume key and sequence stay at the durable values, folded progress
// moves into Pending, and a drain (or a gap-filling fold) reconstructs
// the folded state from it.
func TestTentativeShardState(t *testing.T) {
	durable := KeysetCheckpoint{
		Cols: []string{"id"}, Types: []string{"bigint"}, Shards: []KeysetShard{{}},
	}
	folded := KeysetCheckpoint{
		Cols: []string{"id"}, Types: []string{"bigint"},
		Shards: []KeysetShard{{
			Key: []string{"200"}, Seq: 2,
			Pending: map[uint64][]string{4: {"400"}},
		}},
	}
	tentative := folded.Tentative(durable)
	shard := tentative.Shards[0]
	if len(shard.Key) != 0 || shard.Seq != 0 {
		t.Fatalf("tentative resume cursor = %v seq %d, want initial plan", shard.Key, shard.Seq)
	}
	if !reflect.DeepEqual(shard.Pending[1], []string{"200"}) {
		t.Fatalf("tentative pending[1] = %v, want [200] (folded prefix)", shard.Pending[1])
	}
	if !reflect.DeepEqual(shard.Pending[4], []string{"400"}) {
		t.Fatalf("tentative pending[4] = %v, want [400] (buffered delta)", shard.Pending[4])
	}

	// A gap-filling fold reconstructs the folded prefix from Pending.
	replayed := folded.Tentative(durable)
	if !replayed.ApplyShardDelta(0, 0, []string{"100"}) {
		t.Fatal("gap-filling fold reported no change")
	}
	if got := replayed.Shards[0]; !reflect.DeepEqual(got.Key, []string{"200"}) || got.Seq != 2 {
		t.Fatalf("after gap fill = %v seq %d, want [200] seq 2", got.Key, got.Seq)
	}

	// A completion drain reaches the last buffered key.
	drained := folded.Tentative(durable)
	if !drained.DrainShardPending() {
		t.Fatal("drain reported no change")
	}
	if got := drained.Shards[0]; !reflect.DeepEqual(got.Key, []string{"400"}) || got.Seq != 5 {
		t.Fatalf("after drain = %v seq %d, want [400] seq 5", got.Key, got.Seq)
	}

	// A folded prefix ending in a sequence-only delta keeps the key.
	seqOnly := KeysetCheckpoint{
		Cols: []string{"id"}, Types: []string{"bigint"},
		Shards: []KeysetShard{{Key: []string{"100"}, Seq: 2}},
	}
	drained = seqOnly.Tentative(durable)
	drained.DrainShardPending()
	if got := drained.Shards[0]; !reflect.DeepEqual(got.Key, []string{"100"}) || got.Seq != 2 {
		t.Fatalf("seq-only drain = %v seq %d, want [100] seq 2", got.Key, got.Seq)
	}
}

func TestMergeIncrementalDelta(t *testing.T) {
	base := KeysetCheckpoint{
		Mode: ModeIncremental, Cols: []string{"updated_at", "id"},
		Types: []string{"timestamptz", "bigint"}, Shards: []KeysetShard{{}},
	}.ToCheckpoint("users")
	merged := MergeShardDelta(base, NewShardDelta("users", 0, []string{"2026-08-04T12:00:00Z", "42"}, 0))
	got, ok := ParseKeyset(merged)
	if !ok || got.Mode != ModeIncremental {
		t.Fatalf("incremental checkpoint = %#v", merged)
	}
	want := []string{"2026-08-04T12:00:00Z", "42"}
	if !reflect.DeepEqual(got.Shards[0].Key, want) {
		t.Fatalf("watermark = %v, want %v", got.Shards[0].Key, want)
	}
}

func TestPromoteIncrementalBackfill(t *testing.T) {
	backfill := AsIncrementalBackfill(
		KeysetCheckpoint{Cols: []string{"id"}, Types: []string{"bigint"}, Shards: []KeysetShard{{Hi: []string{"500"}}, {Lo: []string{"500"}}}},
		[]string{"updated_at", "id"}, []string{"timestamptz", "bigint"},
		[]string{"2026-08-04T12:00:00Z", "42"}, 300,
	).ToCheckpoint("users")
	promoted, ok := PromoteIncrementalBackfill(backfill)
	if !ok {
		t.Fatal("backfill was not promoted")
	}
	got, ok := ParseKeyset(promoted)
	if !ok || got.Mode != ModeIncremental || len(got.Shards) != 1 {
		t.Fatalf("promoted checkpoint = %#v", promoted.Raw())
	}
	want := []string{"2026-08-04T12:00:00Z", "42"}
	if !reflect.DeepEqual(got.Shards[0].Key, want) {
		t.Fatalf("start watermark = %v, want %v", got.Shards[0].Key, want)
	}
}
