package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"familyhub/internal/db/dbtest"
	"familyhub/internal/domain"

	"github.com/jackc/pgx/v5/pgxpool"
)

type world struct {
	t    testing.TB
	ctx  context.Context
	pool *pgxpool.Pool
	s    *Service
}

func newWorld(t testing.TB) *world {
	pool := dbtest.New(t)
	w := &world{t: t, ctx: context.Background(), pool: pool, s: New(pool)}
	w.space("parents", "parents")
	w.space("family", "family")
	for _, p := range []struct{ name, profile string }{
		{"adam", "adult"}, {"eva", "adult"}, {"baruska", "child"}, {"mic", "voice"}, {"cizi", "adult"},
	} {
		w.exec(`INSERT INTO principals(kind,profile,name,display_name) VALUES('human',$1,$2,initcap($2))`, p.profile, p.name)
		if p.profile != "voice" {
			w.space("private", "private:"+p.name)
			w.grant(p.name, "private:"+p.name, domain.RoleOwner)
		}
	}
	w.space("child", "child:baruska")
	for _, n := range []string{"adam", "eva"} {
		w.grant(n, "parents", domain.RoleParent)
		w.grant(n, "family", domain.RoleParent)
		w.grant(n, "child:baruska", domain.RoleGuardian)
	}
	w.grant("baruska", "family", domain.RoleMember)
	w.grant("baruska", "child:baruska", domain.RoleChildReader)
	w.grant("mic", "family", domain.RoleVoice)
	return w
}

func (w *world) exec(sql string, args ...any) {
	w.t.Helper()
	if _, err := w.pool.Exec(w.ctx, sql, args...); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) space(kind, slug string) {
	w.exec(`INSERT INTO spaces(kind,slug,name) VALUES($1,$2,$2)`, kind, slug)
}

func (w *world) grant(name, slug string, role domain.Role) {
	w.exec(`INSERT INTO memberships(space_id,principal_id,role)
		SELECT s.id, p.id, $3 FROM spaces s, principals p WHERE s.slug=$2 AND p.name=$1`, name, slug, string(role))
}

// id loads the identity freshly, as authentication does for every request.
func (w *world) id(name string) *domain.Identity {
	w.t.Helper()
	id := &domain.Identity{ConnectionKind: domain.ConnSession}
	p := &id.Principal
	if err := w.pool.QueryRow(w.ctx, `SELECT id, profile, name, display_name FROM principals WHERE name=$1`, name).
		Scan(&p.ID, &p.Profile, &p.Name, &p.DisplayName); err != nil {
		w.t.Fatal(err)
	}
	rows, err := w.pool.Query(w.ctx, `SELECT s.id, s.kind, s.slug, m.role FROM memberships m JOIN spaces s ON s.id=m.space_id
		WHERE m.principal_id=$1 AND m.revoked_at IS NULL`, p.ID)
	if err != nil {
		w.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var a domain.Access
		if err := rows.Scan(&a.Space.ID, &a.Space.Kind, &a.Space.Slug, &a.Role); err != nil {
			w.t.Fatal(err)
		}
		id.Access = append(id.Access, a)
	}
	return id
}

func (w *world) save(who, space, text string) domain.Memory {
	w.t.Helper()
	m, err := w.s.Save(w.ctx, w.id(who), domain.MemoryInput{Space: space, Text: text})
	if err != nil {
		w.t.Fatalf("save: %v", err)
	}
	return m
}

func (w *world) search(who string, q domain.MemoryQuery) []string {
	w.t.Helper()
	p, err := w.s.Search(w.ctx, w.id(who), q)
	if err != nil {
		w.t.Fatalf("search: %v", err)
	}
	out := []string{}
	for _, m := range p.Items {
		out = append(out, m.Text)
	}
	return out
}

func want(t testing.TB, err error, target *domain.Error) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Fatalf("got error %v, want %s", err, target.Code)
	}
}

func same(t testing.TB, got []string, expected ...string) {
	t.Helper()
	if expected == nil {
		expected = []string{}
	}
	slices.Sort(got)
	slices.Sort(expected)
	if !slices.Equal(got, expected) {
		t.Fatalf("got %q, want %q", got, expected)
	}
}

