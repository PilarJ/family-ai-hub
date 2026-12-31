package docs_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"

	"familyhub/internal/agenda"
	"familyhub/internal/assets"
	"familyhub/internal/core"
	"familyhub/internal/docs"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/todo"
)

var (
	ctx     = context.Background()
	catalog = ops.NewCatalog(core.Ops(), agenda.Ops(), notify.Ops(), todo.Ops(), assets.Ops(), docs.Ops())
)

type args = famtest.Args

const number = "987654321098"

func count(w *famtest.World, sql string, a ...any) (n int) {
	w.T.Helper()
	w.Must(w.Pool.QueryRow(ctx, sql, a...).Scan(&n))
	return n
}

func addFile(w *famtest.World, who, kind, id string, data []byte) string {
	w.T.Helper()
	var fileID string
	w.Must(w.Runner.Within(ctx, w.IDs[who], "record_files", "file.add", ops.Change, func(c *ops.Call) error {
		o, err := core.LockWritable(ctx, c, kind, id, 0)
		if err != nil {
			return err
		}
		f, err := core.AddFile(ctx, c, o, "scan", "sken.pdf", data)
		fileID = f.ID
		return err
	}))
	return fileID
}

func open(w *famtest.World, who, fileID string) ([]byte, error) {
	var data []byte
	err := w.Runner.Within(ctx, w.IDs[who], "record_files", "file.open", ops.Change, func(c *ops.Call) (err error) {
		_, data, err = core.OpenFile(ctx, c, fileID, false)
		return err
	})
	return data, err
}

func inbox(w *famtest.World, who string) []notify.InboxItem {
	w.T.Helper()
	w.Must((&notify.Worker{Runner: w.Runner}).Tick(ctx))
	return famtest.Do[notify.Inbox](w, who, "notice_list", nil).Items
}

func pass(w *famtest.World, more args) docs.DocSaved {
	w.T.Helper()
	a := args{"type": "id", "title": "Cestovní pas", "person": "Adam", "number": number, "valid_to": "2027-03-01", "issuer": "Úřad"}
	for k, v := range more {
		a[k] = v
	}
	return famtest.Do[docs.DocSaved](w, "adam", "doc_create", a)
}

func TestPrivateMaskedAndShared(t *testing.T) {
	w := famtest.New(t, catalog)
	d := pass(w, nil)
	if d.Visibility != "jen vy" || d.Number != "•••• 1098" || d.Files != 0 || d.Reminder.At == nil {
		t.Fatalf("%+v", d)
	}
	for _, who := range []string{"bara", "dite", "cizi"} {
		w.Refused(who, "doc_get", args{"id": d.ID}, domain.ErrNotFound)
		w.Refused(who, "doc_number", args{"id": d.ID}, domain.ErrNotFound)
		if len(famtest.Do[docs.DocList](w, who, "doc_list", nil).Items) != 0 {
			t.Errorf("%s lists it", who)
		}
	}
	for _, who := range []string{"hlas", "panel"} {
		w.Refused(who, "doc_get", args{"id": d.ID}, domain.ErrForbidden)
		w.Refused(who, "doc_list", nil, domain.ErrForbidden)
		for _, op := range []string{"record_find", "agenda_get"} {
			a := args{"days": 62, "date": "2027-02-20"}
			if op == "record_find" {
				a = args{"query": "pas"}
			}
			raw, _ := json.Marshal(famtest.Do[any](w, who, op, a))
			if strings.Contains(string(raw), "Cestovní") {
				t.Errorf("%s sees it by %s", who, op)
			}
		}
	}
	// No answer, history, search or audit holds the number.
	for op, a := range map[string]args{"doc_get": {"id": d.ID}, "doc_list": {}, "record_find": {"query": "pas"},
		"record_history": {"id": d.ID}, "agenda_get": {"date": "2027-02-20", "days": 30}} {
		raw, _ := json.Marshal(famtest.Do[any](w, "adam", op, a))
		if strings.Contains(string(raw), number) {
			t.Errorf("%s shows the number", op)
		}
	}
	if len(famtest.Do[docs.DocList](w, "adam", "doc_list", args{"query": number}).Items) != 0 ||
		count(w, `SELECT count(*) FROM objects WHERE words LIKE '%'||$1||'%'`, number) != 0 {
		t.Error("the number is searchable")
	}
	if n := famtest.Do[docs.Number](w, "adam", "doc_number", args{"id": d.ID}); n.Number != number {
		t.Error("not shown when asked")
	}
	if count(w, `SELECT count(*) FROM audit WHERE operation='doc.number' AND object_id=$1`, d.ID) != 1 {
		t.Error("asking for the number is not audited")
	}
	if count(w, `SELECT count(*) FROM audit a WHERE a::text LIKE '%'||$1||'%' OR a::text LIKE '%Cestovní%'`, number) != 0 {
		t.Error("audit has content")
	}
	// A masked number sent back does not overwrite it.
	famtest.Do[docs.DocSaved](w, "adam", "doc_update", args{"id": d.ID, "number": d.Number, "space": "family"})
	if n := famtest.Do[docs.Number](w, "bara", "doc_number", args{"id": d.ID}); n.Number != number {
		t.Errorf("shared: %+v", n)
	}
	// Only the author takes the sharing back.
	w.Refused("bara", "doc_update", args{"id": d.ID, "space": "private"}, domain.ErrForbidden)
	famtest.Do[docs.DocSaved](w, "adam", "doc_update", args{"id": d.ID, "space": "private"})
	w.Refused("bara", "doc_get", args{"id": d.ID}, domain.ErrNotFound)
}

