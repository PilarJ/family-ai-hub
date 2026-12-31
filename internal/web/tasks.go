package web

import (
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/invisible"
)

var stateLabels = map[domain.TaskState]string{
	domain.StateQueued:           i18n.T("čeká ve frontě"),
	domain.StateRunning:          i18n.T("zpracovává se"),
	domain.StateValidating:       i18n.T("kontroluje se"),
	domain.StateAwaitingApproval: i18n.T("čeká na schválení"),
	domain.StateApplying:         i18n.T("nasazuje se"),
	domain.StateVerified:         i18n.T("hotovo a ověřeno"),
	domain.StateManualDeploy:     i18n.T("návrh hotov, NENASAZENO, nasaďte ručně"),
	domain.StateRejected:         i18n.T("zamítnuto"),
	domain.StateFailed:           i18n.T("selhalo"),
	domain.StateCancelled:        i18n.T("zrušeno"),
	domain.StateExpired:          i18n.T("vypršelo"),
	domain.StateRollbackRequired: i18n.T("nutný ruční zásah"),
}

var stateOrder = []domain.TaskState{
	domain.StateQueued, domain.StateRunning, domain.StateValidating, domain.StateAwaitingApproval,
	domain.StateApplying, domain.StateRollbackRequired, domain.StateManualDeploy, domain.StateVerified, domain.StateRejected,
	domain.StateFailed, domain.StateCancelled, domain.StateExpired,
}

var typeLabels = map[string]string{
	domain.TaskHAPropose:     i18n.T("Návrh změny v domácnosti"),
	domain.TaskCodePropose:   i18n.T("Návrh změny v kódu"),
	domain.TaskTextSummarize: i18n.T("Shrnutí textu"),
}

func label[K comparable](m map[K]string, k K) string {
	if s, ok := m[k]; ok {
		return s
	}
	return fmt.Sprint(k)
}

func typeSpaces(id *domain.Identity, t domain.TaskType) []spaceOption {
	return spaces(id, func(a domain.Access) bool { return a.CanWrite() && slices.Contains(t.Spaces, a.Space.Kind) })
}

func taskTypes(id *domain.Identity, parts domain.Parts) []option {
	var out []option
	for _, name := range []string{domain.TaskHAPropose, domain.TaskCodePropose, domain.TaskTextSummarize} {
		if parts.TaskTypeOn(name) && id.CanUseTool(domain.ToolTaskCreate) && len(typeSpaces(id, domain.TaskTypes[name])) > 0 {
			out = append(out, option{name, typeLabels[name]})
		}
	}
	return out
}

func (u *UI) taskList(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	if !u.need(w, r, id, id.CanUseTool(domain.ToolTaskList)) {
		return
	}
	q := r.URL.Query()
	query := domain.TaskQuery{Text: q.Get("q"), Space: q.Get("space"), State: q.Get("state"), Cursor: q.Get("cursor"), Limit: domain.DefaultSearchLimit}
	page, err := u.cfg.Tasks.List(r.Context(), id, query)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	v := listView{
		Query: query.Text, Space: query.Space, State: query.State, Spaces: spaces(id, readable), Names: spaceNames(id),
		Tasks: page.Items, Types: taskTypes(id, u.parts(r.Context())),
		Next: nextPage("/tasks", url.Values{"q": {query.Text}, "space": {query.Space}, "state": {query.State}}, page.NextCursor),
	}
	for _, s := range stateOrder {
		v.States = append(v.States, option{string(s), stateLabels[s]})
	}
	u.render(w, r, id, http.StatusOK, "tasks", i18n.T("Úkoly"), "tasks", v)
}

type taskNewView struct {
	Type   option
	Spaces []spaceOption
	Key    string
	Need   bool // a project must be named
}

