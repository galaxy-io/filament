package streamkit

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/internal/stream"
)

// A LogSession is a continuous stream over a source's change log: a database
// replication protocol, a binlog, change tables. The source supplies the
// transport and the decoder. The session supplies the rest of the
// StreamSession contract the same way for every source:
//
//   - One pump goroutine owns the transport. It receives events, sends
//     heartbeats and confirms certified positions, so a transport is never
//     used from two goroutines.
//   - Read cuts only between source transactions, applies the boundary's
//     soft targets, ends each epoch with a ProgressBoundary, and reports
//     coverage through the source lifecycle.
//   - Acknowledge confirms a certified position to the log after checking
//     live authority and that the position never regresses.
//   - An optional turn takes reads for other work, such as baseline windows.
//     While it has more, the log is read once per boundary MaxAge, the rate
//     the sink wants commits at, and only as far as it stood by then.

// LogTransport is a source's connection to its change log. Only the session's
// pump calls it.
type LogTransport[E any] interface {
	// Receive returns the next event. ok is false when none arrived within a
	// short wait, which must be about 100ms or less so the pump can serve
	// acknowledgements and heartbeats.
	Receive(ctx context.Context) (event E, ok bool, err error)
	// Confirm releases the log through a certified position.
	Confirm(ctx context.Context, through filament.Position) error
	// Heartbeat reports liveness, repeating the last confirmed position.
	Heartbeat(ctx context.Context) error
	// Close ends the connection.
	Close(ctx context.Context) error
}

// LogDecoder turns log events into controls and rows. Only Read calls it.
type LogDecoder[E any] interface {
	// Decode applies one event to out. A transaction's rows sit between its
	// TxnBegin and TxnEnd controls, which the decoder writes.
	Decode(ctx context.Context, out filament.StreamRecordSink, event E) (LogStep, error)
	// InTransaction reports a transaction begun and not yet ended, which an
	// epoch never cuts through.
	InTransaction() bool
}

// LogReadGuard optionally extends a log read across transaction boundaries.
// A decoder using a snapshot ahead of the log holds the cut until the log
// covers that snapshot. EndRead releases read-local state even on failure.
type LogReadGuard interface {
	HoldCut() bool
	EndRead()
}

// LogStep is what one decoded event did.
type LogStep struct {
	// Completed is set when the event ended a transaction the session
	// reports, at the position the log resumes after it.
	Completed filament.Position
	// Through is set when the event says the log was read through a position,
	// as a server's keepalive can, whether or not a transaction ended there.
	// It proves the session reached Head. Only CertifyDrainTarget permits
	// advancing an idle drain to its fixed target on this evidence.
	Through filament.Position
	// Rows and Bytes count toward the boundary's targets.
	Rows  int
	Bytes int64
}

// LogTurn takes reads between log reads. Only Read and Close call it.
type LogTurn interface {
	// Turn returns handled false to leave the read to the log. Otherwise it
	// writes an epoch to out and returns its coverage, which must include the
	// log domain at at, the last log position the session reported.
	Turn(ctx context.Context, out filament.StreamRecordSink, at filament.Position) (coverage filament.Coverage, handled bool, err error)
	// Close releases what a turn holds open between reads.
	Close(ctx context.Context)
}

// LogSessionOptions configures NewLogSession.
type LogSessionOptions[E any] struct {
	// Name prefixes the session's errors, as "postgres continuous".
	Name string
	// Domain is the log's position domain and Codec orders its positions.
	Domain filament.DomainKey
	Codec  filament.PositionCodec
	// Start is the position the log is read from, which the session reports
	// until its first log epoch. Confirmed is the position the log already
	// released, the floor for acknowledgements.
	Start, Confirmed filament.Position
	Lifecycle        stream.SourceLifecycle
	CheckAuthority   func(context.Context) error
	Transport        LogTransport[E]
	Decoder          LogDecoder[E]
	// Turn is optional. A turn with a Pending method holds a draining run
	// open while it reports work left, and shares reads with the log.
	Turn LogTurn
	// Head is optional: where the log stood when the session opened. A
	// draining run is caught up once the session reports it or reads the log
	// idle.
	Head filament.Position
	// CurrentHead is optional: where the log stands now. Between turns the log
	// is read that far. Without it, such a read ends when the log goes quiet or
	// has had its share of time.
	CurrentHead func(context.Context) (filament.Position, error)
	// Polled says an idle read proves nothing, because the transport polls the
	// log or its server can fall silent while it works. Only reaching Head
	// catches the session up.
	Polled bool
	// CertifyDrainTarget is for logs where a read through the target proves
	// it is safe to resume there even without a published transaction.
	CertifyDrainTarget bool
	// Fresh says no position of the log was certified before. If its first
	// log read completes nothing, the session then certifies Start, so a run
	// that finds the log idle still records where the next one resumes.
	Fresh bool
	// Activated are reported by the session's first log epoch.
	Activated []string
	// HeartbeatInterval defaults to 10 seconds.
	HeartbeatInterval time.Duration
	// OnMembership is told the revision a certified activation moved to.
	OnMembership func(revision int64)
}

