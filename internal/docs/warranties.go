package docs

import (
	"context"
	"slices"
	"strings"
	"time"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/recur"
	"familyhub/internal/todo"

	"github.com/jackc/pgx/v5"
)

// Step is one thing that happened with a claim.
type Step struct {
	At    time.Time `json:"at"`
	Who   string    `json:"who"`
	State string    `json:"state"`
	Note  string    `json:"note,omitempty"`
}

// Claim is one complaint about a product.
type Claim struct {
	ID       int64       `json:"claim_id"`
	OpenedOn recur.Date  `json:"opened_on"`
	Problem  string      `json:"problem"`
	State    string      `json:"state"`
	ClosedOn *recur.Date `json:"closed_on,omitempty"`
	Steps    []Step      `json:"steps"`
	// Of an earlier product this one replaced.
	Earlier string `json:"earlier_product,omitempty"`
}

var ClaimStates = map[string]string{"open": i18n.T("podaná"), "accepted": i18n.T("uznaná"), "rejected": i18n.T("zamítnutá"), "resolved": i18n.T("vyřízená")}

func (cl Claim) StateName() string { return ClaimStates[cl.State] }

// Warranty is a bought product and how long it is covered.
type Warranty struct {
	core.Object
	PurchasedOn *recur.Date `json:"purchased_on,omitempty"`
	Shop        string      `json:"shop,omitempty"`
	Serial      string      `json:"serial,omitempty"`
	Conditions  string      `json:"conditions,omitempty"`
	ValidTo     *recur.Date `json:"valid_to,omitempty"` // empty = not known
	LeadDays    []int       `json:"lead_days"`
	Status      string      `json:"status"`
	DaysLeft    *int        `json:"days_left,omitempty"`
	Asset       *Ref        `json:"asset,omitempty"`
	Invoice     *Ref        `json:"invoice,omitempty"`
	Replaces    *Ref        `json:"replaces,omitempty"`
	ReplacedBy  *Ref        `json:"replaced_by,omitempty"`
	Claims      []Claim     `json:"claims,omitempty"`
	Files       int         `json:"files"`

	assetID, invoiceID, replaces, replacedBy string
}

func (w Warranty) line() string {
	s := w.Title + ": "
	switch {
	case w.ValidTo == nil:
		s += i18n.T("konec záruky není známý")
	case w.DaysLeft != nil && *w.DaysLeft < 0:
		s += i18n.T("záruka skončila ") + czDate(*w.ValidTo)
	default:
		s += i18n.T("záruka do ") + czDate(*w.ValidTo)
	}
	if w.Status == Replaced {
		s += i18n.T(" – výrobek nahrazen")
	}
	return s
}

func (w Warranty) Text() string { return w.line() + i18n.T(". Vidí: ") + w.Visibility + "." }

const warrantyColumns = core.Columns + `, w.purchased_on::text, w.shop, w.serial, w.conditions, w.valid_to::text, w.lead_days,
	coalesce(w.asset_id::text,''), coalesce(w.invoice_id::text,''), coalesce(w.replaces_id::text,''),
	coalesce((SELECT n.object_id::text FROM warranties n JOIN objects no ON no.id=n.object_id WHERE n.replaces_id=o.id AND no.deleted_at IS NULL),''),
	(SELECT count(*) FROM files f WHERE f.object_id=o.id)`

func warranties(ctx context.Context, c *ops.Call, where string, args pgx.NamedArgs) ([]Warranty, error) {
	rows, err := c.Tx.Query(ctx, `SELECT `+warrantyColumns+core.From+` JOIN warranties w ON w.object_id=o.id WHERE `+core.Visible("o")+
		` AND (`+where+`) ORDER BY w.valid_to NULLS LAST, o.title, o.created_at`, core.Args(c, args))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (w Warranty, err error) {
		var bought, valid *string
		err = r.Scan(append(w.Dest(), &bought, &w.Shop, &w.Serial, &w.Conditions, &valid, &w.LeadDays, &w.assetID, &w.invoiceID,
			&w.replaces, &w.replacedBy, &w.Files)...)
		w.Object.Done(c.ID)
		w.PurchasedOn, w.ValidTo = date(bought), date(valid)
		switch {
		case w.replacedBy != "":
			w.Status = Replaced
		case w.ArchivedAt != nil:
			w.Status = Archived
		default:
			w.Status, w.DaysLeft = Current, daysLeft(c, w.ValidTo)
		}
		return w, err
	})
}

