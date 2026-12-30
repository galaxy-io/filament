package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/connectors/http/auth"
	"github.com/galaxy-io/filament/connectors/http/errs"
	"github.com/galaxy-io/filament/connectors/http/incremental"
	"github.com/galaxy-io/filament/connectors/http/internal/paths"
	"github.com/galaxy-io/filament/connectors/http/manifest"
	"github.com/galaxy-io/filament/connectors/http/pagination"
	"github.com/galaxy-io/filament/connectors/http/request"
	"github.com/galaxy-io/filament/connectors/http/response"
	"github.com/galaxy-io/filament/connectors/http/template"
)

// paginate drives the request → response → records → next-state loop.
// Returns (totalRecords, pageCount, err).
//
// # Nil-guard invariants
//
//   - pag == nil  → resource declares no pagination (manifest.PaginationSpec.Type == "").
//     A single request is issued, records flushed, and the loop returns.
//     Apply/Next are never called; this is a normal control-flow path, not
//     an error fallback.
//   - tracker == nil  → resource declares no incremental block. Watermark
//     observation and Apply are skipped.
//   - parent == nil  → top-level resource (no parent fan-out).
//   - resumeState is zero → fresh extraction (no pagination resume).
//
// Any combination of the above is valid. The for-loop never panics on a nil
// pag because every pag-touching call site checks first.
func (c *Connector) paginate(
	ctx context.Context,
	res manifest.Resource,
	sink recordSink,
	parent Capture,
	pag pagination.Paginator,
	extractor *response.Extractor,
	tracker *incremental.Tracker,
	resumeState pagination.State,
) (int, int, error) {
	tokenMode := res.Incremental != nil && res.Incremental.ResponseCursor != "" && c.incrementalEnabled(res.Name, res.Name)
	strictCursor := tokenMode || res.Pagination.Strict
	state, seen := c.initialPaginationState(res, pag, resumeState, tokenMode)
	totalRecords, pageCount, prevRecords := 0, 0, []map[string]any(nil)
	progressResource, err := emittedResourceName(res, parent, c.env)
	if err != nil {
		return 0, 0, fmt.Errorf("resource name: %w", err)
	}

	for {
		resp, raw, err := c.fetchPage(ctx, res, parent, state, pag, tracker)
		if err != nil {
			// Stale-cursor fallback: if we resumed and the first request fails,
			// retry from scratch.
			if restarted, freshSeen, ok := c.staleCursorRestart(res, pag, resumeState, pageCount, strictCursor, err); ok {
				state, seen = restarted, freshSeen
				resumeState = pagination.State{}
				continue
			}
			return totalRecords, pageCount, err
		}

		verify := res.Pagination.VerifyBoundary && pageCount > 0
		empty, err := checkPageResponse(res, extractor, resp, raw, strictCursor, verify, state.Offset)
		if err != nil {
			return totalRecords, pageCount, err
		}
		if empty {
			return totalRecords, pageCount + 1, nil
		}
		pageRecords, records, err := decodePageRecords(extractor, raw, res.Name, state.Offset, verify, prevRecords)
		if err != nil {
			return totalRecords, pageCount, err
		}
		token, more := "", false
		if strictCursor {
			// An empty final page may repeat or drop the cursor, so stop_on_empty
			// ends the walk before the cursor envelope is validated.
			if stopsOnEmptyPage(res, raw) {
				return totalRecords, pageCount + 1, finishStrictEmptyPage(sink, progressResource, tokenMode, state.Cursor)
			}
			token, more, err = responseCursor(res, raw, seen)
			if err != nil {
				return totalRecords, pageCount, err
			}
		}

		// A page identical to the one before it means the walk is not
		// progressing and would refetch that page forever. The clone is
		// taken before sendRecords filters records in place.
		repeated := sameRecords(records, prevRecords)
		prevRecords = slices.Clone(records)
		n, captured, err := c.sendRecords(res, records, sink, parent, pageCheckpoint(res, pag, tokenMode, state), extractor, tracker)
		if err != nil {
			return totalRecords, pageCount, err
		}
		totalRecords, pageCount = totalRecords+n, pageCount+1

		c.appendCaptures(res.Name, captured)
		c.observe.Report(filament.SourceProgress{
			Kind:     filament.SourceProgressPageFetched,
			Resource: progressResource,
			Records:  int64(n),
			Bytes:    int64(len(raw)),
		})

		if strictCursor {
			if !more {
				if !tokenMode {
					return totalRecords, pageCount, nil
				}
				return totalRecords, pageCount, checkpointResponseCursor(sink, progressResource, token)
			}
			if repeated {
				return totalRecords, pageCount, resourceScoped(fmt.Errorf("pagination on %s returned the same %d records as the previous page (would loop forever)", res.Name, len(records)))
			}
			state = pagination.State{Cursor: token}
			continue
		}
		state, err = advancePage(res, pag, resp, raw, pageRecords)
		if err != nil {
			return totalRecords, pageCount, fmt.Errorf("paginator next on %s: %w", res.Name, err)
		}

		if state.Done {
			return totalRecords, pageCount, nil
		}
		// A continuation token that repeats means the walk is not
		// advancing: the API echoes the same cursor or next URL forever
		// (or cycles back to an earlier one), so the loop would refetch
		// the same pages until the run context is cancelled. Strict mode
		// already errors on this in responseCursor; mirror that guard
		// here for the paginator path.
		if continuationRepeats(seen, state) {
			return totalRecords, pageCount, resourceScoped(fmt.Errorf("pagination cycle on %s: continuation token repeated", res.Name))
		}
		if repeated {
			return totalRecords, pageCount, resourceScoped(fmt.Errorf("pagination on %s returned the same %d records as the previous page (would loop forever)", res.Name, len(records)))
		}
	}
}

