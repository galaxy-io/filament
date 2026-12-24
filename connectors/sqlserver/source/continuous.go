package sqlserver

// Continuous change data capture. A stream session reads every selected
// table's change tables in commit order, as a bounded run does, but never
// stops: a poller reads from the session's position to the newest captured
// commit, waits, and reads again.
//
// # Positions
//
// The session's position is an LSN it has read every captured transaction
// through. A poll reads whole transactions up to the newest commit capture has
// written, which it holds every change before. Change tables trail the log by
// the capture job, so a position past them is certified only once capture is
// shown to have passed it: capture reached a later commit, or a capture scan
// that began after the log end was read found nothing to capture.
//
// # Threads
//
// The poller runs on the session's pump. Each poll streams on a goroutine of
// its own into a bounded feed, and the decoder applies rows on the reader's
// goroutine. The poller owns each table's capture instances and read plan,
// and each change reader carries the plans its query was built from.

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/internal/stream"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/streamkit"
)

var (
	_ filament.StreamSource             = (*Source)(nil)
	_ filament.ReplicationStreamPlanner = (*Source)(nil)
)

const (
	// pollInterval is how long a caught-up poller waits before it asks for
	// the newest captured commit again.
	pollInterval = time.Second
	// awaitInterval is how often a poller behind the position a window waits
	// for polls, so that the window lands soon after capture reaches it.
	awaitInterval = 100 * time.Millisecond
	// receiveWait bounds a Receive so the pump serves acknowledgements.
	receiveWait = 100 * time.Millisecond
	// feedDepth is how many change rows a poll reads ahead of the decoder.
	feedDepth = 256
	// pollRows bounds the changes one poll reads, shared out among its
	// tables. A poll's positions are reported at its end, so it bounds an
	// epoch too, past the transaction that crosses it.
	pollRows = 20000
	// minPollRows is the fewest changes of a table a poll reads.
	minPollRows = 100
)

// PlanReplicationStream names a continuous stream. SQL Server keeps no
// consumer state: the position lives with the stream, and change tables are
// kept for the cleanup job's retention whoever reads them. A bounded run
// plans nothing.
func (s *Source) PlanReplicationStream(request filament.ReplicationStreamPlanningRequest) (filament.ReplicationStreamPlan, error) {
	if err := request.Execution.Validate(); err != nil {
		return filament.ReplicationStreamPlan{}, err
	}
	if request.Execution != filament.ExecutionContinuous {
		return filament.ReplicationStreamPlan{}, filament.ErrUnsupported
	}
	if request.Config == nil {
		request.Config = filament.NewConfig(nil)
	}
	if err := validateContinuousConfig(request.Config, request.Resources); err != nil {
		return filament.ReplicationStreamPlan{}, err
	}
	if request.ReplicationStreamID == "" {
		return filament.ReplicationStreamPlan{}, errors.New("sqlserver source: replication stream ID is required")
	}
	schema := request.Config.String("schema")
	if schema == "" {
		schema = defaultSchema
	}
	return filament.ReplicationStreamPlan{
		Resources:        append([]string(nil), request.Resources...),
		ConsumerName:     "filament_" + strings.ReplaceAll(request.ReplicationStreamID, "-", ""),
		ConsumerConfig:   map[string]any{"kind": "sqlserver_lsn"},
		ContinuityConfig: map[string]any{"schema": schema},
	}, nil
}

// BindReplicationStream adds nothing: a stream has no server-side consumer.
func (s *Source) BindReplicationStream(config map[string]any, _ filament.ReplicationStream) (map[string]any, error) {
	return maps.Clone(config), nil
}

// validateContinuousConfig is pure admission shared by API validation and
// compilation.
func validateContinuousConfig(cfg filament.Config, resources []string) error {
	if cfg.String("replication") != replicationCDC {
		return errors.New("sqlserver continuous requires replication=cdc")
	}
	switch filament.SnapshotMode(cfg.String("snapshot_mode")) {
	case "", filament.SnapshotNone, filament.SnapshotInitial:
	default:
		return errors.New("sqlserver continuous: unsupported snapshot mode")
	}
	if len(resources) == 0 {
		return errors.New("sqlserver continuous requires explicit table selection")
	}
	seen := make(map[string]bool, len(resources))
	for _, resource := range resources {
		if resource == "" || seen[resource] {
			return errors.New("sqlserver continuous requires distinct, nonempty table names")
		}
		seen[resource] = true
	}
	return nil
}

