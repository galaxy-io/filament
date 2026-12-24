package httpapi

import (
	"context"
	"errors"
	"fmt"

	"github.com/galaxy-io/filament/connectors/http/internal/atomicwatermark"
	"github.com/galaxy-io/filament/connectors/http/manifest"
)

var errReadLimit = errors.New("HTTP resource read limit reached")

// readGuard keeps incomplete, unordered scans from committing a new watermark.
// Only the normal end of a complete scan drains the terminal checkpoint through
// the sink's acknowledgement path. Limited and interrupted reads replay.
type readGuard struct {
	sink         recordSink
	completeOnly bool
	seen         map[string]bool
	count, limit int
	key          []string
}

func (g *readGuard) Push(rec record) error {
	if g.seen != nil {
		if g.seen[rec.ID] {
			return resourceScoped(fmt.Errorf("resource %s repeated a primary key during pagination", rec.Resource))
		}
		g.seen[rec.ID] = true
	}
	g.key = rec.Key
	if g.completeOnly {
		rec.Key = nil
	}
	if err := g.sink.Push(rec); err != nil {
		return err
	}
	g.count++
	if g.limit > 0 && g.count >= g.limit {
		return errReadLimit
	}
	return nil
}

func (g *readGuard) PushBatch(records []record) error {
	for _, rec := range records {
		if err := g.Push(rec); err != nil {
			return err
		}
	}
	return nil
}

func (g *readGuard) Checkpoint(resource, token string) error {
	return checkpointResponseCursor(g.sink, resource, token)
}

func (c *Connector) extractResource(ctx context.Context, res manifest.Resource, sink recordSink, parent Capture) error {
	for _, field := range res.RequiredConfig {
		if c.creds[field] == "" {
			return resourceScoped(fmt.Errorf("%s requires %s", res.Name, field))
		}
	}
	guard := &readGuard{sink: sink, limit: c.limit}
	if res.RestartOnResume && len(res.PrimaryKey) > 0 {
		guard.seen = map[string]bool{}
	}
	guard.completeOnly = res.Incremental != nil && res.Incremental.CommitOnComplete && c.incrementalEnabled(res.Name, res.Name)
	err := c.readResource(ctx, res, guard, parent)
	limited := errors.Is(err, errReadLimit)
	if err != nil && !limited {
		return err
	}
	if !guard.completeOnly {
		return nil
	}
	mark := ""
	if guard.count > 0 && len(guard.key) > 0 {
		mark = guard.key[0]
	}
	if res.Parent != nil {
		return c.holdChildWatermark(res, mark, limited)
	}
	if limited || mark == "" {
		return nil
	}
	return checkpointResponseCursor(sink, res.Name, mark)
}

// childWatermark collects the watermark of a commit_on_complete child across
// its parents. A read cut short by a limit leaves it incomplete.
type childWatermark struct {
	max        *atomicwatermark.Watermark
	incomplete bool
}

// holdChildWatermark records one finished parent without committing it, because
// the child's single watermark is only safe once every parent has been read.
func (c *Connector) holdChildWatermark(res manifest.Resource, mark string, limited bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	held := c.childWatermarks[res.Name]
	if held == nil {
		cmp, err := atomicwatermark.ForName(res.Incremental.Comparator)
		if err != nil {
			return err
		}
		maximum, err := atomicwatermark.New(cmp, "")
		if err != nil {
			return err
		}
		held = &childWatermark{max: maximum}
		c.childWatermarks[res.Name] = held
	}
	held.incomplete = held.incomplete || limited
	if mark == "" {
		return nil
	}
	_, err := held.max.Observe(mark)
	return err
}

// commitChildWatermark saves the largest cursor seen across all parents. Call it
// only after every parent finished without an error.
func (c *Connector) commitChildWatermark(res manifest.Resource, sink recordSink) error {
	c.mu.Lock()
	held := c.childWatermarks[res.Name]
	c.mu.Unlock()
	if held == nil || held.incomplete || held.max.Current() == "" {
		return nil
	}
	return checkpointResponseCursor(sink, res.Name, held.max.Current())
}
