package subs_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"familyhub/internal/famtest"
	"familyhub/internal/notify"
	"familyhub/internal/subs"
)

// notices lists what is stored for a subscription: occurrence, key, local time, state.
func notices(w *famtest.World, id string) (out []string) {
	w.T.Helper()
	rows, err := w.Pool.Query(ctx, `SELECT occurrence, key, at, state FROM notices WHERE object_id=$1 ORDER BY at, key`, id)
	w.Must(err)
	defer rows.Close()
	for rows.Next() {
		var occurrence, key, state string
		var at time.Time
		w.Must(rows.Scan(&occurrence, &key, &at, &state))
		out = append(out, occurrence+" "+key+" "+at.In(famtest.Prague).Format("2006-01-02 15:04")+" "+state)
	}
	w.Must(rows.Err())
	return out
}

func deadlineSub(w *famtest.World, payment string) subs.Sub {
	return famtest.Do[subs.Sub](w, "adam", "sub_create", args{"service": "Služba", "amount": 100, "period": "monthly",
		"next_payment": payment, "cancel_by": payment})
}

func TestRemindersKeepLocalTimeAcrossClockChange(t *testing.T) {
	w := famtest.New(t, catalog)
	s := deadlineSub(w, "2027-04-04")
	want := "2027-04-04 cancel 2027-03-28 09:00 planned"
	if got := notices(w, s.ID); !slices.Contains(got, want) {
		t.Errorf("%q", got)
	}
}

func TestOutageDoesNotOverwriteDueReminders(t *testing.T) {
	w := famtest.New(t, catalog)
	s := deadlineSub(w, "2027-01-15")
	tick(w)
	w.SetClock("2027-01-16 08:00")
	// The jobs wait, as if due notices were settled first.
	_, err := w.Pool.Exec(ctx, `UPDATE jobs SET next_run=$1`, famtest.Local(t, "2027-02-01 00:00"))
	w.Must(err)
	tick(w)
	want := "Služba | Poslední den pro zrušení: 15. 1. 2027. Platba 15. 1. 2027: 100 CZK."
	list := famtest.Do[notify.Inbox](w, "adam", "notice_list", nil).Items
	if len(list) != 2 {
		t.Fatalf("%+v", list)
	}
	for _, n := range list {
		if got := n.Title + " | " + n.Body; got != want {
			t.Errorf("%s: %q", n.State, got)
		}
	}
	_, err = w.Pool.Exec(ctx, `UPDATE jobs SET next_run=$1`, w.Clock())
	w.Must(err)
	tick(w)
	got := notices(w, s.ID)
	for _, row := range []string{"2027-01-15 cancel 2027-01-08 09:00 missed", "2027-01-15 cancel day 2027-01-15 09:00 missed",
		"2027-02-15 cancel 2027-02-08 09:00 planned"} {
		if !slices.Contains(got, row) {
			t.Errorf("no %q in %q", row, got)
		}
	}
}

func TestNewScheduleStartsOnTheDayOfTheChange(t *testing.T) {
	w := famtest.New(t, catalog)
	s := famtest.Do[subs.Sub](w, "adam", "sub_create", args{"service": "Služba", "amount": 100, "period": "monthly",
		"next_payment": "2027-01-10"})
	calendar := func(to string) []string {
		return dates(famtest.Do[subs.Calendar](w, "adam", "sub_calendar", args{"from": "2027-01-01", "to": to}))
	}
	w.SetClock("2027-03-12 10:00")
	famtest.Do[subs.Sub](w, "adam", "sub_update", args{"id": s.ID, "next_payment": "2027-04-15"})
	want := []string{"2027-01-10 100 CZK", "2027-02-10 100 CZK", "2027-03-10 100 CZK", "2027-04-15 100 CZK", "2027-05-15 100 CZK"}
	if got := calendar("2027-05-31"); !slices.Equal(got, want) {
		t.Errorf("next payment: %v", got)
	}
	w.SetClock("2027-05-20 10:00")
	famtest.Do[subs.Sub](w, "adam", "sub_update", args{"id": s.ID, "period": "quarterly"})
	want = append(want, "2027-06-15 100 CZK", "2027-09-15 100 CZK")
	if got := calendar("2027-09-30"); !slices.Equal(got, want) {
		t.Errorf("period: %v", got)
	}
	w.SetClock("2027-10-01 10:00")
	famtest.Do[subs.Sub](w, "adam", "sub_pause", args{"id": s.ID})
	w.SetClock("2028-02-01 10:00")
	famtest.Do[subs.Sub](w, "adam", "sub_resume", args{"id": s.ID, "next_payment": "2028-02-20"})
	want = append(want, "2028-02-20 100 CZK")
	if got := calendar("2028-03-31"); !slices.Equal(got, want) {
		t.Errorf("resume: %v", got)
	}
}

func TestPlannedEndKeepsTheRemindersBeforeIt(t *testing.T) {
	w := famtest.New(t, catalog)
	s := deadlineSub(w, "2027-01-15")
	famtest.Do[subs.Sub](w, "adam", "sub_end", args{"id": s.ID, "on": "2027-02-01"})
	tick(w)
	want := []string{"2027-01-15 cancel 2027-01-08 09:00 planned", "2027-01-15 cancel day 2027-01-15 09:00 planned"}
	if got := notices(w, s.ID); !slices.Equal(got, want) {
		t.Errorf("%q", got)
	}
	w.SetClock("2027-01-08 09:00")
	tick(w)
	if got := inbox(w, "adam"); len(got) != 1 {
		t.Errorf("%q", got)
	}
	// Once the last payment is behind, nothing waits.
	w.SetClock("2027-01-16 10:00")
	tick(w)
	for _, row := range notices(w, s.ID) {
		if strings.HasSuffix(row, "planned") {
			t.Errorf("still waits: %s", row)
		}
	}
}

func TestResumeAfterAnEndChargesNothingBetween(t *testing.T) {
	for name, next := range map[string]string{"new next payment": "2027-05-01", "same schedule": ""} {
		t.Run(name, func(t *testing.T) {
			w := famtest.New(t, catalog)
			s := famtest.Do[subs.Sub](w, "adam", "sub_create", args{"service": "Služba", "amount": 100, "period": "monthly",
				"next_payment": "2027-01-01"})
			famtest.Do[subs.Sub](w, "adam", "sub_end", args{"id": s.ID, "on": "2027-02-01"})
			w.SetClock("2027-04-15 10:00")
			in := args{"id": s.ID}
			if next != "" {
				in["next_payment"] = next
			}
			famtest.Do[subs.Sub](w, "adam", "sub_resume", in)
			got := dates(famtest.Do[subs.Calendar](w, "adam", "sub_calendar", args{"from": "2027-01-01", "to": "2027-06-30"}))
			want := []string{"2027-01-01 100 CZK", "2027-05-01 100 CZK", "2027-06-01 100 CZK"}
			if !slices.Equal(got, want) {
				t.Errorf("%v", got)
			}
		})
	}
}
