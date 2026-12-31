package subs

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"familyhub/internal/agenda"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/recur"

	"github.com/jackc/pgx/v5"
)

var utcZone = time.UTC

func init() {
	notify.Register(Kind, notify.Source{Text: noticeText, Periods: true})
	notify.RegisterJob(notify.Job{Name: "subs.reminders", Next: notify.Every(6 * time.Hour), Run: replan})
	agenda.Register(agenda.Provider{Tool: "sub_list", Items: agendaItems})
}

// plan writes the reminders a subscription should have now: before the last day
// to cancel and before the end of a trial, and on that day. A paused or ended
// one has none; a planned end keeps those that come before it. Every deadline
// is its own occurrence, so the next one does not rewrite a due reminder.
func plan(ctx context.Context, c *ops.Call, s Sub) error {
	var plans []notify.Plan
	today := recur.DateOf(c.Now, c.Location)
	// Due after the last change of the record: it was wanted then, so what the
	// Hub did not plan in time (an outage) is made up.
	put := func(p notify.Plan) {
		p.CatchUp = p.At.After(s.UpdatedAt)
		plans = append(plans, p)
	}
	add := func(name string, d recur.Date) {
		p := notify.Plan{Recipient: s.OwnerID, Occurrence: d.String(), Key: name, At: morning(d.AddDays(-s.RemindDays), c.Location)}
		put(p)
		if s.RemindDays > 0 {
			p.Key, p.At = name+" day", morning(d, c.Location)
			put(p)
		}
	}
	if s.Status == Active {
		// Also those of the last days, to make up what was missed.
		for _, d := range s.deadlines(today, 7) {
			add("cancel", d)
		}
		if s.InTrial && (s.ended.IsZero() || s.TrialEnd.Before(s.ended)) {
			add("trial", *s.TrialEnd)
		}
	}
	return notify.Replace(ctx, c, s.ID, Kind, plans)
}

// replan moves the reminders on to the following period. It is the Hub's own
// work, so it reads every subscription; who may read the text is decided when
// the reminder is sent.
func replan(ctx context.Context, c *ops.Call) error {
	// Planning anew while off would cancel what waits to be told after.
	if !c.ModuleOn(ctx, domain.ModSubs) {
		return nil
	}
	rows, err := c.Tx.Query(ctx, `SELECT `+columns+from+` WHERE o.deleted_at IS NULL
		AND (s.ended_on IS NULL OR s.ended_on >= $1::text::date) FOR UPDATE OF o`, recur.DateOf(c.Now, c.Location).String())
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Sub, error) { return scan(c, r) })
	if err != nil {
		return err
	}
	for _, s := range list {
		if err := plan(ctx, c, s); err != nil {
			return err
		}
	}
	return nil
}

// noticeText runs as the recipient, so a right taken away silences the reminder.
func noticeText(ctx context.Context, c *ops.Call, n notify.Notice) (notify.Message, bool, error) {
	s, err := Get(ctx, c, n.ObjectID)
	if err != nil && domain.AsError(err).Code == domain.ErrNotFound.Code {
		return notify.Message{}, false, nil
	}
	if err != nil {
		return notify.Message{}, false, err
	}
	// The reminder speaks of its own deadline, not of the one that follows it.
	d, err := recur.ParseDate(n.Occurrence)
	if err != nil || s.Status != Active {
		return notify.Message{}, false, nil
	}
	var body string
	var charged recur.Date
	var ok bool
	switch {
	case strings.HasPrefix(n.Key, "cancel") && s.cancelDays != nil:
		body = i18n.T("Poslední den pro zrušení: ") + Day(d) + "."
		charged, ok = s.next(d.AddDays(*s.cancelDays))
		if ok && charged != d.AddDays(*s.cancelDays) {
			return notify.Message{}, false, nil // the terms changed since
		}
	case strings.HasPrefix(n.Key, "trial") && s.TrialEnd != nil && *s.TrialEnd == d:
		body = i18n.T("Zkušební období končí ") + Day(d) + "."
		charged, ok = s.next(d)
	default:
		return notify.Message{}, false, nil
	}
	if ok {
		p := s.priceOn(charged)
		body += fmt.Sprintf(i18n.T(" Platba %s: %s."), Day(charged), Money(float64(p.Minor)/100, p.Currency))
	}
	return notify.Message{Title: s.Title, Body: body, URL: agenda.URLOf(Kind, s.ID),
		Public: s.SpaceKind == domain.SpaceFamily && !s.Quiet}, true, nil
}

