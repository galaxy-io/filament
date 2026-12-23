package resolution

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/galaxy-io/filament"
	v1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/schema"
)

// ErrStale means the submitted draft no longer describes the reviewed version or proposal.
var ErrStale = errors.New("schema review changed, reload the pipeline and review the latest proposal")

type baseKey struct{}

// WithBase binds a save to the version visible to the editor.
func WithBase(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, baseKey{}, id)
}

// CheckBase runs under the same lock as version creation.
func CheckBase(ctx context.Context, id string) error {
	if base, _ := ctx.Value(baseKey{}).(string); base != "" && base != id {
		return ErrStale
	}
	return nil
}

type route struct {
	source, sink string
	namespace    [2]string
	tables       map[string]*v1.PipelineEdge
	patterns     []*v1.PipelineEdge
}

// Graph indexes endpoints and explicit tables once per version.
type Graph map[string]*route

// Index builds a lookup for decisions, including discovery templates.
func Index(g *v1.PipelineGraph) Graph {
	nodes := map[string]string{}
	namespaces := map[string][2]string{}
	for _, n := range g.GetNodes() {
		nodes[n.Id] = n.ConnectionId
		fields := n.GetConfig().GetFields()
		namespaces[n.Id] = [2]string{fields["schema"].GetStringValue(), fields["database"].GetStringValue()}
	}
	out := Graph{}
	for _, edge := range g.GetEdges() {
		key := fmt.Sprintf("route/%s/%s", edge.FromNode, edge.ToNode)
		if out[key] == nil {
			out[key] = &route{source: nodes[edge.FromNode], sink: nodes[edge.ToNode], namespace: namespaces[edge.ToNode], tables: map[string]*v1.PipelineEdge{}}
		}
		r := out[key]
		r.tables[edge.Resource] = edge
		if edge.IncludePattern != "" {
			r.patterns = append(r.patterns, edge)
		}
	}
	return out
}

// Edge resolves the saved table only on its original connection pair.
func (g Graph) Edge(row filament.SchemaReview) *v1.PipelineEdge {
	r := g[row.Route]
	if r == nil || r.source != row.SourceID || r.sink != row.SinkID {
		return nil
	}
	name := row.Revision.Resource
	if edge := r.tables[name]; edge != nil {
		return edge
	}
	for _, edge := range r.patterns {
		prefix, suffix, _ := strings.Cut(edge.IncludePattern, "*")
		if len(name) >= len(prefix)+len(suffix) && strings.HasPrefix(name, prefix) && strings.HasSuffix(name, suffix) {
			return edge
		}
	}
	return r.tables[""]
}

// Decide folds a saved version without ever treating consent as a successful write.
func (e *Entry) Decide(edge *v1.PipelineEdge, o Origin) {
	if len(e.Proposals) == 0 && e.Revision.ReviewFingerprint() != "" {
		for _, c := range changes(e.Revision) {
			p := e.match(c)
			state := Pending
			if !c.Allowed {
				state = Blocked
			}
			e.move(&p, state, Origin{Run: e.RunID, Check: e.CheckID})
			e.Proposals = append(e.Proposals, p)
		}
	}
	for i, p := range e.Proposals {
		if p.State == Applied || p.State == Superseded {
			continue
		}
		e.move(&e.Proposals[i], decision(edge, e.Revision, p), o)
	}
	if !e.Pending() {
		e.Fingerprint = ""
	} else {
		r := e.Revision
		if r.Outcome != "blocked" {
			r.Outcome = "pending approval"
		}
		e.Fingerprint = r.ReviewFingerprint()
	}
}