// LogSession implements filament.StreamSession over a LogTransport.
type LogSession[E any] struct {
	opts      LogSessionOptions[E]
	lifecycle stream.SourceLifecycle
	position  filament.Position
	activated []string
	cancel    context.CancelFunc
	events    chan E
	acks      chan logAck
	done      chan struct{}
	pumpErr   error // read only after done closes
	confirmed filament.Position
	// received counts the transport's events, and quiet is that count when
	// the transport last had none, or -1. consumed counts the events decoded.
	// The pump writes the first two, and Read resets quiet after a turn. Only
	// Read uses the last.
	received, quiet atomic.Int64
	consumed        int64
	// hushed wakes a read when the transport has no event to give.
	hushed chan struct{}
	// idle records that the last log read found nothing to report in a quiet
	// log, and headed that a log read reached Head.
	idle, headed bool
	pace         logPace
	// await is the position a declined turn waits for the log to reach, and
	// awaited records that a read reached it.
	await   filament.Position
	awaited bool
	// drainTarget takes over await after the last baseline is certified.
	drainTarget filament.Position
	windowRead  bool
}

// logPace shares reads between turns and the log while turns are pending.
// Turns run for an interval. The log then reads to where it stands, over as
// many epochs as that takes, for no longer than the turns did.
type logPace struct {
	// interval is the MaxAge of the boundary being read.
	interval time.Duration
	// turned is when the turns began, zero when the log has read since.
	turned time.Time
	// from is when the log took over, zero while turns run. It reads for at
	// most share, or until it reaches head.
	from  time.Time
	share time.Duration
	head  filament.Position
	// reached records that it did.
	reached bool
}

// minLogShare is the least time a log that stays busy is read for between
// turns.
const minLogShare = time.Second

// due reports that the log reads next.
func (p *logPace) due() bool {
	if p.turned.IsZero() {
		return false
	}
	return !p.from.IsZero() || time.Since(p.turned) >= p.interval
}

// spent reports that the log's share ran out, as it can while an epoch commits.
func (p *logPace) spent() bool {
	return !p.from.IsZero() && time.Since(p.from) >= p.share
}

type logAck struct {
	ctx     context.Context
	through filament.Position
	done    chan error
}

var (
	_ filament.DrainableSession         = (*LogSession[struct{}])(nil)
	_ filament.StreamMembershipObserver = (*LogSession[struct{}])(nil)
)

// NewLogSession starts the pump and returns the session, which owns the
// transport and the turn from then on and closes them when it ends. On an
// error the caller keeps both, and nothing has used them.
func NewLogSession[E any](ctx context.Context, opts LogSessionOptions[E]) (*LogSession[E], error) {
	if opts.Transport == nil || opts.Decoder == nil || opts.Codec == nil || opts.CheckAuthority == nil {
		return nil, errors.New("streamkit: log session requires a transport, decoder, codec and authority check")
	}
	if opts.Name == "" {
		opts.Name = "log session"
	}
	if opts.HeartbeatInterval <= 0 {
		opts.HeartbeatInterval = 10 * time.Second
	}
	pumpCtx, cancel := context.WithCancel(ctx) //nolint:gosec // Close cancels the pump

	s := &LogSession[E]{
		opts: opts, lifecycle: opts.Lifecycle, position: opts.Start, activated: opts.Activated, confirmed: opts.Confirmed,
		cancel: cancel, events: make(chan E, 64), acks: make(chan logAck), done: make(chan struct{}),
		hushed: make(chan struct{}, 1),
	}
	s.quiet.Store(-1)
	if err := s.reach(opts.Start); err != nil {
		cancel()
		return nil, err
	}
	if t, ok := opts.Turn.(interface {
		follow(caughtUp, due func() bool)
	}); ok {
		t.follow(s.logCaughtUp, s.pace.due)
	}
	go s.pump(pumpCtx)
	return s, nil
}