const (
	trip = "V sobotu jedeme na výlet na Karlštejn."
	gift = "Dárek pro Evu: náušnice, výlet balónem v sobotu."
)

func TestPrivateIsInvisibleToOthers(t *testing.T) {
	w := newWorld(t)
	g := w.save("adam", "", gift)
	f := w.save("adam", "family", trip)
	if g.Space != "private:adam" || g.Status != "active" || g.Version != 1 || !slices.Equal(g.Recipients, []string{"Adam"}) {
		t.Fatalf("private save: %+v", g)
	}
	if !slices.Equal(f.Recipients, []string{"Adam", "Baruska", "Eva"}) {
		t.Fatalf("family recipients: %v", f.Recipients)
	}
	att, err := w.s.AddAttachment(w.ctx, w.id("adam"), g.ID, "tajne.txt", "text/plain", strings.NewReader("tajné"))
	if err != nil {
		t.Fatal(err)
	}
	for _, who := range []string{"eva", "baruska", "cizi", "mic"} {
		id := w.id(who)
		for _, q := range []string{"", "sobota", "darek naušnice", "výlet"} {
			if got := w.search(who, domain.MemoryQuery{Text: q}); slices.Contains(got, gift) {
				t.Fatalf("%s sees the gift with query %q", who, q)
			}
		}
		_, err := w.s.Get(w.ctx, id, g.ID)
		want(t, err, domain.ErrNotFound)
		_, err = w.s.ListAttachments(w.ctx, id, g.ID)
		want(t, err, domain.ErrNotFound)
		_, _, err = w.s.GetAttachment(w.ctx, id, att.ID)
		want(t, err, domain.ErrNotFound)
		_, err = w.s.Search(w.ctx, id, domain.MemoryQuery{Space: "private:adam"})
		want(t, err, domain.ErrNotFound)
		var buf bytes.Buffer
		if err := w.s.Export(w.ctx, id, &buf); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(buf.String(), "Dárek") || strings.Contains(buf.String(), g.ID) {
			t.Fatalf("%s export leaks the gift", who)
		}
		text := "x"
		_, err = w.s.Update(w.ctx, id, g.ID, domain.MemoryPatch{Version: 1, Text: &text})
		want(t, err, domain.ErrNotFound)
		want(t, w.s.Delete(w.ctx, id, g.ID, 1), domain.ErrNotFound)
		_, err = w.s.Share(w.ctx, id, g.ID, domain.ShareInput{TargetSpace: "family", Text: "x", Confirmed: true})
		want(t, err, domain.ErrNotFound)
	}
	same(t, w.search("eva", domain.MemoryQuery{Text: "co v sobotu"}), trip)
	same(t, w.search("eva", domain.MemoryQuery{Text: "vyletu"}), trip)
	same(t, w.search("cizi", domain.MemoryQuery{}))
	got, err := w.s.Get(w.ctx, w.id("eva"), f.ID)
	if err != nil || got.AuthorName != "Adam" || got.Space != "family" || len(got.Recipients) != 3 {
		t.Fatalf("get: %+v %v", got, err)
	}
	for _, bad := range []string{"", "nonsense", "00000000-0000-0000-0000-000000000000"} {
		_, err := w.s.Get(w.ctx, w.id("adam"), bad)
		want(t, err, domain.ErrNotFound)
	}
}

