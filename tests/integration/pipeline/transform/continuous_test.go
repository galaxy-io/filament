//go:build integration

package transform_test

// Postgres CDC → transform → Postgres as a continuous stream. A first attempt
// baselines the table and streams inserts, updates and deletes through one
// transform. A second attempt resumes the same stream from its certified
// position with a changed transform, which applies only to the changes it
// reads: rows the first attempt wrote keep their shape.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/galaxy-io/filament"
	pgsink "github.com/galaxy-io/filament/connectors/postgres/sink"
	pgsource "github.com/galaxy-io/filament/connectors/postgres/source"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/runner"
	"github.com/galaxy-io/filament/schema"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// streamStore is the slice of the stream runtime a continuous attempt uses. It
// keeps certified positions and epochs, so a later attempt resumes the stream.
type streamStore struct {
	filament.StreamRuntimeStore
	mu     sync.Mutex
	state  filament.StreamState
	epochs map[filament.EpochKey]filament.CommittedEpoch
}

// admit makes attempt the stream's live attempt for run.
func (s *streamStore) admit(attempt filament.AttemptRef, version string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Run = attempt.RunID
	s.state.PipelineVersionID = version
	s.state.Attempt = &filament.Attempt{Lease: filament.LeaseToken{Tenant: "tenant", Attempt: attempt}}
}

func (s *streamStore) LoadStreamState(context.Context, filament.StreamStateRequest) (filament.StreamState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.state
	state.CommittedPositions = s.state.CommittedPositions.Clone()
	state.Membership = maps.Clone(s.state.Membership)
	return state, nil
}

func (s *streamStore) RenewLease(_ context.Context, lease filament.LeaseToken, _ time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.Attempt == nil || s.state.Attempt.Lease != lease {
		return filament.ErrFenced
	}
	return nil
}

func (s *streamStore) EndAttempt(context.Context, filament.EndAttemptRequest) error { return nil }

func (s *streamStore) CommitEpoch(_ context.Context, commit filament.EpochCommit) (filament.CommittedEpoch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := commit.Certificate.Ref.Key()
	committed := filament.CommittedEpoch{Certificate: commit.Certificate, CommittedAt: time.Now()}
	s.epochs[key] = committed
	s.state.LastEpoch = &key
	if s.state.CommittedPositions == nil {
		s.state.CommittedPositions = filament.DomainPositions{}
	}
	maps.Copy(s.state.CommittedPositions, commit.Certificate.Coverage.Positions)
	return committed, nil
}

func (s *streamStore) GetEpoch(_ context.Context, lookup filament.EpochLookup) (filament.CommittedEpoch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if epoch, ok := s.epochs[lookup.Key]; ok {
		return epoch, nil
	}
	return filament.CommittedEpoch{}, filament.ErrNotFound
}

// person is a destination row as the transform shapes it.
type person struct {
	ID        int64
	Name, Tag string
}

func (p person) String() string { return fmt.Sprintf("%d:%s:%s", p.ID, p.Name, p.Tag) }