func decision(edge *v1.PipelineEdge, r filament.SchemaRevision, p filament.SchemaTransition) string {
	if edge == nil {
		return Superseded
	}
	if edge.Resource != r.Resource {
		if slices.Contains(edge.IgnoredTables, r.Resource) {
			return Rejected
		}
		if p.Kind == "table" {
			if !edge.ReviewMatches {
				return Approved
			}
			return Pending
		}
		return p.State
	}
	if p.Kind == "table" {
		return Approved
	}
	if edge.DestinationResource != "" && edge.DestinationResource != r.Destination || edge.DestinationResource == "" && r.Resource != r.Destination {
		return Superseded
	}
	if p.Kind == "drop_field" && slices.Contains(edge.RetainColumns, p.Column) && slices.ContainsFunc(r.Before.Fields, func(f rowmodel.Field) bool {
		return f.Name == p.Column && f.Nullable && !slices.Contains(r.Before.PrimaryKey, p.Column)
	}) {
		return Rejected
	}
	for _, selection := range edge.Columns {
		if p.Kind == "add_field" && selection.Resource == r.Resource && len(selection.Columns) > 0 && !slices.Contains(selection.Columns, p.Column) {
			return Rejected
		}
	}
	if p.State == Blocked || slices.ContainsFunc(r.Proposals, func(c schema.Proposal) bool { return c.Token == p.Token && !c.Allowed }) {
		return Blocked
	}
	if edge.RejectedChanges[p.Column] == p.Token || p.Kind == "type" && slices.Contains(edge.KeepLimits, p.Column) {
		return Rejected
	}
	if edge.ApprovedChanges[p.Column] == p.Token || !edge.ReviewSchema {
		return Approved
	}
	return Pending
}

func (r *route) sameEndpoints(other *route) bool {
	return other != nil && r.source == other.source && r.sink == other.sink && r.namespace == other.namespace
}

// Clear only decisions copied from the old mapping. Fresh submissions still
// have to pass validation against an observation on the new mapping.
func (g Graph) clearCarried(previous Graph) {
	for k, r := range g {
		prev := previous[k]
		if prev == nil {
			continue
		}
		for name, edge := range r.tables {
			old := prev.tables[name]
			if old == nil || r.sameEndpoints(prev) && old.DestinationResource == edge.DestinationResource {
				continue
			}
			for col, token := range edge.ApprovedChanges {
				if token != "" && old.ApprovedChanges[col] == token {
					delete(edge.ApprovedChanges, col)
				}
			}
			for col, token := range edge.RejectedChanges {
				if token != "" && old.RejectedChanges[col] == token {
					delete(edge.RejectedChanges, col)
				}
			}
		}
	}
}

// Validate compares only new decisions. Historical tokens can remain on
// unchanged edges after their corresponding proposals have been applied.
func (g Graph) Validate(previous Graph, entries []Entry) error {
	current := map[*v1.PipelineEdge]map[string]string{}
	for _, e := range entries {
		if prev := previous[e.Route]; prev != nil && g[e.Route] != nil && prev.namespace != g[e.Route].namespace {
			continue
		}
		if edge := g.Edge(e.SchemaReview); edge != nil && edge.Resource == e.Revision.Resource && (edge.DestinationResource == e.Revision.Destination || edge.DestinationResource == "" && edge.Resource == e.Revision.Destination) {
			for _, p := range e.Proposals {
				if p.State == Pending || p.State == Approved || p.State == Rejected {
					if current[edge] == nil {
						current[edge] = map[string]string{}
					}
					current[edge][p.Column] = p.Token
				}
			}
		}
	}
	for key, r := range g {
		for name, edge := range r.tables {
			var old *v1.PipelineEdge
			if prev := previous[key]; r.sameEndpoints(prev) {
				old = prev.tables[name]
				if old.GetDestinationResource() != edge.DestinationResource {
					old = nil
				}
			}
			for col, token := range edge.ApprovedChanges {
				if token == "" || token != old.GetApprovedChanges()[col] && current[edge][col] != token {
					return ErrStale
				}
			}
			for col, token := range edge.RejectedChanges {
				if token == "" || !edge.ReviewSchema || edge.ApprovedChanges[col] != "" || token != old.GetRejectedChanges()[col] && current[edge][col] != token {
					return ErrStale
				}
			}
		}
	}
	return nil
}