// OpenStream opens one session over the selected tables' change tables, from
// the stream's certified position. Baselines are read in primary-key windows
// between polls (see continuous_baseline.go).
func (s *Source) OpenStream(ctx context.Context, opts filament.StreamOpenOpts) (_ filament.StreamSession, result error) {
	lifecycle, err := stream.NewSourceLifecycle(opts.Attempt, opts.CheckAuthority)
	if err != nil {
		return nil, err
	}
	if s.db == nil || len(opts.Resources) == 0 {
		return nil, errors.New("sqlserver continuous: configured source and resources required")
	}
	if s.snapshotMode != filament.SnapshotNone && s.snapshotMode != filament.SnapshotInitial {
		return nil, errors.New("sqlserver continuous: unsupported snapshot mode")
	}
	if err := lifecycle.CheckAuthority(ctx); err != nil {
		return nil, err
	}
	if err := s.requireCDC(ctx); err != nil {
		return nil, err
	}
	// The layouts are read before the log end, so every statement they
	// include was logged at or before it.
	layouts, err := s.tableLayouts(ctx, opts.Resources)
	if err != nil {
		return nil, err
	}
	end, proves, err := s.logProof(ctx)
	if err != nil {
		return nil, err
	}
	run, err := s.trackTables(ctx, opts.Resources)
	if err != nil {
		return nil, err
	}
	if groups := len(changeGroups(run.tables)); s.maxConns > 0 && s.maxConns <= groups {
		// A statement's column check, or a baseline window, reads while a poll
		// holds its connections.
		return nil, fmt.Errorf("sqlserver continuous: the selection reads %d change queries at once and needs one more connection for column checks and baseline windows, but max_conns is %d", groups, s.maxConns)
	}
	domain, err := s.streamDomain(ctx, opts.Attempt.StreamID)
	if err != nil {
		return nil, err
	}
	positions, cursors, err := streamkit.SplitBaselineCursors(domain, BaselineCodec, opts.CommittedPositions)
	if err != nil {
		return nil, err
	}
	fresh := len(positions) == 0
	certified, head, err := s.streamStart(ctx, domain, positions, end, proves)
	if err != nil {
		return nil, err
	}
	work, planned, err := s.planBaselines(opts, cursors, fresh, run)
	if err != nil {
		return nil, err
	}
	awaited := new(atomic.Pointer[lsn])
	session := &cdcSession{source: s, domain: domain, run: run, delivered: certified, position: certified, completed: certified, baseline: work, awaited: awaited}
	session.stream = &changeStream{run: run}
	run.owner = session
	session.layouts, session.layoutsAt = layouts, end
	poller := &changePoller{source: s, run: run, stream: session.stream, interval: pollInterval, awaited: awaited, proves: proves}
	// A new stream, or a table that joins one, holds no change before its
	// capture instance began, and reads from where the instance begins.
	joining := streamkit.PendingMembers(opts)
	starting := make([]bool, len(run.tables))
	session.resumed = map[string]bool{}
	for i, resource := range opts.Resources {
		starting[i] = fresh || slices.Contains(joining, resource)
		session.resumed[resource] = !starting[i]
	}
	if err := poller.bound(certified, work, starting); err != nil {
		return nil, err
	}
	session.read = poller.position
	activated := joining
	if work != nil {
		activated = nil
	}
	if err := lifecycle.CheckAuthority(ctx); err != nil {
		return nil, err
	}
	baselines := streamkit.NewBaselines(streamkit.BaselinesOptions{Domain: domain, Codec: BaselineCodec, Tables: planned, Reader: session, MembershipRevision: opts.MembershipRevision})
	sessionOpts := streamkit.LogSessionOptions[changeEvent]{
		Fresh: fresh,
		Name:  "sqlserver continuous", Domain: domain, Codec: LSNCodec{},
		Start: lsnPosition(certified), Confirmed: lsnPosition(certified),
		Lifecycle: lifecycle, CheckAuthority: opts.CheckAuthority,
		Transport: poller, Decoder: session, Activated: activated,
		// The poller reads capture's change tables, and an empty poll proves
		// nothing about a log capture has not read yet.
		Head: lsnPosition(head), Polled: true,
		CurrentHead: func(ctx context.Context) (filament.Position, error) {
			now, err := s.currentHead(ctx, proves)
			return lsnPosition(now), err
		},
		OnMembership: baselines.MembershipChanged,
	}
	if baselines != nil {
		sessionOpts.Turn = baselines
	}
	return streamkit.NewLogSession(ctx, sessionOpts)
}

// currentHead is where the log stands now: its end when the login may read
// it, else the newest captured commit.
func (s *Source) currentHead(ctx context.Context, proves bool) (lsn, error) {
	if proves {
		end, _, ok, err := s.logEnd(ctx)
		if err != nil || ok {
			return end, err
		}
	}
	return s.maxCapturedLSN(ctx)
}

// streamDomain names the stream's position domain. The incarnation changes
// when the database is restored or recreated, which resets its LSNs.
func (s *Source) streamDomain(ctx context.Context, streamID string) (filament.DomainKey, error) {
	// A restore in place can keep the database's name, broker and creation
	// time, and starts a new recovery fork, whose log is another history.
	const q = `SELECT CAST(SERVERPROPERTY('ServerName') AS nvarchar(256)), d.name, CONVERT(nvarchar(36), d.service_broker_guid), CONVERT(nvarchar(30), d.create_date, 126),
	(SELECT CONVERT(nvarchar(36), r.recovery_fork_guid) FROM sys.database_recovery_status r WHERE r.database_id = d.database_id)
FROM sys.databases d WHERE d.database_id = DB_ID()`
	var server, name, broker, created string
	var fork sql.NullString
	if err := s.db.QueryRowContext(ctx, q).Scan(&server, &name, &broker, &created, &fork); err != nil {
		return filament.DomainKey{}, fmt.Errorf("sqlserver continuous: database identity: %w", err)
	}
	if !fork.Valid || fork.String == "" {
		return filament.DomainKey{}, errors.New("sqlserver continuous: sys.database_recovery_status shows the login no recovery fork for the database, " +
			"which tells a restored database from the one a stream read; grant the login access to the database's metadata")
	}
	return filament.DomainKey{Domain: "sqlserver:" + streamID, Incarnation: strings.Join([]string{server, name, broker, created, fork.String}, "/")}, nil
}