// staleCursorRestart reports whether a failed first request on a resumed
// walk should restart from scratch. The restarted walk is a new walk, so
// it returns a fresh state with a reseeded cycle guard: tokens from the
// resumed walk (including the stale resume token) must not false-positive
// the guard when the restarted walk legitimately revisits them.
func (c *Connector) staleCursorRestart(
	res manifest.Resource,
	pag pagination.Paginator,
	resumeState pagination.State,
	pageCount int,
	strictCursor bool,
	err error,
) (pagination.State, map[string]bool, bool) {
	if strictCursor || pag == nil || resumeState == (pagination.State{}) || pageCount != 0 {
		return pagination.State{}, nil, false
	}
	c.logger.Warn("stale cursor, falling back to full extraction",
		"resource", res.Name, "error", err)
	state := pag.Initial()
	seen := map[string]bool{}
	seedCycleGuard(seen, state)
	return state, seen, true
}

// continuationToken returns the opaque token a paginator state carries into
// the next request. Page and offset strategies advance numerically and carry
// no token, so they return "".
func continuationToken(s pagination.State) string {
	if s.Cursor != "" {
		return s.Cursor
	}
	return s.NextURL
}

// seedCycleGuard records the token a walk starts from, so a first page that
// hands it straight back counts as no progress.
func seedCycleGuard(seen map[string]bool, state pagination.State) {
	if tok := continuationToken(state); tok != "" {
		seen[tok] = true
	}
}

// continuationRepeats reports whether the next state's token was already
// used by this walk, recording it otherwise. Tokenless states (page and
// offset strategies) never repeat.
func continuationRepeats(seen map[string]bool, state pagination.State) bool {
	tok := continuationToken(state)
	if tok == "" {
		return false
	}
	if seen[tok] {
		return true
	}
	seen[tok] = true
	return false
}

// checkPageResponse reports whether an empty response ends the scan.
// Verified continuations must include the overlapping row even on the last page.
func checkPageResponse(res manifest.Resource, extractor *response.Extractor, resp *http.Response, raw []byte, strictCursor, verify bool, offset int) (bool, error) {
	empty := !strictCursor && matchesEmptyResponse(resp, raw, res.Response.Empty)
	if verify && (resp.StatusCode == http.StatusNoContent || empty) {
		return false, fmt.Errorf("missing page boundary on %s at offset %d", res.Name, offset)
	}
	if empty {
		return true, nil
	}
	if err := extractor.CheckError(raw); err != nil {
		return false, fmt.Errorf("response error on %s: %w", res.Name, err)
	}
	return !strictCursor && resp.StatusCode == http.StatusNoContent, nil
}

