package tasks

import (
	"testing"

	"familyhub/internal/domain"
)

// companyWorld adds the work space and two accounts that may read it to the
// family world, and returns the company realm's service beside the family one.
func companyWorld(t *testing.T) (*world, *Service) {
	t.Helper()
	w := newWorld(t)
	sp := domain.Space{Slug: "work", Kind: domain.SpaceWork}
	w.must(w.pool.QueryRow(ctx, `INSERT INTO spaces(kind,slug,name) VALUES('work','work','Firma') RETURNING id`).Scan(&sp.ID))
	w.spaces["work"] = sp
	for _, name := range []string{"anna", "petr"} {
		w.roles[name]["work"] = domain.RoleWorkReader
		w.exec(`INSERT INTO memberships(space_id,principal_id,role) VALUES($1,$2,'work_reader')`, sp.ID, w.people[name].ID)
	}
	return w, New(Config{Pool: w.pool, WorkRealm: true})
}

func overview(key string) domain.TaskInput {
	return domain.TaskInput{Type: domain.TaskWorkInvoices, Space: "work", Instruction: "2026-12-31", IdempotencyKey: key}
}

// narrowed is an account whose tools were restricted to everything but the
// invoice overview: it keeps the task tools and the work role.
func narrowed(id *domain.Identity) *domain.Identity {
	id.Principal.AllowedTools = []string{domain.ToolWhoami, domain.ToolTaskCreate, domain.ToolTaskGet, domain.ToolTaskList}
	return id
}

func TestEachRealmAcceptsOnlyItsTaskTypes(t *testing.T) {
	w, company := companyWorld(t)
	// The family service refuses the company type even with a work grant.
	_, _, err := w.s.Create(ctx, w.pat("anna"), overview("family-realm"))
	wantErr(t, err, domain.ErrInvalid)
	for _, typ := range []string{domain.TaskTextSummarize, domain.TaskHAPropose, domain.TaskCodePropose} {
		_, _, err = company.Create(ctx, w.pat("anna"), input(typ, "home", "company-"+typ))
		wantErr(t, err, domain.ErrInvalid)
	}
	in := overview("elsewhere")
	in.Space = "family"
	_, _, err = company.Create(ctx, w.pat("anna"), in)
	wantErr(t, err, domain.ErrInvalid)
	in = overview("not-a-date")
	in.Instruction = "zaplať všechno"
	_, _, err = company.Create(ctx, w.pat("anna"), in)
	wantErr(t, err, domain.ErrInvalid)
	if n := w.count(`SELECT count(*) FROM tasks`); n != 0 {
		t.Fatalf("refused requests left %d tasks", n)
	}
}

func TestCompanyTaskNeedsTheRightToTheOverview(t *testing.T) {
	w, company := companyWorld(t)
	for name, id := range map[string]*domain.Identity{"no grant": w.pat("eva"), "tool withheld": narrowed(w.pat("anna"))} {
		_, _, err := company.Create(ctx, id, overview(name))
		wantErr(t, err, domain.ErrForbidden)
	}
	task, _, err := company.Create(ctx, w.pat("anna"), overview("a"))
	w.must(err)
	if _, err := company.Get(ctx, w.pat("petr"), task.ID); err != nil {
		t.Fatalf("another work reader: %v", err)
	}
	for name, id := range map[string]*domain.Identity{"no grant": w.pat("eva"), "tool withheld": narrowed(w.pat("petr"))} {
		_, err := company.Get(ctx, id, task.ID)
		wantErr(t, err, domain.ErrNotFound)
		_, err = company.Events(ctx, id, task.ID)
		wantErr(t, err, domain.ErrNotFound)
		page, err := company.List(ctx, id, domain.TaskQuery{})
		w.must(err)
		if len(page.Items) != 0 {
			t.Errorf("%s lists %d company tasks", name, len(page.Items))
		}
	}
}

func TestCompanyQueueAndItsWorker(t *testing.T) {
	w, company := companyWorld(t)
	for name, n := range map[string]domain.Node{
		"family kind on work queue": {Name: "a", Kind: "simulator", Queues: []string{"work"}},
		"work kind on home queue":   {Name: "b", Kind: "work", Queues: []string{"home"}},
		"work kind on both":         {Name: "c", Kind: "work", Queues: []string{"work", "text"}},
		"cloud work node":           {Name: "d", Kind: "work", Queues: []string{"work"}, Engine: domain.EngineCloud},
	} {
		if n.Engine == "" {
			n.Engine = domain.EngineLocal
		}
		n.Operations = []domain.Operation{domain.OpPropose}
		if _, _, err := company.CreateNode(ctx, n); err == nil {
			t.Errorf("%s: node accepted", name)
		}
	}
	node := w.node("firm", "work", "work")

	// Rows that do not belong to the realm are never handed out, whatever the
	// queue column says.
	task, _, err := company.Create(ctx, w.pat("anna"), overview("a"))
	w.must(err)
	w.exec(`UPDATE tasks SET type='text.summarize' WHERE id=$1`, task.ID)
	claim := func(s *Service) *domain.Assignment {
		a, err := s.Claim(ctx, node, domain.ClaimRequest{Engine: domain.EngineLocal})
		w.must(err)
		return a
	}
	if a := claim(company); a != nil {
		t.Fatalf("company worker got a %s task", a.Type)
	}
	w.exec(`UPDATE tasks SET type=$2 WHERE id=$1`, task.ID, domain.TaskWorkInvoices)
	if a := claim(w.s); a != nil {
		t.Fatalf("family realm handed out %s", a.Type)
	}
	a := claim(company)
	if a == nil || a.TaskID != task.ID || a.Instruction != "2026-12-31" {
		t.Fatalf("claim: %+v", a)
	}

	// The requester loses the tool before the worker starts: nothing is run.
	second, _, err := company.Create(ctx, w.pat("petr"), overview("b"))
	w.must(err)
	w.exec(`UPDATE principals SET allowed_tools='{whoami,task_create,task_get}' WHERE name='petr'`)
	if a := claim(company); a != nil {
		t.Fatalf("claimed for a requester without the right: %+v", a)
	}
	if n := w.count(`SELECT count(*) FROM tasks WHERE id=$1 AND state='cancelled'`, second.ID); n != 1 {
		t.Fatal("orphaned company task was not cancelled")
	}
}

func TestEnsureWorkNodeKeepsRevocationUntilTheTokenChanges(t *testing.T) {
	_, company := companyWorld(t)
	old, fresh := "hubn_"+"0123456789abcdef0123456789abcdef", "hubn_"+"fedcba9876543210fedcba9876543210"
	ensure := func(token string) {
		t.Helper()
		if err := company.EnsureWorkNode(ctx, token); err != nil {
			t.Fatal(err)
		}
	}
	works := func(token string) bool { _, err := company.AuthenticateNode(ctx, token); return err == nil }
	ensure(old)
	ensure(old)
	if list, err := company.ListNodes(ctx); err != nil || len(list) != 1 || !works(old) {
		t.Fatalf("after two registrations: %v %+v", err, list)
	}
	if err := company.RevokeNode(ctx, workNodeName); err != nil {
		t.Fatal(err)
	}
	ensure(old)
	if works(old) {
		t.Fatal("a restart revived a revoked worker")
	}
	ensure(fresh)
	if !works(fresh) || works(old) {
		t.Fatal("a new token did not replace the old one")
	}
	if err := company.EnsureWorkNode(ctx, ""); err == nil {
		t.Fatal("empty token accepted")
	}
}