func TestRemindersFollowTheDates(t *testing.T) {
	w := famtest.New(t, catalog)
	d := famtest.Do[docs.DocSaved](w, "adam", "doc_create", args{"type": "contract", "title": "Elektřina", "number": number,
		"valid_to": "2027-06-30", "notice_by": "2027-03-31", "request_id": "c"})
	famtest.Do[docs.DocSaved](w, "adam", "doc_create", args{"type": "contract", "title": "Elektřina", "number": number,
		"valid_to": "2027-06-30", "notice_by": "2027-03-31", "request_id": "c"})
	planned := `SELECT count(*) FROM notices WHERE state='planned' AND object_id=$1`
	if count(w, `SELECT count(*) FROM documents`) != 1 || count(w, planned, d.ID) != 4 {
		t.Fatalf("%d documents, %d plans", count(w, `SELECT count(*) FROM documents`), count(w, planned, d.ID))
	}
	famtest.Do[docs.DocSaved](w, "adam", "doc_update", args{"id": d.ID, "notice_by": "2027-04-30"})
	if count(w, planned, d.ID) != 4 || count(w, `SELECT count(*) FROM notices WHERE object_id=$1`, d.ID) != 4 {
		t.Fatal("a correction must move the reminder, not add one")
	}
	w.SetClock("2027-03-02 09:01") // the old day of the notice reminder
	if got := inbox(w, "adam"); len(got) != 0 {
		t.Fatalf("old date still rings: %+v", got)
	}
	w.SetClock("2027-03-31 09:01")
	got := inbox(w, "adam")
	if len(got) != 1 || got[0].Title != "Elektřina" || strings.Contains(got[0].Body, "1098") {
		t.Fatalf("%+v", got)
	}
	// Replacing keeps the old one and silences it.
	n := famtest.Do[docs.DocSaved](w, "adam", "doc_replace", args{"id": d.ID, "valid_to": "2029-06-30"})
	old := famtest.Do[docs.Document](w, "adam", "doc_get", args{"id": d.ID})
	if old.Status != docs.Replaced || old.ReplacedBy == nil || old.ReplacedBy.ID != n.ID || n.Replaces.ID != d.ID || n.Status != docs.Current {
		t.Fatalf("%+v %+v", old, n.Document)
	}
	if count(w, planned, d.ID) != 0 || count(w, planned, n.ID) != 2 {
		t.Error("plans after replacement")
	}
	w.Refused("adam", "doc_replace", args{"id": d.ID}, domain.ErrStateConflict)
}

