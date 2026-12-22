package webhook

// Repository is embedded in push payloads.
type Repository struct {
	FullName string `json:"full_name"` // "nogo/budget-app"
	CloneURL string `json:"clone_url"`
	SSHURL   string `json:"ssh_url"`
}

// Pusher is the user who pushed the commits.
type Pusher struct {
	Name string `json:"name"`
}

// PushPayload represents a GitHub push event.
type PushPayload struct {
	Ref        string     `json:"ref"` // "refs/heads/main"
	Before     string     `json:"before"`
	After      string     `json:"after"`   // commit SHA; all zeros on branch deletion
	Deleted    bool       `json:"deleted"` // true when a branch is deleted
	Repository Repository `json:"repository"`
	Pusher     Pusher     `json:"pusher"`
}
