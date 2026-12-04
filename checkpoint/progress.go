package checkpoint

import (
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/galaxy-io/filament"
)

// ProgressOrder orders two checkpoints by resume progress: how much
// of the source a resume from each one would skip. ProgressLess
// means the first checkpoint resumes behind the second on every
// shard and strictly behind on at least one. ProgressIncomparable
// means no such ordering exists: the layouts differ, a shard key
// cannot be compared under its column type, or each checkpoint is
// ahead on a different shard.
type ProgressOrder int

// Progress orderings returned by the compare functions below.
const (
	ProgressIncomparable ProgressOrder = iota
	ProgressLess
	ProgressEqual
	ProgressGreater
)

// CompareKeysetProgress orders a against b shard by shard. The
// layouts must match exactly (mode, columns, types, shard bounds);
// a layout change is a new plan, not progress. Shard keys compare
// under their column types, so a bigint key of 100 sorts after 50.
// Types whose stored text order does not match the source order
// (text under a database collation, for one) make the comparison
// incomparable rather than guessed.
func CompareKeysetProgress(a, b KeysetCheckpoint) ProgressOrder {
	if !sameKeysetLayout(a, b) {
		return ProgressIncomparable
	}
	less, greater := false, false
	for i := range a.Shards {
		cmp, ok := compareShardProgress(a.Shards[i], b.Shards[i], a.Types)
		if !ok {
			return ProgressIncomparable
		}
		less = less || cmp < 0
		greater = greater || cmp > 0
	}
	switch {
	case less && greater:
		return ProgressIncomparable
	case less:
		return ProgressLess
	case greater:
		return ProgressGreater
	default:
		return ProgressEqual
	}
}

// MergeKeysetProgress returns the per-shard maximum of a and b: the
// checkpoint that resumes furthest on every shard. It reports false
// when the layouts differ or any shard pair cannot be compared, so
// a caller never merges on a guessed ordering. Equal shards keep
// a's shard, and the merged metadata prefers b's when b carries
// any.
func MergeKeysetProgress(a, b KeysetCheckpoint) (KeysetCheckpoint, bool) {
	if !sameKeysetLayout(a, b) {
		return KeysetCheckpoint{}, false
	}
	merged := a
	merged.Shards = make([]KeysetShard, len(a.Shards))
	for i := range a.Shards {
		cmp, ok := compareShardProgress(a.Shards[i], b.Shards[i], a.Types)
		if !ok {
			return KeysetCheckpoint{}, false
		}
		if cmp < 0 {
			merged.Shards[i] = b.Shards[i]
		} else {
			merged.Shards[i] = a.Shards[i]
		}
	}
	if len(b.Meta) > 0 {
		merged.Meta = b.Meta
	}
	return merged, true
}

// CompareStreamProgress orders two stream checkpoints by sequence.
// Sequences seed from the stored checkpoint across runs, so a higher
// sequence is further along the log. Equal sequences with different
// positions cannot be ordered without source-specific position
// rules and report incomparable.
func CompareStreamProgress(a, b filament.Checkpoint) ProgressOrder {
	aLSN, aSeq, aOK := ParseStream(a)
	bLSN, bSeq, bOK := ParseStream(b)
	if !aOK || !bOK {
		return ProgressIncomparable
	}
	switch {
	case aSeq < bSeq:
		return ProgressLess
	case aSeq > bSeq:
		return ProgressGreater
	case aLSN == bLSN:
		return ProgressEqual
	default:
		return ProgressIncomparable
	}
}

func sameKeysetLayout(a, b KeysetCheckpoint) bool {
	if a.Mode != b.Mode || !slices.Equal(a.Cols, b.Cols) || !slices.Equal(a.Types, b.Types) || len(a.Shards) != len(b.Shards) {
		return false
	}
	for i := range a.Shards {
		if !slices.Equal(a.Shards[i].Lo, b.Shards[i].Lo) || !slices.Equal(a.Shards[i].Hi, b.Shards[i].Hi) {
			return false
		}
	}
	return true
}

