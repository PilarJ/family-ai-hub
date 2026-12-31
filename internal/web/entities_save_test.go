package web

import (
	"net/http"
	"regexp"
	"slices"
	"testing"

	"familyhub/internal/home"
)

// Every row of one save speaks about the list as it was shown, whatever the
// other rows do to the aliases.
func TestEntitiesSaveRows(t *testing.T) {
	start := []home.Entity{
		{Alias: "a", EntityID: "sensor.one", Label: "One", Unit: "kW"},
		{Alias: "b", EntityID: "sensor.two", Label: "Two"},
	}
	version := func(s *settingsApp) string {
		t.Helper()
		m := regexp.MustCompile(`name="version" value="([^"]+)"`).FindStringSubmatch(s.status(s.get("adam", "/settings/home/entities"), 200))
		if m == nil {
			t.Fatal("no version in the form")
		}
		return m[1]
	}
	row := func(n, id, orig, include, alias string) []string {
		out := []string{"row", n, "id_" + n, id, "orig_" + n, orig, "alias_" + n, alias, "label_" + n, "x " + id}
		if include != "" {
			out = append(out, "include_"+n, include)
		}
		return out
	}
	save := func(s *settingsApp, want int, rows ...[]string) {
		t.Helper()
		form := []string{"version", version(s)}
		for _, r := range rows {
			form = append(form, r...)
		}
		s.status(s.post("adam", "/settings/home/entities", form...), want)
	}
	for name, c := range map[string]struct {
		rows   [][]string
		status int
		want   []string // alias=entity_id/unit
	}{
		"shift": {[][]string{row("0", "sensor.one", "a", "1", "b"), row("1", "sensor.two", "b", "1", "c")},
			http.StatusSeeOther, []string{"b=sensor.one/kW", "c=sensor.two/"}},
		"swap": {[][]string{row("0", "sensor.one", "a", "1", "b"), row("1", "sensor.two", "b", "1", "a")},
			http.StatusSeeOther, []string{"b=sensor.one/kW", "a=sensor.two/"}},
		"rename over an unticked one": {[][]string{row("0", "sensor.one", "a", "1", "b"), row("1", "sensor.two", "b", "", "b")},
			http.StatusSeeOther, []string{"b=sensor.one/kW"}},
		"same alias twice": {[][]string{row("0", "sensor.one", "a", "1", "b")},
			http.StatusBadRequest, []string{"a=sensor.one/kW", "b=sensor.two/"}},
		"same entity twice": {[][]string{row("0", "sensor.three", "", "1", "c"), row("1", "sensor.three", "", "1", "d")},
			http.StatusBadRequest, []string{"a=sensor.one/kW", "b=sensor.two/"}},
		"same row twice": {[][]string{row("0", "sensor.one", "a", "1", "c"), row("1", "sensor.one", "a", "1", "d")},
			http.StatusBadRequest, []string{"a=sensor.one/kW", "b=sensor.two/"}},
	} {
		s := newSettingsApp(t, false)
		if err := s.dir.SaveHA("http://192.168.1.10:8123", haSecret); err != nil {
			t.Fatal(err)
		}
		if err := s.dir.SaveEntities(start); err != nil {
			t.Fatal(err)
		}
		save(s, c.status, c.rows...)
		list, err := s.dir.Entities()
		if err != nil {
			t.Fatal(name, err)
		}
		var got []string
		for _, e := range list {
			got = append(got, e.Alias+"="+e.EntityID+"/"+e.Unit)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}

	// A page loaded before somebody else's change does not overwrite it.
	s := newSettingsApp(t, false)
	if err := s.dir.SaveHA("http://192.168.1.10:8123", haSecret); err != nil {
		t.Fatal(err)
	}
	if err := s.dir.SaveEntities(start); err != nil {
		t.Fatal(err)
	}
	old := version(s)
	if err := s.dir.SaveEntities(start[:1]); err != nil {
		t.Fatal(err)
	}
	body := s.status(s.post("adam", "/settings/home/entities", append([]string{"version", old}, row("0", "sensor.one", "a", "", "a")...)...), http.StatusConflict)
	if list, _ := s.dir.Entities(); len(list) != 1 {
		t.Error("overwritten", list, body)
	}
}
