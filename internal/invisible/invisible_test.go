package invisible

import "testing"

func TestShow(t *testing.T) {
	for in, want := range map[string]string{
		"Řádek 1\n\tdva":         "Řádek 1\n\tdva",
		"a\ufe01b\u3164":         "a[U+FE01]b[U+3164]",
		"\u2028\u2029":           "[U+2028][U+2029]",
		"\u202e\u2066\u200b":     "[U+202E][U+2066][U+200B]",
		"\U000E0041\r\x00":       "[U+E0041][U+000D][U+0000]",
		"1\u00a0000\u3000\u2800": "1[U+00A0]000[U+3000][U+2800]",
	} {
		if got := Show(in); got != want {
			t.Errorf("Show(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestReadable(t *testing.T) {
	if got := Readable("1\u00a0000\u202fKč\u3000\u202e\U000E0041"); got != "1 000 Kč[U+3000][U+202E][U+E0041]" {
		t.Errorf("%q", got)
	}
	// What emoji are written with stays; in text judged by the character it does not.
	const family = "👨\u200d👩 ❤\ufe0f"
	if got := Readable(family + " a\u200db\ufe0f"); got != family+" a[U+200D]b[U+FE0F]" {
		t.Errorf("%q", got)
	}
	if got := Show("❤\ufe0f"); got != "❤[U+FE0F]" {
		t.Errorf("%q", got)
	}
}

func TestCleanRemovesWhatHidesText(t *testing.T) {
	for in, want := range map[string]string{
		"a\ufe01b\u3164\u2028c\u202e\U000E0041\u200b\r\n": "abc\n",
		"1\u00a0000\u202fKč\u3000x\u2800":                 "1 000 Kč x ",
		// Joiners and selectors stay where the text needs them.
		"👨\u200d👩\u200d👧 ❤\ufe0f 1\ufe0f\u20e3 🏳\ufe0f\u200d🌈": "👨\u200d👩\u200d👧 ❤\ufe0f 1\ufe0f\u20e3 🏳\ufe0f\u200d🌈",
		"👩🏽\u200d🍳":     "👩🏽\u200d🍳",
		"می\u200cخواهم": "می\u200cخواهم",
		"क्\u200dष":     "क्\u200dष",
		// And only there.
		"a\u200db\u200cc\ufe0f":             "abc",
		"❤\ufe0f\ufe0f\ufe01\ufe02":         "❤\ufe0f",
		"x\ufe0f\u200d😀":                    "x😀",
		"👍\u200d\u200d👍":                    "👍👍",
		"می\u200c\u200cخ a\u200cم 1\u200d2": "میخ aم 12",
	} {
		if got := Clean(in); got != want {
			t.Errorf("Clean(%q) = %q, want %q", in, got, want)
		}
	}
}
