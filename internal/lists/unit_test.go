package lists

import (
	"testing"

	"familyhub/internal/i18n"
)

func TestUnitNameIsEnglishOnlyInEnglish(t *testing.T) {
	for _, c := range []struct {
		unit, czech, english string
		quantity             float64
	}{
		{"ks", "ks", "pc", 1},
		{"ks", "ks", "pcs", 3},
		{"lahev", "lahev", "bottles", 0.5},
		{"krabice", "krabice", "box", 1},
		{"kg", "kg", "kg", 2},
		{"sud", "sud", "sud", 2},
	} {
		want := c.czech
		if i18n.English {
			want = c.english
		}
		if got := UnitName(c.unit, c.quantity); got != want {
			t.Errorf("%s %v: got %q, want %q", c.unit, c.quantity, got, want)
		}
		// What is shown is read back as the stored unit.
		if _, unit := unitOf(UnitName(c.unit, c.quantity), 1); unit != c.unit {
			t.Errorf("%s: read back as %q", c.unit, unit)
		}
	}
}