// logProof reads where the log ends, and reports whether the stream can prove
// capture has read that far, which a window waits for. Without it a stream
// can only follow capture's newest commit, and copies no table.
func (s *Source) logProof(ctx context.Context) (lsn, bool, error) {
	end, since, proves, err := s.logEnd(ctx)
	if err != nil {
		return end, false, err
	}
	if proves {
		// The proof also reads capture's scans, a grant of its own.
		if _, err := s.captureProgress(ctx, since); isPermissionError(err) {
			proves = false
		} else if err != nil {
			return end, false, err
		}
	}
	if s.snapshotMode == filament.SnapshotInitial && !proves {
		return end, false, errors.New("sqlserver continuous: reading baselines needs the database's log end and capture's scans, which sys.dm_db_log_stats and sys.dm_cdc_log_scan_sessions did not report; " +
			"GRANT VIEW SERVER STATE and VIEW DATABASE STATE to the login (VIEW SERVER PERFORMANCE STATE and VIEW DATABASE PERFORMANCE STATE on SQL Server 2022 and Azure SQL), " +
			"read from the primary replica, or set snapshot_mode to none")
	}
	return end, proves, nil
}

// streamStart returns the certified position and where the log stands, which
// a draining run reads to. A new stream starts where the log ends, or where
// capture has read to when the log end is unknown. Every change before it is
// in the tables as the baselines read them.
func (s *Source) streamStart(ctx context.Context, domain filament.DomainKey, positions filament.DomainPositions, end lsn, proves bool) (certified, head lsn, err error) {
	if certified, err = s.certifiedLSN(domain, positions, end, proves); err != nil {
		return certified, head, err
	}
	if proves {
		head = end
	} else if head, err = s.maxCapturedLSN(ctx); err != nil {
		return certified, head, err
	}
	if len(positions) == 0 {
		certified = head
	}
	return certified, maxLSN(certified, head), nil
}

// certifiedLSN reads the stream's certified position, none for a new stream.
// A position ahead of the log means the database was restored under it.
func (s *Source) certifiedLSN(domain filament.DomainKey, positions filament.DomainPositions, end lsn, known bool) (lsn, error) {
	var at lsn
	for d, p := range positions {
		if d != domain {
			return lsn{}, filament.ErrPositionIncomparable
		}
		if err := (LSNCodec{}).Validate(p); err != nil {
			return lsn{}, err
		}
		at, _ = parseLSN(string(p.Value))
	}
	if known && at.compare(end) > 0 {
		return lsn{}, fmt.Errorf("sqlserver continuous: position %s is ahead of the database log end %s; was the database restored?", at, end)
	}
	return at, nil
}

// tableLayouts reads a checksum of each table's columns and key, which the
// poller compares when capture reports a statement that changed a table.
func (s *Source) tableLayouts(ctx context.Context, resources []string) (map[string]int64, error) {
	layouts := make(map[string]int64, len(resources))
	for _, name := range resources {
		const q = `SELECT COALESCE(CHECKSUM_AGG(BINARY_CHECKSUM(c.name, c.column_id, c.system_type_id, c.user_type_id, c.max_length, c.precision, c.scale,
	c.collation_name, c.is_nullable, c.is_computed, COALESCE(ic.key_ordinal, 0))), 0)
FROM sys.columns c
LEFT JOIN sys.indexes i ON i.object_id = c.object_id AND i.is_primary_key = 1
LEFT JOIN sys.index_columns ic ON ic.object_id = i.object_id AND ic.index_id = i.index_id AND ic.column_id = c.column_id AND ic.key_ordinal > 0
WHERE c.object_id = OBJECT_ID(@p1)`
		var sum int64
		if err := s.db.QueryRowContext(ctx, q, quoteIdent(s.schema)+"."+quoteIdent(name)).Scan(&sum); err != nil {
			return nil, fmt.Errorf("sqlserver continuous: layout of %s: %w", name, err)
		}
		layouts[name] = sum
	}
	return layouts, nil
}

// changeEvent is one item of a poll: a change row, the end of the
// transaction at commit, or the position the poll read through.
type changeEvent struct {
	reader  *changeReader
	row     *bufferedChange
	commit  lsn
	reached lsn
	// ddl is a statement capture logged against a table, after every change
	// before it.
	ddl *tableStatement
}

