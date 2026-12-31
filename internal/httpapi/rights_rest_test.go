package httpapi

import (
	"bytes"
	"encoding/json"
	"image"
	"image/jpeg"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"familyhub/internal/audit"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/modules"
	"familyhub/internal/ops"
)

// secretWord is in every text of the records others must not learn about.
const secretWord = "zlatokop"

var anyUUID = regexp.MustCompile(`[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}`)

type rightsWorld struct {
	t *testing.T
	w *famtest.World
	h http.Handler
}

func newRightsWorld(t *testing.T) rightsWorld {
	w := famtest.New(t, modules.Catalog)
	for _, m := range domain.Modules {
		w.Publish("panel", m.Key)
		w.Publish("hlas", m.Key)
	}
	d := newHub()
	d.auth.tokens = w.IDs
	d.deps.Modules = w.Runner
	return rightsWorld{t, w, NewPrivate(d.deps)}
}

// seed makes records with files and history and returns their IDs and the IDs
// of the files.
func (r rightsWorld) seed(who, space string) (records, files []string) {
	r.t.Helper()
	var picture bytes.Buffer
	r.w.Must(jpeg.Encode(&picture, image.NewGray(image.Rect(0, 0, 32, 32)), nil))
	for op, a := range map[string]famtest.Args{
		"todo_create":   {"title": secretWord + " úkol", "due": "2027-01-02", "repeat": famtest.Args{"freq": "daily"}},
		"event_create":  {"title": secretWord + " událost", "start": "2027-01-02T10:00"},
		"doc_create":    {"title": secretWord + " pas", "type": "id"},
		"moment_create": {"title": secretWord + " výlet", "date": "2020-12-30"},
		"asset_create":  {"name": secretWord + " auto", "type": "car"},
		"recipe_create": {"name": secretWord + " polévka", "portions": 2, "ingredients": []famtest.Args{{"name": secretWord}}},
	} {
		a["space"] = space
		id, _ := famtest.Do[map[string]any](r.w, who, op, a)["id"].(string)
		records = append(records, id)
		req := request(http.MethodPost, "/v1/records/"+id+"/files?filename="+secretWord+".jpg", who, picture.String())
		req.Header.Set("Content-Type", "image/jpeg")
		rec := run(r.h, req)
		var f struct{ ID string }
		if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &f) != nil {
			r.t.Fatalf("file of %s: %d %s", op, rec.Code, rec.Body.String())
		}
		files = append(files, f.ID)
	}
	return records, files
}

// answers is what every way to a record and to a file says, without the IDs.
func (r rightsWorld) answers(who, record, file string) (out []string) {
	for _, call := range [][2]string{
		{"GET", "/v1/records/" + record + "/history"}, {"GET", "/v1/records/" + record + "/files"},
		{"GET", "/v1/files/" + file}, {"GET", "/v1/files/" + file + "/preview"},
	} {
		rec := do(r.h, call[0], call[1], who, "")
		var body ErrorBody
		text := rec.Body.String()
		if json.Unmarshal(rec.Body.Bytes(), &body) == nil && body.Error.Code != "" {
			text = body.Error.Code + " " + body.Error.Message
		}
		out = append(out, http.StatusText(rec.Code)+" "+anyUUID.ReplaceAllString(text, "ID"))
	}
	return out
}