// Position is the last log position the session reported.
func (s *LogSession[E]) Position() filament.Position { return s.position }

// CaughtUp reports that the last log read was idle or the log reached Head,
// and the turn has nothing pending.
func (s *LogSession[E]) CaughtUp() bool {
	return !s.turnPending() && s.logCaughtUp()
}

// DrainComplete uses the opening head for a log-only run. Windows may
// observe later writes, so after a baseline we sample a new head once.
// Neither a quiet poll nor reaching the opening head during a window
// proves that the final window's concurrent changes have been replayed.
func (s *LogSession[E]) DrainComplete(ctx context.Context) (bool, error) {
	if err := s.lifecycle.CheckRead(ctx); err != nil {
		return false, err
	}
	if s.opts.Turn != nil {
		p, ok := s.opts.Turn.(interface{ Pending() bool })
		if !ok {
			return false, fmt.Errorf("%s: draining requires a turn that reports pending work", s.opts.Name)
		}
		if p.Pending() {
			return false, nil
		}
	}
	if s.drainTarget.Codec == "" {
		target := s.opts.Head
		if s.windowRead {
			// The acknowledged window already certified the start position.
			s.opts.Fresh = false
			if s.opts.CurrentHead == nil {
				return false, fmt.Errorf("%s: draining after a baseline requires CurrentHead", s.opts.Name)
			}
			var err error
			target, err = s.opts.CurrentHead(ctx)
			if err != nil {
				return false, fmt.Errorf("%s: final log position: %w", s.opts.Name, err)
			}
		}
		if target.Codec == "" {
			return false, fmt.Errorf("%s: missing drain target", s.opts.Name)
		}
		order, err := s.opts.Codec.Compare(s.position, target)
		if err != nil {
			return false, err
		}
		if order == filament.PositionIncomparable {
			return false, filament.ErrPositionIncomparable
		}
		s.drainTarget, s.awaited = target, order == filament.PositionEqual || order == filament.PositionAfter
	}
	return s.awaited && !s.opts.Fresh && len(s.activated) == 0, nil
}

func (s *LogSession[E]) turnPending() bool {
	p, ok := s.opts.Turn.(interface{ Pending() bool })
	return ok && p.Pending()
}

// logCaughtUp reports that the last log read was idle or the log reached Head.
func (s *LogSession[E]) logCaughtUp() bool { return s.headed || (s.idle && !s.opts.Polled) }

// MembershipChanged passes a certified activation's revision to the source.
func (s *LogSession[E]) MembershipChanged(revision int64) {
	if s.opts.OnMembership == nil {
		return
	}
	s.opts.OnMembership(revision)
}

// drained reports that the transport had no event to give after every event it
// gave was decoded. A read that ran out of time proves neither.
func (s *LogSession[E]) drained() bool {
	return s.quiet.Load() == s.consumed && s.received.Load() == s.consumed
}

// reach records whether the log, read through p, has reached Head.
func (s *LogSession[E]) reach(p filament.Position) (err error) {
	if !s.headed {
		s.headed, err = s.past(p, s.opts.Head)
	}
	return err
}

// past reports whether p is at or after head. None is past no head.
func (s *LogSession[E]) past(p, head filament.Position) (bool, error) {
	if p.Codec == "" || head.Codec == "" {
		return false, nil
	}
	order, err := s.opts.Codec.Compare(p, head)
	return order == filament.PositionAfter || order == filament.PositionEqual, err
}