// decodePageRecords returns the entire page for offset calculations and
// the new rows for emission and watermark tracking.
func decodePageRecords(extractor *response.Extractor, raw []byte, name string, offset int, verify bool, previous []map[string]any) (page, records []map[string]any, err error) {
	page, err = extractor.Records(raw)
	if err != nil {
		return nil, nil, resourceScoped(fmt.Errorf("decode %s: %w", name, err))
	}
	if !verify {
		return page, page, nil
	}
	if len(previous) == 0 || len(page) == 0 || !reflect.DeepEqual(previous[len(previous)-1], page[0]) {
		return nil, nil, fmt.Errorf("page boundary changed on %s at offset %d", name, offset)
	}
	return page, page[1:], nil
}

// sameRecords reports whether a page carries exactly the previous page's
// records, in order. An empty page never counts as a repeat.
func sameRecords(page, prev []map[string]any) bool {
	return len(page) > 0 && slices.EqualFunc(page, prev, func(a, b map[string]any) bool {
		return reflect.DeepEqual(a, b)
	})
}

// pageCheckpoint is the resume value stamped on a page's records, empty
// when the walk cannot resume mid-resource.
func pageCheckpoint(res manifest.Resource, pag pagination.Paginator, tokenMode bool, state pagination.State) string {
	if pag == nil || tokenMode || res.RestartOnResume {
		return ""
	}
	return state.Checkpoint()
}

// decodeBody is the paginators' view of a response body. Numbers stay
// json.Number so a numeric cursor above 2^53 keeps its digits.
func decodeBody(raw []byte) map[string]any {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var body map[string]any
	_ = dec.Decode(&body)
	return body
}

func (c *Connector) initialPaginationState(
	res manifest.Resource,
	pag pagination.Paginator,
	resumeState pagination.State,
	tokenMode bool,
) (pagination.State, map[string]bool) {
	// pag == nil means the resource declares no pagination — issue one
	// request, process it, return. No Apply/Next calls happen because there
	// is no strategy object to invoke; the fetchPage path nil-guards Apply.
	var state pagination.State
	if pag != nil {
		state = pag.Initial()
		if resumeState != (pagination.State{}) {
			state = resumeState
			c.logger.Info("resuming from pagination checkpoint", "resource", res.Name)
		}
	}

	seen := map[string]bool{}
	if tokenMode {
		state.Cursor = c.resumeWatermarks[res.Name][res.Incremental.DurableCheckpointKey()]
		if state.Cursor == "" {
			state.Cursor = res.Incremental.Initial
		}
		if state.Cursor != "" {
			seen[state.Cursor] = true
		}
	}
	// Seed the cycle guard with the token this walk starts from so a
	// first page that hands it straight back counts as no progress.
	seedCycleGuard(seen, state)
	return state, seen
}

// responseCursor validates the strict cursor envelope and tracks continuation tokens.
func responseCursor(res manifest.Resource, raw []byte, seen map[string]bool) (string, bool, error) {
	t := gjson.GetBytes(raw, strings.TrimPrefix(res.Pagination.CursorPath, "$."))
	m := gjson.GetBytes(raw, strings.TrimPrefix(res.Pagination.HasMorePath, "$."))
	data := gjson.GetBytes(raw, strings.TrimPrefix(res.Response.RecordsPath, "$."))
	if !gjson.ValidBytes(raw) || t.Type != gjson.String || t.Str == "" || (m.Type != gjson.True && m.Type != gjson.False) || !data.IsArray() {
		return "", false, fmt.Errorf("invalid response cursor envelope for %s", res.Name)
	}
	token, more := t.Str, m.Bool()
	if more && seen[token] {
		return "", false, fmt.Errorf("response cursor cycle for %s", res.Name)
	}
	seen[token] = true
	return token, more, nil
}