func TestChildProposal(t *testing.T) {
	w := newWorld(t)
	p := w.save("baruska", "family", "Chci na výlet do ZOO.")
	if p.Status != "proposed" || !slices.Equal(p.Recipients, []string{"Adam", "Baruska", "Eva"}) {
		t.Fatalf("proposal: %+v", p)
	}
	same(t, w.search("eva", domain.MemoryQuery{Text: "zoo"}), p.Text)
	same(t, w.search("mic", domain.MemoryQuery{}))
	// Another child does not see it.
	w.exec(`INSERT INTO principals(kind,profile,name,display_name) VALUES('human','child','tom','Tom')`)
	w.grant("tom", "family", domain.RoleMember)
	same(t, w.search("tom", domain.MemoryQuery{}))
	_, err := w.s.Get(w.ctx, w.id("tom"), p.ID)
	want(t, err, domain.ErrNotFound)
	want(t, w.s.DecideProposed(w.ctx, w.id("tom"), p.ID, 1, true), domain.ErrNotFound)
	want(t, w.s.DecideProposed(w.ctx, w.id("baruska"), p.ID, 1, true), domain.ErrForbidden)

	text := "Chci na výlet do ZOO v Praze."
	up, err := w.s.Update(w.ctx, w.id("baruska"), p.ID, domain.MemoryPatch{Version: 1, Text: &text})
	if err != nil || up.Status != "proposed" || up.Version != 2 {
		t.Fatalf("author update: %+v %v", up, err)
	}
	yes := true
	_, err = w.s.Update(w.ctx, w.id("baruska"), p.ID, domain.MemoryPatch{Version: 2, VoiceAllowed: &yes})
	want(t, err, domain.ErrForbidden)
	// The text changed since it was shown at version 1: nothing is decided.
	want(t, w.s.DecideProposed(w.ctx, w.id("eva"), p.ID, 1, true), domain.ErrVersionConflict)
	want(t, w.s.DecideProposed(w.ctx, w.id("eva"), p.ID, 1, false), domain.ErrVersionConflict)
	if cur, err := w.s.Get(w.ctx, w.id("eva"), p.ID); err != nil || cur.Status != "proposed" || cur.Text != text {
		t.Fatalf("stale decision changed the proposal: %+v %v", cur, err)
	}
	if err := w.s.DecideProposed(w.ctx, w.id("eva"), p.ID, 2, true); err != nil {
		t.Fatal(err)
	}
	same(t, w.search("tom", domain.MemoryQuery{Text: "Praha"}), text)
	want(t, w.s.DecideProposed(w.ctx, w.id("eva"), p.ID, 3, true), domain.ErrStateConflict)
	// Once accepted the author may no longer change it.
	want(t, w.s.Delete(w.ctx, w.id("baruska"), p.ID, 3), domain.ErrForbidden)

	r := w.save("baruska", "family", "Chci psa.")
	if err := w.s.DecideProposed(w.ctx, w.id("adam"), r.ID, 1, false); err != nil {
		t.Fatal(err)
	}
	_, err = w.s.Get(w.ctx, w.id("baruska"), r.ID)
	want(t, err, domain.ErrNotFound)

	// Child cannot write its read-only child space or publish for voice.
	_, err = w.s.Save(w.ctx, w.id("baruska"), domain.MemoryInput{Space: "child", Text: "x"})
	want(t, err, domain.ErrForbidden)
	_, err = w.s.Save(w.ctx, w.id("baruska"), domain.MemoryInput{Space: "family", Text: "x", VoiceAllowed: true})
	want(t, err, domain.ErrForbidden)
	_, err = w.s.Save(w.ctx, w.id("baruska"), domain.MemoryInput{Space: "parents", Text: "x"})
	want(t, err, domain.ErrNotFound)
}

