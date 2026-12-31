package docs

import (
	"context"
	"slices"
	"strings"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/recur"

	"github.com/jackc/pgx/v5"
)

// Statuses of documents and warranties.
const (
	Current  = "current"
	Replaced = "replaced"
	Archived = "archived"
)

// Document is the card of a paper. The number is masked.
type Document struct {
	core.Object
	Type       string      `json:"type"`
	Person     string      `json:"person,omitempty"`
	Number     string      `json:"number,omitempty"` // masked
	Issuer     string      `json:"issuer,omitempty"`
	IssuedOn   *recur.Date `json:"issued_on,omitempty"`
	ValidTo    *recur.Date `json:"valid_to,omitempty"`
	NoticeBy   *recur.Date `json:"notice_by,omitempty"` // the last day to give notice
	Note       string      `json:"note,omitempty"`
	LeadDays   []int       `json:"lead_days"`
	Status     string      `json:"status"`
	DaysLeft   *int        `json:"days_left,omitempty"`
	About      *Ref        `json:"about,omitempty"`
	Replaces   *Ref        `json:"replaces,omitempty"`
	ReplacedBy *Ref        `json:"replaced_by,omitempty"`
	Files      int         `json:"files"`

	number, replaces, replacedBy string
}

// TypeName is for the web pages.
func (d Document) TypeName() string { return TypeNames[d.Type] }

func (d Document) line() string {
	s := d.Title + " (" + TypeNames[d.Type] + ")"
	if d.Person != "" {
		s += ", " + d.Person
	}
	if d.ValidTo != nil {
		s += i18n.T(", platí do ") + czDate(*d.ValidTo)
	}
	if d.NoticeBy != nil {
		s += i18n.T(", vypovědět do ") + czDate(*d.NoticeBy)
	}
	if d.Status == Replaced {
		s += i18n.T(" – nahrazeno")
	}
	return s
}

func (d Document) Text() string { return d.line() + i18n.T(". Vidí: ") + d.Visibility + "." }

const documentColumns = core.Columns + `, d.type, d.person, d.number, d.issuer, d.issued_on::text, d.valid_to::text, d.notice_by::text,
	d.note, d.lead_days, coalesce(d.replaces_id::text,''),
	coalesce((SELECT n.object_id::text FROM documents n JOIN objects no ON no.id=n.object_id WHERE n.replaces_id=o.id AND no.deleted_at IS NULL),''),
	(SELECT count(*) FROM files f WHERE f.object_id=o.id)`

func documents(ctx context.Context, c *ops.Call, where string, args pgx.NamedArgs) ([]Document, error) {
	rows, err := c.Tx.Query(ctx, `SELECT `+documentColumns+core.From+` JOIN documents d ON d.object_id=o.id WHERE `+core.Visible("o")+
		` AND (`+where+`) ORDER BY coalesce(d.valid_to, d.notice_by) NULLS LAST, o.title, o.created_at`, core.Args(c, args))
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (d Document, err error) {
		var issued, valid, notice *string
		err = r.Scan(append(d.Dest(), &d.Type, &d.Person, &d.number, &d.Issuer, &issued, &valid, &notice, &d.Note, &d.LeadDays,
			&d.replaces, &d.replacedBy, &d.Files)...)
		d.Object.Done(c.ID)
		d.IssuedOn, d.ValidTo, d.NoticeBy = date(issued), date(valid), date(notice)
		d.Number = mask(d.number)
		switch {
		case d.replacedBy != "":
			d.Status = Replaced
		case d.ArchivedAt != nil:
			d.Status = Archived
		default:
			d.Status, d.DaysLeft = Current, daysLeft(c, d.ValidTo)
		}
		return d, err
	})
	return list, err
}

