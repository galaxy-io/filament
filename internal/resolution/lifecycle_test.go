package resolution

import (
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/galaxy-io/filament"
	v1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/schema"
)

func change() filament.SchemaRevision {
	return filament.SchemaRevision{
		Resource: "customers", Destination: "customers", Outcome: "pending approval", Policy: "safe_widen", Inspected: true,
		Landed:    rowmodel.Schema{Fields: []rowmodel.Field{{Name: "label", Logical: rowmodel.LogicalString, Length: 50}}},
		Proposals: []schema.Proposal{{Kind: "type", Column: "label", Token: "size", Allowed: true}},
	}
}

func TestApprovalScope(t *testing.T) {
	graph := func(destination string) Graph {
		return Index(&v1.PipelineGraph{Edges: []*v1.PipelineEdge{{
			FromNode: "a", ToNode: "b", Resource: "customers", DestinationResource: destination,
			ReviewSchema: true, ApprovedChanges: map[string]string{"label": "size"},
		}}})
	}
	e := Entry{SchemaReview: filament.SchemaReview{Route: "route/a/b"}}
	e.Observe(change(), 1, Origin{Check: "check"})
	if err := graph("").Validate(nil, []Entry{e}); err != nil {
		t.Fatal(err)
	}
	e.Proposals[0].State = Superseded
	if err := graph("").Validate(nil, []Entry{e}); err != ErrStale {
		t.Fatalf("superseded token accepted: %v", err)
	}
	if err := graph("").Validate(graph(""), nil); err != nil {
		t.Fatalf("unchanged decision rejected: %v", err)
	}
	if err := graph("other").Validate(graph(""), nil); err != ErrStale {
		t.Fatalf("approval transferred to a different destination: %v", err)
	}
}

func TestCommitProof(t *testing.T) {
	var entry Entry
	r := change()
	entry.Observe(r, 1, Origin{Check: "first"})
	id := entry.Proposals[0].ID
	entry.Decide(&v1.PipelineEdge{Resource: r.Resource, ReviewSchema: true, ApprovedChanges: map[string]string{"label": "size"}}, Origin{Actor: "bob", Version: 2})
	r.Outcome = "prepared"
	entry.Observe(r, 2, Origin{Run: "run"})
	if entry.Confirm(3, Origin{Run: "other"}) || entry.Confirm(1, Origin{Run: "run"}) || entry.Proposals[0].State != Approved {
		t.Fatal("wrong commit accepted")
	}
	if !entry.Confirm(4, Origin{Run: "run"}) || entry.Confirm(4, Origin{Run: "run"}) || entry.Proposals[0].State != Applied || entry.Proposals[0].ID != id {
		t.Fatal(entry.Events)
	}
	if opened, write := entry.Observe(change(), 2, Origin{Check: "stale"}); opened || write {
		t.Fatal("out of order fact")
	}
	entry.Observe(change(), 5, Origin{Check: "new"})
	if entry.Proposals[0].ID == id || !entry.Pending() {
		t.Fatal("reused terminal occurrence")
	}
}

func TestInspectionProof(t *testing.T) {
	for _, width := range []int{25, 50} {
		var entry Entry
		r := change()
		r.Outcome = "checked"
		entry.Observe(r, 1, Origin{Check: "one"})
		if entry.Proposals[0].State != Approved {
			t.Fatal("preview marked applied")
		}
		r.Proposals = nil
		r.Before = r.Landed.Clone()
		r.Before.Fields[0].Length = width
		entry.Observe(r, 2, Origin{Check: "two"})
		want := Superseded
		if width == 50 {
			want = Applied
		}
		if entry.Events[len(entry.Events)-1].State != want {
			t.Fatal(entry.Events)
		}
	}
}

