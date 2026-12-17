package runner

import (
	"context"
	"errors"
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/eventbus/inproc"
)

// streamCheckStore answers the read that decides whether a run may commit.
type streamCheckStore struct {
	filament.DataStore
	filament.ReplicationStreamStore

	stream filament.ReplicationStreamStatus
	err    error
}

func (s streamCheckStore) LoadReplicationStream(context.Context, string) (filament.ReplicationStream, error) {
	return filament.ReplicationStream{ID: "stream", Status: s.stream}, s.err
}

func streamSpec() filament.RunSpec {
	spec := ackTestSpec()
	spec.ReplicationStream = &filament.StreamRef{ID: "stream", Generation: 1}
	return spec
}

func TestConfirmReplicationStream(t *testing.T) {
	cdc := filament.IngestionPlan{RequiresCDC: true}
	for _, tt := range []struct {
		name    string
		store   streamCheckStore
		plan    filament.IngestionPlan
		refused bool
	}{
		{name: "active stream", plan: cdc},
		{name: "stream retired", store: streamCheckStore{stream: filament.ReplicationStreamRetired}, plan: cdc, refused: true},
		{name: "stream unreadable", store: streamCheckStore{err: errors.New("store is down")}, plan: cdc, refused: true},
		{name: "not a change read", store: streamCheckStore{stream: filament.ReplicationStreamRetired}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := confirmReplicationStream(t.Context(), Deps{DataStore: tt.store}, streamSpec(), tt.plan)
			if refused := err != nil; refused != tt.refused {
				t.Fatalf("err = %v, want refused: %v", err, tt.refused)
			}
		})
	}
}

// A pause commits for resume, which saves a position as completion does.
func TestPauseDoesNotCommitOnARetiredStream(t *testing.T) {
	for _, status := range []filament.ReplicationStreamStatus{filament.ReplicationStreamActive, filament.ReplicationStreamRetired} {
		sink := &controlledTestSink{}
		deps := Deps{DataStore: streamCheckStore{stream: status}}
		em := newEmitter(t.Context(), inproc.New(), nil, "tenant", "run")
		finishControlled(t.Context(), deps, streamSpec(), filament.IngestionPlan{RequiresCDC: true}, sink, em, []string{"users"}, controlPause)

		retired := status == filament.ReplicationStreamRetired
		if commits, aborts := sink.commits.Load(), sink.aborts.Load(); (commits == 0) != retired || (aborts == 1) != retired {
			t.Fatalf("status %v: %d commit(s), %d abort(s)", status, commits, aborts)
		}
	}
}
