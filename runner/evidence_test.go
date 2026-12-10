package runner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/galaxy-io/filament"
)

// evidenceRecorder is a sink's evidence contract that records every resume and
// reports one numbered payload per epoch for resource.
type evidenceRecorder struct {
	resource string
	label    string
	format   string
	err      error
	// none reports no entries, extra adds one for a resource the epoch did not
	// write, and size replaces the payload with that many bytes.
	none     bool
	extra    string
	size     int
	resumed  []map[string]filament.ReceiptEvidence
	reported int
}

func (r *evidenceRecorder) ResumeEvidence(_ context.Context, certified map[string]filament.ReceiptEvidence) error {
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
	if got := payloadOf(t, sink.resumed[0], "events"); got != "stored" {
		t.Fatalf("first resume = %q, want the stored evidence", got)
	}
	if _, ok := sink.resumed[0]["removed"]; ok {
		t.Fatal("evidence of a resource the run does not write was handed over")
	}
	if got := payloadOf(t, sink.resumed[1], "events"); got != "epoch-1" {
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
	if got := payloadOf(t, sink.resumed[0], "landing_events"); got != "stored" {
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
	if len(first.resumed) != 1 || payloadOf(t, first.resumed[0], "events") != "stored" {
		t.Fatalf("first instance resumes = %+v", first.resumed)
	}
	if len(second.resumed) != 1 || payloadOf(t, second.resumed[0], "events") != "first-1" {
		t.Fatalf("fresh instance resumes = %+v, want the first boundary's evidence", second.resumed)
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
	if got := payloadOf(t, replay.resumed[0], "events"); got != "certified-1" {
		t.Fatalf("replay resumed from %q, want the evidence certified before the lost epoch", got)
	}
	if got := payloadOf(t, store.state.CommittedEvidence, "events"); got != "replay-1" {
		t.Fatalf("store evidence after replay = %q", got)
	}
}