func oneDocument(ctx context.Context, c *ops.Call, id string) (Document, error) {
	if !core.ValidID(id) {
		return Document{}, domain.ErrNotFound
	}
	list, err := documents(ctx, c, `o.id=@id`, pgx.NamedArgs{"id": id})
	if err != nil {
		return Document{}, err
	}
	if len(list) == 0 {
		return Document{}, domain.ErrNotFound
	}
	return list[0], nil
}

// GetDocument reads one document with what it is linked to.
func GetDocument(ctx context.Context, c *ops.Call, id string) (Document, error) {
	d, err := oneDocument(ctx, c, id)
	if err != nil {
		return d, err
	}
	if d.About, err = aboutRef(ctx, c, d.ID); err != nil {
		return d, err
	}
	if d.Replaces, err = load(ctx, c, Kind, d.replaces); err != nil {
		return d, err
	}
	d.ReplacedBy, err = load(ctx, c, Kind, d.replacedBy)
	return d, err
}

// Fields of a document that both a new and a replacing one take.
type Fields struct {
	Number   string `json:"number,omitempty" desc:"Číslo dokladu nebo smlouvy. Ukazuje se jen zakryté." max:"100"`
	Issuer   string `json:"issuer,omitempty" desc:"Kdo doklad vydal, pojišťovna, dodavatel." max:"200"`
	IssuedOn string `json:"issued_on,omitempty" desc:"Vydáno RRRR-MM-DD." max:"10"`
	ValidTo  string `json:"valid_to,omitempty" desc:"Konec platnosti RRRR-MM-DD, jen když ho uživatel nebo doklad uvádí." max:"10"`
	NoticeBy string `json:"notice_by,omitempty" desc:"Poslední den pro výpověď RRRR-MM-DD." max:"10"`
	Note     string `json:"note,omitempty" desc:"Poznámka." max:"4000"`
}

// DocCreateIn are the parameters of a new document. It needs no scan.
type DocCreateIn struct {
	Type   string `json:"type" desc:"id=osobní doklad, contract=smlouva, insurance=pojistka, invoice=faktura/účtenka, inspection=revize, other." enum:"id,contract,insurance,invoice,inspection,other"`
	Title  string `json:"title" desc:"Název: Cestovní pas, Pojištění domácnosti. Bez čísel dokladů." max:"200"`
	Person string `json:"person,omitempty" desc:"Koho se týká." max:"100"`
	About  string `json:"about,omitempty" desc:"Čeho se týká: ID záznamu nebo název auta či zařízení." max:"200"`
	Fields
	LeadDays *[]int `json:"lead_days,omitempty" desc:"Upozornit tolik dní před koncem a před lhůtou výpovědi. Výchozí [30,0], [] = vůbec." max:"10"`
	Space    string `json:"space,omitempty" desc:"Sdílet jen na výslovnou žádost: slug z whoami. Bez něj je soukromý."`
}

var defaultDocLeads = []int{0, 30}

func docBody(d Document) string {
	// The number is left out on purpose.
	return strings.Join([]string{d.Person, d.Issuer, d.Note}, "\n")
}

// DocSaved is the answer of a change.
type DocSaved struct {
	Document
	Reminder notify.Planned `json:"reminder"`
}

func (s DocSaved) Text() string {
	t := s.Document.Text()
	if s.Reminder.At != nil {
		t += i18n.T(" Upozornění je naplánované.")
	}
	return t
}

func docSaved(ctx context.Context, c *ops.Call, id string) (DocSaved, error) {
	d, err := GetDocument(ctx, c, id)
	if err != nil {
		return DocSaved{}, err
	}
	r, err := notify.Status(ctx, c, id)
	return DocSaved{Document: d, Reminder: r}, err
}

func planDocument(ctx context.Context, c *ops.Call, d Document, authorID string) error {
	dates := map[string]*recur.Date{}
	if d.Status == Current {
		dates = map[string]*recur.Date{"end": d.ValidTo, "notice": d.NoticeBy}
	}
	return remind(ctx, c, Kind, d.ID, authorID, d.LeadDays, dates)
}

