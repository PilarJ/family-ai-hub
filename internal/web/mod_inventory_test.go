package web

import (
	"bytes"
	"image"
	"image/jpeg"
	"net/http"
	"strings"
	"testing"
)

func init() {
	for _, p := range []string{"/inventory", "/inventory/{id}", "/inventory/{id}/move", "/inventory/{id}/lend", "/inventory/{id}/return"} {
		unconfirmed[p] = "content"
	}
}

func TestInventoryPages(t *testing.T) {
	a, _ := moduleApp(t)
	create := func(kv ...string) string {
		res := a.post("adam", "/inventory", kv...)
		a.status(res, http.StatusSeeOther)
		return strings.Split(res.Header().Get("Location"), "?")[0]
	}
	room := create("request_id", "k1", "name", "Vymyšlená chodba", "type", "room", "space", "family")
	box := create("request_id", "k2", "name", "Modrý box", "type", "box", "space", "family")
	keys := create("request_id", "k3", "name", "Náhradní klíče", "type", "thing", "in", strings.TrimPrefix(box, "/inventory/"), "quantity", "2")
	a.status(a.post("adam", box+"/move", "to", strings.TrimPrefix(room, "/inventory/")), http.StatusSeeOther)
	body := a.status(a.get("bara", keys), http.StatusOK)
	if !strings.Contains(body, "Vymyšlená chodba → Modrý box") {
		t.Error("path after the box moved")
	}
	if !strings.Contains(a.status(a.get("adam", "/inventory?q=kam+jsem+dal+n%C3%A1hradn%C3%AD+kl%C3%AD%C4%8De"), http.StatusOK), "Náhradní klíče") {
		t.Error("search")
	}
	var pic bytes.Buffer
	if err := jpeg.Encode(&pic, image.NewRGBA(image.Rect(0, 0, 30, 20)), nil); err != nil {
		t.Fatal(err)
	}
	a.upload("adam", "/records/"+strings.TrimPrefix(keys, "/inventory/")+"/files", "file", map[string][]byte{"foto.jpg": pic.Bytes()}, "role", "photo")
	if body := a.status(a.get("adam", keys), http.StatusOK); !strings.Contains(body, "/preview") || !strings.Contains(body, `capture="environment"`) {
		t.Error("photograph")
	}
	a.status(a.post("adam", keys+"/lend", "to", "Soused", "return_on", "2027-01-02"), http.StatusSeeOther)
	if !strings.Contains(a.status(a.get("adam", "/today"), http.StatusOK), "Půjčené věci") {
		t.Error("no card of lent things")
	}
	a.status(a.post("adam", keys+"/return"), http.StatusSeeOther)
	a.status(a.post("dite", keys+"/lend", "to", "Kamarád"), http.StatusForbidden)
	a.status(a.get("cizi", keys), http.StatusNotFound)
	a.status(a.post("adam", keys, "version", "0", "name", "Klíče", "quantity", "1", "unit", "", "note", "", "aliases", ""), http.StatusSeeOther)
}
