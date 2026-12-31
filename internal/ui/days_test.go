package ui

import (
	"testing"

	"familyhub/internal/i18n"
)

func TestInDaysBendsOnlyEnglish(t *testing.T) {
	want := map[int]string{1: "za 1 dní", 5: "za 5 dní"}
	if i18n.English {
		want = map[int]string{1: "in 1 day", 5: "in 5 days"}
	}
	for n, text := range want {
		if got := InDays(n); got != text {
			t.Errorf("%d: got %q, want %q", n, got, text)
		}
	}
}
