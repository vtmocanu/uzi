package issuetracker

import "time"

// The wire types of the Asana REST API (PRD #4765). Every id read from a response is a
// string the driver checks (ValidIDFor) before it reaches a path or a stored column.

// asRef is a compact reference to another object: its gid and, when asked for, its name.
type asRef struct {
	GID  string `json:"gid"`
	Name string `json:"name"`
}

// asanaUser is users/me.
type asanaUser struct {
	GID        string  `json:"gid"`
	Name       string  `json:"name"`
	Email      string  `json:"email"`
	Workspaces []asRef `json:"workspaces"`
}

type asMembership struct {
	Project *asRef `json:"project"`
	Section *asRef `json:"section"`
}

type asTask struct {
	GID             string         `json:"gid"`
	ResourceSubtype string         `json:"resource_subtype"`
	Name            string         `json:"name"`
	Notes           string         `json:"notes"`
	Completed       *bool          `json:"completed"`
	ModifiedAt      string         `json:"modified_at"`
	PermalinkURL    string         `json:"permalink_url"`
	CreatedBy       *asRef         `json:"created_by"`
	Workspace       *asRef         `json:"workspace"`
	Memberships     []asMembership `json:"memberships"`
	Tags            []asRef        `json:"tags"`
}

func (t asTask) isCompleted() bool {
	return t.Completed != nil && *t.Completed
}

type asStory struct {
	GID             string `json:"gid"`
	ResourceSubtype string `json:"resource_subtype"`
	CreatedAt       string `json:"created_at"`
	CreatedBy       *asRef `json:"created_by"`
	Text            string `json:"text"`
}

type asTag struct {
	asRef
	Workspace *asRef `json:"workspace"`
}

type asProject struct {
	GID       string `json:"gid"`
	Name      string `json:"name"`
	Archived  bool   `json:"archived"`
	Workspace *asRef `json:"workspace"`
}

// asData is the envelope of a single-object response.
type asData[T any] struct {
	Data T `json:"data"`
}

// parseAsanaTime reads an Asana timestamp; an unreadable one is the zero time.
func parseAsanaTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}
