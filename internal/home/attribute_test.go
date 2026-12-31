package home

import (
	"strings"
	"testing"
)

func TestOnlyTheMappedAttributeLeaves(t *testing.T) {
	s := haState{EntityID: "sensor.price", State: "1", Attributes: map[string]any{
		"unit_of_measurement": "CZK/kWh", "raw_today": []any{1.5}, "location": "private"}}
	s.LastUpdated = s.LastUpdated.AddDate(2026, 0, 0)
	e := Entity{Alias: "price", EntityID: s.EntityID, Label: "Cena"}
	r, err := toReading(s, e)
	if err != nil || r.Series != nil {
		t.Fatal(string(r.Series), err)
	}
	plain := e.source()
	e.Attribute = "raw_today"
	r, err = toReading(s, e)
	if err != nil || string(r.Series) != "[1.5]" || r.Source == plain {
		t.Fatal(string(r.Series), err)
	}
	s.Attributes["raw_today"] = strings.Repeat("x", maxSeriesBytes)
	if r, _ = toReading(s, e); r.Series != nil {
		t.Fatal("an oversized attribute went through")
	}
	e.Attribute = "bad name"
	if CheckEntities([]Entity{e}) == nil {
		t.Fatal("bad attribute name accepted")
	}
}