// stopsOnEmptyPage reports whether cursor stop_on_empty ends the walk on this
// page. Only an empty records array counts: missing or null records, or an
// array whose items decode to no records (such as [null]), are not the end of
// the walk, so the cursor still decides whether there is a next page.
func stopsOnEmptyPage(res manifest.Resource, raw []byte) bool {
	if res.Pagination.Type != "cursor" || !res.Pagination.StopOnEmpty {
		return false
	}
	arr := gjson.GetBytes(raw, strings.TrimPrefix(res.Response.RecordsPath, "$."))
	return arr.IsArray() && len(arr.Array()) == 0
}

// advancePage moves pag past this page for extraction and discovery. A nil pag
// is a single-request resource, so its first page is the last. stop_on_empty is
// decided here because it needs the raw records array, which paginators do not
// see.
func advancePage(res manifest.Resource, pag pagination.Paginator, resp *http.Response, raw []byte, records []map[string]any) (pagination.State, error) {
	if pag == nil || stopsOnEmptyPage(res, raw) {
		return pagination.State{Done: true}, nil
	}
	// Decode body for paginators that consume response paths (cursor, next_url).
	// Root-array bodies decode as nil - ok, those pagers don't use body.
	return pagination.Advance(pag, resp, decodeBody(raw), records)
}

// finishStrictEmptyPage ends a strict cursor walk on an empty page. In token
// mode it checkpoints the cursor that fetched the page, the last one validated.
func finishStrictEmptyPage(sink recordSink, resource string, tokenMode bool, cursor string) error {
	if !tokenMode || cursor == "" {
		return nil
	}
	return checkpointResponseCursor(sink, resource, cursor)
}

func checkpointResponseCursor(sink recordSink, resource, token string) error {
	target, ok := sink.(responseCheckpointSink)
	if !ok {
		return fmt.Errorf("response cursor requires a checkpoint-capable sink")
	}
	return target.Checkpoint(resource, token)
}

// fetchPage builds and sends one page request, applying pagination + watermark
// overrides. Retries 429/5xx internally with backoff.
func (c *Connector) fetchPage(
	ctx context.Context,
	res manifest.Resource,
	parent Capture,
	state pagination.State,
	pag pagination.Paginator,
	tracker *incremental.Tracker,
) (*http.Response, []byte, error) {
	build := func(ctx context.Context) (*http.Request, error) {
		scope := c.scopeFor(parent, state.Cursor, tracker)
		if res.Pagination.OffsetInjectInto == "state" {
			if scope.State == nil {
				scope.State = map[string]string{}
			}
			scope.State[res.Pagination.OffsetParam] = strconv.Itoa(state.Offset)
			scope.State[res.Pagination.LimitParam] = strconv.Itoa(res.Pagination.PageSize)
		}

		// Render once so body-merge sees the templated body (parent.*,
		// config.*, state.* placeholders already substituted).
		rendered, err := request.RenderResource(res, scope)
		if err != nil {
			return nil, fmt.Errorf("render resource %q: %w", res.Name, err)
		}

		req, err := c.builder.BuildRendered(ctx, rendered, scope)
		if err != nil {
			return nil, err
		}

		// Pagination: overrides may inject body fields for body-strategies.
		// nil pag means the resource declares no pagination — skip Apply.
		var pagOverrides map[string]any
		if pag != nil {
			pagOverrides, err = pag.Apply(req, state)
			if err != nil {
				return nil, fmt.Errorf("paginator apply: %w", err)
			}
		}

		// Incremental: same — overrides for body-strategy watermarks. The
		// tracker holds its request lower bound fixed across the page walk while
		// independently advancing the watermark that will be committed. Skip
		// this once a paginator replaces the URL wholesale (next_url, Link
		// header), because that URL is already the server's continuation of the
		// filtered query. Cursor/offset/page strategies rebuild the request from
		// the manifest and need the fixed lower bound applied on every page.
		var trackerOverrides map[string]any
		if tracker != nil && state.NextURL == "" {
			trackerOverrides, err = tracker.Apply(req)
			if err != nil {
				return nil, fmt.Errorf("incremental apply: %w", err)
			}
		}

		// Re-encode body merging into the RENDERED template (not the raw
		// res.Body.Template) so {{ parent.* }} / {{ config.* }} / {{ state.* }}
		// fields are preserved on body-inject pagination.
		if len(pagOverrides) > 0 || len(trackerOverrides) > 0 {
			merged := request.MergeOverrides(rendered.Body.Template, pagOverrides, trackerOverrides)
			body, ct, err := mustEncode(rendered.Body.Encoding, merged)
			if err != nil {
				return nil, err
			}
			req.Body = io.NopCloser(body)
			req.ContentLength = -1
			if ct != "" {
				req.Header.Set("Content-Type", ct)
			}
		}
		return req, nil
	}

	return c.doRequest(ctx, build, res)
}

