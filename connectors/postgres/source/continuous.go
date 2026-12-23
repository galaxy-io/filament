package postgres

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/internal/stream"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/streamkit"
)

var _ filament.StreamSource = (*Source)(nil)

// OpenStream opens one persistent pgoutput session. Baselines are read in
// windows between WAL reads, each window its own epoch (see baseline.go).
func (s *Source) OpenStream(ctx context.Context, opts filament.StreamOpenOpts) (_ filament.StreamSession, result error) {
	lifecycle, err := stream.NewSourceLifecycle(opts.Attempt, opts.CheckAuthority)
	if err != nil {
		return nil, err
	}
	// Workers carry admitted identity directly. Derive the same consumer name
	// as planning.
	plan, err := s.PlanReplicationStream(filament.ReplicationStreamPlanningRequest{ReplicationStreamID: opts.Attempt.StreamID, Config: filament.NewConfig(nil)})
	if err != nil {
		return nil, err
	}
	if s.slotName != defaultSlotName && s.slotName != plan.ConsumerName {
		return nil, errors.New("postgres continuous: configured slot does not match admitted stream")
	}
	s = s.boundTo(plan.ConsumerName)
	if s.pool == nil || len(opts.Resources) == 0 {
		return nil, errors.New("postgres continuous: configured source and resources required")
	}
	if s.snapshotMode != filament.SnapshotNone && s.snapshotMode != filament.SnapshotInitial {
		return nil, errors.New("postgres continuous: unsupported snapshot mode")
	}
	if err := lifecycle.CheckAuthority(ctx); err != nil {
		return nil, err
	}
	tracked, err := s.trackedTables(ctx, opts.Resources)
	if err != nil {
		return nil, err
	}
	if err := s.ensurePublication(ctx, opts.Resources); err != nil {
		return nil, err
	}
	conn, err := s.replicationConn(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		if result != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_ = conn.Close(cleanup)
		}
	}()
	system, err := pglogrepl.IdentifySystem(ctx, conn)
	if err != nil {
		return nil, err
	}
	domain := filament.DomainKey{Domain: "postgres:" + s.slotName, Incarnation: fmt.Sprintf("%s/%d/%s", system.SystemID, system.Timeline, system.DBName)}
	positions, cursors, err := streamkit.SplitBaselineCursors(domain, BaselineCodec, opts.CommittedPositions)
	if err != nil {
		return nil, err
	}
	start, slot, err := s.resumeStream(ctx, conn, domain, positions)
	if err != nil {
		return nil, err
	}
	// The changes a baseline table's anchor sees are in its windows, and it has
	// no use for any before its anchor, so the decoder drops both.
	decoder := &pgCDCRun{partialUpdates: opts.PartialUpdates, schema: s.schema, resources: append([]string(nil), opts.Resources...), tracked: tracked, relations: map[uint32]*cdcRelation{}, floors: map[string]cdcPosition{}, anchors: map[string]pgSnapshot{}, retains: opts.Retains, appends: opts.Appends}
	work, planned, err := s.planBaselines(ctx, opts, cursors, len(positions) == 0, decoder)
	if err != nil {
		return nil, err
	}
	activated := streamkit.PendingMembers(opts)
	if work != nil {
		activated = nil
	}
	if err := lifecycle.CheckAuthority(ctx); err != nil {
		return nil, err
	}
	if err := pglogrepl.StartReplication(ctx, conn, s.slotName, start, pglogrepl.StartReplicationOptions{PluginArgs: []string{"proto_version '1'", "publication_names '" + s.publication + "'"}}); err != nil {
		return nil, err
	}
	// A table that rejoins the stream waits until the log is read to here.
	head, err := currentLSNFrom(ctx, s.pool)
	if err != nil {
		return nil, err
	}
	wal := &walSession{replayThrough: head, domain: domain, start: start, position: start, source: s, baseline: work, decoder: decoder}
	baselines := streamkit.NewBaselines(streamkit.BaselinesOptions{Domain: domain, Codec: BaselineCodec, Tables: planned, Reader: wal, MembershipRevision: opts.MembershipRevision})
	sessionOpts := streamkit.LogSessionOptions[walEvent]{
		Fresh: len(positions) == 0,
		Name:  "postgres continuous", Domain: domain, Codec: LSNCodec{},
		Start: walPosition(start), Confirmed: walPosition(slot.start),
		Lifecycle: lifecycle, CheckAuthority: opts.CheckAuthority,
		Transport: &pgTransport{conn: conn, acknowledged: slot.start}, Decoder: wal,
		Activated: activated, HeartbeatInterval: standbyStatusInterval,
		// PostgreSQL sends nothing while it decodes a large transaction, so
		// silence proves nothing. Its keepalives say how far it has read.
		Head: walPosition(head), Polled: true,
		CurrentHead: func(ctx context.Context) (filament.Position, error) {
			now, err := currentLSNFrom(ctx, s.pool)
			return walPosition(now), err
		},
		OnMembership: baselines.MembershipChanged,
	}
	if baselines != nil {
		sessionOpts.Turn = baselines
	}
	return streamkit.NewLogSession(ctx, sessionOpts)
}

