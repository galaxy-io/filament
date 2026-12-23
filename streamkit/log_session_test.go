package streamkit

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/internal/stream"
)

// fakeEvent is one log message: Begin, Row or Commit at a position, or a
// Skipped transaction, which has bytes and no rows, or a Keepalive, which says
// the log was read through a position.
type fakeEvent struct {
	kind byte
	pos  uint64
}

type fakeTransport struct {
	events    chan fakeEvent
	mu        sync.Mutex
	confirmed []string
	beats     int
	closed    bool
	fail      error
	// wait is how long Receive waits for an event, 10ms when zero.
	wait time.Duration
	// blocked makes Confirm wait for its context, and closes once it does.
	blocked chan struct{}
}

func (t *fakeTransport) Receive(ctx context.Context) (fakeEvent, bool, error) {
	select {
	case e := <-t.events:
		return e, true, nil
	case <-time.After(cmp.Or(t.wait, 10*time.Millisecond)):
		t.mu.Lock()
		defer t.mu.Unlock()
		return fakeEvent{}, false, t.fail
	case <-ctx.Done():
		return fakeEvent{}, false, ctx.Err()
	}
}

func (t *fakeTransport) Confirm(ctx context.Context, through filament.Position) error {
	if t.blocked != nil {
		close(t.blocked)
		<-ctx.Done()
		return ctx.Err()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.confirmed = append(t.confirmed, string(through.Value))
	return nil
}

func (t *fakeTransport) Heartbeat(context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.beats++
	return nil
}

func (t *fakeTransport) Close(context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	return nil
}

type fakeDecoder struct{ inTxn bool }

func (d *fakeDecoder) Decode(ctx context.Context, out filament.StreamRecordSink, e fakeEvent) (LogStep, error) {
	switch e.kind {
	case 'B':
		d.inTxn = true
		return LogStep{}, out.Control(ctx, filament.Control{Kind: filament.TxnBegin, Domain: logDomain, Position: logPos(e.pos), TxnID: "t"})
	case 'R':
		return LogStep{Rows: 1, Bytes: 10}, nil
	case 'S':
		return LogStep{Completed: logPos(e.pos), Bytes: 4096}, nil
	case 'K':
		return LogStep{Through: logPos(e.pos)}, nil
	case 'C':
		d.inTxn = false
		return LogStep{Completed: logPos(e.pos)}, out.Control(ctx, filament.Control{Kind: filament.TxnEnd, Domain: logDomain, Position: logPos(e.pos), TxnID: "t"})
	}
	return LogStep{}, nil
}

func (d *fakeDecoder) InTransaction() bool { return d.inTxn }

type controlLog struct {
	filament.StreamRecordSink
	controls []filament.Control
	// progressErr fails every ProgressBoundary.
	progressErr error
}

func (c *controlLog) Control(_ context.Context, control filament.Control) error {
	c.controls = append(c.controls, control)
	if control.Kind == filament.ProgressBoundary {
		return c.progressErr
	}
	return nil
}

var (
	logDomain   = filament.DomainKey{Incarnation: "i", Domain: "log"}
	otherDomain = filament.DomainKey{Incarnation: "i", Domain: "log/baseline/t"}
)

func logPos(n uint64) filament.Position {
	return filament.Position{Codec: "test.log", Value: []byte(strconv.FormatUint(n, 10))}
}

func newTestLogSession(t *testing.T, transport *fakeTransport, turn LogTurn, authority func(context.Context) error) *LogSession[fakeEvent] {
	t.Helper()
	return newHeadedLogSession(t, transport, turn, authority, filament.Position{})
}

func newHeadedLogSession(t *testing.T, transport *fakeTransport, turn LogTurn, authority func(context.Context) error, head filament.Position) *LogSession[fakeEvent] {
	t.Helper()
	return newPolledLogSession(t, transport, turn, authority, head, false)
}

func newPolledLogSession(t *testing.T, transport *fakeTransport, turn LogTurn, authority func(context.Context) error, head filament.Position, polled bool, mutate ...func(*LogSessionOptions[fakeEvent])) *LogSession[fakeEvent] {
	t.Helper()
	return startLogSession(t, transport, append([]func(*LogSessionOptions[fakeEvent]){func(o *LogSessionOptions[fakeEvent]) {
		o.Turn, o.Head, o.Polled = turn, head, polled
		if authority != nil {
			o.CheckAuthority = authority
		}
	}}, mutate...)...)
}

func testLogOptions(t *testing.T, transport LogTransport[fakeEvent], authority func(context.Context) error) LogSessionOptions[fakeEvent] {
	t.Helper()
	attempt := filament.AttemptRef{RunID: "run", ExecutionID: "exec", StreamID: "s", Generation: 1, Token: 1}
	if authority == nil {
		authority = func(context.Context) error { return nil }
	}
	lifecycle, err := stream.NewSourceLifecycle(attempt, authority)
	if err != nil {
		t.Fatal(err)
	}
	return LogSessionOptions[fakeEvent]{
		Name: "test", Domain: logDomain, Codec: Uint64Codec{}, Start: logPos(5), Confirmed: logPos(5),
		Lifecycle: lifecycle, CheckAuthority: authority, Transport: transport, Decoder: &fakeDecoder{},
		Activated: []string{"t"},
	}
}

func startLogSession(t *testing.T, transport LogTransport[fakeEvent], mutate ...func(*LogSessionOptions[fakeEvent])) *LogSession[fakeEvent] {
	t.Helper()
	opts := testLogOptions(t, transport, nil)
	for _, m := range mutate {
		m(&opts)
	}
	s, err := NewLogSession(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close(context.Background()) })
	return s
}

var quick = filament.Boundary{MaxRecords: 1, MaxWait: 50 * time.Millisecond}

