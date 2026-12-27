package usagedata

import (
	"strings"

	"github.com/galaxy-io/modules/usage"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
)

// Report is Filament's part of one install's day. It holds counts, ranges and
// catalog connector names, never names, hosts, queries or error text.
type Report struct {
	V         int       `json:"v"`
	Setup     Setup     `json:"setup"`
	Inventory Inventory `json:"inventory"`
	Usage     Usage     `json:"usage"`
}

// Setup is which integrations the install runs with.
type Setup struct {
	Datastore string `json:"datastore"`
	Dispatch  string `json:"dispatch"`
	Secrets   string `json:"secrets"`
}

// Inventory is what the install holds at the end of the day.
type Inventory struct {
	Tenants                 string                      `json:"tenants"`
	Members                 string                      `json:"members"`
	Connections             map[string]map[string]int64 `json:"connections"`
	Pipelines               int64                       `json:"pipelines"`
	PipelinesByMode         map[string]int64            `json:"pipelines_by_mode"`
	PipelinesScheduled      int64                       `json:"pipelines_scheduled"`
	PipelinesWithTransforms int64                       `json:"pipelines_with_transforms"`
	Replication             map[string]int64            `json:"replication"`
	Notifiers               map[string]int64            `json:"notifiers"`
	WebhookEndpoints        int64                       `json:"webhook_endpoints"`
}

// Usage is what the install did during the day.
type Usage struct {
	Runs               map[string]int64                       `json:"runs"`
	RunsByTrigger      map[string]int64                       `json:"runs_by_trigger"`
	RunsByConnector    map[string]map[string]map[string]int64 `json:"runs_by_connector"`
	Records            string                                 `json:"records"`
	Bytes              string                                 `json:"bytes"`
	PipelinesCreated   int64                                  `json:"pipelines_created"`
	ConnectionsCreated int64                                  `json:"connections_created"`
}

// Build assembles the report from the day's counts.
func Build(counts filament.UsageCounts, catalog Catalog, setup Setup) Report {
	r := Report{
		V:     1,
		Setup: setup,
		Inventory: Inventory{
			Tenants:          usage.CountBucket(counts.Tenants),
			Members:          usage.CountBucket(counts.Members),
			Connections:      map[string]map[string]int64{"source": {}, "sink": {}},
			Pipelines:        int64(len(counts.Pipelines)),
			PipelinesByMode:  map[string]int64{"bounded": 0, "continuous": 0},
			Replication:      map[string]int64{"standard": 0, "cdc": 0},
			Notifiers:        map[string]int64{},
			WebhookEndpoints: counts.WebhookEndpoints,
		},
		Usage: Usage{
			Runs:               map[string]int64{},
			RunsByTrigger:      map[string]int64{"schedule": 0, "manual": 0},
			RunsByConnector:    map[string]map[string]map[string]int64{"source": {}, "sink": {}},
			Records:            usage.RecordsBucket(counts.Records),
			Bytes:              usage.BytesBucket(counts.Bytes),
			PipelinesCreated:   counts.PipelinesCreated,
			ConnectionsCreated: counts.ConnectionsCreated,
		},
	}
	connections := make(map[string]filament.UsageConnection, len(counts.Connections))
	for _, c := range counts.Connections {
		connections[c.ID] = c
		if byConnector, ok := r.Inventory.Connections[c.Kind]; ok && !c.Deleted {
			byConnector[catalog.name(c.Kind, c.Connector)]++
		}
	}
	for _, p := range counts.Pipelines {
		r.Inventory.PipelinesByMode[mode(p.Continuous)]++
		r.Inventory.Replication[replication(p.Graph)]++
		if p.Scheduled {
			r.Inventory.PipelinesScheduled++
		}
		if hasTransform(p.Graph) {
			r.Inventory.PipelinesWithTransforms++
		}
	}
	for kind, n := range counts.Notifiers {
		r.Inventory.Notifiers[kind] += n
	}
	for _, runs := range counts.Runs {
		status := runStatus(runs.Status)
		r.Usage.Runs[status] += runs.Count
		r.Usage.RunsByTrigger[trigger(runs.Scheduled)] += runs.Count
		for kind, names := range connectorsOf(runs.Graph, connections, catalog) {
			for name := range names {
				byStatus := r.Usage.RunsByConnector[kind][name]
				if byStatus == nil {
					byStatus = map[string]int64{}
					r.Usage.RunsByConnector[kind][name] = byStatus
				}
				byStatus[status] += runs.Count
			}
		}
	}
	return r
}

// connectorsOf names, by kind, the connectors a graph's nodes use, each once.
func connectorsOf(graph *ingestionv1.PipelineGraph, connections map[string]filament.UsageConnection, catalog Catalog) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for _, node := range graph.GetNodes() {
		c, ok := connections[node.GetConnectionId()]
		if !ok || (c.Kind != "source" && c.Kind != "sink") {
			continue
		}
		if out[c.Kind] == nil {
			out[c.Kind] = map[string]bool{}
		}
		out[c.Kind][catalog.name(c.Kind, c.Connector)] = true
	}
	return out
}

func replication(graph *ingestionv1.PipelineGraph) string {
	for _, edge := range graph.GetEdges() {
		if edge.GetReadMode() == ingestionv1.ReadMode_READ_MODE_CDC {
			return "cdc"
		}
	}
	return "standard"
}

func hasTransform(graph *ingestionv1.PipelineGraph) bool {
	for _, edge := range graph.GetEdges() {
		if len(edge.GetTransform().GetFields()) > 0 {
			return true
		}
	}
	return false
}

func mode(continuous bool) string {
	if continuous {
		return "continuous"
	}
	return "bounded"
}

func trigger(scheduled bool) string {
	if scheduled {
		return "schedule"
	}
	return "manual"
}

func runStatus(s filament.RunStatus) string {
	switch s {
	case filament.RunCompleted:
		return "completed"
	case filament.RunFailed:
		return "failed"
	case filament.RunCanceled:
		return "canceled"
	case filament.RunPartial:
		return "partial"
	default:
		return "other"
	}
}

const custom = "custom"

// Catalog holds, by kind, the connector names a report may name.
type Catalog map[string]map[string]bool

// CatalogOf keeps the connectors of c that ship with Filament, without their
// versions. Custom sources are left out, so they report as custom.
func CatalogOf(c filament.Catalog) Catalog {
	out := Catalog{"source": {}, "sink": {}}
	for _, spec := range c.Sources {
		if !spec.IsCustom {
			out["source"][unversioned(spec.Name)] = true
		}
	}
	for _, spec := range c.Sinks {
		out["sink"][unversioned(spec.Name)] = true
	}
	return out
}

func (c Catalog) name(kind, connector string) string {
	if name := unversioned(connector); c[kind][name] {
		return name
	}
	return custom
}

func unversioned(name string) string {
	base, _, _ := strings.Cut(name, "@")
	return base
}
