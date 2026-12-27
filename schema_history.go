package filament

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/schema"
)

// SchemaRevision records preparation, independently of write certification.
// Fields carry logical sizes and keys only. No native declarations or row data.
type SchemaRevision struct {
	Resource, Destination, Policy, Outcome string
	Inspected                              bool
	Changes                                []string
	Proposals                              []schema.Proposal `json:",omitempty"`
	Source, Landed, Before                 rowmodel.Schema
}

// MarshalJSON keeps native declarations out of events and stored snapshots,
// including revisions built outside the runner.
func (r SchemaRevision) MarshalJSON() ([]byte, error) {
	type snapshot SchemaRevision
	r.Source = HistoryModel(r.Source)
	r.Landed = HistoryModel(r.Landed)
	r.Before = HistoryModel(r.Before)
	return json.Marshal(snapshot(r))
}

// HistoryModel strips native declarations before metadata leaves the worker.
func HistoryModel(m rowmodel.Schema) rowmodel.Schema {
	out := m.Clone()
	for i, f := range out.Fields {
		if f.Length == 0 && f.Logical == rowmodel.LogicalString {
			out.Fields[i].Length = schema.VarcharLength(f.Native)
		}
		out.Fields[i].Native = ""
	}
	return out
}

// CompareSchemaHistory projects differences against the most recent observed
// run on this route, then against the previous preparation within this run.
// An absent resource can mean a subset run, so never infer a table drop.
func CompareSchemaHistory(previous, rows []string) ([]SchemaRevision, error) {
	last := map[string]SchemaRevision{}
	var out []SchemaRevision
	for i, set := range [][]string{previous, rows} {
		for _, raw := range set {
			var r SchemaRevision
			if err := json.Unmarshal([]byte(raw), &r); err != nil {
				return nil, err
			}
			prior, seen := last[r.Resource]
			if i == 1 {
				if seen && r.Policy != "review" && prior.Policy != "review" {
					r.Changes = append(r.Changes, historyDiff("Source", prior.Source, r.Source)...)
					r.Changes = append(r.Changes, historyDiff("Output", prior.Landed, r.Landed)...)
					if prior.Destination != r.Destination {
						r.Changes = append(r.Changes, "Destination changed from "+prior.Destination)
					} else if prior.Inspected && r.Inspected && len(prior.Before.Fields) > 0 {
						r.Changes = append(r.Changes, historyDiff("Destination", prior.Before, r.Before)...)
					}
				} else if len(previous) > 0 && r.Policy != "review" {
					r.Changes = append(r.Changes, "First observed since the previous run")
				}
				out = append(out, r)
			}
			last[r.Resource] = r
		}
	}
	return out, nil
}

func historyDiff(label string, a, b rowmodel.Schema) []string {
	if a.Resource == "" || a.Equal(b) {
		return nil
	}
	d, err := schema.CompareNamed(a, b)
	if err != nil {
		return []string{label + " layout changed"}
	}
	var changes []string
	for _, c := range d.Changes {
		action := strings.ReplaceAll(string(c.Kind), "_", " ")
		if c.Kind == schema.ChangeType {
			action = "type changed for"
		}
		if c.Kind == schema.AddField {
			action = "added"
		}
		if c.Kind == schema.DropField {
			action = "removed"
		}
		changes = append(changes, strings.TrimSpace(label+" "+action+" "+c.Field))
	}
	return changes
}

// SchemaHistoryStore persists revisions in broker sequence order, once per fact.
type SchemaHistoryStore interface {
	RecordSchema(context.Context, TenantID, RunID, uint64, SchemaRevision) error
	SchemaHistory(context.Context, TenantID, RunID) ([]SchemaRevision, error)
}