func TestContinuousCDCTransformToPostgres(t *testing.T) {
	pg := testcontainers.SharedPostgresCDC(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	exec := func(sql string) {
		t.Helper()
		if _, err := pg.Pool().Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE people (id bigint PRIMARY KEY, name text NOT NULL);
 ALTER TABLE people REPLICA IDENTITY FULL;
 INSERT INTO people VALUES (1, 'alice'), (2, 'bob'), (3, 'carol');`)

	namespace := "stream_" + uuid.NewString()[:8]
	streamID := "transform-" + uuid.NewString()[:8]
	sourceConfig := map[string]any{"dsn": pg.DSN(), "replication": "cdc", "max_conns": 1}
	sinkConfig := map[string]any{"dsn": pg.DSN(), "schema": namespace}
	plan, err := filament.PlanContinuousWrite(pgsource.New().Spec(), pgsink.New().Spec(), filament.WriteMerge)
	if err != nil {
		t.Fatal(err)
	}
	store := &streamStore{epochs: map[filament.EpochKey]filament.CommittedEpoch{}, state: filament.StreamState{
		Desired:            filament.StreamEnabled,
		MembershipRevision: 1,
		Membership:         map[string]filament.ReplicationStreamResourceStatus{"people": filament.ReplicationStreamResourceActive},
	}}

	config := func(token int64, transform string) runner.ContinuousConfig {
		ref := filament.AttemptRef{RunID: filament.RunID(fmt.Sprintf("run-%d", token)), ExecutionID: fmt.Sprintf("execution-%d", token), StreamID: streamID, Generation: 1, Token: token}
		version := fmt.Sprintf("version-%d", token)
		store.admit(ref, version)
		src := pgsource.New()
		spec := filament.RunSpec{
			Tenant: "tenant", Run: ref.RunID, PipelineVersionID: version, StreamAttempt: &ref,
			Source: filament.Ref{Connector: "postgres", Config: sourceConfig}, Sink: filament.Ref{Connector: "postgres", Config: sinkConfig},
			Resources:      []string{"people"},
			IngestionTypes: map[string]filament.IngestionType{"people": filament.IngestionCDCMerge},
			WritePolicies:  map[string]filament.WritePolicy{"people": plan.Policy},
			Options:        filament.RunOptions{Execution: filament.ExecutionContinuous},
			Transform:      transform,
		}
		return runner.ContinuousConfig{
			Enabled: true, Spec: spec, Store: store, Source: src, Sink: pgsink.New(),
			NewSink: func() (filament.Sink, error) { return pgsink.New(), nil },
			Codecs:  src, Boundary: filament.Boundary{MaxRecords: 100, MaxWait: 200 * time.Millisecond, MaxAge: 200 * time.Millisecond},
			LeaseTTL: 30 * time.Second, DrainTimeout: 10 * time.Second,
		}
	}
	// attempt runs one continuous attempt with transform until ready reports
	// the destination caught up, then shuts it down the way a worker drains.
	attempt := func(token int64, transform string, ready func([]person) bool) {
		t.Helper()
		cfg := config(token, transform)
		runCtx, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			done <- runner.RunContinuous(runCtx, cfg)
		}()
		defer func() {
			stop()
			if err := <-done; err != nil {
				t.Fatalf("attempt %d: %v", token, err)
			}
		}()
		for {
			rows, err := destination(ctx, pg, namespace)
			if err == nil && ready(rows) {
				return
			}
			select {
			case err := <-done:
				done <- err
				t.Fatalf("attempt %d ended before the destination caught up: %v (rows %v)", token, err, rows)
			case <-ctx.Done():
				t.Fatalf("attempt %d: destination never caught up: %v (rows %v)", token, err, rows)
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	want := func(expected ...person) func([]person) bool {
		return func(got []person) bool { return slices.Equal(got, expected) }
	}

	// The first attempt baselines the table, then streams changes made while it
	// runs. Each one passes through the transform, including the delete.
	v1 := `{"version":1,"resources":{"people":{"steps":[{"compute":{"name":{"upper":{"col":"name"}},"tag":"v1"}}]}}}`
	baseline := want(person{1, "ALICE", "v1"}, person{2, "BOB", "v1"}, person{3, "CAROL", "v1"})
	streamed := want(person{1, "ALICE", "v1"}, person{2, "BOBBY", "v1"}, person{4, "DAVE", "v1"})
	changed := false
	attempt(1, v1, func(rows []person) bool {
		if !changed && baseline(rows) {
			exec(`INSERT INTO people VALUES (4, 'dave');
 UPDATE people SET name = 'bobby' WHERE id = 2;
 DELETE FROM people WHERE id = 3;`)
			changed = true
		}
		return changed && streamed(rows)
	})

	// A changed transform applies going forward. The second attempt resumes
	// from the certified position. Rows it does not see keep the old shape.
	// On resume the planner sees the live required column. The delete's
	// non-key placeholders must still reach the merge sink.
	exec(`DELETE FROM people WHERE id = 4;
 INSERT INTO people VALUES (5, 'erin');
 UPDATE people SET name = 'alicia' WHERE id = 1;`)
	v2 := `{"version":1,"resources":{"people":{"steps":[{"compute":{"name":{"lower":{"col":"name"}},"tag":"v2"}}]}}}`
	attempt(2, v2, want(person{1, "alicia", "v2"}, person{2, "BOBBY", "v1"}, person{5, "erin", "v2"}))

	// A removed required column must block the attempt before any replacement
	// column or new row reaches the destination.
	table := pgx.Identifier{namespace, "people"}.Sanitize()
	exec("ALTER TABLE " + table + " ALTER COLUMN tag SET NOT NULL")
	v3 := strings.Replace(v2, `"tag"`, `"label"`, 1)
	checkCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	err = runner.RunContinuous(checkCtx, config(3, v3))
	if !errors.Is(err, schema.ErrBlocked) || !strings.Contains(err.Error(), "tag") {
		t.Fatalf("expected schema block for tag, got %v", err)
	}
	var added bool
	if err := pg.Pool().QueryRow(ctx, `SELECT EXISTS (SELECT FROM information_schema.columns WHERE table_schema=$1 AND table_name='people' AND column_name='label')`, namespace).Scan(&added); err != nil || added {
		t.Fatalf("replacement column added=%v err=%v", added, err)
	}
	// Once a default supplies the old column, new rows can use the new layout.
	exec("ALTER TABLE " + table + " ALTER COLUMN tag SET DEFAULT 'legacy'")
	exec("INSERT INTO people VALUES (6, 'frank')")
	attempt(4, v3, func(rows []person) bool { return len(rows) == 4 && rows[3] == (person{6, "frank", "legacy"}) })
	var label string
	if err := pg.Pool().QueryRow(ctx, "SELECT label FROM "+table+" WHERE id=6").Scan(&label); err != nil || label != "v2" {
		t.Fatalf("label=%q err=%v", label, err)
	}
}

// A non-CDC transform can add a required column to an already populated table.
func TestPostgresTransformRequiredAddition(t *testing.T) {
	pg := testcontainers.SharedPostgres(t)
	ctx := t.Context()
	ns := "stream_" + uuid.NewString()[:8]
	plan, err := filament.PlanContinuousWrite(filament.ConnectorSpec{Stream: &filament.StreamCapabilities{Input: filament.InputMessages, Delivery: filament.DeliveryReplayableAtLeastOnce}}, pgsink.New().Spec(), filament.WriteAppend)
	if err != nil {
		t.Fatal(err)
	}
	sink := pgsink.New()
	spec := filament.RunSpec{Run: "test", Transform: `{"version":1,"resources":{"events":{"steps":[{"compute":{"label":"new"}}]}}}`, Sink: filament.Ref{Config: map[string]any{"dsn": pg.DSN(), "schema": ns}}, Resources: []string{"events"}, WritePolicies: map[string]filament.WritePolicy{"events": plan.Policy}}
	if err := sink.Open(ctx, spec); err != nil {
		t.Fatal(err)
	}
	defer sink.Close(ctx)
	table := pgx.Identifier{ns, "events"}.Sanitize()
	if _, err := pg.Pool().Exec(ctx, "CREATE TABLE "+table+" (id bigint); INSERT INTO "+table+" VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	model := rowmodel.Schema{Resource: "events", Fields: []rowmodel.Field{{Name: "id", Logical: rowmodel.LogicalInt64}, {Name: "label", Logical: rowmodel.LogicalString}}}
	if err := sink.EnsureSchema(ctx, "events", model); !errors.Is(err, schema.ErrBlocked) || !strings.Contains(err.Error(), "label") {
		t.Fatalf("expected schema block for label, got %v", err)
	}
}

// destination reads the transformed rows in id order.
func destination(ctx context.Context, pg *testcontainers.PG, namespace string) ([]person, error) {
	rows, err := pg.Pool().Query(ctx, fmt.Sprintf(`SELECT id, name, tag FROM %s ORDER BY id`, pgx.Identifier{namespace, "people"}.Sanitize()))
	if err != nil {
		return nil, err
	}
	people, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (person, error) {
		var p person
		var tag *string
		if err := row.Scan(&p.ID, &p.Name, &tag); err != nil {
			return p, err
		}
		if tag == nil {
			return p, errors.New("tag is null")
		}
		p.Tag = *tag
		return p, nil
	})
	return people, err
}
