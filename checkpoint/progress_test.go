package checkpoint

import "testing"

func progressPlan(types []string, keys ...[]string) KeysetCheckpoint {
	plan := KeysetCheckpoint{Mode: ModeIncremental, Cols: make([]string, len(types)), Types: types}
	for i := range types {
		plan.Cols[i] = "c"
	}
	for _, key := range keys {
		plan.Shards = append(plan.Shards, KeysetShard{Key: key})
	}
	return plan
}

func TestCompareKeysetProgress(t *testing.T) {
	tests := []struct {
		name string
		a, b KeysetCheckpoint
		want ProgressOrder
	}{
		{
			name: "bigint compares numerically not lexically",
			a:    progressPlan([]string{"bigint"}, []string{"100"}),
			b:    progressPlan([]string{"bigint"}, []string{"50"}),
			want: ProgressGreater,
		},
		{
			name: "equal keys",
			a:    progressPlan([]string{"bigint"}, []string{"100"}),
			b:    progressPlan([]string{"bigint"}, []string{"100"}),
			want: ProgressEqual,
		},
		{
			name: "unstarted shard sorts first",
			a:    progressPlan([]string{"bigint"}, nil),
			b:    progressPlan([]string{"bigint"}, []string{"50"}),
			want: ProgressLess,
		},
		{
			name: "timestamp then bigint tuple",
			a:    progressPlan([]string{"timestamptz", "bigint"}, []string{"2026-08-04T00:00:00Z", "9"}),
			b:    progressPlan([]string{"timestamptz", "bigint"}, []string{"2026-08-04T00:00:00Z", "10"}),
			want: ProgressLess,
		},
		{
			name: "decimal compares exactly",
			a:    progressPlan([]string{"numeric"}, []string{"9007199254740993.5"}),
			b:    progressPlan([]string{"numeric"}, []string{"9007199254740993.25"}),
			want: ProgressGreater,
		},
		{
			name: "each side ahead on a shard is incomparable",
			a:    progressPlan([]string{"bigint"}, []string{"200"}, []string{"10"}),
			b:    progressPlan([]string{"bigint"}, []string{"100"}, []string{"20"}),
			want: ProgressIncomparable,
		},
		{
			name: "text keys are incomparable under collation",
			a:    progressPlan([]string{"text"}, []string{"b"}),
			b:    progressPlan([]string{"text"}, []string{"a"}),
			want: ProgressIncomparable,
		},
		{
			name: "unparseable key is incomparable",
			a:    progressPlan([]string{"bigint"}, []string{"not-a-number"}),
			b:    progressPlan([]string{"bigint"}, []string{"50"}),
			want: ProgressIncomparable,
		},
		{
			name: "layout change is incomparable",
			a:    progressPlan([]string{"bigint"}, []string{"100"}),
			b:    progressPlan([]string{"integer"}, []string{"50"}),
			want: ProgressIncomparable,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := CompareKeysetProgress(tt.a, tt.b); got != tt.want {
				t.Fatalf("CompareKeysetProgress = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCompareKeysetProgressDoneShard(t *testing.T) {
	a := progressPlan([]string{"bigint"}, []string{"10"})
	a.Shards[0].Done = true
	b := progressPlan([]string{"bigint"}, []string{"999"})
	if got := CompareKeysetProgress(a, b); got != ProgressGreater {
		t.Fatalf("done shard progress = %v, want greater", got)
	}
}

func TestMergeKeysetProgress(t *testing.T) {
	stored := progressPlan([]string{"bigint"}, []string{"200"}, []string{"10"})
	incoming := progressPlan([]string{"bigint"}, []string{"100"}, []string{"20"})
	merged, ok := MergeKeysetProgress(stored, incoming)
	if !ok {
		t.Fatal("merge of comparable shards reported not ok")
	}
	if got := merged.Shards[0].Key; len(got) != 1 || got[0] != "200" {
		t.Fatalf("merged shard 0 = %v, want [200]", got)
	}
	if got := merged.Shards[1].Key; len(got) != 1 || got[0] != "20" {
		t.Fatalf("merged shard 1 = %v, want [20]", got)
	}

	text := progressPlan([]string{"text"}, []string{"b"})
	other := progressPlan([]string{"text"}, []string{"a"})
	if _, ok := MergeKeysetProgress(text, other); ok {
		t.Fatal("merge of text keys reported ok, want not ok")
	}
}

func TestCompareStreamProgress(t *testing.T) {
	a := NewStreamDelta("users", "0/200", 7)
	b := NewStreamDelta("users", "0/100", 5)
	if got := CompareStreamProgress(a, b); got != ProgressGreater {
		t.Fatalf("stream progress = %v, want greater", got)
	}
	sameSeq := NewStreamDelta("users", "0/300", 7)
	if got := CompareStreamProgress(a, sameSeq); got != ProgressIncomparable {
		t.Fatalf("tied stream sequences = %v, want incomparable", got)
	}
	if got := CompareStreamProgress(a, a); got != ProgressEqual {
		t.Fatalf("identical stream checkpoints = %v, want equal", got)
	}
}