// compareShardProgress orders one shard pair. A Done shard resumes
// past its whole range, so it sorts after an unfinished one. An
// empty key is a shard that has not started and sorts first. The
// batch sequence plays no part: it restarts each run and says
// nothing about cross-run progress.
func compareShardProgress(a, b KeysetShard, types []string) (int, bool) {
	if a.Done != b.Done {
		if a.Done {
			return 1, true
		}
		return -1, true
	}
	if len(a.Key) == 0 || len(b.Key) == 0 {
		switch {
		case len(a.Key) == len(b.Key):
			return 0, true
		case len(a.Key) == 0:
			return -1, true
		default:
			return 1, true
		}
	}
	if len(a.Key) != len(b.Key) {
		return 0, false
	}
	for i := range a.Key {
		if i >= len(types) {
			return 0, false
		}
		cmp, ok := compareKeyPart(types[i], a.Key[i], b.Key[i])
		if !ok {
			return 0, false
		}
		if cmp != 0 {
			return cmp, true
		}
	}
	return 0, true
}

// compareKeyPart orders two rendered key values under one column
// type. It reports false when the type has no text ordering that
// provably matches the source ordering, or when either value does
// not parse under the type.
func compareKeyPart(typeName, a, b string) (int, bool) {
	if a == b {
		return 0, true
	}
	if a == "" || b == "" {
		return 0, false
	}
	switch keyPartFamily(typeName) {
	case keyInt:
		ai, aOK := new(big.Int).SetString(a, 10)
		bi, bOK := new(big.Int).SetString(b, 10)
		if !aOK || !bOK {
			return 0, false
		}
		return ai.Cmp(bi), true
	case keyDecimal:
		ar, aOK := new(big.Rat).SetString(a)
		br, bOK := new(big.Rat).SetString(b)
		if !aOK || !bOK {
			return 0, false
		}
		return ar.Cmp(br), true
	case keyTemporal:
		at, aOK := parseKeyTime(a)
		bt, bOK := parseKeyTime(b)
		if !aOK || !bOK {
			return 0, false
		}
		return at.Compare(bt), true
	case keyBool:
		ar, aOK := boolRank(a)
		br, bOK := boolRank(b)
		if !aOK || !bOK {
			return 0, false
		}
		return ar - br, true
	case keyUUID:
		return strings.Compare(strings.ToLower(a), strings.ToLower(b)), true
	default:
		return 0, false
	}
}

type keyFamily int

const (
	keyUnknown keyFamily = iota
	keyInt
	keyDecimal
	keyTemporal
	keyBool
	keyUUID
)

// keyPartFamily classifies a source column type name. Names arrive
// in source spelling (Postgres, MySQL, SQL Server, HTTP manifest
// types), so matching lowercases, drops size modifiers, and drops
// an unsigned suffix. Anything unlisted stays unknown and therefore
// incomparable: text and character types order by database
// collation, which rendered text alone cannot reproduce.
func keyPartFamily(typeName string) keyFamily {
	name := strings.ToLower(strings.TrimSpace(typeName))
	if i := strings.IndexByte(name, '('); i >= 0 {
		name = strings.TrimSpace(name[:i])
	}
	name = strings.TrimSuffix(name, " unsigned")
	switch name {
	case "smallint", "integer", "int", "bigint", "int2", "int4", "int8",
		"serial", "smallserial", "bigserial", "tinyint", "mediumint", "year":
		return keyInt
	case "numeric", "decimal", "dec", "money", "smallmoney",
		"float", "double", "double precision", "real", "float4", "float8":
		return keyDecimal
	case "date", "timestamp", "timestamptz", "timestamp with time zone",
		"timestamp without time zone", "datetime", "datetime2", "datetimeoffset", "smalldatetime":
		return keyTemporal
	case "bool", "boolean", "bit":
		return keyBool
	case "uuid", "uniqueidentifier":
		return keyUUID
	default:
		return keyUnknown
	}
}

var keyTimeLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999999",
	time.DateOnly,
}

func parseKeyTime(value string) (time.Time, bool) {
	for _, layout := range keyTimeLayouts {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed, true
		}
	}
	return time.Time{}, false
}

func boolRank(value string) (int, bool) {
	switch strings.ToLower(value) {
	case "false", "f", "0":
		return 0, true
	case "true", "t", "1":
		return 1, true
	default:
		return 0, false
	}
}
