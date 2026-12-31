package czech

import (
	"strings"
	"testing"
)

// level returns how well a one-word query matches a one-word record:
// 3 exact or stem, 2 prefix, 1 typo, 0 none.
func level(query, word string) int {
	s := NewQuery(query, 32).Score(Index(word))
	switch {
	case s == 0:
		return 0
	case s%100 == 1:
		return 2
	case s/100%100 == 1:
		return 3
	}
	return 1
}

func TestMatchLevels(t *testing.T) {
	for _, c := range []struct {
		query, word string
		want        int
	}{
		{"sobota", "sobotu", 3}, // stem
		{"vylet", "Výlet", 3},   // accents
		{"Karl", "Karlštejn", 2},
		{"ka", "Karlštejn", 2},
		{"k", "Karlštejn", 0}, // one letter would match everything
		{"dovole", "dovolená", 2},
		{"vylrt", "výlet", 1},         // substitution
		{"vyet", "výlet", 1},          // deletion
		{"vyllet", "výlet", 1},        // insertion
		{"vyelt", "výlet", 1},         // swapped neighbours are one edit
		{"sbota", "sobotu", 1},        // typo compared on stems
		{"vylrr", "výlet", 0},         // two edits, five letters
		{"pse", "pes", 0},             // three letters get no typo
		{"karlstain", "Karlštejn", 1}, // two edits from eight letters
		{"karlsatin", "Karlštejn", 0},
		{"narozeniyn", "narozeniny", 1},
		{"2025", "2026", 0}, // numbers must match as written
		{"202", "2026", 2},
	} {
		if got := level(c.query, c.word); got != c.want {
			t.Errorf("level(%q, %q) = %d, want %d", c.query, c.word, got, c.want)
		}
	}
}

func TestScoreOrder(t *testing.T) {
	q := NewQuery("výlet bal", 32)
	score := func(text string) int { return q.Score(Index(text)) }
	ordered := []string{
		"výlet balónem",   // two words: exact and exact/prefix
		"vylrt balónem",   // two words: typo and prefix
		"výlet na hrad",   // one exact
		"baldachýn",       // one prefix
		"vylrt",           // one typo
		"oběd u babičky.", // nothing
	}
	for i := 1; i < len(ordered); i++ {
		if a, b := score(ordered[i-1]), score(ordered[i]); a <= b {
			t.Errorf("%q (%d) must rank above %q (%d)", ordered[i-1], a, ordered[i], b)
		}
	}
	if score(ordered[len(ordered)-1]) != 0 {
		t.Error("unrelated text matched")
	}
}

func TestQueryLimitsAndSpecialCharacters(t *testing.T) {
	for _, text := range []string{"", "  ", "a v na", "%_*:&|!()<>\\\"'", "\u0000"} {
		if NewQuery(text, 32).Score(Index("cokoliv drop table")) != 0 {
			t.Errorf("%q matched", text)
		}
	}
	if got := NewQuery("sobota sobotu soboty výlet", 32).Terms(); len(got) != 2 {
		t.Errorf("terms with the same stem are not merged: %q", got)
	}
	if got := NewQuery(strings.Repeat("slovo ", 5)+"jedna dvě tři čtyři", 3).Terms(); len(got) != 3 {
		t.Errorf("term limit: %q", got)
	}
}

func TestIndex(t *testing.T) {
	if got := Index("Na výlet, na VÝLET a 2x do ZOO!"); got != "2x vylet zoo" {
		t.Errorf("Index = %q", got)
	}
}
