package runner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/streamkit"
)

// evidenceRecorder is a sink's evidence contract that records every resume and
// reports one numbered payload per epoch for resource.
type evidenceRecorder struct {
	resource string
	label    string
	format   string
	err      error
	// off keeps no evidence, as a sink whose config turns the contract off.
	off bool
	// none reports no entries, extra adds one for a resource the epoch did not
	// write, and size replaces the payload with that many bytes.
	none     bool
	extra    string
	size     int
	resumed  []map[string]filament.ResumedEvidence
	reported int
}

var _ filament.EvidenceSink = (*evidenceRecorder)(nil)

func (r *evidenceRecorder) KeepsEvidence() bool { return !r.off }

func (r *evidenceRecorder) ResumeEvidence(_ context.Context, certified map[string]filament.ResumedEvidence) error {
	r.resumed = append(r.resumed, certified)
	return nil
}

func (r *evidenceRecorder) Evidence() (map[string]filament.ReceiptEvidence, error) {
	if r.err != nil {
		return nil, r.err
	}
	r.reported++
	if r.none {
		return map[string]filament.ReceiptEvidence{}, nil
	}
	payload := fmt.Appendf(nil, "%s-%d", r.label, r.reported)
	if r.size > 0 {
		payload = make([]byte, r.size)
	}
	evidence := map[string]filament.ReceiptEvidence{r.resource: {Format: cmp.Or(r.format, "test"), Version: 1, Payload: payload}}
	if r.extra != "" {
		evidence[r.extra] = evidenceOf("extra")
	}
	return evidence, nil
}

type evidenceContinuousSink struct {
	continuousTestSink
	evidenceRecorder
}

type evidenceFiniteSink struct {
	finiteContinuousSink
	evidenceRecorder
}

func evidenceOf(payload string) filament.ReceiptEvidence {
	return filament.ReceiptEvidence{Format: "test", Version: 1, Payload: []byte(payload)}
}

func payloadOf(t *testing.T, evidence map[string]filament.ReceiptEvidence, resource string) string {
	t.Helper()
	e, ok := evidence[resource]
	if !ok {
		t.Fatalf("no evidence for %s in %+v", resource, evidence)
	}
	return string(e.Payload)
}

func resumedPayload(t *testing.T, resumed map[string]filament.ResumedEvidence, resource string) string {
	t.Helper()
	r, ok := resumed[resource]
	if !ok {
		t.Fatalf("no evidence for %s in %+v", resource, resumed)
	}
	return string(r.Evidence.Payload)
}

