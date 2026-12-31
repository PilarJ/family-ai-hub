package studio

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"familyhub/internal/domain"
)

type noReporter struct{ phases []string }

func (r *noReporter) Phase(_ context.Context, p string) { r.phases = append(r.phases, p) }
func (r *noReporter) Start(context.Context) error       { return nil }

// fakeClaude stands in for the real CLI. It records how it was called and then
// does what the instruction asks. The real CLI is never started by tests.
const fakeClaude = `#!/bin/sh
if [ "$1" = "--version" ]; then echo "fake 1.0"; exit 0; fi
input=$(cat)
printf '%s\n' "$@" > "@REC@/args"
env > "@REC@/env"
printf '%s' "$input" > "@REC@/stdin"
ls -A > "@REC@/ls"
case "$input" in
  *DO-EDIT*) echo "new line" >> main.txt; echo "extra" > added.txt ;;
  *DO-DOTENV*) echo "A=1" > .env ;;
  *DO-AGENTCFG*) mkdir -p .claude; echo '{}' > .claude/settings.json ;;
  *DO-BINARY*) printf '\000\001\002' > blob.bin ;;
  *DO-NESTED*) mkdir -p sub/.git; echo x > sub/.git/config ;;
  *DO-LINK*) ln -s /etc/hosts link ;;
  *DO-HUGE*) head -c 400000 /dev/zero | tr '\000' a > huge.txt ;;
  *DO-KEY*) printf -- '-----BEGIN RSA PRIVATE'' KEY-----\n' > notes.txt ;;
  *DO-SLEEP*) sleep 30 & wait ;;
  *DO-ERROR*) echo '{"is_error":true,"result":"boom"}'; exit 1 ;;
  *DO-LIMIT*) echo '{"is_error":true,"subtype":"error_max_turns"}'; exit 1 ;;
  *DO-GARBAGE*) echo 'not json'; exit 0 ;;
esac
printf '{"type":"result","result":"Hotovo v %s, token %s","total_cost_usd":0.12}' "$(pwd -P)" "$CLAUDE_CODE_OAUTH_TOKEN"
`

const claudeToken = "sk-test-oauth-0123456789"

type env struct {
	cfg       *Config
	repo, rec string
}

func write(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func gitCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	// No maintenance in the background: it would change .git during a test.
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid",
		"-c", "maintenance.auto=false", "-c", "gc.auto=0"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
}

