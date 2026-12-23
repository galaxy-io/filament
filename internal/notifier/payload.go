package notifier

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/events"
)

// The webhook event shapes. These are the customer-facing contract for each
// exported event kind, kept apart from the internal catalog so the catalog
// can change without breaking receivers. Fields are only ever added.
type (
	// RunStarted reports a worker beginning a run.
	RunStarted struct {
		Type  string    `json:"type"`
		RunID string    `json:"run_id"`
		At    time.Time `json:"at"`
	}

	// RunCompleted reports a run that landed every resource.
	RunCompleted struct {
		Type            string                        `json:"type"`
		RunID           string                        `json:"run_id"`
		At              time.Time                     `json:"at"`
		Records         int64                         `json:"records"`
		Bytes           int64                         `json:"bytes"`
		Quarantined     []events.RowQuarantineSummary `json:"quarantined,omitzero"`
		QuarantineTable string                        `json:"quarantine_table,omitempty"`
	}

	// RunFailed reports a run that ended in failure.
	RunFailed struct {
		Type  string    `json:"type"`
		RunID string    `json:"run_id"`
		At    time.Time `json:"at"`
	}

	// RunPartial reports a run that landed some resources but not all.
	RunPartial struct {
		Type            string                        `json:"type"`
		RunID           string                        `json:"run_id"`
		At              time.Time                     `json:"at"`
		Quarantined     []events.RowQuarantineSummary `json:"quarantined,omitzero"`
		QuarantineTable string                        `json:"quarantine_table,omitempty"`
	}

	// RunCanceled reports a run stopped by a cancellation request.
	RunCanceled struct {
		Type  string    `json:"type"`
		RunID string    `json:"run_id"`
		At    time.Time `json:"at"`
	}

	// RunPaused reports a run suspended for a later continuation. Committed
	// reports whether the sink reached a boundary that can promote checkpoints.
	RunPaused struct {
		Type            string                        `json:"type"`
		RunID           string                        `json:"run_id"`
		At              time.Time                     `json:"at"`
		Committed       bool                          `json:"committed"`
		Quarantined     []events.RowQuarantineSummary `json:"quarantined,omitzero"`
		QuarantineTable string                        `json:"quarantine_table,omitempty"`
	}

	// BatchWritten reports one batch a continuous run committed for a resource.
	BatchWritten struct {
		Type     string    `json:"type"`
		RunID    string    `json:"run_id"`
		Resource string    `json:"resource"`
		At       time.Time `json:"at"`
		Records  int64     `json:"records"`
		Bytes    int64     `json:"bytes"`
	}

	// StreamAttemptEnded reports a continuous run's worker ending with an
	// error. The run itself may be retried or paused.
	StreamAttemptEnded struct {
		Type  string    `json:"type"`
		RunID string    `json:"run_id"`
		At    time.Time `json:"at"`
		Error string    `json:"error"`
	}

	// SchemaDetected reports a schema difference seen on one side of a
	// resource. Side is "source" or "sink".
	SchemaDetected struct {
		Type     string         `json:"type"`
		RunID    string         `json:"run_id"`
		Resource string         `json:"resource"`
		At       time.Time      `json:"at"`
		Side     string         `json:"side"`
		Policy   string         `json:"policy"`
		Changes  []SchemaChange `json:"changes"`
	}

	// SchemaChange is one difference: its kind, such as add_field, and the
	// field it applies to when there is one.
	SchemaChange struct {
		Kind  string `json:"kind"`
		Field string `json:"field,omitempty"`
	}
)

// Project renders an exported fact as its webhook event. Every exported kind
// must have a case here.
func Project(f events.Fact) (json.RawMessage, error) {
	var body any
	switch d := f.Data.(type) {
	case events.SchemaReviewEvent:
		id := "run_id"
		if d.PipelineID != "" {
			id = "check_id"
		}
		body = map[string]any{"type": f.Name, id: string(f.Run), "at": f.At, "resource": f.Resource, "outcome": d.Outcome}
	case events.RunStartedEvent:
		body = RunStarted{Type: f.Name, RunID: string(f.Run), At: f.At}
	case events.RunCompletedEvent:
		body = RunCompleted{Type: f.Name, RunID: string(f.Run), At: f.At, Records: d.Records, Bytes: d.Bytes, Quarantined: d.Quarantined, QuarantineTable: quarantineTable(d.Quarantined)}
	case events.RunFailedEvent:
		body = RunFailed{Type: f.Name, RunID: string(f.Run), At: f.At}
	case events.RunPartialEvent:
		body = RunPartial{Type: f.Name, RunID: string(f.Run), At: f.At, Quarantined: d.Quarantined, QuarantineTable: quarantineTable(d.Quarantined)}
	case events.RunCanceledEvent:
		body = RunCanceled{Type: f.Name, RunID: string(f.Run), At: f.At}
	case events.RunPausedEvent:
		body = RunPaused{Type: f.Name, RunID: string(f.Run), At: f.At, Committed: d.Committed, Quarantined: d.Quarantined, QuarantineTable: quarantineTable(d.Quarantined)}
	case events.BatchWrittenEvent:
		body = BatchWritten{Type: f.Name, RunID: string(f.Run), Resource: f.Resource, At: f.At, Records: d.Records, Bytes: d.Bytes}
	case events.StreamAttemptEndedEvent:
		body = StreamAttemptEnded{Type: f.Name, RunID: string(f.Run), At: f.At, Error: d.Error}
	case events.SchemaDetectedEvent:
		changes := make([]SchemaChange, 0, len(d.Changes))
		for _, c := range d.Changes {
			changes = append(changes, SchemaChange{Kind: string(c.Kind), Field: c.Field})
		}
		body = SchemaDetected{Type: f.Name, RunID: string(f.Run), Resource: f.Resource, At: f.At, Side: d.Side, Policy: string(d.Policy), Changes: changes}
	default:
		return nil, fmt.Errorf("notifier: %s has no webhook payload", f.Name)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("notifier: encode %s payload: %w", f.Name, err)
	}
	return raw, nil
}

func quarantineTable(summaries []events.RowQuarantineSummary) string {
	if len(summaries) > 0 {
		return filament.QuarantineTable
	}
	return ""
}