// Each Begin resumes from the evidence certified so far: the store's snapshot
// first, then each certified epoch's report. The certificate carries the
// report for the coming commit.
func TestContinuousCertifiesSinkEvidence(t *testing.T) {
	cfg, store, src, _ := continuousFixture(t)
	store.state.CommittedEvidence = map[string]filament.ReceiptEvidence{"events": evidenceOf("stored"), "removed": evidenceOf("removed")}
	sink := &evidenceContinuousSink{evidenceRecorder: evidenceRecorder{resource: "events", label: "epoch"}}
	cfg.Sink = sink
	if err := RunContinuous(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if src.ack != 2 || len(sink.resumed) != 2 {
		t.Fatalf("acks=%d resumes=%d", src.ack, len(sink.resumed))
	}
	if got := resumedPayload(t, sink.resumed[0], "events"); got != "stored" {
		t.Fatalf("first resume = %q, want the stored evidence", got)
	}
	if _, ok := sink.resumed[0]["removed"]; ok {
		t.Fatal("evidence of a resource the run does not write was handed over")
	}
	if got := resumedPayload(t, sink.resumed[1], "events"); got != "epoch-1" {
		t.Fatalf("second resume = %q, want the first epoch's evidence", got)
	}
	receipts := store.cert.Certificate.Receipts
	if len(receipts) != 1 || receipts[0].Evidence == nil || string(receipts[0].Evidence.Payload) != "epoch-2" {
		t.Fatalf("certified receipts = %+v, want the second epoch's evidence", receipts)
	}
}

// The sink keys evidence by the destination it writes, while the certificate
// keeps the source resource.
func TestContinuousMapsEvidenceToDestinations(t *testing.T) {
	cfg, store, _, _ := continuousFixture(t)
	policy := cfg.Spec.WritePolicies["events"]
	policy.DestinationResource = "landing_events"
	cfg.Spec.WritePolicies["events"] = policy
	store.state.CommittedEvidence = map[string]filament.ReceiptEvidence{"events": evidenceOf("stored")}
	sink := &evidenceContinuousSink{evidenceRecorder: evidenceRecorder{resource: "landing_events", label: "epoch"}}
	cfg.Sink = sink
	if err := RunContinuous(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if got := resumedPayload(t, sink.resumed[0], "landing_events"); got != "stored" {
		t.Fatalf("resume under destination name = %q", got)
	}
	receipts := store.cert.Certificate.Receipts
	if len(receipts) != 1 || receipts[0].Resource != "events" || receipts[0].Evidence == nil || string(receipts[0].Evidence.Payload) != "epoch-2" {
		t.Fatalf("certified receipts = %+v, want source resource events with epoch-2", receipts)
	}
}

// A single-write sink gets a fresh instance per boundary. Each instance is
// resumed with what the boundaries before it certified.
func TestContinuousResumesFreshSinksWithCertifiedEvidence(t *testing.T) {
	cfg, store, _, _ := continuousFixture(t)
	store.state.CommittedEvidence = map[string]filament.ReceiptEvidence{"events": evidenceOf("stored")}
	first := &evidenceFiniteSink{evidenceRecorder: evidenceRecorder{resource: "events", label: "first"}}
	second := &evidenceFiniteSink{evidenceRecorder: evidenceRecorder{resource: "events", label: "second"}}
	cfg.Sink = first
	cfg.NewSink = func() (filament.Sink, error) { return second, nil }
	if err := RunContinuous(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if len(first.resumed) != 1 || resumedPayload(t, first.resumed[0], "events") != "stored" || first.resumed[0]["events"].ThisAttempt {
		t.Fatalf("first instance resumes = %+v, want the stored evidence of an earlier attempt", first.resumed)
	}
	if len(second.resumed) != 1 || resumedPayload(t, second.resumed[0], "events") != "first-1" || !second.resumed[0]["events"].ThisAttempt {
		t.Fatalf("fresh instance resumes = %+v, want the first boundary's evidence, certified by this attempt", second.resumed)
	}
	receipts := store.cert.Certificate.Receipts
	if len(receipts) != 1 || receipts[0].Evidence == nil || string(receipts[0].Evidence.Payload) != "second-1" {
		t.Fatalf("certified receipts = %+v", receipts)
	}
}

// Evidence is gathered before Commit, so a sink that cannot report it, or
// reports an invalid value, fails the epoch before any destination effect is
// made durable or certified.
func TestContinuousEvidenceFailureStopsBeforeCommit(t *testing.T) {
	for name, recorder := range map[string]evidenceRecorder{
		"report error":         {resource: "events", err: errors.New("offset unknown")},
		"invalid evidence":     {resource: "events", format: "\xff"},
		"no entry for written": {resource: "events", none: true},
		"source name key":      {resource: "landing_events_source"},
		"unwritten resource":   {resource: "events", extra: "orders"},
		"oversized payload":    {resource: "events", size: maxEvidenceBytes + 1},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, store, src, _ := continuousFixture(t)
			sink := &evidenceContinuousSink{evidenceRecorder: recorder}
			cfg.Sink = sink
			if err := RunContinuous(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "sink evidence") {
				t.Fatalf("epoch with bad evidence: %v", err)
			}
			if sink.commits != 0 || store.cert != nil || src.ack != 0 {
				t.Fatalf("commits=%d cert=%v acks=%d", sink.commits, store.cert, src.ack)
			}
		})
	}
}

// A sink whose config keeps no evidence runs as a sink without the contract.
// Its epochs commit and certify without evidence, and neither method is
// called, on a reusable sink or on the fresh instances of a single-write one.
// The evidence stored before them is dropped, so turning evidence back on
// never resumes from a destination state those epochs moved past.
func TestContinuousSkipsSinkThatKeepsNoEvidence(t *testing.T) {
	recorder := evidenceRecorder{resource: "events", off: true, none: true}
	for name, sinks := range map[string]func() (filament.Sink, []*evidenceRecorder){
		"reusable": func() (filament.Sink, []*evidenceRecorder) {
			sink := &evidenceContinuousSink{evidenceRecorder: recorder}
			return sink, []*evidenceRecorder{&sink.evidenceRecorder}
		},
		"single write": func() (filament.Sink, []*evidenceRecorder) {
			sink := &evidenceFiniteSink{evidenceRecorder: recorder}
			return sink, []*evidenceRecorder{&sink.evidenceRecorder}
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, store, src, _ := continuousFixture(t)
			store.state.CommittedEvidence = map[string]filament.ReceiptEvidence{"events": evidenceOf("stored")}
			sink, recorders := sinks()
			cfg.Sink = sink
			if name == "single write" {
				fresh := &evidenceFiniteSink{evidenceRecorder: recorder}
				recorders = append(recorders, &fresh.evidenceRecorder)
				cfg.NewSink = func() (filament.Sink, error) { return fresh, nil }
			}
			if err := RunContinuous(context.Background(), cfg); err != nil {
				t.Fatal(err)
			}
			if src.ack != 2 {
				t.Fatalf("acks = %d, want 2", src.ack)
			}
			for i, r := range recorders {
				if len(r.resumed) != 0 || r.reported != 0 {
					t.Fatalf("sink %d: resumes=%d reports=%d, want none", i, len(r.resumed), r.reported)
				}
			}
			for _, receipt := range store.cert.Certificate.Receipts {
				if receipt.Evidence != nil {
					t.Fatalf("certified receipt %s carries evidence %+v", receipt.Resource, receipt.Evidence)
				}
			}
			// The epochs moved events without evidence, so what was stored
			// before them no longer says where the destination stands. A later
			// write that keeps evidence must start without it.
			if evidence, ok := store.state.CommittedEvidence["events"]; ok {
				t.Fatalf("store kept evidence %+v for events, written without evidence since", evidence)
			}
		})
	}
}