// changePoller reads the change tables as a streamkit log transport.
type changePoller struct {
	source *Source
	run    *cdcRun
	stream *changeStream
	// position is where the change tables were read through.
	position lsn
	// min is where each table's reads start at the earliest: a table with no
	// anchor need not be read before its newest capture instance began.
	min      []lsn
	interval time.Duration
	// awaited is the newest position a window waited for, which the poller
	// polls quickly until it reaches.
	awaited *atomic.Pointer[lsn]
	// idle is when a poll last found nothing to read, zero once one did.
	idle time.Time
	poll *activePoll
	// queued are events the poller has to give before it polls again.
	queued []changeEvent
	// proves says the log end can be read, and proof is the one being made.
	proves bool
	proof  *logProof
}

var _ streamkit.LogTransport[changeEvent] = (*changePoller)(nil)

// activePoll is a change query streaming into feed.
type activePoll struct {
	feed   chan changeEvent
	result chan error
	cancel context.CancelFunc
	end    lsn
	tables []*cdcTable
	lower  []lsn
	// ddl is a statement past the poll's end that changed a table.
	ddl *tableStatement
}

// logProof shows capture passed a log position with no change to capture:
// a capture scan that started after the log end was read found nothing.
type logProof struct {
	target   lsn
	since    string
	baseline captureProgress
}

// bound sets where reads start: the certified position, or earlier where a
// window must learn which of its keys changed since it was planned. Each
// table's capture instances must hold its changes from there on, except a
// table not anchored yet, whose changes before its anchor are not needed.
func (p *changePoller) bound(certified lsn, work *baselineWork, starting []bool) error {
	p.position = certified
	for _, since := range work.since() {
		p.position = minLSN(p.position, since)
	}
	p.min = make([]lsn, len(p.run.tables))
	for i, ct := range p.run.tables {
		t := work.table(ct.t.name)
		// Only a held window's table replays, from where its own window was
		// planned, to see which keys changed since. Another table's reads
		// start at the certified position. Each lower bound is one the
		// table's own retained changes must serve.
		lower := certified
		switch {
		case t != nil && t.cursor != nil && !t.cursor.Merge:
			lower = t.since
		case t == nil && starting[i]:
			lower = maxLSN(certified, ct.instances[0].start.prev())
		}
		p.min[i] = lower
		plan, err := planRead(ct.t, ct.instances, lower)
		if err == nil || t == nil || t.cursor != nil {
			ct.plan = plan
			if err != nil {
				return fmt.Errorf("sqlserver continuous: %w; resync the table", err)
			}
			continue
		}
		p.min[i] = maxLSN(lower, instanceFloor(ct))
	}
	return nil
}

// instanceFloor is the position just before ct's newest capture instance
// began, below which the instance holds nothing.
func instanceFloor(ct *cdcTable) lsn { return ct.instances[len(ct.instances)-1].start.prev() }

// Receive returns the next event of the current poll, starting one when the
// last has ended and the interval has passed.
func (p *changePoller) Receive(ctx context.Context) (changeEvent, bool, error) {
	if len(p.queued) > 0 {
		e := p.queued[0]
		p.queued = p.queued[1:]
		return e, true, nil
	}
	if p.poll == nil {
		// A window may start waiting after the next poll was set.
		if wait := time.Until(p.idle.Add(p.wait())); wait > 0 && !p.idle.IsZero() {
			return changeEvent{}, false, sleep(ctx, min(wait, receiveWait))
		}
		started, err := p.start(ctx)
		if err != nil || !started {
			p.idle = time.Now()
			return changeEvent{}, false, err
		}
		if p.poll == nil {
			return p.Receive(ctx) // the start queued its events
		}
	}
	timer := time.NewTimer(receiveWait)
	defer timer.Stop()
	select {
	case e, ok := <-p.poll.feed:
		if ok {
			return e, true, nil
		}
		return p.finish(ctx)
	case <-timer.C:
		return changeEvent{}, false, nil
	case <-ctx.Done():
		return changeEvent{}, false, ctx.Err()
	}
}

// wait is how long the poller waits before it polls again with nothing to
// read: briefly while a window waits for a position it has not reached.
func (p *changePoller) wait() time.Duration {
	if at := p.awaited.Load(); at != nil && p.position.compare(*at) < 0 {
		return min(awaitInterval, p.interval)
	}
	return p.interval
}

