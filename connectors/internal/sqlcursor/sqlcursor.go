// Package sqlcursor holds what the SQL sources share about incremental
// cursors: validating a resource's cursor configuration, reusing a previous
// plan, the checkpoint meta key of a start value, and the conventional cursor
// column names.
package sqlcursor

import (
	"fmt"
	"slices"
	"strings"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/checkpoint"
)

// MetaStart is the checkpoint meta key of a configured start value, in
// checkpoint text. A plan whose cursor has not advanced reads after it.
const MetaStart = "cursor_start"

// CheckSettings validates one resource's cursor configuration.
func CheckSettings(resource string, config filament.ResourceCursorConfig) error {
	if config.LookbackSeconds < 0 {
		return fmt.Errorf("incremental %q lookback must be non-negative", resource)
	}
	return nil
}

// ReusePlan keeps the previous plan when it follows the same cursor and
// start value: a watermark, or a backfill still in progress. A changed start
// value resets the watermark, as a changed cursor does.
func ReusePlan(resource string, prev filament.Checkpoint, cols, types []string, start string) (filament.Checkpoint, bool) {
	old, ok := checkpoint.ParseKeyset(prev)
	if !ok {
		return nil, false
	}
	if old.Mode == checkpoint.ModeIncremental && slices.Equal(old.Cols, cols) &&
		slices.Equal(old.Types, types) && len(old.Shards) == 1 && old.Meta[MetaStart] == start {
		old.ResetShardSeq() // batch sequences restart each run
		return old.ToCheckpoint(resource), true
	}
	if old.Mode == checkpoint.ModeIncrementalBackfill && start == "" {
		if promoted, valid := checkpoint.PromoteIncrementalBackfill(prev); valid {
			target, _ := checkpoint.ParseKeyset(promoted)
			if slices.Equal(target.Cols, cols) && slices.Equal(target.Types, types) && len(old.Shards) > 0 {
				old.ResetShardSeq() // batch sequences restart each run
				return old.ToCheckpoint(resource), true
			}
		}
	}
	return nil, false
}

// conventionalNames are names for a timestamp that advances on every change,
// most preferred first.
var conventionalNames = []string{
	"updated_at", "modified_at", "last_modified_at", "last_updated_at", "updated", "modified",
	"modifieddate", "lastmodified", "updatedon", "modifiedon",
}

// AfterConventional is a rank just below every conventional name's, for a
// source that recommends another kind of column after them.
var AfterConventional = len(conventionalNames) + 2

// ConventionalRank ranks a conventional cursor name from 2, after the
// configured cursor, and returns 0 for any other name.
func ConventionalRank(name string) int {
	for i, candidate := range conventionalNames {
		if strings.EqualFold(name, candidate) {
			return i + 2
		}
	}
	return 0
}