// A payload at the size limit is accepted.
func TestContinuousAcceptsEvidenceAtSizeLimit(t *testing.T) {
	cfg, store, _, _ := continuousFixture(t)
	cfg.MaxEpochs = 1
	cfg.Sink = &evidenceContinuousSink{evidenceRecorder: evidenceRecorder{resource: "events", size: maxEvidenceBytes}}
	if err := RunContinuous(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if got := len(store.cert.Certificate.Receipts[0].Evidence.Payload); got != maxEvidenceBytes {
		t.Fatalf("certified payload = %d bytes", got)
	}
}

// The case the contract exists for. The sink commits an epoch, the store then
// fails to certify it, and the next attempt replays that epoch. The replay
// resumes from the evidence certified before the lost epoch, not from what the
// failed attempt reported.
func TestContinuousReplayResumesFromCertifiedEvidence(t *testing.T) {
	cfg, store, _, _ := continuousFixture(t)
	cfg.MaxEpochs = 1
	certified := &evidenceContinuousSink{evidenceRecorder: evidenceRecorder{resource: "events", label: "certified"}}
	cfg.Sink = certified
	if err := RunContinuous(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	// Each attempt opens its own source session, as a new worker would.
	attempt := func() { cfg.Source = &continuousTestSource{store: store} }
	attempt()
	store.fail = true
	lost := &evidenceContinuousSink{evidenceRecorder: evidenceRecorder{resource: "events", label: "lost"}}
	cfg.Sink = lost
	if err := RunContinuous(context.Background(), cfg); err == nil || lost.commits != 1 {
		t.Fatalf("lost epoch: err=%v commits=%d, want a committed sink and a failed certification", err, lost.commits)
	}
	attempt()
	store.fail = false
	replay := &evidenceContinuousSink{evidenceRecorder: evidenceRecorder{resource: "events", label: "replay"}}
	cfg.Sink = replay
	if err := RunContinuous(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if got := resumedPayload(t, replay.resumed[0], "events"); got != "certified-1" {
		t.Fatalf("replay resumed from %q, want the evidence certified before the lost epoch", got)
	}
	if got := payloadOf(t, store.state.CommittedEvidence, "events"); got != "replay-1" {
		t.Fatalf("store evidence after replay = %q", got)
	}
}

// A replay repeats a resource's rows only from a source that declares a
// repeatable replay, past a resource's baseline, on a stream that has
// certified positions. Strict order alone is not enough.
func TestReplayRepeatsOnlyWhenTheSourceDeclaresIt(t *testing.T) {
	log := filament.DomainKey{Incarnation: "source", Domain: "log"}
	cursor := func(c streamkit.BaselineCursor) filament.Position {
		t.Helper()
		p, err := c.Position("baseline")
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	anchor := []byte(`{"lsn":"0/1"}`)
	positions := filament.DomainPositions{
		log:                                   {Codec: "opaque", Value: []byte("1")},
		streamkit.BaselineDomain(log, "done"): cursor(streamkit.BaselineCursor{Generation: 1, Seq: 3, Anchor: anchor, Done: true}),
		streamkit.BaselineDomain(log, "windowed"): cursor(streamkit.BaselineCursor{Generation: 1, Seq: 2, Anchor: anchor}),
		streamkit.BaselineDomain(log, "planned"):  cursor(streamkit.BaselineCursor{}),
	}
	active := filament.ReplicationStreamResourceActive
	membership := map[string]filament.ReplicationStreamResourceStatus{"log": active, "done": active, "windowed": active, "planned": active, "pending": filament.ReplicationStreamResourcePending}
	resources := []string{"log", "done", "windowed", "planned", "pending", "unknown"}
	strict := []filament.Ordering{filament.OrderingGlobalStrict, filament.OrderingTransaction}
	repeatable := filament.ConnectorSpec{Stream: &filament.StreamCapabilities{Ordering: strict, Replay: filament.ReplayRepeatable}}
	got := replayRepeats(repeatable, filament.StreamState{CommittedPositions: positions, Membership: membership}, resources)
	want := map[string]bool{"log": true, "done": true, "windowed": false, "planned": false, "pending": false, "unknown": false}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("repeats = %v, want %v", got, want)
	}
	for name, c := range map[string]struct {
		source filament.ConnectorSpec
		state  filament.StreamState
	}{
		"strict order without the promise": {filament.ConnectorSpec{Stream: &filament.StreamCapabilities{Ordering: strict}}, filament.StreamState{CommittedPositions: positions, Membership: membership}},
		"unordered source":                 {filament.ConnectorSpec{Stream: &filament.StreamCapabilities{Ordering: []filament.Ordering{filament.OrderingNone}}}, filament.StreamState{CommittedPositions: positions, Membership: membership}},
		"no stream":                        {filament.ConnectorSpec{}, filament.StreamState{CommittedPositions: positions, Membership: membership}},
		"fresh stream":                     {repeatable, filament.StreamState{Membership: membership}},
	} {
		if got := replayRepeats(c.source, c.state, resources); slices.Contains(slices.Collect(maps.Values(got)), true) {
			t.Fatalf("%s: repeats = %v, want none", name, got)
		}
	}
}

// The runner hands the bit over with the evidence. The same run from a source
// that makes no replay promise never repeats.
func TestContinuousResumesWithReplayRepeats(t *testing.T) {
	for _, replay := range []filament.ReplayGuarantee{filament.ReplayRepeatable, ""} {
		cfg, store, src, _ := continuousFixture(t)
		cfg.MaxEpochs = 1
		src.replay = replay
		store.state.CommittedPositions = filament.DomainPositions{{Incarnation: "source", Domain: "log"}: {Codec: "opaque", Value: []byte("1")}}
		store.state.Membership = map[string]filament.ReplicationStreamResourceStatus{"events": filament.ReplicationStreamResourceActive}
		store.state.CommittedEvidence = map[string]filament.ReceiptEvidence{"events": evidenceOf("stored")}
		sink := &evidenceContinuousSink{evidenceRecorder: evidenceRecorder{resource: "events", label: "epoch"}}
		cfg.Sink = sink
		if err := RunContinuous(context.Background(), cfg); err != nil {
			t.Fatal(err)
		}
		want := replay == filament.ReplayRepeatable
		if got := sink.resumed[0]["events"]; got.Repeats != want || string(got.Evidence.Payload) != "stored" {
			t.Fatalf("replay %q: resumed %+v, want repeats %v", replay, got, want)
		}
	}
}
