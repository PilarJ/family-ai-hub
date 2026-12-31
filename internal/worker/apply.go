package worker

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
)

// Verifier confirms that the target accepts the configuration on disk.
type Verifier interface {
	Check(ctx context.Context) error // is the configuration valid
	// Unavailable lists what does not work right now; SetBaseline makes Confirm
	// accept exactly these as broken before the change was loaded.
	Unavailable(ctx context.Context) ([]string, error)
	SetBaseline(broken []string)
	// ReloadDomains makes the target load these parts again.
	ReloadDomains(ctx context.Context, domains []string) error
	// Confirm proves that the target runs with the After side of changes. An
	// error wrapping errUnknown says nothing about the target; any other one is
	// a confirmed problem (a *mismatch names the parts still to be loaded).
	Confirm(ctx context.Context, changes []domain.FileChange) error
}

// Markers inside the backup of one proposal. Their order in time is what makes
// reconciliation safe.
const (
	manifestName     = "manifest.json" // written last: the backup is complete
	writingName      = "writing"       // the target may have been modified
	verifyFailedName = "verify-failed" // verification failed, never deploy again
	// what did not work before the change was first loaded, for a successor
	baselineName = "unavailable.json"
)

const commitTimeout = 5 * time.Minute

// How often a question about an unknown state is asked, and how far apart.
const (
	probeAttempts = 5
	probePause    = 3 * time.Second
)

// errUnknown: the state of the target could not be determined. It is never a
// reason to load or to restore anything.
var errUnknown = errors.New(i18n.T("stav Home Assistantu nelze zjistit"))

// mismatch is a confirmed problem of the running target. domains are those that
// do not run the expected configuration; none means loading cannot help.
type mismatch struct {
	domains []string
	err     error
}

func (m *mismatch) Error() string { return m.err.Error() }
func (m *mismatch) Unwrap() error { return m.err }

var safeID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// Applier deploys approved proposals into TargetDir.
type Applier struct {
	target, backups string
	policy          Policy
	verifier        Verifier
	// pause separates repeated questions about an unknown state.
	pause time.Duration
	// hook is called between steps; tests use it to fail or crash there.
	hook func(point string) error
}

// NewApplier requires an existing target and a backup directory outside of it.
func NewApplier(target, backups string, policy Policy, v Verifier) (*Applier, error) {
	if target == "" || backups == "" || v == nil {
		return nil, errors.New(i18n.T("applier: chybí cílová složka, složka záloh nebo ověření"))
	}
	if st, err := os.Stat(target); err != nil || !st.IsDir() {
		return nil, fmt.Errorf(i18n.T("applier: cílová složka %s neexistuje"), target)
	}
	if err := os.MkdirAll(backups, 0o700); err != nil {
		return nil, fmt.Errorf(i18n.T("applier: složka záloh: %w"), err)
	}
	t, err1 := filepath.EvalSymlinks(target)
	b, err2 := filepath.EvalSymlinks(backups)
	if err := errors.Join(err1, err2); err != nil {
		return nil, fmt.Errorf("applier: %w", err)
	}
	if t, b = filepath.Clean(t)+"/", filepath.Clean(b)+"/"; strings.HasPrefix(b, t) || strings.HasPrefix(t, b) {
		return nil, errors.New(i18n.T("applier: zálohy musí být mimo cílovou složku"))
	}
	return &Applier{target: target, backups: backups, policy: policy, verifier: v, pause: probePause}, nil
}

type manifest struct {
	ProposalID  string        `json:"proposal_id"`
	TaskID      string        `json:"task_id"`
	Fingerprint string        `json:"fingerprint"`
	Files       []backupEntry `json:"files"`
}

type backupEntry struct {
	Path   string      `json:"path"`
	Exists bool        `json:"exists"`
	SHA256 string      `json:"sha256,omitempty"`
	Mode   fs.FileMode `json:"mode,omitempty"`
	UID    int         `json:"uid"`
	GID    int         `json:"gid"`
}

type fileState struct {
	content  *string
	mode     fs.FileMode
	uid, gid int // -1 = leave as created
}

