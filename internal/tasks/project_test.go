package tasks

import (
	"strings"
	"testing"

	"familyhub/internal/domain"
)

func codeInput(project, key string) domain.TaskInput {
	in := input(domain.TaskCodePropose, "private", key)
	in.Project = project
	return in
}

func (w *world) grantProject(who, project string) {
	w.t.Helper()
	w.must(w.s.GrantProject(ctx, who, project))
}

func (w *world) studio(projects ...string) *domain.Node {
	w.t.Helper()
	return w.node("studio", "studio", "code", func(n *domain.Node) { n.Projects = projects })
}

func TestProjectNeedsExplicitGrant(t *testing.T) {
	w := newWorld(t)
	w.studio("eshop", "firma")
	w.exec(`UPDATE principals SET is_owner=true WHERE id=$1`, w.people["anna"].ID)

	// Not granted and not existing look exactly the same, for the owner too.
	for _, who := range []string{"anna", "eva"} {
		_, _, errKnown := w.s.Create(ctx, w.pat(who), codeInput("firma", "a"))
		_, _, errUnknown := w.s.Create(ctx, w.pat(who), codeInput("neni", "b"))
		wantErr(t, errKnown, domain.ErrInvalid)
		if errKnown.Error() != errUnknown.Error() {
			t.Fatalf("%q differs from %q", errKnown, errUnknown)
		}
	}
	// A grant to a project no node offers changes nothing either.
	w.grantProject("anna", "neni")
	_, _, errGranted := w.s.Create(ctx, w.pat("anna"), codeInput("neni", "c"))
	_, _, errForeign := w.s.Create(ctx, w.pat("anna"), codeInput("firma", "d"))
	if errGranted == nil || errGranted.Error() != errForeign.Error() {
		t.Fatal(errGranted, errForeign)
	}

	w.grantProject("anna", "eshop")
	w.grantProject("anna", "eshop") // repeating is harmless
	w.create("anna", codeInput("eshop", "e"))
	_, _, err := w.s.Create(ctx, w.pat("eva"), codeInput("eshop", "f"))
	wantErr(t, err, domain.ErrInvalid)

	if w.count(`SELECT count(*) FROM tasks`) != 1 || w.count(`SELECT count(*) FROM project_grants`) != 2 ||
		w.count(`SELECT count(*) FROM audit WHERE operation='project.grant'`) != 2 {
		t.Fatal("unexpected rows")
	}
	wantErr(t, w.s.GrantProject(ctx, "nobody", "eshop"), domain.ErrNotFound)
	wantErr(t, w.s.GrantProject(ctx, "kid", "eshop"), domain.ErrInvalid)
	wantErr(t, w.s.GrantProject(ctx, "anna", " "), domain.ErrInvalid)
}

func TestRevokedProjectGrantStopsWorkAndResults(t *testing.T) {
	w := newWorld(t)
	n := w.studio("eshop")
	w.grantProject("anna", "eshop")

	done := w.create("anna", codeInput("eshop", "done"))
	a := w.mustClaim(n)
	w.must(w.s.Complete(ctx, n, a.TaskID, domain.WorkResult{LeaseID: a.LeaseID, Outcome: domain.OutcomeCompleted,
		Summary: "tajné shrnutí", Diff: "+x := 1\n"}))
	if got := w.get("anna", done.ID); got.Result == nil || got.Result.Diff == "" {
		t.Fatalf("%+v", got)
	}
	waiting := w.create("anna", codeInput("eshop", "waiting"))

	w.must(w.s.RevokeProject(ctx, "anna", "eshop"))
	wantErr(t, w.s.RevokeProject(ctx, "anna", "eshop"), domain.ErrNotFound)

	if w.claim(n) != nil {
		t.Fatal("work handed out after revocation")
	}
	w.state(waiting.ID, domain.StateCancelled)

	page, err := w.s.List(ctx, w.pat("anna"), domain.TaskQuery{})
	w.must(err)
	repeat := w.create("anna", codeInput("eshop", "done"))
	for _, got := range append(page.Items, w.get("anna", done.ID), repeat) {
		if got.Result != nil || got.ErrorMessage != "" {
			t.Fatalf("result readable without grant: %+v", got.Result)
		}
	}
	events, err := w.s.Events(ctx, w.pat("anna"), done.ID)
	w.must(err)
	for _, e := range events {
		if strings.Contains(e.Note, "tajné") {
			t.Fatal("summary in events")
		}
	}

	grants, err := w.s.ListProjectGrants(ctx, "anna")
	w.must(err)
	if len(grants) != 1 || grants[0].RevokedAt == nil || grants[0].Principal != "anna" {
		t.Fatalf("%+v", grants)
	}
	w.grantProject("anna", "eshop")
	if got := w.get("anna", done.ID); got.Result == nil {
		t.Fatal("a new grant must make the result readable again")
	}
}
