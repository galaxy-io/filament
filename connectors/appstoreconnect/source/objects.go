package appstoreconnect

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

const (
	defaultSalesBackfillDays = 30
	// salesRetryWindowDays bounds how long a missing daily sales report keeps the checkpoint pinned.
	salesRetryWindowDays = 7
)

func (s *Source) readResource(ctx context.Context, sink arrowbatch.Inlet, r resource, limit int, upper time.Time, cp filament.Checkpoint) error {
	w, err := sink.Builder(r.name, 0, schemaFor(r))
	if err != nil {
		return err
	}
	if r.name == "apps" {
		return s.readApps(ctx, w, r, limit)
	}
	if r.name == "sales_reports" || r.name == "analytics_reports" {
		upper = upper.UTC().Truncate(24 * time.Hour)
	}
	if cp == nil {
		_, _, err := s.walkResource(ctx, r, limit, time.Time{}, upper, func(row recordRow) error {
			return appendRecord(w, r, row, nil)
		})
		return err
	}
	previous, err := planWatermark(r.name, cp)
	if err != nil {
		return err
	}
	if !upper.After(previous) {
		return nil
	}
	searchStart := time.Time{}
	completed := upper
	if !previous.Equal(initialWatermark) {
		lookback, ok := s.lookbacks[r.name]
		if !ok {
			lookback = defaultLookback
		}
		searchStart = previous.Add(-lookback)
		if searchStart.Before(initialWatermark) {
			searchStart = initialWatermark
		}
		completed = previous
	}
	var pending *recordRow
	exhausted, capTime, err := s.walkResource(ctx, r, limit, searchStart, upper, func(row recordRow) error {
		if pending != nil {
			if err := appendRecord(w, r, *pending, nil); err != nil {
				return err
			}
		}
		rowCopy := row
		pending = &rowCopy
		if !searchStart.IsZero() && row.cursorTime.After(completed) {
			completed = row.cursorTime
		}
		return nil
	})
	if err != nil {
		return err
	}
	if r.name == "sales_reports" && exhausted {
		completed = upper
	}
	if !capTime.IsZero() && completed.After(capTime) {
		completed = capTime
		if completed.Before(previous) {
			completed = previous
		}
	}
	var key []string
	if exhausted {
		key = []string{completed.UTC().Format(time.RFC3339Nano)}
	}
	if pending == nil {
		if r.name == "sales_reports" && len(key) > 0 && completed.After(previous) {
			return w.Drain(rowmodel.Meta{Key: key})
		}
		return nil
	}
	return appendRecord(w, r, *pending, key)
}

func (s *Source) walkResource(ctx context.Context, r resource, limit int, lower, upper time.Time, visit func(recordRow) error) (bool, time.Time, error) {
	switch r.name {
	case "customer_reviews":
		exhausted, err := s.walkCustomerReviews(ctx, r, limit, lower, upper, visit)
		return exhausted, time.Time{}, err
	case "analytics_reports":
		exhausted, err := s.walkAnalyticsReports(ctx, r, limit, lower, upper, visit)
		return exhausted, time.Time{}, err
	case "sales_reports":
		return s.walkSalesReports(ctx, r, limit, lower, upper, visit)
	default:
		return false, time.Time{}, fmt.Errorf("unsupported resource %s", r.name)
	}
}

func (s *Source) listAppIDs(ctx context.Context, resourceName string) ([]string, error) {
	if len(s.appIDs) > 0 {
		return slices.Clone(s.appIDs), nil
	}
	var ids []string
	nextPath := "/v1/apps?limit=200"
	for nextPath != "" {
		var page jsonAPIPage
		if err := s.client.requestJSON(ctx, resourceName, nextPath, &page); err != nil {
			return nil, err
		}
		for _, item := range page.Data {
			if item.ID != "" {
				ids = append(ids, item.ID)
			}
		}
		next, err := normalizeNextLink(page.Links.Next, nextPath)
		if err != nil {
			return nil, err
		}
		nextPath = next
	}
	return ids, nil
}

