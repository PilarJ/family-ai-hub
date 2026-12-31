package domain

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"

	"familyhub/internal/i18n"
)

// Search while typing: memories and tasks together. See package search.
const (
	DefaultQuickLimit = 8
	MaxQuickLimit     = 20
	MaxQuickRunes     = 200

	HitMemory = "memory"
	HitTask   = "task"
)

type SearchQuery struct {
	Text  string // a partly typed query; empty finds nothing
	Limit int    // 0 = DefaultQuickLimit, at most MaxQuickLimit
	Space string // slug; empty = every space the caller may read
}

// Check validates the text and bounds the limit.
func (q SearchQuery) Check() (SearchQuery, error) {
	if !utf8.ValidString(q.Text) || strings.ContainsRune(q.Text, 0) || utf8.RuneCountInString(q.Text) > MaxQuickRunes {
		return q, ErrInvalid.WithMessage(i18n.T("Neplatný nebo příliš dlouhý dotaz."))
	}
	if q.Limit <= 0 {
		q.Limit = DefaultQuickLimit
	}
	q.Limit = min(q.Limit, MaxQuickLimit)
	return q, nil
}

// SearchHit is one memory or task. There is deliberately no total count.
type SearchHit struct {
	Kind  string    `json:"kind"` // HitMemory | HitTask
	ID    string    `json:"id"`
	Space string    `json:"space"`           // slug
	Text  string    `json:"text"`            // the beginning of the note or of the instruction, on one line
	State string    `json:"state,omitempty"` // task state; "proposed" for a note awaiting a parent
	At    time.Time `json:"at"`              // note: last change; task: creation
	Score int       `json:"-"`               // comparable between kinds, higher is better
}

// SearchSource is one kind of searchable record. It returns at most q.Limit
// hits the caller may read, best first, and nothing for a caller without the
// tool to read that kind.
type SearchSource interface {
	Matches(ctx context.Context, id *Identity, q SearchQuery) ([]SearchHit, error)
}

const snippetRunes = 200

// Snippet puts the beginning of text on one line.
func Snippet(text string) string {
	// Cut first: a note may be long and only its start is shown.
	if r := []rune(text); len(r) > 2*snippetRunes {
		text = string(r[:2*snippetRunes])
	}
	s := strings.Join(strings.Fields(text), " ")
	if r := []rune(s); len(r) > snippetRunes {
		return string(r[:snippetRunes]) + "…"
	}
	return s
}
