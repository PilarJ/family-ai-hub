package mcpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
)

const (
	textPreviewRunes = 1000
	listPreviewRunes = 200
	maxDiffRunes     = 60000
)

// SpaceInfo and Me are the whoami answer, shared by MCP and REST (/v1/me).
type SpaceInfo struct {
	Slug     string           `json:"slug"`
	Name     string           `json:"name"`
	Kind     domain.SpaceKind `json:"kind"`
	Role     domain.Role      `json:"role"`
	CanWrite bool             `json:"can_write"`
}

type Me struct {
	ID             string                `json:"id"`
	Name           string                `json:"name"`
	DisplayName    string                `json:"display_name"`
	Profile        domain.Profile        `json:"profile"`
	IsOwner        bool                  `json:"is_owner"`
	ConnectionID   string                `json:"connection_id"`
	ConnectionKind domain.ConnectionKind `json:"connection_kind"`
	Spaces         []SpaceInfo           `json:"spaces"`
	Tools          []string              `json:"tools"`
	Demo           bool                  `json:"demo"`
	Version        string                `json:"version"`
}

func Whoami(id *domain.Identity, workRealm bool, version string, demo bool) Me {
	p := id.Principal
	me := Me{ID: p.ID, Name: p.Name, DisplayName: p.DisplayName, Profile: p.Profile, IsOwner: p.IsOwner,
		ConnectionID: id.ConnectionID, ConnectionKind: id.ConnectionKind,
		Spaces: []SpaceInfo{}, Tools: ToolsFor(id, workRealm), Demo: demo, Version: version}
	for _, a := range id.Access {
		me.Spaces = append(me.Spaces, SpaceInfo{a.Space.Slug, a.Space.Name, a.Space.Kind, a.Role, a.CanWrite()})
	}
	return me
}

func (a *api) whoami(ctx context.Context, id *domain.Identity, args json.RawMessage) (string, any, error) {
	if err := decodeArgs(args, &struct{}{}); err != nil {
		return "", nil, err
	}
	me := Whoami(id, a.cfg.WorkInvoices != nil, a.cfg.Version, a.cfg.Demo)
	me.Tools = Offered(me.Tools, a.parts())
	for _, o := range a.moduleOps(ctx, id) {
		me.Tools = append(me.Tools, o.Name)
	}
	spaces := make([]string, len(me.Spaces))
	for i, s := range me.Spaces {
		access := i18n.T("čtení")
		if s.CanWrite {
			access = i18n.T("čtení i zápis")
		}
		spaces[i] = s.Slug + " (" + access + ")"
	}
	return fmt.Sprintf(i18n.T("Přihlášen: %s (%s). Prostory: %s. Nástroje: %s."),
		me.DisplayName, me.Name, strings.Join(spaces, ", "), strings.Join(me.Tools, ", ")), me, nil
}

func (a *api) memorySearch(ctx context.Context, id *domain.Identity, args json.RawMessage) (string, any, error) {
	var in struct {
		Query  string `json:"query"`
		Space  string `json:"space"`
		Limit  *int   `json:"limit"`
		Cursor string `json:"cursor"`
	}
	if err := decodeArgs(args, &in); err != nil {
		return "", nil, err
	}
	limit, err := pageLimit(in.Limit)
	if err != nil {
		return "", nil, err
	}
	if err := atMost("query", in.Query, maxQueryRunes); err != nil {
		return "", nil, err
	}
	page, err := a.cfg.Memories.Search(ctx, id, domain.MemoryQuery{Text: in.Query, Space: in.Space, Limit: limit, Cursor: in.Cursor})
	if err != nil {
		return "", nil, err
	}
	if page.Items == nil {
		page.Items = []domain.Memory{}
	}
	var b strings.Builder
	fmt.Fprintf(&b, i18n.T("Nalezeno záznamů: %d."), len(page.Items))
	// Some clients pass only the text to the model, so it carries the records.
	for _, m := range page.Items {
		fmt.Fprintf(&b, i18n.T("\n- ID %s, %s, verze %d, %s: %s"), m.ID, m.Space, m.Version, m.AuthorName, preview(m.Text, textPreviewRunes))
		if m.Status == "proposed" {
			b.WriteString(i18n.T(" [návrh, čeká na rodiče]"))
		}
		if m.ValidUntil != nil {
			fmt.Fprintf(&b, i18n.T(" (platí do %s)"), a.local(*m.ValidUntil))
		}
	}
	if page.NextCursor != "" {
		b.WriteString(i18n.T("\nDalší stránka: cursor ") + page.NextCursor)
	}
	return b.String(), page, nil
}