func (s *Source) readApps(ctx context.Context, w arrowbatch.RowWriter, r resource, limit int) error {
	nextPath := "/v1/apps?limit=200"
	if len(s.appIDs) > 0 {
		nextPath += "&filter[id]=" + url.QueryEscape(strings.Join(s.appIDs, ","))
	}
	emitted := 0
	for nextPath != "" {
		var page jsonAPIPage
		if err := s.client.requestJSON(ctx, r.name, nextPath, &page); err != nil {
			return err
		}
		if s.client.observe != nil {
			s.client.observe(filament.SourceProgress{Kind: filament.SourceProgressPageFetched, Resource: r.name, Records: int64(len(page.Data)), URI: "/v1/apps"})
		}
		for _, item := range page.Data {
			if len(s.appIDs) > 0 && !slices.Contains(s.appIDs, item.ID) {
				continue
			}
			row := recordRow{
				id:         item.ID,
				attributes: item.Attributes,
			}
			if err := appendRecord(w, r, row, nil); err != nil {
				return err
			}
			emitted++
			if limit > 0 && emitted >= limit {
				return nil
			}
		}
		next, err := normalizeNextLink(page.Links.Next, nextPath)
		if err != nil {
			return err
		}
		nextPath = next
	}
	return nil
}

func (s *Source) walkCustomerReviews(ctx context.Context, r resource, limit int, lower, upper time.Time, visit func(recordRow) error) (bool, error) {
	appIDs, err := s.listAppIDs(ctx, r.name)
	if err != nil {
		return false, err
	}
	emitted := 0
	for _, appID := range appIDs {
		nextPath := "/v1/apps/" + url.PathEscape(appID) + "/customerReviews?limit=200&sort=-createdDate"
		for nextPath != "" {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			var page jsonAPIPage
			if err := s.client.requestJSON(ctx, r.name, nextPath, &page); err != nil {
				return false, err
			}
			if s.client.observe != nil {
				s.client.observe(filament.SourceProgress{Kind: filament.SourceProgressPageFetched, Resource: r.name, Records: int64(len(page.Data)), URI: "/v1/apps/" + appID + "/customerReviews"})
			}
			reachedOlder := false
			for _, item := range page.Data {
				var attrs struct {
					CreatedDate string `json:"createdDate"`
				}
				if err := json.Unmarshal(item.Attributes, &attrs); err != nil || attrs.CreatedDate == "" {
					return false, fmt.Errorf("review %s missing createdDate", item.ID)
				}
				created, err := time.Parse(time.RFC3339Nano, attrs.CreatedDate)
				if err != nil {
					return false, fmt.Errorf("review %s invalid createdDate %q: %w", item.ID, attrs.CreatedDate, err)
				}
				created = created.UTC()
				if !created.Before(upper) {
					continue
				}
				if !lower.IsZero() && created.Before(lower) {
					reachedOlder = true
					break
				}
				row := recordRow{
					id:         item.ID,
					appID:      appID,
					cursorTime: created,
					attributes: item.Attributes,
				}
				if err := visit(row); err != nil {
					return false, err
				}
				emitted++
				if limit > 0 && emitted >= limit {
					return false, nil
				}
			}
			if reachedOlder {
				break
			}
			next, err := normalizeNextLink(page.Links.Next, nextPath)
			if err != nil {
				return false, err
			}
			nextPath = next
		}
	}
	return true, nil
}

type analyticsReportKey struct {
	category string
	name     string
}

type analyticsInstanceRef struct {
	id        string
	procDate  time.Time
	isOngoing bool
}

type analyticsReportGroup struct {
	category  string
	name      string
	instances []analyticsInstanceRef
}