// start plans a read from the position to the newest captured commit, short
// of where a table moves to its next capture instance or a statement changed
// one, and streams it. With nothing captured past the position, it works on
// showing capture is idle past the log end instead. It reports false when it
// has nothing to give.
func (p *changePoller) start(ctx context.Context) (bool, error) {
	if ready, err := p.refreshInstances(ctx); err != nil || !ready {
		return false, err
	}
	captured, err := p.source.maxCapturedLSN(ctx)
	if err != nil {
		return false, err
	}
	if captured.compare(p.position) <= 0 {
		return p.prove(ctx, captured)
	}
	p.proof = nil
	end, err := p.capEnd(ctx, captured)
	if err != nil {
		return false, err
	}
	ddl, err := p.source.nextStatement(ctx, p.run.tables, p.position, end)
	if err != nil {
		return false, err
	}
	if ddl != nil {
		// Changes up to the statement are read in the columns they had.
		end = ddl.at.prev()
	}
	lower := make([]lsn, len(p.run.tables))
	for i, ct := range p.run.tables {
		lower[i] = maxLSN(p.position, p.min[i])
		if ct.plan, err = planRead(ct.t, ct.instances, lower[i]); err != nil {
			if lower[i].compare(end) >= 0 {
				// Not read in this poll.
				ct.plan = readPlan{inst: &ct.instances[len(ct.instances)-1]}
				continue
			}
			return false, fmt.Errorf("sqlserver continuous: %w", err)
		}
		if err := p.source.prepareUncaptured(ctx, ct); err != nil {
			return false, err
		}
		if ct.plan.rotating && ct.plan.stop.compare(end) < 0 {
			end = ct.plan.stop
		}
	}
	if ddl != nil && end.compare(ddl.at.prev()) < 0 {
		ddl = nil // a rotation comes first, and the statement waits for a later poll
	}
	poll := &activePoll{feed: make(chan changeEvent, feedDepth), result: make(chan error, 1), end: end, ddl: ddl}
	from := map[*cdcTable]lsn{}
	for i, ct := range p.run.tables {
		if lower[i].compare(ct.upper(end)) < 0 {
			poll.tables, poll.lower = append(poll.tables, ct), append(poll.lower, lower[i])
			from[ct] = lower[i]
		}
	}
	var readers []*changeReader
	var queries []string
	var args [][]any
	for _, group := range changeGroups(poll.tables) {
		query, a := changeQuery(group, func(ct *cdcTable) lsn { return from[ct] }, end)
		readers = append(readers, newChangeReader(p.stream, group))
		queries, args = append(queries, query), append(args, a)
	}
	pollCtx, cancel := context.WithCancel(ctx)
	poll.cancel = cancel
	p.poll = poll
	go func() {
		defer close(poll.feed)
		poll.result <- p.source.pollChanges(pollCtx, readers, queries, args, poll.feed)
	}()
	return true, nil
}

// prove moves the position to the log end once capture is shown to have
// read past it with nothing to capture. The log end is read on one poll, and
// a capture scan that began after it is looked for on the next ones.
func (p *changePoller) prove(ctx context.Context, captured lsn) (bool, error) {
	if !p.proves {
		return false, nil
	}
	if p.proof == nil || p.proof.target.compare(p.position) <= 0 {
		target, since, ok, err := p.source.logEnd(ctx)
		if err != nil || !ok {
			return false, err
		}
		baseline, err := p.source.captureProgress(ctx, since)
		if err != nil {
			return false, err
		}
		p.proof = &logProof{target: target, since: since, baseline: baseline}
		return false, nil
	}
	now, err := p.source.captureProgress(ctx, p.proof.since)
	if err != nil {
		return false, err
	}
	if now.captured.compare(captured) > 0 || !now.idleSince(&p.proof.baseline) {
		return false, nil
	}
	// Capture read the span and found no change, so a statement in it is
	// all there is to give. A rotation inside it moves no change.
	for {
		ddl, err := p.source.nextStatement(ctx, p.run.tables, p.position, p.proof.target)
		if err != nil {
			return false, err
		}
		if ddl == nil {
			break
		}
		p.queued = append(p.queued, changeEvent{reached: ddl.at.prev()}, changeEvent{ddl: ddl})
		ddl.table.ddlSeen = ddl.at
	}
	p.position = p.proof.target
	p.proof = nil
	p.queued = append(p.queued, changeEvent{reached: p.position})
	return true, nil
}

// finish ends a drained poll: it checks that cleanup removed nothing the
// poll needed and moves the position to the poll's end.
func (p *changePoller) finish(ctx context.Context) (changeEvent, bool, error) {
	poll := p.poll
	p.poll = nil
	poll.cancel()
	if err := <-poll.result; err != nil {
		return changeEvent{}, false, fmt.Errorf("sqlserver continuous: read changes: %w", err)
	}
	if len(poll.tables) > 0 {
		if err := p.source.checkRetained(ctx, poll.tables, poll.lower); err != nil {
			return changeEvent{}, false, err
		}
	}
	p.position = poll.end
	p.idle = time.Time{} // read on at once: capture may be further on
	if poll.ddl != nil {
		poll.ddl.table.ddlSeen = poll.ddl.at
		p.queued = append(p.queued, changeEvent{ddl: poll.ddl})
	}
	return changeEvent{reached: poll.end}, true, nil
}