// trackedTables loads each streamed table's schema, which must have a key.
func (s *Source) trackedTables(ctx context.Context, resources []string) (map[string]*cdcTable, error) {
	tracked := map[string]*cdcTable{}
	for _, resource := range resources {
		if _, exists := tracked[resource]; exists {
			return nil, errors.New("postgres continuous: duplicate resource")
		}
		model, err := s.Schema(ctx, resource)
		if err != nil {
			return nil, err
		}
		if len(model.PrimaryKey) == 0 {
			return nil, fmt.Errorf("postgres continuous: %s requires a primary key", resource)
		}
		tracked[resource] = &cdcTable{schema: model, pks: model.PrimaryKey}
	}
	return tracked, nil
}

// boundTo copies the source onto an admitted stream's slot and, when managed,
// the publication that takes its name.
func (s *Source) boundTo(consumer string) *Source {
	bound := *s
	bound.slotName = consumer
	if bound.managePublication {
		bound.publication = consumer
	}
	return &bound
}

type walEvent struct {
	data     []byte
	start    pglogrepl.LSN
	progress pglogrepl.LSN
}

// walSession decodes pgoutput for a streamkit.LogSession and reads baseline
// windows for its streamkit.Baselines. Only the session's reader calls it.
type walSession struct {
	// An earlier execution may have committed SQL batches beyond the last
	// checkpoint. Bound that uncertain interval once, when the slot opens.
	replayThrough pglogrepl.LSN
	domain        filament.DomainKey
	decoder       *pgCDCRun
	start         pglogrepl.LSN
	source        *Source
	// position is the last complete WAL position the session reported, which
	// baseline epochs carry unchanged.
	position pglogrepl.LSN
	baseline *baselineWork
	repair   *toastWindow
	txn      string
	skip     bool
}

var (
	_ streamkit.LogReadGuard         = (*walSession)(nil)
	_ streamkit.LogDecoder[walEvent] = (*walSession)(nil)
	_ streamkit.BaselineReader       = (*walSession)(nil)
)

// InTransaction reports a decoded BEGIN without its COMMIT.
func (s *walSession) InTransaction() bool { return s.txn != "" }

// Decode applies one WAL message. A keepalive carries no data, only the
// position the server has decoded and sent everything before.
func (s *walSession) Decode(ctx context.Context, out filament.StreamRecordSink, event walEvent) (streamkit.LogStep, error) {
	if len(event.data) == 0 {
		return streamkit.LogStep{Through: walPosition(event.progress)}, s.finishRepair(event.progress)
	}
	s.decoder.sink = out
	before := s.decoder.emitted
	completed, err := s.decodeEvent(ctx, out, event)
	if err != nil {
		return streamkit.LogStep{}, err
	}
	step := streamkit.LogStep{Rows: s.decoder.emitted - before, Bytes: int64(len(event.data))}
	if completed != 0 {
		if s.repair != nil {
			delete(s.repair.writers, s.decoder.xid)
		}
		step.Completed = walPosition(completed)
	}
	return step, s.finishRepair(completed)
}