// Handle is a Handler for OpApply.
func (ap *Applier) Handle(ctx context.Context, a *domain.Assignment, r Reporter) domain.WorkResult {
	plan := a.Plan
	if a.Operation != domain.OpApply || a.Type != domain.TaskHAPropose || plan == nil || len(plan.Files) == 0 {
		return failed("unsupported", i18n.T("Tento pracovník umí jen nasazovat schválené návrhy pro Home Assistant."))
	}
	// interrupted: a write of this proposal began and there is no way back.
	interrupted := false
	// refuse is used before anything is known about the state.
	refuse := func(code, msg string) domain.WorkResult {
		if plan.Reconcile || interrupted {
			return rollbackRequired(msg + i18n.T(" Nasazení mohlo být přerušené, zkontrolujte konfiguraci ručně."))
		}
		return failed(code, msg)
	}
	if !safeID.MatchString(plan.ProposalID) {
		return refuse("invalid_plan", i18n.T("Neplatný identifikátor návrhu."))
	}
	if plan.Fingerprint != domain.Fingerprint(a.TaskID, plan.Files) || plan.BaseRevision != domain.BaseRevision(plan.Files) {
		return refuse("fingerprint_mismatch", i18n.T("Obsah návrhu neodpovídá schválenému otisku."))
	}

	unlock, err := lockDir(ap.backups)
	if err != nil {
		slog.Error("applier lock", "err", err)
		return domain.WorkResult{}
	}
	defer unlock()

	dir := filepath.Join(ap.backups, plan.ProposalID)
	backup, haveBackup := loadBackup(dir, plan)
	writing := exists(filepath.Join(dir, writingName))
	wrote := haveBackup && writing
	interrupted = writing && !haveBackup
	// Such a task is never written, loaded or called untouched again.
	lost := func() domain.WorkResult {
		return rollbackRequired(i18n.T("Zápis tohoto návrhu už začal, ale jeho záloha chybí nebo je poškozená. ") +
			i18n.T("Nic se nenačte ani nepřepíše, zkontrolujte konfiguraci ručně."))
	}

	// Decided again here, whatever the worker that proposed it believed.
	code, problem := "", ""
	if v := ap.policy.Validate(plan.Files); !v.OK {
		code, problem = "validation_failed", i18n.T("Návrh neprošel kontrolou: ")+problems(v)
	} else if auto := ap.policy.AutoCheck(plan.Files); !auto.OK {
		code, problem = "manual_deploy_required", i18n.T("Návrh se nenasazuje automaticky, nasaďte ho ručně: ")+auto.Detail
	}

	root, err := os.OpenRoot(ap.target)
	if err != nil {
		return refuse("target_unavailable", i18n.T("Cílovou složku nelze otevřít."))
	}
	defer root.Close()

	// From here on the work must end in a known state even if the lease, the
	// deadline or the process context ends.
	commit, cancel := context.WithTimeout(context.WithoutCancel(ctx), commitTimeout)
	defer cancel()

	state, err := readState(root, plan.Files)
	if err != nil {
		if wrote {
			return ap.rollback(commit, root, dir, plan, backup)
		}
		if interrupted {
			return lost()
		}
		if problem != "" {
			return refuse(code, problem)
		}
		return refuse("target_unreadable", i18n.T("Cílové soubory nelze bezpečně přečíst: ")+err.Error())
	}
	untouched := matches(state, plan.Files, beforeOf)
	baseline := ""
	if haveBackup || writing {
		baseline = filepath.Join(dir, baselineName)
	}
	undoing := exists(filepath.Join(dir, verifyFailedName))
	// Only a change that is completely on disk, and never failed, may still turn
	// out to be running.
	if interrupted && (problem != "" || undoing || !matches(state, plan.Files, afterOf)) {
		return lost()
	}
	// Nothing on disk differs from the original: writing now would be a new
	// start, which needs the approval to hold still.
	if untouched && !plan.MayStart && !undoing {
		return domain.WorkResult{Outcome: domain.OutcomeNotStarted, Summary: i18n.T("Schválení už neplatí, nic nebylo zapsáno.")}
	}
	if problem != "" && !wrote {
		if untouched {
			return failed(code, problem)
		}
		return refuse(code, problem)
	}
	// A change the policy no longer allows, or one that already failed
	// verification, is only ever undone.
	if wrote && (problem != "" || undoing) {
		return ap.rollback(commit, root, dir, plan, backup)
	}

	switch {
	case matches(state, plan.Files, afterOf):
		// Already on disk. Loading needs a write of our own and a way back.
		// Without both, it is only looked at what the target runs.
		var err error
		if wrote {
			// Only what the target is known not to run is loaded: another reload
			// could fail and take back a working change.
			err = ap.converge(commit, baseline, plan.Files, false)
		} else {
			err = ap.retry(commit, func() error { return ap.loaded(commit, baseline, plan.Files) })
		}
		if errors.Is(err, errUnknown) {
			return leave(a.TaskID, err)
		}
		if err == nil {
			return applied()
		}
		slog.Warn("verification failed", "task", a.TaskID, "err", err)
		switch {
		case wrote:
			return ap.rollback(commit, root, dir, plan, backup)
		case interrupted || (plan.Reconcile && !haveBackup):
			return lost()
		default:
			return domain.WorkResult{Outcome: domain.OutcomeBaseChanged, Summary: i18n.T("Soubory už mají navržený obsah, ") +
				i18n.T("ale Home Assistant ho nenačetl. Nic se nezapsalo ani nenačetlo, je potřeba nový návrh.")}
		}
	case matches(state, plan.Files, beforeOf):
		return ap.deploy(ctx, commit, root, dir, a, r, state)
	case wrote:
		// Partially written by this proposal (or edited since): go back.
		return ap.rollback(commit, root, dir, plan, backup)
	case plan.Reconcile && !haveBackup:
		return rollbackRequired(i18n.T("Stav neodpovídá návrhu ani výchozímu stavu a záloha chybí."))
	default:
		return domain.WorkResult{Outcome: domain.OutcomeBaseChanged, Summary: i18n.T("Konfigurace se mezitím změnila, nic nebylo zapsáno.")}
	}
}

