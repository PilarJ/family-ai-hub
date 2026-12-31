package energy_test

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"familyhub/internal/domain"
	"familyhub/internal/energy"
	"familyhub/internal/famtest"
)

// Z44: the house draws from the battery also before a run begins. 1,5 kW of the
// house, 1 kW out of the grid, 1 kWh above the reserve: a run of 0,5 kW from
// 17:00 needs 0,5 kWh of the hour before it and 1 kWh of its own.
func TestHouseDrainsTheBatteryBeforeTheRun(t *testing.T) {
	w, h := dryHouse(t)
	famtest.Do[energy.Stored](w, "adam", "energy_config_set", args{"version": 2, "config": config(args{
		"max_import_kw": 1, "battery_usable_kwh": 2.5, "battery_reserve_pct": 20, "battery_discharge_kw": 1,
		"roles": args{"load_power": args{"alias": "l1"}, "battery_soc": args{"alias": "soc"}, "price_buy": args{"alias": "buy"}}})})
	h.set("l1", state{value: "1.5", unit: "kW"})
	appliance(w, "bojler", "", 60, 0.5)
	ask := func(start string) args {
		return args{"appliances": []string{"bojler"}, "deadline": "20:00", "start": at16(start)}
	}
	// From now it fits exactly; a quarter later the house has taken the rest.
	w.Refused("adam", "energy_remind", ask("17:00"), domain.ErrStateConflict)
	w.Refused("adam", "energy_remind", ask("16:15"), domain.ErrStateConflict)
	a := famtest.Do[energy.Advice](w, "adam", "energy_plan", args{"appliances": []string{"bojler"}, "deadline": "20:00"})
	if !a.Possible || clock(a.Best.Start) != "16:00" || a.Alternative != nil {
		t.Fatalf("%+v %+v", a.Best, a.Alternative)
	}
	// With 1,5 kWh it is just enough.
	h.set("soc", state{value: "80", unit: "%"})
	famtest.Do[energy.Reminder](w, "adam", "energy_remind", args{"appliances": []string{"bojler"}, "deadline": "20:00", "start": at16("17:00")})
}

// Z45: settings changed while a confirmation is computed never pass as those it
// was checked against.
func TestSettingsChangedDuringAConfirmation(t *testing.T) {
	w, h := dryHouse(t)
	reading, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	gate := func(string) {
		once.Do(func() {
			close(reading)
			<-release
		})
	}
	h.onRead.Store(&gate)
	var r energy.Reminder
	var confirmErr, setErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		r, confirmErr = famtest.Try[energy.Reminder](w, "adam", "energy_remind",
			args{"appliances": []string{"pračka"}, "deadline": "20:00", "start": at16("16:00")})
	})
	<-reading // the settings are loaded, the values are being read
	set := make(chan struct{})
	wg.Go(func() {
		defer close(set)
		raw, _ := json.Marshal(args{"version": 2, "config": config(args{"max_import_kw": 0.5})})
		_, setErr = w.Runner.Do(ctx, w.IDs["adam"], "energy_config_set", raw)
	})
	waitForLock(t, w, set)
	close(release)
	wg.Wait()
	w.Must(setErr)
	if confirmErr != nil {
		refusedAs(t, confirmErr, domain.ErrStateConflict)
		return
	}
	if got := task(w, r.TodoID).Text(); !strings.Contains(got, "Nastavení energie se od potvrzení změnilo") {
		t.Fatal(got)
	}
}

// A house without settings has nothing that could have changed.
func TestNoSettingsAreNotChangedSettings(t *testing.T) {
	w := famtest.New(t, catalog)
	connect(t, w)
	appliance(w, "pračka", "", 60, 2)
	r := famtest.Do[energy.Reminder](w, "adam", "energy_remind", args{"appliances": []string{"pračka"}})
	if got := task(w, r.TodoID).Text(); strings.Contains(got, "změnilo") {
		t.Fatal(got)
	}
}
