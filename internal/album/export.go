package album

import (
	"archive/zip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"

	"github.com/jackc/pgx/v5"
)

// exported is metadata.json of an export.
type exported struct {
	Exported string           `json:"exported_at"`
	Albums   []exportedAlbum  `json:"albums"`
	Moments  []exportedMoment `json:"moments"`
	Notes    []Note           `json:"notes"`
}

type exportedAlbum struct {
	ID          string   `json:"id"`
	Title       string   `json:"title"`
	Description string   `json:"description,omitempty"`
	Moments     []string `json:"moment_ids"`
	Notes       []string `json:"note_ids"`
}

type exportedMoment struct {
	ID          string         `json:"id"`
	Title       string         `json:"title"`
	Date        string         `json:"date,omitempty"`
	Approximate bool           `json:"approximate,omitempty"`
	Place       string         `json:"place,omitempty"`
	People      []string       `json:"people"`
	Tags        []string       `json:"tags"`
	Note        string         `json:"note,omitempty"`
	Visibility  string         `json:"visibility"`
	Files       []exportedFile `json:"files"`

	ids []string
}

type exportedFile struct {
	Path     string `json:"path"`
	Filename string `json:"filename"`
	Size     int64  `json:"size"`
}

// Export writes a zip with the originals the caller may see and their metadata:
// one album, or with an empty albumID everything. start is called once, when the
// list is made, and gives where to write.
//
// Every file is authorized and read in its own short transaction right before
// it is written, and everything is read once more before the metadata. A right
// taken away or a record removed meanwhile ends the export with an error and an
// archive without its directory, which cannot pass for a complete one. No
// transaction is held while a slow client reads, so one window remains: what is
// being written at that moment (one file, at the end the metadata) was
// authorized just before and still goes out whole.
func Export(ctx context.Context, r *ops.Runner, id *domain.Identity, albumID string, start func() io.Writer) error {
	if id == nil || id.Principal.SharedDevice() {
		return domain.ErrForbidden.WithMessage(i18n.T("Originály se na sdílených zařízeních nestahují."))
	}
	var out exported
	collect := func() error {
		return r.Within(ctx, id, "moment_get", "album.export", ops.Change, func(c *ops.Call) (err error) {
			out, err = snapshot(ctx, c, albumID)
			return err
		})
	}
	if err := collect(); err != nil {
		return err
	}
	z := zip.NewWriter(start())
	for i := range out.Moments {
		m := &out.Moments[i]
		for n, fileID := range m.ids {
			var f core.File
			var data []byte
			err := r.Within(ctx, id, "moment_get", "album.export", ops.Change, func(c *ops.Call) (err error) {
				f, data, err = core.OpenFile(ctx, c, fileID, false)
				return err
			})
			if err != nil && domain.AsError(err).Code == domain.ErrNotFound.Code {
				return errChanged
			}
			if err != nil {
				return err
			}
			path := fmt.Sprintf("photos/%s/%03d-%s", m.ID, n+1, f.Filename)
			w, err := z.CreateHeader(&zip.FileHeader{Name: path, Method: zip.Store, Modified: f.CreatedAt})
			if err != nil {
				return err
			}
			if _, err := w.Write(data); err != nil {
				return err
			}
			m.Files = append(m.Files, exportedFile{path, f.Filename, f.Size})
			// Nothing authorized now waits in the buffer until a later file.
			if err := z.Flush(); err != nil {
				return err
			}
		}
	}
	// The last check; the metadata are made only from what it read.
	first := out
	if err := collect(); err != nil {
		if domain.AsError(err).Code == domain.ErrNotFound.Code {
			return errChanged
		}
		return err
	}
	if out.lacks(first) {
		return errChanged
	}
	out.keepOnly(first)
	w, err := z.Create("metadata.json")
	if err != nil {
		return err
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(out); err != nil {
		return err
	}
	return z.Close()
}

var errChanged = domain.ErrStateConflict.WithMessage(i18n.T("Během exportu se změnilo, co smíte vidět. Stáhněte ho znovu."))

// ids names everything a snapshot holds, memberships and files included.
func (e exported) ids() map[string]bool {
	out := map[string]bool{}
	for _, a := range e.Albums {
		out[a.ID] = true
		for _, id := range a.Moments {
			out[a.ID+"/"+id] = true
		}
		for _, id := range a.Notes {
			out[a.ID+"/"+id] = true
		}
	}
	for _, n := range e.Notes {
		out[n.ID] = true
	}
	for _, m := range e.Moments {
		out[m.ID] = true
		for _, id := range m.ids {
			out[m.ID+"/"+id] = true
		}
	}
	return out
}

// lacks says that something of an earlier snapshot is not there any more.
func (e exported) lacks(first exported) bool {
	have := e.ids()
	for id := range first.ids() {
		if !have[id] {
			return true
		}
	}
	return false
}

// snapshot is what the caller may take with them at this moment.
func snapshot(ctx context.Context, c *ops.Call, albumID string) (exported, error) {
	out := exported{Exported: c.Now.Format("2006-01-02T15:04:05Z07:00"), Albums: []exportedAlbum{}, Moments: []exportedMoment{}, Notes: []Note{}}
	var list []Album
	var all []Moment
	var err error
	switch {
	case albumID != "":
		if !c.May(ctx, "album_get") {
			return out, domain.ErrForbidden
		}
		a, err := GetAlbum(ctx, c, albumID)
		if err != nil {
			return out, err
		}
		list, all = []Album{a}, a.Moments
		c.Touch(KindAlbum, a.ID, a.SpaceID)
	default:
		if c.May(ctx, "album_get") {
			if list, err = albums(ctx, c, `true`, pgx.NamedArgs{}, true); err != nil {
				return out, err
			}
		}
		if all, err = moments(ctx, c, `true`, newestFirst, nil); err != nil {
			return out, err
		}
	}
	noted := map[string]bool{}
	for _, a := range list {
		x := exportedAlbum{ID: a.ID, Title: a.Title, Description: a.Description, Moments: []string{}, Notes: []string{}}
		for _, m := range a.Moments {
			x.Moments = append(x.Moments, m.ID)
		}
		for _, n := range a.Notes {
			x.Notes = append(x.Notes, n.ID)
			if !noted[n.ID] {
				noted[n.ID] = true
				out.Notes = append(out.Notes, n)
			}
		}
		out.Albums = append(out.Albums, x)
	}
	for _, m := range all {
		x := exportedMoment{ID: m.ID, Title: m.Title, Date: m.Date, Approximate: m.Approximate, Place: m.Place, People: m.People,
			Tags: m.Tags, Note: m.Note, Visibility: m.Visibility, Files: []exportedFile{}}
		files, err := core.Files(ctx, c, m.ID)
		if err != nil {
			return out, err
		}
		for _, f := range files {
			x.ids = append(x.ids, f.ID)
		}
		out.Moments = append(out.Moments, x)
	}
	return out, nil
}

// keepOnly narrows a later snapshot to what the archive was made from, and
// takes over the files that were written.
func (e *exported) keepOnly(first exported) {
	written := map[string][]exportedFile{}
	for _, m := range first.Moments {
		written[m.ID] = m.Files
	}
	had := map[string]bool{}
	for _, a := range first.Albums {
		had[a.ID] = true
	}
	for _, n := range first.Notes {
		had[n.ID] = true
	}
	unknown := func(id string) bool { return !had[id] && written[id] == nil }
	e.Albums = slices.DeleteFunc(e.Albums, func(a exportedAlbum) bool { return !had[a.ID] })
	e.Notes = slices.DeleteFunc(e.Notes, func(n Note) bool { return !had[n.ID] })
	e.Moments = slices.DeleteFunc(e.Moments, func(m exportedMoment) bool { return written[m.ID] == nil })
	for i := range e.Moments {
		e.Moments[i].Files = written[e.Moments[i].ID]
	}
	for i := range e.Albums {
		e.Albums[i].Moments = slices.DeleteFunc(e.Albums[i].Moments, unknown)
		e.Albums[i].Notes = slices.DeleteFunc(e.Albums[i].Notes, unknown)
	}
}