// identityRefusal checks the leaf identities of resource for checkLeaves, before
// the change that follows a RELATION message is decoded.
func (s *walSession) identityRefusal(ctx context.Context, resource string) (refusal, err error) {
	catalog, err := s.catalog(ctx)
	if err != nil {
		return nil, err
	}
	return s.source.identityRefusal(ctx, catalog, resource, true)
}

// catalog returns what a catalog read during the log read goes through. A TOAST
// repair snapshot may hold the pool's only connection until the decoder reaches
// the end of the repair, and the decoder waits on the read. While a repair is
// open the read takes a connection of its own, which ends with the repair.
func (s *walSession) catalog(ctx context.Context) (catalogQuerier, error) {
	if s.repair == nil {
		return s.source.pool, nil
	}
	if s.repair.catalog == nil {
		conn, err := s.source.catalogConn(ctx)
		if err != nil {
			return nil, err
		}
		s.repair.catalog = conn
	}
	return s.repair.catalog, nil
}

// checkRelation rejects a layout that changes under the session rather than
// silently parsing WAL into an obsolete Arrow schema. Restart with a reviewed
// schema after such a failure.
func (s *walSession) checkRelation(m *pglogrepl.RelationMessage) error {
	if _, ok := s.decoder.tracked[m.RelationName]; !ok || m.Namespace != s.decoder.schema {
		return nil
	}
	previous := s.decoder.relations[m.RelationID]
	if previous == nil || previous.provisional || reflect.DeepEqual(previous.message, m) {
		return nil
	}
	return errors.New("postgres continuous: relation changed during session")
}

// layoutDrift compares a WAL layout with the schema its table is read into,
// and reports separately whether a key column is affected.
func layoutDrift(m *pglogrepl.RelationMessage, table *cdcTable) (key bool, drift error) {
	for _, f := range table.schema.Fields {
		err := columnDrift(m, f)
		if err == nil {
			continue
		}
		drift = cmp.Or(drift, err)
		key = key || slices.Contains(table.pks, f.Name)
	}
	return key, drift
}

func columnDrift(m *pglogrepl.RelationMessage, f rowmodel.Field) error {
	i := slices.IndexFunc(m.Columns, func(c *pglogrepl.RelationMessageColumn) bool { return c.Name == f.Name })
	if i < 0 {
		return fmt.Errorf("postgres continuous: a change to %s lacks column %s, which was added or selected after it; resync the table", m.RelationName, f.Name)
	}
	if typ, _ := typeFor(m.Columns[i].DataType, f); typ.logical != f.Logical {
		return fmt.Errorf("postgres continuous: the type of %s.%s changed after a change was logged; resync the table", m.RelationName, f.Name)
	}
	return nil
}

