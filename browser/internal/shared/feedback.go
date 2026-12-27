package shared

// ActionFeedback describes observed changes, never a business postcondition.
type ActionFeedback struct {
	CanRestoreView bool             `json:"can_restore_view,omitempty"`
	ConsoleErrors  uint32           `json:"console_errors,omitempty"`
	NetworkErrors  uint32           `json:"network_errors,omitempty"`
	Status         string           `json:"status"`
	URLChanged     bool             `json:"url_changed,omitempty"`
	Added          []FeedbackTarget `json:"added,omitempty"`
	Removed        []FeedbackTarget `json:"removed,omitempty"`
	Truncated      bool             `json:"truncated,omitempty"`
}

type FeedbackTarget struct {
	Role string `json:"role,omitempty"`
	Name string `json:"name,omitempty"`
	Ref  string `json:"ref,omitempty"`
}
