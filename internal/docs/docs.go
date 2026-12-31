// Package docs keeps family documents and warranties: what holds until when,
// the notice deadlines, claims and replacements. Records are private unless
// shared on purpose, numbers are masked, and no date is ever assumed.
package docs

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"familyhub/internal/assets"
	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/recur"

	"github.com/jackc/pgx/v5"
)

const (
	Kind         = "document"
	KindWarranty = "warranty"
)

func init() {
	core.Register(
		core.Kind{Name: Kind, Module: domain.ModDocs, Label: i18n.T("Doklad"), Table: "documents", URL: "/docs/", Tool: "doc_get",
			Export: exportDocument},
		core.Kind{Name: KindWarranty, Module: domain.ModDocs, Label: i18n.T("Záruka"), Table: "warranties", URL: "/warranties/", Tool: "warranty_get"},
	)
}

// The export holds the number as the card does; the whole one is told by
// doc_number only, which the audit records.
func exportDocument(_ context.Context, _ *ops.Call, row map[string]any) {
	if n, ok := row["number"].(string); ok {
		row["number"] = mask(n)
	}
}

// Types of documents.
var Types = []string{"id", "contract", "insurance", "invoice", "inspection", "other"}

var TypeNames = map[string]string{"id": i18n.T("doklad"), "contract": i18n.T("smlouva"), "insurance": i18n.T("pojistka"), "invoice": i18n.T("faktura"),
	"inspection": i18n.T("revize"), "other": i18n.T("jiné")}

// Ref is another record the caller can see.
type Ref struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	URL   string `json:"url,omitempty"`
}

func ref(o core.Object) Ref { return Ref{o.ID, o.Title, core.KindOf(o.Kind).URL + o.ID} }

// load returns a record as a reference, nil when the caller cannot see it or
// has no right to read its kind.
func load(ctx context.Context, c *ops.Call, kind, id string) (*Ref, error) {
	if id == "" {
		return nil, nil
	}
	o, err := core.Load(ctx, c, kind, id)
	if err != nil {
		if domain.AsError(err).Code == domain.ErrNotFound.Code {
			return nil, nil
		}
		return nil, err
	}
	if !slices.Contains(core.Readable(ctx, c), o.Kind) {
		return nil, nil
	}
	r := ref(o)
	return &r, nil
}

// mask keeps the end of a number, enough to tell two of them apart.
func mask(s string) string {
	r := []rune(s)
	switch {
	case len(r) == 0:
		return ""
	case len(r) >= 8:
		return "•••• " + string(r[len(r)-4:])
	case len(r) >= 4:
		return "•••• " + string(r[len(r)-2:])
	}
	return "••••"
}

func czDate(d recur.Date) string { return d.In(time.UTC).Format(i18n.T("2. 1. 2006")) }

func date(s *string) *recur.Date {
	if s == nil {
		return nil
	}
	d, err := recur.ParseDate(*s)
	if err != nil {
		return nil
	}
	return &d
}

// given reads a date of a request; empty is none.
func given(s, field string) (*recur.Date, error) {
	if s = strings.TrimSpace(s); s == "" {
		return nil, nil
	}
	d, err := recur.ParseDate(s)
	if err != nil {
		return nil, domain.ErrInvalid.WithMessage(field + i18n.T(" napište jako RRRR-MM-DD."))
	}
	return &d, nil
}

func str(d *recur.Date) *string {
	if d == nil {
		return nil
	}
	s := d.String()
	return &s
}

func daysLeft(c *ops.Call, d *recur.Date) *int {
	if d == nil {
		return nil
	}
	n := int(d.In(time.UTC).Sub(recur.DateOf(c.Now, c.Location).In(time.UTC)).Hours() / 24)
	return &n
}

// leads cleans the chosen lead times, in days before a date.
func leads(list *[]int, fallback []int) ([]int, error) {
	if list == nil {
		return fallback, nil
	}
	out := []int{}
	for _, n := range *list {
		if n < 0 || n > 1000 {
			return nil, domain.ErrInvalid.WithMessage(i18n.T("Předstih je počet dní od 0 do 1000."))
		}
		out = append(out, n)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// remind plans exactly the reminders of the dates that are set. The keys do not
// hold the date, so a corrected date moves the same reminder.
func remind(ctx context.Context, c *ops.Call, kind, id, owner string, lead []int, dates map[string]*recur.Date) error {
	var plans []notify.Plan
	for name, d := range dates {
		if d == nil {
			continue
		}
		for _, n := range lead {
			day := d.AddDays(-n)
			at, err := recur.LocalTime(day, "09:00", c.Location)
			if err != nil {
				return err
			}
			plans = append(plans, notify.Plan{Recipient: owner, Key: fmt.Sprintf("%s-%d", name, n), At: at})
		}
	}
	return notify.Replace(ctx, c, id, kind, plans)
}

// about links a record with a person's thing: an ID of any record the caller
// sees, or the name of a car or appliance.
func about(ctx context.Context, c *ops.Call, id, target string) error {
	if _, err := c.Tx.Exec(ctx, `DELETE FROM object_links WHERE from_id=$1 AND relation='about'`, id); err != nil {
		return err
	}
	if target = strings.TrimSpace(target); target == "" {
		return nil
	}
	if !core.ValidID(target) {
		a, err := asset(ctx, c, target)
		if err != nil {
			return err
		}
		target = a.ID
	}
	return core.Link(ctx, c, id, target, "about")
}

// asset resolves a car or appliance; an unclear name is an error, so nothing is
// written with it.
func asset(ctx context.Context, c *ops.Call, name string) (assets.Asset, error) {
	if !c.May(ctx, "asset_get") {
		return assets.Asset{}, domain.ErrNotFound.WithMessage(i18n.T("Karta majetku není dostupná."))
	}
	a, q, err := assets.Resolve(ctx, c, name)
	if err == nil && q != nil {
		err = domain.ErrInvalid.WithMessage(q.Question + i18n.T(" (Nic jsem nezapsal.)"))
	}
	return a, err
}

// aboutID is the first visible record a record is about, empty when none.
func aboutID(ctx context.Context, c *ops.Call, id string) (string, error) {
	var target string
	err := c.Tx.QueryRow(ctx, `SELECT coalesce((SELECT l.to_id::text FROM object_links l JOIN objects o ON o.id=l.to_id
		WHERE l.from_id=@id AND l.relation='about' AND `+core.Visible("o")+` LIMIT 1),'')`,
		core.Args(c, pgx.NamedArgs{"id": id})).Scan(&target)
	return target, err
}

func aboutRef(ctx context.Context, c *ops.Call, id string) (*Ref, error) {
	target, err := aboutID(ctx, c, id)
	if err != nil {
		return nil, err
	}
	return load(ctx, c, "", target)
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
	if _, err := c.Tx.Exec(ctx, `DELETE FROM publications WHERE object_id=$1`, o.ID); err != nil {
		return err
	}
	o.SpaceID = a.Space.ID
	return nil
}