func TestVoice(t *testing.T) {
	w := newWorld(t)
	f := w.save("adam", "family", trip)
	w.save("adam", "family", "Rodinné tajemství bez hlasu.")
	same(t, w.search("mic", domain.MemoryQuery{}))
	same(t, w.search("mic", domain.MemoryQuery{Text: "sobota"}))
	_, err := w.s.Get(w.ctx, w.id("mic"), f.ID)
	want(t, err, domain.ErrNotFound)

	yes, no := true, false
	own := w.save("eva", "private", "Soukromý koncept.")
	// A token of the same parent may not widen the audience on any path.
	for _, kind := range []domain.ConnectionKind{domain.ConnOAuth, domain.ConnPAT} {
		token := w.id("eva")
		token.ConnectionKind = kind
		_, err := w.s.Save(w.ctx, token, domain.MemoryInput{Space: "family", Text: "x", VoiceAllowed: true})
		want(t, err, domain.ErrForbidden)
		_, err = w.s.Update(w.ctx, token, f.ID, domain.MemoryPatch{Version: 1, VoiceAllowed: &yes})
		want(t, err, domain.ErrForbidden)
		_, err = w.s.Share(w.ctx, token, own.ID, domain.ShareInput{TargetSpace: "family", Text: "x", VoiceAllowed: true, Confirmed: true})
		want(t, err, domain.ErrForbidden)
	}
	up, err := w.s.Update(w.ctx, w.id("eva"), f.ID, domain.MemoryPatch{Version: 1, VoiceAllowed: &yes})
	if err != nil || !up.VoiceAllowed || !slices.Contains(up.Recipients, "Mic") {
		t.Fatalf("publish: %+v %v", up, err)
	}
	same(t, w.search("mic", domain.MemoryQuery{}), trip)
	same(t, w.search("mic", domain.MemoryQuery{Text: "sobota", Space: "family"}), trip)
	same(t, w.search("adam", domain.MemoryQuery{Space: "voice"}), trip)

	// Changing the text withdraws voice publication unless repeated.
	text := "V sobotu nikam nejedeme."
	up, err = w.s.Update(w.ctx, w.id("adam"), f.ID, domain.MemoryPatch{Version: 2, Text: &text})
	if err != nil || up.VoiceAllowed {
		t.Fatalf("text change must reset voice: %+v %v", up, err)
	}
	same(t, w.search("mic", domain.MemoryQuery{}))
	up, err = w.s.Update(w.ctx, w.id("adam"), f.ID, domain.MemoryPatch{Version: 3, Text: &trip2, VoiceAllowed: &yes})
	if err != nil || !up.VoiceAllowed {
		t.Fatalf("explicit keep: %+v %v", up, err)
	}
	same(t, w.search("mic", domain.MemoryQuery{}), trip2)

	mic := w.id("mic")
	_, err = w.s.Save(w.ctx, mic, domain.MemoryInput{Space: "family", Text: "x"})
	want(t, err, domain.ErrForbidden)
	_, err = w.s.Save(w.ctx, mic, domain.MemoryInput{Text: "x"})
	want(t, err, domain.ErrForbidden)
	_, err = w.s.Update(w.ctx, mic, f.ID, domain.MemoryPatch{Version: 4, VoiceAllowed: &no})
	want(t, err, domain.ErrForbidden)
	want(t, w.s.Delete(w.ctx, mic, f.ID, 4), domain.ErrForbidden)
	_, err = w.s.AddAttachment(w.ctx, mic, f.ID, "a.txt", "", strings.NewReader("a"))
	want(t, err, domain.ErrForbidden)
	_, err = w.s.Share(w.ctx, mic, f.ID, domain.ShareInput{TargetSpace: "family", Text: "x", Confirmed: true})
	want(t, err, domain.ErrForbidden)
	_, err = w.s.Recipients(w.ctx, mic, "family", false)
	want(t, err, domain.ErrForbidden)
	_, err = w.s.Save(w.ctx, w.id("adam"), domain.MemoryInput{Space: "private", Text: "x", VoiceAllowed: true})
	want(t, err, domain.ErrForbidden)

	// Withdrawing the flag and revoking the membership take effect at once.
	if _, err := w.s.Update(w.ctx, w.id("adam"), f.ID, domain.MemoryPatch{Version: 4, VoiceAllowed: &no}); err != nil {
		t.Fatal(err)
	}
	same(t, w.search("mic", domain.MemoryQuery{}))
	if _, err := w.s.Update(w.ctx, w.id("adam"), f.ID, domain.MemoryPatch{Version: 5, VoiceAllowed: &yes}); err != nil {
		t.Fatal(err)
	}
	w.exec(`UPDATE memberships SET revoked_at=now() WHERE principal_id=(SELECT id FROM principals WHERE name='mic')`)
	same(t, w.search("mic", domain.MemoryQuery{}))
	_, err = w.s.Get(w.ctx, w.id("mic"), f.ID)
	want(t, err, domain.ErrNotFound)
}

var trip2 = "V neděli jedeme vlakem."