// refreshInstances reads each table's capture instances again, as an
// administrator may add one to capture new columns, or drop one.
// refreshInstances reads each table's capture instances again. It reports
// false while a table has only instances capture has not given a low
// endpoint yet, which the poll then waits for.
func (p *changePoller) refreshInstances(ctx context.Context) (bool, error) {
	starts, err := p.source.instanceStarts(ctx)
	if err != nil {
		return false, err
	}
	for _, ct := range p.run.tables {
		if sameInstances(ct.instances, starts[ct.t.name]) {
			for i := range ct.instances {
				ct.instances[i].start = starts[ct.t.name][i].start
			}
			continue
		}
		instances, err := p.source.readCaptureInstances(ctx, ct.t)
		if err != nil {
			return false, err
		}
		if len(instances) == 0 {
			return false, fmt.Errorf("sqlserver continuous: capture on %s was disabled; enable it again and resync the table", ct.t.qualified)
		}
		// A new instance has no low endpoint until capture sets it, and is
		// read from once it has.
		ready := slices.DeleteFunc(instances, func(inst captureInstance) bool { return inst.start.isZero() })
		if len(ready) == 0 {
			return false, nil
		}
		ct.instances = ready
	}
	return true, nil
}

// instanceRef is a capture instance's name and low endpoint.
type instanceRef struct {
	name  string
	start lsn
}

// instanceStarts lists every capture instance of the schema's tables, by
// table, oldest first.
func (s *Source) instanceStarts(ctx context.Context) (map[string][]instanceRef, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT OBJECT_NAME(source_object_id), capture_instance, start_lsn FROM cdc.change_tables
WHERE OBJECT_SCHEMA_NAME(source_object_id) = @p1 ORDER BY start_lsn, create_date`, s.schema)
	if err != nil {
		return nil, fmt.Errorf("sqlserver continuous: capture instances: %w", err)
	}
	defer func() { _ = rows.Close() }()
	starts := map[string][]instanceRef{}
	for rows.Next() {
		var table sql.NullString
		var ref instanceRef
		var raw []byte
		if err := rows.Scan(&table, &ref.name, &raw); err != nil {
			return nil, fmt.Errorf("sqlserver continuous: capture instances: %w", err)
		}
		// A table dropped as the query runs has no name.
		if !table.Valid {
			continue
		}
		if ref.start, err = lsnFromBytes(raw); err != nil {
			return nil, err
		}
		starts[table.String] = append(starts[table.String], ref)
	}
	return starts, rows.Err()
}

// sameInstances reports that refs name the instances a table is read from,
// each with a low endpoint.
func sameInstances(instances []captureInstance, refs []instanceRef) bool {
	if len(instances) != len(refs) {
		return false
	}
	for i, inst := range instances {
		if inst.name != refs[i].name || refs[i].start.isZero() {
			return false
		}
	}
	return true
}

// Confirm keeps nothing on the server: the stream's position is its own.
func (*changePoller) Confirm(context.Context, filament.Position) error { return nil }

// Heartbeat has no server-side consumer to keep alive.
func (*changePoller) Heartbeat(context.Context) error { return nil }

// Close stops a poll in flight and waits for its goroutine.
func (p *changePoller) Close(context.Context) error {
	if p.poll == nil {
		return nil
	}
	p.poll.cancel()
	for range p.poll.feed { //nolint:revive // drained so the poll can return
	}
	p.poll = nil
	return nil
}

// capEnd lowers end to the commit of the pollRows-th change after the
// poller's position in the table that reaches it first, so that a poll reads
// a backlog a part at a time. A poll ends on a commit, so it reads whole
// transactions.
func (p *changePoller) capEnd(ctx context.Context, end lsn) (lsn, error) {
	per := max(pollRows/max(len(p.run.tables), 1), minPollRows)
	var parts []string
	var args []any
	for i, ct := range p.run.tables {
		lower := maxLSN(p.position, p.min[i])
		plan, err := planRead(ct.t, ct.instances, lower)
		if err != nil || lower.compare(end) >= 0 || len(args) >= 2000 {
			continue
		}
		args = append(args, lower.bytes())
		parts = append(parts, fmt.Sprintf(`SELECT MAX(l) AS l FROM (SELECT TOP (%d) __$start_lsn AS l FROM cdc.%s WHERE __$start_lsn > @p%d ORDER BY __$start_lsn) x HAVING COUNT(*) = %d`,
			per, quoteIdent(plan.inst.name+"_CT"), len(args), per))
	}
	if len(parts) == 0 {
		return end, nil
	}
	var raw []byte
	err := p.source.db.QueryRowContext(ctx, "SELECT MIN(l) FROM ("+strings.Join(parts, " UNION ALL ")+") c", args...).Scan(&raw)
	if err != nil {
		return end, fmt.Errorf("sqlserver continuous: plan poll: %w", err)
	}
	if raw == nil {
		return end, nil
	}
	capped, err := lsnFromBytes(raw)
	if err != nil {
		return end, err
	}
	return minLSN(end, capped), nil
}

// switchStatement matches an ALTER TABLE ... SWITCH, which moves a table's
// or a partition's rows without a change for any of them.
var switchStatement = regexp.MustCompile(`(?is)^\s*ALTER\s+TABLE\b.*\sSWITCH\s+(PARTITION\s.*?\s)?TO\s`)

// tableStatement is what a table's history logged at one LSN.
type tableStatement struct {
	table    *cdcTable
	at       lsn
	commands []string
}

// nextStatement returns the first statement capture logged against a table in
// (from, through], other than one already handled.
func (s *Source) nextStatement(ctx context.Context, tables []*cdcTable, from, through lsn) (*tableStatement, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT OBJECT_NAME(source_object_id, DB_ID()), ddl_lsn, ddl_command
FROM cdc.ddl_history WHERE source_object_id IN (SELECT source_object_id FROM cdc.change_tables WHERE OBJECT_SCHEMA_NAME(source_object_id) = @p1)
	AND ddl_lsn > @p2 AND ddl_lsn <= @p3 ORDER BY ddl_lsn`, s.schema, from.bytes(), through.bytes())
	if err != nil {
		return nil, fmt.Errorf("sqlserver continuous: statements: %w", err)
	}
	defer func() { _ = rows.Close() }()
	// Statements logged at one LSN come back together, since a table's
	// statements are seen by LSN.
	var found *tableStatement
	for rows.Next() {
		var table sql.NullString
		var command string
		var raw []byte
		if err := rows.Scan(&table, &raw, &command); err != nil {
			return nil, fmt.Errorf("sqlserver continuous: statements: %w", err)
		}
		// A table dropped as the query runs has no name.
		if !table.Valid {
			continue
		}
		name := table.String
		at, err := lsnFromBytes(raw)
		if err != nil {
			return nil, err
		}
		if found != nil {
			if at != found.at {
				break
			}
			if name == found.table.t.name {
				found.commands = append(found.commands, command)
			}
			continue
		}
		for _, ct := range tables {
			if ct.t.name == name && at.compare(ct.ddlSeen) > 0 {
				found = &tableStatement{table: ct, at: at, commands: []string{command}}
				break
			}
		}
	}
	return found, rows.Err()
}

