package modules_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"testing"

	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/modules"
	"familyhub/internal/ops"
)

// secretWord is in every text of the records nobody else may learn about.
const secretWord = "zlatokop"

type args = famtest.Args

var anyID = regexp.MustCompile(`[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}`)

// seedPrivate makes one record of every kind with a space, all with secretWord.
func seedPrivate(w *famtest.World, space string, quiet bool) {
	text := func(s string) string { return secretWord + " " + s }
	made := func(op string, a args) string {
		a["space"] = space
		if o, _ := modules.Catalog.Find(op); quiet && has(o, "quiet") {
			a["quiet"] = true
		}
		out := famtest.Do[map[string]any](w, "adam", op, a)
		id, _ := out["id"].(string)
		return id
	}
	then := func(op string, a args) { famtest.Do[any](w, "adam", op, a) }
	todo := made("todo_create", args{"title": text("úkol"), "note": text("poznámka"), "due": "2026-12-31 10:00", "remind_before": []int{30}})
	made("todo_create", args{"title": text("řada"), "due": "2026-12-31", "repeat": args{"freq": "daily"}})
	made("event_create", args{"title": text("událost"), "start": "2026-12-31 08:00", "place": text("místo"), "note": text("pozn")})
	made("calendar_create", args{"name": text("kalendář")})
	made("list_create", args{"name": text("seznam")})
	then("list_item_add", args{"list": text("seznam"), "items": []args{{"name": text("mléko")}}})
	made("recipe_create", args{"name": text("polévka"), "portions": 2, "ingredients": []args{{"name": text("mrkev"), "quantity": 2, "unit": "ks"}}})
	asset := made("asset_create", args{"type": "car", "name": text("auto"), "plate": "1Z1 0001", "note": text("pozn")})
	then("service_log_create", args{"asset": asset, "work": text("olej"), "done_on": "2026-12-01", "amount": 100, "currency": "CZK"})
	then("maintenance_plan_create", args{"asset": asset, "work": text("filtr"), "every_months": 12, "last_done": "2026-01-05"})
	then("asset_expiry_set", args{"asset": asset, "kind": "stk", "valid_to": "2027-01-10"})
	made("inventory_create", args{"name": text("krabice"), "type": "box"})
	made("doc_create", args{"title": text("pas"), "type": "id", "valid_to": "2027-01-15", "number": "Z123", "issuer": text("úřad")})
	made("warranty_create", args{"name": text("pračka"), "purchased_on": "2026-01-10", "months": 24, "shop": text("obchod")})
	made("pet_create", args{"name": text("pes"), "species": "dog"})
	made("sub_create", args{"service": text("televize"), "amount": 199, "currency": "CZK", "period": "monthly", "next_payment": "2027-01-05"})
	moment := made("moment_create", args{"title": text("výlet"), "date": "2020-12-30", "place": text("les"), "tags": []string{text("štítek")}})
	album := made("album_create", args{"title": text("album")})
	then("album_add", args{"id": album, "moment_id": moment})
	_ = todo
}

func properties(o ops.Op) map[string]any {
	p, _ := o.Input["properties"].(map[string]any)
	return p
}

func has(o ops.Op, name string) bool { _, ok := properties(o)[name]; return ok }

// filled gives every required parameter a plausible value.
func filled(t *testing.T, o ops.Op) args {
	raw, err := json.Marshal(o.Input)
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Required   []string
		Properties map[string]struct {
			Type    any
			Enum    []any
			Minimum float64
		}
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	a := args{}
	for _, name := range schema.Required {
		p := schema.Properties[name]
		switch {
		case len(p.Enum) > 0:
			a[name] = p.Enum[0]
		case name == "date" || name == "from" || name == "next_payment":
			a[name] = "2027-01-02"
		case p.Type == "integer" || p.Type == "number":
			a[name] = max(1, p.Minimum)
		case p.Type == "boolean":
			a[name] = true
		case p.Type == "array":
			a[name] = []any{}
		case p.Type == "object":
			a[name] = args{"freq": "daily"}
		default:
			a[name] = "nic takového"
		}
	}
	return a
}

var mask = regexp.MustCompile(`•••• [0-9a-f]{4}`)

// comparable is an answer without what differs between two calls for reasons
// that have nothing to do with whose ID was given: the IDs themselves, the
// records the earlier probes of a write made (their title is the ID), the
// version those writes moved, the order among equals and the echoed end of a
// number. Everything else, how many items there are included, must match.
func comparable(raw []byte) string {
	var v any
	if json.Unmarshal(anyID.ReplaceAll(raw, []byte("ID")), &v) != nil {
		return string(raw)
	}
	var clean func(any) any
	clean = func(v any) any {
		switch v := v.(type) {
		case string:
			return mask.ReplaceAllString(v, "••••")
		case map[string]any:
			for k, x := range v {
				if _, n := x.(float64); n && k == "version" {
					x = 0
				}
				v[k] = clean(x)
			}
		case []any:
			kept := []string{}
			for _, x := range v {
				if m, ok := x.(map[string]any); ok && m["title"] == "ID" {
					continue
				}
				one, _ := json.Marshal(clean(x))
				kept = append(kept, string(one))
			}
			sort.Strings(kept)
			return kept
		}
		return v
	}
	out, _ := json.Marshal(clean(v))
	return string(out)
}

