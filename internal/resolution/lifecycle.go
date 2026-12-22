// Package resolution folds observed schema changes and saved decisions.
// The caller serializes each update with the pipeline version it belongs to.
package resolution

import (
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/schema"
)

// Proposal states. Applied and superseded close an occurrence permanently.
const (
	Pending    = "pending"
	Blocked    = "blocked"
	Approved   = "approved"
	Rejected   = "rejected"
	Applied    = "applied"
	Superseded = "superseded"
)

// Entry is the projection for one tenant, pipeline, connection pair and resource.
type Entry struct {
	filament.SchemaReview
	Sequence, Opened int64
	Fingerprint      string
	Events           []filament.SchemaTransition
}

// reconcileMissing closes an absent diff only when the inspected shape
// proves the requested change landed. An empty diff alone proves nothing.
func (e *Entry) reconcileMissing(p *filament.SchemaTransition, prior filament.SchemaRevision, o Origin) bool {
	r := e.Revision
	// Keep the last applied decision visible to the waiting run across
	// clean checks. A new diff starts its own occurrence.
	if p.State == Applied {
		return p.Destination == r.Destination && len(r.Proposals) == 0 && (r.Outcome == "checked" || r.Outcome == "prepared")
	}
	if p.State == Superseded || p.State == Rejected {
		return false
	}
	if p.State == Approved && p.Destination == r.Destination {
		if p.Kind == "table" {
			if r.Inspected && r.Outcome == "checked" && len(r.Before.Fields) > 0 && len(r.Proposals) == 0 {
				e.move(p, Applied, o)
			}
			return true
		}
		if r.Inspected && (r.Outcome == "checked" || r.Outcome == "prepared") && verified(prior, r, *p) {
			e.move(p, Applied, o)
			return true
		}
	}
	e.move(p, Superseded, o)
	return false
}

// Origin identifies the fact or saved decision that caused the transition.
type Origin struct {
	Version           int64
	Actor, Run, Check string
}

func (e *Entry) move(p *filament.SchemaTransition, state string, o Origin) {
	if p.State == state {
		return
	}
	p.State, p.Version, p.Actor, p.RunID, p.CheckID, p.ChangedAt = state, o.Version, o.Actor, o.Run, o.Check, time.Now().UnixMilli()
	e.Events = append(e.Events, *p)
}

// Observe replaces only the physical changes covered by the new inspection.
// A replay of the opening fact can retry its notification.
func (e *Entry) Observe(r filament.SchemaRevision, seq int64, o Origin) (opened, write bool) {
	if seq <= e.Sequence {
		return seq == e.Opened && e.Fingerprint != "", false
	}
	if r.Outcome == "failed" {
		return false, false
	}
	prior := e.Revision
	e.Revision, e.Sequence, e.RunID, e.CheckID = r, seq, o.Run, o.Check
	next := make([]filament.SchemaTransition, 0, len(r.Proposals))
	seen := map[string]bool{}
	for _, change := range changes(r) {
		p := e.match(change)
		seen[p.ID] = true
		state := Pending
		switch {
		case !change.Allowed:
			state = Blocked
		case change.Decision == Approved:
			state = Approved
		case change.Decision == Rejected || p.State == Rejected:
			state = Rejected
		case p.State == Approved || r.Outcome == "prepared" || r.Outcome == "checked":
			state = Approved
		}
		e.move(&p, state, o)
		next = append(next, p)
	}
	for _, p := range e.Proposals {
		if !seen[p.ID] && e.reconcileMissing(&p, prior, o) {
			next = append(next, p)
		}
	}
	e.Proposals = next
	key := r.ReviewFingerprint()
	if !e.Pending() {
		key = ""
	}
	if key != e.Fingerprint {
		e.Opened = seq
	}
	e.Fingerprint = key
	return key != "" && e.Opened == seq, true
}

func changes(r filament.SchemaRevision) []schema.Proposal {
	if len(r.Proposals) > 0 {
		return r.Proposals
	}
	if r.Policy == "review" {
		return []schema.Proposal{{Kind: "table", Token: "table", Allowed: true}}
	}
	if r.ReviewFingerprint() != "" {
		return []schema.Proposal{{Kind: "schema", Token: r.ReviewFingerprint(), Allowed: r.Outcome != "blocked"}}
	}
	return nil
}

func (e *Entry) match(c schema.Proposal) filament.SchemaTransition {
	for _, p := range e.Proposals {
		if p.Token == c.Token && p.Destination == e.Revision.Destination && p.State != Applied && p.State != Superseded {
			return p
		}
	}
	return filament.SchemaTransition{ID: uuid.NewString(), Resource: e.Revision.Resource, Destination: e.Revision.Destination, Route: e.Route, Column: c.Column, Kind: c.Kind, Token: c.Token}
}

func verified(previous, current filament.SchemaRevision, p filament.SchemaTransition) bool {
	if p.Kind == "drop_field" {
		column := func(f rowmodel.Field) bool { return f.Name == p.Column }
		return len(current.Before.Fields) > 0 && slices.ContainsFunc(previous.Before.Fields, column) && !slices.ContainsFunc(current.Before.Fields, column)
	}
	for _, want := range previous.Landed.Fields {
		if want.Name != p.Column {
			continue
		}
		for _, got := range current.Before.Fields {
			if got.Name == want.Name && got.Logical == want.Logical && got.Length == want.Length && got.Precision == want.Precision && got.Scale == want.Scale && got.Resolution == want.Resolution && got.Nullable == want.Nullable {
				return true
			}
		}
	}
	return false
}

// Confirm runs only for a resource whose sink commit succeeded.
func (e *Entry) Confirm(seq int64, o Origin) bool {
	if seq <= e.Sequence || e.RunID != o.Run || e.Revision.Outcome != "prepared" {
		return false
	}
	for i, p := range e.Proposals {
		if p.State == Approved {
			e.move(&e.Proposals[i], Applied, o)
		}
	}
	e.Sequence = seq
	return len(e.Events) > 0
}

// Pending includes unsafe changes that need intervention.
func (e *Entry) Pending() bool {
	return slices.ContainsFunc(e.Proposals, func(p filament.SchemaTransition) bool { return p.State == Pending || p.State == Blocked })
}