func TestVersioningDeleteAndExpiry(t *testing.T) {
	w := newWorld(t)
	m := w.save("adam", "family", trip)

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 8 {
		id := w.id([]string{"adam", "eva"}[i%2])
		wg.Add(1)
		go func() {
			defer wg.Done()
			text := "Souběžná úprava."
			_, err := w.s.Update(w.ctx, id, m.ID, domain.MemoryPatch{Version: 1, Text: &text})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	ok := 0
	for err := range errs {
		if err == nil {
			ok++
		} else {
			want(t, err, domain.ErrVersionConflict)
		}
	}
	if ok != 1 {
		t.Fatalf("%d concurrent updates succeeded", ok)
	}

	past, future := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	_, err := w.s.Save(w.ctx, w.id("adam"), domain.MemoryInput{Text: "x", ValidUntil: &past})
	want(t, err, domain.ErrInvalid)
	up, err := w.s.Update(w.ctx, w.id("adam"), m.ID, domain.MemoryPatch{Version: 2, ValidUntil: &future})
	if err != nil || up.ValidUntil == nil {
		t.Fatal(err)
	}
	if _, err := w.s.Update(w.ctx, w.id("adam"), m.ID, domain.MemoryPatch{Version: 3, ValidUntil: &past}); err != nil {
		t.Fatal(err)
	}
	same(t, w.search("adam", domain.MemoryQuery{}))
	same(t, w.search("adam", domain.MemoryQuery{Text: "úprava"}))
	if _, err := w.s.Get(w.ctx, w.id("eva"), m.ID); err != nil {
		t.Fatalf("writer must still reach an expired record: %v", err)
	}
	_, err = w.s.Get(w.ctx, w.id("baruska"), m.ID)
	want(t, err, domain.ErrNotFound)
	up, err = w.s.Update(w.ctx, w.id("adam"), m.ID, domain.MemoryPatch{Version: 4, ClearValid: true})
	if err != nil || up.ValidUntil != nil {
		t.Fatal(err)
	}

	att, err := w.s.AddAttachment(w.ctx, w.id("adam"), m.ID, "a.txt", "", strings.NewReader("a"))
	if err != nil {
		t.Fatal(err)
	}
	want(t, w.s.Delete(w.ctx, w.id("baruska"), m.ID, 5), domain.ErrForbidden)
	want(t, w.s.Delete(w.ctx, w.id("adam"), m.ID, 4), domain.ErrVersionConflict)
	if err := w.s.Delete(w.ctx, w.id("adam"), m.ID, 5); err != nil {
		t.Fatal(err)
	}
	same(t, w.search("adam", domain.MemoryQuery{}))
	_, err = w.s.Get(w.ctx, w.id("adam"), m.ID)
	want(t, err, domain.ErrNotFound)
	_, _, err = w.s.GetAttachment(w.ctx, w.id("adam"), att.ID)
	want(t, err, domain.ErrNotFound)
	var left int
	if err := w.pool.QueryRow(w.ctx, `SELECT count(*) FROM memories m WHERE id=$1 AND
		(text<>'' OR source<>'' OR search<>''::tsvector OR EXISTS(SELECT 1 FROM attachments WHERE memory_id=m.id))`, m.ID).Scan(&left); err != nil || left != 0 {
		t.Fatalf("content remains after delete: %d %v", left, err)
	}
}

func TestShare(t *testing.T) {
	w := newWorld(t)
	src := w.save("adam", "", gift)
	in := domain.ShareInput{TargetSpace: "family", Text: "V sobotu je překvapení.", Confirmed: true}
	bad := in
	bad.Confirmed = false
	_, err := w.s.Share(w.ctx, w.id("adam"), src.ID, bad)
	want(t, err, domain.ErrInvalid)
	bad = in
	bad.Text = "  "
	_, err = w.s.Share(w.ctx, w.id("adam"), src.ID, bad)
	want(t, err, domain.ErrInvalid)
	bad = in
	bad.TargetSpace = "private:eva"
	_, err = w.s.Share(w.ctx, w.id("adam"), src.ID, bad)
	want(t, err, domain.ErrNotFound)
	bad.TargetSpace = ""
	_, err = w.s.Share(w.ctx, w.id("adam"), src.ID, bad)
	want(t, err, domain.ErrInvalid)

	n, err := w.s.Share(w.ctx, w.id("adam"), src.ID, in)
	if err != nil || n.ID == src.ID || n.Space != "family" || n.Source != "sdíleno ze soukromého prostoru" || len(n.Recipients) != 3 {
		t.Fatalf("share: %+v %v", n, err)
	}
	orig, err := w.s.Get(w.ctx, w.id("adam"), src.ID)
	if err != nil || orig.Space != "private:adam" || orig.Text != gift || orig.Version != 1 {
		t.Fatalf("source changed: %+v %v", orig, err)
	}
	// Reading is not enough to republish.
	_, err = w.s.Share(w.ctx, w.id("baruska"), n.ID, domain.ShareInput{TargetSpace: "private", Text: "x", Confirmed: true})
	want(t, err, domain.ErrForbidden)

	r, err := w.s.Recipients(w.ctx, w.id("adam"), "family", true)
	if err != nil || !slices.Equal(r, []string{"Adam", "Baruska", "Eva", "Mic"}) {
		t.Fatalf("voice recipients %v %v", r, err)
	}
	r, err = w.s.Recipients(w.ctx, w.id("baruska"), "family", false)
	if err != nil || !slices.Equal(r, []string{"Adam", "Baruska", "Eva"}) {
		t.Fatalf("child recipients %v %v", r, err)
	}
	_, err = w.s.Recipients(w.ctx, w.id("cizi"), "family", false)
	want(t, err, domain.ErrNotFound)
}

func TestValidationAndCursor(t *testing.T) {
	w := newWorld(t)
	id := w.id("adam")
	for name, in := range map[string]domain.MemoryInput{
		"empty": {Text: " \n"}, "nul": {Text: "a\x00b"}, "utf8": {Text: "a\xff"}, "source": {Text: "a", Source: strings.Repeat("x", 501)},
	} {
		if _, err := w.s.Save(w.ctx, id, in); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	_, err := w.s.Save(w.ctx, id, domain.MemoryInput{Text: strings.Repeat("ř", domain.MaxMemoryRunes+1)})
	want(t, err, domain.ErrTooLarge)
	_, err = w.s.Save(w.ctx, id, domain.MemoryInput{Space: "nope", Text: "a"})
	want(t, err, domain.ErrNotFound)
	_, err = w.s.Save(w.ctx, nil, domain.MemoryInput{Text: "a"})
	want(t, err, domain.ErrUnauthorized)

	var all []string
	for _, x := range []string{"výlet sobota", "výlet", "sobota", "výlet v sobotu znovu", "nic"} {
		w.save("adam", "", x)
		all = append(all, x)
	}
	for _, q := range []domain.MemoryQuery{{Limit: 2}, {Limit: 2, Text: "sobotní výlety"}, {Limit: 1, Text: "výlet"}} {
		var got []string
		first := ""
		for range 10 {
			p, err := w.s.Search(w.ctx, id, q)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range p.Items {
				got = append(got, m.Text)
			}
			if first == "" {
				first = p.NextCursor
			}
			if q.Cursor = p.NextCursor; q.Cursor == "" {
				break
			}
		}
		switch q.Text {
		case "":
			same(t, got, all...)
		case "výlet":
			same(t, got, "výlet sobota", "výlet", "výlet v sobotu znovu")
		default:
			// Records matching both stems come first.
			if len(got) != 4 || !strings.Contains(got[0], "sobot") || !strings.Contains(got[0], "výlet") || !strings.Contains(got[1], "výlet v") && !strings.Contains(got[1], "výlet s") {
				t.Fatalf("ranking: %q", got)
			}
			// The cursor is bound to the query and to the caller.
			_, err := w.s.Search(w.ctx, id, domain.MemoryQuery{Text: "nic", Cursor: first})
			want(t, err, domain.ErrInvalid)
			_, err = w.s.Search(w.ctx, w.id("eva"), domain.MemoryQuery{Text: q.Text, Cursor: first})
			want(t, err, domain.ErrInvalid)
		}
	}
	_, err = w.s.Search(w.ctx, id, domain.MemoryQuery{Cursor: "@@@"})
	want(t, err, domain.ErrInvalid)
	same(t, w.search("adam", domain.MemoryQuery{Text: "a na se"}))
	same(t, w.search("adam", domain.MemoryQuery{Text: "'; DROP TABLE memories; -- | ! & :*"}))
}

func TestAttachmentsExportAndAudit(t *testing.T) {
	w := newWorld(t)
	m := w.save("adam", "family", trip)
	_, err := w.s.AddAttachment(w.ctx, w.id("adam"), m.ID, "big", "", bytes.NewReader(make([]byte, domain.MaxAttachmentBytes+1)))
	want(t, err, domain.ErrTooLarge)
	_, err = w.s.AddAttachment(w.ctx, w.id("adam"), m.ID, "empty", "", strings.NewReader(""))
	want(t, err, domain.ErrInvalid)
	_, err = w.s.AddAttachment(w.ctx, w.id("baruska"), m.ID, "a", "", strings.NewReader("a"))
	want(t, err, domain.ErrForbidden)

	a, err := w.s.AddAttachment(w.ctx, w.id("adam"), m.ID, "../../etc\\mapa\u202e<\"x\">.pdf\r\n", "application/pdf",
		strings.NewReader("<html><script>alert(1)</script>"))
	if err != nil {
		t.Fatal(err)
	}
	if a.Filename != "mapax.pdf" || !strings.HasPrefix(a.ContentType, "text/html") || a.Size != 31 || len(a.SHA256) != 64 {
		t.Fatalf("attachment %+v", a)
	}
	list, err := w.s.ListAttachments(w.ctx, w.id("baruska"), m.ID)
	if err != nil || len(list) != 1 {
		t.Fatal(list, err)
	}
	got, data, err := w.s.GetAttachment(w.ctx, w.id("baruska"), a.ID)
	if err != nil || got.ID != a.ID || len(data) != 31 {
		t.Fatal(got, err)
	}

	var buf bytes.Buffer
	if err := w.s.Export(w.ctx, w.id("eva"), &buf); err != nil {
		t.Fatal(err)
	}
	var row domain.Memory
	if err := json.Unmarshal(buf.Bytes(), &row); err != nil || row.Text != trip {
		t.Fatalf("export %q %v", buf.String(), err)
	}
	_, _ = w.s.Get(w.ctx, w.id("cizi"), m.ID)

	var n, leaks, denied int
	if err := w.pool.QueryRow(w.ctx, `SELECT count(*),
		count(*) FILTER (WHERE audit::text ILIKE '%sobot%' OR audit::text ILIKE '%mapa%'),
		count(*) FILTER (WHERE outcome IN ('not_found','forbidden')) FROM audit`).Scan(&n, &leaks, &denied); err != nil {
		t.Fatal(err)
	}
	if n < 5 || leaks != 0 || denied < 2 {
		t.Fatalf("audit n=%d leaks=%d denied=%d", n, leaks, denied)
	}
}

// A parent publishes the text of a note for voice, never its files.
func TestVoiceNeverSeesAttachments(t *testing.T) {
	w := newWorld(t)
	session := w.id("adam")
	session.ConnectionKind = domain.ConnSession
	m, err := w.s.Save(w.ctx, session, domain.MemoryInput{Space: "family", Text: "Plán výletu", VoiceAllowed: true})
	if err != nil {
		t.Fatal(err)
	}
	att, err := w.s.AddAttachment(w.ctx, w.id("adam"), m.ID, "smlouva.txt", "", strings.NewReader("tajné"))
	if err != nil {
		t.Fatal(err)
	}
	mic := w.id("mic")
	if _, err := w.s.Get(w.ctx, mic, m.ID); err != nil {
		t.Fatal("the text stays readable:", err)
	}
	list, err := w.s.ListAttachments(w.ctx, mic, m.ID)
	if err != nil || len(list) != 0 {
		t.Fatalf("voice sees attachment metadata: %v %v", list, err)
	}
	got, data, err := w.s.GetAttachment(w.ctx, mic, att.ID)
	want(t, err, domain.ErrNotFound)
	if data != nil || got.Filename != "" {
		t.Fatal("voice downloaded an attachment")
	}
	// Others in the family keep their access.
	for _, who := range []string{"adam", "baruska"} {
		if list, err := w.s.ListAttachments(w.ctx, w.id(who), m.ID); err != nil || len(list) != 1 {
			t.Fatal(who, list, err)
		}
		if _, _, err := w.s.GetAttachment(w.ctx, w.id(who), att.ID); err != nil {
			t.Fatal(who, err)
		}
	}
}
