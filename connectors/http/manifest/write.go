package manifest

// A resource's write operations, turning it into a selectable sink destination
type ResourceWrites struct {
	UseFields     []string           `yaml:"use_fields,omitempty"`
	ExcludeFields []string           `yaml:"exclude_fields,omitempty"`
	PrimaryKey    []string           `yaml:"primary_key"`
	Ops           map[string]WriteOp `yaml:",inline"`
}

// One write operation as a single HTTP request rendered from an incoming record
type WriteOp struct {
	Method   string            `yaml:"method"`
	Path     string            `yaml:"path"`
	Query    map[string]string `yaml:"query,omitempty"`
	Headers  map[string]string `yaml:"headers,omitempty"`
	Body     BodySpec          `yaml:"body,omitempty"`
	Response WriteResponse     `yaml:"response,omitempty"`
}

// Configures how many rows go into one request and how many requests may run concurrently
type WriteBatch struct {
	MaxRows     int `yaml:"max_rows,omitempty"`
	Concurrency int `yaml:"concurrency,omitempty"`
}

// Configures what to read back from a write's response
type WriteResponse struct {
	ID string `yaml:"id,omitempty"`
}

// Restricts the operation keys a writes block may declare
var knownWriteOps = map[string]bool{
	"upsert": true,
	"insert": true,
	"update": true,
	"delete": true,
}
