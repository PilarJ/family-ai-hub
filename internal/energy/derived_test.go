package energy_test

import (
	"strings"
	"testing"

	"familyhub/internal/domain"
	"familyhub/internal/energy"
	"familyhub/internal/famtest"
	"familyhub/internal/todo"
)

func task(w *famtest.World, id string) todo.Todo {
	return famtest.Do[todo.Todo](w, "adam", "todo_get", args{"id": id})
}

// says checks what the person reads about the reservation: all of want, none of
// the others.
func says(t *testing.T, got todo.Todo, want []string, not ...string) {
	t.Helper()
	for _, s := range want {
		if !strings.Contains(got.Text(), s) {
			t.Fatalf("missing %q in %q", s, got.Text())
		}
	}
	for _, s := range not {
		if strings.Contains(got.Text(), s) || strings.Contains(got.Note, s) {
			t.Fatalf("stale %q in %q, note %q", s, got.Text(), got.Note)
		}
	}
}

// Z22: the task tells the runs as they are now and no stale price; the note
// stays the person's.
func TestTaskTellsItsRunsAsTheyAre(t *testing.T) {
	w := washAndDry(t)
	r := famtest.Do[energy.Reminder](w, "adam", "energy_remind", args{"appliances": both, "deadline": "20:00"})
	first := task(w, r.TodoID)
	says(t, first, []string{"pračka 30. 12. 16:00–30. 12. 17:00", "sušička 30. 12. 19:00", "3,00 Kč"})
	if first.Note != "" {
		t.Fatal("generated text in the note", first.Note)
	}
	moved := famtest.Do[todo.Todo](w, "adam", "todo_update",
		args{"id": r.TodoID, "version": first.Version, "due": "2026-12-30T17:00", "note": "bílé prádlo"})
	for _, got := range []todo.Todo{moved, task(w, r.TodoID)} {
		says(t, got, []string{"pračka 30. 12. 17:00", "sušička 30. 12. 20:00", "neověřuji"}, "16:00", "3,00")
		if got.Note != "bílé prádlo" {
			t.Fatal(got.Note)
		}
	}

	// Cancelled, taken by somebody else, reopened: the loss is told at once.
	famtest.Do[todo.Todo](w, "adam", "todo_cancel", args{"id": r.TodoID})
	says(t, task(w, r.TodoID), []string{"neblokují"})
	famtest.Do[energy.Reminder](w, "bara", "energy_remind", args{"appliances": []string{"pračka"}, "deadline": "23:00", "start": at16("17:00")})
	back := famtest.Do[todo.Todo](w, "adam", "todo_reopen", args{"id": r.TodoID})
	for _, got := range []todo.Todo{back, task(w, r.TodoID)} {
		says(t, got, []string{"už neplatí", "mezitím", "pračka, sušička"}, "Rezervované běhy", "17:00–")
	}

	// A term without a time.
	other := famtest.Do[energy.Reminder](w, "adam", "energy_remind", args{"appliances": []string{"sušička"}, "deadline": "23:45", "start": at16("22:00")})
	got := famtest.Do[todo.Todo](w, "adam", "todo_update", args{"id": other.TodoID, "version": other.Version, "due": "2027-01-02"})
	says(t, got, []string{"už neplatí", "termín nemá čas"}, "Rezervované běhy")
}

// Z22: a change of the settings or of the name of an appliance is told as well.
func TestTaskFollowsSettingsAndNames(t *testing.T) {
	w := washAndDry(t)
	r := famtest.Do[energy.Reminder](w, "adam", "energy_remind", args{"appliances": []string{"pračka"}, "deadline": "20:00"})
	famtest.Do[energy.Stored](w, "adam", "energy_config_set", args{"version": 2, "config": config(args{"breaker_a": 16})})
	says(t, task(w, r.TodoID), []string{"Nastavení energie se od potvrzení změnilo"}, "Odhad ceny")
	washer := famtest.Do[energy.Records](w, "adam", "energy_appliance_list", nil).Items[0]
	famtest.Do[energy.Record](w, "adam", "energy_appliance_update",
		args{"id": washer.ID, "name": "pračka v suterénu", "profile": []args{{"minutes": 60, "kw": 1}}})
	says(t, task(w, r.TodoID), []string{"pračka v suterénu 30. 12."})
}

