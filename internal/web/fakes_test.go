package web

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"familyhub/internal/domain"
)

var now = time.Now().UTC()

var spaceByID = map[string]domain.Space{
	"p-adam":     {ID: "p-adam", Kind: domain.SpacePrivate, Slug: "private:adam", Name: "Soukromé"},
	"p-eva":      {ID: "p-eva", Kind: domain.SpacePrivate, Slug: "private:eva", Name: "Soukromé"},
	"parents":    {ID: "parents", Kind: domain.SpaceParents, Slug: "parents", Name: "Rodiče"},
	"family":     {ID: "family", Kind: domain.SpaceFamily, Slug: "family", Name: "Rodina"},
	"home":       {ID: "home", Kind: domain.SpaceHome, Slug: "home", Name: "Domácnost"},
	"child-nina": {ID: "child-nina", Kind: domain.SpaceChild, Slug: "child:nina", Name: "Nina"},
}

func grant(space string, role domain.Role) domain.Access {
	return domain.Access{Space: spaceByID[space], Role: role}
}

func person(name, display string, profile domain.Profile, owner bool, access ...domain.Access) *domain.Identity {
	return &domain.Identity{
		Principal: domain.Principal{ID: "id-" + name, Kind: "human", Profile: profile, Name: name,
			DisplayName: display, IsOwner: owner, Status: "active"},
		ConnectionID: "conn-" + name, ConnectionKind: domain.ConnSession, Access: access,
	}
}

func people() map[string]*domain.Identity {
	pat := person("pat", "Token", domain.ProfileAdult, false, grant("family", domain.RoleParent))
	pat.ConnectionKind = domain.ConnPAT
	return map[string]*domain.Identity{
		"adam": person("adam", "Adam", domain.ProfileAdult, true, grant("p-adam", domain.RoleOwner),
			grant("parents", domain.RoleParent), grant("family", domain.RoleParent), grant("home", domain.RoleHomeAdmin),
			grant("child-nina", domain.RoleGuardian)),
		"eva": person("eva", "Eva", domain.ProfileAdult, false, grant("p-eva", domain.RoleOwner),
			grant("parents", domain.RoleParent), grant("family", domain.RoleParent)),
		"nina": person("nina", "Nina", domain.ProfileChild, false, grant("family", domain.RoleMember),
			grant("child-nina", domain.RoleChildReader)),
		"kuchyn": person("kuchyn", "Reproduktor", domain.ProfileVoice, false, grant("family", domain.RoleVoice)),
		"pat":    pat,
	}
}

// fake implements every dependency of the UI. writes records each mutation so
// tests can assert that nothing changed.
type fake struct {
	users    map[string]*domain.Identity // by session token
	writes   []string
	memories map[string]*domain.Memory
	files    map[string]domain.Attachment
	data     map[string][]byte
	tasks    map[string]*domain.Task
	proposal *domain.Proposal
	decided  string
}

func (f *fake) wrote(format string, a ...any) { f.writes = append(f.writes, fmt.Sprintf(format, a...)) }