func (u *UI) taskNew(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	t, ok := domain.TaskTypes[r.URL.Query().Get("type")]
	if !ok || !u.parts(r.Context()).TaskTypeOn(t.Name) {
		u.fail(w, r, id, domain.ErrNotFound)
		return
	}
	targets := typeSpaces(id, t)
	if !u.need(w, r, id, id.CanUseTool(domain.ToolTaskCreate) && len(targets) > 0) {
		return
	}
	u.render(w, r, id, http.StatusOK, "task_new", typeLabels[t.Name], "tasks",
		taskNewView{Type: option{t.Name, typeLabels[t.Name]}, Spaces: targets, Key: "web-" + rand.Text(), Need: t.NeedsProject})
}

func (u *UI) taskCreate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	if !u.need(w, r, id, id.CanUseTool(domain.ToolTaskCreate)) {
		return
	}
	in := domain.TaskInput{
		Type: r.PostFormValue("type"), Space: r.PostFormValue("space"), Instruction: formText(r, "instruction"),
		Project: strings.TrimSpace(r.PostFormValue("project")), IdempotencyKey: r.PostFormValue("key"),
	}
	if in.Instruction == "" || in.IdempotencyKey == "" {
		u.fail(w, r, id, domain.ErrInvalid.WithMessage(i18n.T("Vyplňte zadání úkolu.")))
		return
	}
	t, _, err := u.cfg.Tasks.Create(r.Context(), id, in)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, taskPath(t)+"?msg=created")
}

func taskPath(t domain.Task) string { return "/tasks/" + url.PathEscape(t.ID) }

type diffLine struct{ Class, Text string }

// diffLines classifies a unified diff. Invisible and direction-changing
// characters are spelled out so the approver sees what will really be written.
func diffLines(diff string) []diffLine {
	if diff == "" {
		return nil
	}
	lines := strings.Split(strings.TrimSuffix(diff, "\n"), "\n")
	out := make([]diffLine, len(lines))
	header := 0
	for i, l := range lines {
		if strings.HasPrefix(l, "--- ") && i+1 < len(lines) && strings.HasPrefix(lines[i+1], "+++ ") &&
			(i+2 >= len(lines) || strings.HasPrefix(lines[i+2], "@@")) {
			header = 2
		}
		class := "ctx"
		switch {
		case header > 0:
			class, header = "file", header-1
		case strings.HasPrefix(l, "@@"):
			class = "hunk"
		case strings.HasPrefix(l, "+"):
			class = "add"
		case strings.HasPrefix(l, "-"):
			class = "del"
		}
		out[i] = diffLine{class, invisible.Show(l)}
	}
	return out
}

func seconds(ms int64) string {
	return i18n.Decimal(fmt.Sprintf("%.1f s", float64(ms)/1000))
}

type row struct{ Name, Value string }

type event struct {
	At       time.Time
	To, Note string
}

type taskView struct {
	T                                 domain.Task
	Path, Type, State, Where          string
	Events                            []event
	Diff                              []diffLine
	Times                             []row
	Output                            string
	CanCancel, CanResolve, CanPublish bool
}

func (u *UI) task(w http.ResponseWriter, r *http.Request, id *domain.Identity) (domain.Task, domain.Access, bool) {
	if !u.need(w, r, id, id.CanUseTool(domain.ToolTaskGet)) {
		return domain.Task{}, domain.Access{}, false
	}
	t, err := u.cfg.Tasks.Get(r.Context(), id, r.PathValue("id"))
	if err != nil {
		u.fail(w, r, id, err)
		return t, domain.Access{}, false
	}
	access, _ := id.RoleIn(t.SpaceID)
	return t, access, true
}

// familyWrite returns the caller's parent grant in the family space.
func familyWrite(id *domain.Identity) (domain.Access, bool) {
	for _, a := range id.Access {
		if a.Space.Kind == domain.SpaceFamily && a.Role == domain.RoleParent {
			return a, true
		}
	}
	return domain.Access{}, false
}

func canPublish(id *domain.Identity, t domain.Task) bool {
	_, ok := familyWrite(id)
	return ok && t.RequesterID == id.Principal.ID && t.Result != nil && t.Space != "family" && id.CanUseTool(domain.ToolMemorySave)
}