// mustEncode picks an encoder for the resolved body. Defaults to JSON.
func mustEncode(encoding string, body any) (io.Reader, string, error) {
	enc, err := request.EncoderFor(encoding, body)
	if err != nil {
		return nil, "", err
	}
	return enc.Encode(body)
}

// doRequest retries throttling, pending responses, and server errors. The build closure
// is invoked per attempt so request bodies can be re-read.
func (c *Connector) doRequest(
	ctx context.Context,
	build func(context.Context) (*http.Request, error),
	res manifest.Resource,
) (*http.Response, []byte, error) {
	resourceName := res.Name
	var serverRetries int
	refreshed := false
	for attempt := range maxRetries {
		if err := c.limiter.Wait(ctx); err != nil {
			return nil, nil, err
		}

		req, err := build(ctx)
		if err != nil {
			return nil, nil, err
		}

		resp, err := c.client.Do(req)
		if err != nil {
			return nil, nil, fmt.Errorf("http: %w", c.redactTransportError(err))
		}

		body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
		_ = resp.Body.Close()
		if err != nil {
			return resp, nil, fmt.Errorf("read response body: %w", err)
		}

		if len(body) > maxResponseSize {
			return resp, nil, fmt.Errorf("response exceeds %d bytes", maxResponseSize)
		}

		if resp.StatusCode == http.StatusUnauthorized && !refreshed {
			rejected := req.Header.Get("Authorization")
			if _, token, ok := strings.Cut(rejected, " "); ok {
				handled, err := auth.RefreshRejected(ctx, c.builder.Auth, token)
				if err != nil {
					return nil, nil, fmt.Errorf("oauth refresh: %w", err)
				}
				if handled {
					refreshed = true
					continue
				}
			}
		}
		c.limiter.Observe(resp)
		delay, limited := rateLimitDelay(resp, body, attempt, c.manifest.Connection.RateLimit)

		switch {
		case resp.StatusCode == http.StatusAccepted && res.Response.PollPending != nil && *res.Response.PollPending:
			if attempt+1 < maxRetries {
				if err := sleepCtx(ctx, retryAfterDuration(resp, attempt)); err != nil {
					return nil, nil, err
				}
			}
		case limited:
			c.observe.Report(filament.SourceProgress{
				Kind:       filament.SourceProgressRateLimited,
				Resource:   resourceName,
				RetryAfter: delay,
			})
			if attempt+1 >= maxRetries {
				err := fmt.Errorf("retries exhausted after %d attempts on %s", maxRetries, resourceName)
				c.reportRetryExhausted(resourceName, err)
				return nil, nil, err
			}
			if err := sleepCtx(ctx, delay); err != nil {
				return nil, nil, err
			}
		case resp.StatusCode >= 500 && serverRetries < maxServerErrRetries:
			serverRetries++
			c.logger.Warn("retrying server error",
				"resource", resourceName, "status", resp.StatusCode,
				"attempt", serverRetries, "max", maxServerErrRetries)
			if err := sleepCtx(ctx, retryAfterDuration(resp, serverRetries)); err != nil {
				return nil, nil, err
			}
		case resp.StatusCode >= 500:
			err := &statusError{status: resp.StatusCode, msg: fmt.Sprintf("%s %s HTTP %d: %s",
				resourceName, c.redactURL(req.URL),
				resp.StatusCode, formatHTTPErrorBody(body))}
			c.reportRetryExhausted(resourceName, err)
			return resp, body, err
		case matchesEmptyResponse(resp, body, res.Response.Empty):
			return resp, body, nil
		case resp.StatusCode >= 400:
			return resp, body, &statusError{status: resp.StatusCode, msg: fmt.Sprintf("%s %s HTTP %d: %s",
				resourceName, c.redactURL(req.URL),
				resp.StatusCode, formatHTTPErrorBody(body))}
		default:
			return resp, body, nil
		}
	}
	err := fmt.Errorf("retries exhausted after %d attempts on %s", maxRetries, resourceName)
	c.reportRetryExhausted(resourceName, err)
	return nil, nil, err
}