func agendaItems(ctx context.Context, c *ops.Call, p agenda.Period) ([]agenda.Item, error) {
	list, err := query(ctx, c, `true`, nil)
	if err != nil {
		return nil, err
	}
	today := recur.DateOf(c.Now, c.Location)
	var out []agenda.Item
	for _, s := range list {
		if s.Status != Active {
			continue
		}
		// On today's agenda a deadline shows as early as its reminder does.
		to := p.To
		if !today.Before(p.From) && today.Before(p.To) {
			if soon := today.AddDays(s.RemindDays + 1); soon.After(to) {
				to = soon
			}
		}
		add := func(d recur.Date, what string) {
			if !d.Before(p.From) && d.Before(to) {
				out = append(out, agenda.Item{ID: s.ID, Kind: Kind, Space: s.Space, Title: s.Title + ": " + what, Date: d,
					Version: s.Version, URL: agenda.URLOf(Kind, s.ID), Section: agenda.Notices})
			}
		}
		if s.CancelBy != nil {
			add(*s.CancelBy, i18n.T("poslední den pro zrušení"))
		}
		if s.InTrial && (s.ended.IsZero() || s.TrialEnd.Before(s.ended)) {
			add(*s.TrialEnd, i18n.T("konec zkušebního období"))
		}
	}
	return out, nil
}

// ListIn narrows the list.
type ListIn struct {
	Space    string `json:"space,omitempty" desc:"Jen tento prostor (slug z whoami)."`
	Category string `json:"category,omitempty" desc:"Jen tento druh." enum:"family,ai,hosting,domain,other"`
	Status   string `json:"status,omitempty" desc:"Výchozí current = běžící a pozastavené." enum:"current,active,paused,ended,all"`
}

// List has the subscriptions and what the running ones of them cost.
type List struct {
	Items       []Sub        `json:"items"`
	Equivalents []Equivalent `json:"equivalents"` // by currency, of the items that run now
}

func (l List) Text() string {
	if len(l.Items) == 0 {
		return i18n.T("Žádná předplatná.")
	}
	var b strings.Builder
	for _, s := range l.Items {
		fmt.Fprintf(&b, "%s: %s %s", s.Title, Money(s.Amount, s.Currency), s.PeriodText)
		if s.NextPayment != nil {
			b.WriteString(i18n.T(", další ") + Day(*s.NextPayment))
		}
		b.WriteString("\n")
	}
	for _, e := range l.Equivalents {
		fmt.Fprintf(&b, i18n.T("Přepočet: měsíčně %s, ročně %s.\n"), Money(e.Monthly, e.Currency), Money(e.Yearly, e.Currency))
	}
	return strings.TrimRight(b.String(), "\n")
}

func filtered(ctx context.Context, c *ops.Call, space, category string) ([]Sub, error) {
	where, args := []string{"true"}, pgx.NamedArgs{}
	if space != "" {
		a, err := c.ID.ResolveSpace(space)
		if err != nil || a.Space.Kind == domain.SpaceWork {
			return nil, domain.ErrNotFound.WithMessage(i18n.T("Takový prostor neexistuje nebo k němu nemáte přístup."))
		}
		where, args["space"] = append(where, `o.space_id=@space`), a.Space.ID
	}
	if category != "" {
		where, args["category"] = append(where, `s.category=@category`), category
	}
	return query(ctx, c, strings.Join(where, " AND "), args)
}