func newFake() *fake {
	mem := func(id, space, text string) *domain.Memory {
		return &domain.Memory{ID: id, SpaceID: space, Space: spaceByID[space].Slug, AuthorID: "id-adam", AuthorName: "Adam",
			Text: text, Status: "active", Version: 1, CreatedAt: now, UpdatedAt: now}
	}
	gift := mem("m-gift", "p-adam", "Dárek pro Evu: keramická konvice z dílny na náměstí.")
	trip := mem("m-trip", "family", "V sobotu jedeme na Karlštejn. Odjezd v 9:00, svačiny s sebou.")
	trip.VoiceAllowed = true
	idea := mem("m-idea", "family", "Mohli bychom v neděli péct buchty?")
	idea.Status, idea.AuthorName = "proposed", "Nina"

	before, after := "boiler:\n  min_run: 20\n  start: \"13:00\"\n", "boiler:\n  min_run: 20\n  start: \"11:00\"\n"
	files := []domain.FileChange{{Path: "packages/boiler.yaml", Before: &before, After: &after}}
	p := &domain.Proposal{ID: "prop-1", TaskID: "t-boiler", Revision: 1, BaseRevision: domain.BaseRevision(files), Files: files,
		Diff:        "--- a/packages/boiler.yaml\n+++ b/packages/boiler.yaml\n@@ -1,3 +1,3 @@\n boiler:\n   min_run: 20\n-  start: \"13:00\"\n+  start: \"11:00\"\n",
		Fingerprint: domain.Fingerprint("t-boiler", files), Summary: "Ohřev začne už v 11:00, kdy bývá přebytek z FVE.",
		Validation: domain.Validation{OK: true, Checks: []domain.Check{{Name: "Syntaxe YAML", OK: true}, {Name: "Minimální doba běhu", OK: true, Detail: "20 minut zachováno"}}},
		Status:     "open", ExpiresAt: now.Add(23 * time.Hour), CreatedAt: now}
	task := func(id, space, typ, text string, state domain.TaskState) *domain.Task {
		return &domain.Task{ID: id, SpaceID: space, Space: spaceByID[space].Slug, RequesterID: "id-adam", RequesterName: "Adam",
			Type: typ, Instruction: text, State: state, Demo: true, CreatedAt: now, UpdatedAt: now}
	}
	boiler := task("t-boiler", "home", domain.TaskHAPropose, "Navrhni úpravu ohřevu vody, zachovej minimální dobu běhu.", domain.StateAwaitingApproval)
	boiler.Proposal, boiler.ApprovalPath = p, "/approve/tok-1"
	boiler.Result = &domain.TaskResult{Summary: p.Summary, Demo: true, Timing: &domain.Timing{QueuedMS: 1200, RunMS: 8400},
		Tests: &domain.TestReport{Command: "ha core check", ExitCode: 0, Output: "Configuration valid"}}
	broken := task("t-broken", "home", domain.TaskHAPropose, "Uprav noční režim větrání.", domain.StateRollbackRequired)
	broken.ErrorMessage = "Obnovu se nepodařilo ověřit."

	users := map[string]*domain.Identity{}
	for k, v := range people() {
		users[k] = v
	}
	return &fake{
		users: users, proposal: p,
		memories: map[string]*domain.Memory{gift.ID: gift, trip.ID: trip, idea.ID: idea},
		files:    map[string]domain.Attachment{}, data: map[string][]byte{},
		tasks: map[string]*domain.Task{boiler.ID: boiler, broken.ID: broken},
	}
}

// --- sessions

func (f *fake) Authenticate(_ context.Context, token string, aud domain.Audience) (*domain.Identity, error) {
	if id := f.users[token]; id != nil && aud == domain.AudiencePrivate {
		return id, nil
	}
	return nil, domain.ErrUnauthorized
}
func (f *fake) Login(context.Context, string, string, domain.Audience) (string, *domain.Identity, error) {
	return "", nil, domain.ErrUnauthorized
}
func (f *fake) InviteInfo(_ context.Context, token string) (domain.Principal, error) {
	switch token {
	case "good":
		return f.users["eva"].Principal, nil
	case "speaker":
		return f.users["kuchyn"].Principal, nil
	}
	return domain.Principal{}, domain.ErrNotFound
}
func (f *fake) AcceptInvite(_ context.Context, token, _ string, _ domain.Audience) (string, *domain.Identity, error) {
	f.wrote("invite.accept %s", token)
	return "eva", f.users["eva"], nil
}
func (f *fake) Logout(_ context.Context, token string) error { f.wrote("logout"); return nil }

// --- memories