func (a *api) memorySave(ctx context.Context, id *domain.Identity, args json.RawMessage) (string, any, error) {
	var in domain.MemoryInput
	if err := decodeArgs(args, &in); err != nil {
		return "", nil, err
	}
	if strings.TrimSpace(in.Text) == "" {
		return "", nil, domain.ErrInvalid.WithMessage(i18n.T("Chybí text záznamu."))
	}
	if err := atMost("text", in.Text, domain.MaxMemoryRunes); err != nil {
		return "", nil, err
	}
	if err := atMost("source", in.Source, maxSourceRunes); err != nil {
		return "", nil, err
	}
	m, err := a.cfg.Memories.Save(ctx, id, in)
	if err != nil {
		return "", nil, err
	}
	verb := i18n.T("Uloženo")
	if m.Status == "proposed" {
		verb = i18n.T("Navrženo rodičům ke schválení")
	}
	return fmt.Sprintf(i18n.T("%s. ID %s, prostor %s, verze %d. %s"), verb, m.ID, m.Space, m.Version, recipients(m.Recipients)), m, nil
}

func (a *api) memoryUpdate(ctx context.Context, id *domain.Identity, args json.RawMessage) (string, any, error) {
	var in struct {
		ID string `json:"id"`
		domain.MemoryPatch
	}
	if err := decodeArgs(args, &in); err != nil {
		return "", nil, err
	}
	if in.ID == "" || in.Version < 1 {
		return "", nil, domain.ErrInvalid.WithMessage(i18n.T("Vyplňte id a version."))
	}
	// Widening who hears a record is confirmed by a person in the web UI.
	if in.VoiceAllowed != nil && *in.VoiceAllowed {
		return "", nil, domain.ErrForbidden.WithMessage(i18n.T("Zpřístupnění pro hlas potvrďte ve webové správě Hubu."))
	}
	if in.Text != nil {
		if err := atMost("text", *in.Text, domain.MaxMemoryRunes); err != nil {
			return "", nil, err
		}
	}
	m, err := a.cfg.Memories.Update(ctx, id, in.ID, in.MemoryPatch)
	if err != nil {
		return "", nil, err
	}
	return fmt.Sprintf(i18n.T("Upraveno. ID %s, nová verze %d, prostor %s. %s"), m.ID, m.Version, m.Space, recipients(m.Recipients)), m, nil
}

type taskPathKey struct{}

// WithTaskPath tells the tools under which prefix the listener of this request
// serves a task's detail; "" means it serves none. Without it the family web
// page is assumed.
func WithTaskPath(ctx context.Context, prefix string) context.Context {
	return context.WithValue(ctx, taskPathKey{}, prefix)
}

func taskPath(ctx context.Context, id string) string {
	prefix, set := ctx.Value(taskPathKey{}).(string)
	if !set {
		prefix = "/tasks/"
	}
	if prefix == "" {
		return ""
	}
	return prefix + id
}

// TaskCreated answers task_create immediately; the work happens later.
type TaskCreated struct {
	ID         string           `json:"id"`
	State      domain.TaskState `json:"state"`
	StateNote  string           `json:"state_note,omitempty"`
	Type       string           `json:"type"`
	Space      string           `json:"space"`
	DetailPath string           `json:"detail_path,omitempty"`
	Created    bool             `json:"created"` // false = idempotent repeat
	Demo       bool             `json:"demo"`
}

func (a *api) taskCreate(ctx context.Context, id *domain.Identity, args json.RawMessage) (string, any, error) {
	var in domain.TaskInput
	if err := decodeArgs(args, &in); err != nil {
		return "", nil, err
	}
	types := domain.TaskTypes
	if a.cfg.WorkInvoices != nil {
		types = domain.WorkTaskTypes
	}
	if _, ok := types[in.Type]; !ok {
		return "", nil, domain.ErrInvalid.WithMessage(i18n.T("Neznámý typ úkolu. Povolené: ") + strings.Join(slices.Sorted(maps.Keys(types)), ", ") + ".")
	}
	if in.Space == "" || strings.TrimSpace(in.Instruction) == "" || in.IdempotencyKey == "" {
		return "", nil, domain.ErrInvalid.WithMessage(i18n.T("Vyplňte space, instruction a idempotency_key."))
	}
	if err := atMost("instruction", in.Instruction, maxInstructRunes); err != nil {
		return "", nil, err
	}
	if err := atMost("idempotency_key", in.IdempotencyKey, maxKeyRunes); err != nil {
		return "", nil, err
	}
	t, created, err := a.cfg.Tasks.Create(ctx, id, in)
	if err != nil {
		return "", nil, err
	}
	out := TaskCreated{ID: t.ID, State: t.State, StateNote: t.StateNote, Type: t.Type, Space: t.Space,
		DetailPath: taskPath(ctx, t.ID), Created: created, Demo: t.Demo || a.cfg.Demo}
	text := i18n.T("Úkol přijat.")
	if !created {
		text = i18n.T("Úkol s tímto klíčem už existuje, nový nevznikl.")
	}
	detail := "detail " + out.DetailPath
	if out.DetailPath == "" {
		detail = i18n.T("detail zjistíte nástrojem task_get")
	}
	text += fmt.Sprintf(i18n.T(" ID %s, stav %s, prostor %s, %s."), out.ID, out.State, out.Space, detail)
	if out.StateNote != "" {
		text += " " + out.StateNote
	}
	return text + demoNote(out.Demo), out, nil
}

