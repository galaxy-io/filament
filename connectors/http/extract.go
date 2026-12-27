package httpapi

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/connectors/http/incremental"
	"github.com/galaxy-io/filament/connectors/http/manifest"
	"github.com/galaxy-io/filament/connectors/http/pagination"
	"github.com/galaxy-io/filament/connectors/http/response"
	"github.com/galaxy-io/filament/connectors/http/template"
)

// Extract runs a full extraction across all enabled resources.
func (c *Connector) Extract(ctx context.Context, sink recordSink, opts extractOptions) error {
	c.observe = opts.Observe
	c.watermarkReported.Clear()
	defer func() {
		c.observe = nil
		c.watermarkReported.Clear()
	}()
	return c.extract(ctx, sink, opts)
}

func (c *Connector) extract(ctx context.Context, sink recordSink, opts extractOptions) error {
	c.limit = opts.Limit
	c.resumeExports = opts.ResumeExports
	c.resumeStates = maps.Clone(opts.ResumeStates)
	c.resumeWatermarks = opts.ResumeWatermarks
	c.incrementalLookbacks = opts.IncrementalLookbacks
	c.incrementalResources = opts.IncrementalResources
	c.buildEnabledFilter(opts.EnabledResources)
	c.buildResourceFilter(opts.Resources)
	c.resetParentPagination()
	c.mu.Lock()
	c.parentRecords = make(map[string][]Capture)
	c.limitedReads = make(map[string]bool)
	c.childWatermarks = make(map[string]*childWatermark)
	c.mu.Unlock()

	requests, err := requestResources(c.manifest.Resources, opts.Resources)
	if err != nil {
		return err
	}
	topLevel, children := manifest.Split(c.filteredResources(requests))
	if opts.Failures != nil {
		return c.extractIsolated(ctx, sink, opts.Failures, topLevel, children)
	}

	outcomes := c.extractConcurrent(ctx, topLevel, sink)

	var succeeded int
	var firstErr error
	for _, err := range outcomes {
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
		} else {
			succeeded++
		}
	}
	if firstErr != nil {
		return fmt.Errorf("extraction failed (%d/%d resources succeeded): %w", succeeded, len(topLevel), firstErr)
	}

	sortedChildren := manifest.SortResources(children)
	var childErr error
	for _, res := range sortedChildren {
		// An earlier child may be this export's parent index. Never freeze a
		// partial capture set after an ancestor failed to enumerate completely.
		if res.Mode == "export" && childErr != nil {
			continue
		}
		if res.Mode != "export" && len(c.snapshotCaptures(res.Parent.Resource)) == 0 {
			continue
		}
		if err := c.extractChildResource(ctx, res, sink); err != nil {
			if childErr == nil {
				childErr = err
			}
		}
	}
	if childErr != nil {
		return fmt.Errorf("child resource extraction failed: %w", childErr)
	}
	return nil
}

// extractConcurrent reads top-level resources in parallel. A resource with an
// after list starts once every listed resource in this run has finished,
// whatever its outcome: a failed dependency already fails the run, and reading
// the waiting resource later is always consistent. Listed resources outside
// this run are ignored. Validation rejects cycles, so the waits terminate.
func (c *Connector) extractConcurrent(ctx context.Context, resources []manifest.Resource, sink recordSink) []error {
	outcomes := make([]error, len(resources))
	var wg sync.WaitGroup

	done := make(map[string]chan struct{}, len(resources))
	for _, res := range resources {
		done[res.Name] = make(chan struct{})
	}

	for i, res := range resources {
		wg.Add(1)
		go func(idx int, res manifest.Resource) {
			defer wg.Done()
			defer close(done[res.Name])
			for _, name := range res.After {
				ch, ok := done[name]
				if !ok {
					continue
				}
				select {
				case <-ch:
				case <-ctx.Done():
					outcomes[idx] = ctx.Err()
					return
				}
			}
			err := c.extractResource(ctx, res, sink, nil)
			outcomes[idx] = err
		}(i, res)
	}

	wg.Wait()
	return outcomes
}

