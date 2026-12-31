package main

// "hubd apps" is how the helper on the host works with local apps. On every pass
// it gets a plan made from the accepted request and from what Docker really
// runs; the shell only runs fixed docker commands with the answers. npm-run and
// pypi-run run inside an app's container.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"familyhub/internal/apps"
	"familyhub/internal/egress"
	"familyhub/internal/i18n"
	"familyhub/internal/settings"
)

func init() {
	commands["apps"] = command{i18n.T("místní aplikace (pro pomocníka na počítači)"), func(_ context.Context, args []string) error {
		return runApps(os.Stdout, args)
	}}
}

type appsFlags struct {
	arch                                                                             string
	host, shared, out, env, id, hubImage, egress, inspect, lock, errorFile, observed string
	dataLimitMB                                                                      int64
}

func runApps(w io.Writer, args []string) error {
	if len(args) == 0 {
		return errors.New("apps: part|plan|render|done|ready|failed|report|over|image-pick|npm-run|pypi-run")
	}
	action, args := args[0], args[1:]
	if action == "npm-run" || action == "pypi-run" {
		return execPackage(action, args)
	}
	if action == "part" {
		return appsPart(w, args)
	}
	var f appsFlags
	fl := flag.NewFlagSet("apps "+action, flag.ContinueOnError)
	fl.StringVar(&f.host, "host", "/host", "settings/host")
	fl.StringVar(&f.shared, "shared", "/shared", "settings/shared")
	fl.StringVar(&f.out, "out", "/apps", "the helper's own directory")
	fl.StringVar(&f.env, "env", "", "environment name")
	fl.StringVar(&f.id, "id", "", "app")
	fl.StringVar(&f.hubImage, "hub-image", "", "image of the Hub")
	fl.StringVar(&f.egress, "egress", "egress:8080", "egress proxy on the app's network")
	fl.StringVar(&f.inspect, "inspect", "", "output of docker image inspect")
	fl.StringVar(&f.observed, "observed", "-", "docker inspect of what runs")
	fl.StringVar(&f.arch, "arch", "", "architecture of this computer's Docker")
	fl.StringVar(&f.lock, "lock", "", "lock file of the installed packages")
	fl.StringVar(&f.errorFile, "error-file", "", "output of the failed step")
	fl.Int64Var(&f.dataLimitMB, "data-limit-mb", 1024, "disk space of one app, 0 = no limit")
	if err := fl.Parse(args); err != nil {
		return err
	}
	switch action {
	case "plan":
		return planApps(w, f)
	case "report":
		return reportApps(f)
	case "over":
		return judgeSize(w, f)
	case "image-pick":
		raw, err := input("-")
		if err != nil {
			return err
		}
		digest, verdict := apps.PickImage(raw, f.arch, max(f.dataLimitMB, 0)*1024)
		if verdict == apps.SizeOK {
			_, err = fmt.Fprintln(w, verdict, digest)
		} else {
			_, err = fmt.Fprintln(w, verdict)
		}
		return err
	case "render":
		return renderApp(w, f)
	case "done", "ready", "failed":
		return finishApp(action, f)
	}
	return fmt.Errorf(i18n.T("apps: neznámá akce %q"), action)
}

// installed is what the helper keeps of one app. The api cannot reach it.
type installed struct {
	Ready    bool `json:"ready"` // installed completely
	Revision int  `json:"revision"`
	apps.Prepared
}

const (
	acceptedFile = "accepted.json" // the last request that could be read
	rulesFile    = "rules/rules.json"
)

func readJSON(path string, v any) error {
	raw, err := apps.ReadPlain(path, 1<<20)
	if err == nil {
		err = json.Unmarshal(raw, v)
	}
	return err
}

func writePrivate(path string, v []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return settings.WriteFile(path, v, 0o600)
}

func writePrivateJSON(path string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writePrivate(path, raw)
}

// appDir is the helper's directory of one app.
func (f appsFlags) appDir() (string, error) {
	r := apps.Request{Apps: []apps.Wanted{{ID: f.id, Revision: 1, State: apps.StateRemoved, Definition: apps.Definition{
		Slug: "x", Name: "x", Kind: apps.KindImage, Reference: "x", Memory: "256M", CPUs: "1"}}}}
	if err := r.Check(); err != nil {
		return "", errors.New(i18n.T("neplatná identita aplikace"))
	}
	return filepath.Join(f.out, f.id), nil
}

