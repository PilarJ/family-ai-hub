package web

import (
	"crypto/rand"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
	"familyhub/internal/recur"
	"familyhub/internal/subs"
)

func init() {
	registerModule(webModule{
		Key: domain.ModSubs, Href: "/subs", Label: i18n.T("Předplatná"), Tool: "sub_list", Order: 120,
		Pages: []string{"subs_list", "subs_one"},
		Routes: func(u *UI, on func(string, handler)) {
			on("GET /subs", u.subsList)
			on("POST /subs", u.subsCreate)
			on("GET /subs/{id}", u.subsOne)
			on("POST /subs/{id}", u.subsUpdate)
			on("POST /subs/{id}/price", u.subsPrice)
			on("POST /subs/{id}/pause", u.subsState("sub_pause"))
			on("POST /subs/{id}/resume", u.subsState("sub_resume"))
			on("POST /subs/{id}/end", u.subsState("sub_end"))
		},
		Today: subsToday,
	})
}

// subsWords formats what the templates of this module show.
type subsWords struct{}

func (subsWords) Money(amount float64, currency string) string { return subs.Money(amount, currency) }
func (subsWords) Date(d recur.Date) string                     { return subs.Day(d) }
func (subsWords) Day(d *recur.Date) string {
	if d == nil {
		return ""
	}
	return subs.Day(*d)
}

func (subsWords) CategoryName(key string) string {
	for _, c := range subs.Categories {
		if c.Key == key {
			return c.Name
		}
	}
	return key
}

// familySpaces are the spaces a person may put a record of a module into, their
// own private one first. The company is never one of them.
func familySpaces(id *domain.Identity) []domain.Space {
	var out []domain.Space
	for _, a := range id.Access {
		if a.CanWrite() && a.Space.Kind != domain.SpaceWork {
			out = append(out, a.Space)
		}
	}
	slices.SortStableFunc(out, func(a, b domain.Space) int {
		if (a.Kind == domain.SpacePrivate) == (b.Kind == domain.SpacePrivate) {
			return strings.Compare(a.Name, b.Name)
		}
		if a.Kind == domain.SpacePrivate {
			return -1
		}
		return 1
	})
	return out
}

// formKey makes a form that is sent twice create one record.
func formKey() string { return rand.Text() }

// formAmount reads an amount written the Czech way.
func formAmount(s string) (float64, error) {
	s = strings.ReplaceAll(strings.Join(strings.Fields(s), ""), ",", ".")
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v != v || v < 0 || v > 1e8 {
		return 0, domain.ErrInvalid.WithMessage(i18n.T("Částku napište číslem, například 199,90."))
	}
	return v, nil
}

type subsListView struct {
	subsWords
	List       subs.List
	Calendar   subs.Calendar
	Ended      bool
	Spaces     []domain.Space
	Categories any
	Periods    any
	CanWrite   bool
	Key        string
}

func (u *UI) subsList(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	v := subsListView{Ended: r.URL.Query().Get("ended") == "1", Spaces: familySpaces(id), Categories: subs.Categories,
		Periods: subs.Periods, CanWrite: u.cfg.Modules.May(r.Context(), id, "sub_create"), Key: formKey()}
	status := "current"
	if v.Ended {
		status = "ended"
	}
	var err error
	if v.List, err = ops.Run[subs.List](r.Context(), u.cfg.Modules, id, "sub_list", subs.ListIn{Status: status}); err == nil {
		v.Calendar, err = ops.Run[subs.Calendar](r.Context(), u.cfg.Modules, id, "sub_calendar", subs.CalendarIn{})
	}
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.render(w, r, id, http.StatusOK, "subs_list", i18n.T("Předplatná"), domain.ModSubs, v)
}

func (u *UI) subsCreate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	f := r.PostFormValue
	amount, err := formAmount(f("amount"))
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	auto := f("auto_renew") != ""
	in := map[string]any{"service": f("service"), "amount": amount, "currency": f("currency"), "period": f("period"),
		"next_payment": f("next_payment"), "space": f("space"), "category": f("category"), "auto_renew": auto,
		"trial_end": f("trial_end"), "cancel_by": f("cancel_by"), "manage_url": f("manage_url"), "note": f("note"),
		"request_id": f("request_id")}
	s, err := ops.Run[subs.Sub](r.Context(), u.cfg.Modules, id, "sub_create", in)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, "/subs/"+url.PathEscape(s.ID)+"?msg=saved")
}

type subsOneView struct {
	subsWords
	S          subs.Sub
	People     []core.Person
	Categories any
	Periods    any
	Next       []subs.Payment
	// OwnerListed says that the one who looks after it can be chosen again.
	OwnerListed bool
}