// Find lists the subscriptions the caller can see.
func Find(ctx context.Context, c *ops.Call, in ListIn) (List, error) {
	all, err := filtered(ctx, c, in.Space, in.Category)
	if err != nil {
		return List{}, err
	}
	items := slices.DeleteFunc(all, func(s Sub) bool {
		switch in.Status {
		case "", "current":
			return s.Status == Ended
		case "all":
			return false
		}
		return s.Status != in.Status
	})
	return List{Items: items, Equivalents: equivalents(items)}, nil
}

// CalendarIn is the period of the payment calendar.
type CalendarIn struct {
	From     string `json:"from,omitempty" desc:"První den RRRR-MM-DD, výchozí dnes." max:"10"`
	To       string `json:"to,omitempty" desc:"Poslední den RRRR-MM-DD, výchozí za rok; nejvýš tři roky od from." max:"10"`
	Space    string `json:"space,omitempty" desc:"Jen tento prostor."`
	Category string `json:"category,omitempty" desc:"Jen tento druh." enum:"family,ai,hosting,domain,other"`
}

// Payment is one charge on one day.
type Payment struct {
	Date      recur.Date `json:"date"`
	ID        string     `json:"id"`
	Service   string     `json:"service"`
	Space     string     `json:"space"`
	Amount    float64    `json:"amount"`
	Currency  string     `json:"currency"`
	AutoRenew bool       `json:"auto_renew"`
}

// Total is what the listed payments of one currency add up to.
type Total struct {
	Currency string  `json:"currency"`
	Amount   float64 `json:"amount"`
}

// Calendar has the real payments of a period and, apart from them, the monthly
// and yearly equivalents.
type Calendar struct {
	From        recur.Date   `json:"from"`
	To          recur.Date   `json:"to"`
	Payments    []Payment    `json:"payments"`
	Totals      []Total      `json:"totals"`
	Equivalents []Equivalent `json:"equivalents"`
}

func (k Calendar) Text() string {
	if len(k.Payments) == 0 {
		return i18n.T("V tomto období žádné platby.")
	}
	var b strings.Builder
	for _, p := range k.Payments {
		fmt.Fprintf(&b, "%s %s %s\n", Day(p.Date), p.Service, Money(p.Amount, p.Currency))
	}
	for _, t := range k.Totals {
		fmt.Fprintf(&b, i18n.T("Celkem za období: %s.\n"), Money(t.Amount, t.Currency))
	}
	return strings.TrimRight(b.String(), "\n")
}

// Payments is the calendar of what the caller can see.
func Payments(ctx context.Context, c *ops.Call, in CalendarIn) (Calendar, error) {
	k := Calendar{From: recur.DateOf(c.Now, c.Location), Payments: []Payment{}, Totals: []Total{}}
	var err error
	if in.From != "" {
		if k.From, err = day(in.From, "from"); err != nil {
			return k, err
		}
	}
	k.To = recur.Interval{Years: 1}.Next(k.From).AddDays(-1)
	if in.To != "" {
		if k.To, err = day(in.To, "to"); err != nil {
			return k, err
		}
	}
	if k.To.Before(k.From) || k.To.After(recur.Interval{Years: 3}.Next(k.From)) {
		return k, domain.ErrInvalid.WithMessage(i18n.T("Konec období musí být po začátku a nejvýš o tři roky později."))
	}
	list, err := filtered(ctx, c, in.Space, in.Category)
	if err != nil {
		return k, err
	}
	sums := map[string]int64{}
	for _, s := range list {
		for _, d := range s.between(k.From, k.To) {
			p := s.priceOn(d)
			k.Payments = append(k.Payments, Payment{d, s.ID, s.Title, s.Space, float64(p.Minor) / 100, p.Currency, s.AutoRenew})
			sums[p.Currency] += p.Minor
			if len(k.Payments) > 2000 {
				return k, domain.ErrTooLarge.WithMessage(i18n.T("Plateb je příliš mnoho, zvolte kratší období."))
			}
		}
	}
	slices.SortStableFunc(k.Payments, func(a, b Payment) int { return a.Date.Compare(b.Date) })
	for cur, sum := range sums {
		k.Totals = append(k.Totals, Total{cur, float64(sum) / 100})
	}
	slices.SortFunc(k.Totals, func(a, b Total) int { return strings.Compare(a.Currency, b.Currency) })
	k.Equivalents = equivalents(list)
	return k, nil
}

