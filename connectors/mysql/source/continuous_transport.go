package mysql

import (
	"context"
	"errors"
	"time"

	"github.com/go-mysql-org/go-mysql/replication"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/streamkit"
)

// binlogTransport is a binlog dump connection as a streamkit log transport.
// MySQL keeps no replica state, so there is nothing to confirm: the binlog is
// kept for its retention period whoever has read it.
type binlogTransport struct {
	flavor   flavor
	syncer   *replication.BinlogSyncer
	streamer *replication.BinlogStreamer
}

var _ streamkit.LogTransport[*replication.BinlogEvent] = (*binlogTransport)(nil)

// Receive waits briefly for the next binlog event.
func (t *binlogTransport) Receive(ctx context.Context) (*replication.BinlogEvent, bool, error) {
	receive, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	ev, err := t.streamer.GetEvent(receive)
	cancel()
	if err == nil {
		return ev, true, nil
	}
	if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return nil, false, nil
	}
	return nil, false, t.flavor.continuousErrorf("receive binlog: %w", err)
}

// Confirm has nothing to release.
func (*binlogTransport) Confirm(context.Context, filament.Position) error { return nil }

// Heartbeat has nothing to report. The syncer answers the server's own.
func (*binlogTransport) Heartbeat(context.Context) error { return nil }

// Close ends the dump connection.
func (t *binlogTransport) Close(context.Context) error {
	t.syncer.Close()
	return nil
}