func (u *UI) subsOne(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	v := subsOneView{Categories: subs.Categories, Periods: subs.Periods}
	err := u.cfg.Modules.Within(r.Context(), id, "sub_get", "", ops.Read, func(c *ops.Call) (err error) {
		if v.S, err = subs.Get(r.Context(), c, r.PathValue("id")); err != nil {
			return err
		}
		if v.S.Writable {
			v.People, err = core.Readers(r.Context(), c, v.S.SpaceID)
			v.OwnerListed = slices.ContainsFunc(v.People, func(p core.Person) bool { return p.ID == v.S.OwnerID })
		}
		return err
	})
	if err == nil {
		var k subs.Calendar
		k, err = ops.Run[subs.Calendar](r.Context(), u.cfg.Modules, id, "sub_calendar", subs.CalendarIn{})
		for _, p := range k.Payments {
			if p.ID == v.S.ID && len(v.Next) < 12 {
				v.Next = append(v.Next, p)
			}
		}
	}
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.render(w, r, id, http.StatusOK, "subs_one", v.S.Title, domain.ModSubs, v)
}

// subsDone runs a change and returns to the subscription.
func (u *UI) subsDone(w http.ResponseWriter, r *http.Request, id *domain.Identity, op string, in map[string]any) {
	in["id"], in["version"] = r.PathValue("id"), formVersion(r)
	if _, err := ops.Run[subs.Sub](r.Context(), u.cfg.Modules, id, op, in); err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, "/subs/"+url.PathEscape(r.PathValue("id"))+"?msg=saved")
}

func (u *UI) subsUpdate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	f := r.PostFormValue
	remind, err := strconv.Atoi(f("remind_days"))
	if err != nil {
		u.fail(w, r, id, domain.ErrInvalid.WithMessage(i18n.T("Počet dní napište číslem.")))
		return
	}
	in := map[string]any{"service": f("service"), "category": f("category"), "period": f("period"),
		"auto_renew": f("auto_renew") != "", "trial_end": f("trial_end"), "remind_days": remind,
		"manage_url": f("manage_url"), "note": f("note"), "quiet": f("quiet") != ""}
	// These two are computed for the day of looking. They are sent only when the
	// person changed them: by now they may be others, and while nothing is to be
	// paid there is nothing to show, which is not a wish to forget them.
	for _, name := range []string{"next_payment", "cancel_by"} {
		if f(name) != f(name+"_was") {
			in[name] = f(name)
		}
	}
	if f("cancel_off") != "" {
		in["cancel_by"] = ""
	}
	// Sent only when another one was chosen: names on the screen may repeat.
	if owner := f("owner"); owner != f("owner_was") {
		in["owner"] = owner
	}
	s, err := ops.Run[subs.Sub](r.Context(), u.cfg.Modules, id, "sub_get", map[string]any{"id": r.PathValue("id")})
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	onlyChanged(r, in, map[string]string{"service": oneLine(s.Title), "manage_url": oneLine(s.URL), "note": s.Note})
	u.subsDone(w, r, id, "sub_update", in)
}

func (u *UI) subsPrice(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	amount, err := formAmount(r.PostFormValue("amount"))
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.subsDone(w, r, id, "sub_price_change", map[string]any{"amount": amount, "from": r.PostFormValue("from")})
}

func (u *UI) subsState(op string) handler {
	return func(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
		u.subsDone(w, r, id, op, map[string]any{"on": r.PostFormValue("on")})
	}
}

// subsToday shows the deadlines of two weeks and the payments of one.
func subsToday(u *UI, r *http.Request, id *domain.Identity) (*todayCard, error) {
	l, err := ops.Run[subs.List](r.Context(), u.cfg.Modules, id, "sub_list", subs.ListIn{})
	if err != nil {
		return nil, err
	}
	today := recur.DateOf(u.cfg.Modules.Env.Now(), u.cfg.Modules.Location)
	card := &todayCard{Title: i18n.T("Předplatná"), Href: "/subs"}
	for _, s := range l.Items {
		if s.Status != subs.Active {
			continue
		}
		add := func(d *recur.Date, days int, text, tone string) {
			if d != nil && !d.After(today.AddDays(days)) {
				card.Items = append(card.Items, todayItem{Text: s.Title + ": " + text + " " + subs.Day(*d), Href: "/subs/" + s.ID, Tone: tone})
			}
		}
		add(s.CancelBy, 14, i18n.T("zrušit nejpozději"), "warn")
		if s.InTrial {
			add(s.TrialEnd, 14, i18n.T("zkušební období do"), "warn")
		}
		add(s.NextPayment, 7, i18n.T("platba ")+subs.Money(s.Amount, s.Currency), "")
	}
	if len(card.Items) == 0 {
		return nil, nil
	}
	return card, nil
}
