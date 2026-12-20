// Package inproc implements the in-memory eventbus provider: channel-backed
// delivery, ack/nak redelivery, and replay from an in-memory log. Payloads are
// passed by reference, never marshaled.
package inproc

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/galaxy-io/filament/eventbus"
)

const (
	defaultBuffer        = 64
	defaultMaxDeliveries = 16 // safety cap so an always-failing handler can't spin forever

	// serialRedeliveryDelay spaces redeliveries on a serial subscription, where
	// a nak'd message is next in line and would otherwise retry at once.
	serialRedeliveryDelay = 100 * time.Millisecond
)

// Bus is an in-memory eventbus.Bus.
type Bus struct {
	buffer        int
	maxDeliveries int
	maxLog        int // 0 = unbounded replay log

	mu     sync.Mutex
	seq    uint64
	log    []record
	subs   map[*subscription]struct{}
	closed bool
}

// Resolve is in-proc's eventbus.Resolver — the worked example of a provider
// implementing the contract. With no broker, every pattern resolves to a pure
// client-side route: Target is empty, so all matching happens on ClientFilter. A
// broker-backed provider would instead push as much as it can into Target (see
// eventbus.PassthroughResolver / eventbus.PrefixTopicResolver).
func (b *Bus) Resolve(pattern string) (eventbus.Route, error) {
	f, err := eventbus.Compile(pattern)
	if err != nil {
		return eventbus.Route{}, err
	}
	return eventbus.Route{ClientFilter: f}, nil
}

type record struct {
	seq     uint64
	subject string
	tokens  []string // subject split once at publish, shared across matches
	payload any
}

// Option configures a Bus.
type Option func(*Bus)

// WithBuffer sets the per-subscription channel buffer (default 64).
func WithBuffer(n int) Option { return func(b *Bus) { b.buffer = n } }

// WithMaxDeliveries caps redelivery attempts per message; 0 = unlimited (default 16).
func WithMaxDeliveries(n int) Option { return func(b *Bus) { b.maxDeliveries = n } }

// WithMaxLog bounds the retained replay log to ~n events (memory ≈ 2n, amortized
// O(1) eviction of the oldest). 0 = unbounded (default). Replay from an evicted
// sequence returns only what is still retained.
func WithMaxLog(n int) Option { return func(b *Bus) { b.maxLog = n } }

// New returns a ready-to-use in-memory bus.
func New(opts ...Option) *Bus {
	b := &Bus{
		buffer:        defaultBuffer,
		maxDeliveries: defaultMaxDeliveries,
		subs:          make(map[*subscription]struct{}),
	}
	for _, o := range opts {
		o(b)
	}
	return b
}

var (
	_ eventbus.Bus              = (*Bus)(nil)
	_ eventbus.ReadinessChecker = (*Bus)(nil)
	_ eventbus.Replayable       = (*Bus)(nil)
)

// Name identifies this bus implementation.
func (b *Bus) Name() string { return "inproc" }

// Ready reports whether the in-process bus is still accepting work.
func (b *Bus) Ready(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return eventbus.ErrBusClosed
	}
	return nil
}

// Publish assigns a monotonic sequence, logs the payload for replay, and queues
// it for every matching subscription in order. The subject is split once and
// reused across candidates. Publish never blocks on a slow subscriber and never
// leaves fan-out partial.
func (b *Bus) Publish(ctx context.Context, subject string, payload any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if subject == "" {
		return fmt.Errorf("%w: empty subject", eventbus.ErrInvalidToken)
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return eventbus.ErrBusClosed
	}
	b.seq++
	rec := record{seq: b.seq, subject: subject, tokens: strings.Split(subject, eventbus.Separator), payload: payload}
	b.log = append(b.log, rec)
	if b.maxLog > 0 && len(b.log) >= 2*b.maxLog {
		b.log = append(b.log[:0], b.log[len(b.log)-b.maxLog:]...) // amortized eviction
	}
	targets := b.matchingLocked(rec)
	b.mu.Unlock()

	for _, s := range targets {
		s.enqueue(b.newMessage(rec, s))
	}
	return nil
}

// Subscribe registers interest in a pattern, replaying the backlog from
// opts.FromSeq first if it is > 0. MaxInFlight 1 makes the subscription serial:
// each message waits until the one before it is acked or runs out of deliveries.
// Any other MaxInFlight is ignored.
func (b *Bus) Subscribe(pattern string, opts eventbus.SubOpts) (eventbus.Subscription, error) {
	return b.subscribe(pattern, opts.Durable, opts.FromSeq, opts.MaxInFlight == 1)
}

// Replay subscribes from the matching backlog at fromSeq, then tails live.
// fromSeq <= 1 replays everything.
func (b *Bus) Replay(ctx context.Context, pattern string, fromSeq uint64) (eventbus.Subscription, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if fromSeq == 0 {
		fromSeq = 1
	}
	return b.subscribe(pattern, "", fromSeq, false)
}

func (b *Bus) subscribe(pattern, durable string, fromSeq uint64, serial bool) (eventbus.Subscription, error) {
	// in-proc has no broker: resolve to a client-side route (Target is empty,
	// matching happens entirely on ClientFilter). Bad patterns fail fast here.
	route, err := b.Resolve(pattern)
	if err != nil {
		return nil, err
	}
	filter := route.ClientFilter

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, eventbus.ErrBusClosed
	}
	s := b.newSubscription(pattern, durable, serial)
	s.filter = filter

	var history []record
	if fromSeq > 0 {
		for _, rec := range b.log {
			if rec.seq >= fromSeq && filter.Match(rec.tokens) {
				history = append(history, rec)
			}
		}
	}
	b.subs[s] = struct{}{}
	b.mu.Unlock()

	for _, rec := range history {
		s.enqueue(b.newMessage(rec, s))
	}
	return s, nil
}

