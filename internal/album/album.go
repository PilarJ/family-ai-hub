// Package album keeps the family memories: moments with photographs on a time
// line, gathered into albums. An album only points at things; who sees each of
// them is decided by the thing itself.
package album

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/memory"
	"familyhub/internal/ops"
	"familyhub/internal/recur"

	"github.com/jackc/pgx/v5"
)

// Kinds of the records.
const (
	KindMoment = "moment"
	KindAlbum  = "album"
)

func init() {
	core.Register(
		core.Kind{Name: KindMoment, Module: domain.ModAlbum, Label: i18n.T("Vzpomínka"), Table: "moments", URL: "/album/moments/", Tool: "moment_get"},
		core.Kind{Name: KindAlbum, Module: domain.ModAlbum, Label: "Album", Table: "albums", URL: "/album/albums/", Tool: "album_get"},
	)
}

// When is a day that may be known only roughly.
type When struct {
	Year, Month, Day int
	Approximate      bool
}

var months = [...]string{i18n.T("leden"), i18n.T("únor"), i18n.T("březen"), i18n.T("duben"), i18n.T("květen"), i18n.T("červen"), i18n.T("červenec"), i18n.T("srpen"), i18n.T("září"), i18n.T("říjen"), i18n.T("listopad"), i18n.T("prosinec")}

// String is the stored and exchanged form: 1998, 1998-07 or 1998-07-14.
func (w When) String() string {
	switch {
	case w.Year == 0:
		return ""
	case w.Month == 0:
		return fmt.Sprintf("%04d", w.Year)
	case w.Day == 0:
		return fmt.Sprintf("%04d-%02d", w.Year, w.Month)
	}
	return fmt.Sprintf("%04d-%02d-%02d", w.Year, w.Month, w.Day)
}

// Words is the date as people say it.
func (w When) Words() string {
	var s string
	switch {
	case w.Year == 0:
		return i18n.T("bez data")
	case w.Month == 0:
		s = strconv.Itoa(w.Year)
	case w.Day == 0:
		s = months[w.Month-1] + " " + strconv.Itoa(w.Year)
	default:
		s = time.Date(w.Year, time.Month(w.Month), w.Day, 0, 0, 0, 0, time.UTC).Format(i18n.T("2. 1. 2006"))
	}
	if w.Approximate {
		s = i18n.T("asi ") + s
	}
	return s
}

// ParseWhen reads "1998", "1998-07", "1998-07-14", each optionally after "asi".
func ParseWhen(s string) (When, error) {
	bad := domain.ErrInvalid.WithMessage(i18n.T("Datum napište jako RRRR, RRRR-MM nebo RRRR-MM-DD, případně s „asi“ na začátku."))
	var w When
	s = strings.ToLower(strings.TrimSpace(s))
	for _, prefix := range []string{"asi ", "about ", "circa "} {
		if rest, ok := strings.CutPrefix(s, prefix); ok {
			s, w.Approximate = strings.TrimSpace(rest), true
			break
		}
	}
	if s == "" {
		if w.Approximate {
			return w, bad
		}
		return w, nil
	}
	parts := strings.Split(s, "-")
	if len(parts) > 3 || len(parts[0]) != 4 {
		return w, bad
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n <= 0 || i > 0 && len(p) != 2 {
			return w, bad
		}
		*[]*int{&w.Year, &w.Month, &w.Day}[i] = n
	}
	if w.Year < 1800 || w.Year > 2200 || w.Month > 12 {
		return w, bad
	}
	if w.Day > 0 {
		if _, err := recur.ParseDate(w.String()); err != nil {
			return w, bad
		}
	}
	return w, nil
}

// anniversary is the day of a year on which a moment is remembered.
func anniversary(w When, leapDay string, year int) (recur.Date, bool) {
	if w.Day == 0 || year <= w.Year {
		return recur.Date{}, false
	}
	d, err := recur.ParseDate(fmt.Sprintf("%04d-%02d-%02d", year, w.Month, w.Day))
	if err == nil {
		return d, true
	}
	// Only 29 February does not exist every year.
	sub := "-02-28"
	if leapDay == "mar1" {
		sub = "-03-01"
	}
	d, err = recur.ParseDate(fmt.Sprintf("%04d", year) + sub)
	return d, err == nil
}