// fingerprint is the content of the given records in every table that has them.
func fingerprint(w *famtest.World, ids []string) string {
	ctx := context.Background()
	rows, err := w.Pool.Query(ctx, `SELECT quote_ident(table_name), quote_ident(column_name) FROM information_schema.columns
		WHERE table_schema='public' AND data_type='uuid' AND table_name NOT IN ('audit_events','request_keys') ORDER BY 1,2`)
	w.Must(err)
	var cols [][2]string
	for rows.Next() {
		var c [2]string
		w.Must(rows.Scan(&c[0], &c[1]))
		cols = append(cols, c)
	}
	w.Must(rows.Err())
	sum := sha256.New()
	for _, c := range cols {
		var s string
		w.Must(w.Pool.QueryRow(ctx, fmt.Sprintf(`SELECT coalesce(string_agg(x::text, E'\n' ORDER BY x::text),'') FROM %s x WHERE %s=ANY($1::uuid[])`, c[0], c[1]), ids).Scan(&s))
		fmt.Fprintln(sum, c, s)
	}
	return hex.EncodeToString(sum.Sum(nil))
}

func objectIDs(w *famtest.World) []string {
	var ids []string
	w.Must(w.Pool.QueryRow(context.Background(), `SELECT array_agg(id::text ORDER BY id) FROM objects
		WHERE title LIKE '%'||$1||'%'`, secretWord).Scan(&ids))
	return ids
}

// TestNobodyReachesForeignRecords calls every operation of the catalog with the
// ID of every foreign record in every parameter that takes a text. The answer
// must be the one a made-up ID gets, and the records must stay as they were.
func TestNobodyReachesForeignRecords(t *testing.T) {
	if testing.Short() {
		t.Skip("tens of thousands of calls")
	}
	const madeUp = "11111111-2222-4333-8444-555555555555"
	for _, tc := range []struct {
		name, space string
		quiet       bool
		who         []string
	}{
		{"private, parent", "private:adam", false, []string{"bara"}},
		{"private, child", "private:adam", false, []string{"dite", "hlas", "panel"}},
		{"private, stranger", "private:adam", false, []string{"cizi"}},
		{"parents", "rodice", false, []string{"dite"}},
		{"sensitive", "family", true, []string{"hlas", "panel"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := famtest.New(t, modules.Catalog)
			for _, m := range domain.Modules {
				w.Publish("panel", m.Key)
				w.Publish("hlas", m.Key)
			}
			seedPrivate(w, tc.space, tc.quiet)
			ids := objectIDs(w)
			if tc.quiet { // also the kinds a person cannot mark: the rule is one for all
				_, err := w.Pool.Exec(context.Background(), `UPDATE objects SET quiet=true WHERE id=ANY($1::uuid[])`, ids)
				w.Must(err)
			}
			kinds := map[string]bool{}
			var oneOfAKind []string
			for _, id := range ids {
				var k string
				w.Must(w.Pool.QueryRow(context.Background(), `SELECT kind FROM objects WHERE id=$1`, id).Scan(&k))
				if !kinds[k] {
					kinds[k], oneOfAKind = true, append(oneOfAKind, id)
				}
			}
			if len(kinds) < 14 {
				t.Fatalf("only %d kinds of records: %v", len(kinds), kinds)
			}
			before := fingerprint(w, ids)
			calls := 0
			told := map[string]bool{} // each problem of an operation once
			problem := func(what string, o ops.Op, who string, a args, text string) {
				if key := what + o.Name + who; !told[key] {
					told[key] = true
					t.Errorf("%s as %s %v %s: %s", o.Name, who, a, what, text)
				}
			}
			outcome := func(who string, o ops.Op, a args) string {
				calls++
				out, err := famtest.Try[any](w, who, o.Name, a)
				raw, _ := json.Marshal(out)
				var pub *domain.Error
				if err != nil && !errors.As(err, &pub) {
					problem("fails inside", o, who, a, err.Error())
				}
				text := string(raw)
				if err != nil {
					text = err.Error()
				}
				if strings.Contains(strings.ToLower(text), secretWord) {
					problem("tells the secret", o, who, a, text)
				}
				if err == nil {
					return "ok " + comparable(raw)
				}
				return anyID.ReplaceAllString(text, "ID")
			}
			for _, who := range tc.who {
				for _, o := range modules.Catalog.All() {
					if !w.IDs[who].CanUseTool(o.Name) {
						continue
					}
					outcome(who, o, filled(t, o))
					names := []string{}
					for name, p := range properties(o) {
						m, _ := p.(map[string]any)
						if (m["type"] == "string" && m["enum"] == nil || m["type"] == "array") && name != "request_id" {
							names = append(names, name)
						}
					}
					sort.Strings(names)
					for _, name := range names {
						m, _ := properties(o)[name].(map[string]any)
						with := func(id string) args {
							a := filled(t, o)
							a[name] = id
							if m["type"] == "array" {
								a[name] = []any{id}
							}
							return a
						}
						want := outcome(who, o, with(madeUp))
						for _, id := range oneOfAKind {
							if got := outcome(who, o, with(id)); got != want {
								problem("answers to a foreign ID in "+name, o, who, with(id), fmt.Sprintf("%q, to a made-up one %q", got, want))
							}
						}
					}
				}
			}
			if after := fingerprint(w, ids); after != before {
				t.Error("a foreign record changed")
			}
			t.Log(calls, "calls,", len(ids), "records,", len(kinds), "kinds")
		})
	}
}
