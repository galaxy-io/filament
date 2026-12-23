package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/galaxy-io/filament"
)

// A long-lived executor has no Kubernetes workload to probe. One dedicated
// session holds a lock per claimed drain until clean shutdown of its sink.
// An unproven cleanup keeps the lock until the executor itself exits.
type drainWorker struct {
	mu   sync.Mutex
	conn *pgx.Conn
}

// WatchDrainWorker must be called before mounting the worker's engine. Loss
// of this session must stop the executor. Never reconnect and silently lose
// the evidence for attempts that are still running.
func (s *Store) WatchDrainWorker(ctx context.Context, failed chan<- error) error {
	connect, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, err := pgx.ConnectConfig(connect, s.pool.Config().ConnConfig.Copy())
	if err != nil {
		return err
	}
	w := &drainWorker{conn: conn}
	s.worker = w
	go func() {
		defer func() {
			w.mu.Lock()
			defer w.mu.Unlock()
			_ = conn.Close(context.Background())
		}()
		tick := time.NewTicker(5 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if err := w.command("SELECT 1"); err != nil {
					select {
					case failed <- fmt.Errorf("bounded CDC worker session lost: %w", err):
					case <-ctx.Done():
					}
					return
				}
			}
		}
	}()
	return nil
}

func (w *drainWorker) command(query string, args ...any) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	// A canceled claim must not tear down the session for other drains.
	c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := w.conn.Exec(c, query, args...)
	return err
}

// Use negative keys to separate attempt tokens from other advisory locks.
func (w *drainWorker) release(token int64) {
	_ = w.command("SELECT pg_advisory_unlock($1::bigint)", -token)
}

// DrainWorkerGone only accepts attempts that registered a worker lock
// before claim. Tokens never repeat, so a released lock cannot be reclaimed.
func (s *Store) DrainWorkerGone(ctx context.Context, lease filament.LeaseToken) (bool, error) {
	if !strings.Contains(lease.Attempt.ExecutionID, "/worker/") {
		return false, nil
	}
	var gone bool
	err := s.pool.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock($1::bigint)", -lease.Attempt.Token).Scan(&gone)
	return gone, err
}

// ExpiredDrainRuns finds fenced terminal runs outside the stale-run scan.
func (s *Store) ExpiredDrainRuns(ctx context.Context) ([]filament.RunState, error) {
	ids, err := s.q.ExpiredDrainRuns(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]filament.RunState, 0, len(ids))
	for _, id := range ids {
		r, err := s.LoadRun(ctx, filament.TenantID(id.TenantID), filament.RunID(id.ID))
		if errors.Is(err, filament.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if r.EndedAt != nil {
			out = append(out, r)
		}
	}
	return out, nil
}
