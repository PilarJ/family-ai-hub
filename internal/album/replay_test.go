package album_test

import (
	"context"
	"errors"
	"testing"

	"familyhub/internal/album"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/memory"
	"familyhub/internal/ops"
)

// The answer kept for a repeated request also shows what others put into the
// album, so it lives only as long as all of that may be read.
func TestReplayAfterAMomentWasHidden(t *testing.T) {
	w := famtest.New(t, catalog)
	m := famtest.Do[album.Moment](w, "adam", "moment_create", args{"title": "Chata", "space": "family"})
	a := famtest.Do[album.Album](w, "adam", "album_create", args{"title": "Léto", "space": "family"})
	famtest.Do[any](w, "adam", "album_add", args{"id": a.ID, "moment_id": m.ID})
	in := args{"id": a.ID, "description": "Co bylo v létě", "request_id": "a-1"}
	famtest.Do[any](w, "bara", "album_update", in)
	famtest.Do[any](w, "bara", "album_update", in)
	famtest.Do[any](w, "adam", "moment_update", args{"id": m.ID, "space": "private"})
	w.Refused("bara", "album_update", in, domain.ErrNotFound)
}

// Nor is a note repeated to who may no longer search the memory.
func TestReplayWithoutTheMemoryTool(t *testing.T) {
	w := famtest.New(t, catalog)
	note, err := memory.New(w.Pool).Save(ctx, w.IDs["adam"], domain.MemoryInput{Text: "Poznámka k výletu", Space: "family"})
	w.Must(err)
	a := famtest.Do[album.Album](w, "adam", "album_create", args{"title": "Léto", "space": "family"})
	famtest.Do[any](w, "adam", "album_add", args{"id": a.ID, "memory_id": note.ID})
	in := args{"id": a.ID, "description": "Co bylo v létě", "request_id": "a-1"}
	famtest.Do[any](w, "bara", "album_update", in)
	famtest.Do[any](w, "bara", "album_update", in)
	_, err = w.Pool.Exec(ctx, `UPDATE principals SET allowed_tools=$2 WHERE id=$1`, w.IDs["bara"].Principal.ID, []string{"album_update", "album_get"})
	w.Must(err)
	w.Refused("bara", "album_update", in, domain.ErrNotFound)
}

// A reminder that waits for a phone survives the daily planning of the next
// year, but not a change of the day it is about.
func TestLateAnniversaryReachesThePhone(t *testing.T) {
	for _, moved := range []bool{false, true} {
		w := famtest.New(t, catalog)
		p := &phone{}
		w.Runner.Env.Push = p
		_, err := w.Pool.Exec(ctx, `INSERT INTO notify_devices(principal_id,service,name,created_at,verified_at,instance) VALUES($1,'mobile_app_x','x',now(),now(),'')`,
			w.IDs["adam"].Principal.ID)
		w.Must(err)
		_, err = w.Pool.Exec(ctx, `INSERT INTO settings(key,value) VALUES('notify_late_minutes','4320')`)
		w.Must(err)
		m := famtest.Do[album.Moment](w, "adam", "moment_create", args{"title": "Chata", "space": "family", "date": "2020-12-31", "remind": true})
		p.down = true
		w.SetClock("2026-12-31 09:00")
		tick(w)
		if moved {
			famtest.Do[any](w, "adam", "moment_update", args{"id": m.ID, "date": "2020-12-30"})
		}
		p.down = false
		w.SetClock("2027-01-01 12:00")
		tick(w)
		if n := len(p.sent); (n == 1) == moved || n > 1 {
			t.Errorf("moved %v: %d messages", moved, n)
		}
	}
}

type phone struct {
	down bool
	sent []ops.PushMessage
}

func (*phone) PushServices(context.Context) (ops.Phones, error) { return ops.Phones{}, nil }
func (p *phone) Push(_ context.Context, m ops.PushMessage) error {
	if p.down {
		return errors.New("down")
	}
	p.sent = append(p.sent, m)
	return nil
}

// Nor is a note repeated after it expired.
func TestReplayAfterANoteExpired(t *testing.T) {
	w := famtest.New(t, catalog)
	note, err := memory.New(w.Pool).Save(ctx, w.IDs["adam"], domain.MemoryInput{Text: "Poznámka k výletu", Space: "family"})
	w.Must(err)
	a := famtest.Do[album.Album](w, "adam", "album_create", args{"title": "Léto", "space": "family"})
	famtest.Do[any](w, "adam", "album_add", args{"id": a.ID, "memory_id": note.ID})
	in := args{"id": a.ID, "description": "Co bylo v létě", "request_id": "a-1"}
	famtest.Do[any](w, "bara", "album_update", in)
	famtest.Do[any](w, "bara", "album_update", in)
	_, err = w.Pool.Exec(ctx, `UPDATE memories SET valid_until=now()-interval '1 minute' WHERE id=$1`, note.ID)
	w.Must(err)
	w.Refused("bara", "album_update", in, domain.ErrNotFound)
}