func (s *Source) walkAnalyticsReports(ctx context.Context, r resource, limit int, lower, upper time.Time, visit func(recordRow) error) (bool, error) {
	appIDs, err := s.listAppIDs(ctx, r.name)
	if err != nil {
		return false, err
	}
	emitted := 0
	for _, appID := range appIDs {
		done, err := s.walkAppAnalyticsReports(ctx, r.name, appID, limit, &emitted, lower, upper, visit)
		if err != nil || !done {
			return done, err
		}
	}
	return true, nil
}

func (s *Source) walkAppAnalyticsReports(ctx context.Context, resName, appID string, limit int, emitted *int, lower, upper time.Time, visit func(recordRow) error) (bool, error) {
	var groupOrder []analyticsReportKey
	groups := make(map[analyticsReportKey]*analyticsReportGroup)

	reqPath := "/v1/apps/" + url.PathEscape(appID) + "/analyticsReportRequests?limit=200"
	for reqPath != "" {
		var reqPage jsonAPIPage
		if err := s.client.requestJSON(ctx, resName, reqPath, &reqPage); err != nil {
			return false, err
		}
		for _, reqObj := range reqPage.Data {
			var reqAttrs struct {
				AccessType string `json:"accessType"`
				Stopped    bool   `json:"stoppedDueToInactivity"`
			}
			_ = json.Unmarshal(reqObj.Attributes, &reqAttrs)
			isOngoing := strings.EqualFold(reqAttrs.AccessType, "ONGOING") && !reqAttrs.Stopped
			if err := s.collectRequestReportInstances(ctx, resName, reqObj.ID, isOngoing, lower, upper, groups, &groupOrder); err != nil {
				return false, err
			}
		}
		nextReq, err := normalizeNextLink(reqPage.Links.Next, reqPath)
		if err != nil {
			return false, err
		}
		reqPath = nextReq
	}

	for _, key := range groupOrder {
		group := groups[key]
		if len(group.instances) == 0 {
			continue
		}
		// Process instances across all requests for this (app, category, report name) from newest
		// processingDate to oldest (preferring active ONGOING over ONE_TIME_SNAPSHOT on same-day ties)
		// so that overlapping requests cannot re-emit stale metrics or removed correction rows.
		slices.SortStableFunc(group.instances, func(a, b analyticsInstanceRef) int {
			if cmp := b.procDate.Compare(a.procDate); cmp != 0 {
				return cmp
			}
			if a.isOngoing != b.isOngoing {
				if a.isOngoing {
					return -1
				}
				return 1
			}
			return 0
		})
		supersededEventDates := make(map[string]struct{})
		seenInstanceIDs := make(map[string]struct{}, len(group.instances))
		for _, inst := range group.instances {
			if _, dup := seenInstanceIDs[inst.id]; dup {
				continue
			}
			seenInstanceIDs[inst.id] = struct{}{}
			done, instanceDates, err := s.walkAnalyticsInstanceSegments(ctx, resName, appID, inst.id, group.category, group.name, inst.procDate, limit, emitted, supersededEventDates, visit)
			if err != nil || !done {
				return done, err
			}
			for d := range instanceDates {
				supersededEventDates[d] = struct{}{}
			}
		}
	}
	return true, nil
}

