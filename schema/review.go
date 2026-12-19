package schema

// Review is the immutable policy for one named resource in an admitted run.
type Review struct {
	Scope                           string
	Required                        bool
	Approved, Rejected, ColumnTypes map[string]string
	KeepLimits, RetainColumns       []string
}

// Proposal identifies an exact physical change. Its token is a stale-plan
// check, never permission to bypass the connector's policy.
type Proposal struct {
	Column, Kind, Token string
	Allowed             bool
	Decision            string `json:",omitempty"`
}