func (f *fake) visible(id *domain.Identity, memoryID string) (*domain.Memory, error) {
	m := f.memories[memoryID]
	if m == nil {
		return nil, domain.ErrNotFound
	}
	if _, ok := id.RoleIn(m.SpaceID); !ok {
		return nil, domain.ErrNotFound
	}
	return m, nil
}
func (f *fake) Search(_ context.Context, id *domain.Identity, q domain.MemoryQuery) (domain.MemoryPage, error) {
	var page domain.MemoryPage
	for _, key := range []string{"m-trip", "m-idea", "m-gift", "m-new"} {
		if m, err := f.visible(id, key); err == nil && (q.Space == "" || q.Space == m.Space) &&
			strings.Contains(strings.ToLower(m.Text), strings.ToLower(q.Text)) {
			page.Items = append(page.Items, *m)
		}
	}
	return page, nil
}
func (f *fake) Get(ctx context.Context, id *domain.Identity, memoryID string) (domain.Memory, error) {
	m, err := f.visible(id, memoryID)
	if err != nil {
		return domain.Memory{}, err
	}
	out := *m
	out.Recipients, _ = f.Recipients(ctx, id, m.Space, m.VoiceAllowed)
	return out, nil
}
func (f *fake) Save(_ context.Context, id *domain.Identity, in domain.MemoryInput) (domain.Memory, error) {
	a, err := id.ResolveSpace(in.Space)
	if err != nil {
		return domain.Memory{}, err
	}
	m := &domain.Memory{ID: "m-new", SpaceID: a.Space.ID, Space: a.Space.Slug, Text: in.Text, Source: in.Source,
		Status: "active", Version: 1, VoiceAllowed: in.VoiceAllowed, AuthorName: id.Principal.DisplayName, CreatedAt: now, UpdatedAt: now}
	if a.CanPropose() {
		m.Status = "proposed"
	}
	f.memories[m.ID] = m
	f.wrote("memory.save %s voice=%v", a.Space.Slug, in.VoiceAllowed)
	return *m, nil
}
func (f *fake) Update(_ context.Context, id *domain.Identity, memoryID string, p domain.MemoryPatch) (domain.Memory, error) {
	m, err := f.visible(id, memoryID)
	if err != nil {
		return domain.Memory{}, err
	}
	if p.Version != m.Version {
		return domain.Memory{}, domain.ErrVersionConflict
	}
	if p.Text != nil {
		m.Text = *p.Text
	}
	if p.VoiceAllowed != nil {
		m.VoiceAllowed = *p.VoiceAllowed
	}
	m.Version++
	f.wrote("memory.update %s", memoryID)
	return *m, nil
}
func (f *fake) Delete(_ context.Context, _ *domain.Identity, memoryID string, _ int) error {
	delete(f.memories, memoryID)
	f.wrote("memory.delete %s", memoryID)
	return nil
}
func (f *fake) Share(ctx context.Context, id *domain.Identity, memoryID string, in domain.ShareInput) (domain.Memory, error) {
	if !in.Confirmed {
		return domain.Memory{}, domain.ErrInvalid
	}
	f.wrote("memory.share %s", memoryID)
	return f.Save(ctx, id, domain.MemoryInput{Space: in.TargetSpace, Text: in.Text, VoiceAllowed: in.VoiceAllowed})
}
func (f *fake) Recipients(_ context.Context, _ *domain.Identity, space string, voice bool) ([]string, error) {
	out := map[string][]string{"family": {"Adam", "Eva", "Nina"}, "parents": {"Adam", "Eva"}, "home": {"Adam"},
		"child:nina": {"Adam", "Nina"}, "private:adam": {"Adam"}, "private:eva": {"Eva"}}[space]
	if voice {
		out = append(slices.Clone(out), "Reproduktor")
	}
	return out, nil
}
func (f *fake) DecideProposed(_ context.Context, _ *domain.Identity, memoryID string, version int, accept bool) error {
	if m := f.memories[memoryID]; m == nil || m.Version != version {
		return domain.ErrVersionConflict
	}
	f.wrote("memory.decide %s %v", memoryID, accept)
	return nil
}
func (f *fake) AddAttachment(_ context.Context, _ *domain.Identity, memoryID, name, ct string, r io.Reader) (domain.Attachment, error) {
	b, err := io.ReadAll(r)
	a := domain.Attachment{ID: "a1", MemoryID: memoryID, Filename: name, ContentType: ct, Size: int64(len(b)), CreatedAt: now}
	f.files[a.ID], f.data[a.ID] = a, b
	f.wrote("attachment.add %s", memoryID)
	return a, err
}
func (f *fake) ListAttachments(_ context.Context, _ *domain.Identity, memoryID string) (out []domain.Attachment, _ error) {
	for _, a := range f.files {
		if a.MemoryID == memoryID {
			out = append(out, a)
		}
	}
	return out, nil
}
func (f *fake) GetAttachment(_ context.Context, id *domain.Identity, aid string) (domain.Attachment, []byte, error) {
	a, ok := f.files[aid]
	if !ok {
		return a, nil, domain.ErrNotFound
	}
	if _, err := f.visible(id, a.MemoryID); err != nil {
		return domain.Attachment{}, nil, err
	}
	return a, f.data[aid], nil
}
func (f *fake) Export(context.Context, *domain.Identity, io.Writer) error { return nil }

// --- tasks

type fakeTasks struct{ f *fake }