func accepted(out string) (apps.Request, error) {
	var r apps.Request
	err := readJSON(filepath.Join(out, acceptedFile), &r)
	if errors.Is(err, fs.ErrNotExist) {
		return apps.Request{}, nil
	}
	if err == nil {
		err = r.Check()
	}
	return r, err
}

// partOn reads the owner's switch of the part "mcp", as the api does.
func partOn(shared string) bool { return settings.MCPOn(filepath.Join(shared, "parts.json")) }

// appsPart is ./hub's way to the record of parts, given on standard input: it
// prints whether the part "mcp", or with "panel" the panel gate, is on, or the
// record with it switched.
func appsPart(w io.Writer, args []string) error {
	raw, err := input("-")
	if err != nil {
		return err
	}
	read, with := settings.MCPOnData, settings.WithMCP
	if len(args) > 0 && args[0] == "panel" {
		read, with, args = settings.PanelOnData, settings.WithPanel, args[1:]
	}
	switch {
	case len(args) == 0:
		state := "off"
		if read(raw) {
			state = "on"
		}
		_, err = fmt.Fprintln(w, state)
	case len(args) == 1 && (args[0] == "on" || args[0] == "off"):
		_, err = w.Write(with(raw, args[0] == "on"))
	default:
		return errors.New("apps part [panel] [on|off]")
	}
	return err
}

// What could not be measured is remembered, so that the shell leaves it out.
const (
	unmeasuredApps    = "unmeasured.json" // id of the app and its spec
	unmeasuredVolumes = "unmeasured"      // names, read by the shell
)

func noteUnmeasured(in apps.PlanInput, out string) error {
	before := map[string]string{}
	// Unreadable is as if nothing was marked: then it is measured again.
	_ = readJSON(filepath.Join(out, unmeasuredApps), &before)
	marked := apps.Unmeasured(in, before)
	if err := writePrivateJSON(filepath.Join(out, unmeasuredApps), marked); err != nil {
		return err
	}
	var names strings.Builder
	for _, v := range apps.VolumesOf(in, marked) {
		names.WriteString(v + "\n")
	}
	return writePrivate(filepath.Join(out, unmeasuredVolumes), []byte(names.String()))
}

// judgeSize tells the shell how what it measured stands against the limit, by
// the planner's own rule. Nothing measured is unknown.
func judgeSize(w io.Writer, f appsFlags) error {
	raw, err := input(f.observed)
	if err != nil {
		return err
	}
	var sizes []struct{ KB *int64 }
	if err := json.Unmarshal(raw, &sizes); err != nil {
		return err
	}
	kbs := []int64{}
	for _, s := range sizes {
		if s.KB == nil {
			kbs = append(kbs, -1)
		} else {
			kbs = append(kbs, *s.KB)
		}
	}
	verdict := apps.JudgeSize(kbs, max(f.dataLimitMB, 0)*1024)
	if len(kbs) == 0 && f.dataLimitMB > 0 {
		verdict = apps.SizeUnknown
	}
	_, err = fmt.Fprintln(w, verdict)
	return err
}

// input reads a file or, for "-", standard input. The shell passes what it has
// just produced that way: a shared folder may still show its earlier content.
func input(path string) ([]byte, error) {
	var from io.Reader = os.Stdin
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		from = f
	}
	return io.ReadAll(io.LimitReader(from, 16<<20))
}

// observed reads the state of Docker. It is not kept: it holds the environment
// of the containers.
func observed(path string) (apps.Observed, error) {
	raw, err := input(path)
	if err != nil {
		return apps.Observed{}, err
	}
	return apps.ParseObserved(raw)
}

// load gathers what a pass decides by. The status file is not read at all.
func load(f appsFlags) (apps.PlanInput, error) {
	dir := apps.Dir(f.host)
	in := apps.PlanInput{Env: f.env, On: partOn(f.shared), May: true, LimitKB: max(f.dataLimitMB, 0) * 1024,
		Prepared: map[string]apps.Prepared{}, Failed: map[string]apps.Failure{}, HasSecrets: map[string]bool{}}
	req, err := dir.Request()
	if err != nil {
		fmt.Fprintln(os.Stderr, i18n.T("Požadavek na aplikace nelze přijmout, aplikace proto stojí:"), err)
		in.May = false
		if req, err = accepted(f.out); err != nil {
			return in, err
		}
	} else if err := writePrivateJSON(filepath.Join(f.out, acceptedFile), req); err != nil {
		return in, err
	}
	in.Wanted = req.Apps
	in.Missing = backupMissing(f.out)
	if in.Seen, err = observed(f.observed); err != nil {
		return in, err
	}
	for _, w := range req.Apps {
		own := filepath.Join(f.out, w.ID)
		var have installed
		if readJSON(filepath.Join(own, "app.json"), &have) == nil {
			if have.Ready {
				in.Prepared[w.ID] = have.Prepared
			}
		}
		var failure apps.Failure
		if readJSON(filepath.Join(own, "failed.json"), &failure) == nil {
			in.Failed[w.ID] = failure
		}
		_, err := dir.Secrets(w.ID)
		in.HasSecrets[w.ID] = err == nil || have.Revision == w.Revision
	}
	return in, nil
}