func (ap *Applier) deploy(ctx, commit context.Context, root *os.Root, dir string, a *domain.Assignment, r Reporter, state []fileState) domain.WorkResult {
	plan := a.Plan
	// An already broken configuration would make both the change and the
	// rollback look broken, so nothing is touched.
	if err := ap.retry(commit, func() error { return ap.verifier.Check(commit) }); errors.Is(err, errUnknown) {
		return leave(a.TaskID, err)
	} else if err != nil {
		slog.Warn("pre-check failed", "task", a.TaskID, "err", err)
		return failed("config_invalid", i18n.T("Stávající konfigurace neprošla kontrolou, nic nebylo zapsáno."))
	}
	m, err := ap.makeBackup(dir, a.TaskID, plan, state)
	if err != nil {
		slog.Error("backup failed", "task", a.TaskID, "err", err)
		return failed("backup_failed", i18n.T("Zálohu se nepodařilo vytvořit a ověřit, nic nebylo zapsáno."))
	}
	// Making the backup took time; the decision has to hold now.
	if err := r.Start(ctx); err != nil {
		if errors.Is(err, domain.ErrApprovalInvalid) {
			return domain.WorkResult{Outcome: domain.OutcomeNotStarted, Summary: i18n.T("Schválení už neplatí, nic nebylo zapsáno.")}
		}
		// Without an answer nothing is known: the lease runs out and the Hub decides.
		slog.Warn("first write not confirmed", "task", a.TaskID, "err", err)
		return domain.WorkResult{}
	}
	// Last moment at which giving up leaves no trace.
	if ctx.Err() != nil {
		return domain.WorkResult{}
	}
	// Compared after the question to the Hub, which may take seconds: an edit
	// made meanwhile must not be overwritten.
	current, err := readState(root, plan.Files)
	if err != nil || !matches(current, plan.Files, beforeOf) {
		return domain.WorkResult{Outcome: domain.OutcomeBaseChanged, Summary: i18n.T("Konfigurace se mezitím změnila, nic nebylo zapsáno.")}
	}
	baseline := filepath.Join(dir, baselineName)
	if err := os.Remove(baseline); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return failed("backup_failed", i18n.T("Zálohu se nepodařilo dokončit, nic nebylo zapsáno."))
	}
	if err := writeAtomicFile(filepath.Join(dir, writingName), []byte("1"), 0o600); err != nil {
		return failed("backup_failed", i18n.T("Zálohu se nepodařilo dokončit, nic nebylo zapsáno."))
	}
	err = ap.step("before-write")
	for i := 0; err == nil && i < len(plan.Files); i++ {
		f := plan.Files[i]
		meta := current[i]
		meta.content = f.After
		if err = writeTarget(root, f.Path, meta); err == nil {
			err = ap.step("written:" + f.Path)
		}
	}
	if err == nil {
		var written []fileState
		if written, err = readState(root, plan.Files); err == nil && !matches(written, plan.Files, afterOf) {
			err = errors.New(i18n.T("zapsaný obsah neodpovídá návrhu"))
		}
	}
	if err == nil {
		err = ap.verify(commit, baseline, plan.Files, touchedDomains(plan.Files), false)
	}
	if errors.Is(err, errUnknown) {
		return leave(a.TaskID, err)
	}
	if err != nil {
		slog.Warn("deployment failed, restoring", "task", a.TaskID, "err", err)
		return ap.rollback(commit, root, dir, plan, m)
	}
	return applied()
}