// Read lands one epoch: a turn's, or the log's through complete transactions.
// The boundary's row, byte and age targets are soft. A transaction larger than
// them stays whole.
func (s *LogSession[E]) Read(ctx context.Context, out filament.StreamRecordSink, b filament.Boundary) (coverage filament.Coverage, result error) {
	if err := s.lifecycle.CheckRead(ctx); err != nil {
		return coverage, err
	}
	if b.MaxRecords <= 0 || b.MaxWait <= 0 || b.MaxAge < 0 || b.MaxBytes < 0 {
		return coverage, fmt.Errorf("%s: invalid boundary", s.opts.Name)
	}
	defer func() {
		if result != nil {
			s.lifecycle.Fail(result)
		}
	}()
	began := time.Now()
	if s.pace.spent() {
		s.pace = logPace{}
	}
	s.pace.interval = b.MaxAge
	c, handled, err := s.turn(ctx, out)
	if err != nil {
		return coverage, err
	}
	if handled {
		s.windowRead = true
		if s.pace.turned.IsZero() {
			s.pace.turned = began
		}
		// The log may have moved while the turn read, so neither the last read
		// nor the last quiet receive says anything about it now.
		s.idle = false
		s.quiet.Store(-1)
		return s.report(ctx, out, c)
	}
	b, yields, err := s.share(ctx, b)
	if err != nil {
		return coverage, err
	}
	s.awaitTurn()
	end, err := s.readLog(ctx, out, b, yields)
	if err != nil {
		return coverage, err
	}
	if s.pace.reached || s.drained() || time.Since(s.pace.from) >= s.pace.share {
		s.pace = logPace{}
	}
	// A read that yields stops at the first quiet moment, which is too short to
	// tell an idle log from a source that has not answered yet.
	s.idle = !yields && end.Codec == "" && s.drained()
	return s.cut(ctx, out, end)
}

// share bounds a log read that follows turns while more wait. Such a read
// yields once it reaches where the log stood when the turns stopped, or the log
// goes quiet. A log it cannot catch up with gets as long as the turns took,
// their commits included, within the boundary.
func (s *LogSession[E]) share(ctx context.Context, b filament.Boundary) (filament.Boundary, bool, error) {
	if s.pace.turned.IsZero() || !s.turnPending() {
		return b, false, nil
	}
	if s.pace.from.IsZero() {
		if err := s.takeOver(ctx); err != nil {
			return b, false, err
		}
	}
	left := max(s.pace.share-time.Since(s.pace.from), time.Millisecond)
	if b.MaxAge == 0 || left < b.MaxAge {
		b.MaxAge = left
	}
	return b, true, nil
}

// takeOver starts the log's share after turns.
func (s *LogSession[E]) takeOver(ctx context.Context) error {
	s.pace.from = time.Now()
	s.pace.share = max(time.Since(s.pace.turned), minLogShare)
	if s.opts.CurrentHead == nil {
		return nil
	}
	head, err := s.opts.CurrentHead(ctx)
	if err != nil {
		return fmt.Errorf("%s: current log position: %w", s.opts.Name, err)
	}
	s.pace.head = head
	// The last epoch may already have ended there.
	s.pace.reached, err = s.past(s.position, head)
	return err
}

// awaitTurn ends the coming log read where a declined turn waits for the log
// to be, if the turn names a position. Only an event the read decodes says
// the log got there: a session that resumed reports a position its decoder
// reads up to again.
func (s *LogSession[E]) awaitTurn() {
	if s.drainTarget.Codec != "" {
		s.await = s.drainTarget
		return
	}
	s.await, s.awaited = filament.Position{}, false
	a, ok := s.opts.Turn.(interface {
		Awaiting() (filament.Position, bool)
	})
	if !ok {
		return
	}
	if s.await, ok = a.Awaiting(); !ok {
		s.await = filament.Position{}
	}
}

// turn offers the read to the session's turn, if it has one.
func (s *LogSession[E]) turn(ctx context.Context, out filament.StreamRecordSink) (filament.Coverage, bool, error) {
	if s.opts.Turn == nil {
		return filament.Coverage{}, false, nil
	}
	return s.opts.Turn.Turn(ctx, out, s.position)
}

// readLog decodes events until the boundary asks for a cut between source
// transactions. It returns the last completed position, or none when no
// transaction completed.
func (s *LogSession[E]) readLog(ctx context.Context, out filament.StreamRecordSink, b filament.Boundary, yields bool) (filament.Position, error) {
	var end filament.Position
	tracker, err := NewBoundaryTracker(b)
	if err != nil {
		return end, err
	}
	defer tracker.Close()
	ended := func() bool { return tracker.Requested() || s.awaited || (yields && (s.pace.reached || s.drained())) }
	guard, _ := s.opts.Decoder.(LogReadGuard)
	if guard != nil {
		defer guard.EndRead()
	}
	for s.opts.Decoder.InTransaction() || (guard != nil && guard.HoldCut()) || !ended() {
		select {
		case <-ctx.Done():
			return end, ctx.Err()
		case <-tracker.Wake():
		case <-s.hushed:
		case <-s.done:
			return end, s.pumpFailure(ctx)
		case event := <-s.events:
			completed, err := s.decode(ctx, out, tracker, event)
			if err != nil {
				return end, err
			}
			if completed.Codec != "" {
				end = completed
			}
		}
	}
	return end, nil
}

