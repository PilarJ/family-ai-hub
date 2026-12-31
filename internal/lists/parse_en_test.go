package lists

import "testing"

func TestParseLineEnglish(t *testing.T) {
	for in, want := range map[string]struct {
		name, amount string
	}{
		"two milks":                     {"milks", "2 ks"},
		"2 l of milk":                   {"milk", "2 l"},
		"half a kilo of flour":          {"flour", "0,5 kg"},
		"two and a half litres of milk": {"milk", "2,5 l"},
		"3 cans of tomatoes":            {"tomatoes", "3 plechovka"},
		"milk 2 bottles":                {"milk", "2 lahev"},
		"tea bags":                      {"tea bags", ""},
		"can opener":                    {"can opener", ""},
		"half a cake":                   {"a cake", "0,5 ks"},
	} {
		got := ParseLine(in)
		if got.Name != want.name || amount(got.Quantity, got.Unit) != want.amount {
			t.Errorf("%q: %q %q, want %q %q", in, got.Name, amount(got.Quantity, got.Unit), want.name, want.amount)
		}
	}
}