func matchesEmptyResponse(resp *http.Response, body []byte, rule *manifest.EmptyResponseSpec) bool {
	if rule == nil || resp.StatusCode != rule.Status {
		return false
	}
	if rule.StatusOnly {
		return resp.StatusCode == http.StatusNotFound
	}
	if !gjson.ValidBytes(body) {
		return false
	}
	value := gjson.GetBytes(body, rule.BodyPath)
	if !value.IsArray() {
		return false
	}
	messages := value.Array()
	if len(messages) != len(rule.BodyEquals) {
		return false
	}
	for i, message := range messages {
		if message.Type != gjson.String || message.String() != rule.BodyEquals[i] {
			return false
		}
	}
	return true
}

func (c *Connector) reportRetryExhausted(resource string, err error) {
	c.observe.Report(filament.SourceProgress{
		Kind:     filament.SourceProgressRetryExhausted,
		Resource: resource,
		Error:    err.Error(),
	})
}

func formatHTTPErrorBody(body []byte) string {
	var envelope struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &envelope); err == nil && len(envelope.Errors) > 0 && envelope.Errors[0].Message != "" {
		return errs.FormatTruncated(envelope.Errors[0].Message)
	}
	return errs.FormatTruncated(string(body))
}

// rateLimitDelay applies response rules; budget-reset waits remain owned by the limiter.
func rateLimitDelay(resp *http.Response, body []byte, attempt int, spec manifest.RateLimit) (time.Duration, bool) {
	delay := retryAfterDuration(resp, attempt)
	limited := resp.StatusCode == http.StatusTooManyRequests
	for _, rule := range spec.Responses {
		if !matchesRateLimit(resp, body, rule) {
			continue
		}
		limited = true
		if resp.Header.Get("Retry-After") == "" {
			delay = max(delay, time.Duration(rule.BackoffSeconds)*time.Second<<uint(attempt))
		}
	}
	return delay, limited
}

func matchesRateLimit(resp *http.Response, body []byte, rule manifest.RateLimitResponse) bool {
	if resp.StatusCode != rule.Status {
		return false
	}
	if rule.Header != "" {
		value := resp.Header.Get(rule.Header)
		if value == "" || (rule.HeaderValue != "" && value != rule.HeaderValue) {
			return false
		}
	}
	if rule.BodyPath != "" {
		if !gjson.ValidBytes(body) {
			return false
		}
		value := gjson.GetBytes(body, rule.BodyPath)
		if value.Type != gjson.String || !strings.Contains(strings.ToLower(value.String()), strings.ToLower(rule.BodyContains)) {
			return false
		}
	}
	return true
}

// retryAfterDuration parses the Retry-After header (seconds or HTTP-date),
// otherwise computes exponential backoff capped at maxRetryBackoff.
func retryAfterDuration(resp *http.Response, attempt int) time.Duration {
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		if secs, err := strconv.Atoi(ra); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second
		}
		if t, err := http.ParseTime(ra); err == nil {
			d := time.Until(t)
			if d <= 0 {
				return time.Second
			}
			return d
		}
	}
	return min(time.Second<<uint(attempt), maxRetryBackoff)
}

