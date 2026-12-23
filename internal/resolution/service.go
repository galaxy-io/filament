package resolution

import (
	"context"
	"encoding/json"
	"fmt"
	"math"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/galaxy-io/filament"
	v1 "github.com/galaxy-io/filament/api/ingestion/v1"
)

// Repository is bound to a tenant, pipeline and transaction by the datastore.
type Repository interface {
	Get(filament.SchemaReview) (Entry, error)
	List(bool) ([]Entry, error)
	Save(Entry) error
}

// Fold applies one tenant- and version-checked fact.
func Fold(repo Repository, row filament.SchemaReview, seq uint64, version int64, confirm bool) (bool, error) {
	if seq > math.MaxInt64 || seq == 0 {
		return false, fmt.Errorf("invalid schema sequence")
	}
	if row.Route == "" || row.SourceID == "" || row.SinkID == "" {
		return false, nil
	}
	entry, err := repo.Get(row)
	if err != nil {
		return false, err
	}
	origin := Origin{Version: version, Run: row.RunID, Check: row.CheckID}
	var opened, write bool
	if confirm {
		write = entry.Confirm(int64(seq), origin)
	} else {
		opened, write = entry.Observe(row.Revision, int64(seq), origin)
	}
	if !write {
		return opened, nil
	}
	return opened, repo.Save(entry)
}

// PrepareVersion removes carried decisions before serializing the immutable graph.
func PrepareVersion(raw []byte, v *v1.PipelineVersion) (*v1.PipelineVersion, Graph, error) {
	previous := &v1.PipelineGraph{}
	if len(raw) > 0 {
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(raw, previous); err != nil {
			return nil, nil, err
		}
	}
	prior := Index(previous)
	v = proto.CloneOf(v)
	Index(v.Graph).clearCarried(prior)
	return v, prior, nil
}

// SaveVersion projects all affected decisions before the version becomes visible.
func SaveVersion(ctx context.Context, repo Repository, base string, previous Graph, v *v1.PipelineVersion, number int64) error {
	if err := CheckBase(ctx, base); err != nil {
		return err
	}
	rows, err := repo.List(false)
	if err != nil {
		return err
	}
	graph := Index(v.Graph)
	if err := graph.Validate(previous, rows); err != nil {
		return err
	}
	for _, row := range rows {
		edge := graph.Edge(row.SchemaReview)
		if prev := previous[row.Route]; edge != nil && prev != nil && graph[row.Route].namespace != prev.namespace {
			edge = nil
		}
		row.Decide(edge, Origin{Version: number, Actor: v.CreatedByUserId})
		if len(row.Events) > 0 {
			if err := repo.Save(row); err != nil {
				return err
			}
		}
	}
	return nil
}

// Decode restores an observation and its current proposal states.
func (e *Entry) Decode(snapshot, lifecycle, id string, check bool) error {
	if check {
		e.CheckID = id
	} else {
		e.RunID = id
	}
	if err := json.Unmarshal([]byte(snapshot), &e.Revision); err != nil {
		return err
	}
	return json.Unmarshal([]byte(lifecycle), &e.Proposals)
}

// Encode serializes the projection and immutable journal in the same format.
func (e Entry) Encode() (snapshot, lifecycle string, events []string, err error) {
	raw, err := json.Marshal(e.Revision)
	if err != nil {
		return "", "", nil, err
	}
	states, err := json.Marshal(e.Proposals)
	if err != nil {
		return "", "", nil, err
	}
	for _, event := range e.Events {
		data, err := json.Marshal(event)
		if err != nil {
			return "", "", nil, err
		}
		events = append(events, string(data))
	}
	return string(raw), string(states), events, nil
}

// History decodes the most recent transitions, newest first.
func History(rows []string) ([]filament.SchemaTransition, error) {
	out := make([]filament.SchemaTransition, len(rows))
	for i, raw := range rows {
		if err := json.Unmarshal([]byte(raw), &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}