// verify makes the target check and load domains and proves that it runs
// changes. With a store the state before the first load survives this process.
// When restoring, a missing reload service is left to Confirm to judge: what
// counts is what the target really runs.
func (ap *Applier) verify(ctx context.Context, store string, changes []domain.FileChange, domains []string, restoring bool) error {
	if err := ap.retry(ctx, func() error { return ap.verifier.Check(ctx) }); err != nil {
		return fmt.Errorf(i18n.T("kontrola: %w"), err)
	}
	var broken []string
	if err := ap.retry(ctx, func() (err error) { broken, err = ap.baseline(ctx, store); return }); err != nil {
		return err
	}
	for attempt := 1; ; attempt++ {
		reloadErr := ap.verifier.ReloadDomains(ctx, domains)
		if reloadErr != nil && !errors.Is(reloadErr, errUnknown) && !(restoring && errors.Is(reloadErr, errNoReloadService)) {
			return fmt.Errorf(i18n.T("načtení: %w"), reloadErr)
		}
		ap.verifier.SetBaseline(broken)
		// What runs decides: the answer to a reload that worked may get lost.
		err := ap.retry(ctx, func() error { return ap.verifier.Confirm(ctx, changes) })
		if err == nil {
			return nil
		}
		var m *mismatch
		if !errors.Is(reloadErr, errUnknown) || !errors.As(err, &m) || len(m.domains) == 0 {
			return fmt.Errorf(i18n.T("potvrzení: %w"), err)
		}
		// The load may never have arrived: what is confirmed not to be loaded is
		// loaded again. If that stays unknown, so does the outcome, unless Home
		// Assistant itself keeps refusing: that is a failure (%v drops errUnknown).
		if attempt == probeAttempts && errors.Is(reloadErr, errRefused) {
			return fmt.Errorf(i18n.T("načtení: %v"), reloadErr)
		}
		if attempt == probeAttempts || !ap.wait(ctx) {
			return fmt.Errorf(i18n.T("načtení: %w"), reloadErr)
		}
		domains = m.domains
	}
}

// converge finishes what a predecessor wrote: it loads only the domains that are
// confirmed not to run changes.
func (ap *Applier) converge(ctx context.Context, store string, changes []domain.FileChange, restoring bool) error {
	err := ap.retry(ctx, func() error { return ap.loaded(ctx, store, changes) })
	if err == nil || errors.Is(err, errUnknown) {
		return err
	}
	domains := touchedDomains(changes)
	if m := (*mismatch)(nil); errors.As(err, &m) {
		if len(m.domains) == 0 {
			return err
		}
		domains = m.domains
	}
	return ap.verify(ctx, store, changes, domains, restoring)
}

// retry asks again while the answer is that the state is unknown.
func (ap *Applier) retry(ctx context.Context, ask func() error) error {
	for attempt := 1; ; attempt++ {
		err := ask()
		if !errors.Is(err, errUnknown) || attempt == probeAttempts || !ap.wait(ctx) {
			return err
		}
	}
}

// wait pauses before asking again; false when there is no time left.
func (ap *Applier) wait(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(ap.pause):
		return true
	}
}

