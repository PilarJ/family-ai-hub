package subs_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"familyhub/internal/agenda"
	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/subs"
)

var (
	ctx     = context.Background()
	catalog = ops.NewCatalog(core.Ops(), agenda.Ops(), notify.Ops(), subs.Ops())
)

type args = famtest.Args

func tick(w *famtest.World) {
	w.T.Helper()
	w.Must((&notify.Worker{Runner: w.Runner}).Tick(ctx))
}

// inbox lists the reminders that were delivered to a person.
func inbox(w *famtest.World, who string) []string {
	w.T.Helper()
	var out []string
	for _, n := range famtest.Do[notify.Inbox](w, who, "notice_list", nil).Items {
		if n.State == "sent" {
			out = append(out, n.Title+" | "+n.Body)
		}
	}
	return out
}

func dates(k subs.Calendar) (out []string) {
	for _, p := range k.Payments {
		out = append(out, p.Date.String()+" "+subs.Money(p.Amount, p.Currency))
	}
	return out
}

func TestYearlyOn29February(t *testing.T) {
	w := famtest.New(t, catalog)
	s := famtest.Do[subs.Sub](w, "adam", "sub_create", args{"service": "Doména example.cz", "amount": 250.5,
		"period": "yearly", "next_payment": "2028-02-29", "category": "domain"})
	if s.Visibility != "jen vy" || s.NextPayment.String() != "2028-02-29" {
		t.Fatalf("%+v", s)
	}
	k := famtest.Do[subs.Calendar](w, "adam", "sub_calendar", args{"from": "2029-01-01", "to": "2031-12-31"})
	want := []string{"2029-02-28 250,50 CZK", "2030-02-28 250,50 CZK", "2031-02-28 250,50 CZK"}
	if !slices.Equal(dates(k), want) {
		t.Errorf("%v", dates(k))
	}
	// Saving the shown day back keeps the 29th for the next leap year.
	w.SetClock("2028-03-01 10:00")
	s = famtest.Do[subs.Sub](w, "adam", "sub_update", args{"id": s.ID, "next_payment": "2029-02-28", "note": "x"})
	k = famtest.Do[subs.Calendar](w, "adam", "sub_calendar", args{"from": "2032-01-01", "to": "2032-12-31"})
	if !slices.Equal(dates(k), []string{"2032-02-29 250,50 CZK"}) {
		t.Errorf("%v", dates(k))
	}
}

func TestPriceChangeAndCurrencies(t *testing.T) {
	w := famtest.New(t, catalog)
	a := famtest.Do[subs.Sub](w, "adam", "sub_create", args{"service": "Hudba", "amount": 169, "period": "monthly",
		"next_payment": "2027-01-31", "space": "family"})
	famtest.Do[subs.Sub](w, "adam", "sub_create", args{"service": "Server", "amount": 10, "currency": "eur", "period": "quarterly",
		"next_payment": "2027-01-15", "space": "family", "category": "hosting"})
	famtest.Do[subs.Sub](w, "adam", "sub_price_change", args{"id": a.ID, "amount": 199, "from": "2027-03-01"})
	k := famtest.Do[subs.Calendar](w, "bara", "sub_calendar", args{"from": "2027-01-01", "to": "2027-04-30"})
	want := []string{"2027-01-15 10 EUR", "2027-01-31 169 CZK", "2027-02-28 169 CZK", "2027-03-31 199 CZK",
		"2027-04-15 10 EUR", "2027-04-30 199 CZK"}
	if !slices.Equal(dates(k), want) {
		t.Errorf("%v", dates(k))
	}
	if !slices.Equal(k.Totals, []subs.Total{{Currency: "CZK", Amount: 736}, {Currency: "EUR", Amount: 20}}) {
		t.Errorf("totals %+v", k.Totals)
	}
	// Today the old price still counts.
	if !slices.Equal(k.Equivalents, []subs.Equivalent{{Currency: "CZK", Monthly: 169, Yearly: 2028}, {Currency: "EUR", Monthly: 3.33, Yearly: 40}}) {
		t.Errorf("equivalents %+v", k.Equivalents)
	}
}