// sleepCtx waits for d or until ctx is cancelled.
func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// sendRecords decodes each record into the sink, captures parent fields,
// and observes watermark fields.
func (c *Connector) sendRecords(
	res manifest.Resource,
	records []map[string]any,
	sink recordSink,
	parent Capture,
	cursor string,
	extractor *response.Extractor,
	tracker *incremental.Tracker,
) (int, []Capture, error) {
	resourceName, err := emittedResourceName(res, parent, c.env)
	if err != nil {
		return 0, nil, err
	}
	// Filter pushdown: drop records whose discovered ID is disabled. Applied
	// before marshal/emit/capture so disabled parents neither write records
	// nor fan out to children.
	if filter, ok := c.enabledByResource[res.Name]; ok {
		idPath := c.enabledIDPath[res.Name]
		filtered := records[:0]
		for _, rec := range records {
			id, _, _ := paths.AsString(rec, idPath)
			if _, allow := filter[id]; allow {
				filtered = append(filtered, rec)
			}
		}
		records = filtered
	}

	var captured []Capture
	n := 0
	emitResource := !res.CaptureOnly && len(c.enabledResources) == 0
	if !emitResource && !res.CaptureOnly {
		_, emitResource = c.enabledResources[res.Name]
	}
	for _, rec := range records {
		if err := c.matchResponse(res, rec, parent, tracker); err != nil {
			return n, captured, err
		}
		if tracker != nil && res.Incremental.CommitOnComplete {
			field, _ := manifest.IncrementalCursorField(res)
			value, _, err := paths.AsString(rec, field.Path)
			if err != nil {
				return n, captured, err
			}
			below, err := tracker.Below(value)
			if err != nil {
				return n, captured, err
			}
			if below {
				return n, captured, fmt.Errorf("resource %s returned a record before the incremental lower bound", res.Name)
			}
		}
		if fields := extractor.Capture(rec, res.Capture); fields != nil {
			// A grandchild often needs both a value from this record and scope
			// inherited from its parent. Preserve that ancestry without making
			// manifests project synthetic parent.* paths from the raw response.
			for key, value := range parent {
				if _, exists := fields[key]; !exists {
					fields[key] = value
				}
			}
			captured = append(captured, fields)
		}
		if !emitResource {
			continue
		}
		data, projected, err := projectRecord(res, rec, parent, c.creds)
		if err != nil {
			return n, captured, err
		}
		keyJSON, err := json.Marshal(extractKey(data, res.PrimaryKey))
		if err != nil {
			return n, captured, fmt.Errorf("marshal key: %w", err)
		}
		dataJSON, err := json.Marshal(data)
		if err != nil {
			return n, captured, fmt.Errorf("marshal data: %w", err)
		}
		wr := newHTTPRecord(resourceName, keyJSON, dataJSON, projected)
		if cursor != "" {
			wr.Key = []string{cursor}
		}
		if tracker != nil {
			advanced, err := tracker.ObserveChecked(rec)
			if err != nil {
				return n, captured, fmt.Errorf("incremental cursor: %w", err)
			}
			if advanced {
				c.reportWatermarkOnce(resourceName, res.Incremental.DurableCheckpointKey(), tracker.Current())
			}
			if tracker.Current() != "" {
				wr.Key = watermarkKey(tracker.Current())
			}
		}
		if err := sink.Push(wr); err != nil {
			return n, captured, err
		}
		n++

	}
	return n, captured, nil
}

func (c *Connector) matchResponse(res manifest.Resource, rec map[string]any, parent Capture, tracker *incremental.Tracker) error {
	for path, expected := range res.Response.Match {
		want, err := template.Render(expected, c.scopeFor(parent, "", tracker))
		if err != nil {
			return err
		}
		got, _, err := paths.AsString(rec, path)
		if err != nil || got != want {
			return fmt.Errorf("resource %s response field %s does not match the requested value", res.Name, path)
		}
	}
	return nil
}

func extractKey(record map[string]any, primaryKey []string) map[string]any {
	if len(primaryKey) == 0 {
		return nil
	}
	key := make(map[string]any, len(primaryKey))
	for _, pk := range primaryKey {
		key[pk] = record[pk]
	}
	return key
}
