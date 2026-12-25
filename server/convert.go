package server

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/structpb"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/internal/compile"
)

func runStatusToProto(status filament.RunStatus) ingestionv1.RunStatus {
	switch status {
	case filament.RunRequested:
		return ingestionv1.RunStatus_RUN_STATUS_REQUESTED
	case filament.RunRunning:
		return ingestionv1.RunStatus_RUN_STATUS_RUNNING
	case filament.RunCompleted:
		return ingestionv1.RunStatus_RUN_STATUS_COMPLETED
	case filament.RunFailed:
		return ingestionv1.RunStatus_RUN_STATUS_FAILED
	case filament.RunCanceled:
		return ingestionv1.RunStatus_RUN_STATUS_CANCELED
	case filament.RunPaused:
		return ingestionv1.RunStatus_RUN_STATUS_PAUSED
	case filament.RunPartial:
		return ingestionv1.RunStatus_RUN_STATUS_PARTIAL
	case filament.ResourceSchemaRejected:
		return ingestionv1.RunStatus_RUN_STATUS_SCHEMA_REJECTED
	case filament.ResourceAwaitingReview:
		return ingestionv1.RunStatus_RUN_STATUS_AWAITING_REVIEW
	case filament.RunScheduled:
		return ingestionv1.RunStatus_RUN_STATUS_SCHEDULED
	default:
		return ingestionv1.RunStatus_RUN_STATUS_UNSPECIFIED
	}
}

func runStatusesFromProto(statuses []ingestionv1.RunStatus) []filament.RunStatus {
	out := make([]filament.RunStatus, 0, len(statuses))
	for _, status := range statuses {
		switch status {
		case ingestionv1.RunStatus_RUN_STATUS_REQUESTED:
			out = append(out, filament.RunRequested)
		case ingestionv1.RunStatus_RUN_STATUS_RUNNING:
			out = append(out, filament.RunRunning)
		case ingestionv1.RunStatus_RUN_STATUS_COMPLETED:
			out = append(out, filament.RunCompleted)
		case ingestionv1.RunStatus_RUN_STATUS_FAILED:
			out = append(out, filament.RunFailed)
		case ingestionv1.RunStatus_RUN_STATUS_CANCELED:
			out = append(out, filament.RunCanceled)
		case ingestionv1.RunStatus_RUN_STATUS_PAUSED:
			out = append(out, filament.RunPaused)
		case ingestionv1.RunStatus_RUN_STATUS_PARTIAL:
			out = append(out, filament.RunPartial)
		case ingestionv1.RunStatus_RUN_STATUS_SCHEMA_REJECTED:
			out = append(out, filament.ResourceSchemaRejected)
		case ingestionv1.RunStatus_RUN_STATUS_AWAITING_REVIEW:
			out = append(out, filament.ResourceAwaitingReview)
		case ingestionv1.RunStatus_RUN_STATUS_SCHEDULED:
			out = append(out, filament.RunScheduled)
		}
	}
	return out
}

func runSignalFromProto(signal ingestionv1.RunSignal) (filament.Signal, error) {
	switch signal {
	case ingestionv1.RunSignal_RUN_SIGNAL_PAUSE:
		return filament.SignalPause, nil
	case ingestionv1.RunSignal_RUN_SIGNAL_RESUME:
		return filament.SignalResume, nil
	case ingestionv1.RunSignal_RUN_SIGNAL_CANCEL:
		return filament.SignalCancel, nil
	default:
		return 0, fmt.Errorf("signal is required")
	}
}