// loaded asks whether the target already runs changes, without loading anything.
func (ap *Applier) loaded(ctx context.Context, store string, changes []domain.FileChange) error {
	broken, err := ap.baseline(ctx, store)
	if err != nil {
		return err
	}
	ap.verifier.SetBaseline(broken)
	return ap.verifier.Confirm(ctx, changes)
}

// leave delivers no result: the lease runs out, the next claim looks again and
// after too many the Hub asks for a person.
func leave(taskID string, err error) domain.WorkResult {
	slog.Warn("state unknown, left for the next claim", "task", taskID, "err", err)
	return domain.WorkResult{}
}

// baseline returns what is stored, otherwise what is unavailable now, and then
// stores that.
func (ap *Applier) baseline(ctx context.Context, store string) ([]string, error) {
	var broken []string
	if store != "" {
		raw, err := os.ReadFile(store)
		if err == nil {
			err = json.Unmarshal(raw, &broken)
		}
		if err == nil {
			return broken, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %w", errUnknown, err)
		}
	}
	broken, err := ap.verifier.Unavailable(ctx)
	if err != nil || store == "" {
		return broken, err
	}
	raw, err := json.Marshal(broken)
	if err != nil {
		return nil, err
	}
	return broken, writeAtomicFile(store, raw, 0o600)
}

func (ap *Applier) step(point string) error {
	if ap.hook == nil {
		return nil
	}
	return ap.hook(point)
}

// makeBackup stores the current files, reads them back and only then writes the
// manifest. An existing complete backup of the same proposal is kept.
func (ap *Applier) makeBackup(dir, taskID string, plan *domain.ApplyPlan, state []fileState) (manifest, error) {
	if m, ok := loadBackup(dir, plan); ok {
		return m, nil
	}
	m := manifest{ProposalID: plan.ProposalID, TaskID: taskID, Fingerprint: plan.Fingerprint}
	if err := os.RemoveAll(dir); err != nil {
		return m, err
	}
	if err := os.MkdirAll(filepath.Join(dir, "files"), 0o700); err != nil {
		return m, err
	}
	for i, f := range plan.Files {
		s := state[i]
		e := backupEntry{Path: f.Path, Exists: s.content != nil, Mode: s.mode, UID: s.uid, GID: s.gid}
		if s.content != nil {
			e.SHA256 = hash(*s.content)
			dst := filepath.Join(dir, "files", filepath.FromSlash(f.Path))
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				return m, err
			}
			if err := writeAtomicFile(dst, []byte(*s.content), 0o600); err != nil {
				return m, err
			}
		}
		m.Files = append(m.Files, e)
	}
	if err := ap.step("backup-files"); err != nil {
		return m, err
	}
	// Proof that the backup can be restored.
	if _, err := backupContents(dir, m); err != nil {
		return m, err
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return m, err
	}
	if err := writeAtomicFile(filepath.Join(dir, manifestName), raw, 0o600); err != nil {
		return m, err
	}
	syncDir(ap.backups)
	if _, ok := loadBackup(dir, plan); !ok {
		return m, errors.New(i18n.T("zálohu nelze přečíst zpět"))
	}
	return m, ap.step("backup-done")
}

// loadBackup returns the backup of this proposal if it is complete, readable
// and holds exactly the base the plan was made against.
func loadBackup(dir string, plan *domain.ApplyPlan) (manifest, bool) {
	var m manifest
	raw, err := os.ReadFile(filepath.Join(dir, manifestName))
	if err != nil || json.Unmarshal(raw, &m) != nil {
		return m, false
	}
	if m.ProposalID != plan.ProposalID || m.Fingerprint != plan.Fingerprint || len(m.Files) != len(plan.Files) {
		return m, false
	}
	for i, f := range plan.Files {
		e := m.Files[i]
		if e.Path != f.Path || e.Exists != (f.Before != nil) || (e.Exists && e.SHA256 != hash(*f.Before)) {
			return m, false
		}
	}
	_, err = backupContents(dir, m)
	return m, err == nil
}

func backupContents(dir string, m manifest) ([]*string, error) {
	out := make([]*string, len(m.Files))
	for i, e := range m.Files {
		if !e.Exists {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, "files", filepath.FromSlash(e.Path)))
		if err != nil {
			return nil, err
		}
		s := string(raw)
		if hash(s) != e.SHA256 {
			return nil, fmt.Errorf(i18n.T("záloha %s je poškozená"), e.Path)
		}
		out[i] = &s
	}
	return out, nil
}

