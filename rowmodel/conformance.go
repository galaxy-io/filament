package rowmodel

// ConformedValues counts changes to one column under one rule.
type ConformedValues struct {
	Repeated int64  `json:"repeated,omitempty"`
	Column   string `json:"column"`
	Rule     string `json:"rule"`
	Action   string `json:"action"`
	Values   int64  `json:"values"`
}
