package shared

// TargetSuggestion is a safe, semantic alternative target. It deliberately
// excludes selectors and other page metadata.
type TargetSuggestion struct {
	Ref  string `json:"ref"`
	Role string `json:"role,omitempty"`
	Name string `json:"name,omitempty"`
}

// TargetDiagnostic explains why a semantic target was not uniquely selected.
type TargetDiagnostic struct {
	Code        string             `json:"code"`
	Suggestions []TargetSuggestion `json:"suggestions"`
	Instruction string             `json:"instruction,omitempty"`
}
