package modules_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"familyhub/internal/album"
	"familyhub/internal/assets"
	"familyhub/internal/calendar"
	"familyhub/internal/docs"
	"familyhub/internal/energy"
	"familyhub/internal/famtest"
	"familyhub/internal/inventory"
	"familyhub/internal/kids"
	"familyhub/internal/lists"
	"familyhub/internal/meals"
	"familyhub/internal/modules"
	"familyhub/internal/notify"
	"familyhub/internal/pets"
	"familyhub/internal/subs"
	"familyhub/internal/todo"
)

// scene is a source with what was derived from it, a part of it finished.
type scene struct {
	change func() // of the source, while the module of the derived is off
	acted  func() // on the derived, while the module of the source is off
	// check the result once everything is on again and the jobs have run.
	check func(changed, acted bool)
}

// hours lets the time go by with every regular job, in steps of three hours and
// never on a whole minute.
func hours(w *famtest.World, n int) {
	w.T.Helper()
	for range (n + 2) / 3 {
		w.Advance(3*time.Hour + 12345*time.Millisecond)
		w.Must((&notify.Worker{Runner: w.Runner}).Tick(context.Background()))
	}
}

func switched(w *famtest.World, module string, on bool) {
	w.T.Helper()
	w.Must(w.Runner.SetModule(context.Background(), w.IDs["adam"], module, on))
}

func texts(w *famtest.World, sql string, args ...any) []string {
	w.T.Helper()
	rows, err := w.Pool.Query(context.Background(), sql, args...)
	w.Must(err)
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s string
		w.Must(rows.Scan(&s))
		out = append(out, s)
	}
	w.Must(rows.Err())
	return out
}

// open are the tasks waiting now or within three weeks, "due title".
func open(w *famtest.World) []string {
	return texts(w, `SELECT coalesce(t.due_date::text,'-')||' '||o.title FROM todos t JOIN objects o ON o.id=t.object_id
		WHERE t.status='open' AND o.deleted_at IS NULL AND coalesce(t.due_date,'-infinity') < $1::timestamptz::date+21 ORDER BY 1`, w.Clock())
}

func closed(w *famtest.World) []string {
	return texts(w, `SELECT t.status||' '||coalesce(t.due_date::text,'-')||' '||o.title||' '||o.id FROM todos t
		JOIN objects o ON o.id=t.object_id WHERE t.status<>'open' ORDER BY 1`)
}

// told are the reminders that reached an inbox, of one module or of all.
func told(w *famtest.World, module string) []string {
	return texts(w, `SELECT o.title||' '||to_char(n.at AT TIME ZONE 'Europe/Prague','MM-DD') FROM notices n
		JOIN objects o ON o.id=n.object_id WHERE n.state IN ('sent','missed') AND ($1='' OR o.module=$1) ORDER BY 1`, module)
}

func is(t testing.TB, what string, got []string, want ...string) {
	t.Helper()
	slices.Sort(want)
	if !slices.Equal(got, want) && len(got)+len(want) > 0 {
		t.Errorf("%s: %q, want %q", what, got, want)
	}
}

func complete(w *famtest.World, who, title string) string {
	w.T.Helper()
	ids := texts(w, `SELECT o.id::text FROM todos t JOIN objects o ON o.id=t.object_id
		WHERE o.title=$1 AND t.status='open' ORDER BY t.due_date LIMIT 1`, title)
	if len(ids) != 1 {
		w.T.Fatalf("no open task %q in %q", title, open(w))
	}
	famtest.Do[any](w, who, "todo_complete", args{"id": ids[0]})
	return ids[0]
}

