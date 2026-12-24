package object

import (
	"fmt"
	"strings"
	"text/template"
	"time"

	"github.com/galaxy-io/filament"
)

const (
	// DefaultPartition places resource objects in one UTC date directory.
	DefaultPartition = "dt={{.Date}}"
	runsDir          = "_runs"
	successMarker    = "_SUCCESS.json"
)

type partitionData struct {
	Resource  string
	Run       string
	Date      string
	StartedAt time.Time
}

// ParsePartition compiles and validates a resource partition template.
func ParsePartition(text string) (*template.Template, error) {
	tmpl, err := template.New("partition").Option("missingkey=error").Parse(text)
	if err != nil {
		return nil, err
	}
	if _, err := renderPartition(tmpl, newPartitionData("resource", "run", time.Unix(0, 0))); err != nil {
		return nil, err
	}
	return tmpl, nil
}

func newPartitionData(resource string, run filament.RunID, startedAt time.Time) partitionData {
	startedAt = startedAt.UTC()
	return partitionData{Resource: resource, Run: string(run), Date: startedAt.Format(time.DateOnly), StartedAt: startedAt}
}

func renderPartition(tmpl *template.Template, data partitionData) (string, error) {
	var out strings.Builder
	if err := tmpl.Execute(&out, data); err != nil {
		return "", err
	}
	rendered := out.String()
	if rendered == "" {
		return "", nil
	}
	for _, segment := range strings.Split(rendered, "/") {
		switch segment {
		case "", ".", "..":
			return "", fmt.Errorf("partition renders invalid path %q", rendered)
		}
	}
	return rendered, nil
}

// Layout places one run's resource objects and its success marker.
type Layout struct {
	prefix    string
	run       filament.RunID
	writeID   filament.RunID
	startedAt time.Time
	partition *template.Template
	extension string
}

// NewLayout creates an immutable object layout for a run.
func NewLayout(prefix string, partition *template.Template, extension string, run filament.RunSpec) Layout {
	startedAt := run.StartedAt
	if !run.SinkWriteStartedAt.IsZero() {
		startedAt = run.SinkWriteStartedAt
	}
	if startedAt.IsZero() {
		startedAt = time.Now()
	}
	writeID := run.SinkWriteIdentity()
	if run.SinkWriteID == "" && run.ResumeWriteID != "" {
		// The run ID names the objects and manifest committed before the pause.
		writeID = run.ResumeWriteID
	}
	return Layout{prefix: prefix, run: run.Run, writeID: writeID, startedAt: startedAt, partition: partition, extension: extension}
}

// Object returns the key of a resource's file-th object. Files are numbered
// from zero so a resource that rolls into several objects lists them in order,
// and a resource with one object has the same shape as one with many.
func (l Layout) Object(resource string, file int) (string, error) {
	if file < 0 {
		return "", fmt.Errorf("negative file number %d", file)
	}
	partition, err := renderPartition(l.partition, newPartitionData(resource, l.run, l.startedAt))
	if err != nil {
		return "", err
	}
	name := fmt.Sprintf("%s.%04d%s", l.writeID, file, l.extension)
	if partition == "" {
		return l.join(resource, name), nil
	}
	return l.join(resource, partition, name), nil
}

// Success returns the run success-marker key.
func (l Layout) Success() string {
	if l.writeID != l.run {
		return l.join(runsDir, string(l.run), string(l.writeID), successMarker)
	}
	return l.join(runsDir, string(l.run), successMarker)
}

// Run returns the run identifier captured by the layout.
func (l Layout) Run() filament.RunID { return l.run }

func (l Layout) join(parts ...string) string {
	if l.prefix != "" {
		parts = append([]string{l.prefix}, parts...)
	}
	return strings.Join(parts, "/")
}