func TestPauseResumeEnd(t *testing.T) {
	w := famtest.New(t, catalog)
	s := famtest.Do[subs.Sub](w, "adam", "sub_create", args{"service": "Posilovna", "amount": 900, "period": "monthly", "next_payment": "2027-01-10"})
	famtest.Do[subs.Sub](w, "adam", "sub_pause", args{"id": s.ID, "on": "2027-02-01"})
	w.Refused("adam", "sub_pause", args{"id": s.ID, "on": "2027-03-01"}, domain.ErrStateConflict)
	cal := args{"from": "2027-01-01", "to": "2027-06-30"}
	if got := dates(famtest.Do[subs.Calendar](w, "adam", "sub_calendar", cal)); len(got) != 1 {
		t.Errorf("paused: %v", got)
	}
	famtest.Do[subs.Sub](w, "adam", "sub_resume", args{"id": s.ID, "on": "2027-04-01"})
	famtest.Do[subs.Sub](w, "adam", "sub_end", args{"id": s.ID, "on": "2027-05-10"})
	got := dates(famtest.Do[subs.Calendar](w, "adam", "sub_calendar", cal))
	if !slices.Equal(got, []string{"2027-01-10 900 CZK", "2027-04-10 900 CZK"}) {
		t.Errorf("%v", got)
	}
	w.SetClock("2027-06-01 10:00")
	if l := famtest.Do[subs.List](w, "adam", "sub_list", nil); len(l.Items) != 0 || len(l.Equivalents) != 0 {
		t.Errorf("an ended one is listed: %+v", l)
	}
	if l := famtest.Do[subs.List](w, "adam", "sub_list", args{"status": "ended"}); len(l.Items) != 1 {
		t.Errorf("ended: %+v", l)
	}
}

func TestTrialAndItsEnd(t *testing.T) {
	w := famtest.New(t, catalog)
	s := famtest.Do[subs.Sub](w, "adam", "sub_create", args{"service": "Asistent", "amount": 20, "currency": "USD",
		"period": "monthly", "trial_end": "2027-01-15", "category": "ai"})
	if !s.InTrial || s.NextPayment.String() != "2027-01-16" {
		t.Fatalf("%+v", s)
	}
	w.SetClock("2027-01-08 09:01")
	tick(w)
	if got := inbox(w, "adam"); len(got) != 1 || !strings.Contains(got[0], "Zkušební období končí 15. 1. 2027") {
		t.Fatalf("%v", got)
	}
	w.SetClock("2027-01-15 09:01")
	tick(w)
	tick(w)
	if got := inbox(w, "adam"); len(got) != 2 {
		t.Fatalf("%v", got)
	}
	w.SetClock("2027-01-20 12:00")
	tick(w)
	s = famtest.Do[subs.Sub](w, "adam", "sub_get", args{"id": s.ID})
	if s.InTrial || s.NextPayment.String() != "2027-02-16" || len(inbox(w, "adam")) != 2 {
		t.Errorf("after the trial: %+v %v", s, inbox(w, "adam"))
	}
}

func TestDeadlineMovesAndRepeats(t *testing.T) {
	w := famtest.New(t, catalog)
	s := famtest.Do[subs.Sub](w, "adam", "sub_create", args{"service": "Pojištění telefonu", "amount": 1200, "period": "yearly",
		"next_payment": "2027-02-01", "cancel_by": "2027-01-20", "remind_days": 5, "space": "family", "owner": "bara"})
	if s.Owner != "Bára" || s.CancelBy.String() != "2027-01-20" {
		t.Fatalf("%+v", s)
	}
	s = famtest.Do[subs.Sub](w, "adam", "sub_update", args{"id": s.ID, "next_payment": "2027-03-01"})
	if s.CancelBy.String() != "2027-02-17" {
		t.Fatalf("the distance to the payment stays: %s", s.CancelBy)
	}
	s = famtest.Do[subs.Sub](w, "adam", "sub_update", args{"id": s.ID, "cancel_by": "2027-02-10"})
	w.SetClock("2027-01-15 09:01") // the time of the replaced plan
	tick(w)
	if got := inbox(w, "bara"); len(got) != 0 {
		t.Fatalf("the old date still rings: %v", got)
	}
	w.SetClock("2027-02-05 09:01")
	tick(w)
	if got := inbox(w, "bara"); len(got) != 1 || !strings.Contains(got[0], "10. 2. 2027") {
		t.Fatalf("%v", got)
	}
	if len(inbox(w, "adam")) != 0 {
		t.Error("only the owner is reminded")
	}
	// The daily work of the Hub plans the following year.
	w.SetClock("2027-03-15 12:00")
	tick(w)
	before := len(inbox(w, "bara"))
	w.SetClock("2028-02-06 09:01")
	tick(w)
	tick(w)
	got := inbox(w, "bara")
	if len(got) != before+1 || !strings.Contains(strings.Join(got, ";"), "11. 2. 2028") {
		t.Fatalf("next year: %v", got)
	}
	// Ending takes the reminders away.
	famtest.Do[subs.Sub](w, "adam", "sub_end", args{"id": s.ID})
	var waiting int
	w.Must(w.Pool.QueryRow(ctx, `SELECT count(*) FROM notices WHERE state='planned'`).Scan(&waiting))
	if waiting != 0 {
		t.Errorf("%d reminders wait", waiting)
	}
}