// An epoch never cuts through a transaction, however far past its targets.
func TestLogSessionCutsBetweenTransactions(t *testing.T) {
	transport := &fakeTransport{events: make(chan fakeEvent, 16)}
	s := newTestLogSession(t, transport, nil, nil)
	transport.events <- fakeEvent{kind: 'B', pos: 10}
	transport.events <- fakeEvent{kind: 'R'}
	transport.events <- fakeEvent{kind: 'R'}
	go func() {
		time.Sleep(150 * time.Millisecond)
		transport.events <- fakeEvent{kind: 'C', pos: 12}
	}()
	out := &controlLog{}
	c, err := s.Read(t.Context(), out, quick)
	if err != nil {
		t.Fatal(err)
	}
	if string(c.Positions[logDomain].Value) != "12" || len(c.Activated) != 1 {
		t.Fatalf("coverage = %+v, want the commit and the activation", c)
	}
	last := out.controls[len(out.controls)-1]
	if last.Kind != filament.ProgressBoundary || string(last.Position.Value) != "12" {
		t.Fatalf("epoch must end with its progress boundary: %+v", out.controls)
	}
	if err := s.Acknowledge(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	if string(s.Position().Value) != "12" {
		t.Fatalf("position = %s", s.Position().Value)
	}
	// Nothing new: an idle read covers nothing, and activation was reported.
	idle, err := s.Read(t.Context(), out, quick)
	if err != nil || len(idle.Positions) != 0 {
		t.Fatalf("idle read = %+v %v", idle, err)
	}
	transport.events <- fakeEvent{kind: 'B', pos: 13}
	transport.events <- fakeEvent{kind: 'C', pos: 14}
	next, err := s.Read(t.Context(), out, quick)
	if err != nil || len(next.Activated) != 0 || string(next.Positions[logDomain].Value) != "14" {
		t.Fatalf("second epoch = %+v %v", next, err)
	}
	transport.mu.Lock()
	defer transport.mu.Unlock()
	if len(transport.confirmed) != 1 || transport.confirmed[0] != "12" || transport.beats == 0 {
		t.Fatalf("confirmed = %v beats = %d", transport.confirmed, transport.beats)
	}
}

func TestLogSessionAcknowledgeChecksAuthorityAndOrder(t *testing.T) {
	denied := errors.New("lease lost")
	var deny bool
	transport := &fakeTransport{events: make(chan fakeEvent, 16)}
	s := newTestLogSession(t, transport, nil, func(context.Context) error {
		if deny {
			return denied
		}
		return nil
	})
	transport.events <- fakeEvent{kind: 'B', pos: 10}
	transport.events <- fakeEvent{kind: 'C', pos: 11}
	c, err := s.Read(t.Context(), &controlLog{}, quick)
	if err != nil {
		t.Fatal(err)
	}
	deny = true
	if err := s.Acknowledge(t.Context(), c); !errors.Is(err, denied) {
		t.Fatalf("acknowledge without authority = %v", err)
	}
	transport.mu.Lock()
	defer transport.mu.Unlock()
	if len(transport.confirmed) != 0 {
		t.Fatalf("confirmed without authority: %v", transport.confirmed)
	}
}

func TestLogSessionRejectsRegressedAcknowledgement(t *testing.T) {
	transport := &fakeTransport{events: make(chan fakeEvent, 16)}
	s := newTestLogSession(t, transport, nil, nil)
	req := logAck{ctx: t.Context(), through: logPos(4), done: make(chan error, 1)}
	if err := s.confirm(t.Context(), req); err == nil {
		t.Fatal("confirmed a position behind the slot")
	}
}

type fakeTurn struct {
	turns  int
	at     []string
	closed bool
	drop   bool
}

func (f *fakeTurn) Turn(_ context.Context, _ filament.StreamRecordSink, at filament.Position) (filament.Coverage, bool, error) {
	f.turns++
	f.at = append(f.at, string(at.Value))
	if f.turns > 1 {
		return filament.Coverage{}, false, nil
	}
	c := filament.Coverage{Positions: filament.DomainPositions{logDomain: at, otherDomain: logPos(1)}}
	if f.drop {
		delete(c.Positions, logDomain)
	}
	return c, true, nil
}

func (f *fakeTurn) Close(context.Context) { f.closed = true }

// A turn's epoch closes like a log epoch, with a boundary for each domain.
func TestLogSessionTurn(t *testing.T) {
	transport := &fakeTransport{events: make(chan fakeEvent, 16)}
	turn := &fakeTurn{}
	s := newTestLogSession(t, transport, turn, nil)
	out := &controlLog{}
	c, err := s.Read(t.Context(), out, quick)
	if err != nil || len(c.Positions) != 2 || turn.at[0] != "5" {
		t.Fatalf("turn epoch = %+v %v at=%v", c, err, turn.at)
	}
	boundaries := 0
	for _, control := range out.controls {
		if control.Kind == filament.ProgressBoundary {
			boundaries++
		}
	}
	if boundaries != 2 {
		t.Fatalf("boundaries = %d, want one per domain", boundaries)
	}
	if err := s.Acknowledge(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	transport.mu.Lock()
	defer transport.mu.Unlock()
	if !turn.closed || !transport.closed {
		t.Fatalf("close: turn=%v transport=%v", turn.closed, transport.closed)
	}
}

func TestLogSessionTurnMustCoverTheLog(t *testing.T) {
	s := newTestLogSession(t, &fakeTransport{events: make(chan fakeEvent)}, &fakeTurn{drop: true}, nil)
	if _, err := s.Read(t.Context(), &controlLog{}, quick); err == nil {
		t.Fatal("accepted a turn without the log position")
	}
}

func TestLogSessionSurfacesTransportFailure(t *testing.T) {
	broken := errors.New("connection reset")
	transport := &fakeTransport{events: make(chan fakeEvent), fail: broken}
	s := newTestLogSession(t, transport, nil, nil)
	_, err := s.Read(t.Context(), &controlLog{}, filament.Boundary{MaxRecords: 1, MaxWait: time.Second})
	if !errors.Is(err, broken) {
		t.Fatalf("read = %v, want the transport failure", err)
	}
}

// A draining run stops once a log read is idle or reaches the head, and the
// turn has nothing pending.
func TestLogSessionCaughtUp(t *testing.T) {
	transport := &fakeTransport{events: make(chan fakeEvent, 16)}
	s := newTestLogSession(t, transport, nil, nil)
	if s.CaughtUp() {
		t.Fatal("caught up before reading")
	}
	out := &controlLog{}
	transport.events <- fakeEvent{kind: 'B', pos: 10}
	transport.events <- fakeEvent{kind: 'C', pos: 11}
	c, err := s.Read(t.Context(), out, quick)
	if err != nil || s.CaughtUp() {
		t.Fatalf("a read that found work is not caught up: %v", err)
	}
	if err := s.Acknowledge(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Read(t.Context(), out, quick); err != nil || !s.CaughtUp() {
		t.Fatalf("an idle read is caught up: %v", err)
	}

	busy := &fakeTransport{events: make(chan fakeEvent, 16)}
	headed := newHeadedLogSession(t, busy, nil, nil, logPos(14))
	busy.events <- fakeEvent{kind: 'B', pos: 12}
	busy.events <- fakeEvent{kind: 'C', pos: 13}
	c, err = headed.Read(t.Context(), out, quick)
	if err != nil || headed.CaughtUp() {
		t.Fatalf("short of the head: %v", err)
	}
	if err := headed.Acknowledge(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	busy.events <- fakeEvent{kind: 'B', pos: 14}
	busy.events <- fakeEvent{kind: 'C', pos: 15}
	if _, err := headed.Read(t.Context(), out, quick); err != nil || !headed.CaughtUp() {
		t.Fatalf("past the head: %v", err)
	}

	pending := &pendingTurn{fakeTurn: fakeTurn{}, pending: true}
	held := newTestLogSession(t, &fakeTransport{events: make(chan fakeEvent)}, pending, nil)
	c, err = held.Read(t.Context(), out, quick)
	if err != nil {
		t.Fatal(err)
	}
	if err := held.Acknowledge(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	if _, err := held.Read(t.Context(), out, quick); err != nil || held.CaughtUp() {
		t.Fatalf("a pending turn holds the drain open: %v", err)
	}
	// That read yielded to the turn. The next one waits the log out.
	if _, err := held.Read(t.Context(), out, quick); err != nil || held.CaughtUp() {
		t.Fatalf("a pending turn holds an idle drain open: %v", err)
	}
	pending.pending = false
	if !held.CaughtUp() {
		t.Fatal("idle with nothing pending is caught up")
	}
}

type pendingTurn struct {
	fakeTurn
	pending bool
}

func (p *pendingTurn) Pending() bool { return p.pending }

// A polled log is caught up only at its head: an idle read may just be
// waiting for the next poll. A session that starts at its head is caught up.
func TestLogSessionPolledCatchesUpAtHead(t *testing.T) {
	if s := newPolledLogSession(t, &fakeTransport{events: make(chan fakeEvent)}, nil, nil, logPos(5), true); !s.CaughtUp() {
		t.Fatal("a session at its head is caught up")
	}
	transport := &fakeTransport{events: make(chan fakeEvent, 16)}
	s := newPolledLogSession(t, transport, nil, nil, logPos(9), true)
	out := &controlLog{}
	if _, err := s.Read(t.Context(), out, quick); err != nil || s.CaughtUp() {
		t.Fatalf("an idle polled read is not caught up: %v", err)
	}
	transport.events <- fakeEvent{kind: 'B', pos: 8}
	transport.events <- fakeEvent{kind: 'C', pos: 9}
	if _, err := s.Read(t.Context(), out, quick); err != nil || !s.CaughtUp() {
		t.Fatalf("at the head: %v", err)
	}
}

// A keepalive at the head proves the log was read that far without a
// transaction ending there. It is not progress to report, and one inside a
// transaction proves nothing about the transaction.
func TestLogSessionKeepaliveReachesHead(t *testing.T) {
	transport := &fakeTransport{events: make(chan fakeEvent, 16)}
	s := newPolledLogSession(t, transport, nil, nil, logPos(9), true)
	transport.events <- fakeEvent{kind: 'K', pos: 8}
	if c, err := s.Read(t.Context(), &controlLog{}, quick); err != nil || len(c.Positions) != 0 || s.CaughtUp() {
		t.Fatalf("short of the head = %v %v caughtUp=%t", c.Positions, err, s.CaughtUp())
	}
	for _, e := range []fakeEvent{{kind: 'B', pos: 6}, {kind: 'K', pos: 9}, {kind: 'C', pos: 7}} {
		transport.events <- e
	}
	c, err := s.Read(t.Context(), &controlLog{}, quick)
	if err != nil || string(c.Positions[logDomain].Value) != "7" || s.CaughtUp() {
		t.Fatalf("inside a transaction = %v %v caughtUp=%t", c.Positions, err, s.CaughtUp())
	}
	if err := s.Acknowledge(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	transport.events <- fakeEvent{kind: 'K', pos: 9}
	if c, err := s.Read(t.Context(), &controlLog{}, quick); err != nil || len(c.Positions) != 0 || !s.CaughtUp() {
		t.Fatalf("at the head = %v %v caughtUp=%t", c.Positions, err, s.CaughtUp())
	}
}

// A fresh stream's first idle read certifies where it started, once, so the
// next run resumes there instead of at the log's end by then.
func TestLogSessionFreshIdleReadCertifiesStart(t *testing.T) {
	transport := &fakeTransport{events: make(chan fakeEvent, 16)}
	s := newPolledLogSession(t, transport, nil, nil, filament.Position{}, false, func(o *LogSessionOptions[fakeEvent]) { o.Fresh = true })
	out := &controlLog{}
	c, err := s.Read(t.Context(), out, quick)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Positions[logDomain]; got.Codec == "" || string(got.Value) != string(logPos(5).Value) {
		t.Fatalf("fresh idle read covered %v, want the start", c.Positions)
	}
	if !slices.Equal(c.Activated, []string{"t"}) {
		t.Fatalf("activated = %v, want the session's members", c.Activated)
	}
	if !s.CaughtUp() {
		t.Fatal("an idle fresh read is caught up")
	}
	if err := s.Acknowledge(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	c, err = s.Read(t.Context(), out, quick)
	if err != nil || len(c.Positions) != 0 {
		t.Fatalf("a later idle read covers nothing: %v %v", c.Positions, err)
	}
}

// A read that runs out of time proves nothing about events it has not
// decoded, or about a transport that has not answered yet.
func TestLogSessionDeadlineIsNotIdle(t *testing.T) {
	expired := filament.Boundary{MaxRecords: 1, MaxWait: time.Nanosecond}
	transport := &fakeTransport{events: make(chan fakeEvent, 16)}
	s := newTestLogSession(t, transport, nil, nil)
	waitFor(t, func() bool { return s.quiet.Load() == 0 })
	transport.events <- fakeEvent{kind: 'B', pos: 10}
	transport.events <- fakeEvent{kind: 'C', pos: 11}
	waitFor(t, func() bool { return s.received.Load() == 2 })
	if c, err := s.Read(t.Context(), &controlLog{}, expired); err != nil || len(c.Positions) != 0 || s.CaughtUp() {
		t.Fatalf("read with a transaction waiting = %+v %v caughtUp=%t", c, err, s.CaughtUp())
	}
	c, err := s.Read(t.Context(), &controlLog{}, quick)
	if err != nil || string(c.Positions[logDomain].Value) != "11" {
		t.Fatalf("next read = %+v %v", c, err)
	}

	silent := newTestLogSession(t, &fakeTransport{events: make(chan fakeEvent), wait: time.Hour}, nil, nil)
	if _, err := silent.Read(t.Context(), &controlLog{}, quick); err != nil || silent.CaughtUp() {
		t.Fatalf("caught up before the transport answered: %v", err)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("condition never held")
		}
	}
}

// Once a fresh stream reports a transaction, an idle read has nothing to add.
func TestLogSessionFreshEndsWithFirstReport(t *testing.T) {
	transport := &fakeTransport{events: make(chan fakeEvent, 16)}
	s := newPolledLogSession(t, transport, nil, nil, filament.Position{}, false, func(o *LogSessionOptions[fakeEvent]) { o.Fresh = true })
	transport.events <- fakeEvent{kind: 'B', pos: 10}
	transport.events <- fakeEvent{kind: 'R'}
	transport.events <- fakeEvent{kind: 'C', pos: 12}
	c, err := s.Read(t.Context(), &controlLog{}, filament.Boundary{MaxRecords: 1, MaxWait: 5 * time.Second})
	if err != nil || string(c.Positions[logDomain].Value) != "12" {
		t.Fatalf("first read = %+v %v", c, err)
	}
	if err := s.Acknowledge(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	if c, err := s.Read(t.Context(), &controlLog{}, quick); err != nil || len(c.Positions) != 0 {
		t.Fatalf("idle read = %+v %v, want nothing", c, err)
	}
}

// Bytes count toward the boundary without rows.
func TestLogSessionCountsBytesWithoutRows(t *testing.T) {
	transport := &fakeTransport{events: make(chan fakeEvent, 16)}
	s := newTestLogSession(t, transport, nil, nil)
	transport.events <- fakeEvent{kind: 'S', pos: 12}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c, err := s.Read(ctx, &controlLog{}, filament.Boundary{MaxRecords: 100, MaxBytes: 1024, MaxWait: time.Hour})
	if err != nil || string(c.Positions[logDomain].Value) != "12" {
		t.Fatalf("read = %+v %v, want a cut at the byte target", c, err)
	}
}

func TestLogSessionPositionFollowsTheReport(t *testing.T) {
	rejected := errors.New("sink rejected the boundary")
	transport := &fakeTransport{events: make(chan fakeEvent, 16)}
	s := newTestLogSession(t, transport, nil, nil)
	transport.events <- fakeEvent{kind: 'S', pos: 12}
	if _, err := s.Read(t.Context(), &controlLog{progressErr: rejected}, quick); !errors.Is(err, rejected) {
		t.Fatalf("read = %v, want %v", err, rejected)
	}
	if got := string(s.Position().Value); got != "5" {
		t.Fatalf("position = %s, want the last reported one", got)
	}
}

// An acknowledgement the pump answered stands, whatever ended the pump after.
func TestLogSessionReplyOutlivesThePump(t *testing.T) {
	s := &LogSession[fakeEvent]{done: make(chan struct{}), pumpErr: errors.New("connection reset")}
	close(s.done)
	for range 100 {
		request := logAck{done: make(chan error, 1)}
		request.done <- nil
		if err := s.reply(t.Context(), request); err != nil {
			t.Fatalf("reply = %v, want the confirmation", err)
		}
	}
	if err := s.reply(t.Context(), logAck{done: make(chan error, 1)}); !errors.Is(err, s.pumpErr) {
		t.Fatalf("unanswered reply = %v", err)
	}
}

// Ending the session cancels a confirmation blocked for a caller that never
// gives up, so the transport is still closed.
func TestLogSessionEndCancelsConfirm(t *testing.T) {
	transport := &fakeTransport{events: make(chan fakeEvent, 16), blocked: make(chan struct{})}
	s := newTestLogSession(t, transport, nil, nil)
	transport.events <- fakeEvent{kind: 'S', pos: 12}
	c, err := s.Read(t.Context(), &controlLog{}, quick)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		<-transport.blocked
		s.cancel()
	}()
	if err := s.Acknowledge(context.Background(), c); !errors.Is(err, context.Canceled) {
		t.Fatalf("acknowledge = %v, want canceled", err)
	}
	if err := s.Close(t.Context()); err != nil {
		t.Fatalf("close = %v", err)
	}
	transport.mu.Lock()
	defer transport.mu.Unlock()
	if !transport.closed {
		t.Fatal("the transport was left open")
	}
}

// gatedTransport has no events, and once gated does not answer either.
type gatedTransport struct {
	fakeTransport
	gate    atomic.Pointer[chan struct{}]
	waiting chan struct{}
}

func (t *gatedTransport) Receive(ctx context.Context) (fakeEvent, bool, error) {
	gate := t.gate.Load()
	if gate == nil {
		return t.fakeTransport.Receive(ctx)
	}
	t.waiting <- struct{}{}
	select {
	case <-*gate:
		t.gate.Store(nil)
		return fakeEvent{}, false, nil
	case <-ctx.Done():
		return fakeEvent{}, false, ctx.Err()
	}
}

// gatingTurn gates the transport during its turn.
type gatingTurn struct {
	fakeTurn
	transport *gatedTransport
	gate      chan struct{}
}

func (g *gatingTurn) Turn(ctx context.Context, out filament.StreamRecordSink, at filament.Position) (filament.Coverage, bool, error) {
	g.transport.gate.Store(&g.gate)
	<-g.transport.waiting
	return g.fakeTurn.Turn(ctx, out, at)
}

// A log found quiet before a turn may have moved during it, so the transport
// must come up empty again before the log counts as read through.
func TestLogSessionTurnOutdatesQuietLog(t *testing.T) {
	transport := &gatedTransport{fakeTransport: fakeTransport{events: make(chan fakeEvent)}, waiting: make(chan struct{})}
	turn := &gatingTurn{transport: transport, gate: make(chan struct{})}
	s := startLogSession(t, transport, func(o *LogSessionOptions[fakeEvent]) { o.Turn = turn })
	waitFor(t, s.drained)
	if _, err := s.Read(t.Context(), &controlLog{}, quick); err != nil {
		t.Fatal(err)
	}
	if s.drained() {
		t.Fatal("a quiet log from before the turn still counts")
	}
	close(turn.gate)
	waitFor(t, s.drained)
}

// A session that cannot open leaves the transport to its caller, untouched.
func TestNewLogSessionFailureLeavesTheTransport(t *testing.T) {
	transport := &fakeTransport{events: make(chan fakeEvent)}
	opts := testLogOptions(t, transport, nil)
	opts.Head = filament.Position{Codec: "test.log", Value: []byte("not a number")}
	s, err := NewLogSession(t.Context(), opts)
	if err == nil || s != nil {
		t.Fatalf("session = %v %v, want an error", s, err)
	}
	transport.mu.Lock()
	defer transport.mu.Unlock()
	if transport.closed || transport.beats != 0 {
		t.Fatalf("closed=%t beats=%d, want neither", transport.closed, transport.beats)
	}
}

// sinkInterval is a boundary like a sink that commits every minute asks for.
var sinkInterval = filament.Boundary{MaxRecords: 1_000_000, MaxWait: time.Minute, MaxAge: time.Minute}

// alternating has no MaxAge, so the log is due after every window.
var alternating = filament.Boundary{MaxRecords: 1_000_000, MaxWait: time.Minute}

// readEpoch reads one epoch and acknowledges what it covers.
func readEpoch(t *testing.T, s *LogSession[fakeEvent], b filament.Boundary) filament.Coverage {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	c, err := s.Read(ctx, &controlLog{}, b)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Positions) == 0 {
		return c
	}
	if err := s.Acknowledge(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	return c
}

// A quiet log does not hold back the next window, for the sink's interval or
// for the share a busy log gets.
func TestLogSessionQuietLogYieldsToWindows(t *testing.T) {
	b := newTestBaselines(&fakeReader{windows: 5}, BaselineTable{Name: "t"})
	s := newTestLogSession(t, &fakeTransport{events: make(chan fakeEvent)}, b, nil)
	began := time.Now()
	for b.Pending() {
		readEpoch(t, s, alternating)
	}
	if took := time.Since(began); took >= minLogShare {
		t.Fatalf("5 windows beside a quiet log took %v", took)
	}
}

// A read that yields lands what the log holds, whole transactions only, and
// ends once the log goes quiet after them.
func TestLogSessionYieldsBetweenTransactions(t *testing.T) {
	transport := &fakeTransport{events: make(chan fakeEvent, 16)}
	s := newTestLogSession(t, transport, newTestBaselines(&fakeReader{windows: 5}, BaselineTable{Name: "t"}), nil)
	readEpoch(t, s, alternating)
	transport.events <- fakeEvent{kind: 'B', pos: 10}
	transport.events <- fakeEvent{kind: 'R', pos: 10}
	waitFor(t, func() bool { return s.received.Load() == 2 })
	time.AfterFunc(100*time.Millisecond, func() { transport.events <- fakeEvent{kind: 'C', pos: 11} })
	began := time.Now()
	if c := readEpoch(t, s, alternating); string(c.Positions[logDomain].Value) != "11" {
		t.Fatalf("read covered %v, want the transaction's end", c.Positions)
	}
	if took := time.Since(began); took >= minLogShare {
		t.Fatalf("the read took %v after the log went quiet", took)
	}
}

// A log that never goes quiet still yields, after its share.
func TestLogSessionBusyLogYieldsToWindows(t *testing.T) {
	transport := &fakeTransport{events: make(chan fakeEvent), wait: time.Hour}
	s := newTestLogSession(t, transport, newTestBaselines(&fakeReader{windows: 5}, BaselineTable{Name: "t"}), nil)
	go transport.keepBusy(t.Context())
	readEpoch(t, s, alternating)
	if c := readEpoch(t, s, alternating); len(c.Positions) != 1 {
		t.Fatalf("log read covered %v", c.Positions)
	}
}

// keepBusy sends a transaction of one row every millisecond.
func (f *fakeTransport) keepBusy(ctx context.Context) {
	for pos := uint64(10); ; pos += 2 {
		for _, e := range []fakeEvent{{kind: 'B', pos: pos}, {kind: 'R'}, {kind: 'C', pos: pos + 1}} {
			select {
			case f.events <- e:
			case <-ctx.Done():
				return
			}
		}
		time.Sleep(time.Millisecond)
	}
}

func TestLogSessionShare(t *testing.T) {
	turn := &pendingTurn{pending: true}
	s := newTestLogSession(t, &fakeTransport{events: make(chan fakeEvent)}, turn, nil)
	if b, yields, err := s.share(t.Context(), sinkInterval); err != nil || yields || b != sinkInterval {
		t.Fatalf("a read after no turn = %+v %t %v, want the boundary", b, yields, err)
	}
	for name, tc := range map[string]struct {
		took, maxAge, least, most time.Duration
	}{
		"short turn":          {0, time.Minute, minLogShare / 2, minLogShare},
		"long turn":           {20 * time.Second, time.Minute, 19 * time.Second, 30 * time.Second},
		"within the limit":    {time.Hour, time.Minute, time.Minute, time.Minute},
		"no limit of its own": {20 * time.Second, 0, 19 * time.Second, 30 * time.Second},
	} {
		s.pace = logPace{turned: time.Now().Add(-tc.took)}
		b, yields, err := s.share(t.Context(), filament.Boundary{MaxRecords: 1, MaxWait: time.Minute, MaxAge: tc.maxAge})
		if err != nil || !yields || b.MaxAge < tc.least || b.MaxAge > tc.most {
			t.Fatalf("%s: share = %v %t %v, want %v to %v", name, b.MaxAge, yields, err, tc.least, tc.most)
		}
	}
	turn.pending = false
	s.pace = logPace{turned: time.Now()}
	if b, yields, err := s.share(t.Context(), sinkInterval); err != nil || yields || b != sinkInterval {
		t.Fatalf("a read after the last turn = %+v %t %v, want the boundary", b, yields, err)
	}
}

// Windows run on until the boundary's MaxAge has passed, so the log commits no
// more often than the sink asks for.
func TestLogSessionReadsTheLogAtTheSinksRate(t *testing.T) {
	for name, tc := range map[string]struct {
		maxAge time.Duration
		logs   bool
	}{"sink interval": {time.Minute, false}, "no interval": {0, true}} {
		transport := &fakeTransport{events: make(chan fakeEvent, 16)}
		b := newTestBaselines(&fakeReader{windows: 5}, BaselineTable{Name: "t"})
		s := newTestLogSession(t, transport, b, nil)
		transport.events <- fakeEvent{kind: 'B', pos: 10}
		transport.events <- fakeEvent{kind: 'C', pos: 11}
		logs := 0
		for b.Pending() {
			if c := readEpoch(t, s, filament.Boundary{MaxRecords: 100, MaxWait: time.Minute, MaxAge: tc.maxAge}); len(c.Positions) == 1 {
				logs++
			}
		}
		if (logs > 0) != tc.logs {
			t.Fatalf("%s: %d log epochs between 5 windows", name, logs)
		}
	}
}

// A share that runs out while an epoch commits leaves the next read to the
// windows. One with time left goes on.
func TestLogSessionShareRunsOutBetweenReads(t *testing.T) {
	for name, tc := range map[string]struct {
		passed  time.Duration
		domains int
	}{"time left": {0, 1}, "ran out": {time.Hour, 2}} {
		t.Run(name, func(t *testing.T) {
			transport := &fakeTransport{events: make(chan fakeEvent), wait: time.Hour}
			go transport.keepBusy(t.Context())
			s := newTestLogSession(t, transport, newTestBaselines(&fakeReader{windows: 5}, BaselineTable{Name: "t"}), nil)
			each := filament.Boundary{MaxRecords: 1, MaxWait: time.Minute}
			readEpoch(t, s, each)
			if c := readEpoch(t, s, each); len(c.Positions) != 1 {
				t.Fatalf("the log's read covered %v", c.Positions)
			}
			s.pace.share = time.Minute
			s.pace.from = time.Now().Add(-tc.passed)
			if c := readEpoch(t, s, each); len(c.Positions) != tc.domains {
				t.Fatalf("the next read covered %v, want %d domains", c.Positions, tc.domains)
			}
		})
	}
}

// A log already read to where it stands gives its read back at once, and
// leaves later transactions for its next share.
func TestLogSessionAlreadyAtTheCurrentHead(t *testing.T) {
	transport := &fakeTransport{events: make(chan fakeEvent), wait: time.Hour}
	go transport.keepBusy(t.Context())
	b := newTestBaselines(&fakeReader{windows: 5}, BaselineTable{Name: "t"})
	s := newPolledLogSession(t, transport, b, nil, filament.Position{}, true, func(o *LogSessionOptions[fakeEvent]) {
		o.CurrentHead = func(context.Context) (filament.Position, error) { return logPos(5), nil }
	})
	var domains []int
	for range 3 {
		domains = append(domains, len(readEpoch(t, s, alternating).Positions))
	}
	if !slices.Equal(domains, []int{2, 0, 2}) || s.consumed != 0 {
		t.Fatalf("epochs covered %v domains and %d events, want a window, nothing, a window", domains, s.consumed)
	}
}

// Between windows a log that never goes quiet is read to where it stood, over
// as many epochs as that takes, and no further.
func TestLogSessionReadsToTheCurrentHead(t *testing.T) {
	transport := &fakeTransport{events: make(chan fakeEvent), wait: time.Hour}
	go transport.keepBusy(t.Context())
	b := newTestBaselines(&fakeReader{windows: 5}, BaselineTable{Name: "t"})
	s := newPolledLogSession(t, transport, b, nil, filament.Position{}, true, func(o *LogSessionOptions[fakeEvent]) {
		o.CurrentHead = func(context.Context) (filament.Position, error) { return logPos(15), nil }
	})
	each := filament.Boundary{MaxRecords: 1, MaxWait: time.Minute}
	began := time.Now()
	var got []string
	for range 5 {
		c := readEpoch(t, s, each)
		got = append(got, fmt.Sprintf("%d %s", len(c.Positions), c.Positions[logDomain].Value))
	}
	if want := []string{"2 5", "1 11", "1 13", "1 15", "2 15"}; !slices.Equal(got, want) {
		t.Fatalf("epochs = %v, want %v", got, want)
	}
	if took := time.Since(began); took >= minLogShare {
		t.Fatalf("reading to the head took %v", took)
	}
}

// A read that yields proves nothing about the log, so a table that rejoins the
// stream still waits for a full idle read.
func TestLogSessionYieldIsNotCaughtUp(t *testing.T) {
	b := newTestBaselines(&fakeReader{windows: 1}, BaselineTable{Name: "first"}, BaselineTable{Name: "rejoins", Rejoins: true})
	s := newTestLogSession(t, &fakeTransport{events: make(chan fakeEvent)}, b, nil)
	readEpoch(t, s, quick)
	if c := readEpoch(t, s, quick); len(c.Positions) != 0 || s.logCaughtUp() {
		t.Fatalf("a read that yielded = %v, caughtUp=%t", c.Positions, s.logCaughtUp())
	}
	if c := readEpoch(t, s, quick); len(c.Positions) != 0 || !s.logCaughtUp() {
		t.Fatalf("a full idle read = %v, caughtUp=%t", c.Positions, s.logCaughtUp())
	}
	if c := readEpoch(t, s, quick); len(c.Positions) != 2 {
		t.Fatalf("the rejoining table's window covered %v", c.Positions)
	}
}

// awaitingTurn declines every turn, waiting for the log to reach at.
type awaitingTurn struct{ at uint64 }

func (a *awaitingTurn) Turn(context.Context, filament.StreamRecordSink, filament.Position) (filament.Coverage, bool, error) {
	return filament.Coverage{}, false, nil
}

func (a *awaitingTurn) Close(context.Context) {}

func (a *awaitingTurn) Awaiting() (filament.Position, bool) { return logPos(a.at), a.at > 0 }

// A log read that follows a turn waiting for a position ends at the first
// transaction that reaches it, however long the boundary allows.
func TestLogSessionEndsWhereATurnWaits(t *testing.T) {
	transport := &fakeTransport{events: make(chan fakeEvent), wait: time.Hour}
	turn := &awaitingTurn{at: 40}
	s := newTestLogSession(t, transport, turn, nil)
	go transport.keepBusy(t.Context())
	long := filament.Boundary{MaxRecords: 1 << 20, MaxWait: time.Minute, MaxAge: time.Minute}
	began := time.Now()
	c, err := s.Read(t.Context(), &controlLog{}, long)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(c.Positions[logDomain].Value); got != "41" {
		t.Fatalf("read ended at %s, want 41, the first commit past 40", got)
	}
	if took := time.Since(began); took > 10*time.Second {
		t.Fatalf("read took %s", took)
	}
	if err := s.Acknowledge(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	// A position the session reported says nothing of where its decoder is,
	// which may read it again: only a decoded commit ends the read.
	turn.at = 3
	if c, err = s.Read(t.Context(), &controlLog{}, long); err != nil || len(c.Positions) == 0 {
		t.Fatalf("a read awaiting a reported position = %+v %v, want a commit", c, err)
	}
	if err := s.Acknowledge(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	// Once there, a read waits for nothing and runs to its boundary.
	turn.at = 0
	short := filament.Boundary{MaxRecords: 1 << 20, MaxWait: time.Minute, MaxAge: 200 * time.Millisecond}
	if c, err = s.Read(t.Context(), &controlLog{}, short); err != nil {
		t.Fatal(err)
	}
	if n, _ := strconv.Atoi(string(c.Positions[logDomain].Value)); n < 60 {
		t.Fatalf("an unawaited read ended at %d", n)
	}
}

func TestLogSessionPumpFailureOnShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s := &LogSession[fakeEvent]{}
	if !errors.Is(s.pumpFailure(ctx), context.Canceled) {
		t.Fatal("clean pump shutdown lost cancellation")
	}
	if err := s.pumpFailure(t.Context()); err == nil || errors.Is(err, context.Canceled) {
		t.Fatalf("unexpected closure: %v", err)
	}
	s.pumpErr = errors.New("transport failed")
	if !errors.Is(s.pumpFailure(ctx), s.pumpErr) {
		t.Fatal("shutdown masked a transport failure")
	}
}

type guardedDecoder struct {
	fakeDecoder
	holding, released bool
	cancel            context.CancelFunc
}

func (d *guardedDecoder) HoldCut() bool { return d.holding }
func (d *guardedDecoder) EndRead()      { d.released = true }
func (d *guardedDecoder) Decode(ctx context.Context, out filament.StreamRecordSink, e fakeEvent) (LogStep, error) {
	d.holding = e.pos < 20
	if d.cancel != nil {
		d.cancel()
	}
	return d.fakeDecoder.Decode(ctx, out, e)
}

func TestLogSessionGuard(t *testing.T) {
	for _, cancelRead := range []bool{false, true} {
		transport := &fakeTransport{events: make(chan fakeEvent, 8)}
		guard := &guardedDecoder{}
		s := startLogSession(t, transport, func(o *LogSessionOptions[fakeEvent]) { o.Decoder = guard })
		transport.events <- fakeEvent{kind: 'S', pos: 10}
		if !cancelRead {
			transport.events <- fakeEvent{kind: 'S', pos: 20}
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		if cancelRead {
			guard.cancel = cancel
		}
		coverage, err := s.Read(ctx, &controlLog{}, filament.Boundary{MaxRecords: 1, MaxBytes: 1, MaxWait: time.Second})
		cancel()
		if !guard.released {
			t.Fatal("guard leaked")
		}
		if cancelRead {
			if !errors.Is(err, context.Canceled) || len(coverage.Positions) != 0 {
				t.Fatalf("returned partial coverage on cancellation: %+v %v", coverage, err)
			}
		} else if err != nil || string(coverage.Positions[logDomain].Value) != "20" {
			t.Fatalf("cut early: %+v %v", coverage, err)
		}
	}
}

func TestDrainAfterCertifiedBaseline(t *testing.T) {
	ctx := t.Context()
	transport := &fakeTransport{events: make(chan fakeEvent, 8)}
	turn := &pendingTurn{pending: true}
	calls := 0
	s := newPolledLogSession(t, transport, turn, nil, logPos(5), true, func(o *LogSessionOptions[fakeEvent]) {
		o.Activated = nil
		o.CurrentHead = func(context.Context) (filament.Position, error) {
			calls++
			return logPos(9), nil
		}
	})
	check := func(want bool) {
		t.Helper()
		if done, err := s.DrainComplete(ctx); err != nil || done != want {
			t.Fatalf("done=%v err=%v, want %v", done, err, want)
		}
	}
	out := &controlLog{}
	check(false)
	c, err := s.Read(ctx, out, quick)
	if err != nil {
		t.Fatal(err)
	}
	turn.pending = false
	if _, err := s.DrainComplete(ctx); !errors.Is(err, stream.ErrAcknowledgementPending) || calls != 0 {
		t.Fatalf("before baseline acknowledgement: calls=%d err=%v", calls, err)
	}
	if err := s.Acknowledge(ctx, c); err != nil {
		t.Fatal(err)
	}
	check(false)
	for _, e := range []fakeEvent{{'S', 7}, {'B', 8}, {'R', 9}, {'C', 10}, {'S', 11}} {
		transport.events <- e
	}
	for _, want := range []string{"7", "10"} {
		c, err = s.Read(ctx, out, filament.Boundary{MaxBytes: 4000, MaxRecords: 100, MaxWait: time.Second})
		if err != nil || string(c.Positions[logDomain].Value) != want {
			t.Fatalf("want commit %s, got %+v err=%v", want, c, err)
		}
		if err := s.Acknowledge(ctx, c); err != nil {
			t.Fatal(err)
		}
		check(want == "10")
	}
	if calls != 1 {
		t.Fatalf("sampled head %d times", calls)
	}
}

func TestDrainKeepaliveProvesTargetWithoutProgress(t *testing.T) {
	transport := &fakeTransport{events: make(chan fakeEvent, 2)}
	s := newPolledLogSession(t, transport, nil, nil, logPos(9), true, func(o *LogSessionOptions[fakeEvent]) { o.Activated = nil })
	ctx := t.Context()
	if done, err := s.DrainComplete(ctx); done || err != nil {
		t.Fatalf("initial done=%v err=%v", done, err)
	}
	transport.events <- fakeEvent{'K', 9}
	transport.events <- fakeEvent{'S', 10}
	c, err := s.Read(ctx, &controlLog{}, quick)
	if err != nil || len(c.Positions) != 0 {
		t.Fatalf("keepalive coverage=%v err=%v", c, err)
	}
	if done, err := s.DrainComplete(ctx); !done || err != nil {
		t.Fatalf("done=%v err=%v", done, err)
	}
}

func TestDrainCertifiesIdleTarget(t *testing.T) {
	transport := &fakeTransport{events: make(chan fakeEvent, 2)}
	s := newPolledLogSession(t, transport, nil, nil, logPos(9), true, func(o *LogSessionOptions[fakeEvent]) {
		o.Activated = nil
		o.CertifyDrainTarget = true
	})
	ctx := t.Context()
	if done, err := s.DrainComplete(ctx); done || err != nil {
		t.Fatalf("initial done=%v err=%v", done, err)
	}
	transport.events <- fakeEvent{'K', 12}
	c, err := s.Read(ctx, &controlLog{}, quick)
	if err != nil || string(c.Positions[logDomain].Value) != "9" {
		t.Fatalf("keepalive coverage=%v err=%v", c, err)
	}
	if err := s.Acknowledge(ctx, c); err != nil {
		t.Fatal(err)
	}
	if done, err := s.DrainComplete(ctx); !done || err != nil {
		t.Fatalf("done=%v err=%v", done, err)
	}
}

func TestDrainAtOpeningHead(t *testing.T) {
	for _, fresh := range []bool{false, true} {
		s := newPolledLogSession(t, &fakeTransport{}, nil, nil, logPos(5), true, func(o *LogSessionOptions[fakeEvent]) { o.Activated = nil; o.Fresh = fresh })
		ctx := t.Context()
		if done, err := s.DrainComplete(ctx); done == fresh || err != nil {
			t.Fatalf("fresh=%v done=%v err=%v", fresh, done, err)
		}
		if !fresh {
			continue
		}
		c, err := s.Read(ctx, &controlLog{}, quick)
		if err != nil || string(c.Positions[logDomain].Value) != "5" {
			t.Fatalf("start=%v err=%v", c, err)
		}
		if err := s.Acknowledge(ctx, c); err != nil {
			t.Fatal(err)
		}
		if done, err := s.DrainComplete(ctx); !done || err != nil {
			t.Fatalf("done=%v err=%v", done, err)
		}
	}
}

func TestDrainIdleBaselineCertifiesStartOnce(t *testing.T) {
	ctx := t.Context()
	turn := &pendingTurn{pending: true}
	s := newPolledLogSession(t, &fakeTransport{}, turn, nil, logPos(5), true, func(o *LogSessionOptions[fakeEvent]) {
		o.Activated = nil
		o.Fresh = true
		o.CurrentHead = func(context.Context) (filament.Position, error) { return logPos(5), nil }
	})
	if done, err := s.DrainComplete(ctx); done || err != nil {
		t.Fatalf("before window done=%v err=%v", done, err)
	}
	c, err := s.Read(ctx, &controlLog{}, quick)
	if err != nil {
		t.Fatal(err)
	}
	turn.pending = false
	if err := s.Acknowledge(ctx, c); err != nil {
		t.Fatal(err)
	}
	if done, err := s.DrainComplete(ctx); !done || err != nil {
		t.Fatalf("after window done=%v err=%v", done, err)
	}
}