func oneWarranty(ctx context.Context, c *ops.Call, id string) (Warranty, error) {
	if !core.ValidID(id) {
		return Warranty{}, domain.ErrNotFound
	}
	list, err := warranties(ctx, c, `o.id=@id`, pgx.NamedArgs{"id": id})
	if err != nil {
		return Warranty{}, err
	}
	if len(list) == 0 {
		return Warranty{}, domain.ErrNotFound
	}
	return list[0], nil
}

// claims of a record the caller sees.
func claims(ctx context.Context, c *ops.Call, warrantyID string) ([]Claim, error) {
	rows, err := c.Tx.Query(ctx, `SELECT id, opened_on::text, problem, state, closed_on::text FROM warranty_claims WHERE warranty_id=$1 ORDER BY id DESC`, warrantyID)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (cl Claim, err error) {
		var opened string
		var closed *string
		err = r.Scan(&cl.ID, &opened, &cl.Problem, &cl.State, &closed)
		if d := date(&opened); d != nil {
			cl.OpenedOn = *d
		}
		cl.ClosedOn = date(closed)
		return cl, err
	})
	if err != nil {
		return nil, err
	}
	for i := range list {
		rows, err := c.Tx.Query(ctx, `SELECT s.at, coalesce(p.display_name,'Hub'), s.state, s.note FROM warranty_claim_steps s
			LEFT JOIN principals p ON p.id=s.principal_id WHERE s.claim_id=$1 ORDER BY s.id`, list[i].ID)
		if err != nil {
			return nil, err
		}
		if list[i].Steps, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (s Step, err error) {
			err = r.Scan(&s.At, &s.Who, &s.State, &s.Note)
			s.At = s.At.UTC()
			return s, err
		}); err != nil {
			return nil, err
		}
	}
	return list, nil
}

// GetWarranty reads one warranty with its claims, also those of the products it
// replaced, as far as the caller sees them.
func GetWarranty(ctx context.Context, c *ops.Call, id string) (Warranty, error) {
	w, err := oneWarranty(ctx, c, id)
	if err != nil {
		return w, err
	}
	if w.Asset, err = load(ctx, c, "", w.assetID); err != nil {
		return w, err
	}
	if w.Invoice, err = load(ctx, c, Kind, w.invoiceID); err != nil {
		return w, err
	}
	if w.Replaces, err = load(ctx, c, KindWarranty, w.replaces); err != nil {
		return w, err
	}
	if w.ReplacedBy, err = load(ctx, c, KindWarranty, w.replacedBy); err != nil {
		return w, err
	}
	if w.Claims, err = claims(ctx, c, w.ID); err != nil {
		return w, err
	}
	for prev := w.replaces; prev != ""; {
		old, err := oneWarranty(ctx, c, prev)
		if err != nil {
			if domain.AsError(err).Code == domain.ErrNotFound.Code {
				break
			}
			return w, err
		}
		list, err := claims(ctx, c, old.ID)
		if err != nil {
			return w, err
		}
		for _, cl := range list {
			cl.Earlier = old.Title
			w.Claims = append(w.Claims, cl)
		}
		prev = old.replaces
	}
	return w, nil
}

// End says until when a product is covered. Nothing is assumed: a date, a
// length the person stated, or the explicit word that it is not known.
type End struct {
	ValidTo string `json:"valid_to,omitempty" desc:"Konec záruky RRRR-MM-DD z dokladu nebo od uživatele. Nikdy ho neodhaduj." max:"10"`
	Months  int    `json:"months,omitempty" desc:"Délka záruky v měsících od nákupu, jen když ji uživatel řekl." min:"1" max:"600"`
	Unknown bool   `json:"end_unknown,omitempty" desc:"true, když uživatel výslovně neví, do kdy záruka platí."`
}

var askEnd = i18n.T("Do kdy záruka platí (nebo jak je dlouhá)? Pokud to nevíte, potvrďte, že konec není známý.")

