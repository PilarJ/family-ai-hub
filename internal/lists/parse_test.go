package lists

import "testing"

func TestParseLine(t *testing.T) {
	for _, c := range []struct {
		in, name, amount string
	}{
		{"mléko", "mléko", ""},
		{"dvě mléka", "mléka", "2 ks"},
		{"2 mléka", "mléka", "2 ks"},
		{"2 l mléka", "mléka", "2 l"},
		{"2l mléka", "mléka", "2 l"},
		{"půl kila mouky", "mouky", "0,5 kg"},
		{"kilo mouky", "mouky", "1 kg"},
		{"čtvrt kila šunky", "šunky", "0,25 kg"},
		{"tři čtvrtě litru smetany", "smetany", "0,75 l"},
		{"jeden a půl litru vody", "vody", "1,5 l"},
		{"1,5 kg brambor", "brambor", "1,5 kg"},
		{"20 deka salámu", "salámu", "200 g"},
		{"2 dl smetany", "smetany", "200 ml"},
		{"500g mouka", "mouka", "500 g"},
		{"10x rohlík", "rohlík", "10 ks"},
		{"3 balení vajec", "vajec", "3 bal"},
		{"mléko 2 l", "mléko", "2 l"},
		{"rohlíky 10 ks", "rohlíky", "10 ks"},
		{"3,5% mléko", "3,5% mléko", ""},
		{"mléko 3,5 %", "mléko 3,5 %", ""},
		{"papír A4", "papír A4", ""},
		{"baterie 9", "baterie 9", ""},
		{"7up", "7up", ""},
		{"2", "2", ""},
		{"  ", "", ""},
	} {
		l := ParseLine(c.in)
		if l.Name != c.name || amount(l.Quantity, l.Unit) != c.amount {
			t.Errorf("%q: %q %q, want %q %q", c.in, l.Name, amount(l.Quantity, l.Unit), c.name, c.amount)
		}
	}
}

func TestNames(t *testing.T) {
	for _, forms := range [][]string{
		{"mléko", "mléka", "mlék", "Mléko"},
		{"rohlík", "rohlíky", "rohlíků"},
		{"jablko", "jablka", "jablek"},
		{"polotučné mléko", "mléka polotučného"},
		{"banán", "banány", "banánů"},
	} {
		for _, f := range forms[1:] {
			if matchKey(f) != matchKey(forms[0]) {
				t.Errorf("%q (%q) and %q (%q) differ", forms[0], matchKey(forms[0]), f, matchKey(f))
			}
		}
	}
	for _, pair := range [][2]string{
		{"polotučné mléko", "plnotučné mléko"},
		{"máslo", "maso"},
		{"mléko bez laktózy", "mléko s laktózou"},
		{"1,5% mléko", "3,5% mléko"},
	} {
		if matchKey(pair[0]) == matchKey(pair[1]) {
			t.Errorf("%q and %q are one", pair[0], pair[1])
		}
	}
	if !alike(matchKey("mléko"), matchKey("polotučné mléko")) || alike(matchKey("polotučné mléko"), matchKey("plnotučné mléko")) {
		t.Error("alike")
	}
}
