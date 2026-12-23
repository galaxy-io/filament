//go:build integration

package testutil

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/streamkit"
)

type DrainOptions struct {
	StreamID           string
	Resources, Pending []string
	Positions          filament.DomainPositions
	MaxRecords         int
}

type drainCollector interface {
	filament.StreamRecordSink
	setPositions(filament.DomainPositions)
}

// CollectSink flushes every row synchronously, so controls need no extra flush.
func (*CollectSink) Control(context.Context, filament.Control) error { return nil }
func (s *CollectSink) setPositions(p filament.DomainPositions)       { s.Positions = p }

func (s *CollectSink) LogPosition(t testing.TB, codec string) string {
	t.Helper()
	for _, p := range s.Positions {
		if p.Codec == codec {
			return string(p.Value)
		}
	}
	t.Fatalf("missing %s position in %v", codec, s.Positions)
	return ""
}

// Drain collects complete epochs through a fixed head. Only acknowledged
// coverage is available to the next session, including after a read error.
func Drain(ctx context.Context, src filament.StreamSource, out drainCollector, opts DrainOptions) (err error) {
	if opts.StreamID == "" {
		opts.StreamID = "integration"
	}
	if opts.MaxRecords == 0 {
		opts.MaxRecords = 1000
	}
	membership := map[string]filament.ReplicationStreamResourceStatus{}
	for _, name := range opts.Resources {
		membership[name] = filament.ReplicationStreamResourceActive
	}
	for _, name := range opts.Pending {
		membership[name] = filament.ReplicationStreamResourcePending
	}
	positions := filament.DomainPositions{}
	maps.Copy(positions, opts.Positions)
	streamkit.DropBaselineCursors(positions, opts.Pending)
	out.setPositions(positions)
	session, err := src.OpenStream(ctx, filament.StreamOpenOpts{Resources: opts.Resources, CommittedPositions: positions.Clone(), Membership: membership, MembershipRevision: 1, Attempt: filament.AttemptRef{RunID: "run", ExecutionID: "execution", StreamID: opts.StreamID, Generation: 1, Token: 1}, CheckAuthority: func(context.Context) error { return nil }})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, session.Close(context.WithoutCancel(ctx))) }()
	drain := session.(filament.DrainableSession)
	revision := int64(1)
	for {
		done, err := drain.DrainComplete(ctx)
		if err != nil || done {
			return err
		}
		coverage, err := session.Read(ctx, out, filament.Boundary{MaxRecords: opts.MaxRecords, MaxWait: 200 * time.Millisecond, MaxAge: time.Second})
		if err != nil {
			return err
		}
		if len(coverage.Positions) == 0 {
			continue
		}
		if err := session.Acknowledge(ctx, coverage); err != nil {
			return err
		}
		maps.Copy(positions, coverage.Positions)
		if observer, ok := session.(filament.StreamMembershipObserver); ok && len(coverage.Activated) > 0 {
			revision++
			observer.MembershipChanged(revision)
		}
	}
}