// Moment is one memory as it is returned.
type Moment struct {
	core.Object
	Note        string      `json:"note,omitempty"`
	Place       string      `json:"place,omitempty"`
	People      []string    `json:"people"`
	Tags        []string    `json:"tags"`
	Date        string      `json:"date,omitempty"` // 1998, 1998-07 or 1998-07-14
	DateText    string      `json:"date_text"`
	Approximate bool        `json:"approximate,omitempty"`
	LeapDay     string      `json:"leap_day,omitempty"` // only for 29 February
	Reminding   bool        `json:"reminding"`          // the caller is told on the anniversary
	Photos      int         `json:"photos"`
	Cover       string      `json:"cover_file_id,omitempty"` // a file that has a preview
	Files       []core.File `json:"files,omitempty"`

	when When
	leap string
}

const momentColumns = core.Columns + `, m.note, m.place, m.people, m.tags, m.year, m.month, m.day, m.approximate, m.leap_day,
	EXISTS(SELECT 1 FROM album_reminders r WHERE r.moment_id=o.id AND r.principal_id=@viewer),
	(SELECT count(*) FROM files f WHERE f.object_id=o.id),
	coalesce((SELECT f.id::text FROM files f WHERE f.object_id=o.id AND f.preview IS NOT NULL ORDER BY f.created_at, f.id LIMIT 1),'')`

const momentFrom = core.From + ` JOIN moments m ON m.object_id=o.id `

const newestFirst = ` ORDER BY m.year DESC, m.month DESC, m.day DESC, o.created_at DESC, o.id`

func scanMoment(c *ops.Call, r pgx.CollectableRow) (m Moment, err error) {
	if err = r.Scan(append(m.Dest(), &m.Note, &m.Place, &m.People, &m.Tags, &m.when.Year, &m.when.Month, &m.when.Day, &m.when.Approximate,
		&m.leap, &m.Reminding, &m.Photos, &m.Cover)...); err != nil {
		return m, err
	}
	m.Object.Done(c.ID)
	m.Date, m.DateText, m.Approximate = m.when.String(), m.when.Words(), m.when.Approximate
	if m.when.Month == 2 && m.when.Day == 29 {
		m.LeapDay = m.leap
	}
	return m, nil
}

func viewer(c *ops.Call) string {
	if c.ID == nil {
		return "00000000-0000-0000-0000-000000000000"
	}
	return c.ID.Principal.ID
}

// moments is the only reader for a caller: visibility is in it.
func moments(ctx context.Context, c *ops.Call, where, tail string, args pgx.NamedArgs) ([]Moment, error) {
	if args == nil {
		args = pgx.NamedArgs{}
	}
	args["viewer"] = viewer(c)
	rows, err := c.Tx.Query(ctx, `SELECT `+momentColumns+momentFrom+` WHERE `+core.Visible("o")+` AND (`+where+`)`+tail, core.Args(c, args))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Moment, error) { return scanMoment(c, r) })
}

// Get reads a moment the caller can see, with its photographs.
func Get(ctx context.Context, c *ops.Call, id string) (Moment, error) {
	if !core.ValidID(id) {
		return Moment{}, domain.ErrNotFound
	}
	list, err := moments(ctx, c, `o.id=@id`, ``, pgx.NamedArgs{"id": id})
	if err != nil {
		return Moment{}, err
	}
	if len(list) == 0 {
		return Moment{}, domain.ErrNotFound
	}
	m := list[0]
	// A shared device gets no file names and no originals.
	if !c.ID.Principal.SharedDevice() {
		m.Files, err = core.Files(ctx, c, id)
	}
	return m, err
}

