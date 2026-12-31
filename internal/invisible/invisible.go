// Package invisible is the one list of characters that hide text from whoever
// reads it. The gateway removes them from descriptions, pages spell them out and
// what other servers answer reaches the AI client without them.
package invisible

import (
	"fmt"
	"strings"
	"unicode"
)

// Rune reports a character that shows nothing or changes the reading order:
// controls other than line break and tab, bidirectional and other format
// characters (tags included), line and paragraph separators, variation selectors
// and fillers.
func Rune(r rune) bool {
	return r != '\n' && r != '\t' && (unicode.IsControl(r) ||
		unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point))
}

// Blank reports a character that looks like a space and is not one.
func Blank(r rune) bool {
	const brailleBlank = '\u2800'
	return r != ' ' && unicode.Is(unicode.Zs, r) || r == brailleBlank
}

// Show spells out both kinds as [U+XXXX]: for text that is to be judged
// character by character, such as the arguments of an order.
func Show(s string) string { return spell(s, false) }

// Readable is Show for text that is only read: the no-break spaces that are
// ordinary in Czech become plain ones and what emoji and some scripts are
// written with stays.
func Readable(s string) string { return spell(s, true) }

func spell(s string, readable bool) string {
	runes := []rune(s)
	var b strings.Builder
	for i, r := range runes {
		switch {
		case readable && (r == '\u00a0' || r == '\u202f'):
			b.WriteByte(' ')
		case (Rune(r) || Blank(r)) && !(readable && neededAt(runes, i)):
			fmt.Fprintf(&b, "[U+%04X]", r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Clean removes what hides text and writes look-alike spaces as plain ones: for
// text handed to an AI client, where hidden text can carry instructions. The
// joiners and selectors that emoji and some scripts are written with stay.
func Clean(s string) string {
	runes := []rune(s)
	var b strings.Builder
	for i, r := range runes {
		switch {
		case Blank(r):
			b.WriteByte(' ')
		case !Rune(r) || neededAt(runes, i):
			b.WriteRune(r)
		}
	}
	return b.String()
}

// neededAt is needed for one character of a text.
func neededAt(runes []rune, i int) bool {
	at := func(i int) rune {
		if i < 0 || i >= len(runes) {
			return 0
		}
		return runes[i]
	}
	return needed(at(i-2), at(i-1), runes[i], at(i+1))
}

// pictograph reports a symbol an emoji can be made of.
func pictograph(r rune) bool {
	return r > 0x7f && (unicode.IsSymbol(r) || r == '\u203c' || r == '\u2049' || r == '\u3030' || r == '\u303d')
}

// joining are the scripts whose spelling uses the joiners.
var joining = []*unicode.RangeTable{unicode.Arabic, unicode.Syriac, unicode.Nko, unicode.Devanagari, unicode.Bengali,
	unicode.Gurmukhi, unicode.Gujarati, unicode.Oriya, unicode.Tamil, unicode.Telugu, unicode.Kannada, unicode.Malayalam,
	unicode.Sinhala, unicode.Myanmar, unicode.Khmer, unicode.Mongolian}

// needed reports an invisible character that changes how its visible
// neighbours are drawn, so removing it would change the text.
func needed(before, prev, r, next rune) bool {
	switch r {
	case '\ufe0e', '\ufe0f': // text or emoji style of the symbol before
		return pictograph(prev) || next == '\u20e3' && strings.ContainsRune("#*0123456789", prev)
	case '\u200c', '\u200d':
		for _, script := range joining {
			if unicode.Is(script, prev) && unicode.Is(script, next) {
				return true
			}
		}
		// An emoji sequence: woman, joiner, cooking.
		return r == '\u200d' && pictograph(next) && (pictograph(prev) || prev == '\ufe0f' && pictograph(before))
	}
	return false
}