func (r rightsWorld) export(who string) string {
	rec := do(r.h, http.MethodGet, "/v1/export", who, "")
	if rec.Code != http.StatusOK && rec.Code != http.StatusForbidden {
		r.t.Fatalf("export of %s: %d %s", who, rec.Code, rec.Body.String())
	}
	if rec.Code != http.StatusOK {
		return ""
	}
	lines := strings.Split(rec.Body.String(), "\n")
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

func (r rightsWorld) audit(who string) []domain.AuditEvent {
	r.t.Helper()
	id := r.w.IDs[who]
	events, err := audit.List(r.t.Context(), r.w.Pool, id, func(tool string) bool { return r.w.Runner.May(r.t.Context(), id, tool) },
		id.Principal.IsOwner, 10000)
	r.w.Must(err)
	return events
}

// noTrace fails when the audit the person is shown speaks of one of the IDs.
func (r rightsWorld) noTrace(who string, ids []string) {
	r.t.Helper()
	for _, e := range r.audit(who) {
		if slices.Contains(ids, e.ObjectID) {
			r.t.Errorf("audit of %s: %s %s %s", who, e.Operation, e.ObjectType, e.ObjectID)
		}
	}
}

const madeUpID = "11111111-2222-4333-8444-555555555555"

// Private records are not told by the export, their files, previews, history
// or the audit, not even to the owner of the installation: each answer is the
// one a made-up ID gets, and the export is the same as if they did not exist.
func TestForeignRecordsOverREST(t *testing.T) {
	r := newRightsWorld(t)
	seekers := []string{"adam", "dite", "cizi", "hlas", "panel"}
	before := map[string]string{}
	for _, who := range seekers {
		before[who] = r.export(who)
	}
	records, files := r.seed("bara", "private")
	for _, who := range seekers {
		if after := r.export(who); after != before[who] {
			t.Errorf("export of %s changed with records of somebody else: %s", who, after)
		}
		r.noTrace(who, append(slices.Clone(records), files...))
		want := r.answers(who, madeUpID, madeUpID)
		for i := range records {
			if got := r.answers(who, records[i], files[i]); !slices.Equal(got, want) {
				t.Errorf("%s of a foreign record: %q, of a made-up one %q", who, got, want)
			}
		}
	}
}

// Who is taken out of the family stops seeing what it holds, also what he saw
// and opened before.
func TestRemovedMemberStopsSeeing(t *testing.T) {
	r := newRightsWorld(t)
	empty := r.export("bara")
	records, files := r.seed("adam", "family")
	want := r.answers("bara", madeUpID, madeUpID)
	for i := range records {
		for _, got := range r.answers("bara", records[i], files[i]) {
			if !strings.HasPrefix(got, "OK ") {
				t.Fatalf("a member of the family: %q", got)
			}
		}
	}
	if !slices.ContainsFunc(r.audit("bara"), func(e domain.AuditEvent) bool { return slices.Contains(files, e.ObjectID) }) {
		t.Fatal("the audit does not speak of the files she opened")
	}
	if !strings.Contains(r.export("bara"), secretWord) {
		t.Fatal("the export of a member has nothing of the family")
	}

	_, err := r.w.Pool.Exec(t.Context(), `UPDATE memberships SET revoked_at=now() WHERE space_id=$1 AND principal_id=$2`,
		r.w.Spaces["family"], r.w.IDs["bara"].Principal.ID)
	r.w.Must(err)
	// The session still says she is a member: every way has to ask again.
	for i := range records {
		if got := r.answers("bara", records[i], files[i]); !slices.Equal(got, want) {
			t.Errorf("after the removal: %q, of a made-up one %q", got, want)
		}
	}
	if after := r.export("bara"); after != empty {
		t.Errorf("export after the removal: %s", after)
	}
	for _, o := range modules.Catalog.All() {
		if o.Kind != ops.Read || !r.w.IDs["bara"].CanUseTool(o.Name) {
			continue
		}
		for _, a := range []famtest.Args{{}, {"id": records[0]}, {"query": secretWord}} {
			out, err := famtest.Try[any](r.w, "bara", o.Name, a)
			raw, _ := json.Marshal(out)
			if err == nil && strings.Contains(string(raw), secretWord) {
				t.Errorf("%s %v after the removal: %s", o.Name, a, raw)
			}
		}
	}
	// The audit is read with the identity of a new request.
	bara := *r.w.IDs["bara"]
	bara.Access = slices.DeleteFunc(slices.Clone(bara.Access), func(a domain.Access) bool { return a.Space.Slug == "family" })
	r.w.IDs["bara"] = &bara
	r.noTrace("bara", append(slices.Clone(records), files...))
}