// pollChanges streams change queries into feed in commit order, marking the
// end of each transaction: the commit LSN changes between transactions, and
// a poll reads whole transactions.
func (s *Source) pollChanges(ctx context.Context, readers []*changeReader, queries []string, args [][]any, feed chan<- changeEvent) error {
	send := func(e changeEvent) error {
		select {
		case feed <- e:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	var last []byte
	commitLast := func() error {
		commit, err := lsnFromBytes(last)
		if err != nil {
			return err
		}
		return send(changeEvent{commit: commit})
	}
	produce := func(ctx context.Context, i int, out chan<- *bufferedChange) error {
		return s.streamChanges(ctx, &changeTap{ctx: ctx, reader: readers[i], out: out}, queries[i], args[i])
	}
	apply := func(i int, c *bufferedChange) error {
		if last != nil && !bytes.Equal(last, c.values[0]) {
			if err := commitLast(); err != nil {
				return err
			}
		}
		last = c.values[0]
		return send(changeEvent{reader: readers[i], row: c})
	}
	if len(readers) > 0 {
		if err := mergeChanges(ctx, len(readers), produce, apply); err != nil {
			return err
		}
	}
	if last != nil {
		return commitLast()
	}
	return nil
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// cdcSession decodes polls for a streamkit.LogSession and reads its
// baselines. Only the session's reader calls it.
type cdcSession struct {
	source *Source
	domain filament.DomainKey
	run    *cdcRun
	stream *changeStream
	// delivered is the certified position. A transaction at or before it is
	// read again only for the keys a pending window must not land.
	delivered lsn
	// read is how far the session has read, transactions read again
	// included, through polls that proved cleanup removed none of their
	// changes. position is how far it has decoded new transactions.
	read, position lsn
	// completed is the last position the session reported. A poll's
	// positions are reported once the poll proved cleanup removed none of
	// its changes, at its end.
	completed lsn
	// txn is the commit of the transaction being read, and replaying says it
	// is one read again.
	txn       lsn
	replaying bool
	// polling says a poll's changes are being read and its end has not
	// been. An epoch ends only where a position is reported, so it never
	// holds a change past its position, and a window is never planned
	// behind changes the session has read.
	polling  bool
	baseline *baselineWork
	// layouts are the tables' column checksums when the session opened,
	// which include every statement logged by layoutsAt, zero when the log
	// end was unknown. resumed names the tables the session reads on from a
	// certified position, without a copy.
	layouts   map[string]int64
	layoutsAt lsn
	resumed   map[string]bool
	// awaited is shared with the poller: the position a window waits for.
	awaited *atomic.Pointer[lsn]
}

// await tells the poller a window waits for at, and reports whether the
// session has read to it.
func (s *cdcSession) await(at lsn) bool {
	if !s.InTransaction() && s.read.compare(at) >= 0 {
		return true
	}
	s.awaited.Store(&at)
	return false
}

var _ streamkit.LogDecoder[changeEvent] = (*cdcSession)(nil)

// InTransaction reports a transaction, or a poll, whose end has not been read.
func (s *cdcSession) InTransaction() bool { return !s.txn.isZero() || s.polling }

// Decode applies one poll event.
func (s *cdcSession) Decode(ctx context.Context, out filament.StreamRecordSink, e changeEvent) (streamkit.LogStep, error) {
	s.run.sink = out
	switch {
	case e.row != nil:
		s.polling = true
		return s.change(ctx, out, e)
	case !e.commit.isZero():
		if e.commit != s.txn {
			return streamkit.LogStep{}, fmt.Errorf("sqlserver continuous: end of transaction %s while reading %s", e.commit, s.txn)
		}
		s.txn = lsn{}
		if s.replaying {
			s.replaying = false
			return streamkit.LogStep{}, nil
		}
		s.position = e.commit
		return streamkit.LogStep{}, out.Control(ctx, s.txnControl(filament.TxnEnd, e.commit))
	case e.ddl != nil:
		return streamkit.LogStep{}, s.statement(ctx, e.ddl)
	case !e.reached.isZero():
		if !s.txn.isZero() {
			return streamkit.LogStep{}, fmt.Errorf("sqlserver continuous: poll ended inside transaction %s", s.txn)
		}
		s.polling = false
		s.read = maxLSN(s.read, e.reached)
		if e.reached.compare(s.completed) > 0 && e.reached.compare(s.delivered) > 0 {
			s.position, s.completed = maxLSN(s.position, e.reached), e.reached
			return streamkit.LogStep{Completed: lsnPosition(e.reached)}, nil
		}
	}
	return streamkit.LogStep{}, nil
}

// change applies one change row, opening its transaction at its first.
func (s *cdcSession) change(ctx context.Context, out filament.StreamRecordSink, e changeEvent) (streamkit.LogStep, error) {
	commit, err := lsnFromBytes(e.row.values[0])
	if err != nil {
		return streamkit.LogStep{}, err
	}
	switch {
	case s.txn.isZero():
		s.txn = commit
		s.replaying = commit.compare(s.delivered) <= 0
		if !s.replaying {
			if err := out.Control(ctx, s.txnControl(filament.TxnBegin, commit)); err != nil {
				return streamkit.LogStep{}, err
			}
		}
	case commit != s.txn:
		return streamkit.LogStep{}, fmt.Errorf("sqlserver continuous: change at %s inside transaction %s", commit, s.txn)
	}
	before := s.run.emitted
	if err := s.stream.apply(e.reader, e.row); err != nil {
		return streamkit.LogStep{}, err
	}
	return streamkit.LogStep{Rows: s.run.emitted - before, Bytes: e.row.size()}, nil
}

// own decides what a change becomes. A table with no baseline under way
// takes every change. Otherwise its baseline decides.
func (s *cdcSession) own(ct *cdcTable, op rowmodel.Operation, key []string) (changeFate, error) {
	t := s.baseline.table(ct.t.name)
	if t == nil {
		if s.replaying {
			return changeDropped, nil
		}
		return changeKept, nil
	}
	return t.owns(op, key, s.txn, s.replaying)
}

// statement handles a statement capture logged against a table, once every
// change before it was read. One that changed the table's columns or key ends
// the session, unless the table has no anchor yet: its baseline reads the
// table as it is. The session that follows reads the new layout. Others, such
// as a new index, pass.
func (s *cdcSession) statement(ctx context.Context, ddl *tableStatement) error {
	name := ddl.table.t.name
	unanchored := s.baseline.unanchored(name)
	if !unanchored && slices.ContainsFunc(ddl.commands, switchStatement.MatchString) {
		return fmt.Errorf("sqlserver continuous: a statement at %s switched rows of %s (%s), which change tables do not record; resync the table, "+
			"rebuilding a destination that keeps its rows through a resync", ddl.at, ddl.table.t.qualified, strings.Join(ddl.commands, "; "))
	}
	if s.resumed[name] && (s.layoutsAt.isZero() || ddl.at.compare(s.layoutsAt) <= 0) {
		// The layouts the session opened with may already include the
		// statement, so comparing with them proves nothing. Capture logs
		// only statements that change columns or switch rows.
		return fmt.Errorf("sqlserver continuous: a statement at %s, logged before the stream resumed, changed the columns of %s (%s); resync the table, after creating a capture instance that captures its columns if it added any",
			ddl.at, ddl.table.t.qualified, strings.Join(ddl.commands, "; "))
	}
	layouts, err := s.source.tableLayouts(ctx, []string{name})
	if err != nil || layouts[name] == s.layouts[name] {
		return err
	}
	if unanchored {
		// The copy has not begun, and would read the columns the session
		// opened with.
		return fmt.Errorf("sqlserver continuous: a statement at %s changed the columns of %s (%s) before its copy began; restart the stream to copy it with its columns now",
			ddl.at, ddl.table.t.qualified, strings.Join(ddl.commands, "; "))
	}
	return fmt.Errorf("sqlserver continuous: a statement at %s changed the columns of %s (%s); resync the table, after creating a capture instance that captures its columns if it added any",
		ddl.at, ddl.table.t.qualified, strings.Join(ddl.commands, "; "))
}

func (s *cdcSession) txnControl(kind filament.ControlKind, commit lsn) filament.Control {
	return filament.Control{Kind: kind, Domain: s.domain, Position: lsnPosition(commit), TxnID: commit.String()}
}

// size is the bytes a change row carries.
func (c *bufferedChange) size() int64 {
	var n int
	for _, v := range c.values {
		n += len(v)
	}
	return int64(n)
}
