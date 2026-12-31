// Package czech prepares Czech text for full text search: accent folding, stop
// words and a light stemmer. Index and query must both go through it.
package czech

import (
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/runes"
	"golang.org/x/text/transform"
	"golang.org/x/text/unicode/norm"
)

// maxToken bounds a lexeme; PostgreSQL rejects very long ones.
const maxToken = 64

// Normalize lowercases s and strips diacritics.
func Normalize(s string) string {
	t := transform.Chain(norm.NFD, runes.Remove(runes.In(unicode.Mn)), norm.NFC)
	out, _, err := transform.String(t, strings.ToLower(s))
	if err != nil {
		return strings.ToLower(s)
	}
	return out
}

// Words returns all words and numbers in order, normalised but not stemmed,
// without stop words.
func Words(text string) []string {
	words := strings.FieldsFunc(Normalize(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	out := words[:0]
	for _, w := range words {
		if stopWords[w] {
			continue
		}
		if r := []rune(w); len(r) > maxToken {
			w = string(r[:maxToken])
		}
		out = append(out, w)
	}
	return out
}

// Tokens returns the stems of Words.
func Tokens(text string) []string {
	out := Words(text)
	for i, w := range out {
		out[i] = stem(w)
	}
	return out
}

// Vector returns the sorted unique tokens, suitable for array_to_tsvector.
func Vector(text string) []string {
	t := Tokens(text)
	slices.Sort(t)
	return slices.Compact(t)
}

// The list is written without diacritics. "byt" (flat) is deliberately absent.
var stopWords = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(`a aby ale ani asi az bez bude budeme budes budete budou budu by byl byla byli bylo byly
		bych bys byste co coz do ho i jak jako je jeho jej jeji jejich jemu jen jenz jeste ji jich jim jimi jsem jsi jsme jsou
		jste k kam kde kdo kdy kdyz ke ktera ktere kteri kterou ktery ku ma me mezi mi mne mnou muj moje mu my na nad nam nami
		nas nasi ne nebo nez ni nich nim o od ode on ona oni ono pak po pod podle pokud pred pres pri pro proc proto protoze
		s se si sve svuj ta tak take takze tam te tedy tem ten tento teto tim to tohle toho tohoto tom tomto tomu tu ty u uz
		v vam vami vas vase ve vsak vy z za ze`) {
		m[w] = true
	}
	return m
}()

// stem is the light Czech stemmer of Dolamic and Savoy (as in Lucene), adapted
// to accent-free input. Case endings that would cut into common nouns once
// accents are gone (-etem, -es, -os, -us, -at) are left out, and soft
// adjectives (-ní) are reduced to the noun stem.
func stem(w string) string {
	r := []rune(w)
	if slices.ContainsFunc(r, unicode.IsDigit) {
		return w
	}
	w = stripEnding(w)
	// Possessive adjectives: Adamův, Evin.
	if len(w) > 5 && (strings.HasSuffix(w, "ov") || strings.HasSuffix(w, "uv") || strings.HasSuffix(w, "in")) {
		w = w[:len(w)-2]
	}
	// rodinný -> rodina
	if len(w) > 3 && strings.HasSuffix(w, "nn") {
		w = w[:len(w)-1]
	}
	r = []rune(w)
	n := len(r)
	// Fleeting e: dárek / dárku.
	if n >= 4 && r[n-2] == 'e' {
		r = append(r[:n-2], r[n-1])
		n--
	}
	// Palatalisation: ruka / ruce, Praha / Praze.
	if n >= 3 {
		switch r[n-1] {
		case 'c':
			r[n-1] = 'k'
		case 'z':
			r[n-1] = 'h'
		}
	}
	return string(r)
}

var endings = [][]string{
	{"atech"},
	{"atum"},
	{"niho", "nimu", "nimi", "nich"},
	{"ech", "ich", "eho", "emi", "emu", "iho", "imu", "imi", "ach", "ata", "aty", "ych", "ama", "ami", "ove", "ovi", "ymi", "nim"},
	{"em", "im", "um", "am", "ym", "mi", "ou", "ni"},
	{"a", "e", "i", "o", "u", "y"},
}

// stripEnding removes the longest case ending that leaves at least three letters.
func stripEnding(w string) string {
	for _, group := range endings {
		for _, e := range group {
			if s, ok := strings.CutSuffix(w, e); ok && len([]rune(s)) >= 3 {
				return s
			}
		}
	}
	return w
}