func setup(t *testing.T, testScript string) env {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo, rec := filepath.Join(dir, "repo"), filepath.Join(dir, "rec")
	os.MkdirAll(rec, 0o700)
	write(t, filepath.Join(repo, "main.txt"), "first line\n", 0o644)
	write(t, filepath.Join(repo, "test.sh"), testScript, 0o644)
	write(t, filepath.Join(repo, ".env"), "PASSWORD=tracked-secret\n", 0o644)
	write(t, filepath.Join(repo, ".env.example"), "PASSWORD=\n", 0o644)
	write(t, filepath.Join(repo, ".claude/settings.json"), `{"hooks":{}}`, 0o644)
	write(t, filepath.Join(repo, ".gitignore"), "added.txt\n", 0o644)
	gitCmd(t, repo, "init", "-q", "-b", "main")
	gitCmd(t, repo, "add", "-A", "-f")
	gitCmd(t, repo, "commit", "-qm", "init")

	claude := filepath.Join(dir, "claude")
	write(t, claude, strings.ReplaceAll(fakeClaude, "@REC@", rec), 0o755)
	write(t, filepath.Join(dir, "claude.token"), claudeToken+"\n", 0o600)
	write(t, filepath.Join(dir, "node.token"), "node-token-abcdefgh", 0o600)

	sandbox := SandboxNone
	if runtime.GOOS == "darwin" {
		sandbox = SandboxAuto
	}
	raw, _ := json.Marshal(map[string]any{
		"hub_url": "http://127.0.0.1:1", "sandbox": sandbox, "work_dir": filepath.Join(dir, "work"),
		"nodes":    []any{map[string]any{"token_file": "node.token", "engine": "cloud", "handlers": []string{domain.TaskCodePropose}}},
		"claude":   map[string]any{"path": claude, "oauth_token_file": "claude.token", "timeout": "20s"},
		"projects": map[string]any{"demo": map[string]any{"repo": repo, "ref": "main", "test_command": []string{"/bin/sh", "test.sh"}, "test_timeout": "20s"}},
	})
	write(t, filepath.Join(dir, "config.json"), string(raw), 0o600)
	cfg, err := LoadConfig(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	return env{cfg, repo, rec}
}

func (e env) run(t *testing.T, instruction string) (domain.WorkResult, *noReporter) {
	t.Helper()
	s, err := New(context.Background(), e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	r := &noReporter{}
	res := s.Handler([]string{domain.TaskCodePropose})(context.Background(), &domain.Assignment{
		TaskID: "t", LeaseID: "l", Operation: domain.OpPropose, Type: domain.TaskCodePropose,
		Project: "demo", Instruction: instruction,
	}, r)
	left, _ := os.ReadDir(filepath.Join(e.cfg.WorkDir, runsDirName))
	if len(left) != 1 || left[0].Name() != markerName {
		t.Errorf("temporary directory left behind: %v", left)
	}
	return res, r
}

func (e env) recorded(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(e.rec, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// fingerprint covers every file of the original repository, .git included.
func fingerprint(t *testing.T, dir string) string {
	t.Helper()
	h := sha256.New()
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		fmt.Fprintln(h, p, info.Mode(), info.Size(), info.ModTime().UnixNano())
		if d.Type().IsRegular() {
			b, err := os.ReadFile(p)
			h.Write(b)
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func TestProposeChange(t *testing.T) {
	t.Setenv("HUB_NODE_TOKEN", "parent-environment-secret")
	t.Setenv("ANTHROPIC_API_KEY", "parent-environment-secret")
	e := setup(t, `grep -q "new line" main.txt && echo checked "$(pwd -P)"; echo generated > artifact.txt; env`)
	before := fingerprint(t, e.repo)
	res, rep := e.run(t, "DO-EDIT please")

	if res.Outcome != domain.OutcomeCompleted {
		t.Fatalf("%+v", res)
	}
	if res.Tests.ExitCode != 0 || !strings.Contains(res.Tests.Output, "checked .") {
		t.Errorf("tests: %+v", res.Tests)
	}
	for _, want := range []string{"+new line", "+++ b/added.txt"} {
		if !strings.Contains(res.Diff, want) {
			t.Errorf("diff misses %q:\n%s", want, res.Diff)
		}
	}
	if strings.Contains(res.Diff, "artifact.txt") || strings.Contains(res.Diff, ".env") || strings.Contains(res.Diff, ".claude") {
		t.Errorf("diff:\n%s", res.Diff)
	}
	if want := []string{domain.PhaseCLIStarted, domain.PhaseCLIFinished, "validating"}; !slices.Equal(rep.phases, want) {
		t.Errorf("phases = %v, want %v", rep.phases, want)
	}
	if fingerprint(t, e.repo) != before {
		t.Error("original repository changed")
	}

	all, _ := json.Marshal(res)
	for _, leak := range []string{claudeToken, "node-token", "tracked-secret", "parent-environment-secret", e.repo, e.cfg.WorkDir, "/private/var", "/var/folders"} {
		if strings.Contains(string(all), leak) {
			t.Errorf("result leaks %q: %s", leak, all)
		}
	}

	args := e.recorded(t, "args")
	for _, want := range []string{"-p\n", "--tools\nRead,Edit,Write,Glob,Grep\n", "--disallowedTools\nmcp__*\n", "--strict-mcp-config",
		"--permission-mode\ndontAsk\n", "--setting-sources\nproject,local\n", "--max-turns\n30\n", "--max-budget-usd\n2.00\n", "--no-session-persistence"} {
		if !strings.Contains(args, want) {
			t.Errorf("args miss %q:\n%s", want, args)
		}
	}
	for _, never := range []string{"Bash", "WebFetch", "DO-EDIT", "dangerously"} {
		if strings.Contains(args, never) {
			t.Errorf("args contain %q", never)
		}
	}
	cliEnv := e.recorded(t, "env")
	if strings.Contains(cliEnv, "parent-environment-secret") || strings.Contains(cliEnv, "HOME="+os.Getenv("HOME")+"\n") {
		t.Errorf("environment not clean:\n%s", cliEnv)
	}
	if in := e.recorded(t, "stdin"); !strings.Contains(in, "untrusted") || !strings.Contains(in, "<REQUEST-") || !strings.Contains(in, "DO-EDIT please") {
		t.Errorf("stdin:\n%s", in)
	}
	// The copy has no git directory, no tracked secrets and no agent settings.
	ls := strings.Fields(e.recorded(t, "ls"))
	for _, never := range []string{".git", ".env", ".claude"} {
		if slices.Contains(ls, never) {
			t.Errorf("copy contains %s: %v", never, ls)
		}
	}
	if !slices.Contains(ls, ".env.example") {
		t.Errorf("copy: %v", ls)
	}
}

func TestFailingTestsStillCompleteWithReport(t *testing.T) {
	e := setup(t, "echo broken; exit 3")
	res, _ := e.run(t, "nothing")
	if res.Outcome != domain.OutcomeCompleted || res.Tests.ExitCode != 3 || res.Diff != "" || !strings.Contains(res.Summary, "neprošly") {
		t.Fatalf("%+v %+v", res, res.Tests)
	}
}

func TestRefusals(t *testing.T) {
	e := setup(t, "true")
	before := fingerprint(t, e.repo)
	for instruction, code := range map[string]string{
		"DO-DOTENV": "diff_refused", "DO-AGENTCFG": "diff_refused", "DO-BINARY": "diff_refused",
		"DO-NESTED": "diff_refused", "DO-LINK": "diff_refused", "DO-HUGE": "diff_too_large", "DO-KEY": "diff_refused",
		"DO-ERROR": "claude_failed", "DO-GARBAGE": "claude_failed", "DO-LIMIT": "claude_limit",
	} {
		res, _ := e.run(t, instruction)
		if res.Outcome != domain.OutcomeFailed || res.ErrorCode != code || res.Diff != "" {
			t.Errorf("%s: %+v", instruction, res)
		}
	}
	if fingerprint(t, e.repo) != before {
		t.Error("original repository changed")
	}
}

func TestTimeoutsKillTheProcessGroup(t *testing.T) {
	e := setup(t, "echo started; sleep 30 & wait")
	p := e.cfg.Projects["demo"]
	p.TestTimeout = Duration(500 * time.Millisecond)
	e.cfg.Projects["demo"] = p
	start := time.Now()
	res, _ := e.run(t, "nothing")
	if res.Outcome != domain.OutcomeCompleted || res.Tests.ExitCode != 124 || !strings.Contains(res.Tests.Output, "started") {
		t.Fatalf("%+v %+v", res, res.Tests)
	}
	e.cfg.Claude.Timeout = Duration(500 * time.Millisecond)
	res, _ = e.run(t, "DO-SLEEP")
	if res.ErrorCode != "claude_timeout" {
		t.Fatalf("%+v", res)
	}
	if time.Since(start) > 10*time.Second {
		t.Error("children outlived the timeout")
	}
}

func TestOnlyAssignedProjectAndType(t *testing.T) {
	e := setup(t, "true")
	s, err := New(context.Background(), e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler([]string{domain.TaskCodePropose})
	for _, a := range []domain.Assignment{
		{Operation: domain.OpPropose, Type: domain.TaskCodePropose, Project: e.repo},
		{Operation: domain.OpPropose, Type: domain.TaskCodePropose, Project: "other"},
		{Operation: domain.OpApply, Type: domain.TaskCodePropose, Project: "demo"},
		{Operation: domain.OpPropose, Type: domain.TaskTextSummarize},
	} {
		if res := h(context.Background(), &a, &noReporter{}); res.Outcome != domain.OutcomeFailed {
			t.Errorf("%+v accepted", a)
		}
	}
	if _, err := os.Stat(filepath.Join(e.rec, "args")); err == nil {
		t.Error("CLI was started")
	}
}

func TestEscapingSymlinkInRepositoryIsRefused(t *testing.T) {
	e := setup(t, "true")
	if err := os.Symlink("../../../../etc/passwd", filepath.Join(e.repo, "evil")); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, e.repo, "add", "evil")
	gitCmd(t, e.repo, "commit", "-qm", "link")
	res, _ := e.run(t, "nothing")
	if res.ErrorCode != "unsafe_symlink" {
		t.Fatalf("%+v", res)
	}
}

func TestSandboxBlocksNetworkAndOutsideAccess(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("sandbox-exec is macOS only")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	outside, err := os.CreateTemp("/private/tmp", "familyhub-studio-test-")
	if err != nil {
		t.Fatal(err)
	}
	outside.WriteString("outside-secret")
	outside.Close()
	defer os.Remove(outside.Name())
	escape := filepath.Join(os.TempDir(), fmt.Sprintf("familyhub-escape-%d", os.Getpid()))
	defer os.Remove(escape)

	script := fmt.Sprintf(`
echo inside > ok.txt && cat ok.txt
echo t > "$TMPDIR/x" && echo tmp-ok
/usr/bin/nc -z -w 2 127.0.0.1 %d && echo NETWORK-OPEN
echo x > %q && echo WRITE-OPEN
cat %q && echo READ-OPEN
ls %q >/dev/null && echo HOME-OPEN
cat %q && echo TOKEN-OPEN
kill -0 %d && echo SIGNAL-OPEN
sleep 5 & kill $! && echo own-signal-ok
exit 0`, port, escape, outside.Name(), home, "TOKENFILE", os.Getpid())

	e := setup(t, "true")
	token := e.cfg.Nodes[0].TokenFile
	write(t, filepath.Join(e.repo, "test.sh"), strings.Replace(script, `"TOKENFILE"`, fmt.Sprintf("%q", token), 1), 0o644)
	gitCmd(t, e.repo, "commit", "-qam", "probe")
	res, _ := e.run(t, "nothing")
	if res.Outcome != domain.OutcomeCompleted {
		t.Fatalf("%+v", res)
	}
	out := res.Tests.Output
	if !strings.Contains(out, "inside") || !strings.Contains(out, "tmp-ok") || !strings.Contains(out, "own-signal-ok") {
		t.Errorf("sandbox blocks the run itself:\n%s", out)
	}
	for _, mark := range []string{"NETWORK-OPEN", "WRITE-OPEN", "READ-OPEN", "HOME-OPEN", "TOKEN-OPEN", "SIGNAL-OPEN", "outside-secret", "node-token"} {
		if strings.Contains(out, mark) {
			t.Errorf("%s:\n%s", mark, out)
		}
	}
	if _, err := os.Stat(escape); err == nil {
		t.Error("file written outside the copy")
	}
}

// A realistic test command must still work inside the sandbox.
func TestSandboxRunsGoTest(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("sandbox-exec is macOS only")
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go not found")
	}
	root, err := exec.Command(goBin, "env", "GOROOT").Output()
	if err != nil {
		t.Skip("GOROOT unknown")
	}
	goroot := strings.TrimSpace(string(root))
	e := setup(t, "true")
	write(t, filepath.Join(e.repo, "go.mod"), "module probe\n\ngo 1.24\n", 0o644)
	write(t, filepath.Join(e.repo, "p_test.go"), "package probe\n\nimport \"testing\"\n\nfunc TestOK(t *testing.T) {}\n", 0o644)
	gitCmd(t, e.repo, "add", "go.mod", "p_test.go")
	gitCmd(t, e.repo, "commit", "-qm", "go")
	p := e.cfg.Projects["demo"]
	p.TestCommand = []string{filepath.Join(goroot, "bin", "go"), "test", "./..."}
	p.TestTimeout = Duration(3 * time.Minute)
	p.Env = map[string]string{"GOFLAGS": "-mod=mod", "GOTOOLCHAIN": "local"}
	p.ReadPaths = []string{goroot}
	e.cfg.Projects["demo"] = p
	res, _ := e.run(t, "nothing")
	if res.Outcome != domain.OutcomeCompleted || res.Tests.ExitCode != 0 {
		t.Fatalf("%+v %+v", res, res.Tests)
	}
	// The Hub learns what ran, not where it is installed on this Mac.
	if res.Tests.Command != "go test ./..." {
		t.Fatalf("command: %q", res.Tests.Command)
	}
}
