package httpapi

import (
	"context"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/work"
)

var (
	spaceFamily = domain.Space{ID: "s-family", Kind: domain.SpaceFamily, Slug: "family", Name: "Rodina"}
	spaceHome   = domain.Space{ID: "s-home", Kind: domain.SpaceHome, Slug: "home", Name: "Domácnost"}
	spaceWork   = domain.Space{ID: "s-work", Kind: domain.SpaceWork, Slug: "work", Name: "Firma"}
)

func private(name string) domain.Space {
	return domain.Space{ID: "s-" + name, Kind: domain.SpacePrivate, Slug: "private:" + name, Name: "Soukromé"}
}

func person(name string, profile domain.Profile, conn domain.ConnectionKind, access ...domain.Access) *domain.Identity {
	return &domain.Identity{
		Principal:    domain.Principal{ID: "p-" + name, Name: name, DisplayName: strings.ToUpper(name[:1]) + name[1:], Profile: profile},
		ConnectionID: "c-" + name, ConnectionKind: conn, Access: access,
	}
}

func adult(name string, conn domain.ConnectionKind) *domain.Identity {
	return person(name, domain.ProfileAdult, conn,
		domain.Access{Space: private(name), Role: domain.RoleOwner},
		domain.Access{Space: spaceFamily, Role: domain.RoleParent},
		domain.Access{Space: spaceHome, Role: domain.RoleHomeAdmin})
}

type fakeAuth struct {
	mu     sync.Mutex
	tokens map[string]*domain.Identity
	err    error
}

func (a *fakeAuth) Authenticate(_ context.Context, token string, _ domain.Audience) (*domain.Identity, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.err != nil {
		return nil, a.err
	}
	id, ok := a.tokens[token]
	if !ok {
		return nil, domain.ErrUnauthorized
	}
	cp := *id
	return &cp, nil
}

func (a *fakeAuth) revoke(token string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.tokens, token)
}

// fakeMemories enforces the one rule the tests rely on: only own spaces.
type fakeMemories struct {
	domain.Memories
	mu        sync.Mutex
	items     []domain.Memory
	err       error
	deleted   []string
	exportErr error
	exportOut string
}

func (f *fakeMemories) Search(_ context.Context, id *domain.Identity, q domain.MemoryQuery) (domain.MemoryPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return domain.MemoryPage{}, f.err
	}
	var page domain.MemoryPage
	for _, m := range f.items {
		if _, ok := id.RoleIn(m.SpaceID); ok && strings.Contains(m.Text, q.Text) {
			page.Items = append(page.Items, m)
		}
	}
	return page, nil
}

func (f *fakeMemories) Get(_ context.Context, id *domain.Identity, memoryID string) (domain.Memory, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.items {
		if _, ok := id.RoleIn(m.SpaceID); ok && m.ID == memoryID {
			return m, f.err
		}
	}
	return domain.Memory{}, domain.ErrNotFound
}

func (f *fakeMemories) Save(_ context.Context, id *domain.Identity, in domain.MemoryInput) (domain.Memory, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return domain.Memory{}, f.err
	}
	access, err := id.ResolveSpace(in.Space)
	if err != nil {
		return domain.Memory{}, err
	}
	m := domain.Memory{ID: "m" + strconv.Itoa(len(f.items)+1), SpaceID: access.Space.ID, Space: access.Space.Slug,
		AuthorID: id.Principal.ID, AuthorName: id.Principal.DisplayName, Text: in.Text, Status: "active", Version: 1,
		Recipients: []string{id.Principal.DisplayName}}
	f.items = append(f.items, m)
	return m, nil
}

func (f *fakeMemories) Update(_ context.Context, _ *domain.Identity, memoryID string, p domain.MemoryPatch) (domain.Memory, error) {
	if f.err != nil {
		return domain.Memory{}, f.err
	}
	return domain.Memory{ID: memoryID, Version: p.Version + 1, Space: "family"}, nil
}

func (f *fakeMemories) Delete(_ context.Context, _ *domain.Identity, memoryID string, _ int) error {
	f.deleted = append(f.deleted, memoryID)
	return nil
}

func (f *fakeMemories) AddAttachment(_ context.Context, _ *domain.Identity, memoryID, filename, contentType string, r io.Reader) (domain.Attachment, error) {
	// Same reading contract as package memory.
	data, err := io.ReadAll(io.LimitReader(r, domain.MaxAttachmentBytes+1))
	if err != nil {
		return domain.Attachment{}, domain.ErrInvalid
	}
	if len(data) > domain.MaxAttachmentBytes {
		return domain.Attachment{}, domain.ErrTooLarge
	}
	return domain.Attachment{ID: "a1", MemoryID: memoryID, Filename: filename, ContentType: contentType, Size: int64(len(data))}, nil
}

func (f *fakeMemories) ListAttachments(context.Context, *domain.Identity, string) ([]domain.Attachment, error) {
	return nil, nil
}

