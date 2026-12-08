package manifest

// ResourceWrites declares a resource's write operations, turning it into a
// selectable sink destination. Reads and writes share the same field set via
// UseFields, so a resource has one central definition for both directions.
type ResourceWrites struct {
	UseFields     []string           `yaml:"use_fields,omitempty"`
	ExcludeFields []string           `yaml:"exclude_fields,omitempty"`
	PrimaryKey    []string           `yaml:"primary_key"`
	Ops           map[string]WriteOp `yaml:",inline"`
}

// WriteOp describes one write operation (upsert, insert, update, delete, ...)
// as a single HTTP request rendered from an incoming record.
type WriteOp struct {
	Method   string            `yaml:"method"`
	Path     string            `yaml:"path"`
	Query    map[string]string `yaml:"query,omitempty"`
	Headers  map[string]string `yaml:"headers,omitempty"`
	Body     BodySpec          `yaml:"body,omitempty"`
	Response WriteResponse     `yaml:"response,omitempty"`
}

// WriteBatch configures how many rows go into one request and how many
// requests may run concurrently.
type WriteBatch struct {
	MaxRows     int `yaml:"max_rows,omitempty"`
	Concurrency int `yaml:"concurrency,omitempty"`
}

// WriteResponse configures what to read back from a write's response.
type WriteResponse struct {
	ID string `yaml:"id,omitempty"`
}

// knownWriteOps restricts the operation keys a writes block may declare.
var knownWriteOps = map[string]bool{
	"upsert": true,
	"insert": true,
	"update": true,
	"delete": true,
}