// decode lands one event and returns the position it completed, if any.
func (s *LogSession[E]) decode(ctx context.Context, out filament.StreamRecordSink, tracker *BoundaryTracker, event E) (filament.Position, error) {
	s.consumed++
	step, err := s.opts.Decoder.Decode(ctx, out, event)
	if err == nil && !s.opts.Decoder.InTransaction() {
		err = s.readThrough(step)
	}
	if err != nil || (step.Rows == 0 && step.Bytes == 0) {
		return step.Completed, err
	}
	return step.Completed, tracker.Add(step.Rows, step.Bytes)
}

// readThrough records how far an event proves the log was read.
func (s *LogSession[E]) readThrough(step LogStep) error {
	if step.Through.Codec != "" {
		if err := s.reach(step.Through); err != nil {
			return err
		}
	}
	for _, p := range []filament.Position{step.Through, step.Completed} {
		passed, err := s.past(p, s.pace.head)
		if err != nil {
			return err
		}
		s.pace.reached = s.pace.reached || passed
		if passed, err = s.past(p, s.await); err != nil {
			return err
		}
		s.awaited = s.awaited || passed
	}
	return nil
}

// cut ends a log read at end. A read that completed nothing reports nothing,
// except to certify the start or finish pending activations on a drain.
func (s *LogSession[E]) cut(ctx context.Context, out filament.StreamRecordSink, end filament.Position) (filament.Coverage, error) {
	// Only advance to the fixed head, even if a keepalive reported a later
	// position. Preserve any transaction that committed across the head.
	if s.opts.CertifyDrainTarget && s.drainTarget.Codec != "" && s.awaited {
		last := end
		if last.Codec == "" {
			last = s.position
		}
		order, err := s.opts.Codec.Compare(last, s.drainTarget)
		if err != nil {
			return filament.Coverage{}, err
		}
		if order == filament.PositionBefore {
			end = s.drainTarget
		}
	}
	empty := end.Codec == ""
	activate := s.drainTarget.Codec != "" && len(s.activated) != 0
	if empty && !s.opts.Fresh && !activate {
		return filament.Coverage{}, nil
	}
	if empty {
		end = s.position
	}
	if err := s.reach(end); err != nil {
		return filament.Coverage{}, err
	}
	c, err := s.report(ctx, out, filament.Coverage{Positions: filament.DomainPositions{s.opts.Domain: end}, Activated: s.activated})
	if err != nil {
		return filament.Coverage{}, err
	}
	s.position, s.activated, s.opts.Fresh = end, nil, false
	return c, nil
}

// report ends an epoch: a ProgressBoundary for every covered domain, then the
// coverage, which Acknowledge must later match.
func (s *LogSession[E]) report(ctx context.Context, out filament.StreamRecordSink, c filament.Coverage) (filament.Coverage, error) {
	if _, ok := c.Positions[s.opts.Domain]; !ok {
		return filament.Coverage{}, fmt.Errorf("%s: coverage without the log position", s.opts.Name)
	}
	for d, p := range c.Positions {
		if err := out.Control(ctx, filament.Control{Kind: filament.ProgressBoundary, Domain: d, Position: p}); err != nil {
			return filament.Coverage{}, err
		}
	}
	return c, s.lifecycle.MarkRead(c)
}

