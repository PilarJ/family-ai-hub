package lists

import (
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"familyhub/internal/czech"
	"familyhub/internal/i18n"
)

// Line is one thing to buy as it was said: "půl kila mouky".
type Line struct {
	Name     string
	Quantity *float64
	Unit     string // canonical; empty only without a quantity
}

type measure struct {
	unit   string
	factor float64
	// counted words mean a unit only after a number: "tea bags" is a name.
	counted bool
}

// unitWords are Czech, written without diacritics, and English. Smaller units are
// stored converted, so that only g, kg, ml and l remain of weights and volumes.
var unitWords = func() map[string]measure {
	m := map[string]measure{}
	add := func(unit string, factor float64, words string) {
		for _, w := range strings.Fields(words) {
			m[w] = measure{unit: unit, factor: factor}
		}
	}
	add("g", 1, "g gram gramy gramu")
	add("g", 10, "dkg dag deka")
	add("kg", 1, "kg kilo kila kil kilogram kilogramy kilogramu")
	add("ml", 1, "ml mililitr mililitry mililitru")
	add("ml", 10, "cl")
	add("ml", 100, "dl deci")
	add("l", 1, "l litr litry litru")
	add("ks", 1, "ks kus kusy kusu x ×")
	add("bal", 1, "bal baleni balicek balicky balicku balik baliky baliku")
	add("lahev", 1, "lahev lahve lahvi flaska flasky flasek")
	add("plechovka", 1, "plechovka plechovky plechovek")
	add("sklenice", 1, "sklenice sklenic sklenicka sklenicky sklenicek")
	add("krabice", 1, "krabice krabic krabicka krabicky krabicek")
	add("pytel", 1, "pytel pytle pytlu pytlik pytliky pytliku sacek sacky sacku")
	add("svazek", 1, "svazek svazky svazku")
	add("g", 1, "grams")
	add("kg", 1, "kilos kilograms")
	add("ml", 1, "millilitre millilitres milliliter milliliters")
	add("l", 1, "litre litres liter liters")
	add("ks", 1, "pc pcs piece pieces")
	for unit, words := range map[string]string{
		"bal": "pack packs packet packets", "lahev": "bottle bottles", "plechovka": "can cans tin tins",
		"sklenice": "jar jars", "krabice": "box boxes carton cartons", "pytel": "bag bags sack sacks", "svazek": "bunch bunches",
	} {
		for _, w := range strings.Fields(words) {
			m[w] = measure{unit: unit, factor: 1, counted: true}
		}
	}
	return m
}()

var numberWords = map[string]float64{
	"jeden": 1, "jedna": 1, "jedno": 1, "jednu": 1, "dva": 2, "dve": 2, "tri": 3, "ctyri": 4, "pet": 5,
	"sest": 6, "sedm": 7, "osm": 8, "devet": 9, "deset": 10, "jedenact": 11, "dvanact": 12, "patnact": 15,
	"dvacet": 20, "tricet": 30, "padesat": 50, "sto": 100, "pul": 0.5, "ctvrt": 0.25,
	"one": 1, "two": 2, "three": 3, "four": 4, "five": 5, "six": 6, "seven": 7, "eight": 8, "nine": 9,
	"eleven": 11, "twelve": 12, "fifteen": 15, "twenty": 20, "thirty": 30, "fifty": 50, "hundred": 100,
	"half": 0.5, "quarter": 0.25,
}

// "ten" is a Czech word too ("ten sýr": that cheese), so only English reads it as a number.
func init() {
	if i18n.English {
		numberWords["ten"] = 10
	}
}

const maxQuantity = 100000

// ParseLine reads the quantity and the unit from the start or the end of a
// line. What it does not understand stays in the name.
func ParseLine(s string) Line {
	words := strings.Fields(s)
	whole := Line{Name: strings.Join(words, " ")}
	if q, unit, n := amountAt(words); n > 0 && n < len(words) {
		rest := words[n:]
		if len(rest) > 1 && word(rest[0]) == "of" { // "2 cans of tomatoes"
			rest = rest[1:]
		}
		return Line{Name: strings.Join(rest, " "), Quantity: &q, Unit: unit}
	}
	// "mléko 2 l", "rohlíky 10x": at the end only with a unit.
	for n := min(3, len(words)-1); n > 0; n-- {
		tail := words[len(words)-n:]
		q, unit, used := amountAt(tail)
		if used == n && hasUnit(tail) {
			return Line{Name: strings.Join(words[:len(words)-n], " "), Quantity: &q, Unit: unit}
		}
	}
	return whole
}

func word(s string) string { return czech.Normalize(strings.TrimRight(s, ".")) }

func hasUnit(words []string) bool {
	for _, w := range words {
		w = word(w)
		if _, ok := unitWords[w]; ok {
			return true
		}
		if _, m, ok := glued(w); ok && m.unit != "" {
			return true
		}
	}
	return false
}