func (s *Source) collectRequestReportInstances(ctx context.Context, resName, requestID string, isOngoing bool, lower, upper time.Time, groups map[analyticsReportKey]*analyticsReportGroup, groupOrder *[]analyticsReportKey) error {
	repPath := "/v1/analyticsReportRequests/" + url.PathEscape(requestID) + "/reports?limit=200"
	for repPath != "" {
		var repPage jsonAPIPage
		if err := s.client.requestJSON(ctx, resName, repPath, &repPage); err != nil {
			return err
		}
		for _, repObj := range repPage.Data {
			var repAttrs struct {
				Category string `json:"category"`
				Name     string `json:"name"`
			}
			_ = json.Unmarshal(repObj.Attributes, &repAttrs)
			instances, err := s.listAnalyticsReportInstances(ctx, resName, repObj.ID, isOngoing, lower, upper)
			if err != nil {
				return err
			}
			key := analyticsReportKey{category: repAttrs.Category, name: repAttrs.Name}
			group, ok := groups[key]
			if !ok {
				group = &analyticsReportGroup{
					category: repAttrs.Category,
					name:     repAttrs.Name,
				}
				groups[key] = group
				*groupOrder = append(*groupOrder, key)
			}
			group.instances = append(group.instances, instances...)
		}
		nextRep, err := normalizeNextLink(repPage.Links.Next, repPath)
		if err != nil {
			return err
		}
		repPath = nextRep
	}
	return nil
}

func (s *Source) listAnalyticsReportInstances(ctx context.Context, resName, reportID string, isOngoing bool, lower, upper time.Time) ([]analyticsInstanceRef, error) {
	var instances []analyticsInstanceRef
	instPath := "/v1/analyticsReports/" + url.PathEscape(reportID) + "/instances?filter[granularity]=DAILY&limit=200"
	for instPath != "" {
		var instPage jsonAPIPage
		if err := s.client.requestJSON(ctx, resName, instPath, &instPage); err != nil {
			return nil, err
		}
		for _, instObj := range instPage.Data {
			var instAttrs struct {
				ProcessingDate string `json:"processingDate"`
			}
			_ = json.Unmarshal(instObj.Attributes, &instAttrs)
			procDate, err := parseDateOrRFC3339(instAttrs.ProcessingDate)
			if err != nil {
				return nil, fmt.Errorf("instance %s invalid processingDate %q: %w", instObj.ID, instAttrs.ProcessingDate, err)
			}
			if !procDate.Before(upper) || (!lower.IsZero() && procDate.Before(lower)) {
				continue
			}
			instances = append(instances, analyticsInstanceRef{
				id:        instObj.ID,
				procDate:  procDate,
				isOngoing: isOngoing,
			})
		}
		nextInst, err := normalizeNextLink(instPage.Links.Next, instPath)
		if err != nil {
			return nil, err
		}
		instPath = nextInst
	}
	return instances, nil
}

func (s *Source) walkAnalyticsInstanceSegments(ctx context.Context, resName, appID, instanceID, category, name string, procDate time.Time, limit int, emitted *int, supersededEventDates map[string]struct{}, visit func(recordRow) error) (bool, map[string]struct{}, error) {
	seenEventDates := make(map[string]struct{})
	segPath := "/v1/analyticsReportInstances/" + url.PathEscape(instanceID) + "/segments?limit=200"
	for segPath != "" {
		var segPage jsonAPIPage
		if err := s.client.requestJSON(ctx, resName, segPath, &segPage); err != nil {
			return false, nil, err
		}
		for _, segObj := range segPage.Data {
			var segAttrs struct {
				URL string `json:"url"`
			}
			_ = json.Unmarshal(segObj.Attributes, &segAttrs)
			if segAttrs.URL == "" {
				return false, nil, fmt.Errorf("analytics segment %s has empty download url", segObj.ID)
			}
			rows, err := s.downloadAnalyticsSegmentRows(ctx, resName, instanceID, segPath, segObj.ID, segAttrs.URL)
			if err != nil {
				return false, nil, err
			}
			procDateStr := procDate.UTC().Format("2006-01-02")
			for _, metricsMap := range rows {
				eventDate := analyticsEventDate(metricsMap, procDateStr)
				if _, superseded := supersededEventDates[eventDate]; superseded {
					continue
				}
				seenEventDates[eventDate] = struct{}{}
				rawMetrics, _ := json.Marshal(metricsMap)
				row := recordRow{
					id:         fmt.Sprintf("%s:%s:%s:%s", appID, name, eventDate, analyticsDimensionHash(category, name, metricsMap)),
					appID:      appID,
					category:   category,
					name:       name,
					cursorTime: procDate,
					attributes: rawMetrics,
				}
				if err := visit(row); err != nil {
					return false, nil, err
				}
				*emitted++
				if limit > 0 && *emitted >= limit {
					return false, seenEventDates, nil
				}
			}
		}
		nextSeg, err := normalizeNextLink(segPage.Links.Next, segPath)
		if err != nil {
			return false, nil, err
		}
		segPath = nextSeg
	}
	return true, seenEventDates, nil
}

