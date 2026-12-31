package audit_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"familyhub/internal/audit"
	"familyhub/internal/db/dbtest"
	"familyhub/internal/domain"
	"familyhub/internal/memory"

	"github.com/jackc/pgx/v5/pgxpool"
)

type world struct {
	t    *testing.T
	ctx  context.Context
	pool *pgxpool.Pool
}

func (w *world) one(sql string, args ...any) (id string) {
	w.t.Helper()
	if err := w.pool.QueryRow(w.ctx, sql, args...).Scan(&id); err != nil {
		w.t.Fatal(err)
	}
	return id
}

func (w *world) space(kind, slug string) domain.Space {
	id := w.one(`INSERT INTO spaces(kind,slug,name) VALUES($1,$2,$2) RETURNING id::text`, kind, slug)
	return domain.Space{ID: id, Kind: domain.SpaceKind(kind), Slug: slug}
}

func (w *world) adult(name string, owner bool, shared ...domain.Access) *domain.Identity {
	pid := w.one(`INSERT INTO principals(kind,profile,name,display_name,is_owner)
		VALUES('human','adult',$1,$1,$2) RETURNING id::text`, name, owner)
	own := domain.Access{Space: w.space("private", "private:"+name), Role: domain.RoleOwner}
	id := &domain.Identity{ConnectionKind: domain.ConnSession, Access: append([]domain.Access{own}, shared...),
		Principal: domain.Principal{ID: pid, Name: name, Profile: domain.ProfileAdult, IsOwner: owner}}
	for _, a := range id.Access {
		w.one(`INSERT INTO memberships(space_id,principal_id,role) VALUES($1,$2,$3) RETURNING id::text`, a.Space.ID, pid, string(a.Role))
	}
	return id
}

// objects creates one record of every kind holding user content, through the
// space given, and audits it as the author.
func (w *world) objects(s *memory.Service, author *domain.Identity, space domain.Space) []string {
	w.t.Helper()
	m, err := s.Save(w.ctx, author, domain.MemoryInput{Space: space.Slug, Text: "poznámka"})
	if err != nil {
		w.t.Fatal(err)
	}
	a, err := s.AddAttachment(w.ctx, author, m.ID, "a.txt", "text/plain", strings.NewReader("x"))
	if err != nil {
		w.t.Fatal(err)
	}
	task := w.one(`INSERT INTO tasks(space_id,requester_id,type,queue,target,instruction,idempotency_key,request_hash,deadline)
		VALUES($1,$2,'text.summarize','text','hub','x',gen_random_uuid()::text,'x',now()) RETURNING id::text`, space.ID, author.Principal.ID)
	proposal := w.one(`INSERT INTO proposals(task_id,revision,base_revision,files,diff,fingerprint,validation,expires_at)
		VALUES($1,1,'b','[]','','f','{}',now()) RETURNING id::text`, task)
	for _, e := range [][3]string{{"task.create", "task", task}, {"task.approve", "proposal", proposal}} {
		if err := audit.Write(w.ctx, w.pool, author, e[0], e[1], e[2], "ok"); err != nil {
			w.t.Fatal(err)
		}
	}
	return []string{m.ID, a.ID, task, proposal}
}

func (w *world) seen(viewer *domain.Identity, limit int) []string {
	w.t.Helper()
	events, err := audit.List(w.ctx, w.pool, viewer, viewer.CanUseTool, true, limit)
	if err != nil {
		w.t.Fatal(err)
	}
	var ids []string
	for _, e := range events {
		ids = append(ids, e.ObjectID)
	}
	return ids
}