type docDates struct{ issued, valid, notice *recur.Date }

func (f Fields) dates() (d docDates, err error) {
	if d.issued, err = given(f.IssuedOn, "issued_on"); err != nil {
		return d, err
	}
	if d.valid, err = given(f.ValidTo, "valid_to"); err != nil {
		return d, err
	}
	d.notice, err = given(f.NoticeBy, "notice_by")
	return d, err
}

func insertDocument(ctx context.Context, c *ops.Call, in DocCreateIn, replaces string) (core.Object, error) {
	dates, err := in.dates()
	if err != nil {
		return core.Object{}, err
	}
	lead, err := leads(in.LeadDays, defaultDocLeads)
	if err != nil {
		return core.Object{}, err
	}
	o, err := core.Insert(ctx, c, core.New{Kind: Kind, Space: in.Space, Title: in.Title,
		Body: docBody(Document{Person: in.Person, Issuer: in.Issuer, Note: in.Note})})
	if err != nil {
		return o, err
	}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO documents(object_id,type,person,number,issuer,issued_on,valid_to,notice_by,note,lead_days,replaces_id)
		VALUES($1,$2,$3,$4,$5,$6::text::date,$7::text::date,$8::text::date,$9,$10,nullif($11,'')::uuid)`,
		o.ID, in.Type, strings.TrimSpace(in.Person), strings.TrimSpace(in.Number), in.Issuer, str(dates.issued), str(dates.valid),
		str(dates.notice), in.Note, lead, replaces); err != nil {
		return o, err
	}
	if in.About != "" {
		if err := about(ctx, c, o.ID, in.About); err != nil {
			return o, err
		}
	}
	d, err := oneDocument(ctx, c, o.ID)
	if err != nil {
		return o, err
	}
	return o, planDocument(ctx, c, d, o.AuthorID)
}

// CreateDocument adds a document.
func CreateDocument(ctx context.Context, c *ops.Call, in DocCreateIn) (DocSaved, error) {
	o, err := insertDocument(ctx, c, in, "")
	if err != nil {
		return DocSaved{}, err
	}
	return docSaved(ctx, c, o.ID)
}

// DocUpdateIn changes a document; only what is given. An empty date removes it.
type DocUpdateIn struct {
	ID       string  `json:"id" desc:"ID dokladu."`
	Version  int     `json:"version,omitempty" desc:"Verze, kterou jsi viděl. Nepovinné."`
	Type     *string `json:"type,omitempty" desc:"Druh." enum:"id,contract,insurance,invoice,inspection,other"`
	Title    *string `json:"title,omitempty" desc:"Název." max:"200"`
	Person   *string `json:"person,omitempty" desc:"Koho se týká." max:"100"`
	About    *string `json:"about,omitempty" desc:"Čeho se týká, prázdné odpojí." max:"200"`
	Number   *string `json:"number,omitempty" desc:"Nové číslo. Zakryté číslo z odpovědi neposílej zpět." max:"100"`
	Issuer   *string `json:"issuer,omitempty" desc:"Vydavatel." max:"200"`
	IssuedOn *string `json:"issued_on,omitempty" desc:"Vydáno RRRR-MM-DD." max:"10"`
	ValidTo  *string `json:"valid_to,omitempty" desc:"Konec platnosti." max:"10"`
	NoticeBy *string `json:"notice_by,omitempty" desc:"Poslední den pro výpověď." max:"10"`
	Note     *string `json:"note,omitempty" desc:"Poznámka." max:"4000"`
	LeadDays *[]int  `json:"lead_days,omitempty" desc:"Předstihy upozornění ve dnech." max:"10"`
	Space    *string `json:"space,omitempty" desc:"Sdílet s prostorem, nebo private. Jen autor a jen na výslovnou žádost."`
	Archived *bool   `json:"archived,omitempty" desc:"Vyřadit nebo vrátit."`
}

func set[T any](dst *T, v *T) {
	if v != nil {
		*dst = *v
	}
}

// changeDate applies a given date and tells the history what it was.
func changeDate(dst **recur.Date, v *string, field string, detail map[string]any) error {
	if v == nil {
		return nil
	}
	d, err := given(*v, field)
	if err != nil {
		return err
	}
	if old, now := str(*dst), str(d); (old == nil) != (now == nil) || old != nil && *old != *now {
		detail[field] = map[string]any{"from": old, "to": now}
	}
	*dst = d
	return nil
}

// UpdateDocument changes a document and moves its reminders with the dates.
func UpdateDocument(ctx context.Context, c *ops.Call, in DocUpdateIn) (DocSaved, error) {
	o, err := core.LockWritable(ctx, c, Kind, in.ID, in.Version)
	if err != nil {
		return DocSaved{}, err
	}
	d, err := oneDocument(ctx, c, o.ID)
	if err != nil {
		return DocSaved{}, err
	}
	detail := map[string]any{}
	for field, p := range map[string]struct {
		dst **recur.Date
		v   *string
	}{"issued_on": {&d.IssuedOn, in.IssuedOn}, "valid_to": {&d.ValidTo, in.ValidTo}, "notice_by": {&d.NoticeBy, in.NoticeBy}} {
		if err := changeDate(p.dst, p.v, field, detail); err != nil {
			return DocSaved{}, err
		}
	}
	if d.LeadDays, err = leads(in.LeadDays, d.LeadDays); err != nil {
		return DocSaved{}, err
	}
	set(&d.Type, in.Type)
	set(&d.Person, in.Person)
	set(&d.Issuer, in.Issuer)
	set(&d.Note, in.Note)
	if in.Number != nil && !strings.Contains(*in.Number, "•") {
		d.number = strings.TrimSpace(*in.Number)
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE documents SET type=$2, person=$3, number=$4, issuer=$5, issued_on=$6::text::date,
		valid_to=$7::text::date, notice_by=$8::text::date, note=$9, lead_days=$10 WHERE object_id=$1`,
		o.ID, d.Type, d.Person, d.number, d.Issuer, str(d.IssuedOn), str(d.ValidTo), str(d.NoticeBy), d.Note, d.LeadDays); err != nil {
		return DocSaved{}, err
	}
	if in.About != nil {
		if err := about(ctx, c, o.ID, *in.About); err != nil {
			return DocSaved{}, err
		}
	}
	if in.Space != nil {
		if err := move(ctx, c, &o, *in.Space); err != nil {
			return DocSaved{}, err
		}
	}
	body := docBody(d)
	if err := core.Update(ctx, c, &o, core.Change{Title: in.Title, Archived: in.Archived, Body: &body}, "updated", detail); err != nil {
		return DocSaved{}, err
	}
	if d, err = oneDocument(ctx, c, o.ID); err != nil {
		return DocSaved{}, err
	}
	if err := planDocument(ctx, c, d, o.AuthorID); err != nil {
		return DocSaved{}, err
	}
	return docSaved(ctx, c, o.ID)
}