func (s *Source) downloadAnalyticsSegmentRows(ctx context.Context, resName, instanceID, segPagePath, segmentID, initialURL string) ([]map[string]string, error) {
	currentURL := initialURL
	const maxSegmentExpiryRetries = 2
	for attempt := 0; ; attempt++ {
		rows, err := s.downloadGzipTSV(ctx, resName, currentURL)
		if err == nil {
			return rows, nil
		}
		var api *apiError
		if attempt >= maxSegmentExpiryRetries || !errors.As(err, &api) || api.Status != http.StatusForbidden {
			return nil, err
		}
		freshURL, refreshErr := s.refreshAnalyticsSegmentURL(ctx, resName, instanceID, segPagePath, segmentID)
		if refreshErr != nil {
			return nil, refreshErr
		}
		currentURL = freshURL
	}
}

func (s *Source) refreshAnalyticsSegmentURL(ctx context.Context, resName, instanceID, segPagePath, segmentID string) (string, error) {
	var single struct {
		Data jsonAPIObject `json:"data"`
	}
	singlePath := "/v1/analyticsReportSegments/" + url.PathEscape(segmentID)
	if err := s.client.requestJSON(ctx, resName, singlePath, &single); err == nil && single.Data.ID == segmentID {
		var attrs struct {
			URL string `json:"url"`
		}
		_ = json.Unmarshal(single.Data.Attributes, &attrs)
		if attrs.URL != "" {
			return attrs.URL, nil
		}
	}
	nextPath := segPagePath
	if nextPath == "" {
		nextPath = "/v1/analyticsReportInstances/" + url.PathEscape(instanceID) + "/segments?limit=200"
	}
	for nextPath != "" {
		var page jsonAPIPage
		if err := s.client.requestJSON(ctx, resName, nextPath, &page); err != nil {
			return "", err
		}
		for _, item := range page.Data {
			if item.ID == segmentID {
				var attrs struct {
					URL string `json:"url"`
				}
				_ = json.Unmarshal(item.Attributes, &attrs)
				if attrs.URL == "" {
					return "", fmt.Errorf("analytics segment %s has empty download url on refresh", segmentID)
				}
				return attrs.URL, nil
			}
		}
		next, err := normalizeNextLink(page.Links.Next, nextPath)
		if err != nil {
			return "", err
		}
		nextPath = next
	}
	return "", fmt.Errorf("analytics segment %s not found on refresh", segmentID)
}

func analyticsEventDate(metricsMap map[string]string, fallback string) string {
	for _, key := range []string{"Date", "Event Date", "Install Day", "Begin Date", "CohortDate"} {
		if v := strings.TrimSpace(metricsMap[key]); v != "" {
			return v
		}
	}
	return fallback
}

