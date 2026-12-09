package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/streamkit"
)

// pgTransport is a pgoutput replication connection as a streamkit log
// transport. The session's pump is its only user, so the connection is never
// used from two goroutines. acknowledged is what standby status reports, and
// only Confirm advances it, so confirmed_flush_lsn never passes certified
// progress however far decoding runs ahead.
type pgTransport struct {
	conn         *pgconn.PgConn
	acknowledged pglogrepl.LSN
}

var _ streamkit.LogTransport[walEvent] = (*pgTransport)(nil)

// Receive waits briefly for the next WAL message. A keepalive is an event
// with no data.
func (t *pgTransport) Receive(ctx context.Context) (walEvent, bool, error) {
	// A short receive deadline gives queued acknowledgements bounded service
	// latency without using PgConn from another goroutine.
	receive, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	raw, err := t.conn.ReceiveMessage(receive)
	cancel()
	if err != nil {
		if ctx.Err() == nil && pgconn.Timeout(err) {
			return walEvent{}, false, nil
		}
		return walEvent{}, false, fmt.Errorf("postgres continuous: receive WAL: %w", err)
	}
	event, err := t.receiveWAL(ctx, raw)
	if err != nil || event == nil {
		return walEvent{}, false, err
	}
	return *event, true, nil
}

// Confirm reports a certified position as written, flushed and applied.
func (t *pgTransport) Confirm(ctx context.Context, through filament.Position) error {
	lsn, err := pglogrepl.ParseLSN(string(through.Value))
	if err != nil {
		return err
	}
	if err := t.status(ctx, lsn); err != nil {
		return err
	}
	t.acknowledged = lsn
	return nil
}

// Heartbeat repeats the last confirmed position.
func (t *pgTransport) Heartbeat(ctx context.Context) error { return t.status(ctx, t.acknowledged) }

// Close ends the replication connection, dropping nothing.
func (t *pgTransport) Close(ctx context.Context) error { return t.conn.Close(ctx) }

func (t *pgTransport) status(ctx context.Context, lsn pglogrepl.LSN) error {
	return pglogrepl.SendStandbyStatusUpdate(ctx, t.conn, pglogrepl.StandbyStatusUpdate{WALWritePosition: lsn, WALFlushPosition: lsn, WALApplyPosition: lsn})
}

func (t *pgTransport) receiveWAL(ctx context.Context, raw pgproto3.BackendMessage) (*walEvent, error) {
	switch m := raw.(type) {
	case *pgproto3.ErrorResponse:
		return nil, pgconn.ErrorResponseToPgError(m)
	case *pgproto3.CopyData:
		if len(m.Data) == 0 {
			return nil, nil
		}
		switch m.Data[0] {
		case pglogrepl.PrimaryKeepaliveMessageByteID:
			keepalive, err := pglogrepl.ParsePrimaryKeepaliveMessage(m.Data[1:])
			if err != nil {
				return nil, err
			}
			if keepalive.ReplyRequested {
				if err := t.status(ctx, t.acknowledged); err != nil {
					return nil, err
				}
			}
			return &walEvent{progress: keepalive.ServerWALEnd}, nil
		case pglogrepl.XLogDataByteID:
			data, err := pglogrepl.ParseXLogData(m.Data[1:])
			if err != nil {
				return nil, err
			}
			return &walEvent{data: append([]byte(nil), data.WALData...), start: data.WALStart}, nil
		default:
			return nil, fmt.Errorf("postgres continuous: unexpected replication message %q", m.Data[0])
		}
	default:
		return nil, fmt.Errorf("postgres continuous: unexpected protocol message %T", raw)
	}
}