// Switching a module off and on again loses nothing, opens nothing finished,
// brings in what changed meanwhile, tells nothing twice and nothing while off.
func TestModuleSwitchedOffAndOnAgain(t *testing.T) {
	for _, row := range []struct {
		name            string
		source, derived string // modules; derived "" are reminders of the source
		off             int    // hours
		scene           func(*famtest.World) scene
	}{
		{"maintenance plan and task", "assets", "todo", 72, maintenance},
		{"pet care and task", "pets", "todo", 72, petCare},
		{"chore of a child and task", "kids", "todo", 72, chores},
		{"energy reservation and task", "energy", "todo", 30, reservation},
		{"warranty and task", "docs", "todo", 72, warranty},
		{"meal plan and shopping list", "meals", "lists", 30, shopping},
		{"subscription term", "subs", "", 20 * 24, subscription},
		{"document expiry", "docs", "", 72, expiry},
		{"anniversary", "album", "", 72, anniversary},
		{"loan and return reminder", "inventory", "", 72, loan},
		{"event and preparation task", "calendar", "todo", 72, preparation},
	} {
		for _, off := range []string{row.derived, row.source} {
			if off == "" {
				continue
			}
			t.Run(row.name+"/"+off+" off", func(t *testing.T) {
				w := famtest.New(t, modules.Catalog)
				s := row.scene(w)
				changed := off == row.derived || row.derived == ""
				acted := off == row.source && row.derived != ""
				// Reminders have no other module: their source changes before.
				if row.derived == "" && s.change != nil {
					s.change()
				}
				finished, heard := closed(w), told(w, off)
				switched(w, off, false)
				if row.derived != "" && changed && s.change != nil {
					s.change()
				}
				if acted && s.acted != nil {
					s.acted()
				}
				hours(w, row.off)
				is(t, "told while off", told(w, off), heard...)
				switched(w, off, true)
				hours(w, 3)
				s.check(changed && s.change != nil, acted && s.acted != nil)

				now := closed(w)
				for _, x := range finished {
					if !slices.Contains(now, x) {
						t.Errorf("finished task changed: %s, now %q", x, now)
					}
				}
				is(t, "finished and open again", texts(w, `SELECT o.title||' '||t.due_date FROM todos t JOIN objects o ON o.id=t.object_id
					WHERE o.deleted_at IS NULL AND t.due_date IS NOT NULL GROUP BY o.title, t.due_date
					HAVING bool_or(t.status='open') AND bool_or(t.status='done')`))
				is(t, "told twice", texts(w, `SELECT o.title||' '||n.at FROM notices n JOIN objects o ON o.id=n.object_id
					WHERE n.state IN ('sent','missed') GROUP BY n.principal_id, o.title, n.at HAVING count(*)>1`))
				before := told(w, "")
				hours(w, 3)
				s.check(changed && s.change != nil, acted && s.acted != nil)
				for _, x := range before {
					if !slices.Contains(told(w, ""), x) {
						t.Errorf("reminder gone from the inbox: %s", x)
					}
				}
			})
		}
	}
}

func maintenance(w *famtest.World) scene {
	car := famtest.Do[assets.Asset](w, "adam", "asset_create", args{"type": "car", "name": "Auto"})
	plan := func(work string) string {
		return famtest.Do[assets.PlanSaved](w, "adam", "maintenance_plan_create",
			args{"asset": car.ID, "work": work, "every_days": 30, "last_done": "2026-11-01"}).Plan.ID
	}
	plan("olej")
	filter := plan("filtr")
	complete(w, "adam", "olej – Auto")
	logs := func() []string { return texts(w, `SELECT work||' '||done_on FROM service_logs`) }
	return scene{
		change: func() {
			famtest.Do[assets.PlanSaved](w, "adam", "maintenance_plan_update", args{"id": filter, "work": "vzduchový filtr"})
			plan("stěrače")
		},
		acted: func() { complete(w, "adam", "filtr – Auto") },
		check: func(changed, acted bool) {
			want, done := []string{"2026-12-30 filtr – Auto"}, []string{"olej 2026-12-30"}
			switch {
			case changed:
				// The new plan is raised once there is somewhere to raise it.
				want = []string{"2026-12-30 vzduchový filtr – Auto"}
				for _, task := range open(w) {
					if task[11:] == "stěrače – Auto" {
						want = append(want, task)
					}
				}
				if len(want) != 2 {
					w.T.Errorf("the plan made meanwhile has no task: %q", open(w))
				}
			case acted:
				want, done = nil, append(done, "filtr 2026-12-30")
			}
			is(w.T, "open", open(w), want...)
			is(w.T, "service records", sorted(logs()), done...)
		},
	}
}

func sorted(s []string) []string {
	slices.Sort(s)
	return s
}

