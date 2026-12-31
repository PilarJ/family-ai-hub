package studio

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"familyhub/internal/i18n"
)

// workspace is a throwaway copy of one project. The work tree has no .git: the
// git directory lies next to it, out of reach of the model and of the tests, so
// nothing they write can influence the git commands run here.
type workspace struct {
	root    string // temporary directory holding everything
	lock    *os.File
	tree    string // the copy
	gitDir  string
	base    string // tree object of the copy before the model ran
	commit  string
	scratch string // HOME and TMPDIR of child processes
}

// fail is a problem that is safe to report to the Hub: a code and a Czech text
// without paths or content.
type fail struct{ code, message string }

func (f *fail) Error() string { return f.code }

func gitEnv() []string {
	return []string{"PATH=" + os.Getenv("PATH"), "HOME=/nonexistent", "LC_ALL=C",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0"}
}

func git(ctx context.Context, args ...string) ([]byte, error) {
	var out bytes.Buffer
	code, err := run(ctx, "/", gitEnv(), "", &out, io.Discard, append([]string{"git"}, args...)...)
	if err == nil && code != 0 {
		err = errors.New("git " + strconv.Itoa(code))
	}
	return out.Bytes(), err
}

// resolveRef returns the commit of the configured ref without touching the repository.
func resolveRef(ctx context.Context, repo, ref string) (string, error) {
	out, err := git(ctx, "-C", repo, "rev-parse", "--verify", "--quiet", "--end-of-options", ref+"^{commit}")
	return strings.TrimSpace(string(out)), err
}

func (w *workspace) git(ctx context.Context, args ...string) ([]byte, error) {
	return git(ctx, append([]string{"--git-dir=" + w.gitDir, "--work-tree=" + w.tree,
		"-c", "core.autocrlf=false", "-c", "core.quotePath=false"}, args...)...)
}

func (w *workspace) remove() {
	removeRun(w.root)
	if w.lock != nil {
		w.lock.Close()
	}
}

func newWorkspace(ctx context.Context, workDir string, p Project) (*workspace, error) {
	broken := &fail{"workspace_failed", i18n.T("Nepodařilo se připravit izolovanou kopii projektu.")}
	runs, id, err := runsDir(workDir)
	if err != nil {
		return nil, broken
	}
	root, err := os.MkdirTemp(runs, runPrefix)
	if err != nil {
		return nil, broken
	}
	w := &workspace{root: root}
	ok := false
	defer func() {
		if !ok {
			w.remove()
		}
	}()
	record := filepath.Join(root, recordName)
	if err := os.WriteFile(record, []byte(id+"\n"), 0o600); err != nil {
		return nil, broken
	}
	if w.lock, err = lockRecord(record); err != nil {
		return nil, broken
	}
	// Sandbox profiles match real paths (/var is a link to /private/var on macOS).
	if w.root, err = filepath.EvalSymlinks(root); err != nil {
		return nil, broken
	}
	w.tree = filepath.Join(w.root, "copy")
	w.gitDir = filepath.Join(w.root, "meta.git")
	w.scratch = filepath.Join(w.root, "scratch")
	for _, d := range []string{w.tree, filepath.Join(w.scratch, "home"), filepath.Join(w.scratch, "tmp")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, broken
		}
	}
	if w.commit, err = resolveRef(ctx, p.Repo, p.Ref); err != nil {
		return nil, broken
	}
	src := filepath.Join(w.root, "src.git")
	if _, err := git(ctx, "clone", "--quiet", "--bare", "--no-hardlinks", "--local", "--", p.Repo, src); err != nil {
		return nil, broken
	}
	for _, args := range [][]string{{"read-tree", w.commit}, {"checkout-index", "--all", "--force"}} {
		if _, err := git(ctx, append([]string{"--git-dir=" + src, "--work-tree=" + w.tree}, args...)...); err != nil {
			return nil, broken
		}
	}
	// History and the remote pointing at the original are not needed.
	if err := os.RemoveAll(src); err != nil {
		return nil, broken
	}
	if err := w.scrub(); err != nil {
		return nil, err
	}
	if _, err := git(ctx, "init", "--quiet", "--bare", w.gitDir); err != nil {
		return nil, broken
	}
	if _, err := w.git(ctx, "add", "--all", "--force"); err != nil {
		return nil, broken
	}
	out, err := w.git(ctx, "write-tree")
	if err != nil {
		return nil, broken
	}
	w.base = strings.TrimSpace(string(out))
	ok = true
	return w, nil
}