// Z23: a run holds its appliance for the time confirmed, whatever the profile
// says later.
func TestConfirmedRunKeepsItsLength(t *testing.T) {
	w := washAndDry(t)
	r := famtest.Do[energy.Reminder](w, "adam", "energy_remind", args{"appliances": []string{"pračka"}, "deadline": "20:00", "start": at16("16:00")})
	var washer energy.Record
	for _, a := range famtest.Do[energy.Records](w, "adam", "energy_appliance_list", nil).Items {
		if a.Title == "pračka" {
			washer = a
		}
	}
	famtest.Do[energy.Record](w, "adam", "energy_appliance_update",
		args{"id": washer.ID, "name": "pračka", "phase": "L1", "profile": []args{{"minutes": 15, "kw": 1}}})
	w.Refused("bara", "energy_remind", args{"appliances": []string{"pračka"}, "deadline": "20:00", "start": at16("16:15")}, domain.ErrStateConflict)
	a := famtest.Do[energy.Advice](w, "bara", "energy_plan", args{"appliances": []string{"pračka"}, "deadline": "20:00"})
	if clock(a.Nearest.Start) != "17:00" {
		t.Fatal("free from", clock(a.Nearest.Start))
	}
	says(t, task(w, r.TodoID), []string{"16:00–30. 12. 17:00"})
}

// Z24: 1 kWh above the reserve, 1 kW out of the battery, 1 kW out of the grid
// and two hours at 2 kW: together they need twice what is stored.
func TestBatteryIsSharedOverTime(t *testing.T) {
	for _, order := range [][2]string{{"16:00", "17:00"}, {"17:00", "16:00"}} {
		t.Run("first "+order[0], func(t *testing.T) {
			w, house := dryHouse(t)
			famtest.Do[energy.Stored](w, "adam", "energy_config_set", args{"version": 2, "config": config(args{
				"max_import_kw": 1, "battery_usable_kwh": 2.5, "battery_reserve_pct": 20, "battery_discharge_kw": 1,
				"roles": args{"load_power": args{"alias": "l1"}, "battery_soc": args{"alias": "soc"}, "price_buy": args{"alias": "buy"}}})})
			// The house itself draws nothing.
			house.set("l1", state{value: "0", unit: "kW"})
			appliance(w, "bojler", "", 60, 2)
			appliance(w, "trouba", "", 60, 2)
			famtest.Do[energy.Reminder](w, "adam", "energy_remind",
				args{"appliances": []string{"bojler"}, "deadline": "20:00", "start": at16(order[0])})
			a := famtest.Do[energy.Advice](w, "adam", "energy_plan", args{"appliances": []string{"trouba"}, "deadline": "20:00"})
			if a.Possible {
				t.Fatalf("the same energy twice: %+v", a.Best)
			}
			w.Refused("adam", "energy_remind", args{"appliances": []string{"trouba"}, "deadline": "20:00", "start": at16(order[1])},
				domain.ErrStateConflict)
		})
	}
}

// Z24: without the load of the house the balance cannot be made, and the answer
// says so instead of promising.
func TestWithoutHouseLoadNothingIsPromised(t *testing.T) {
	w := washAndDry(t)
	famtest.Do[energy.Stored](w, "adam", "energy_config_set", args{"version": 2, "config": config(args{"max_import_kw": 3,
		"roles":              args{"battery_soc": args{"alias": "soc"}, "price_buy": args{"alias": "buy"}},
		"battery_usable_kwh": 10, "battery_reserve_pct": 20, "battery_discharge_kw": 5})})
	appliance(w, "bojler", "", 60, 4)
	a := famtest.Do[energy.Advice](w, "adam", "energy_plan", args{"appliances": []string{"bojler"}, "deadline": "20:00"})
	if a.Possible || !strings.Contains(a.Why, "neověřím") {
		t.Fatalf("%+v %s", a.Best, a.Why)
	}
	r := famtest.Do[energy.Reminder](w, "adam", "energy_remind", args{"appliances": []string{"pračka"}, "deadline": "20:00"})
	if !strings.Contains(r.Message, "neověřím") {
		t.Fatal(r.Message)
	}
}
