package home

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// S8: many lists, each within its limit, are together far more than one of them.
// All are stored, and so are the plain values; one that the database cannot take
// stops no other.
func TestRefreshOfManyLargeLists(t *testing.T) {
	var list []Entity
	var readings []reading
	add := func(alias, value, series string) {
		e := Entity{Alias: alias, EntityID: "sensor." + alias, Label: alias, Attribute: "list"}
		list = append(list, e)
		r := reading{Alias: alias, Source: e.source(), Value: value, MeasuredAt: time.Now()}
		if series != "" {
			r.Series = json.RawMessage(`"` + series + `"`)
		}
		readings = append(readings, r)
	}
	add("broken", "a\x00b", "")
	for i := range 90 {
		add(fmt.Sprintf("forecast%d", i), "1", strings.Repeat("x", maxSeriesBytes-2))
	}
	add("battery", "76", "")
	adapter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, readings) }))
	t.Cleanup(adapter.Close)
	s := NewService(ServiceConfig{Pool: stackPool(t), AdapterURL: adapter.URL, AdapterKey: "k", Live: fixed(list)})
	ctx := context.Background()
	err := s.Refresh(ctx)
	var rows, size int
	if e := s.cfg.Pool.QueryRow(ctx, `SELECT count(*), coalesce(sum(length(series)),0) FROM home_states`).Scan(&rows, &size); e != nil {
		t.Fatal(e)
	}
	if rows != 91 || size != 90*maxSeriesBytes {
		t.Fatalf("stored %d rows, %d bytes: %v", rows, size, err)
	}
	if err == nil {
		t.Error("the value that could not be stored is not reported")
	}
}