func (s *Source) walkSalesReports(ctx context.Context, r resource, limit int, lower, upper time.Time, visit func(recordRow) error) (bool, time.Time, error) {
	endDay := upper.UTC().Truncate(24 * time.Hour)
	startDay := endDay.AddDate(0, 0, -defaultSalesBackfillDays)
	if !s.startDate.IsZero() {
		startDay = s.startDate.UTC().Truncate(24 * time.Hour)
	}
	if !lower.IsZero() && !lower.Equal(initialWatermark) {
		startDay = lower.UTC().Truncate(24 * time.Hour)
	}
	emitted := 0
	var earliestMissing time.Time
	for day := startDay; day.Before(endDay); day = day.AddDate(0, 0, 1) {
		if err := ctx.Err(); err != nil {
			return false, earliestMissing, err
		}
		dateStr := day.Format("2006-01-02")
		query := url.Values{
			"filter[frequency]":     {"DAILY"},
			"filter[reportDate]":    {dateStr},
			"filter[reportSubType]": {"SUMMARY"},
			"filter[reportType]":    {"SALES"},
			"filter[vendorNumber]":  {s.vendorNumber},
		}
		path := "/v1/salesReports?" + query.Encode()
		rows, err := s.downloadGzipTSV(ctx, r.name, path)
		if err != nil {
			var api *apiError
			if errors.As(err, &api) && api.Status == http.StatusNotFound {
				if earliestMissing.IsZero() && !day.Before(endDay.AddDate(0, 0, -salesRetryWindowDays)) {
					earliestMissing = day
				}
				continue // Report not yet available or no sales for this date.
			}
			return false, earliestMissing, err
		}
		for _, metricsMap := range rows {
			rawMetrics, _ := json.Marshal(metricsMap)
			beginDate := metricsMap["Begin Date"]
			if beginDate == "" {
				beginDate = dateStr
			}
			compositeID := strings.Join([]string{
				metricsMap["Provider"],
				metricsMap["Provider Country"],
				metricsMap["SKU"],
				metricsMap["Developer"],
				metricsMap["Title"],
				metricsMap["Version"],
				metricsMap["Product Type Identifier"],
				beginDate,
				metricsMap["End Date"],
				metricsMap["Customer Currency"],
				metricsMap["Country Code"],
				metricsMap["Currency of Proceeds"],
				metricsMap["Apple Identifier"],
				metricsMap["Customer Price"],
				metricsMap["Promo Code"],
				metricsMap["Parent Identifier"],
				metricsMap["Subscription"],
				metricsMap["Period"],
				metricsMap["Category"],
				metricsMap["CMB"],
				metricsMap["Device"],
				metricsMap["Supported Platforms"],
				metricsMap["Proceeds Reason"],
				metricsMap["Preserved Pricing"],
				metricsMap["Client"],
				metricsMap["Order Type"],
			}, ":")
			row := recordRow{
				id:         compositeID,
				appID:      metricsMap["SKU"],
				category:   metricsMap["Country Code"],
				name:       metricsMap["Product Type Identifier"],
				cursorTime: day,
				attributes: rawMetrics,
			}
			if err := visit(row); err != nil {
				return false, earliestMissing, err
			}
			emitted++
			if limit > 0 && emitted >= limit {
				return false, earliestMissing, nil
			}
		}
	}
	return true, earliestMissing, nil
}

func (s *Source) downloadGzipTSV(ctx context.Context, resourceName, pathOrURL string) ([]map[string]string, error) {
	data, err := s.client.requestBytes(ctx, resourceName, pathOrURL, "application/a-gzip, application/json")
	if err != nil {
		return nil, redactURLError(err)
	}
	var reader io.Reader = bytes.NewReader(data)
	if len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b {
		gz, err := gzip.NewReader(reader)
		if err != nil {
			return nil, fmt.Errorf("decompress gzip report: %w", err)
		}
		defer func() { _ = gz.Close() }()
		reader = gz
	}
	tsv := csv.NewReader(reader)
	tsv.Comma = '\t'
	tsv.LazyQuotes = true
	tsv.FieldsPerRecord = -1
	headers, err := tsv.Read()
	if errors.Is(err, io.EOF) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read report header: %w", err)
	}
	for i := range headers {
		headers[i] = strings.TrimSpace(headers[i])
	}
	var out []map[string]string
	for {
		record, err := tsv.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read report row: %w", err)
		}
		row := make(map[string]string, len(headers))
		for i, h := range headers {
			if h != "" && i < len(record) {
				row[h] = strings.TrimSpace(record[i])
			}
		}
		out = append(out, row)
	}
	if s.client.observe != nil {
		s.client.observe(filament.SourceProgress{Kind: filament.SourceProgressPageFetched, Resource: resourceName, Records: int64(len(out)), Bytes: int64(len(data)), URI: redactedURI(pathOrURL)})
	}
	return out, nil
}