// missingFile is what the helper notes after a backup: "<id> <slug> <why>" of
// every app whose data are not in it.
const missingFile = "backup-missing"

func backupMissing(out string) map[string]string {
	raw, err := apps.ReadPlain(filepath.Join(out, missingFile), 64<<10)
	if err != nil {
		return nil
	}
	missing := map[string]string{}
	for line := range strings.Lines(string(raw)) {
		if part := strings.Fields(line); len(part) == 3 {
			missing[part[0]] = part[2]
		}
	}
	return missing
}

func writeRules(out string, rules []egress.App) error {
	if rules == nil {
		rules = []egress.App{}
	}
	return writePrivateJSON(filepath.Join(out, rulesFile), map[string]any{"apps": rules})
}

// planApps prints the steps of this pass, stopping first. The egress rules are
// written here, so a withdrawn permission ends at once.
func planApps(w io.Writer, f appsFlags) error {
	in, err := load(f)
	if err != nil {
		return err
	}
	if err := noteUnmeasured(in, f.out); err != nil {
		return err
	}
	decision := apps.Plan(in)
	rules := apps.Rules(decision.Rules)
	for i := range rules {
		rules[i].Deny = in.Seen.Subnets
	}
	if err := writeRules(f.out, rules); err != nil {
		return err
	}
	for id, failure := range decision.Failed {
		if err := writePrivateJSON(filepath.Join(f.out, id, "failed.json"), failure); err != nil {
			return err
		}
	}
	for _, action := range decision.Actions {
		fmt.Fprintln(w, action)
	}
	return nil
}

// reportApps writes what really is, and drops what belongs to no app.
func reportApps(f appsFlags) error {
	in, err := load(f)
	if err != nil {
		return err
	}
	dir := apps.Dir(f.host)
	list := apps.Report(in)
	for i := range list {
		list[i].At = time.Now().UTC()
		// The helper has its own copy of the secrets now.
		if list[i].State != apps.StateRemoved {
			if err := dir.RemoveSecrets(list[i].ID); err != nil {
				return err
			}
		}
	}
	entries, err := os.ReadDir(f.out)
	if err != nil {
		return err
	}
	for _, e := range entries {
		id := e.Name()
		f.id = id
		own, err := f.appDir()
		if err != nil || !e.IsDir() {
			continue
		}
		known := slices.ContainsFunc(in.Wanted, func(w apps.Wanted) bool { return w.ID == id && w.State != apps.StateRemoved })
		if !known {
			if err := os.RemoveAll(own); err != nil {
				return err
			}
		}
	}
	return dir.SaveStatuses(list)
}