func TestFilesAndRemovedRights(t *testing.T) {
	w := famtest.New(t, catalog)
	d := pass(w, args{"space": "family"})
	file := addFile(w, "adam", docs.Kind, d.ID, []byte("%PDF-1.4 vymyšlený sken"))
	if got, err := open(w, "bara", file); err != nil || !strings.Contains(string(got), "vymyšlený") {
		t.Fatal(err)
	}
	if count(w, `SELECT count(*) FROM audit WHERE operation='file.open'`) == 0 {
		t.Error("download not audited")
	}
	if count(w, `SELECT count(*) FROM files WHERE position('vymyšlený'::bytea IN data)>0`) != 0 {
		t.Error("stored in the clear")
	}
	for _, who := range []string{"cizi", "hlas", "panel"} {
		if _, err := open(w, who, file); err == nil {
			t.Errorf("%s downloads it", who)
		}
	}
	famtest.Do[docs.Number](w, "bara", "doc_number", args{"id": d.ID, "request_id": "n"})
	_, err := w.Pool.Exec(ctx, `UPDATE memberships SET revoked_at=now() WHERE principal_id=$1 AND space_id=$2`,
		w.IDs["bara"].Principal.ID, w.Spaces["family"])
	w.Must(err)
	if _, err := open(w, "bara", file); err == nil {
		t.Error("downloads after the access was taken away")
	}
	w.Refused("bara", "doc_number", args{"id": d.ID, "request_id": "n"}, domain.ErrNotFound)
	w.Refused("dite", "doc_update", args{"id": d.ID, "note": "x"}, domain.ErrForbidden)
}

func warranty(w *famtest.World, a args) docs.WarrantySaved {
	w.T.Helper()
	return famtest.Do[docs.WarrantySaved](w, "adam", "warranty_create", a)
}

func TestOneInvoiceSeveralWarrantiesAndClaims(t *testing.T) {
	w := famtest.New(t, catalog)
	inv := famtest.Do[docs.DocSaved](w, "adam", "doc_create", args{"type": "invoice", "title": "Faktura za kuchyň", "issuer": "Obchod"})

	q := warranty(w, args{"name": "Myčka", "invoice": inv.ID, "purchased_on": "2026-12-01"})
	if q.Status != "question" || count(w, `SELECT count(*) FROM warranties`) != 0 {
		t.Fatalf("the end must be asked, nothing written: %+v", q)
	}
	washer := warranty(w, args{"name": "Myčka", "invoice": inv.ID, "purchased_on": "2026-12-01", "months": 24, "serial": "SN-1"}).Warranty
	oven := warranty(w, args{"name": "Trouba", "invoice": inv.ID, "purchased_on": "2026-12-01", "valid_to": "2031-12-01"}).Warranty
	hob := warranty(w, args{"name": "Deska", "invoice": inv.ID, "end_unknown": true}).Warranty
	if washer.ValidTo.String() != "2028-12-01" || oven.ValidTo.String() != "2031-12-01" || hob.ValidTo != nil || washer.Invoice.ID != inv.ID {
		t.Fatalf("%+v %+v %+v", washer, oven, hob)
	}
	ending := famtest.Do[docs.WarrantyList](w, "adam", "warranty_list", args{"ending_days": 1000}).Items
	if len(ending) != 1 || ending[0].ID != washer.ID || ending[0].Serial != "" {
		t.Errorf("%+v", ending)
	}

	famtest.Do[docs.WarrantySaved](w, "adam", "warranty_claim_add", args{"id": washer.ID, "problem": "Neohřívá", "request_id": "k"})
	famtest.Do[docs.WarrantySaved](w, "adam", "warranty_claim_add", args{"id": washer.ID, "problem": "Neohřívá", "request_id": "k"})
	famtest.Do[docs.WarrantySaved](w, "adam", "warranty_claim_step", args{"id": washer.ID, "note": "Předáno servisu"})
	got := famtest.Do[docs.WarrantySaved](w, "adam", "warranty_claim_step", args{"id": washer.ID, "state": "resolved", "note": "Vyměněno"}).Warranty
	if len(got.Claims) != 1 || len(got.Claims[0].Steps) != 3 || got.Claims[0].ClosedOn == nil {
		t.Fatalf("%+v", got.Claims)
	}

	// Two replacements at once: one product, one successor.
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = famtest.Try[docs.WarrantySaved](w, "adam", "warranty_replace", args{"id": washer.ID, "serial": "SN-2", "keep_end": true})
		}()
	}
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) {
		t.Fatalf("%v", errs)
	}
	old := famtest.Do[docs.Warranty](w, "adam", "warranty_get", args{"id": washer.ID})
	next := famtest.Do[docs.Warranty](w, "adam", "warranty_get", args{"id": old.ReplacedBy.ID})
	if old.Status != docs.Replaced || next.Serial != "SN-2" || next.ValidTo.String() != "2028-12-01" || next.Replaces.ID != washer.ID ||
		len(next.Claims) != 1 || next.Claims[0].Earlier != "Myčka" || len(old.Claims) != 1 {
		t.Errorf("%+v %+v", old, next)
	}
	if count(w, `SELECT count(*) FROM notices WHERE state='planned' AND object_id=$1`, washer.ID) != 0 {
		t.Error("the replaced one still rings")
	}
	w.Refused("bara", "warranty_get", args{"id": washer.ID}, domain.ErrNotFound)
	w.Refused("hlas", "warranty_list", nil, domain.ErrForbidden)
}

