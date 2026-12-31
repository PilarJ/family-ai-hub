package ical

import (
	"errors"
	"strings"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	long := strings.Repeat("příliš žluťoučký kůň, ", 10)
	in := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:1\r\nX-VENDOR;P=\"a:b\",c:keep;this\r\n" +
		"SUMMARY:Ahoj\\, světe\\; \\\\ \\nřádek\r\nDESCRIPTION:fol\r\n ded\r\n\ttext\r\nBEGIN:VALARM\r\nACTION:DISPLAY\r\nEND:VALARM\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	root, err := Parse([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	ev := root.Children[0]
	if got := ev.Text("SUMMARY"); got != "Ahoj, světe; \\ \nřádek" {
		t.Errorf("summary %q", got)
	}
	if got := ev.Text("DESCRIPTION"); got != "foldedtext" {
		t.Errorf("unfold %q", got)
	}
	if p, _ := ev.Get("X-VENDOR"); p.Param("P") != "a:b" || p.Value != "keep;this" || len(p.Params[0].Values) != 2 {
		t.Errorf("unknown %+v", p)
	}
	ev.Add("COMMENT", Escape(long+"\nkonec"))
	out := root.Encode()
	for _, line := range strings.Split(string(out), "\r\n") {
		if len(line) > 75 {
			t.Errorf("not folded: %d", len(line))
		}
	}
	again, err := Parse(out)
	if err != nil {
		t.Fatal(err)
	}
	ev = again.Children[0]
	if ev.Text("COMMENT") != long+"\nkonec" || ev.Children[0].Name != "VALARM" || !strings.Contains(string(out), `X-VENDOR;P="a:b",c:keep;this`) {
		t.Errorf("round trip: %s", out)
	}
}

func TestParseRefuses(t *testing.T) {
	for _, in := range []string{"", "<html>", "BEGIN:VCALENDAR\nBEGIN:VEVENT\nEND:VCALENDAR\n", "BEGIN:VEVENT\nEND:VEVENT\n",
		"BEGIN:VCALENDAR\nX;P=\"open:1\nEND:VCALENDAR\n"} {
		if _, err := Parse([]byte(in)); !errors.Is(err, ErrSyntax) {
			t.Errorf("%q: %v", in, err)
		}
	}
}