// renderApp writes the Compose project of one accepted app and prints what the
// helper needs as "key=value" lines. Every value comes from checked data.
func renderApp(w io.Writer, f appsFlags) error {
	own, err := f.appDir()
	if err != nil {
		return err
	}
	req, err := accepted(f.out)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(req.Apps, func(a apps.Wanted) bool { return a.ID == f.id })
	if i < 0 {
		return errors.New(i18n.T("aplikace v požadavku není"))
	}
	wanted := req.Apps[i]
	d := wanted.Definition
	secrets, err := apps.Dir(f.host).Secrets(f.id)
	if err != nil {
		var have installed
		if readJSON(filepath.Join(own, "app.json"), &have) != nil || have.Revision != wanted.Revision {
			return fmt.Errorf(i18n.T("tajné údaje aplikace nejsou k dispozici: %w"), err)
		}
		secrets = have.Secrets
	}
	in := apps.RenderInput{Env: f.env, ID: f.id, Revision: wanted.Revision, Definition: d,
		HubImage: f.hubImage, Egress: f.egress, Secrets: secrets}
	pinned := d.Reference
	if d.Kind == apps.KindImage || d.Kind == apps.KindHTTP {
		var images []apps.ImageConfig
		raw, err := input(f.inspect)
		if err == nil {
			err = json.Unmarshal(raw, &images)
		}
		if err != nil || len(images) != 1 {
			return errors.New(i18n.T("popis obrazu nejde přečíst"))
		}
		in.Image = &images[0]
		if pinned, err = in.Image.Pinned(d.Reference); err != nil {
			return err
		}
	}
	compose, err := apps.Render(in)
	if err != nil {
		return err
	}
	if err := writePrivate(filepath.Join(own, "compose.json"), compose); err != nil {
		return err
	}
	have := installed{Revision: wanted.Revision, Prepared: apps.Prepared{Spec: apps.Spec(wanted), Definition: d,
		Secrets: secrets, Pinned: pinned}}
	if err := writePrivateJSON(filepath.Join(own, "app.json"), have); err != nil {
		return err
	}
	var file struct {
		Services map[string]struct{ User string }
	}
	if err := json.Unmarshal(compose, &file); err != nil {
		return err
	}
	step := "no"
	if _, ok := file.Services["install"]; ok {
		step = "yes"
		// The install step gets its registry, until "done".
		var rules struct {
			Apps []egress.App `json:"apps"`
		}
		if err := readJSON(filepath.Join(f.out, rulesFile), &rules); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		only := apps.Rules([]apps.Installed{{Definition: d, Secrets: secrets}})
		only = slices.DeleteFunc(only, func(a egress.App) bool { return a.Name != d.Slug+"-install" })
		if err := writeRules(f.out, append(rules.Apps, only...)); err != nil {
			return err
		}
	}
	fmt.Fprintf(w, "project=%s\nuser=%s\ninstall=%s\ndata=%s\ncode=%s\n", apps.Project(f.env, d.Slug),
		file.Services["app"].User, step, apps.VolumeName(f.env, d.Slug, f.id, "data"), apps.VolumeName(f.env, d.Slug, f.id, "code"))
	return nil
}

func hashHex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// finishApp records the end of the install step (done), of the whole install
// (ready) or a failure.
func finishApp(action string, f appsFlags) error {
	own, err := f.appDir()
	if err != nil {
		return err
	}
	var have installed
	err = readJSON(filepath.Join(own, "app.json"), &have)
	if err != nil && (action != "failed" || !errors.Is(err, fs.ErrNotExist)) {
		return err
	}
	switch action {
	case "done":
		var rules struct {
			Apps []egress.App `json:"apps"`
		}
		if err := readJSON(filepath.Join(f.out, rulesFile), &rules); err != nil {
			return err
		}
		rules.Apps = slices.DeleteFunc(rules.Apps, func(a egress.App) bool { return a.Name == have.Definition.Slug+"-install" })
		return writeRules(f.out, rules.Apps)
	case "ready":
		have.Ready, have.Secrets.InstallKey = true, ""
		if f.lock != "" {
			raw, err := input(f.lock)
			if err != nil {
				return err
			}
			have.LockHash = hashHex(raw)
		}
		return writePrivateJSON(filepath.Join(own, "app.json"), have)
	}
	req, err := accepted(f.out)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(req.Apps, func(a apps.Wanted) bool { return a.ID == f.id })
	if i < 0 {
		return nil
	}
	failure := apps.Failure{Spec: apps.Spec(req.Apps[i])}
	if f.errorFile != "" {
		raw, err := input(f.errorFile)
		if err != nil {
			return err
		}
		failure.Error = apps.Clean(string(raw))
	}
	return writePrivateJSON(filepath.Join(own, "failed.json"), failure)
}

// execPackage replaces the process with the program of an installed package:
// "npm-run ROOT NAME -- ARGS".
func execPackage(action string, args []string) error {
	if len(args) < 3 || args[2] != "--" {
		return errors.New(i18n.T("apps: chybí adresář, balíček a --"))
	}
	root, name, rest := args[0], args[1], args[3:]
	var argv []string
	if action == "npm-run" {
		script, err := apps.NPMEntry(root, name)
		if err != nil {
			return err
		}
		node, err := exec.LookPath("node")
		if err != nil {
			return err
		}
		argv = append([]string{node, script}, rest...)
	} else {
		script, err := apps.PyPIEntry(root, name)
		if err != nil {
			return err
		}
		argv = append([]string{script}, rest...)
	}
	return syscall.Exec(argv[0], argv, os.Environ())
}