// resumeStream checks certified progress against retained WAL before starting I/O.
func (s *Source) resumeStream(ctx context.Context, conn *pgconn.PgConn, domain filament.DomainKey, positions filament.DomainPositions) (pglogrepl.LSN, replicationSlotState, error) {
	var resume pglogrepl.LSN
	var err error
	for d, p := range positions {
		if d != domain {
			return 0, replicationSlotState{}, filament.ErrPositionIncomparable
		}
		if err := (LSNCodec{}).Validate(p); err != nil {
			return 0, replicationSlotState{}, err
		}
		resume, err = pglogrepl.ParseLSN(string(p.Value))
		if err != nil {
			return 0, replicationSlotState{}, err
		}
	}
	if len(positions) > 0 {
		var exists bool
		if err := s.pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_replication_slots WHERE slot_name=$1)", s.slotName).Scan(&exists); err != nil {
			return 0, replicationSlotState{}, err
		}
		if !exists {
			return 0, replicationSlotState{}, errors.New("postgres continuous: certified slot is missing; refusing to skip retained WAL")
		}
	}
	// Each baseline takes a snapshot of its own.
	slot, err := s.ensureReplicationSlot(ctx, conn, "NOEXPORT_SNAPSHOT")
	if err != nil {
		return 0, replicationSlotState{}, err
	}
	start := slot.start
	if len(positions) > 0 {
		if resume < slot.start {
			return 0, replicationSlotState{}, fmt.Errorf("postgres continuous: certified position %s is behind slot %s", resume, slot.start)
		}
		start = resume
	}
	current, err := s.currentLSN(ctx)
	if err != nil {
		return 0, replicationSlotState{}, err
	}
	if start > current {
		return 0, replicationSlotState{}, errors.New("postgres continuous: resume position is ahead of server WAL")
	}

	return start, slot, nil
}

// decodeEvent preserves transaction controls and validates layouts before rows.
func (s *walSession) decodeEvent(ctx context.Context, out filament.StreamRecordSink, event walEvent) (pglogrepl.LSN, error) {
	var end pglogrepl.LSN
	msg, err := pglogrepl.Parse(event.data)
	if err != nil {
		return 0, err
	}
	switch m := msg.(type) {
	case *pglogrepl.BeginMessage:
		if s.txn != "" {
			return 0, errors.New("postgres continuous: nested transaction")
		}
		s.txn = strconv.FormatUint(uint64(m.Xid), 10)
		s.skip = m.FinalLSN < s.start
		if !s.skip {
			s.baseline.applied(m.Xid)
			if err := s.boundRecent(ctx); err != nil {
				return 0, err
			}
		}
		if !s.skip {
			if err := out.Control(ctx, filament.Control{Kind: filament.TxnBegin, Domain: s.domain, Position: walPosition(m.FinalLSN), TxnID: s.txn}); err != nil {
				return 0, err
			}
		}
	case *pglogrepl.RelationMessage:
		if err := s.checkRelation(m); err != nil {
			return 0, err
		}
	case *pglogrepl.CommitMessage:
		if s.txn == "" {
			return 0, errors.New("postgres continuous: commit without begin")
		}
		if !s.skip {
			if err := out.Control(ctx, filament.Control{Kind: filament.TxnEnd, Domain: s.domain, Position: walPosition(m.TransactionEndLSN), TxnID: s.txn}); err != nil {
				return 0, err
			}
			end = m.TransactionEndLSN
		}
		s.txn = ""
	}
	if _, ok := msg.(*pglogrepl.RelationMessage); ok || !s.skip {
		covered, err := s.reconcileToast(ctx, msg, event.start)
		if err != nil || covered {
			return 0, err
		}
		if _, err := s.decoder.processMessage(msg, event.start); err != nil {
			return 0, err
		}
		if err := s.decoder.checkLeaves(ctx, s.identityRefusal); err != nil {
			return 0, err
		}
	}
	return end, nil
}

// validateContinuousConfig is pure admission shared by API validation and compilation.
func validateContinuousConfig(cfg filament.Config, resources []string) error {
	if cfg.String("replication") != replicationCDC {
		return errors.New("postgres continuous requires replication=cdc")
	}
	switch filament.SnapshotMode(cfg.String("snapshot_mode")) {
	case "", filament.SnapshotNone, filament.SnapshotInitial:
	default:
		return errors.New("postgres continuous: unsupported snapshot mode")
	}
	if len(resources) == 0 {
		return errors.New("postgres continuous requires explicit table selection")
	}
	seen := make(map[string]bool, len(resources))
	for _, resource := range resources {
		if resource == "" || seen[resource] {
			return errors.New("postgres continuous requires distinct, nonempty table names")
		}
		seen[resource] = true
	}
	return nil
}