// DocReplaceIn is the document that takes the place of an old one.
type DocReplaceIn struct {
	ID    string `json:"id" desc:"ID nahrazovaného dokladu."`
	Title string `json:"title,omitempty" desc:"Nový název, bez něj zůstane." max:"200"`
	Fields
}

// ReplaceDocument makes a new document and keeps the old one as replaced.
func ReplaceDocument(ctx context.Context, c *ops.Call, in DocReplaceIn) (DocSaved, error) {
	o, err := core.LockWritable(ctx, c, Kind, in.ID, 0)
	if err != nil {
		return DocSaved{}, err
	}
	old, err := GetDocument(ctx, c, o.ID)
	if err != nil {
		return DocSaved{}, err
	}
	if old.Status == Replaced {
		return DocSaved{}, domain.ErrStateConflict.WithMessage(i18n.T("Tento doklad už byl nahrazen."))
	}
	next := DocCreateIn{Type: old.Type, Title: old.Title, Person: old.Person, Fields: in.Fields, LeadDays: &old.LeadDays, Space: old.Space}
	if in.Title != "" {
		next.Title = in.Title
	}
	if next.Issuer == "" {
		next.Issuer = old.Issuer
	}
	// The link stays also when the person may not read the card it leads to.
	if next.About, err = aboutID(ctx, c, o.ID); err != nil {
		return DocSaved{}, err
	}
	created, err := insertDocument(ctx, c, next, o.ID)
	if err != nil {
		return DocSaved{}, err
	}
	if err := core.Update(ctx, c, &o, core.Change{}, "replaced", nil); err != nil {
		return DocSaved{}, err
	}
	if err := notify.Cancel(ctx, c, o.ID, ""); err != nil {
		return DocSaved{}, err
	}
	return docSaved(ctx, c, created.ID)
}