// scrub removes tracked secrets and agent configuration from the copy, and
// refuses links that lead out of it.
func (w *workspace) scrub() error {
	return filepath.WalkDir(w.tree, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == w.tree {
			return nil
		}
		rel, err := filepath.Rel(w.tree, p)
		if err != nil {
			return err
		}
		if sensitive(filepath.ToSlash(rel)) {
			if err := os.RemoveAll(p); err != nil {
				return err
			}
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			if resolved, err := filepath.EvalSymlinks(p); err == nil {
				target = resolved
			} else if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(p), target)
			}
			if !within(w.tree, target) {
				return &fail{"unsafe_symlink", i18n.T("Projekt obsahuje symbolický odkaz mimo sebe, běh byl odmítnut.")}
			}
		}
		return nil
	})
}

func within(dir, p string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && filepath.IsLocal(rel)
}

// sensitive matches paths that must neither reach the model nor appear in a diff.
func sensitive(rel string) bool {
	parts := strings.Split(strings.ToLower(rel), "/")
	for _, part := range parts {
		switch part {
		case ".claude", ".mcp.json", ".ssh", ".aws", ".netrc", ".npmrc", ".pypirc",
			"secrets.yaml", "secrets.yml", "credentials", "credentials.json",
			"id_rsa", "id_dsa", "id_ecdsa", "id_ed25519":
			return true
		}
	}
	name := parts[len(parts)-1]
	if name == ".env" || strings.HasPrefix(name, ".env.") {
		return !slices.Contains([]string{".env.example", ".env.sample", ".env.dist"}, name)
	}
	return slices.Contains([]string{".env", ".pem", ".key", ".p12", ".pfx", ".jks", ".keystore"}, filepath.Ext(name))
}

var privateKeyRe = regexp.MustCompile(`(?m)^\+.*-----BEGIN [A-Z ]*PRIVATE KEY-----`)

// diff returns the changes made to the copy. It must run before the tests, so
// that whatever they generate is not part of the result.
func (w *workspace) diff(ctx context.Context, limit int) (string, []string, error) {
	broken := &fail{"diff_failed", i18n.T("Nepodařilo se vytvořit diff.")}
	err := filepath.WalkDir(w.tree, func(p string, d fs.DirEntry, err error) error {
		if err == nil && strings.EqualFold(d.Name(), ".git") {
			return &fail{"diff_refused", i18n.T("Běh vytvořil vnořený adresář .git, výsledek byl odmítnut.")}
		}
		return err
	})
	if err != nil {
		return "", nil, err
	}
	if _, err := w.git(ctx, "add", "--all", "--force"); err != nil {
		return "", nil, broken
	}
	opts := []string{"diff", "--cached", "--no-renames", "--no-ext-diff", "--no-textconv", "--no-color"}
	with := func(extra ...string) []string { return append(append(slices.Clone(opts), extra...), w.base) }

	raw, err := w.git(ctx, with("--raw", "-z")...)
	if err != nil {
		return "", nil, broken
	}
	// Records: ":oldmode newmode oldsha newsha status" NUL path NUL.
	var files []string
	fields := strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		meta, path := strings.Fields(fields[i]), fields[i+1]
		if len(meta) < 5 {
			return "", nil, broken
		}
		if sensitive(path) {
			return "", nil, &fail{"diff_refused", i18n.T("Změna zasahuje do souboru s tajnými údaji nebo nastavením agenta, výsledek byl odmítnut.")}
		}
		if meta[1] == "120000" || meta[1] == "160000" {
			return "", nil, &fail{"diff_refused", i18n.T("Změna přidává odkaz nebo vnořený repozitář, výsledek byl odmítnut.")}
		}
		files = append(files, path)
	}
	numstat, err := w.git(ctx, with("--numstat", "-z")...)
	if err != nil {
		return "", nil, broken
	}
	for _, row := range strings.Split(string(numstat), "\x00") {
		if strings.HasPrefix(row, "-\t-\t") {
			return "", nil, &fail{"diff_refused", i18n.T("Změna obsahuje binární soubor, výsledek byl odmítnut.")}
		}
	}
	patch, err := w.git(ctx, with()...)
	if err != nil {
		return "", nil, broken
	}
	if len(patch) > limit {
		return "", nil, &fail{"diff_too_large", i18n.T("Diff překračuje povolenou velikost.")}
	}
	if privateKeyRe.Match(patch) {
		return "", nil, &fail{"diff_refused", i18n.T("Diff obsahuje soukromý klíč, výsledek byl odmítnut.")}
	}
	return strings.ToValidUTF8(string(patch), "?"), files, nil
}
