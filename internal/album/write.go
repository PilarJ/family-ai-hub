package album

import (
	"context"
	"slices"
	"strings"
	"unicode/utf8"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/memory"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
)

// CreateIn are the parameters of a new moment.
type CreateIn struct {
	Title   string   `json:"title" desc:"Popisek: co se stalo, krátce." max:"300"`
	Date    string   `json:"date,omitempty" desc:"Kdy: RRRR-MM-DD, jen RRRR-MM nebo jen RRRR, když se přesný den neví; „asi 1998“ znamená přibližně." max:"20"`
	Place   string   `json:"place,omitempty" desc:"Místo." max:"200"`
	People  []string `json:"people,omitempty" desc:"Kdo tam byl, jména." max:"50"`
	Tags    []string `json:"tags,omitempty" desc:"Štítky." max:"20"`
	Note    string   `json:"note,omitempty" desc:"Delší vyprávění." max:"10000"`
	Space   string   `json:"space,omitempty" desc:"Kdo to uvidí: slug z whoami. Bez něj je soukromá."`
	Remind  bool     `json:"remind,omitempty" desc:"Upozorni mě na výročí (potřebuje přesný den)."`
	LeapDay string   `json:"leap_day,omitempty" desc:"U 29. února: kdy připomínat v nepřestupném roce." enum:"feb28,mar1"`
	Quiet   bool     `json:"quiet,omitempty" desc:"Nikdy neukazovat na panelu ani hlasem."`
}

// UpdateIn changes a moment; what is left out stays.
type UpdateIn struct {
	ID      string    `json:"id" desc:"ID vzpomínky."`
	Version int       `json:"version,omitempty" desc:"Verze, kterou jsi viděl."`
	Title   *string   `json:"title,omitempty" desc:"Nový popisek." max:"300"`
	Date    *string   `json:"date,omitempty" desc:"Nové datum, prázdné = neznámé." max:"20"`
	Place   *string   `json:"place,omitempty" desc:"Místo." max:"200"`
	People  *[]string `json:"people,omitempty" desc:"Celý nový seznam lidí." max:"50"`
	Tags    *[]string `json:"tags,omitempty" desc:"Celý nový seznam štítků." max:"20"`
	Note    *string   `json:"note,omitempty" desc:"Vyprávění." max:"10000"`
	LeapDay *string   `json:"leap_day,omitempty" desc:"Náhradní den za 29. únor." enum:"feb28,mar1"`
	Quiet   *bool     `json:"quiet,omitempty" desc:"Nikdy neukazovat na panelu ani hlasem."`
	Space   *string   `json:"space,omitempty" desc:"Sdílet jinam nebo sdílení zrušit (slug z whoami, private = jen já). Smí jen autor."`
	Remind  *bool     `json:"remind,omitempty" desc:"Upozorňovat mě na výročí. Stačí záznam vidět."`
}

// names cleans a list of people or tags.
func names(in []string) ([]string, error) {
	out := []string{}
	for _, s := range in {
		s = strings.Join(strings.Fields(s), " ")
		if utf8.RuneCountInString(s) > 100 {
			return nil, domain.ErrInvalid.WithMessage(i18n.T("Jméno nebo štítek může mít nejvýš 100 znaků."))
		}
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out, nil
}

func body(note, place string, people, tags []string) string {
	return strings.Join(append(append([]string{note, place}, people...), tags...), "\n")
}

// Create records a moment.
func Create(ctx context.Context, c *ops.Call, in CreateIn) (Moment, error) {
	when, err := ParseWhen(in.Date)
	if err != nil {
		return Moment{}, err
	}
	people, err := names(in.People)
	if err != nil {
		return Moment{}, err
	}
	tags, err := names(in.Tags)
	if err != nil {
		return Moment{}, err
	}
	leap := in.LeapDay
	if leap == "" {
		leap = "feb28"
	}
	if in.Remind && when.Day == 0 {
		return Moment{}, errNoDay
	}
	note, place := strings.TrimSpace(in.Note), strings.TrimSpace(in.Place)
	o, err := core.Insert(ctx, c, core.New{Kind: KindMoment, Space: in.Space, Title: in.Title, Body: body(note, place, people, tags), Quiet: in.Quiet})
	if err != nil {
		return Moment{}, err
	}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO moments(object_id,note,place,people,tags,year,month,day,approximate,leap_day)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, o.ID, note, place, people, tags, when.Year, when.Month, when.Day, when.Approximate, leap); err != nil {
		return Moment{}, err
	}
	if in.Remind {
		if err := setReminder(ctx, c, o.ID, true); err != nil {
			return Moment{}, err
		}
	}
	return planned(ctx, c, o.ID)
}