// epochMillis renders a stamp for the wire, where 0 means unset.
func epochMillis(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func runInfoToProto(state filament.RunState) *ingestionv1.RunInfo {
	var endedAt int64
	if state.EndedAt != nil {
		endedAt = state.EndedAt.UnixMilli()
	}
	return &ingestionv1.RunInfo{
		Id:                 string(state.Run),
		TenantId:           string(state.Tenant),
		PipelineId:         state.Request.PipelineID,
		PipelineVersionId:  state.Request.PipelineVersionID,
		Status:             runStatusToProto(state.Status),
		Records:            state.Records,
		Bytes:              state.Bytes,
		Error:              state.Error,
		StartedAt:          epochMillis(state.StartedAt),
		EndedAt:            endedAt,
		SourceConnectionId: state.Request.SourceConnectionID,
		SinkConnectionId:   state.Request.SinkConnectionID,
		Resources:          state.Request.Resources,
		FailedResources:    resourcesWithStatus(state.Resources, filament.RunFailed),
		RejectedResources:  resourcesWithStatus(state.Resources, filament.ResourceSchemaRejected),
		PendingResources:   resourcesWithStatus(state.Resources, filament.ResourceAwaitingReview),
		AlteredValues:      alteredValues(state.Resources),
		CpuSeconds:         state.CPUSeconds,
		MemoryPeakBytes:    state.MemoryPeakBytes,
		CreatedAt:          epochMillis(state.CreatedAt),
		ScheduledAt:        epochMillis(state.ScheduledAt),
		RequestedAt:        epochMillis(state.RequestedAt),
		UpdatedAt:          epochMillis(state.UpdatedAt),
	}
}

func resourcesWithStatus(resources []filament.ResourceState, status filament.RunStatus) []string {
	var out []string
	for _, r := range resources {
		if r.Status == status {
			out = append(out, r.Resource)
		}
	}
	return out
}

// alteredValues totals the values a run changed to fit its sink's types.
func alteredValues(resources []filament.ResourceState) int64 {
	var total int64
	for _, r := range resources {
		total += r.AlteredValues()
	}
	return total
}

// conformedToProto renders a resource's alteration counts.
func conformedToProto(counts []filament.ConformedValues) []*ingestionv1.ConformedValues {
	if len(counts) == 0 {
		return nil
	}
	out := make([]*ingestionv1.ConformedValues, len(counts))
	for i, c := range counts {
		out[i] = &ingestionv1.ConformedValues{Column: c.Column, Rule: c.Rule, Action: c.Action, Values: c.Values, RepeatedValues: c.Repeated}
	}
	return out
}

func eventToProto(f events.Fact, replay bool) *ingestionv1.RunEvent {
	return &ingestionv1.RunEvent{
		EventType: f.Name,
		TenantId:  string(f.Tenant),
		RunId:     string(f.Run),
		Resource:  f.Resource,
		Seq:       f.Seq,
		CreatedAt: f.At.UnixMilli(),
		Fields:    eventFieldsToProto(f.Data),
		IsReplay:  replay,
	}
}

// eventFieldsToProto flattens a typed payload into the proto field union.
func eventFieldsToProto(data any) *ingestionv1.RunEventFields {
	fields := &ingestionv1.RunEventFields{}
	switch d := data.(type) {
	case events.RunCompletedEvent:
		fields.Records, fields.Bytes = d.Records, d.Bytes
		fields.Error = events.QuarantineWarning(d.Quarantined, "")
	case events.RunPausedEvent:
		fields.Error = events.QuarantineWarning(d.Quarantined, "")
	case events.RunFailedEvent:
		fields.Error = d.Error
	case events.RunPartialEvent:
		fields.Error = d.Error
	case events.PageFetchedEvent:
		fields.Records, fields.Bytes, fields.Uri = d.Records, d.Bytes, d.URI
	case events.FanOutStartedEvent:
		fields.ParentsTotal = d.ParentsTotal
	case events.ResourceCompletedEvent:
		fields.Records, fields.Bytes = d.Records, d.Bytes
	case events.ResourceFailedEvent:
		fields.Error = d.Error
	case events.BatchBufferedEvent:
		fields.Records, fields.Bytes = d.Records, d.Bytes
	case events.BatchRejectedEvent:
		fields.Records = d.Records
	case events.BatchWrittenEvent:
		fields.Records, fields.Bytes, fields.Uri, fields.Crc = d.Records, d.Bytes, d.URI, d.CRC
		fields.Checkpoint = checkpointToProto(d.Checkpoint)
	case events.IntegrityVerifiedEvent:
		fields.Crc = d.CRC
	case events.EncodedIntegrityVerifiedEvent:
		fields.Crc = d.CRC
	case events.ChunkDivergenceEvent:
		fields.Crc, fields.Error = d.CRC, d.Error
	case events.WatermarkAdvancedEvent:
		fields.Checkpoint = checkpointToProto(d.Checkpoint)
	case events.CheckpointSavedEvent:
		fields.Checkpoint = checkpointToProto(d.Checkpoint)
	case events.RateLimitedEvent:
		fields.RetryAfterMs = d.RetryAfter.Milliseconds()
	case events.StreamAttemptEndedEvent:
		fields.Error = d.Error
	case events.RetryExhaustedEvent:
		fields.Error = d.Error
	case events.FunctionInvokedEvent:
		fields.Records = d.Records
	case events.FunctionFailedEvent:
		fields.Error = d.Error
	}
	return fields
}

func checkpointToProto(checkpoint *filament.CheckpointData) *structpb.Struct {
	if checkpoint == nil {
		return nil
	}
	value, err := structpb.NewStruct(map[string]any{
		"resource": checkpoint.ResourceName,
		"cursor":   checkpoint.Cursor,
	})
	if err != nil {
		return nil
	}
	return value
}

func tailResponse(ev *ingestionv1.RunEvent) *ingestionv1.TailRunResponse {
	return &ingestionv1.TailRunResponse{Event: ev}
}

// snapshotTime uses a known lifecycle stamp. Resource snapshots have no separate
// timestamp, so their time reflects the containing run snapshot.
func snapshotTime(state filament.RunState) int64 {
	if state.EndedAt != nil && !state.EndedAt.IsZero() {
		return state.EndedAt.UnixMilli()
	}
	for _, at := range []time.Time{state.UpdatedAt, state.StartedAt, state.RequestedAt, state.CreatedAt} {
		if !at.IsZero() {
			return at.UnixMilli()
		}
	}
	return time.Now().UnixMilli()
}

func runSnapshotEvent(state filament.RunState, replay bool) *ingestionv1.RunEvent {
	return &ingestionv1.RunEvent{
		EventType: runEventType(state.Status),
		CreatedAt: snapshotTime(state),
		TenantId:  string(state.Tenant),
		RunId:     string(state.Run),
		Fields: &ingestionv1.RunEventFields{
			Records: state.Records,
			Bytes:   state.Bytes,
			Error:   state.Error,
		},
		IsReplay: replay,
	}
}

func runStatusTerminal(status filament.RunStatus) bool {
	switch status {
	case filament.RunCompleted, filament.RunFailed, filament.RunCanceled, filament.RunPaused, filament.RunPartial:
		return true
	default:
		return false
	}
}

func runEventType(status filament.RunStatus) string {
	switch status {
	case filament.RunRequested:
		return events.RunRequested.Name()
	case filament.RunRunning:
		return events.RunStarted.Name()
	case filament.RunCompleted:
		return events.RunCompleted.Name()
	case filament.RunFailed:
		return events.RunFailed.Name()
	case filament.RunCanceled:
		return "run.canceled"
	case filament.RunPaused:
		return "run.paused"
	case filament.RunPartial:
		return events.RunPartial.Name()
	default:
		return "unspecified"
	}
}

func runStatusEventType(status filament.RunStatus) string {
	switch status {
	case filament.RunRequested:
		return events.RunRequested.Name()
	case filament.RunRunning:
		return events.ResourceStarted.Name()
	case filament.RunCompleted:
		return events.ResourceCompleted.Name()
	case filament.ResourceSchemaRejected:
		return events.ResourceSchemaRejected.Name()
	case filament.ResourceAwaitingReview:
		return events.ResourceAwaitingReview.Name()
	case filament.RunFailed:
		return events.ResourceFailed.Name()
	case filament.RunCanceled:
		return "run.canceled"
	case filament.RunPaused:
		return "run.paused"
	case filament.RunPartial:
		return events.RunPartial.Name()
	default:
		return "unspecified"
	}
}

func validationError(message string) *ingestionv1.ValidateConfigResponse {
	return &ingestionv1.ValidateConfigResponse{
		Valid: false,
		Errors: []*ingestionv1.ValidationError{{
			Message: message,
		}},
	}
}

func schemaValidationError(err error) *ingestionv1.ValidateConfigResponse {
	response := validationError(err.Error())
	if fieldErr, ok := err.(*configValidationError); ok {
		response.Errors[0].Field = fieldErr.Field
	}
	return response
}

type configValidationError struct {
	Field   string
	Message string
}

func (e *configValidationError) Error() string { return e.Message }

func requiredConfigFieldError(path string) error {
	return &configValidationError{Field: path, Message: path + " is required"}
}

func validateConfigSchema(schema filament.ConfigSchema, cfg filament.Config) error {
	return validateConfigScope(schema, cfg, filament.ScopeConnection)
}

// validateConfigScope checks the fields of one scope. A pipeline-scoped field
// with a default is filled at run time, so its absence is never an error.
func validateConfigScope(schema filament.ConfigSchema, cfg filament.Config, scope filament.FieldScope) error {
	for _, field := range schema.Fields {
		if field.Scope != scope {
			continue
		}
		if scope == filament.ScopePipeline && field.Default != nil && !cfg.Has(field.Name) {
			continue
		}
		if err := validateConfigField(field, schema.Fields, cfg, field.Name); err != nil {
			return err
		}
	}
	return nil
}

func validateConfigField(field filament.ConfigField, siblings []filament.ConfigField, cfg filament.Config, path string) error {
	if !fieldIsVisible(field, siblings, cfg) {
		return nil
	}
	if field.Required && !cfg.Has(field.Name) {
		return requiredConfigFieldError(path)
	}
	if field.Required && (field.Type == filament.FieldString || field.Type == filament.FieldSecret || field.Type == filament.FieldEnum) && strings.TrimSpace(cfg.String(field.Name)) == "" {
		return requiredConfigFieldError(path)
	}
	if field.Required && field.Type == filament.FieldList && configListLen(cfg.Raw()[field.Name]) == 0 {
		return requiredConfigFieldError(path)
	}
	if !cfg.Has(field.Name) || len(field.Fields) == 0 {
		return nil
	}
	nested := cfg.Sub(field.Name)
	for _, child := range field.Fields {
		if err := validateConfigField(child, field.Fields, nested, path+"."+child.Name); err != nil {
			return err
		}
	}
	return nil
}

func configListLen(value any) int {
	switch value := value.(type) {
	case []string:
		return len(value)
	case []any:
		return len(value)
	case string:
		count := 0
		for _, item := range strings.Split(value, ",") {
			if strings.TrimSpace(item) != "" {
				count++
			}
		}
		return count
	default:
		return 0
	}
}

// fieldIsVisible reports whether a conditional field is active for cfg. A
// controlling field that is absent or blank counts as its schema default,
// because that is the value the connector will use.
func fieldIsVisible(field filament.ConfigField, siblings []filament.ConfigField, cfg filament.Config) bool {
	if field.VisibleWhen == nil {
		return true
	}
	controller := field.VisibleWhen.Field
	actual := cfg.String(controller)
	if b, ok := cfg.Raw()[controller].(bool); ok {
		actual = strconv.FormatBool(b)
	}
	if raw, ok := cfg.Raw()[controller]; !ok || raw == nil || raw == "" {
		for _, sibling := range siblings {
			if sibling.Name == controller && sibling.Default != nil {
				actual = fmt.Sprint(sibling.Default)
				break
			}
		}
	}
	return slices.Contains(field.VisibleWhen.Values, actual)
}

// runOptionsFromProto keeps the optional failure policy separate until the
// compiler resolves it against the pipeline. Other zero fields use defaults.
func runOptionsFromProto(o *ingestionv1.RunOptions) compile.RunOptionOverrides {
	if o == nil {
		return compile.RunOptionOverrides{}
	}
	opts := filament.RunOptions{
		FetchSize:           int(o.GetFetchSize()),
		BatchMaxRows:        int(o.GetBatchMaxRows()),
		BatchMaxBytes:       o.GetBatchMaxBytes(),
		SnapshotParallelism: int(o.GetSnapshotParallelism()),
		CheckpointEvery:     int(o.GetCheckpointEvery()),
	}
	// Callers validate the wire enum before conversion.
	switch o.GetExecutionMode() {
	case ingestionv1.ExecutionMode_EXECUTION_MODE_BOUNDED:
		opts.Execution = filament.ExecutionBounded
	case ingestionv1.ExecutionMode_EXECUTION_MODE_CONTINUOUS:
		opts.Execution = filament.ExecutionContinuous
	}
	if rl := o.GetRateLimit(); rl != nil {
		opts.RateLimit = &filament.RatePolicy{
			RequestsPerSecond: rl.GetRequestsPerSecond(),
			Burst:             int(rl.GetBurst()),
		}
	}
	return compile.RunOptionOverrides{Options: opts, FailOnError: o.FailOnError}
}