func TestPartialDecisionAndUnsafeChange(t *testing.T) {
	r := change()
	r.Outcome = "blocked"
	r.Proposals = append(r.Proposals, schema.Proposal{Column: "key", Token: "unsafe", Kind: "primary_key"})
	var entry Entry
	entry.Observe(r, 1, Origin{Run: "one"})
	entry.Decide(&v1.PipelineEdge{Resource: r.Resource, ReviewSchema: true, RejectedChanges: map[string]string{"label": "size"}, ApprovedChanges: map[string]string{"key": "unsafe"}}, Origin{Version: 2})
	if entry.Proposals[0].State != Rejected || entry.Proposals[1].State != Blocked || !entry.Pending() {
		t.Fatal(entry.Events)
	}
	if opened, _ := entry.Observe(r, 2, Origin{Run: "two"}); opened {
		t.Fatal("duplicate notification")
	}
	entry.Decide(nil, Origin{Version: 3})
	if entry.Pending() || entry.Fingerprint != "" {
		t.Fatal("removed route still pending")
	}
}

func TestDiscoveryDecision(t *testing.T) {
	var entry Entry
	r := filament.SchemaRevision{Resource: "orders_eu", Destination: "orders_eu", Policy: "review", Outcome: "pending approval"}
	entry.Observe(r, 1, Origin{Check: "catalog"})
	pattern := &v1.PipelineEdge{Resource: "orders", ReviewMatches: true, IgnoredTables: []string{"orders_eu"}}
	entry.Decide(pattern, Origin{Version: 2})
	if entry.Proposals[0].State != Rejected || entry.Pending() {
		t.Fatal(entry.Events)
	}
	pattern.IgnoredTables = nil
	entry.Decide(pattern, Origin{Version: 3})
	if !entry.Pending() {
		t.Fatal("restored match did not reopen")
	}
	entry.Decide(&v1.PipelineEdge{Resource: r.Resource}, Origin{Version: 4})
	r.Policy, r.Outcome = "safe_widen", "prepared"
	entry.Observe(r, 2, Origin{Run: "copy"})
	entry.Confirm(3, Origin{Run: "copy"})
	if entry.Proposals[0].State != Applied {
		t.Fatal(entry.Events)
	}
}

func TestVerifiedDrop(t *testing.T) {
	prior := change()
	prior.Before.Fields = []rowmodel.Field{{Name: "legacy"}, {Name: "label"}}
	p := filament.SchemaTransition{Column: "legacy", Kind: "drop_field"}
	current := change()
	if verified(prior, prior, p) || verified(prior, current, p) {
		t.Fatal("drop without evidence")
	}
	current.Before = current.Landed
	if !verified(prior, current, p) {
		t.Fatal("missing column did not confirm drop")
	}
}

func TestRepointingClearsOnlyCarriedDecisions(t *testing.T) {
	for _, change := range []string{"table", "connection", "schema", "database"} {
		t.Run(change, func(t *testing.T) {
			node := &v1.PipelineNode{Id: "b", ConnectionId: "sink"}
			edge := &v1.PipelineEdge{FromNode: "a", ToNode: "b", Resource: "items", ReviewSchema: true, ApprovedChanges: map[string]string{"a": "old"}, RejectedChanges: map[string]string{"b": "old"}}
			v := &v1.PipelineVersion{Graph: &v1.PipelineGraph{Nodes: []*v1.PipelineNode{node}, Edges: []*v1.PipelineEdge{edge}}}
			raw, err := protojson.Marshal(v.Graph)
			if err != nil {
				t.Fatal(err)
			}
			switch change {
			case "table":
				edge.DestinationResource = "other"
			case "connection":
				node.ConnectionId = "new"
			default:
				node.Config = &structpb.Struct{Fields: map[string]*structpb.Value{change: structpb.NewStringValue("production")}}
				if filament.SchemaReviewScope("t", "p", "r", "s", "d", filament.Ref{}) == filament.SchemaReviewScope("t", "p", "r", "s", "d", filament.Ref{Config: node.Config.AsMap()}) {
					t.Fatal("approval scope unchanged")
				}
			}
			next, prev, err := PrepareVersion(raw, v)
			if err != nil {
				t.Fatal(err)
			}
			saved := next.Graph.Edges[0]
			if len(saved.ApprovedChanges)+len(saved.RejectedChanges) != 0 || !saved.ReviewSchema || Index(next.Graph).Validate(prev, nil) != nil {
				t.Fatal(saved)
			}
			saved.ApprovedChanges = map[string]string{"foo": "unknown"}
			if Index(next.Graph).Validate(prev, nil) != ErrStale {
				t.Fatal("new, unverified approval accepted")
			}
		})
	}
}