func (a *api) taskGet(ctx context.Context, id *domain.Identity, args json.RawMessage) (string, any, error) {
	var in struct {
		ID string `json:"id"`
	}
	if err := decodeArgs(args, &in); err != nil {
		return "", nil, err
	}
	if in.ID == "" {
		return "", nil, domain.ErrInvalid.WithMessage(i18n.T("Chybí id úkolu."))
	}
	t, err := a.cfg.Tasks.Get(ctx, id, in.ID)
	if err != nil {
		return "", nil, err
	}
	t = slimTask(t)

	var b strings.Builder
	fmt.Fprintf(&b, i18n.T("Úkol %s (%s, prostor %s): stav %s."), t.ID, t.Type, t.Space, t.State)
	if t.StateNote != "" {
		b.WriteString(" " + t.StateNote)
	}
	if p := t.Proposal; p != nil {
		fmt.Fprintf(&b, i18n.T("\nNávrh (revize %d, %s): %s"), p.Revision, p.Status, preview(p.Summary, textPreviewRunes))
		for _, c := range p.Validation.Checks {
			verdict := i18n.T("v pořádku")
			if !c.OK {
				verdict = i18n.T("selhala")
			}
			fmt.Fprintf(&b, i18n.T("\n- kontrola %s: %s"), c.Name, verdict)
		}
		if t.State == domain.StateAwaitingApproval {
			b.WriteString(i18n.T("\nZměna není nasazená, čeká na schválení člověkem."))
		}
	}
	if r := t.Result; r != nil {
		b.WriteString(i18n.T("\nVýsledek: ") + preview(r.Summary, textPreviewRunes))
		if r.Tests != nil {
			fmt.Fprintf(&b, i18n.T("\nTesty skončily kódem %d."), r.Tests.ExitCode)
		}
		if r.RolledBack {
			b.WriteString(i18n.T("\nZměna byla vrácena do původního stavu."))
		}
	}
	if t.ErrorCode != "" {
		fmt.Fprintf(&b, i18n.T("\nChyba %s: %s"), t.ErrorCode, t.ErrorMessage)
	}
	if t.ApprovalPath != "" {
		b.WriteString(i18n.T("\nSchválení ve webové správě: ") + t.ApprovalPath)
	}
	b.WriteString(demoNote(t.Demo))
	return b.String(), t, nil
}

// slimTask drops full file contents and bounds diffs so one answer stays within
// client limits.
func slimTask(t domain.Task) domain.Task {
	if t.Proposal != nil {
		p := *t.Proposal
		p.Files = nil
		p.Diff = preview(p.Diff, maxDiffRunes)
		t.Proposal = &p
	}
	if t.Result != nil {
		r := *t.Result
		r.Diff = preview(r.Diff, maxDiffRunes)
		t.Result = &r
	}
	return t
}