// Acknowledge confirms certified coverage's log position to the log.
func (s *LogSession[E]) Acknowledge(ctx context.Context, c filament.Coverage) error {
	if err := s.lifecycle.CheckAcknowledge(ctx, c); err != nil {
		return err
	}
	request := logAck{ctx: ctx, through: c.Positions[s.opts.Domain], done: make(chan error, 1)}
	select {
	case s.acks <- request:
	case <-s.done:
		return s.pumpFailure(ctx)
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := s.reply(ctx, request); err != nil {
		s.lifecycle.Fail(err)
		return err
	}
	return s.lifecycle.MarkAcknowledged(c)
}

// reply waits for the pump's answer. The pump answers a request it took before
// it stops, so the answer counts even when a later failure ended the pump.
func (s *LogSession[E]) reply(ctx context.Context, request logAck) error {
	select {
	case err := <-request.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-s.done:
	}
	select {
	case err := <-request.done:
		return err
	default:
		return s.pumpFailure(ctx)
	}
}

// Close stops the pump, releases the turn and closes the transport.
func (s *LogSession[E]) Close(ctx context.Context) error {
	if closed, err := s.lifecycle.Closed(); closed {
		return err
	}
	s.cancel()
	if s.opts.Turn != nil {
		s.opts.Turn.Close(ctx)
	}
	select {
	case <-s.done:
		err := s.pumpErr
		s.lifecycle.MarkClosed(err)
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *LogSession[E]) pumpFailure(ctx context.Context) error {
	if s.pumpErr != nil {
		return s.pumpErr
	}
	// Shutdown may make both done channels ready. Preserve cancellation
	// when the pump stopped cleanly, whichever channel the select picked.
	if err := ctx.Err(); err != nil {
		return err
	}
	return fmt.Errorf("%s: log session closed", s.opts.Name)
}

// pump owns the transport until the session closes or it fails.
func (s *LogSession[E]) pump(ctx context.Context) {
	defer close(s.done)
	tick := time.NewTicker(s.opts.HeartbeatInterval)
	defer tick.Stop()
	err := s.receive(ctx, tick.C)
	if errors.Is(err, context.Canceled) {
		err = nil
	}
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	s.pumpErr = errors.Join(err, s.opts.Transport.Close(c))
}

// receive moves events from the transport to the reader. An event the reader
// has not taken yet holds back further receives, while acknowledgements and
// heartbeats keep being served.
func (s *LogSession[E]) receive(ctx context.Context, tick <-chan time.Time) error {
	if err := s.opts.Transport.Heartbeat(ctx); err != nil {
		return err
	}
	for {
		if err := s.serve(ctx, tick); err != nil {
			return err
		}
		event, ok, err := s.opts.Transport.Receive(ctx)
		if err != nil {
			return cmp.Or(ctx.Err(), err)
		}
		if !ok {
			s.quiet.Store(s.received.Load())
			s.hush()
			continue
		}
		s.received.Add(1)
		if err := s.deliver(ctx, tick, event); err != nil {
			return err
		}
	}
}

// hush wakes a waiting read. A wake it has not taken yet serves for this one.
func (s *LogSession[E]) hush() {
	select {
	case s.hushed <- struct{}{}:
	default:
	}
}

// serve handles the acknowledgements and heartbeats that are due now.
func (s *LogSession[E]) serve(ctx context.Context, tick <-chan time.Time) error {
	for {
		var err error
		select {
		case <-ctx.Done():
			return ctx.Err()
		case req := <-s.acks:
			err = s.confirm(ctx, req)
		case <-tick:
			err = s.opts.Transport.Heartbeat(ctx)
		default:
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// deliver waits for the reader to take event, serving acknowledgements and
// heartbeats meanwhile.
func (s *LogSession[E]) deliver(ctx context.Context, tick <-chan time.Time, event E) error {
	for {
		var err error
		select {
		case <-ctx.Done():
			return ctx.Err()
		case req := <-s.acks:
			err = s.confirm(ctx, req)
		case <-tick:
			err = s.opts.Transport.Heartbeat(ctx)
		case s.events <- event:
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// confirm serves one acknowledgement and answers its caller.
func (s *LogSession[E]) confirm(ctx context.Context, req logAck) error {
	err := s.advance(ctx, req)
	req.done <- err
	return err
}

// advance confirms a position to the transport, after checking live authority
// and that the position does not regress. The session's end cancels it, as
// the caller's context does.
func (s *LogSession[E]) advance(ctx context.Context, req logAck) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	call, cancel := context.WithCancel(req.ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	if err := s.opts.CheckAuthority(call); err != nil {
		return err
	}
	if err := s.checkForward(req.through); err != nil {
		return err
	}
	if err := s.opts.Transport.Confirm(call, req.through); err != nil {
		return err
	}
	s.confirmed = req.through
	return nil
}

func (s *LogSession[E]) checkForward(through filament.Position) error {
	if s.confirmed.Codec == "" {
		return nil
	}
	order, err := s.opts.Codec.Compare(through, s.confirmed)
	if err != nil {
		return err
	}
	if order == filament.PositionBefore || order == filament.PositionIncomparable {
		return fmt.Errorf("%s: acknowledgement regressed", s.opts.Name)
	}
	return nil
}