// glued splits "500g" or "2x"; a bare number has no unit.
func glued(w string) (float64, measure, bool) {
	i := strings.IndexFunc(w, func(r rune) bool { return !unicode.IsDigit(r) && !strings.ContainsRune(",./", r) })
	if i < 0 {
		i = len(w)
	}
	n, ok := number(w[:i])
	if !ok {
		return 0, measure{}, false
	}
	if i == len(w) {
		return n, measure{}, true
	}
	m, ok := unitWords[w[i:]]
	return n, m, ok
}

func number(s string) (float64, bool) {
	if a, b, ok := strings.Cut(s, "/"); ok {
		x, errX := strconv.Atoi(a)
		y, errY := strconv.Atoi(b)
		if errX != nil || errY != nil || y == 0 || x <= 0 {
			return 0, false
		}
		return float64(x) / float64(y), true
	}
	if s == "" || !unicode.IsDigit(rune(s[0])) {
		return 0, false
	}
	n, err := strconv.ParseFloat(strings.Replace(s, ",", ".", 1), 64)
	return n, err == nil && n > 0 && n <= maxQuantity
}

// amountAt reads an amount at the start of words and says how many it took.
func amountAt(words []string) (q float64, unit string, used int) {
	if len(words) == 0 {
		return 0, "", 0
	}
	w := word(words[0])
	if n, ok := numberWords[w]; ok {
		q, used = n, 1
		switch {
		case w == "tri" && len(words) > 1 && word(words[1]) == "ctvrte":
			q, used = 0.75, 2
		case len(words) > 2 && word(words[1]) == "a" && word(words[2]) == "pul":
			q, used = q+0.5, 3
		case w == "three" && len(words) > 1 && (word(words[1]) == "quarter" || word(words[1]) == "quarters"):
			q, used = 0.75, 2
		case len(words) > 3 && word(words[1]) == "and" && word(words[2]) == "a" && word(words[3]) == "half":
			q, used = q+0.5, 4
		case w == "half" && len(words) > 2 && word(words[1]) == "a":
			if _, ok := unitWords[word(words[2])]; ok {
				used = 2 // "half a kilo"
			}
		}
	} else if n, m, ok := glued(w); ok {
		if m.unit != "" {
			return round(n * m.factor), m.unit, 1
		}
		q, used = n, 1
	} else if m, ok := unitWords[w]; ok && len(w) > 2 && m.unit != "ks" && !m.counted {
		return m.factor, m.unit, 1 // "kilo mouky"
	} else {
		return 0, "", 0
	}
	if used < len(words) {
		if m, ok := unitWords[word(words[used])]; ok {
			return round(q * m.factor), m.unit, used + 1
		}
	}
	return q, "ks", used
}

// unitOf normalises a unit given on its own.
func unitOf(s string, q float64) (float64, string) {
	w := word(strings.TrimSpace(s))
	if w == "" {
		return q, "ks"
	}
	if m, ok := unitWords[w]; ok {
		return round(q * m.factor), m.unit
	}
	return q, strings.ToLower(strings.TrimSpace(s))
}

// base gives what a unit can be added to, and how many base units it is.
func base(unit string) (family string, factor float64) {
	switch unit {
	case "kg":
		return "g", 1000
	case "l":
		return "ml", 1000
	}
	return unit, 1
}

func round(q float64) float64 { return math.Round(q*1000) / 1000 }

// matchKey is the same for the forms of one name: mléko, mléka, mlék. Words the
// search would drop, such as "bez", are kept: they tell goods apart.
func matchKey(name string) string {
	var out []string
	for _, w := range strings.Fields(czech.Normalize(name)) {
		w = strings.Trim(w, ".,;:!?()\"'„“-")
		if w == "" {
			continue
		}
		if t := czech.Tokens(w); len(t) == 1 {
			w = t[0]
		}
		out = append(out, w)
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

// alike: one name says everything the other does ("mléko" and "polotučné
// mléko"). Such items are offered for merging, never merged by themselves.
func alike(a, b string) bool {
	x, y := strings.Fields(a), strings.Fields(b)
	if len(x) > len(y) {
		x, y = y, x
	}
	if len(x) == 0 {
		return false
	}
	for _, w := range x {
		if !slices.Contains(y, w) {
			return false
		}
	}
	return true
}

func amount(q *float64, unit string) string {
	if q == nil {
		return ""
	}
	return i18n.Decimal(strconv.FormatFloat(*q, 'f', -1, 64)) + " " + UnitName(unit, *q)
}

// unitNames are the English words for the stored units, for one and for more.
// "balení" is how the pantry and the inventory write a pack.
var unitNames = map[string][2]string{
	"ks": {"pc", "pcs"}, "bal": {"pack", "packs"}, "balení": {"pack", "packs"}, "lahev": {"bottle", "bottles"},
	"plechovka": {"can", "cans"}, "sklenice": {"jar", "jars"}, "krabice": {"box", "boxes"},
	"pytel": {"bag", "bags"}, "svazek": {"bunch", "bunches"},
}

// UnitName is the unit as people see it next to a quantity. The stored unit and
// the one in JSON stay; the parser reads the English words back. A unit that is
// not listed is shown as it is.
func UnitName(unit string, quantity float64) string {
	names, ok := unitNames[unit]
	switch {
	case !i18n.English || !ok:
		return unit
	case quantity == 1:
		return names[0]
	}
	return names[1]
}