func (u *UI) taskDetail(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	t, access, ok := u.task(w, r, id)
	if !ok {
		return
	}
	events, err := u.cfg.Tasks.Events(r.Context(), id, t.ID)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	v := taskView{
		T: t, Path: taskPath(t), Type: label(typeLabels, t.Type), State: label(stateLabels, t.State), Where: spaceNames(id)[t.Space],
		CanCancel:  domain.CanTransition(t.State, domain.StateCancelled) && access.CanWrite(),
		CanResolve: t.State == domain.StateRollbackRequired && access.CanWrite(),
		CanPublish: canPublish(id, t),
	}
	for _, e := range events {
		v.Events = append(v.Events, event{e.At, label(stateLabels, e.To), e.Note})
	}
	diff := ""
	if t.Proposal != nil {
		diff = t.Proposal.Diff
	}
	if res := t.Result; res != nil {
		if diff == "" {
			diff = res.Diff
		}
		v.Output = string(res.Output)
		if tm := res.Timing; tm != nil {
			v.Times = []row{{i18n.T("Čekání ve frontě"), seconds(tm.QueuedMS)}, {i18n.T("Zpracování"), seconds(tm.RunMS)}}
			if tm.ApprovalMS > 0 {
				v.Times = append(v.Times, row{i18n.T("Čekání na schválení"), seconds(tm.ApprovalMS)})
			}
			if tm.ApplyMS > 0 {
				v.Times = append(v.Times, row{i18n.T("Nasazení"), seconds(tm.ApplyMS)})
			}
		}
	}
	v.Diff = diffLines(diff)
	u.render(w, r, id, http.StatusOK, "task", i18n.T("Úkol"), "tasks", v)
}

func (u *UI) taskCancel(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	t, access, ok := u.task(w, r, id)
	if !ok || !u.need(w, r, id, access.CanWrite()) {
		return
	}
	if _, err := u.cfg.Tasks.Cancel(r.Context(), id, t.ID); err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, taskPath(t)+"?msg=cancelled")
}

func (u *UI) taskResolve(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	t, access, ok := u.task(w, r, id)
	if !ok || !u.need(w, r, id, access.CanWrite()) {
		return
	}
	note := formText(r, "note")
	if note == "" || r.PostFormValue("checked") != "1" {
		u.fail(w, r, id, domain.ErrInvalid.WithMessage(i18n.T("Popište, co jste udělali, a potvrďte, že jste cíl zkontrolovali.")))
		return
	}
	if _, err := u.cfg.Tasks.ResolveRollback(r.Context(), id, t.ID, note); err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, taskPath(t)+"?msg=resolved")
}

type publishView struct {
	Path, Text, Summary string
}

// summaryText is what the owner starts from and has to rewrite.
func summaryText(t domain.Task) string {
	return strings.TrimSpace(strings.ReplaceAll(t.Result.Summary, "\r\n", "\n"))
}

func (u *UI) publishTask(w http.ResponseWriter, r *http.Request, id *domain.Identity) (domain.Task, bool) {
	t, _, ok := u.task(w, r, id)
	return t, ok && u.need(w, r, id, canPublish(id, t))
}

func (u *UI) publishPage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	t, ok := u.publishTask(w, r, id)
	if !ok {
		return
	}
	u.render(w, r, id, http.StatusOK, "publish", i18n.T("Zveřejnit rodinné shrnutí"), "tasks",
		publishView{Path: taskPath(t), Text: summaryText(t), Summary: summaryText(t)})
}

func (u *UI) publish(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	t, ok := u.publishTask(w, r, id)
	if !ok {
		return
	}
	text := formText(r, "text")
	if err := checkText(text); err != nil {
		u.fail(w, r, id, err)
		return
	}
	if text == summaryText(t) {
		u.fail(w, r, id, domain.ErrInvalid.WithMessage(i18n.T("Technickou zprávu nejdřív přepište vlastními slovy pro rodinu.")))
		return
	}
	family, _ := familyWrite(id)
	slug := family.Space.Slug
	voice := r.PostFormValue("voice") == "1"
	who, err := u.cfg.Memories.Recipients(r.Context(), id, slug, voice)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	parts := append([]string{"publish", t.ID, strconv.FormatBool(voice), text}, who...)
	if !u.sealed(r, id, parts...) {
		fields := []field{{"text", text}, {"confirm", u.seal(id, parts...)}}
		if voice {
			fields = append(fields, field{"voice", "1"})
		}
		u.confirmStep(w, r, id, "tasks", confirmView{Action: taskPath(t) + "/publish", Back: taskPath(t) + "/publish",
			Where: spaceLabel(family), Text: text, Voice: voice, Recipients: who, Fields: fields, Button: i18n.T("Zveřejnit")})
		return
	}
	if _, err := u.cfg.Memories.Save(r.Context(), id, domain.MemoryInput{Space: slug, Text: text, Source: "task:" + t.ID, VoiceAllowed: voice}); err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, taskPath(t)+"?msg=published")
}