// Close stops the bus and closes every subscription.
func (b *Bus) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	subs := make([]*subscription, 0, len(b.subs))
	for s := range b.subs {
		subs = append(subs, s)
	}
	b.mu.Unlock()

	for _, s := range subs {
		_ = s.Close()
	}
	return nil
}

func (b *Bus) matchingLocked(rec record) []*subscription {
	var out []*subscription
	for s := range b.subs {
		if s.filter.Match(rec.tokens) {
			out = append(out, s)
		}
	}
	return out
}

func (b *Bus) remove(s *subscription) {
	b.mu.Lock()
	delete(b.subs, s)
	b.mu.Unlock()
}

func (b *Bus) newSubscription(pattern, durable string, serial bool) *subscription {
	s := &subscription{
		bus:     b,
		pattern: pattern,
		durable: durable,
		serial:  serial,
		ch:      make(chan eventbus.Message, b.buffer),
		done:    make(chan struct{}),
		drained: make(chan struct{}),
		wake:    make(chan struct{}, 1),
	}
	go s.drain()
	return s
}

func (b *Bus) newMessage(rec record, s *subscription) *message {
	m := &message{sub: s, subject: rec.subject, seq: rec.seq, payload: rec.payload, tries: 1}
	if s.serial {
		m.settled = make(chan bool, 1)
	}
	return m
}

// ── Subscription ────────────────────────────────────────────────────────────

type subscription struct {
	bus     *Bus
	pattern string          // canonical string form (debug/reference)
	filter  eventbus.Filter // compiled fast-path matcher
	durable string
	serial  bool // deliver one message at a time, in order

	ch      chan eventbus.Message
	done    chan struct{}
	drained chan struct{} // closed when drain exits and ch is closed

	mu     sync.Mutex
	closed bool
	queue  []*message    // pending, in publish order; publishers never block
	wake   chan struct{} // signals drain that queue grew
}

var _ eventbus.Subscription = (*subscription)(nil)

func (s *subscription) C() <-chan eventbus.Message { return s.ch }

// enqueue appends m for drain to hand to the consumer. It never blocks, so a
// slow subscriber cannot stall a publisher or starve the other subscribers.
func (s *subscription) enqueue(m *message) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.queue = append(s.queue, m)
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// drain moves queued messages onto ch in order until the subscription closes.
func (s *subscription) drain() {
	defer close(s.drained)
	defer close(s.ch)
	for {
		s.mu.Lock()
		if len(s.queue) == 0 {
			s.mu.Unlock()
			select {
			case <-s.wake:
				continue
			case <-s.done:
				return
			}
		}
		m := s.queue[0]
		s.queue[0] = nil
		s.queue = s.queue[1:]
		s.mu.Unlock()
		if !s.deliver(m) {
			return
		}
	}
}

// deliver hands m to the consumer. On a serial subscription it then waits for
// the outcome, redelivering m ahead of every later message. It reports false
// once the subscription closes.
func (s *subscription) deliver(m *message) bool {
	for {
		select {
		case s.ch <- m:
		case <-s.done:
			return false
		}
		if !s.serial {
			return true
		}
		select {
		case retry := <-m.settled:
			if !retry {
				return true
			}
		case <-s.done:
			return false
		}
		select {
		case <-time.After(serialRedeliveryDelay):
		case <-s.done:
			return false
		}
		m = m.next()
	}
}

// Close unsubscribes, stops drain, and waits for the channel to close so
// consumers ranging over C() exit cleanly.
func (s *subscription) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	close(s.done)
	s.mu.Unlock()

	s.bus.remove(s)
	<-s.drained
	return nil
}

// ── Message ─────────────────────────────────────────────────────────────────

type message struct {
	sub     *subscription
	subject string
	seq     uint64
	payload any
	tries   int
	settled chan bool // serial subscriptions only: one value, true to redeliver
}

var _ eventbus.Message = (*message)(nil)

func (m *message) Subject() string { return m.subject }
func (m *message) Payload() any    { return m.payload }
func (m *message) Seq() uint64     { return m.seq }

// Ack marks the message consumed. Only a serial subscription waits for it.
func (m *message) Ack() error {
	m.settle(false)
	return nil
}

// Nak requests redelivery, up to the bus's max-deliveries cap (after which the
// message is dropped, as this dev bus has no dead-letter queue). A serial
// subscription redelivers it next. Any other re-enqueues it behind the rest.
func (m *message) Nak() error {
	maxDel := m.sub.bus.maxDeliveries
	retry := maxDel <= 0 || m.tries < maxDel
	if m.sub.serial {
		m.settle(retry)
	} else if retry {
		m.sub.enqueue(m.next())
	}
	return nil
}

// settle reports a serial delivery's outcome to deliver. Only the first counts.
func (m *message) settle(retry bool) {
	if m.settled == nil {
		return
	}
	select {
	case m.settled <- retry:
	default:
	}
}

// next returns the message's following delivery. It is a separate value, so a
// late ack of this delivery cannot settle that one.
func (m *message) next() *message {
	n := *m
	n.tries++
	if m.settled != nil {
		n.settled = make(chan bool, 1)
	}
	return &n
}