func redactURLError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		cloned := *urlErr
		cloned.URL = redactedURI(cloned.URL)
		return &cloned
	}
	return err
}

// redactedURI removes the query string, which can carry signed download credentials.
func redactedURI(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	u.RawQuery = ""
	return u.String()
}

func normalizeNextLink(next, current string) (string, error) {
	if next == "" {
		return "", nil
	}
	if strings.HasPrefix(next, "http://") || strings.HasPrefix(next, "https://") {
		u, err := url.Parse(next)
		if err != nil {
			return "", fmt.Errorf("invalid pagination link: %w", err)
		}
		next = u.RequestURI()
	}
	if next == current {
		return "", fmt.Errorf("listing cursor did not advance")
	}
	return next, nil
}

func parseDateOrRFC3339(val string) (time.Time, error) {
	if t, err := time.Parse("2006-01-02", val); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339Nano, val); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("unsupported date format %q", val)
}

// appleAnalyticsDimensionsByCategory lists the explicit dimension columns defined in
// Apple's App Store Connect Analytics Report documentation per report category, plus
// report-specific overrides, so numeric dimensions (e.g. Hour, Age, Days Since Download)
// are never misclassified as measures.
var appleAnalyticsDimensionsByCategory = map[string][]string{
	"APP_USAGE": {
		"Date", "App Name", "App Apple Identifier", "App Version", "Device", "Platform Version",
		"Source Type", "Source Info", "Campaign", "Page Type", "Page Title", "Territory",
		"Event", "Engagement Type", "Install Type", "Purchase Type", "Download Type",
		"App Referrer", "Web Referrer", "Hour", "Age", "Days Since Download", "CohortDate",
	},
	"APP_STORE_ENGAGEMENT": {
		"Date", "App Name", "App Apple Identifier", "Device", "Platform Version", "Source Type",
		"Source Info", "Campaign", "Page Type", "Page Title", "Territory", "Engagement Type",
		"Event", "Search Term", "App Referrer", "Web Referrer", "Hour", "Age",
	},
	"COMMERCE": {
		"Date", "Event Date", "App Name", "App Apple Identifier", "In-App Purchase",
		"In-App Purchase Apple Identifier", "In-App Purchase Type", "Purchase Type",
		"Download Type", "Device", "Platform Version", "Source Type", "Source Info",
		"App Referrer", "Web Referrer", "Campaign", "Page Type", "Page Title", "Territory",
		"Subscription", "Subscription Name", "Subscription Apple Identifier",
		"Subscription Group ID", "Standard Subscription Duration", "Subscription Offer Name",
		"Subscription Offer Type", "Subscription Offer Duration", "Marketing Opt-In",
		"Marketing Opt-In Duration", "Offer Name", "Offer Code", "Offer Type",
		"Promotional Offer Name", "Promotional Offer Identifier", "Win-Back Offer Name",
		"Win-Back Offer Identifier", "Billing Period", "Paid Service Days Recovered",
		"Consecutive Paid Periods", "Original Start Date", "Start Date",
		"Previous Subscription Name", "Previous Subscription Apple Identifier",
		"Proceeds Reason", "Preserved Pricing", "Pre-Order", "Order Type", "Client",
		"Currency", "Customer Currency", "Proceeds Currency", "Tax Currency",
		"Age", "Hour", "Days Since Download", "Days Before Canceling", "Cancellation Reason",
	},
	"FRAMEWORK_USAGE": {
		"Date", "App Name", "App Apple Identifier", "App Version", "Device", "Platform Version",
		"Territory", "Framework", "Framework Type",
	},
	"PERFORMANCE": {
		"Date", "App Name", "App Apple Identifier", "App Version", "Device", "Platform Version",
		"Territory", "Connection Type", "Disk Space", "Percentile", "Error Type",
	},
}