// date resolves the end; asked is true when the person has to be asked.
func (e End) date(bought *recur.Date) (d *recur.Date, asked bool, err error) {
	if d, err = given(e.ValidTo, "valid_to"); err != nil || d != nil {
		return d, false, err
	}
	if e.Months > 0 {
		if bought == nil {
			return nil, false, domain.ErrInvalid.WithMessage(i18n.T("Délka záruky se počítá od nákupu: doplňte purchased_on."))
		}
		end := recur.Interval{Months: e.Months}.Next(*bought)
		return &end, false, nil
	}
	return nil, !e.Unknown, nil
}

// WarrantySaved is the answer of a change; a question means nothing was written.
type WarrantySaved struct {
	Status   string          `json:"status"` // ok, question
	Question string          `json:"question,omitempty"`
	Warranty *Warranty       `json:"warranty,omitempty"`
	Reminder *notify.Planned `json:"reminder,omitempty"`
}

func (s WarrantySaved) Text() string {
	if s.Question != "" {
		return s.Question + i18n.T(" (Nic jsem nezapsal.)")
	}
	t := s.Warranty.Text()
	if s.Reminder != nil && s.Reminder.At != nil {
		t += i18n.T(" Upozornění je naplánované.")
	}
	return t
}

var asked = WarrantySaved{Status: "question", Question: askEnd}

func warrantySaved(ctx context.Context, c *ops.Call, id string) (WarrantySaved, error) {
	w, err := GetWarranty(ctx, c, id)
	if err != nil {
		return WarrantySaved{}, err
	}
	r, err := notify.Status(ctx, c, id)
	return WarrantySaved{Status: "ok", Warranty: &w, Reminder: &r}, err
}

var defaultWarrantyLeads = []int{7, 30}

func planWarranty(ctx context.Context, c *ops.Call, w Warranty, authorID string) error {
	dates := map[string]*recur.Date{}
	if w.Status == Current {
		dates = map[string]*recur.Date{"end": w.ValidTo}
	}
	return remind(ctx, c, KindWarranty, w.ID, authorID, w.LeadDays, dates)
}

// WarrantyCreateIn are the parameters of a new warranty.
type WarrantyCreateIn struct {
	Name        string `json:"name,omitempty" desc:"Výrobek: Pračka. Bez názvu se vezme z karty majetku." max:"200"`
	Asset       string `json:"asset,omitempty" desc:"Karta majetku (ID nebo název)." max:"200"`
	Invoice     string `json:"invoice,omitempty" desc:"ID dokladu typu invoice (účtenka, faktura). Jedna faktura může patřit k více zárukám." max:"36"`
	PurchasedOn string `json:"purchased_on,omitempty" desc:"Den nákupu RRRR-MM-DD." max:"10"`
	Shop        string `json:"shop,omitempty" desc:"Obchod." max:"200"`
	Serial      string `json:"serial,omitempty" desc:"Výrobní číslo." max:"100"`
	Conditions  string `json:"conditions,omitempty" desc:"Podmínky záruky přesně tak, jak je uživatel zadal." max:"4000"`
	End
	LeadDays *[]int `json:"lead_days,omitempty" desc:"Upozornit tolik dní před koncem. Výchozí [30,7], [] = vůbec." max:"10"`
	Space    string `json:"space,omitempty" desc:"Sdílet jen na výslovnou žádost: slug z whoami. Bez něj je soukromá."`
}

func warrantyBody(w Warranty) string { return strings.Join([]string{w.Shop, w.Conditions}, "\n") }