func petCare(w *famtest.World) scene {
	w.SetClock("2026-12-30 07:00")
	famtest.Do[pets.Card](w, "adam", "pet_create", args{"name": "Rex", "species": "dog", "space": "family"})
	daily := func(typ, part, at string) string {
		return famtest.Do[pets.PlanSaved](w, "adam", "pet_plan_create",
			args{"type": typ, "part": part, "time": at, "repeat": args{"freq": "daily"}}).ID
	}
	walk := daily("walk", "morning", "08:00")
	daily("feeding", "evening", "18:00")
	term := func(date string) {
		famtest.Do[pets.Card](w, "adam", "pet_term_set", args{"label": "vzteklina", "date": date, "remind_days": 7})
	}
	term("2027-01-10")
	w.SetClock("2026-12-30 19:00")
	complete(w, "adam", "večeře – Rex")
	named := func(title string) []string {
		return texts(w, `SELECT t.due_date::text FROM todos t JOIN objects o ON o.id=t.object_id
			WHERE t.status='open' AND o.title=$1 AND t.due_date<'2027-01-21' ORDER BY 1`, title)
	}
	logged := func() []string {
		return texts(w, `SELECT type||' '||on_day FROM pet_logs WHERE state='done' ORDER BY 1`)
	}
	return scene{
		change: func() {
			term("2027-01-20")
			famtest.Do[any](w, "adam", "pet_plan_remove", args{"id": walk})
		},
		acted: func() { complete(w, "adam", "venčení ráno – Rex") },
		check: func(changed, acted bool) {
			date, done := "2027-01-10", []string{"feeding 2026-12-30"}
			if changed {
				date = "2027-01-20"
				is(w.T, "walks of the ended plan", named("venčení ráno – Rex"))
			}
			if acted {
				done = append(done, "walk 2026-12-30")
			}
			is(w.T, "term", named("vzteklina – Rex"), date)
			is(w.T, "care records", logged(), done...)
		},
	}
}

func chores(w *famtest.World) scene {
	chore := func(title, icon, due string, points int, more args) kids.Chore {
		a := args{"title": title, "icon": icon, "children": []string{"dite"}, "points": points, "due": due}
		for k, v := range more {
			a[k] = v
		}
		return famtest.Do[kids.Chores](w, "adam", "kids_chore_create", a).Items[0]
	}
	teeth := chore("Zuby", "teeth", "2026-12-30", 5, args{"repeat": args{"freq": "daily"}})
	room := chore("Pokoj", "room", "2027-01-05", 7, nil)
	complete(w, "dite", "Zuby")
	points := func() []string { return texts(w, `SELECT coalesce(sum(delta),0)::text FROM kids_points`) }
	named := func(title string) int {
		return len(texts(w, `SELECT o.id::text FROM todos t JOIN objects o ON o.id=t.object_id WHERE t.status='open' AND o.title=$1`, title))
	}
	return scene{
		change: func() {
			famtest.Do[kids.Chore](w, "adam", "kids_chore_update", args{"id": teeth.ID, "version": teeth.Version, "title": "Čistit zuby"})
			famtest.Do[kids.Chore](w, "adam", "kids_chore_update", args{"id": room.ID, "version": room.Version, "active": false})
		},
		acted: func() { complete(w, "adam", "Zuby") },
		check: func(changed, acted bool) {
			total := "5"
			if acted {
				total = "10"
			}
			is(w.T, "points", points(), total)
			if changed && (named("Zuby") != 0 || named("Pokoj") != 0 || named("Čistit zuby") == 0) {
				w.T.Errorf("chores not followed: %q", open(w))
			}
			if !changed && (named("Zuby") == 0 || named("Pokoj") != 1) {
				w.T.Errorf("chores lost: %q", open(w))
			}
		},
	}
}