var errNoDay = domain.ErrInvalid.WithMessage(i18n.T("Na výročí lze upozornit jen u vzpomínky s přesným dnem."))

func setReminder(ctx context.Context, c *ops.Call, id string, on bool) error {
	sql := `DELETE FROM album_reminders WHERE moment_id=$1 AND principal_id=$2`
	if on {
		if c.ID.Principal.SharedDevice() {
			return domain.ErrForbidden
		}
		sql = `INSERT INTO album_reminders(moment_id,principal_id) VALUES($1,$2) ON CONFLICT DO NOTHING`
	}
	_, err := c.Tx.Exec(ctx, sql, id, c.ID.Principal.ID)
	return err
}

func planned(ctx context.Context, c *ops.Call, id string) (Moment, error) {
	m, err := Get(ctx, c, id)
	if err != nil {
		return m, err
	}
	return m, plan(ctx, c, m.ID, m.when, m.leap)
}

// move shares a record with another space or takes the sharing back. Only its
// author may, and only between spaces they may write to.
func move(ctx context.Context, c *ops.Call, o *core.Object, space string) error {
	if space == "private" {
		space = ""
	}
	a, err := core.SpaceFor(c, space)
	if err != nil {
		return err
	}
	if a.Space.ID == o.SpaceID {
		return nil
	}
	if o.AuthorID != c.ID.Principal.ID {
		return domain.ErrForbidden.WithMessage(i18n.T("Sdílení může měnit jen ten, kdo záznam vytvořil."))
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE objects SET space_id=$2 WHERE id=$1`, o.ID, a.Space.ID); err != nil {
		return err
	}
	// A later share must not bring back what was once published on a panel.
	if _, err := c.Tx.Exec(ctx, `DELETE FROM publications WHERE object_id=$1`, o.ID); err != nil {
		return err
	}
	o.SpaceID = a.Space.ID
	return nil
}

// Update changes a moment. Asking to be told of its anniversary needs only the
// right to see it.
func Update(ctx context.Context, c *ops.Call, in UpdateIn) (Moment, error) {
	edit := in.Title != nil || in.Date != nil || in.Place != nil || in.People != nil || in.Tags != nil || in.Note != nil ||
		in.LeapDay != nil || in.Quiet != nil || in.Space != nil
	lock := core.Lock
	if edit {
		lock = core.LockWritable
	}
	o, err := lock(ctx, c, KindMoment, in.ID, in.Version)
	if err != nil {
		return Moment{}, err
	}
	m, err := Get(ctx, c, in.ID)
	if err != nil {
		return m, err
	}
	when, leap := m.when, m.leap
	// A form sends the shown date back; only another one is read again.
	// The English form pre-fills "about".
	shown, english := m.Date, m.Date
	if m.Approximate {
		shown, english = "asi "+m.Date, "about "+m.Date
	}
	if in.Date != nil && *in.Date != shown && *in.Date != english {
		if when, err = ParseWhen(*in.Date); err != nil {
			return m, err
		}
	}
	if in.LeapDay != nil && *in.LeapDay != "" {
		leap = *in.LeapDay
	}
	if in.Note != nil {
		m.Note = strings.TrimSpace(*in.Note)
	}
	if in.Place != nil {
		m.Place = strings.TrimSpace(*in.Place)
	}
	if in.People != nil {
		if m.People, err = names(*in.People); err != nil {
			return m, err
		}
	}
	if in.Tags != nil {
		if m.Tags, err = names(*in.Tags); err != nil {
			return m, err
		}
	}
	if in.Remind != nil {
		if *in.Remind && when.Day == 0 {
			return m, errNoDay
		}
		if err := setReminder(ctx, c, o.ID, *in.Remind); err != nil {
			return m, err
		}
	}
	if edit {
		if _, err := c.Tx.Exec(ctx, `UPDATE moments SET note=$2, place=$3, people=$4, tags=$5, year=$6, month=$7, day=$8, approximate=$9, leap_day=$10
			WHERE object_id=$1`, o.ID, m.Note, m.Place, m.People, m.Tags, when.Year, when.Month, when.Day, when.Approximate, leap); err != nil {
			return m, err
		}
		if in.Space != nil {
			if err := move(ctx, c, &o, *in.Space); err != nil {
				return m, err
			}
		}
		text := body(m.Note, m.Place, m.People, m.Tags)
		if err := core.Update(ctx, c, &o, core.Change{Title: in.Title, Quiet: in.Quiet, Body: &text}, "updated", nil); err != nil {
			return m, err
		}
	}
	return planned(ctx, c, in.ID)
}

type idIn struct {
	ID      string `json:"id" desc:"ID záznamu."`
	Version int    `json:"version,omitempty" desc:"Verze, kterou jsi viděl."`
}

// Deleted is the answer of a removal.
type Deleted struct {
	ID         string `json:"id"`
	Version    int    `json:"version"`
	Visibility string `json:"visibility"` // who saw it
	Deleted    bool   `json:"deleted"`
}

// Delete removes a moment with its photographs, from every album too.
func Delete(ctx context.Context, c *ops.Call, in idIn) (Deleted, error) {
	o, err := core.LockWritable(ctx, c, KindMoment, in.ID, in.Version)
	if err != nil {
		return Deleted{}, err
	}
	for _, sql := range []string{`DELETE FROM album_items WHERE moment_id=$1`, `DELETE FROM album_reminders WHERE moment_id=$1`,
		`UPDATE moments SET note='', place='', people='{}', tags='{}' WHERE object_id=$1`} {
		if _, err := c.Tx.Exec(ctx, sql, o.ID); err != nil {
			return Deleted{}, err
		}
	}
	if err := notify.Cancel(ctx, c, o.ID, ""); err != nil {
		return Deleted{}, err
	}
	return Deleted{ID: o.ID, Version: o.Version + 1, Visibility: o.Visibility, Deleted: true}, core.Delete(ctx, c, &o)
}

// AlbumCreateIn are the parameters of a new album.
type AlbumCreateIn struct {
	Title       string `json:"title" desc:"Název alba." max:"300"`
	Description string `json:"description,omitempty" desc:"O čem album je." max:"2000"`
	Space       string `json:"space,omitempty" desc:"Kdo album uvidí: slug z whoami. Bez něj je soukromé. Sdílení alba neukáže nikomu položky, které nevidí."`
}

// AlbumUpdateIn changes an album.
type AlbumUpdateIn struct {
	ID          string  `json:"id" desc:"ID alba."`
	Version     int     `json:"version,omitempty" desc:"Verze, kterou jsi viděl."`
	Title       *string `json:"title,omitempty" desc:"Nový název." max:"300"`
	Description *string `json:"description,omitempty" desc:"Popis." max:"2000"`
	Space       *string `json:"space,omitempty" desc:"Sdílet jinam nebo sdílení zrušit (private = jen já). Smí jen autor."`
}

// CreateAlbum makes an empty album.
func CreateAlbum(ctx context.Context, c *ops.Call, in AlbumCreateIn) (Album, error) {
	text := strings.TrimSpace(in.Description)
	o, err := core.Insert(ctx, c, core.New{Kind: KindAlbum, Space: in.Space, Title: in.Title, Body: text})
	if err != nil {
		return Album{}, err
	}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO albums(object_id,description) VALUES($1,$2)`, o.ID, text); err != nil {
		return Album{}, err
	}
	return GetAlbum(ctx, c, o.ID)
}