// rollback restores the backup, verifies the bytes and lets the target check,
// load and confirm the original again. It overwrites nothing it cannot read or
// does not recognise.
func (ap *Applier) rollback(ctx context.Context, root *os.Root, dir string, plan *domain.ApplyPlan, m manifest) domain.WorkResult {
	broken := func(err error) domain.WorkResult {
		slog.Error("rollback failed", "proposal", plan.ProposalID, "err", err)
		return rollbackRequired(i18n.T("Návrat do původního stavu se nepodařilo ověřit (") + truncate(err.Error(), 300) +
			i18n.T("). Záloha návrhu ") + plan.ProposalID + i18n.T(" je ve složce záloh."))
	}
	// A predecessor may have restored and loaded the original before it died.
	resumed := exists(filepath.Join(dir, verifyFailedName))
	if err := writeAtomicFile(filepath.Join(dir, verifyFailedName), []byte("1"), 0o600); err != nil {
		return broken(err)
	}
	contents, err := backupContents(dir, m)
	if err != nil {
		return broken(err)
	}
	original := make([]domain.FileChange, len(plan.Files))
	for i, f := range plan.Files {
		original[i] = domain.FileChange{Path: f.Path, Before: f.After, After: f.Before}
	}
	restored := domain.WorkResult{Outcome: domain.OutcomeRolledBack, Summary: i18n.T("Nasazení neprošlo ověřením, původní konfigurace byla obnovena a ověřena.")}
	if resumed {
		state, err := readState(root, plan.Files)
		if err == nil && matches(state, plan.Files, beforeOf) {
			err = ap.converge(ctx, filepath.Join(dir, baselineName), original, true)
			if err == nil {
				return restored
			}
			if errors.Is(err, errUnknown) {
				return leave(plan.ProposalID, err)
			}
		}
	}
	// Every file is looked at on its own before the first one is written, and
	// nothing that can wait comes between the two.
	var foreign []string
	for _, f := range plan.Files {
		s, err := readFile(root, f.Path, domain.MaxProposalBytes)
		switch {
		case err != nil:
			foreign = append(foreign, f.Path+i18n.T(" (nelze přečíst)"))
		case !same(s.content, f.Before) && !same(s.content, f.After):
			foreign = append(foreign, f.Path+i18n.T(" (jiný obsah)"))
			if s.content != nil {
				dst := filepath.Join(dir, "found", filepath.FromSlash(f.Path))
				if err := errors.Join(os.MkdirAll(filepath.Dir(dst), 0o700), writeAtomicFile(dst, []byte(*s.content), 0o600)); err != nil {
					return broken(err)
				}
			}
		}
	}
	if len(foreign) > 0 {
		slog.Error("rollback refused", "proposal", plan.ProposalID, "files", len(foreign))
		return rollbackRequired(i18n.T("Automatický návrat se neprovedl a nic nebylo přepsáno. Zkontrolujte ručně: ") +
			truncate(strings.Join(foreign, ", "), 800) + i18n.T(". Záloha návrhu ") + plan.ProposalID + i18n.T(" je ve složce záloh."))
	}
	var errs []error
	for i, e := range m.Files {
		if err := writeTarget(root, e.Path, fileState{content: contents[i], mode: e.Mode, uid: e.UID, gid: e.GID}); err != nil {
			errs = append(errs, err)
		}
		if err := ap.step("restored:" + e.Path); err != nil {
			errs = append(errs, err)
		}
	}
	state, err := readState(root, plan.Files)
	if err != nil {
		return broken(errors.Join(append(errs, err)...))
	}
	if !matches(state, plan.Files, beforeOf) {
		return broken(errors.Join(append(errs, errors.New(i18n.T("obnovený obsah neodpovídá záloze")))...))
	}
	if err := ap.verify(ctx, "", original, touchedDomains(original), true); errors.Is(err, errUnknown) {
		return leave(plan.ProposalID, err)
	} else if err != nil {
		return broken(err)
	}
	return restored
}