func (a *api) taskList(ctx context.Context, id *domain.Identity, args json.RawMessage) (string, any, error) {
	var in struct {
		Query  string `json:"query"`
		Space  string `json:"space"`
		State  string `json:"state"`
		Limit  *int   `json:"limit"`
		Cursor string `json:"cursor"`
	}
	if err := decodeArgs(args, &in); err != nil {
		return "", nil, err
	}
	limit, err := pageLimit(in.Limit)
	if err != nil {
		return "", nil, err
	}
	if in.State != "" && !ValidTaskState(in.State) {
		return "", nil, domain.ErrInvalid.WithMessage(i18n.T("Neznámý stav úkolu."))
	}
	if err := atMost("query", in.Query, maxQueryRunes); err != nil {
		return "", nil, err
	}
	page, err := a.cfg.Tasks.List(ctx, id, domain.TaskQuery{Text: in.Query, Space: in.Space, State: in.State, Limit: limit, Cursor: in.Cursor})
	if err != nil {
		return "", nil, err
	}
	items := make([]domain.Task, len(page.Items))
	var b strings.Builder
	fmt.Fprintf(&b, i18n.T("Nalezeno úkolů: %d."), len(page.Items))
	for i, t := range page.Items {
		t.Proposal, t.Result = nil, nil // details come from task_get
		t.Instruction = preview(t.Instruction, listPreviewRunes)
		items[i] = t
		fmt.Fprintf(&b, i18n.T("\n- ID %s, %s, %s, stav %s: %s%s"), t.ID, a.local(t.CreatedAt), t.Space, t.State, t.Instruction, demoNote(t.Demo))
		if t.State == domain.StateManualDeploy {
			b.WriteString(" " + t.StateNote)
		}
	}
	if page.NextCursor != "" {
		b.WriteString(i18n.T("\nDalší stránka: cursor ") + page.NextCursor)
	}
	return b.String(), domain.TaskPage{Items: items, NextCursor: page.NextCursor}, nil
}

// ValidTaskState is shared with the REST query validation.
func ValidTaskState(s string) bool { return slices.Contains(taskStates, domain.TaskState(s)) }

// HomeReading adds the local time to the stored UTC reading.
type HomeReading struct {
	domain.HomeState
	MeasuredAtUTC   string `json:"measured_at_utc"`
	MeasuredAtLocal string `json:"measured_at_local"`
}

type homeAlias struct {
	Alias string `json:"alias"`
	Label string `json:"label"`
	Demo  bool   `json:"demo"`
}

func (a *api) homeRead(ctx context.Context, id *domain.Identity, args json.RawMessage) (string, any, error) {
	var in struct {
		Alias string `json:"alias"`
	}
	if err := decodeArgs(args, &in); err != nil {
		return "", nil, err
	}
	if in.Alias == "" {
		states, err := a.cfg.Home.Aliases(ctx, id)
		if err != nil {
			return "", nil, err
		}
		list := make([]homeAlias, len(states))
		var b strings.Builder
		b.WriteString(i18n.T("Dostupné veličiny (pro hodnotu zavolejte home_read s aliasem):"))
		for i, s := range states {
			list[i] = homeAlias{s.Alias, s.Label, s.Demo || a.cfg.Demo}
			fmt.Fprintf(&b, "\n- %s: %s", s.Alias, s.Label)
		}
		return b.String(), map[string]any{"items": list}, nil
	}
	s, err := a.cfg.Home.Read(ctx, id, in.Alias)
	if err != nil {
		return "", nil, err
	}
	s.Demo = s.Demo || a.cfg.Demo
	s.MeasuredAt = s.MeasuredAt.UTC()
	out := HomeReading{HomeState: s, MeasuredAtUTC: s.MeasuredAt.Format(time.RFC3339), MeasuredAtLocal: s.MeasuredAt.In(a.cfg.Location).Format(time.RFC3339)}
	text := fmt.Sprintf("%s: %s", s.Label, strings.TrimSpace(s.Value+" "+s.Unit))
	text += fmt.Sprintf(i18n.T(". Změřeno %s (UTC %s)."), a.local(s.MeasuredAt), out.MeasuredAtUTC)
	if s.Stale {
		text += i18n.T(" POZOR: stará hodnota, není aktuální.")
	}
	return text + demoNote(s.Demo), out, nil
}

func (a *api) local(t time.Time) string {
	return t.In(a.cfg.Location).Format(i18n.T("2. 1. 2006 15:04 MST"))
}

func pageLimit(l *int) (int, error) {
	if l == nil {
		return domain.DefaultSearchLimit, nil
	}
	if *l < 1 || *l > domain.MaxSearchLimit {
		return 0, domain.ErrInvalid.WithMessage(fmt.Sprintf(i18n.T("limit musí být 1 až %d."), domain.MaxSearchLimit))
	}
	return *l, nil
}

func atMost(name, value string, max int) error {
	if utf8.RuneCountInString(value) > max {
		return domain.ErrTooLarge.WithMessage(fmt.Sprintf(i18n.T("Parametr %s může mít nejvýše %d znaků."), name, max))
	}
	return nil
}

func preview(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max]) + i18n.T("… (zkráceno)")
}

func recipients(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return i18n.T("Uvidí: ") + strings.Join(names, ", ") + "."
}

func demoNote(demo bool) string {
	if demo {
		return i18n.T(" [DEMO: simulovaná data]")
	}
	return ""
}