// DocListIn narrows the documents.
type DocListIn struct {
	Type     string `json:"type,omitempty" desc:"Jen tento druh." enum:"id,contract,insurance,invoice,inspection,other"`
	Query    string `json:"query,omitempty" desc:"Slova z názvu, osoby nebo vydavatele." max:"200"`
	Ending   int    `json:"ending_days,omitempty" desc:"Jen platné, kterým do tolika dní končí platnost nebo lhůta výpovědi (i prošlé)." min:"1" max:"3660"`
	Archived bool   `json:"all,omitempty" desc:"Přidat nahrazené a vyřazené."`
}

// DocList is a list of documents.
type DocList struct {
	Items []Document `json:"items"`
}

func (l DocList) Text() string {
	if len(l.Items) == 0 {
		return i18n.T("Žádné doklady.")
	}
	lines := make([]string, len(l.Items))
	for i, d := range l.Items {
		lines[i] = d.line()
	}
	return strings.Join(lines, "\n")
}

// ending tells whether a current date falls within days.
func ending(c *ops.Call, days int, dates ...*recur.Date) bool {
	return slices.ContainsFunc(dates, func(d *recur.Date) bool { n := daysLeft(c, d); return n != nil && *n <= days })
}

// ListDocuments lists documents, the nearest end first.
func ListDocuments(ctx context.Context, c *ops.Call, in DocListIn) (DocList, error) {
	list, err := documents(ctx, c, `(@type='' OR d.type=@type) AND (@q='' OR position(lower(@q) in lower(o.title||' '||d.person||' '||d.issuer))>0)`,
		pgx.NamedArgs{"type": in.Type, "q": strings.TrimSpace(in.Query)})
	if err != nil {
		return DocList{}, err
	}
	list = slices.DeleteFunc(list, func(d Document) bool {
		notice := d.NoticeBy
		if n := daysLeft(c, notice); n != nil && *n < 0 {
			notice = nil // too late to give notice
		}
		return !in.Archived && d.Status != Current || in.Ending > 0 && (d.Status != Current || !ending(c, in.Ending, d.ValidTo, notice))
	})
	if list == nil {
		list = []Document{}
	}
	return DocList{list}, nil
}

// Number is the whole number of a document, shown on request only.
type Number struct {
	ID     string `json:"id"`
	Number string `json:"number"`
}

func (n Number) Text() string {
	if n.Number == "" {
		return i18n.T("Číslo není zapsané.")
	}
	return i18n.T("Číslo: ") + n.Number
}

type idIn struct {
	ID string `json:"id" desc:"ID záznamu."`
}

// RevealNumber answers with the whole number. It is a change in name only, so
// that the access is audited.
func RevealNumber(ctx context.Context, c *ops.Call, in idIn) (Number, error) {
	d, err := oneDocument(ctx, c, in.ID)
	if err != nil {
		return Number{}, err
	}
	c.Touch(Kind, d.ID, d.SpaceID)
	return Number{d.ID, d.number}, nil
}
