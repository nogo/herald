package webhook

// Repository is embedded in push payloads.
type Repository struct {
	FullName string `json:"full_name"` // "nogo/budget-app"
}

// PushPayload represents a GitHub push event.
type PushPayload struct {
	Ref        string     `json:"ref"`     // "refs/heads/main"
	After      string     `json:"after"`   // commit SHA; all zeros on branch deletion
	Deleted    bool       `json:"deleted"` // true when a branch is deleted
	Repository Repository `json:"repository"`
}
