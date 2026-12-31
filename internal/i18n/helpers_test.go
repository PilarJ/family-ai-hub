package i18n

import "testing"

func TestDecimalFollowsTheLanguage(t *testing.T) {
	want := "1 234,50"
	if English {
		want = "1 234.50"
	}
	if got := Decimal("1 234.50"); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