// Text is the sentence for a person.
func (m Moment) Text() string {
	out := fmt.Sprintf(i18n.T("Vzpomínka „%s“, %s"), m.Title, m.DateText)
	if m.Place != "" {
		out += ", " + m.Place
	}
	if m.Photos > 0 {
		out += fmt.Sprintf(i18n.T(", fotek: %d"), m.Photos)
	}
	return out + i18n.T(". Vidí: ") + m.Visibility + "."
}

// Note is a family note an album points at.
type Note struct {
	ID    string `json:"id"`
	Space string `json:"space"`
	Text  string `json:"text"`
}

// Album is an album as the caller sees it: only what they could see anyway.
type Album struct {
	core.Object
	Description string   `json:"description,omitempty"`
	Count       int      `json:"count"` // of the items the caller sees
	Cover       string   `json:"cover_file_id,omitempty"`
	Moments     []Moment `json:"moments,omitempty"`
	Notes       []Note   `json:"notes,omitempty"`
}

// Text is the sentence for a person.
func (a Album) Text() string {
	out := fmt.Sprintf(i18n.T("Album „%s“, položek: %d. Vidí: %s."), a.Title, a.Count, a.Visibility)
	for _, m := range a.Moments {
		out += fmt.Sprintf("\n%s: %s", m.DateText, m.Title)
	}
	return out
}

// sharedDevices and callers without the memory tool get no family notes.
func mayReadNotes(c *ops.Call) bool {
	return !c.ID.Principal.SharedDevice() && c.ID.CanUseTool(domain.ToolMemorySearch)
}

// albums reads albums the caller can see and fills what of them they see.
func albums(ctx context.Context, c *ops.Call, where string, args pgx.NamedArgs, full bool) ([]Album, error) {
	rows, err := c.Tx.Query(ctx, `SELECT `+core.Columns+`, a.description`+core.From+` JOIN albums a ON a.object_id=o.id
		WHERE `+core.Visible("o")+` AND (`+where+`) ORDER BY o.updated_at DESC, o.id LIMIT 200`, core.Args(c, args))
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (a Album, err error) {
		err = r.Scan(append(a.Dest(), &a.Description)...)
		a.Object.Done(c.ID)
		return a, err
	})
	if err != nil {
		return nil, err
	}
	for i := range out {
		if err := out[i].fill(ctx, c, full); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (a *Album) fill(ctx context.Context, c *ops.Call, full bool) error {
	// Seeing an album is not yet the right to read memories.
	var list []Moment
	if c.May(ctx, "moment_get") {
		var err error
		list, err = moments(ctx, c, `EXISTS(SELECT 1 FROM album_items ai WHERE ai.album_id=@album AND ai.moment_id=o.id)`,
			newestFirst, pgx.NamedArgs{"album": a.ID})
		if err != nil {
			return err
		}
	}
	var notes []domain.Memory
	if mayReadNotes(c) {
		rows, err := c.Tx.Query(ctx, `SELECT memory_id::text FROM album_items WHERE album_id=$1 AND memory_id IS NOT NULL`, a.ID)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		if notes, err = memory.Linked(ctx, c.Tx, c.ID, ids); err != nil {
			return err
		}
	}
	a.Count = len(list) + len(notes)
	// The cover is the oldest photograph the caller sees.
	for _, m := range slices.Backward(list) {
		if m.Cover != "" {
			a.Cover = m.Cover
			break
		}
	}
	if full {
		a.Moments = list
		for _, n := range notes {
			a.Notes = append(a.Notes, Note{ID: n.ID, Space: n.Space, Text: n.Text})
		}
	}
	return nil
}

// GetAlbum reads an album with its visible items.
func GetAlbum(ctx context.Context, c *ops.Call, id string) (Album, error) {
	if !core.ValidID(id) {
		return Album{}, domain.ErrNotFound
	}
	list, err := albums(ctx, c, `o.id=@id`, pgx.NamedArgs{"id": id}, true)
	if err != nil {
		return Album{}, err
	}
	if len(list) == 0 {
		return Album{}, domain.ErrNotFound
	}
	return list[0], nil
}