// UpdateAlbum renames or shares an album.
func UpdateAlbum(ctx context.Context, c *ops.Call, in AlbumUpdateIn) (Album, error) {
	o, err := core.LockWritable(ctx, c, KindAlbum, in.ID, in.Version)
	if err != nil {
		return Album{}, err
	}
	a, err := GetAlbum(ctx, c, in.ID)
	if err != nil {
		return a, err
	}
	if in.Description != nil {
		a.Description = strings.TrimSpace(*in.Description)
		if _, err := c.Tx.Exec(ctx, `UPDATE albums SET description=$2 WHERE object_id=$1`, o.ID, a.Description); err != nil {
			return a, err
		}
	}
	if in.Space != nil {
		if err := move(ctx, c, &o, *in.Space); err != nil {
			return a, err
		}
	}
	if err := core.Update(ctx, c, &o, core.Change{Title: in.Title, Body: &a.Description}, "updated", nil); err != nil {
		return a, err
	}
	return GetAlbum(ctx, c, in.ID)
}

// ItemIn names one thing of an album.
type ItemIn struct {
	ID       string `json:"id" desc:"ID alba."`
	MomentID string `json:"moment_id,omitempty" desc:"ID vzpomínky." max:"36"`
	MemoryID string `json:"memory_id,omitempty" desc:"Nebo ID poznámky z rodinné paměti, jen když ji uživatel výslovně vybral." max:"36"`
}