func reservation(w *famtest.World) scene {
	w.SetClock("2026-12-30 16:00")
	famtest.Do[energy.Stored](w, "adam", "energy_config_set", args{"config": args{"phases": 3, "eur_czk": 25, "roles": args{}}})
	appliance := func(name string) energy.Record {
		return famtest.Do[energy.Record](w, "adam", "energy_appliance_create",
			args{"name": name, "profile": []args{{"minutes": 60, "kw": 1}}})
	}
	washer := appliance("pračka")
	appliance("sušička")
	reserve := func(name, at string) string {
		return famtest.Do[energy.Reminder](w, "adam", "energy_remind",
			args{"appliances": []string{name}, "start": "2027-01-01T" + at + ":00+01:00", "deadline": "2027-01-01T23:00"}).TodoID
	}
	w.SetClock("2026-12-31 16:00")
	kept, finished := reserve("pračka", "20:00"), reserve("sušička", "21:00")
	famtest.Do[todo.Todo](w, "adam", "todo_complete", args{"id": finished})
	says := func(id string) string { return famtest.Do[todo.Todo](w, "adam", "todo_get", args{"id": id}).Text() }
	runs := func() []string {
		return texts(w, `SELECT todo_id::text||' '||to_char(starts_at AT TIME ZONE 'Europe/Prague','HH24:MI')||' '||released
			FROM energy_runs ORDER BY 1`)
	}
	before := runs()
	return scene{
		change: func() {
			famtest.Do[energy.Record](w, "adam", "energy_appliance_update",
				args{"id": washer.ID, "name": "pračka", "profile": []args{{"minutes": 90, "kw": 2}}})
		},
		acted: func() {
			task := famtest.Do[todo.Todo](w, "adam", "todo_get", args{"id": kept})
			famtest.Do[todo.Todo](w, "adam", "todo_update", args{"id": kept, "version": task.Version, "due": "2027-01-01T22:00"})
			before = []string{}
		},
		check: func(changed, acted bool) {
			if acted {
				holds(w, says(kept), "22:00")
				return
			}
			is(w.T, "reserved runs", runs(), before...)
			holds(w, says(kept), "20:00")
		},
	}
}

// preparation: a task of the day before an event.
func preparation(w *famtest.World) scene {
	event := func(title, start string) calendar.Saved {
		return famtest.Do[calendar.Saved](w, "adam", "event_create", args{"title": title, "start": start, "prepare": true})
	}
	kept, finished := event("Výlet", "2027-01-05T09:00"), event("Zápis", "2027-01-04T09:00")
	complete(w, "adam", "Příprava: Zápis")
	// Its day passes while a module is off.
	near := event("Koncert", "2027-01-02T09:00")
	return scene{
		change: func() {
			famtest.Do[any](w, "adam", "event_update", args{"id": kept.ID, "version": kept.Version, "start": "2027-01-08T09:00"})
			famtest.Do[any](w, "adam", "event_cancel", args{"id": finished.ID})
			famtest.Do[any](w, "adam", "event_cancel", args{"id": near.ID})
		},
		acted: func() { complete(w, "adam", "Příprava: Výlet") },
		check: func(changed, acted bool) {
			day, want := "2027-01-04", []string{"2027-01-01 Příprava: Koncert"}
			if changed {
				day, want = "2027-01-07", nil
			}
			if !acted {
				want = append(want, day+" Příprava: Výlet")
			}
			is(w.T, "open", open(w), want...)
		},
	}
}

func holds(w *famtest.World, text, part string) {
	w.T.Helper()
	if !strings.Contains(text, part) {
		w.T.Errorf("missing %q in %q", part, text)
	}
}

func warranty(w *famtest.World) scene {
	made := func(name string) string {
		return famtest.Do[docs.WarrantySaved](w, "adam", "warranty_create",
			args{"name": name, "purchased_on": "2025-01-20", "months": 24}).Warranty.ID
	}
	kept, finished := made("pračka"), made("lednice")
	task := func(id string) todo.Todo { return famtest.Do[todo.Todo](w, "adam", "warranty_task", args{"id": id}) }
	first := task(kept)
	famtest.Do[any](w, "adam", "todo_complete", args{"id": task(finished).ID})
	return scene{
		change: func() {
			famtest.Do[docs.WarrantySaved](w, "adam", "warranty_update", args{"id": kept, "valid_to": "2027-05-15"})
		},
		acted: func() { famtest.Do[any](w, "adam", "todo_complete", args{"id": first.ID}) },
		check: func(changed, acted bool) {
			if acted {
				is(w.T, "open", open(w))
				return
			}
			if again := task(kept); again.ID != first.ID {
				w.T.Errorf("a second task of one warranty: %q", open(w))
			}
		},
	}
}