type idIn struct {
	ID string `json:"id" desc:"ID předplatného."`
}

// Ops of the module.
func Ops() []ops.Op {
	m := func(name, title, route string, kind ops.Kind, who []domain.Profile, desc string) ops.Meta {
		return ops.Meta{Name: name, Title: title, Route: route, Module: domain.ModSubs, Kind: kind, Profiles: who, Description: desc}
	}
	return []ops.Op{
		ops.Define(m("sub_create", i18n.T("Přidat předplatné"), "POST /v1/subscriptions", ops.Create, ops.Adults,
			i18n.T("Zapíše opakovanou platbu: službu, částku, měnu, periodu a další platbu, případně zkušební období a poslední den pro zrušení. Bez space je soukromá. Nic neplatí ani neruší. NEPOUŽÍVEJ pro jednorázový nákup, fakturu k dokladu ani firemní náklady.")), Create),
		ops.Define(m("sub_get", i18n.T("Detail předplatného"), "GET /v1/subscriptions/{id}", ops.Read, ops.AllUse,
			i18n.T("Jedno předplatné podle ID, s historií cen a verzí.")),
			func(ctx context.Context, c *ops.Call, in idIn) (Sub, error) { return Get(ctx, c, in.ID) }),
		ops.Define(m("sub_list", i18n.T("Předplatná"), "GET /v1/subscriptions", ops.Read, ops.AllUse,
			i18n.T("Co platíme a za kolik: seznam služeb a měsíční a roční přepočet zvlášť po měnách. Různé měny nesčítej. Na „kdy co zaplatíme“ použij sub_calendar.")), Find),
		ops.Define(m("sub_calendar", i18n.T("Kalendář plateb"), "GET /v1/payment-calendar", ops.Read, ops.AllUse,
			i18n.T("Skutečné platby s daty a částkami za období, součty po měnách a zvlášť přepočet na měsíc a rok.")), Payments),
		ops.Define(m("sub_update", i18n.T("Upravit předplatné"), "PATCH /v1/subscriptions/{id}", ops.Change, ops.Adults,
			i18n.T("Změní údaje, například posune datum platby nebo posledního dne pro zrušení; upozornění se přeplánují. Na změnu ceny použij sub_price_change.")), Update),
		ops.Define(m("sub_price_change", i18n.T("Změnit cenu od data"), "POST /v1/subscriptions/{id}/price", ops.Change, ops.Adults,
			i18n.T("Nová cena od daného dne. Starší platby zůstanou za původní cenu.")), ChangePrice),
		ops.Define(m("sub_pause", i18n.T("Pozastavit předplatné"), "POST /v1/subscriptions/{id}/pause", ops.Change, ops.Adults,
			i18n.T("Od daného dne nepočítá platby ani neupozorňuje. U poskytovatele nic nemění.")), Pause),
		ops.Define(m("sub_resume", i18n.T("Obnovit předplatné"), "POST /v1/subscriptions/{id}/resume", ops.Change, ops.Adults,
			i18n.T("Ukončí pozastavení, případně vezme zpět ukončení.")), Resume),
		ops.Define(m("sub_end", i18n.T("Ukončit předplatné"), "POST /v1/subscriptions/{id}/end", ops.Change, ops.Adults,
			i18n.T("Zapíše, že předplatné končí, a zruší upozornění. Službu u poskytovatele neruší, to udělá člověk sám.")), End),
	}
}