func (c *Connector) extractChildResource(ctx context.Context, res manifest.Resource, sink recordSink) error {
	parents := c.snapshotCaptures(res.Parent.Resource)
	parents = filterParentsWithPathParams(res, parents)
	if res.Mode == "export" {
		return c.runExport(ctx, res, sink, parents)
	}
	if res.Parent.Since != "" {
		var err error
		if parents, err = c.gateParents(res, parents); err != nil {
			return err
		}
	}
	if len(parents) == 0 {
		return nil
	}

	// A fan-out child with commit_on_complete shares one guard across all
	// parents, so the watermark only advances once every parent finished.
	// A failed or interrupted fan-out drains nothing and replays.
	var guard *readGuard
	if res.Incremental != nil && res.Incremental.CommitOnComplete && c.incrementalEnabled(res.Name, res.Name) {
		var err error
		guard, err = newReadGuard(sink, c.limit, res, true)
		if err != nil {
			return err
		}
		// A truncated ancestor read leaves a partial parent set, so the
		// watermark must not advance from the captured parents alone.
		if c.ancestorLimited(res) {
			guard.markLimited()
		}
	}

	concurrency := res.Parent.Concurrency
	if concurrency <= 0 {
		concurrency = defaultChildConcurrency
	}
	c.observe.Report(filament.SourceProgress{
		Kind:         filament.SourceProgressFanOutStarted,
		Resource:     res.Name,
		ParentsTotal: int64(len(parents)),
	})

	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(concurrency)

	for _, parent := range parents {
		g.Go(func() error {
			err := c.extractResourceWithGuard(ctx, res, sink, parent, guard)
			if err != nil {
				return fmt.Errorf("parent %v: %w", parent, err)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	if guard != nil {
		if err := guard.drain(res.Name); err != nil {
			return err
		}
	}
	return c.commitChildWatermark(res, sink)
}

// A captured null path parameter cannot address a child resource. Keep the
// parent row, but do not issue a request with an empty path segment.
func filterParentsWithPathParams(res manifest.Resource, parents []Capture) []Capture {
	filtered := parents[:0]
	for _, parent := range parents {
		valid := true
		for _, ref := range res.Params {
			if key, ok := strings.CutPrefix(ref, "parent."); ok {
				if value, exists := parent[key]; exists && value == "" {
					valid = false
					break
				}
			}
		}
		if valid {
			filtered = append(filtered, parent)
		}
	}
	return filtered
}

// extractResource runs one resource end-to-end. Top-level resources may resume
// from the pagination state and watermark supplied by the engine. Child resources always
// restart pagination because a resource-wide cursor cannot be applied to each
// parent independently.
func (c *Connector) readResource(ctx context.Context, res manifest.Resource, sink recordSink, parent Capture) error {
	if res.ForEachConfig != "" {
		key := res.ForEachConfig
		res.ForEachConfig = ""
		seen := map[string]bool{}
		for _, value := range strings.Split(c.creds[key], ",") {
			value = strings.TrimSpace(value)
			if value == "" || seen[value] {
				continue
			}
			seen[value] = true
			scope := maps.Clone(parent)
			if scope == nil {
				scope = Capture{}
			}
			scope[key] = value
			if err := c.readResource(ctx, res, sink, scope); err != nil {
				return err
			}
		}
		return nil
	}
	if res.Pagination.PageSizeFrom != "" {
		n, err := strconv.Atoi(c.creds[res.Pagination.PageSizeFrom])
		if err != nil || n <= 0 {
			return resourceScoped(fmt.Errorf("invalid page size in %s", res.Pagination.PageSizeFrom))
		}
		res.Pagination.PageSize = n
	}
	if res.Mode == "export" {
		return c.runExport(ctx, res, sink, nil)
	}
	pag, err := pagination.New(res.Pagination)
	if err != nil {
		return fmt.Errorf("paginator: %w", err)
	}
	extractor := response.New(res.Response)

	stateResource := res.Name
	if parent != nil && res.EmitAs != "" {
		stateResource, err = emittedResourceName(res, parent, c.env)
		if err != nil {
			return fmt.Errorf("resource name: %w", err)
		}
	}
	tracker, err := c.newTracker(res, stateResource)
	if err != nil {
		return err
	}

	if res.Mode == "stream" {
		_, err := c.streamResource(ctx, res, sink, parent, extractor, tracker)
		return err
	}

	// Cursor resume only applies to top-level resources. Child resources fan
	// out across many parents whose pagination state interleaves into a
	// single resource-level cursor — replaying that cursor for each parent
	// is incorrect, so children always restart pagination from scratch.
	var resumeState pagination.State
	if res.Parent == nil && !res.RestartOnResume && c.resumeStates != nil {
		resumeState = c.resumeStates[res.Name]
	}

	_, _, err = c.paginate(ctx, res, sink, parent, pag, extractor, tracker, resumeState)
	return err
}

// newTracker builds the incremental tracker for one extraction of res under
// stateResource, or nil when the resource is not running incrementally.
func (c *Connector) newTracker(res manifest.Resource, stateResource string) (*incremental.Tracker, error) {
	if res.Incremental == nil || res.Incremental.ResponseCursor != "" || !c.incrementalEnabled(stateResource, res.Name) {
		return nil, nil
	}
	spec := *res.Incremental
	if field, ok := manifest.IncrementalCursorField(res); ok {
		spec.CursorPath, spec.CursorUnit = field.Path, field.Unit
	}
	if lookback, ok := c.incrementalLookbacks[stateResource]; ok {
		spec.OverlapSeconds = lookback
	} else if lookback, ok := c.incrementalLookbacks[res.Name]; ok {
		spec.OverlapSeconds = lookback
	}
	seed := ""
	if c.resumeWatermarks != nil {
		seed = c.resumeWatermarks[stateResource][spec.DurableCheckpointKey()]
		if seed == "" && stateResource != res.Name {
			seed = c.resumeWatermarks[res.Name][spec.DurableCheckpointKey()]
		}
	}
	tracker, err := incremental.New(spec, stateResource, seed)
	if err != nil {
		return nil, fmt.Errorf("incremental: %w", err)
	}
	return tracker, nil
}

// gateParents applies parent.since. Parents with an empty value never had
// anything for the child to fetch. On an incremental run, parents whose value
// sorts before the child's effective start have had no activity since the
// last run, so their fan-out is skipped as well.
func (c *Connector) gateParents(res manifest.Resource, parents []Capture) ([]Capture, error) {
	key := res.Parent.Since
	tracker, err := c.newTracker(res, res.Name)
	if err != nil {
		return nil, err
	}
	kept := parents[:0]
	for _, parent := range parents {
		v := parent[key]
		if v == "" {
			continue
		}
		if tracker != nil {
			below, err := tracker.Below(v)
			if err != nil {
				return nil, fmt.Errorf("parent.since %q: %w", key, err)
			}
			if below {
				continue
			}
		}
		kept = append(kept, parent)
	}
	return kept, nil
}

func (c *Connector) incrementalEnabled(resource, base string) bool {
	if c.incrementalResources == nil {
		return true
	}
	return c.incrementalResources[resource] || c.incrementalResources[base]
}

func (c *Connector) reportWatermarkOnce(resource, key, value string) {
	if value == "" {
		return
	}
	if _, loaded := c.watermarkReported.LoadOrStore(resource, struct{}{}); loaded {
		return
	}
	c.observe.Report(filament.SourceProgress{
		Kind:     filament.SourceProgressWatermarkAdvanced,
		Resource: resource,
		Checkpoint: &filament.CheckpointData{
			ResourceName: resource,
			Cursor:       map[string]any{key: value},
		},
	})
}

// scopeFor builds the per-request template scope.
func (c *Connector) scopeFor(parent Capture, cursor string, tracker *incremental.Tracker) template.Scope {
	scope := template.Scope{
		Config: c.creds,
		Parent: parent,
		Env:    c.env,
		Cursor: cursor,
	}
	if tracker != nil {
		scope.State = tracker.Scope()
	}
	return scope
}

// snapshotCaptures returns a defensive copy of the captured parent records
// for a resource. The caller owns the returned slice header, so concurrent
// appendCaptures calls cannot race against iteration of the result.
//
// Note: the inner Capture maps are NOT deep-copied. Captures are written once
// per record at capture-time and never mutated afterwards (the connector
// treats them as immutable), so sharing references is safe. Tests assert this
// contract — see TestSnapshotCaptures_ReturnsIndependentCopy.
func (c *Connector) snapshotCaptures(name string) []Capture {
	c.mu.Lock()
	defer c.mu.Unlock()
	src := c.parentRecords[name]
	if len(src) == 0 {
		return nil
	}
	out := make([]Capture, len(src))
	copy(out, src)
	return out
}

// appendCaptures atomically appends captured parent fields for a resource.
// Safe for concurrent calls from fan-out goroutines (parent.go's errgroup
// fan-out, NDJSON streamReader's emit).
func (c *Connector) appendCaptures(name string, captured []Capture) {
	if len(captured) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.parentRecords[name] = append(c.parentRecords[name], captured...)
}

// markLimited records that a resource's read stopped at the row limit.
// extractResourceWithGuard swallows the limit as success, so without this
// record a truncated ancestor would look like a complete enumeration.
func (c *Connector) markLimited(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.limitedReads == nil {
		c.limitedReads = make(map[string]bool)
	}
	c.limitedReads[name] = true
}

// ancestorLimited reports whether any resource in res's parent chain stopped
// at the row limit. A limited ancestor leaves a partial capture set, so the
// child must not promote its watermark from the parents it did see.
func (c *Connector) ancestorLimited(res manifest.Resource) bool {
	byName := make(map[string]manifest.Resource, len(c.manifest.Resources))
	for _, r := range c.manifest.Resources {
		byName[r.Name] = r
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for parent := res.Parent; parent != nil; parent = byName[parent.Resource].Parent {
		if c.limitedReads[parent.Resource] {
			return true
		}
	}
	return false
}

func (c *Connector) buildResourceFilter(resources []string) {
	c.enabledResources = nil
	if len(resources) == 0 {
		return
	}
	c.enabledResources = make(map[string]struct{}, len(resources))
	for _, resource := range resources {
		if resource == "" {
			continue
		}
		c.enabledResources[resource] = struct{}{}
	}
}

// requestResources drops webhook resources, which have no request and are
// read only by a continuous run. Asking a bounded run for one is an error.
func requestResources(resources []manifest.Resource, requested []string) ([]manifest.Resource, error) {
	out := make([]manifest.Resource, 0, len(resources))
	for _, res := range resources {
		if !res.IsWebhook() {
			out = append(out, res)
			continue
		}
		if slices.Contains(requested, res.Name) {
			return nil, fmt.Errorf("resource %q receives webhooks and is read only by a continuous pipeline", res.Name)
		}
	}
	return out, nil
}

func (c *Connector) filteredResources(resources []manifest.Resource) []manifest.Resource {
	if len(c.enabledResources) == 0 {
		return resources
	}
	required := make(map[string]struct{}, len(c.enabledResources))
	for name := range c.enabledResources {
		required[name] = struct{}{}
	}
	for changed := true; changed; {
		changed = false
		for _, res := range resources {
			if _, ok := required[res.Name]; !ok || res.Parent == nil {
				continue
			}
			if _, ok := required[res.Parent.Resource]; !ok {
				required[res.Parent.Resource] = struct{}{}
				changed = true
			}
		}
	}
	out := make([]manifest.Resource, 0, len(resources))
	for _, res := range resources {
		if _, ok := required[res.Name]; ok {
			out = append(out, res)
		}
	}
	return out
}

// buildEnabledFilter maps caller-supplied EnabledResources (kind+id pairs)
// onto manifest resource names via the Discovery spec, so sendRecords can do
// id-level pushdown filtering by resource name. Empty input clears the
// filter — nil means "extract everything".
func (c *Connector) buildEnabledFilter(refs []resourceRef) {
	c.enabledByResource = nil
	c.enabledIDPath = nil
	if len(refs) == 0 || c.manifest == nil || len(c.manifest.Discovery.Resources) == 0 {
		return
	}
	byKind := make(map[string]map[string]struct{})
	anyKind := make(map[string]struct{})
	for _, r := range refs {
		if r.Kind == "" {
			anyKind[r.ID] = struct{}{}
			continue
		}
		set, ok := byKind[r.Kind]
		if !ok {
			set = make(map[string]struct{})
			byKind[r.Kind] = set
		}
		set[r.ID] = struct{}{}
	}
	c.enabledByResource = make(map[string]map[string]struct{}, len(c.manifest.Discovery.Resources))
	c.enabledIDPath = make(map[string]string, len(c.manifest.Discovery.Resources))
	for _, d := range c.manifest.Discovery.Resources {
		if set, ok := byKind[d.Map.Kind]; ok {
			c.enabledByResource[d.From] = set
			c.enabledIDPath[d.From] = d.Map.IDPath
		} else if len(anyKind) > 0 {
			c.enabledByResource[d.From] = anyKind
			c.enabledIDPath[d.From] = d.Map.IDPath
		}
	}
}

// Parent captures are not stored in ordinary pagination checkpoints. Until a
// scoped export freezes its complete parent set, recovery must enumerate its
// ancestors from the beginning rather than only the last page of their records.
// The same holds for ordinary fan-out children: captures reset every
// extraction, so resuming a parent at its last acked page would fetch
// children for that page's parents alone and silently drop the rest.
func (c *Connector) resetParentPagination() {
	byName := map[string]manifest.Resource{}
	for _, res := range c.manifest.Resources {
		byName[res.Name] = res
	}
	for _, res := range c.filteredResources(c.manifest.Resources) {
		if res.Parent == nil {
			continue
		}
		for parent := res.Parent; parent != nil; parent = byName[parent.Resource].Parent {
			delete(c.resumeStates, parent.Resource)
		}
	}
}