type approveView struct {
	T          domain.Task
	P          domain.Proposal
	Action     string
	Path, Type string
	Diff       []diffLine
	Short      string
	Blocked    string // why no decision is possible
	Demo       bool
}

// approval resolves the one-time path. Looking never decides anything.
func (u *UI) approval(w http.ResponseWriter, r *http.Request, id *domain.Identity) (approveView, bool) {
	t, p, err := u.cfg.Tasks.ProposalByApprovalToken(r.Context(), id, r.PathValue("token"))
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			err = domain.ErrNotFound.WithMessage(i18n.T("Odkaz na schválení neplatí, nebo k němu nemáte přístup. Aktuální odkaz najdete v detailu úkolu."))
		}
		u.fail(w, r, id, err)
		return approveView{}, false
	}
	v := approveView{
		T: t, P: p, Action: "/approve/" + url.PathEscape(r.PathValue("token")), Path: taskPath(t), Type: label(typeLabels, t.Type),
		Diff: diffLines(p.Diff), Short: p.Fingerprint[:min(12, len(p.Fingerprint))], Demo: u.cfg.Demo || t.Demo,
	}
	switch {
	case p.Status == "expired" || !p.ExpiresAt.After(time.Now()):
		v.Blocked = i18n.T("Platnost návrhu vypršela. Zadejte úkol znovu.")
	case p.Status == "superseded":
		v.Blocked = i18n.T("Tento návrh nahradil novější. Otevřete aktuální z detailu úkolu.")
	case p.Status != "open":
		v.Blocked = i18n.T("O tomto návrhu už bylo rozhodnuto.")
	case t.State != domain.StateAwaitingApproval:
		v.Blocked = i18n.T("Úkol teď na schválení nečeká.")
	}
	return v, true
}

func (u *UI) approvePage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	v, ok := u.approval(w, r, id)
	if !ok {
		return
	}
	status := http.StatusOK
	if v.Blocked != "" {
		status = http.StatusConflict
	}
	u.render(w, r, id, status, "approve", i18n.T("Schválení změny"), "tasks", v)
}

func (u *UI) approve(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	v, ok := u.approval(w, r, id)
	if !ok {
		return
	}
	decision, fingerprint := r.PostFormValue("decision"), r.PostFormValue("fingerprint")
	switch {
	case v.Blocked != "":
		u.fail(w, r, id, domain.ErrStateConflict.WithMessage(v.Blocked))
	case fingerprint != v.P.Fingerprint:
		u.fail(w, r, id, domain.ErrStateConflict.WithMessage(i18n.T("Návrh se mezitím změnil. Otevřete ho znovu a projděte nové změny.")))
	case r.PostFormValue("reviewed") != "1":
		u.fail(w, r, id, domain.ErrInvalid.WithMessage(i18n.T("Nejdřív zaškrtněte, že jste návrh prošli.")))
	case decision != "approve" && decision != "reject":
		u.fail(w, r, id, domain.ErrInvalid)
	default:
		t, err := u.cfg.Tasks.Decide(r.Context(), id, v.P.ID, fingerprint, decision == "approve")
		if err != nil {
			u.fail(w, r, id, err)
			return
		}
		msg := "approved"
		if decision == "reject" {
			msg = "rejected"
		}
		redirect(w, r, taskPath(t)+"?msg="+msg)
	}
}
