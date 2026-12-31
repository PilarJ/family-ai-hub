package main

import (
	"os"
	"regexp"
	"slices"
	"testing"
)

// B03 has to try every settings route there is.
func TestSettingsRoutesAreAllTried(t *testing.T) {
	raw, err := os.ReadFile("../../internal/web/settings.go")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string][]string{}
	for _, m := range regexp.MustCompile(`"(GET|POST) (/settings[^"]*)"`).FindAllStringSubmatch(string(raw), -1) {
		found[m[1]] = append(found[m[1]], m[2])
	}
	for method, tried := range map[string][]string{"GET": settingsGET, "POST": settingsPOST} {
		want := slices.Sorted(slices.Values(found[method]))
		if got := slices.Sorted(slices.Values(tried)); !slices.Equal(got, want) {
			t.Errorf("%s: tried %v, the web has %v", method, got, want)
		}
	}
}

func TestTypingIsJudgedOnItsOwn(t *testing.T) {
	ok := opReport{latency: latency{N: 10, P95: 100}}
	for name, o := range map[string]opReport{
		"slow": {latency: latency{N: 10, P95: 100.1}}, "empty": {}, "failed": {latency: ok.latency, Errors: 1},
	} {
		if typingMeets(o) {
			t.Error(name, "passes")
		}
	}
	if !typingMeets(ok) {
		t.Error("the limit itself fails")
	}
}