// The installation owner administers accounts but must not learn that another
// adult's private records exist. Checked with either adult as the owner.
func TestListAllHidesForeignPrivateObjects(t *testing.T) {
	for _, names := range [][2]string{{"adam", "eva"}, {"eva", "adam"}} {
		t.Run("owner="+names[0], func(t *testing.T) {
			w := &world{t, context.Background(), dbtest.New(t)}
			s := memory.New(w.pool)
			family := w.space("family", "family")
			parent := domain.Access{Space: family, Role: domain.RoleParent}
			owner := w.adult(names[0], true, parent)
			other := w.adult(names[1], false, parent)

			mine := w.objects(s, owner, owner.Access[0].Space)
			shared := w.objects(s, other, family)
			private := w.objects(s, other, other.Access[0].Space)

			// A refused probe and a deleted shared record of the other adult.
			gone, err := s.Save(w.ctx, other, domain.MemoryInput{Space: "family", Text: "smazaná"})
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Delete(w.ctx, other, gone.ID, 1); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Get(w.ctx, other, mine[0]); err == nil {
				t.Fatal("private note leaked")
			}
			unknown := "11111111-1111-1111-1111-111111111111"
			for _, e := range [][2]string{{"memory.get", unknown}, {"memory.export", ""}} {
				if err := audit.Write(w.ctx, w.pool, other, e[0], "memory", e[1], "ok"); err != nil {
					t.Fatal(err)
				}
			}
			// Account administration of others stays visible.
			account := []string{"principal.create", "connection.revoke", "session.login", "node.create", "grant.add", "token.create"}
			types := []string{"principal", "connection", "connection", "node", "space", ""}
			for i, op := range account {
				if err := audit.Write(w.ctx, w.pool, other, op, types[i], "", "ok"); err != nil {
					t.Fatal(err)
				}
			}

			events, err := audit.List(w.ctx, w.pool, owner, owner.CanUseTool, true, 1000)
			if err != nil {
				t.Fatal(err)
			}
			var ids, ops []string
			for _, e := range events {
				ids, ops = append(ids, e.ObjectID), append(ops, e.Operation)
				if e.PrincipalID == other.Principal.ID && e.ObjectType == "memory" &&
					e.ObjectID != shared[0] && e.ObjectID != mine[0] { // a probe of the owner's own note is his business
					t.Errorf("foreign event leaked: %s %q", e.Operation, e.ObjectID)
				}
			}
			for _, id := range append(slices.Clone(private), gone.ID, unknown) {
				if slices.Contains(ids, id) {
					t.Errorf("foreign object %s visible", id)
				}
			}
			for _, id := range append(slices.Clone(mine), shared...) {
				if !slices.Contains(ids, id) {
					t.Errorf("object %s missing", id)
				}
			}
			for _, op := range account {
				if !slices.Contains(ops, op) {
					t.Errorf("administration event %s missing", op)
				}
			}

			// Filtering happens before the limit: newer hidden events do not
			// push visible ones out, and do not show as a gap in the count.
			for range 5 {
				w.objects(s, other, other.Access[0].Space)
			}
			if got := w.seen(owner, len(events)); len(got) != len(events) || !slices.Equal(got, ids) {
				t.Errorf("hidden events changed the list: %d of %d", len(got), len(events))
			}

			if _, err := audit.List(w.ctx, w.pool, other, other.CanUseTool, true, 10); err == nil {
				t.Error("non-owner may list all")
			}
			// Own list is unaffected.
			own, err := audit.List(w.ctx, w.pool, other, other.CanUseTool, false, 1000)
			if err != nil || !slices.ContainsFunc(own, func(e domain.AuditEvent) bool { return e.ObjectID == private[0] }) {
				t.Errorf("own events missing: %v", err)
			}
		})
	}
}

// Which foreign tools another adult used is as private as his notes; what the
// owner set up, and what a child did, he sees.
func TestForeignToolUseStaysWithItsAdult(t *testing.T) {
	for _, names := range [][2]string{{"adam", "eva"}, {"eva", "adam"}} {
		t.Run("owner="+names[0], func(t *testing.T) {
			w := &world{t, context.Background(), dbtest.New(t)}
			owner, other := w.adult(names[0], true), w.adult(names[1], false)
			child := &domain.Identity{ConnectionKind: domain.ConnSession, Principal: domain.Principal{Profile: domain.ProfileChild}}
			child.Principal.ID = w.one(`INSERT INTO principals(kind,profile,name,display_name)
				VALUES('human','child','baruska','baruska') RETURNING id::text`)
			write := func(who *domain.Identity, op, object string) {
				if err := audit.Write(w.ctx, w.pool, who, op, "mcp_tool", object, "ok"); err != nil {
					t.Fatal(err)
				}
			}
			write(owner, "mcp.call", "shop__own")
			write(child, "mcp.call", "shop__child")
			write(child, "mcp.order.request", "shop__child_order")
			setup := []string{"mcp.server.add", "mcp.tool.approve", "mcp.grant.add"}
			// Which account an adult connected and which AI gets what is his own.
			personal := []string{"mcp.account.connect", "mcp.account.disconnect", "mcp.connection.servers"}
			for _, op := range personal {
				write(other, op, "set-"+op)
				write(owner, op, "own-"+op)
				write(child, op, "child-"+op)
			}
			for _, op := range setup {
				write(other, op, "set-"+op)
			}
			// Newer than everything else: they must not push it out of a limit.
			for _, op := range []string{"mcp.call", "mcp.order.request", "mcp.order.confirm", "mcp.order.reject"} {
				write(other, op, "shop__private")
			}

			got := w.seen(owner, 100)
			want := []string{"shop__own", "shop__child", "shop__child_order"}
			for _, op := range personal {
				want = append(want, "own-"+op, "child-"+op)
			}
			for _, op := range setup {
				want = append(want, "set-"+op)
			}
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("owner sees %v", got)
			}
			if got := w.seen(owner, len(want)); len(got) != len(want) || slices.Contains(got, "shop__private") {
				t.Fatalf("hidden events count in the limit: %v", got)
			}
			// The adult sees his own use and nobody else's.
			events, err := audit.List(w.ctx, w.pool, other, other.CanUseTool, false, 100)
			if err != nil || len(events) != len(setup)+len(personal)+4 {
				t.Fatal(len(events), err)
			}
			for _, e := range events {
				if e.PrincipalID != other.Principal.ID {
					t.Fatal("foreign event", e)
				}
			}
		})
	}
}
