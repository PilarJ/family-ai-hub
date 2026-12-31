package czech

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Matching of a typed query against the words of one record. There is
// deliberately no dictionary shared between records: a query is compared only
// with the words of the records its caller may read, so nothing can be learned
// about the others.

// Index returns the words of text in the form Query.Score reads: sorted, unique,
// separated by spaces.
func Index(text string) string {
	w := Words(text)
	slices.Sort(w)
	return strings.Join(slices.Compact(w), " ")
}

// Match classes of one query word, best wins.
const (
	matchNone uint64 = iota
	matchTypo
	matchPrefix
	matchStem
)

// maxTerms bounds a query: Score keeps two bits per term in a uint64.
const maxTerms = 32

type term struct {
	word, stem   []rune
	text, root   string
	typos, roots int // edits allowed against a word and against a stem
}

// Query is one parsed search text. It is not safe for concurrent use.
type Query struct {
	terms []term
	seen  map[string]uint64 // classes of every term for a record word
}

// NewQuery keeps at most limit words of text, one per stem.
func NewQuery(text string, limit int) *Query {
	q := &Query{seen: map[string]uint64{}}
	for _, w := range Words(text) {
		s := stem(w)
		if len(q.terms) >= min(limit, maxTerms) || slices.ContainsFunc(q.terms, func(t term) bool { return t.root == s }) {
			continue
		}
		t := term{word: []rune(w), stem: []rune(s), text: w, root: s}
		// Numbers, dates and codes must be written as they are.
		if !strings.ContainsFunc(w, unicode.IsDigit) {
			t.typos, t.roots = budget(len(t.word)), min(budget(len(t.word)), budget(len(t.stem)))
		}
		q.terms = append(q.terms, t)
	}
	return q
}

// budget is the number of typos tolerated in a word of n letters.
func budget(n int) int {
	switch {
	case n >= 8:
		return 2
	case n >= 4:
		return 1
	}
	return 0
}

// Terms returns the query words; empty means nothing can match.
func (q *Query) Terms() []string {
	out := make([]string, len(q.terms))
	for i, t := range q.terms {
		out[i] = t.text
	}
	return out
}

// Score rates the words of a record (see Index); 0 means no match. More matched
// query words rank higher; among equals, exact and stem matches rank above
// prefixes and prefixes above typos.
func (q *Query) Score(words string) int {
	var best [maxTerms]uint64
	for words != "" {
		var w string
		w, words, _ = strings.Cut(words, " ")
		classes, ok := q.seen[w]
		if !ok {
			classes = q.classify(w)
			q.seen[strings.Clone(w)] = classes
		}
		for i := 0; classes != 0; i, classes = i+1, classes>>2 {
			best[i] = max(best[i], classes&3)
		}
	}
	score := 0
	for _, class := range best[:len(q.terms)] {
		switch class {
		case matchStem:
			score += 10100
		case matchPrefix:
			score += 10001
		case matchTypo:
			score += 10000
		}
	}
	return score
}

func (q *Query) classify(w string) (classes uint64) {
	if w == "" {
		return 0
	}
	root := stem(w)
	var wordRunes, rootRunes []rune
	n, m := utf8.RuneCountInString(w), utf8.RuneCountInString(root)
	for i, t := range q.terms {
		class := matchNone
		switch {
		case w == t.text || root == t.root:
			class = matchStem
		case len(t.word) >= 2 && strings.HasPrefix(w, t.text):
			class = matchPrefix
		default:
			if t.typos > 0 && abs(n-len(t.word)) <= t.typos {
				if wordRunes == nil {
					wordRunes = []rune(w)
				}
				if within(t.word, wordRunes, t.typos) {
					class = matchTypo
				}
			}
			// The same word with another ending, mistyped in its stem.
			if class == matchNone && t.roots > 0 && abs(m-len(t.stem)) <= t.roots {
				if rootRunes == nil {
					rootRunes = []rune(root)
				}
				if within(t.stem, rootRunes, t.roots) {
					class = matchTypo
				}
			}
		}
		classes |= class << (2 * i)
	}
	return classes
}

func abs(n int) int { return max(n, -n) }

// within reports whether a and b differ by at most limit edits: a letter
// inserted, deleted, replaced, or two neighbours swapped. Both are at most
// maxToken runes long.
func within(a, b []rune, limit int) bool {
	var rows [3][maxToken + 1]int
	prev2, prev, cur := &rows[0], &rows[1], &rows[2]
	for j := range len(b) + 1 {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		lowest := i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			d := min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
			if i > 1 && j > 1 && a[i-1] == b[j-2] && a[i-2] == b[j-1] {
				d = min(d, prev2[j-2]+1)
			}
			cur[j] = d
			lowest = min(lowest, d)
		}
		if lowest > limit {
			return false
		}
		prev2, prev, cur = prev, cur, prev2
	}
	return prev[len(b)] <= limit
}