func beforeOf(f domain.FileChange) *string { return f.Before }
func afterOf(f domain.FileChange) *string  { return f.After }

func matches(state []fileState, files []domain.FileChange, want func(domain.FileChange) *string) bool {
	for i, f := range files {
		if !same(state[i].content, want(f)) {
			return false
		}
	}
	return true
}

func readState(root *os.Root, files []domain.FileChange) ([]fileState, error) {
	out := make([]fileState, len(files))
	for i, f := range files {
		s, err := readFile(root, f.Path, domain.MaxProposalBytes)
		if err != nil {
			return nil, err
		}
		out[i] = s
	}
	return out, nil
}

var errSymlink = errors.New(i18n.T("symbolický odkaz není povolen"))

// noSymlinks refuses a symlink anywhere on the path.
func noSymlinks(root *os.Root, name string) error {
	for i, part := 0, strings.Split(name, "/"); i < len(part); i++ {
		st, err := root.Lstat(strings.Join(part[:i+1], "/"))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if st.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%s: %w", name, errSymlink)
		}
	}
	return nil
}

// readFile reads a regular file inside root. A missing file has nil content.
func readFile(root *os.Root, name string, limit int64) (fileState, error) {
	s := fileState{mode: 0o644, uid: -1, gid: -1}
	if err := noSymlinks(root, name); err != nil {
		return s, err
	}
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return s, err
	}
	if !st.Mode().IsRegular() {
		return s, fmt.Errorf(i18n.T("%s není obyčejný soubor"), name)
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return s, err
	}
	if int64(len(raw)) > limit {
		return s, fmt.Errorf(i18n.T("%s je příliš velký"), name)
	}
	content := string(raw)
	s.content, s.mode = &content, st.Mode().Perm()
	if sys, ok := st.Sys().(*syscall.Stat_t); ok {
		s.uid, s.gid = int(sys.Uid), int(sys.Gid)
	}
	return s, nil
}

// writeTarget replaces (or removes) a file atomically inside root.
func writeTarget(root *os.Root, name string, s fileState) error {
	if err := noSymlinks(root, name); err != nil {
		return err
	}
	dir := path.Dir(name)
	if s.content == nil {
		if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		syncRootDir(root, dir)
		return nil
	}
	if err := root.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	tmp := path.Join(dir, ".hubtmp-"+hex.EncodeToString(b))
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp) // no-op after the rename
	_, err = f.WriteString(*s.content)
	if s.uid >= 0 {
		// Only root may give files away; keeping our owner is acceptable.
		if cerr := f.Chown(s.uid, s.gid); cerr != nil && !errors.Is(cerr, fs.ErrPermission) {
			err = errors.Join(err, cerr)
		}
	}
	err = errors.Join(err, f.Chmod(s.mode), f.Sync(), f.Close())
	if err != nil {
		return err
	}
	if err := root.Rename(tmp, name); err != nil {
		return err
	}
	syncRootDir(root, dir)
	return nil
}

func writeAtomicFile(name string, data []byte, mode fs.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(name), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err = errors.Join(err, f.Chmod(mode), f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), name); err != nil {
		return err
	}
	syncDir(filepath.Dir(name))
	return nil
}

// Directory syncs are best effort: not every filesystem supports them.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

func syncRootDir(root *os.Root, dir string) {
	if d, err := root.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

// lockDir serialises appliers sharing one backup directory.
func lockDir(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf(i18n.T("jiný applier právě pracuje: %w"), err)
	}
	return func() { f.Close() }, nil
}

// exists is false only for what is known to be missing.
func exists(name string) bool {
	_, err := os.Lstat(name)
	return !errors.Is(err, fs.ErrNotExist)
}

func hash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func applied() domain.WorkResult {
	return domain.WorkResult{Outcome: domain.OutcomeApplied, Summary: i18n.T("Změna je nasazená a ověřená.")}
}

func failed(code, msg string) domain.WorkResult {
	return domain.WorkResult{Outcome: domain.OutcomeFailed, ErrorCode: code, ErrorMessage: msg}
}

func rollbackRequired(msg string) domain.WorkResult {
	return domain.WorkResult{Outcome: domain.OutcomeRollbackRequired, ErrorCode: "rollback_required", ErrorMessage: msg}
}