func (f *fakeMemories) GetAttachment(context.Context, *domain.Identity, string) (domain.Attachment, []byte, error) {
	return domain.Attachment{ID: "a1", Filename: `účet "1".html`, ContentType: "text/html"}, []byte("<b>x</b>"), nil
}

func (f *fakeMemories) Export(_ context.Context, _ *domain.Identity, w io.Writer) error {
	if f.exportOut != "" {
		if _, err := io.WriteString(w, f.exportOut); err != nil {
			return err
		}
	}
	return f.exportErr
}

type fakeTasks struct {
	domain.Tasks
	mu    sync.Mutex
	items []domain.Task
}

func (f *fakeTasks) Create(_ context.Context, id *domain.Identity, in domain.TaskInput) (domain.Task, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	access, err := id.ResolveSpace(in.Space)
	if err != nil {
		return domain.Task{}, false, err
	}
	for _, t := range f.items {
		if t.RequesterID == id.Principal.ID && t.IdempotencyKey == in.IdempotencyKey {
			if t.Instruction != in.Instruction {
				return domain.Task{}, false, domain.ErrIdempotencyConflict
			}
			return t, false, nil
		}
	}
	t := domain.Task{ID: "t" + strconv.Itoa(len(f.items)+1), SpaceID: access.Space.ID, Space: access.Space.Slug,
		RequesterID: id.Principal.ID, Type: in.Type, Instruction: in.Instruction, IdempotencyKey: in.IdempotencyKey,
		State: domain.StateQueued, Demo: true}
	f.items = append(f.items, t)
	return t, true, nil
}

func (f *fakeTasks) Get(_ context.Context, id *domain.Identity, taskID string) (domain.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, t := range f.items {
		if t.ID == taskID && t.RequesterID == id.Principal.ID {
			content := "secret file content"
			t.Proposal = &domain.Proposal{ID: "pr1", Summary: "Úprava ohřevu", Status: "open", Diff: "+ x",
				Files: []domain.FileChange{{Path: "a.yaml", After: &content}}}
			return t, nil
		}
	}
	return domain.Task{}, domain.ErrNotFound
}

func (f *fakeTasks) List(_ context.Context, id *domain.Identity, _ domain.TaskQuery) (domain.TaskPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var page domain.TaskPage
	for _, t := range f.items {
		if t.RequesterID == id.Principal.ID {
			page.Items = append(page.Items, t)
		}
	}
	return page, nil
}

func (f *fakeTasks) Events(context.Context, *domain.Identity, string) ([]domain.TaskEvent, error) {
	return nil, nil
}

func (f *fakeTasks) Cancel(_ context.Context, _ *domain.Identity, taskID string) (domain.Task, error) {
	return domain.Task{ID: taskID, State: domain.StateCancelled}, nil
}

type fakeHome struct{}

func (fakeHome) Read(_ context.Context, _ *domain.Identity, alias string) (domain.HomeState, error) {
	if alias != "battery" {
		return domain.HomeState{}, domain.ErrNotFound
	}
	return domain.HomeState{Alias: alias, Label: "Baterie", Value: "81", Unit: "%",
		MeasuredAt: time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC), Stale: true, Demo: true}, nil
}

func (fakeHome) Aliases(context.Context, *domain.Identity) ([]domain.HomeState, error) {
	return []domain.HomeState{{Alias: "battery", Label: "Baterie"}}, nil
}

type fakeQueue struct {
	domain.WorkQueue
	resultSize int
}

func (f *fakeQueue) AuthenticateNode(_ context.Context, token string) (*domain.Node, error) {
	if token != "node-token" {
		return nil, domain.ErrUnauthorized
	}
	return &domain.Node{ID: "n1"}, nil
}

func (f *fakeQueue) Claim(_ context.Context, _ *domain.Node, req domain.ClaimRequest) (*domain.Assignment, error) {
	if req.Version == "idle" {
		return nil, nil
	}
	return &domain.Assignment{TaskID: "t1", LeaseID: "l1"}, nil
}

func (f *fakeQueue) Heartbeat(context.Context, *domain.Node, string, domain.HeartbeatRequest) (domain.HeartbeatResponse, error) {
	return domain.HeartbeatResponse{}, domain.ErrLeaseLost
}

func (f *fakeQueue) Complete(_ context.Context, _ *domain.Node, _ string, res domain.WorkResult) error {
	f.resultSize = len(res.Summary)
	return nil
}

type fakeInvoices struct{}

func (fakeInvoices) Summary(_ context.Context, asOf time.Time) (work.Summary, error) {
	return work.Summary{AsOf: asOf.Format("2006-01-02"), Source: "test", Demo: true,
		Currencies: []work.CurrencyTotal{{Currency: "CZK", Count: 2, Total: "100.00"}}}, nil
}

var toolNames = func(names []string) []string { slices.Sort(names); return names }