func shopping(w *famtest.World) scene {
	famtest.Do[meals.Recipe](w, "adam", "recipe_create", args{"name": "Kaše", "portions": 1,
		"ingredients": []args{{"text": "100 g vloček"}, {"text": "200 ml mléka"}}})
	portions := func(n int) {
		famtest.Do[meals.Week](w, "adam", "meal_plan_set", args{"date": "2026-12-30", "meal": "dinner", "recipe": "Kaše", "portions": n})
	}
	export := func() {
		p := famtest.Do[meals.Shopping](w, "adam", "meal_shopping_preview", args{"date": "2026-12-30"})
		famtest.Do[lists.Diff](w, "adam", "meal_shopping_export", args{"date": "2026-12-30", "token": p.Token})
	}
	portions(1)
	export()
	item := func(word string) string {
		return texts(w, `SELECT o.id::text FROM list_items i JOIN objects o ON o.id=i.object_id WHERE o.title ILIKE '%'||$1||'%' AND i.state='open'`, word)[0]
	}
	buy := func(word string) {
		famtest.Do[lists.Changed](w, "adam", "list_item_check", args{"ids": []string{item(word)}, "version": 0})
	}
	buy("vloč")
	list := func() []string {
		return texts(w, `SELECT i.state||' '||o.title||' '||i.quantity::float8||' '||i.unit FROM list_items i JOIN objects o ON o.id=i.object_id ORDER BY 1`)
	}
	before := list()
	return scene{
		change: func() { portions(3) },
		acted: func() {
			buy("mlé")
			before = list()
		},
		check: func(changed, acted bool) {
			is(w.T, "list", list(), before...)
			p := famtest.Do[meals.Shopping](w, "adam", "meal_shopping_preview", args{"date": "2026-12-30"})
			more := []string{}
			for _, l := range p.Missing {
				if l.Change != "same" {
					more = append(more, l.Summary)
				}
			}
			if changed {
				is(w.T, "offered after the change", sorted(more), "mléka (600 ml)", "vloček (300 g)")
			} else {
				is(w.T, "offered", more)
			}
		},
	}
}

func subscription(w *famtest.World) scene {
	sub := famtest.Do[subs.Sub](w, "adam", "sub_create", args{"service": "Televize", "amount": 199, "period": "monthly",
		"next_payment": "2027-01-12", "cancel_by": "2027-01-09"})
	return scene{
		change: func() {
			famtest.Do[subs.Sub](w, "adam", "sub_update", args{"id": sub.ID, "next_payment": "2027-01-14"})
		},
		// Both reminders of the new term passed while off; each is told once.
		check: func(bool, bool) { is(w.T, "told", told(w, "subs"), "Televize 01-04", "Televize 01-11") },
	}
}

func expiry(w *famtest.World) scene {
	famtest.Do[any](w, "adam", "doc_create", args{"title": "pas", "type": "id", "valid_to": "2027-01-31", "lead_days": []int{30, 3}})
	return scene{check: func(bool, bool) { is(w.T, "told", told(w, "docs"), "pas 01-01") }}
}

func anniversary(w *famtest.World) scene {
	moment := func(title, date string) string {
		return famtest.Do[album.Moment](w, "adam", "moment_create", args{"title": title, "date": date, "remind": true}).ID
	}
	moment("výlet", "2020-01-01")
	return scene{check: func(bool, bool) { is(w.T, "told", told(w, "album"), "výlet 01-01") }}
}

func loan(w *famtest.World) scene {
	lend := func(name string) string {
		id := famtest.Do[inventory.Saved](w, "adam", "inventory_create", args{"name": name}).Item.ID
		famtest.Do[inventory.Saved](w, "adam", "inventory_lend", args{"item": id, "to": "Soused", "return_on": "2027-01-01"})
		return id
	}
	lend("vrtačka")
	famtest.Do[inventory.Saved](w, "adam", "inventory_return", args{"item": lend("žebřík")})
	return scene{check: func(bool, bool) { is(w.T, "told", told(w, "inventory"), "vrtačka 01-01") }}
}
