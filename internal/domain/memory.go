package domain

import (
	"encoding/json"
	"time"
)

const (
	MaxMemoryRunes     = 8000
	MaxAttachmentBytes = 5 << 20
	MaxSearchLimit     = 50
	DefaultSearchLimit = 20
)

type Memory struct {
	ID           string     `json:"id"`
	SpaceID      string     `json:"space_id"`
	Space        string     `json:"space"` // slug
	AuthorID     string     `json:"author_id"`
	AuthorName   string     `json:"author"`
	Text         string     `json:"text"`
	Source       string     `json:"source"`
	Status       string     `json:"status"` // active | proposed
	Version      int        `json:"version"`
	ValidUntil   *time.Time `json:"valid_until,omitempty"`
	VoiceAllowed bool       `json:"voice_allowed"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
	// Recipients are display names of everyone who can read the record now.
	// Filled by Save, Update, Share and Get.
	Recipients []string `json:"recipients,omitempty"`
}

type MemoryQuery struct {
	Text   string
	Space  string // empty = every readable space
	Limit  int
	Cursor string
}

type MemoryPage struct {
	Items      []Memory `json:"items"`
	NextCursor string   `json:"next_cursor,omitempty"`
}

type MemoryInput struct {
	Space        string     `json:"space"` // empty = private
	Text         string     `json:"text"`
	Source       string     `json:"source,omitempty"`
	ValidUntil   *time.Time `json:"valid_until,omitempty"`
	VoiceAllowed bool       `json:"voice_allowed,omitempty"` // family only, parents only
}

type MemoryPatch struct {
	Version      int        `json:"version"` // must equal the current version, else ErrVersionConflict
	Text         *string    `json:"text,omitempty"`
	ValidUntil   *time.Time `json:"valid_until,omitempty"`
	ClearValid   bool       `json:"clear_valid_until,omitempty"`
	VoiceAllowed *bool      `json:"voice_allowed,omitempty"`
}

// ShareInput publishes an edited excerpt as a NEW record in another space.
// The source record never changes its space.
type ShareInput struct {
	TargetSpace  string
	Text         string
	VoiceAllowed bool
	Confirmed    bool // the user has seen the recipients
}

type Attachment struct {
	ID          string    `json:"id"`
	MemoryID    string    `json:"memory_id"`
	Filename    string    `json:"filename"`
	ContentType string    `json:"content_type"`
	Size        int64     `json:"size"`
	SHA256      string    `json:"sha256"`
	CreatedAt   time.Time `json:"created_at"`
}

type HomeState struct {
	Alias      string    `json:"alias"`
	Label      string    `json:"label"`
	Value      string    `json:"value"`
	Unit       string    `json:"unit,omitempty"`
	MeasuredAt time.Time `json:"measured_at"`
	FetchedAt  time.Time `json:"fetched_at"`
	Stale      bool      `json:"stale"` // last known value, not refreshed in time
	Demo       bool      `json:"demo"`
	// Series is the attribute the owner mapped (forecast, prices), for the
	// Hub's own calculations only. A stored last value carries it too.
	Series json.RawMessage `json:"-"`
}