func TestSharedWarrantyHidesPrivateInvoiceAndMakesOneTask(t *testing.T) {
	w := famtest.New(t, catalog)
	inv := famtest.Do[docs.DocSaved](w, "adam", "doc_create", args{"type": "invoice", "title": "Tajná faktura"})
	boiler := famtest.Do[assets.Asset](w, "adam", "asset_create", args{"type": "boiler", "name": "Kotel", "space": "family"})
	s := warranty(w, args{"asset": "kotel", "invoice": inv.ID, "valid_to": "2027-02-15", "space": "family"})
	if s.Warranty.Title != "Kotel" || s.Reminder.At == nil {
		t.Fatalf("%+v", s)
	}
	raw, _ := json.Marshal(famtest.Do[docs.Warranty](w, "bara", "warranty_get", args{"id": s.Warranty.ID}))
	if strings.Contains(string(raw), "Tajná") || strings.Contains(string(raw), inv.ID) {
		t.Errorf("%s", raw)
	}
	card := famtest.Do[assets.Card](w, "bara", "asset_get", args{"id": boiler.ID})
	i := slices.IndexFunc(card.Sections, func(s assets.CardSection) bool { return s.Key == "warranties" })
	if i < 0 || len(card.Sections[i].Items) != 1 {
		t.Errorf("%+v", card.Sections)
	}
	task := famtest.Do[todo.Todo](w, "adam", "warranty_task", args{"id": s.Warranty.ID})
	again := famtest.Do[todo.Todo](w, "adam", "warranty_task", args{"id": s.Warranty.ID})
	if task.ID != again.ID || task.DueDate.String() != "2027-02-01" {
		t.Errorf("%+v %+v", task, again)
	}
	w.Refused("dite", "warranty_update", args{"id": s.Warranty.ID, "valid_to": "2030-01-01"}, domain.ErrForbidden)

	// Correcting the date moves the reminders that exist.
	famtest.Do[docs.WarrantySaved](w, "adam", "warranty_update", args{"id": s.Warranty.ID, "valid_to": "2027-05-15"})
	if n := count(w, `SELECT count(*) FROM notices WHERE object_id=$1`, s.Warranty.ID); n != 2 {
		t.Errorf("%d notices", n)
	}
	w.SetClock("2027-01-16 09:01") // 30 days before the wrong date
	if got := inbox(w, "adam"); slices.ContainsFunc(got, func(n notify.InboxItem) bool { return n.RecordID == s.Warranty.ID }) {
		t.Errorf("%+v", got)
	}
	w.SetClock("2027-04-15 09:01")
	if got := inbox(w, "adam"); !slices.ContainsFunc(got, func(n notify.InboxItem) bool { return n.Title == "Končí záruka: Kotel" }) {
		t.Errorf("%+v", got)
	}
}

func TestPartnerReplacesWithPrivateAssetAndPassedNotice(t *testing.T) {
	w := famtest.New(t, catalog)
	famtest.Do[assets.Asset](w, "adam", "asset_create", args{"type": "appliance", "name": "Sušička"})
	s := warranty(w, args{"asset": "sušička", "end_unknown": true, "space": "family"})
	n := famtest.Do[docs.WarrantySaved](w, "bara", "warranty_replace", args{"id": s.Warranty.ID, "end_unknown": true})
	if n.Warranty == nil || n.Warranty.Asset != nil {
		t.Fatalf("%+v", n)
	}
	// A notice deadline that has passed does not stay among the ending ones.
	famtest.Do[docs.DocSaved](w, "adam", "doc_create", args{"type": "contract", "title": "Internet", "notice_by": "2026-12-01", "valid_to": "2028-01-01"})
	if got := famtest.Do[docs.DocList](w, "adam", "doc_list", args{"ending_days": 30}).Items; len(got) != 0 {
		t.Errorf("%+v", got)
	}
}