func (t fakeTasks) Create(_ context.Context, id *domain.Identity, in domain.TaskInput) (domain.Task, bool, error) {
	a, err := id.ResolveSpace(in.Space)
	if err != nil {
		return domain.Task{}, false, err
	}
	t.f.wrote("task.create %s %s", in.Type, a.Space.Slug)
	task := &domain.Task{ID: "t-new", SpaceID: a.Space.ID, Space: a.Space.Slug, RequesterID: id.Principal.ID, Type: in.Type,
		Instruction: in.Instruction, State: domain.StateQueued, CreatedAt: now}
	t.f.tasks[task.ID] = task
	return *task, true, nil
}
func (t fakeTasks) Get(_ context.Context, id *domain.Identity, taskID string) (domain.Task, error) {
	task := t.f.tasks[taskID]
	if task == nil {
		return domain.Task{}, domain.ErrNotFound
	}
	if _, ok := id.RoleIn(task.SpaceID); !ok {
		return domain.Task{}, domain.ErrNotFound
	}
	return *task, nil
}
func (t fakeTasks) List(ctx context.Context, id *domain.Identity, _ domain.TaskQuery) (page domain.TaskPage, _ error) {
	for _, key := range []string{"t-boiler", "t-broken", "t-new"} {
		if task, err := t.Get(ctx, id, key); err == nil {
			page.Items = append(page.Items, task)
		}
	}
	return page, nil
}
func (t fakeTasks) Events(context.Context, *domain.Identity, string) ([]domain.TaskEvent, error) {
	return []domain.TaskEvent{{At: now, To: domain.StateQueued}, {At: now, From: domain.StateQueued, To: domain.StateRunning, Note: "uzel simulator"},
		{At: now, To: domain.StateAwaitingApproval}}, nil
}
func (t fakeTasks) Cancel(ctx context.Context, id *domain.Identity, taskID string) (domain.Task, error) {
	t.f.wrote("task.cancel %s", taskID)
	return t.Get(ctx, id, taskID)
}
func (t fakeTasks) ProposalByApprovalToken(ctx context.Context, id *domain.Identity, token string) (domain.Task, domain.Proposal, error) {
	if a, ok := id.RoleIn("home"); token != "tok-1" || !ok || a.Role != domain.RoleHomeAdmin {
		return domain.Task{}, domain.Proposal{}, domain.ErrNotFound
	}
	task, err := t.Get(ctx, id, "t-boiler")
	return task, *t.f.proposal, err
}
func (t fakeTasks) Decide(ctx context.Context, id *domain.Identity, proposalID, fp string, approve bool) (domain.Task, error) {
	t.f.wrote("task.decide %s %v", proposalID, approve)
	t.f.decided = fp
	return t.Get(ctx, id, "t-boiler")
}
func (t fakeTasks) ResolveRollback(ctx context.Context, id *domain.Identity, taskID, _ string) (domain.Task, error) {
	t.f.wrote("task.resolve %s", taskID)
	return t.Get(ctx, id, taskID)
}

// --- home, nodes, accounts

type fakeHome struct{}

func (fakeHome) Aliases(_ context.Context, id *domain.Identity) ([]domain.HomeState, error) {
	if _, ok := id.RoleIn("home"); !ok {
		return nil, nil
	}
	return []domain.HomeState{{Alias: "battery", Label: "Baterie"}, {Alias: "power", Label: "Spotřeba domu"}, {Alias: "water", Label: "Teplota vody"}}, nil
}
func (fakeHome) Read(_ context.Context, _ *domain.Identity, alias string) (domain.HomeState, error) {
	switch alias {
	case "battery":
		return domain.HomeState{Alias: alias, Label: "Baterie", Value: "78", Unit: "%", MeasuredAt: now, Demo: true}, nil
	case "power":
		return domain.HomeState{Alias: alias, Label: "Spotřeba domu", Value: "1,4", Unit: "kW", MeasuredAt: now.Add(-3 * time.Hour), Stale: true, Demo: true}, nil
	}
	return domain.HomeState{}, domain.ErrUnavailable
}

type fakeNodes struct{}

func (fakeNodes) CreateNode(context.Context, domain.Node) (domain.Node, string, error) {
	return domain.Node{}, "", domain.ErrForbidden
}
func (fakeNodes) ListNodes(context.Context) ([]domain.Node, error) {
	return []domain.Node{{Name: "simulator", Kind: "simulator", Engine: domain.EngineLocal, Online: true, LastSeenAt: &now, Problem: "nesedí zpracování"},
		{Name: "studio", Kind: "studio", Engine: domain.EngineCloud}}, nil
}
func (fakeNodes) RevokeNode(context.Context, string) error { return nil }

type fakeAccounts struct{ f *fake }