// appleAnalyticsCommonDimensionColumns is the union of all documented App Store Connect
// analytics dimension headers used when a report name or category introduces shared dimensions.
var appleAnalyticsCommonDimensionColumns = []string{
	"Date", "Event Date", "Hour", "App Name", "App Apple Identifier", "App Version", "Build",
	"Device", "Platform", "Platform Version", "Territory", "Country", "Region", "Locale",
	"Source Type", "Source Info", "App Referrer", "Web Referrer", "Campaign",
	"Page Type", "Page Title", "Search Term", "Engagement Type", "Event", "Install Type",
	"Purchase Type", "Download Type", "In-App Purchase", "In-App Purchase Apple Identifier",
	"In-App Purchase Type", "Subscription", "Subscription Name", "Subscription Apple Identifier",
	"Subscription Group ID", "Standard Subscription Duration", "Subscription Offer Name",
	"Subscription Offer Type", "Subscription Offer Duration", "Marketing Opt-In",
	"Marketing Opt-In Duration", "Offer Name", "Offer Code", "Offer Type",
	"Promotional Offer Name", "Promotional Offer Identifier", "Win-Back Offer Name",
	"Win-Back Offer Identifier", "Billing Period", "Paid Service Days Recovered",
	"Consecutive Paid Periods", "Original Start Date", "Start Date",
	"Previous Subscription Name", "Previous Subscription Apple Identifier",
	"Proceeds Reason", "Preserved Pricing", "Pre-Order", "Order Type", "Client",
	"Currency", "Customer Currency", "Proceeds Currency", "Tax Currency",
	"Age", "Days Since Download", "Days Before Canceling", "Cancellation Reason",
	"CohortDate", "Framework", "Framework Type", "Connection Type", "Disk Space",
	"Percentile", "Error Type",
}

// analyticsDimensionHash computes a 128-bit SHA-256 hex digest over the report-specific
// Apple dimension columns so restated measure values upsert cleanly in place while report-specific
// and numeric dimensions (such as Install Status, Download Info, Install Package Type, Billing Period,
// Hour, or histogram buckets) remain distinct in the primary key.
func analyticsDimensionHash(category, reportName string, metricsMap map[string]string) string {
	dims := make(map[string]string, len(metricsMap))
	if reportDims, ok := lookupAnalyticsReportDimensions(reportName); ok {
		allowed := make(map[string]struct{}, len(reportDims))
		for _, col := range reportDims {
			allowed[col] = struct{}{}
		}
		for k, v := range metricsMap {
			if _, keep := allowed[k]; keep {
				dims[k] = v
			}
		}
	} else {
		catAllowed := make(map[string]struct{}, len(appleAnalyticsCommonDimensionColumns))
		for _, col := range appleAnalyticsDimensionsByCategory[strings.ToUpper(strings.TrimSpace(category))] {
			catAllowed[col] = struct{}{}
		}
		for _, col := range appleAnalyticsCommonDimensionColumns {
			catAllowed[col] = struct{}{}
		}
		for k, v := range metricsMap {
			if _, isKnownDim := catAllowed[k]; isKnownDim {
				dims[k] = v
				continue
			}
			if _, isKnownMeasure := appleAnalyticsKnownMeasures[k]; !isKnownMeasure {
				dims[k] = v
			}
		}
	}
	if reportName != "" {
		dims["_report_name"] = reportName
	}
	rawDims, _ := json.Marshal(dims)
	sum := sha256.Sum256(rawDims)
	return hex.EncodeToString(sum[:16])
}
