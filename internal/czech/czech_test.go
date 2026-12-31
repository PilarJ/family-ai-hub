package czech

import (
	"slices"
	"testing"
)

func TestNormalize(t *testing.T) {
	for in, want := range map[string]string{
		"Příliš žluťoučký KŮŇ": "prilis zlutoucky kun",
		"ďábelské ÓDY":         "dabelske ody",
		"":                     "",
	} {
		if got := Normalize(in); got != want {
			t.Errorf("Normalize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestInflectionsShareStem(t *testing.T) {
	groups := [][]string{
		{"sobota", "sobotu", "soboty", "sobotě", "sobotou", "sobotní", "sobotního", "sobotním", "sobotách", "Sobotami", "sobotni"},
		{"výlet", "výletu", "výlety", "výletem", "výletů", "výletech", "výletům", "výletní", "vylet"},
		{"dárek", "dárku", "dárky", "dárkem", "dárků", "darek"},
		{"Praha", "Prahy", "Praze", "Prahou"},
		{"ruka", "ruce", "rukou"},
		{"rodina", "rodiny", "rodinný", "rodinného", "rodinné"},
		{"zahrada", "zahradě", "zahradní"},
		{"nákup", "nákupy", "nákupní"},
		{"škola", "školy", "škole", "školní"},
		{"auto", "auta", "autem", "autě"},
		{"oběd", "obědy", "obědem"},
		{"děti", "dětí", "dětem", "dětmi", "dětech"},
		{"lékař", "lékaři", "lékaře"},
		{"termín", "termíny", "termínu"},
		{"Adam", "Adamovi", "Adamův", "Adama"},
	}
	for _, g := range groups {
		want := Tokens(g[0])
		for _, w := range g[1:] {
			if got := Tokens(w); !slices.Equal(got, want) {
				t.Errorf("Tokens(%q) = %v, want %v (as %q)", w, got, want, g[0])
			}
		}
	}
}

func TestDifferentWordsDoNotMatch(t *testing.T) {
	for _, p := range [][2]string{
		{"sobota", "neděle"}, {"výlet", "výlov"}, {"dárek", "dar"}, {"kolo", "kolej"},
		{"pondělí", "pátek"}, {"voda", "vata"}, {"škola", "skála"}, {"okno", "oko"},
		{"2025", "2026"},
	} {
		if a, b := Tokens(p[0]), Tokens(p[1]); slices.Equal(a, b) {
			t.Errorf("%q and %q share stem %v", p[0], p[1], a)
		}
	}
}

func TestTokensAndVector(t *testing.T) {
	got := Tokens("A v sobotu se jede na výlet, na VÝLET! Kód: A12-34.")
	want := []string{"sobot", "jed", "vylt", "vylt", "kod", "a12", "34"}
	if !slices.Equal(got, want) {
		t.Errorf("Tokens = %v, want %v", got, want)
	}
	if v := Vector("výlet výlety sobota"); !slices.Equal(v, []string{"sobot", "vylt"}) {
		t.Errorf("Vector = %v", v)
	}
	if v := Vector("a i o na se — !!"); v == nil || len(v) != 0 {
		t.Errorf("Vector of stop words must be empty and non-nil, got %#v", v)
	}
}