func (a fakeAccounts) CreatePrincipal(_ context.Context, _ *domain.Identity, in domain.NewPrincipal) (domain.Principal, error) {
	a.f.wrote("principal.create %s", in.Name)
	return domain.Principal{Name: in.Name}, nil
}
func (a fakeAccounts) ListPrincipals(context.Context, *domain.Identity) (out []domain.Principal, _ error) {
	for _, n := range []string{"adam", "eva", "nina", "kuchyn"} {
		out = append(out, a.f.users[n].Principal)
	}
	return out, nil
}
func (a fakeAccounts) SetPrincipalStatus(_ context.Context, _ *domain.Identity, name, status string) error {
	a.f.wrote("principal.status %s %s", name, status)
	return nil
}
func (a fakeAccounts) SetAllowedTools(_ context.Context, _ *domain.Identity, name string, tools []string) error {
	a.f.wrote("principal.tools %s %v nil=%v", name, tools, tools == nil)
	return nil
}
func (a fakeAccounts) Grant(_ context.Context, _ *domain.Identity, p, space string, role domain.Role) error {
	a.f.wrote("grant %s %s %s", p, space, role)
	return nil
}
func (a fakeAccounts) RevokeGrant(_ context.Context, _ *domain.Identity, p, space string) error {
	a.f.wrote("revoke-grant %s %s", p, space)
	return nil
}
func (a fakeAccounts) ListSpaces(context.Context, *domain.Identity) (out []domain.SpaceMembers, _ error) {
	for _, id := range []string{"family", "parents", "home"} {
		s := domain.SpaceMembers{Space: spaceByID[id]}
		for _, n := range []string{"adam", "eva", "nina", "kuchyn"} {
			if access, ok := a.f.users[n].RoleIn(id); ok {
				s.Members = append(s.Members, struct {
					Name string      `json:"name"`
					Role domain.Role `json:"role"`
				}{n, access.Role})
			}
		}
		out = append(out, s)
	}
	return out, nil
}
func (a fakeAccounts) SetCloudConsent(_ context.Context, _ *domain.Identity, space string, consent bool) error {
	a.f.wrote("consent %s %v", space, consent)
	return nil
}
func (a fakeAccounts) CreateInvite(_ context.Context, _ *domain.Identity, name string, ttl time.Duration) (string, time.Time, error) {
	a.f.wrote("invite.create %s", name)
	return "secret-invite", now.Add(ttl), nil
}
func (a fakeAccounts) ListConnections(_ context.Context, _ *domain.Identity, name string) ([]domain.Connection, error) {
	return []domain.Connection{
		{ID: "conn-" + name, Kind: domain.ConnSession, ClientName: "Safari na iPhonu", Audience: domain.AudiencePrivate, CreatedAt: now, LastUsedAt: &now},
		{ID: "oauth-" + name, Kind: domain.ConnOAuth, ClientName: "Claude", Audience: domain.AudiencePublic, CreatedAt: now},
	}, nil
}
func (a fakeAccounts) RevokeConnection(_ context.Context, _ *domain.Identity, id string) error {
	a.f.wrote("connection.revoke %s", id)
	return nil
}
func (a fakeAccounts) CreatePAT(_ context.Context, _ *domain.Identity, _, name string) (string, domain.Connection, error) {
	a.f.wrote("pat.create")
	return "fhp_shown_once", domain.Connection{ClientName: name}, nil
}

func (f *fake) config() Config {
	return Config{
		Accounts: fakeAccounts{f}, Sessions: f, Memories: f, Tasks: fakeTasks{f}, Nodes: fakeNodes{}, Home: fakeHome{},
		Demo: true, Version: "test",
		VerifyPassword: func(_ context.Context, _ *domain.Identity, password string) error {
			if password != ownerPass {
				return domain.ErrUnauthorized
			}
			return nil
		},
		ExternalSignIn: func(context.Context, *domain.Identity) (bool, bool, error) { return false, false, nil },
		ChangePassword: func(_ context.Context, id *domain.Identity, old, _ string) error {
			if old != ownerPass {
				return domain.ErrUnauthorized
			}
			f.wrote("password.change %s", id.Principal.Name)
			return nil
		},
		SessionToken: func(r *http.Request) string {
			c, err := r.Cookie("hub_session")
			if err != nil {
				return ""
			}
			return c.Value
		},
		SetSession: func(w http.ResponseWriter, token string, _ bool) {
			http.SetCookie(w, &http.Cookie{Name: "hub_session", Value: token, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode})
		},
		ClearSession: func(w http.ResponseWriter, _ bool) {
			http.SetCookie(w, &http.Cookie{Name: "hub_session", Path: "/", MaxAge: -1})
		},
	}
}