func insertWarranty(ctx context.Context, c *ops.Call, in WarrantyCreateIn, w Warranty, replaces string) (core.Object, error) {
	o, err := core.Insert(ctx, c, core.New{Kind: KindWarranty, Space: in.Space, Title: in.Name, Body: warrantyBody(w)})
	if err != nil {
		return o, err
	}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO warranties(object_id,asset_id,invoice_id,purchased_on,shop,serial,conditions,valid_to,lead_days,replaces_id)
		VALUES($1,nullif($2,'')::uuid,nullif($3,'')::uuid,$4::text::date,$5,$6,$7,$8::text::date,$9,nullif($10,'')::uuid)`,
		o.ID, w.assetID, w.invoiceID, str(w.PurchasedOn), w.Shop, w.Serial, w.Conditions, str(w.ValidTo), w.LeadDays, replaces); err != nil {
		return o, err
	}
	// A replacement may be recorded by somebody who does not see the card.
	if w.assetID != "" {
		_, err := core.Load(ctx, c, "", w.assetID)
		if err == nil {
			err = core.Link(ctx, c, o.ID, w.assetID, "about")
		} else if domain.AsError(err).Code == domain.ErrNotFound.Code {
			err = nil
		}
		if err != nil {
			return o, err
		}
	}
	stored, err := oneWarranty(ctx, c, o.ID)
	if err != nil {
		return o, err
	}
	return o, planWarranty(ctx, c, stored, o.AuthorID)
}

func invoice(ctx context.Context, c *ops.Call, id string) (string, error) {
	if id == "" {
		return "", nil
	}
	if _, err := core.Load(ctx, c, Kind, id); err != nil {
		return "", domain.ErrNotFound.WithMessage(i18n.T("Takový doklad neexistuje nebo ho nevidíte."))
	}
	return id, nil
}

// CreateWarranty records a purchase. Without an end it asks.
func CreateWarranty(ctx context.Context, c *ops.Call, in WarrantyCreateIn) (WarrantySaved, error) {
	bought, err := given(in.PurchasedOn, "purchased_on")
	if err != nil {
		return WarrantySaved{}, err
	}
	valid, question, err := in.End.date(bought)
	if err != nil || question {
		return asked, err
	}
	w := Warranty{PurchasedOn: bought, ValidTo: valid, Shop: in.Shop, Serial: strings.TrimSpace(in.Serial), Conditions: in.Conditions}
	if w.LeadDays, err = leads(in.LeadDays, defaultWarrantyLeads); err != nil {
		return WarrantySaved{}, err
	}
	if w.invoiceID, err = invoice(ctx, c, in.Invoice); err != nil {
		return WarrantySaved{}, err
	}
	if in.Asset != "" {
		a, err := asset(ctx, c, in.Asset)
		if err != nil {
			return WarrantySaved{}, err
		}
		w.assetID = a.ID
		if strings.TrimSpace(in.Name) == "" {
			in.Name = a.Title
		}
	}
	o, err := insertWarranty(ctx, c, in, w, "")
	if err != nil {
		return WarrantySaved{}, err
	}
	return warrantySaved(ctx, c, o.ID)
}

// WarrantyUpdateIn changes a warranty; only what is given.
type WarrantyUpdateIn struct {
	ID          string  `json:"id" desc:"ID záruky."`
	Version     int     `json:"version,omitempty" desc:"Verze, kterou jsi viděl. Nepovinné."`
	Name        *string `json:"name,omitempty" desc:"Výrobek." max:"200"`
	Invoice     *string `json:"invoice,omitempty" desc:"ID faktury, prázdné ji odpojí." max:"36"`
	PurchasedOn *string `json:"purchased_on,omitempty" desc:"Den nákupu." max:"10"`
	Shop        *string `json:"shop,omitempty" desc:"Obchod." max:"200"`
	Serial      *string `json:"serial,omitempty" desc:"Výrobní číslo." max:"100"`
	Conditions  *string `json:"conditions,omitempty" desc:"Podmínky." max:"4000"`
	ValidTo     *string `json:"valid_to,omitempty" desc:"Opravený konec záruky; upozornění se přeplánují. Prázdné = není známý." max:"10"`
	LeadDays    *[]int  `json:"lead_days,omitempty" desc:"Předstihy upozornění ve dnech." max:"10"`
	Space       *string `json:"space,omitempty" desc:"Sdílet s prostorem, nebo private. Jen autor."`
	Archived    *bool   `json:"archived,omitempty" desc:"Vyřadit nebo vrátit."`
}

// UpdateWarranty corrects a warranty and moves its reminders with the date.
func UpdateWarranty(ctx context.Context, c *ops.Call, in WarrantyUpdateIn) (WarrantySaved, error) {
	o, err := core.LockWritable(ctx, c, KindWarranty, in.ID, in.Version)
	if err != nil {
		return WarrantySaved{}, err
	}
	w, err := oneWarranty(ctx, c, o.ID)
	if err != nil {
		return WarrantySaved{}, err
	}
	detail := map[string]any{}
	if err := changeDate(&w.PurchasedOn, in.PurchasedOn, "purchased_on", detail); err != nil {
		return WarrantySaved{}, err
	}
	if err := changeDate(&w.ValidTo, in.ValidTo, "valid_to", detail); err != nil {
		return WarrantySaved{}, err
	}
	if w.LeadDays, err = leads(in.LeadDays, w.LeadDays); err != nil {
		return WarrantySaved{}, err
	}
	if in.Invoice != nil {
		if w.invoiceID, err = invoice(ctx, c, *in.Invoice); err != nil {
			return WarrantySaved{}, err
		}
	}
	set(&w.Shop, in.Shop)
	set(&w.Serial, in.Serial)
	set(&w.Conditions, in.Conditions)
	if _, err := c.Tx.Exec(ctx, `UPDATE warranties SET invoice_id=nullif($2,'')::uuid, purchased_on=$3::text::date, shop=$4, serial=$5,
		conditions=$6, valid_to=$7::text::date, lead_days=$8 WHERE object_id=$1`,
		o.ID, w.invoiceID, str(w.PurchasedOn), w.Shop, w.Serial, w.Conditions, str(w.ValidTo), w.LeadDays); err != nil {
		return WarrantySaved{}, err
	}
	if in.Space != nil {
		if err := move(ctx, c, &o, *in.Space); err != nil {
			return WarrantySaved{}, err
		}
	}
	body := warrantyBody(w)
	if err := core.Update(ctx, c, &o, core.Change{Title: in.Name, Archived: in.Archived, Body: &body}, "updated", detail); err != nil {
		return WarrantySaved{}, err
	}
	if w, err = oneWarranty(ctx, c, o.ID); err != nil {
		return WarrantySaved{}, err
	}
	if err := planWarranty(ctx, c, w, o.AuthorID); err != nil {
		return WarrantySaved{}, err
	}
	return warrantySaved(ctx, c, o.ID)
}

// ClaimAddIn opens a claim.
type ClaimAddIn struct {
	ID       string `json:"id" desc:"ID záruky."`
	Problem  string `json:"problem" desc:"Závada vlastními slovy uživatele." max:"2000"`
	OpenedOn string `json:"opened_on,omitempty" desc:"Den podání, výchozí dnes." max:"10"`
}

func step(ctx context.Context, c *ops.Call, claim int64, state, note string) error {
	_, err := c.Tx.Exec(ctx, `INSERT INTO warranty_claim_steps(claim_id,at,principal_id,state,note) VALUES($1,$2,$3,$4,$5)`,
		claim, c.Now, c.ID.Principal.ID, state, note)
	return err
}

// AddClaim records a complaint.
func AddClaim(ctx context.Context, c *ops.Call, in ClaimAddIn) (WarrantySaved, error) {
	problem := strings.TrimSpace(in.Problem)
	if problem == "" {
		return WarrantySaved{}, domain.ErrInvalid.WithMessage(i18n.T("Popište závadu."))
	}
	opened, err := given(in.OpenedOn, "opened_on")
	if err != nil {
		return WarrantySaved{}, err
	}
	if opened == nil {
		today := recur.DateOf(c.Now, c.Location)
		opened = &today
	}
	o, err := core.LockWritable(ctx, c, KindWarranty, in.ID, 0)
	if err != nil {
		return WarrantySaved{}, err
	}
	var id int64
	if err := c.Tx.QueryRow(ctx, `INSERT INTO warranty_claims(warranty_id,opened_on,problem,state) VALUES($1,$2::text::date,$3,'open') RETURNING id`,
		o.ID, opened.String(), problem).Scan(&id); err != nil {
		return WarrantySaved{}, err
	}
	if err := step(ctx, c, id, "open", ""); err != nil {
		return WarrantySaved{}, err
	}
	if err := core.Update(ctx, c, &o, core.Change{}, "claim.opened", map[string]any{"claim": id}); err != nil {
		return WarrantySaved{}, err
	}
	return warrantySaved(ctx, c, o.ID)
}

// ClaimStepIn records what happened with a claim.
type ClaimStepIn struct {
	ID    string `json:"id" desc:"ID záruky."`
	Claim int64  `json:"claim_id,omitempty" desc:"ID reklamace; bez něj ta jediná neuzavřená."`
	State string `json:"state,omitempty" desc:"open, accepted (uznaná), rejected (zamítnutá), resolved (vyřízená). Bez něj jen poznámka." enum:"open,accepted,rejected,resolved"`
	Note  string `json:"note,omitempty" desc:"Co se stalo." max:"2000"`
}

// StepClaim adds to the history of a claim.
func StepClaim(ctx context.Context, c *ops.Call, in ClaimStepIn) (WarrantySaved, error) {
	o, err := core.LockWritable(ctx, c, KindWarranty, in.ID, 0)
	if err != nil {
		return WarrantySaved{}, err
	}
	all, err := claims(ctx, c, o.ID)
	if err != nil {
		return WarrantySaved{}, err
	}
	all = slices.DeleteFunc(all, func(cl Claim) bool {
		if in.Claim != 0 {
			return cl.ID != in.Claim
		}
		return cl.ClosedOn != nil
	})
	if len(all) != 1 {
		return WarrantySaved{}, domain.ErrInvalid.WithMessage(i18n.T("Určete reklamaci pomocí claim_id."))
	}
	cl := all[0]
	state := cl.State
	if in.State != "" {
		state = in.State
	}
	if in.State == "" && strings.TrimSpace(in.Note) == "" {
		return WarrantySaved{}, domain.ErrInvalid.WithMessage(i18n.T("Zadejte nový stav nebo poznámku."))
	}
	closed := str(cl.ClosedOn)
	if state == "rejected" || state == "resolved" {
		if closed == nil {
			today := recur.DateOf(c.Now, c.Location)
			closed = str(&today)
		}
	} else {
		closed = nil
	}
	if _, err := c.Tx.Exec(ctx, `UPDATE warranty_claims SET state=$2, closed_on=$3::text::date WHERE id=$1`, cl.ID, state, closed); err != nil {
		return WarrantySaved{}, err
	}
	if err := step(ctx, c, cl.ID, state, strings.TrimSpace(in.Note)); err != nil {
		return WarrantySaved{}, err
	}
	if err := core.Update(ctx, c, &o, core.Change{}, "claim."+state, map[string]any{"claim": cl.ID}); err != nil {
		return WarrantySaved{}, err
	}
	return warrantySaved(ctx, c, o.ID)
}

// ReplaceIn is the product that came instead of the claimed one.
type ReplaceIn struct {
	ID     string `json:"id" desc:"ID záruky původního výrobku."`
	Name   string `json:"name,omitempty" desc:"Náhradní výrobek, bez názvu stejný." max:"200"`
	Serial string `json:"serial,omitempty" desc:"Nové výrobní číslo." max:"100"`
	On     string `json:"replaced_on,omitempty" desc:"Den výměny, výchozí dnes." max:"10"`
	End
	Keep bool `json:"keep_end,omitempty" desc:"true jen když uživatel řekl, že platí původní konec záruky."`
}

// ReplaceProduct links a new product to the old one, which keeps its claims.
func ReplaceProduct(ctx context.Context, c *ops.Call, in ReplaceIn) (WarrantySaved, error) {
	o, err := core.LockWritable(ctx, c, KindWarranty, in.ID, 0)
	if err != nil {
		return WarrantySaved{}, err
	}
	old, err := oneWarranty(ctx, c, o.ID)
	if err != nil {
		return WarrantySaved{}, err
	}
	if old.Status == Replaced {
		return WarrantySaved{}, domain.ErrStateConflict.WithMessage(i18n.T("Tento výrobek už byl nahrazen."))
	}
	on, err := given(in.On, "replaced_on")
	if err != nil {
		return WarrantySaved{}, err
	}
	if on == nil {
		today := recur.DateOf(c.Now, c.Location)
		on = &today
	}
	w := old
	w.PurchasedOn, w.Serial = on, strings.TrimSpace(in.Serial)
	if !in.Keep {
		valid, question, err := in.End.date(on)
		if err != nil || question {
			return asked, err
		}
		w.ValidTo = valid
	}
	name := in.Name
	if strings.TrimSpace(name) == "" {
		name = old.Title
	}
	// The old record is out of the running before the new one is linked.
	created, err := insertWarranty(ctx, c, WarrantyCreateIn{Name: name, Space: old.Space}, w, o.ID)
	if err != nil {
		return WarrantySaved{}, err
	}
	if err := core.Update(ctx, c, &o, core.Change{}, "replaced", nil); err != nil {
		return WarrantySaved{}, err
	}
	if err := notify.Cancel(ctx, c, o.ID, ""); err != nil {
		return WarrantySaved{}, err
	}
	return warrantySaved(ctx, c, created.ID)
}

// WarrantyListIn narrows the warranties.
type WarrantyListIn struct {
	Query  string `json:"query,omitempty" desc:"Slova z názvu nebo obchodu." max:"200"`
	Ending int    `json:"ending_days,omitempty" desc:"Jen záruky, které do tolika dní skončí." min:"1" max:"3660"`
	All    bool   `json:"all,omitempty" desc:"Přidat nahrazené a vyřazené."`
}

// WarrantyList is a list of warranties.
type WarrantyList struct {
	Items []Warranty `json:"items"`
}

func (l WarrantyList) Text() string {
	if len(l.Items) == 0 {
		return i18n.T("Žádné záruky.")
	}
	lines := make([]string, len(l.Items))
	for i, w := range l.Items {
		lines[i] = w.line()
	}
	return strings.Join(lines, "\n")
}

// ListWarranties lists warranties, the nearest end first.
func ListWarranties(ctx context.Context, c *ops.Call, in WarrantyListIn) (WarrantyList, error) {
	list, err := warranties(ctx, c, `(@q='' OR position(lower(@q) in lower(o.title||' '||w.shop))>0)`, pgx.NamedArgs{"q": strings.TrimSpace(in.Query)})
	if err != nil {
		return WarrantyList{}, err
	}
	list = slices.DeleteFunc(list, func(w Warranty) bool {
		if in.Ending > 0 {
			return w.Status != Current || w.DaysLeft == nil || *w.DaysLeft < 0 || *w.DaysLeft > in.Ending
		}
		return !in.All && w.Status != Current
	})
	if list == nil {
		list = []Warranty{}
	}
	// Serial numbers are for the detail.
	for i := range list {
		list[i].Serial = ""
	}
	return WarrantyList{list}, nil
}

// TaskIn asks for a task about a warranty.
type TaskIn struct {
	ID  string `json:"id" desc:"ID záruky."`
	Due string `json:"due,omitempty" desc:"Termín RRRR-MM-DD, výchozí 14 dní před koncem záruky." max:"16"`
}

// Task makes one task about a warranty; asking again returns the open one.
func Task(ctx context.Context, c *ops.Call, in TaskIn) (todo.Todo, error) {
	if !c.May(ctx, "todo_create") {
		return todo.Todo{}, domain.ErrForbidden.WithMessage(i18n.T("Úkoly nejsou dostupné."))
	}
	o, err := core.LockWritable(ctx, c, KindWarranty, in.ID, 0)
	if err != nil {
		return todo.Todo{}, err
	}
	w, err := oneWarranty(ctx, c, o.ID)
	if err != nil {
		return todo.Todo{}, err
	}
	linked, err := core.Linked(ctx, c, o.ID, "about")
	if err != nil {
		return todo.Todo{}, err
	}
	for _, l := range linked {
		if l.Kind == todo.Kind {
			t, err := todo.Get(ctx, c, l.ID)
			if err != nil || t.Status == todo.Open {
				return t, err
			}
		}
	}
	due := in.Due
	if due == "" {
		if w.ValidTo == nil {
			return todo.Todo{}, domain.ErrInvalid.WithMessage(i18n.T("Konec záruky není známý, zadejte termín úkolu."))
		}
		day := w.ValidTo.AddDays(-14)
		if today := recur.DateOf(c.Now, c.Location); day.Before(today) {
			day = today
		}
		due = day.String()
	}
	// A task stays where it was made when the sharing is taken back, so the task
	// of a shared warranty names nothing: the link tells which one it is.
	title := []rune(i18n.T("Zkontrolovat před koncem záruky"))
	if w.SpaceKind == domain.SpacePrivate {
		title = []rune(string(title) + ": " + w.Title)
	}
	return todo.Create(ctx, c, todo.CreateIn{Title: string(title[:min(len(title), 300)]), Due: due, Space: o.Space, About: o.ID})
}