func TestPrivateStaysPrivate(t *testing.T) {
	w := famtest.New(t, catalog)
	secret := famtest.Do[subs.Sub](w, "adam", "sub_create", args{"service": "Tajný dárek", "amount": 500, "period": "monthly",
		"next_payment": "2027-01-02", "cancel_by": "2027-01-01"})
	famtest.Do[subs.Sub](w, "adam", "sub_create", args{"service": "Televize", "amount": 100, "period": "monthly",
		"next_payment": "2027-01-03", "space": "family", "cancel_by": "2027-01-02"})
	famtest.Do[subs.Sub](w, "adam", "sub_create", args{"service": "Tichá", "amount": 7, "period": "monthly",
		"next_payment": "2027-01-04", "space": "family", "quiet": true})
	w.Publish("panel", domain.ModSubs)
	for _, who := range []string{"panel", "bara", "dite", "cizi", "hlas"} {
		l := famtest.Do[subs.List](w, who, "sub_list", nil)
		k := famtest.Do[subs.Calendar](w, who, "sub_calendar", args{"to": "2027-01-31"})
		day := famtest.Do[agenda.Day](w, who, "agenda_get", args{"days": 7})
		raw, err := json.Marshal([]any{l, k, day})
		w.Must(err)
		if strings.Contains(string(raw), "Tajný") {
			t.Errorf("%s sees a private service: %s", who, raw)
		}
		want := map[string]float64{"panel": 100, "bara": 107, "dite": 107}[who]
		var got float64
		for _, e := range l.Equivalents {
			got += e.Monthly
		}
		var sum float64
		for _, x := range k.Totals {
			sum += x.Amount
		}
		if got != want || sum != want {
			t.Errorf("%s: equivalent %v, payments %v, want %v", who, got, sum, want)
		}
		w.Refused(who, "sub_get", args{"id": secret.ID}, domain.ErrNotFound)
	}
	for _, who := range []string{"dite", "cizi", "panel", "hlas"} {
		_, err := famtest.Try[subs.Sub](w, who, "sub_end", args{"id": secret.ID})
		if err == nil {
			t.Errorf("%s ended it", who)
		}
	}
	if day := famtest.Do[agenda.Day](w, "adam", "agenda_get", nil); len(day.Notices) != 2 {
		t.Errorf("owner's notices: %+v", day.Notices)
	}
	w.Refused("adam", "sub_list", args{"space": "work"}, domain.ErrNotFound)
}

func TestInputAndRepeatedRequests(t *testing.T) {
	w := famtest.New(t, catalog)
	base := func(extra args) args {
		a := args{"service": "X", "amount": 1, "period": "monthly", "next_payment": "2027-01-01"}
		for k, v := range extra {
			a[k] = v
		}
		return a
	}
	for _, bad := range []args{{"amount": 1.005}, {"currency": "K1"}, {"next_payment": ""}, {"next_payment": "2027-02-30"},
		{"manage_url": "javascript:alert(1)"}, {"manage_url": "https://u:p@example.org"}, {"cancel_by": "2027-05-05", "next_payment": "2026-01-01", "period": "yearly"}} {
		if _, err := famtest.Try[subs.Sub](w, "adam", "sub_create", base(bad)); err == nil && bad["cancel_by"] == nil {
			t.Errorf("accepted %v", bad)
		}
	}
	a := famtest.Do[subs.Sub](w, "adam", "sub_create", base(args{"request_id": "r1", "space": "family"}))
	b := famtest.Do[subs.Sub](w, "adam", "sub_create", base(args{"request_id": "r1", "space": "family"}))
	if a.ID != b.ID {
		t.Error("twice")
	}
	famtest.Do[subs.Sub](w, "bara", "sub_update", args{"id": a.ID, "version": a.Version, "note": "nová"})
	w.Refused("adam", "sub_update", args{"id": a.ID, "version": a.Version, "note": "stará"}, domain.ErrVersionConflict)
}
