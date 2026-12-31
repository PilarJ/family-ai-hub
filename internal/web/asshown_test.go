package web

import (
	"html"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"familyhub/internal/energy"
	"familyhub/internal/famtest"
	"familyhub/internal/subs"
)

var (
	controls  = regexp.MustCompile(`(?s)<input\b([^>]*)>|<select\b([^>]*)>(.*?)</select>|<textarea\b([^>]*)>(.*?)</textarea>`)
	attribute = regexp.MustCompile(`([a-z_-]+)(?:="([^"]*)")?`)
	options   = regexp.MustCompile(`<option\b([^>]*)>`)
)

func attributes(tag string) map[string]string {
	out := map[string]string{}
	for _, m := range attribute.FindAllStringSubmatch(tag, -1) {
		out[m[1]] = html.UnescapeString(m[2])
	}
	return out
}

// asShown is what a browser sends when the person only presses the button of
// the form with this action; change then says what the person did to it.
func asShown(t *testing.T, page, action string, change map[string]string) []string {
	t.Helper()
	_, form, ok := strings.Cut(page, `action="`+action+`">`)
	if !ok {
		t.Fatalf("no form %s:\n%s", action, page)
	}
	form, _, _ = strings.Cut(form, "</form>")
	var out []string
	set := func(name, value string) {
		if _, changed := change[name]; name != "" && !changed {
			out = append(out, name, value)
		}
	}
	for _, m := range controls.FindAllStringSubmatch(form, -1) {
		switch {
		case m[2] != "":
			value, chosen := "", false
			for i, o := range options.FindAllStringSubmatch(m[3], -1) {
				a := attributes(o[1])
				if _, selected := a["selected"]; selected || i == 0 && !chosen {
					value, chosen = a["value"], selected
				}
			}
			set(attributes(m[2])["name"], value)
		case m[4] != "":
			// A browser drops the line break that opens a textarea and sends
			// every other one as CR LF.
			value := html.UnescapeString(strings.TrimPrefix(m[5], "\n"))
			set(attributes(m[4])["name"], strings.ReplaceAll(value, "\n", "\r\n"))
		default:
			a := attributes(m[1])
			// A one-line field holds no line break.
			if a["type"] != "hidden" {
				a["value"] = strings.NewReplacer("\r", "", "\n", "").Replace(a["value"])
			}
			_, checked := a["checked"]
			switch kind := a["type"]; {
			case kind == "file", (kind == "checkbox" || kind == "radio") && !checked:
			case kind == "checkbox" && a["value"] == "":
				set(a["name"], "on")
			default:
				set(a["name"], a["value"])
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(change)) {
		out = append(out, name, change[name])
	}
	return out
}

// Z84: whatever state a subscription is in and however long the page was open,
// saving its form changes only what the person changed.
// HUB_SEEDS=n runs that many lives instead of the fixed ones.
func TestSubscriptionFormSavedAsShownChangesNothing(t *testing.T) {
	seeds := 12
	if n, err := strconv.Atoi(os.Getenv("HUB_SEEDS")); err == nil {
		seeds = n
	}
	a, w := moduleApp(t)
	row := func(id string) (out string) {
		t.Helper()
		w.Must(w.Pool.QueryRow(t.Context(), `SELECT concat_ws(' ', o.title, o.quiet, to_jsonb(s) - 'note') FROM subs s
			JOIN objects o ON o.id=s.object_id WHERE s.object_id=$1`, id).Scan(&out))
		return out
	}
	for seed := range seeds {
		r := rand.New(rand.NewPCG(uint64(seed), 84))
		w.SetClock("2026-12-30 10:00")
		w.Advance(12345 * time.Millisecond)
		day := func(ahead int) string { return w.Clock().AddDate(0, 0, ahead).Format("2006-01-02") }
		period := []string{"weekly", "monthly", "quarterly", "yearly"}[r.IntN(4)]
		s := famtest.Do[subs.Sub](w, "adam", "sub_create", map[string]any{"service": "Služba", "amount": 100, "period": period,
			"space": "family", "owner": []string{"adam", "bara"}[r.IntN(2)], "next_payment": day(10 + r.IntN(40)),
			"cancel_by": day(r.IntN(8)), "note": "a"})
		page := "/subs/" + s.ID
		var log []string
		for step := range 12 {
			get := func() subs.Sub { return famtest.Do[subs.Sub](w, "adam", "sub_get", map[string]any{"id": s.ID}) }
			switch r.IntN(5) {
			case 0:
				_, err := famtest.Try[subs.Sub](w, "adam", "sub_pause", map[string]any{"id": s.ID, "on": day(r.IntN(30) - 5)})
				log = append(log, "pause "+strconv.FormatBool(err == nil))
			case 1:
				_, err := famtest.Try[subs.Sub](w, "adam", "sub_resume", map[string]any{"id": s.ID})
				log = append(log, "resume "+strconv.FormatBool(err == nil))
			case 2:
				famtest.Do[subs.Sub](w, "adam", "sub_end", map[string]any{"id": s.ID, "on": day(r.IntN(90))})
				log = append(log, "end")
			default:
				w.Advance(time.Duration(r.IntN(40)) * 24 * time.Hour)
				log = append(log, "passed "+day(0))
			}
			body := a.status(a.get("adam", page), http.StatusOK)
			before, was := row(s.ID), get()
			// The page stays open for a while.
			if r.IntN(3) == 0 {
				w.Advance(time.Duration(1+r.IntN(40)) * 24 * time.Hour)
				log = append(log, "open until "+day(0))
			}
			note := "a" + strconv.Itoa(step)
			a.status(a.post("adam", page, asShown(t, body, page, map[string]string{"note": note})...), http.StatusSeeOther)
			if after := row(s.ID); after != before || get().Note != note {
				t.Fatalf("seed %d: %s of %s\n%s\nthen %s\n%v", seed, period, was.Status, before, after, log)
			}
		}
	}
}

// The rule is taken away only when the person says so: by clearing the date
// that was shown, or by the box offered when there is no date to show.
func TestSubscriptionCancelRuleIsRemovedOnPurpose(t *testing.T) {
	a, w := moduleApp(t)
	w.SetClock("2026-12-30 10:00")
	rule := func(id string) (days *int) {
		t.Helper()
		w.Must(w.Pool.QueryRow(t.Context(), `SELECT cancel_days FROM subs WHERE object_id=$1`, id).Scan(&days))
		return days
	}
	for _, paused := range []bool{false, true} {
		s := famtest.Do[subs.Sub](w, "adam", "sub_create", map[string]any{"service": "Služba", "amount": 100, "period": "yearly",
			"next_payment": "2027-03-01", "cancel_by": "2027-02-01"})
		page := "/subs/" + s.ID
		change := map[string]string{"cancel_by": ""}
		if paused {
			famtest.Do[subs.Sub](w, "adam", "sub_pause", map[string]any{"id": s.ID})
			change = map[string]string{"cancel_off": "1"}
		}
		body := a.status(a.get("adam", page), http.StatusOK)
		if paused && !strings.Contains(body, "před platbou: 28") {
			t.Error("the stored rule is not told")
		}
		a.status(a.post("adam", page, asShown(t, body, page, change)...), http.StatusSeeOther)
		if days := rule(s.ID); days != nil {
			t.Errorf("paused %v: still %d", paused, *days)
		}
	}
}

// An owner who no longer reads the space is not replaced by whoever is first.
func TestSubscriptionFormKeepsAnOwnerItCannotOffer(t *testing.T) {
	a, w := moduleApp(t)
	s := famtest.Do[subs.Sub](w, "adam", "sub_create", map[string]any{"service": "Služba", "amount": 100, "period": "yearly",
		"next_payment": "2027-03-01", "space": "family", "owner": "bara"})
	_, err := w.Pool.Exec(t.Context(), `UPDATE memberships SET revoked_at=now() WHERE principal_id=$1`, w.IDs["bara"].Principal.ID)
	w.Must(err)
	page := "/subs/" + s.ID
	body := a.status(a.get("adam", page), http.StatusOK)
	a.status(a.post("adam", page, asShown(t, body, page, nil)...), http.StatusSeeOther)
	var owner string
	w.Must(w.Pool.QueryRow(t.Context(), `SELECT owner_id::text FROM subs WHERE object_id=$1`, s.ID).Scan(&owner))
	if owner != w.IDs["bara"].Principal.ID {
		t.Error("the owner changed by saving")
	}
}

// Z84, the same for the forms of energy: an entity that cannot be read now and
// a number written long stay as they are when the form is only saved.
func TestEnergyFormsSavedAsShownChangeNothing(t *testing.T) {
	a, w := moduleApp(t)
	roles := map[string]any{}
	for i, role := range energy.Roles {
		m := map[string]any{"alias": "gone_" + role.Key, "unit": "kW", "invert": i%2 == 0}
		if role.Series {
			m["key"] = "hodnota"
		}
		roles[role.Key] = m
	}
	cfg := map[string]any{"roles": roles, "phases": 3}
	for i, name := range []string{"pv_peak_kw", "battery_usable_kwh", "battery_reserve_pct", "battery_discharge_kw", "breaker_a",
		"voltage_v", "max_import_kw", "eur_czk", "distribution_czk_kwh", "fees_czk_kwh", "vat_pct", "sell_fee_czk_kwh",
		"fixed_buy_czk_kwh", "fixed_sell_czk_kwh"} {
		cfg[name] = []float64{9.875, 14, 20, 0, 25, 230, 17.3, 25.125, 2.0625, 0, 21, 0.3, 0, -0.5}[i]
	}
	famtest.Do[energy.Stored](w, "adam", "energy_config_set", map[string]any{"config": cfg})
	item := famtest.Do[energy.Record](w, "adam", "energy_appliance_create", map[string]any{"name": "pračka", "phase": "3f",
		"min_run_minutes": 90, "profile": []map[string]any{{"minutes": 15, "kw": 2.125}, {"minutes": 45, "kw": 0.01}}})
	row := func() (out string) {
		t.Helper()
		w.Must(w.Pool.QueryRow(t.Context(), `SELECT concat_ws(' ', (SELECT value FROM energy_config),
			(SELECT to_jsonb(e) FROM energy_appliances e), (SELECT concat(title, archived_at) FROM objects WHERE kind='appliance'))`).Scan(&out))
		return out
	}
	before := row()
	for _, page := range []string{"/energy/config", "/energy/appliances/" + item.ID} {
		body := a.status(a.get("adam", page), http.StatusOK)
		a.status(a.post("adam", page, asShown(t, body, page, nil)...), http.StatusSeeOther)
		if after := row(); after != before {
			t.Fatalf("%s\n%s\nthen %s", page, before, after)
		}
	}
}