// item locks the album and checks that the caller sees what they name.
func item(ctx context.Context, c *ops.Call, in ItemIn) (o core.Object, moment, note *string, err error) {
	if o, err = core.LockWritable(ctx, c, KindAlbum, in.ID, 0); err != nil {
		return o, nil, nil, err
	}
	switch {
	case (in.MomentID == "") == (in.MemoryID == ""):
		return o, nil, nil, domain.ErrInvalid.WithMessage(i18n.T("Zadejte moment_id, nebo memory_id."))
	case in.MomentID != "":
		if _, err := core.Load(ctx, c, KindMoment, in.MomentID); err != nil {
			return o, nil, nil, err
		}
		return o, &in.MomentID, nil, nil
	}
	if !mayReadNotes(c) || !core.ValidID(in.MemoryID) {
		return o, nil, nil, domain.ErrNotFound
	}
	found, err := memory.Linked(ctx, c.Tx, c.ID, []string{in.MemoryID})
	if err == nil && len(found) == 0 {
		err = domain.ErrNotFound
	}
	return o, nil, &in.MemoryID, err
}

// touch names the album in the audit only. A new version or a line of history
// would tell others that something they cannot see was put in.
func touch(c *ops.Call, o core.Object) { c.Touch(KindAlbum, o.ID, o.SpaceID) }

// Add puts a thing into an album. Its own rights stay as they are.
func Add(ctx context.Context, c *ops.Call, in ItemIn) (Album, error) {
	o, moment, note, err := item(ctx, c, in)
	if err != nil {
		return Album{}, err
	}
	tag, err := c.Tx.Exec(ctx, `INSERT INTO album_items(album_id,moment_id,memory_id,added_at) VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING`,
		o.ID, moment, note, c.Now)
	if err != nil {
		return Album{}, err
	}
	if tag.RowsAffected() > 0 {
		touch(c, o)
	}
	return GetAlbum(ctx, c, o.ID)
}

// Remove takes a thing out of an album; the thing itself stays.
func Remove(ctx context.Context, c *ops.Call, in ItemIn) (Album, error) {
	o, moment, note, err := item(ctx, c, in)
	if err != nil {
		return Album{}, err
	}
	tag, err := c.Tx.Exec(ctx, `DELETE FROM album_items WHERE album_id=$1 AND moment_id IS NOT DISTINCT FROM $2 AND memory_id IS NOT DISTINCT FROM $3`,
		o.ID, moment, note)
	if err != nil {
		return Album{}, err
	}
	if tag.RowsAffected() > 0 {
		touch(c, o)
	}
	return GetAlbum(ctx, c, o.ID)
}
