package apps

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

const digest = "sha256:0123456789012345678901234567890123456789012345678901234567890123"

func good() Definition {
	return Definition{Slug: "demo", Name: "Demo", Kind: KindImage, Reference: "ghcr.io/x/demo:1.2", Memory: "256M", CPUs: "0.5"}
}

func TestDefinitionCheck(t *testing.T) {
	if err := good().Check(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Definition){
		"slug":              func(d *Definition) { d.Slug = "Demo-x" },
		"kind":              func(d *Definition) { d.Kind = "shell" },
		"option as image":   func(d *Definition) { d.Reference = "--privileged" },
		"shell in image":    func(d *Definition) { d.Reference = "a;rm -rf /" },
		"space in image":    func(d *Definition) { d.Reference = "a b" },
		"npm range":         func(d *Definition) { d.Kind, d.Reference = KindNPM, "pkg@^1.0.0" },
		"npm latest":        func(d *Definition) { d.Kind, d.Reference = KindNPM, "pkg" },
		"npm url":           func(d *Definition) { d.Kind, d.Reference = KindNPM, "https://x/y.tgz" },
		"pypi range":        func(d *Definition) { d.Kind, d.Reference = KindPyPI, "pkg>=1.0" },
		"pypi option":       func(d *Definition) { d.Kind, d.Reference = KindPyPI, "-r==1.0" },
		"http without port": func(d *Definition) { d.Kind = KindHTTP },
		"path":              func(d *Definition) { d.Kind, d.Port, d.Path = KindHTTP, 80, "http://x" },
		"memory":            func(d *Definition) { d.Memory = "64G" },
		"cpus":              func(d *Definition) { d.CPUs = "8" },
		"hub variable":      func(d *Definition) { d.Secrets = []string{"HUB_SECRET_KEY"} },
		"proxy variable":    func(d *Definition) { d.Secrets = []string{"HTTPS_PROXY"} },
		"lower case":        func(d *Definition) { d.Secrets = []string{"a=b"} },
		"nul":               func(d *Definition) { d.Args = []string{"a\x00"} },
		"lan service name":  func(d *Definition) { d.LAN = []string{"postgres:5432"} },
		"lan docker host":   func(d *Definition) { d.LAN = []string{"host.docker.internal:5432"} },
		"lan gateway":       func(d *Definition) { d.LAN = []string{"Gateway.Docker.Internal.:80"} },
		"lan hub network":   func(d *Definition) { d.LAN = []string{"postgres.familyhub-demo_default:5432"} },
		"lan metadata":      func(d *Definition) { d.LAN = []string{"169.254.169.254:80"} },
		"lan loopback":      func(d *Definition) { d.LAN = []string{"127.0.0.1:80"} },
		"lan no port":       func(d *Definition) { d.LAN = []string{"nas.local"} },
		"command for npm":   func(d *Definition) { d.Kind, d.Reference, d.Command = KindNPM, "a@1.0.0", []string{"sh"} },
	} {
		d := good()
		change(&d)
		if d.Check() == nil {
			t.Errorf("%s accepted: %+v", name, d)
		}
	}
	for _, d := range []Definition{
		{Kind: KindNPM, Reference: "@scope/server-x@2.0.1"}, {Kind: KindPyPI, Reference: "mcp-server.x==1.4.0rc1"},
		{Kind: KindHTTP, Reference: "reg.example:5000/a/b@" + digest, Port: 8000, LAN: []string{"192.168.1.5:8123", "nas.local:80"}},
		{Kind: KindImage, Reference: digest},
	} {
		d.Slug, d.Name, d.Memory, d.CPUs = "x", "x", "1G", "1"
		if err := d.Check(); err != nil {
			t.Errorf("%s: %v", d.Reference, err)
		}
	}
}

func input(d Definition) RenderInput {
	return RenderInput{Env: "apptest", ID: testID, Revision: 1, Definition: d, HubImage: "familyhub:1", Egress: "egress:8080",
		Secrets: Secrets{BridgeKey: "bk", ProxyKey: "pk", InstallKey: "ik", Env: map[string]string{}},
		Image:   &ImageConfig{ID: digest, RepoDigests: []string{"ghcr.io/x/demo@" + digest}, Config: ImageRuntime{Entrypoint: []string{"/srv"}, Cmd: []string{"--stdio"}, User: "1000"}}}
}

type service struct {
	Image, User, Restart string
	Entrypoint, Command  []string
	ReadOnly             bool     `json:"read_only"`
	CapDrop              []string `json:"cap_drop"`
	SecurityOpt          []string `json:"security_opt"`
	Init                 bool
	PidsLimit            int    `json:"pids_limit"`
	MemLimit             string `json:"mem_limit"`
	MemswapLimit         string `json:"memswap_limit"`
	Tmpfs, Volumes       []string
	Environment          map[string]string
	Privileged           bool
	Ports, Devices       []string
	Labels               map[string]string
	NetworkMode          string `json:"network_mode"`
}

type project struct {
	Name     string
	Services map[string]service
	Networks map[string]struct {
		Name     string
		Internal bool
	}
	Volumes map[string]struct {
		Name     string
		External bool
	}
}

func render(t *testing.T, in RenderInput) (project, string) {
	t.Helper()
	raw, err := Render(in)
	if err != nil {
		t.Fatal(err)
	}
	var p project
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	return p, string(raw)
}

func TestRenderedContainerIsLockedDown(t *testing.T) {
	d := good()
	d.Args = []string{"--name=${HOME} $(id)"}
	d.Secrets = []string{"TOKEN"}
	in := input(d)
	in.Secrets.Env = map[string]string{"TOKEN": "a$b", "NOT_ASKED": "x"}
	p, raw := render(t, in)
	app := p.Services["app"]
	if p.Name != "familyhub-apptest-app-demo" || app.Image != digest || app.User != "65532:65532" ||
		!app.ReadOnly || !app.Init || app.Privileged || app.PidsLimit != 128 || app.MemLimit != "256M" || app.MemswapLimit != "256M" ||
		!slices.Equal(app.CapDrop, []string{"ALL"}) || !slices.Equal(app.SecurityOpt, []string{"no-new-privileges:true"}) ||
		len(app.Ports)+len(app.Devices) != 0 || len(app.Labels) != 4 || app.Labels[LabelApp] != testID || app.NetworkMode != "" || app.Restart != "unless-stopped" {
		t.Fatalf("%+v", app)
	}
	if len(app.Tmpfs) != 1 || !strings.Contains(app.Tmpfs[0], "noexec") || !strings.Contains(app.Tmpfs[0], "size=64m") {
		t.Fatal(app.Tmpfs)
	}
	for _, v := range app.Volumes {
		if strings.HasPrefix(v, "/") || strings.HasPrefix(v, ".") {
			t.Fatal("host mount", v)
		}
	}
	if !p.Networks["app"].Internal || len(p.Networks) != 1 || p.Networks["app"].Name != "familyhub-apptest-app-demo" {
		t.Fatalf("%+v", p.Networks)
	}
	// Compose interpolates "$": every one is doubled.
	if strings.Contains(strings.ReplaceAll(raw, "$$", ""), "$") {
		t.Fatal(raw)
	}
	want := []string{"/hub-bridge/hubd", "mcp-bridge", "--", "/srv", "--name=$${HOME} $$(id)"}
	if !slices.Equal(app.Entrypoint, want) || app.Environment["TOKEN"] != "a$$b" || app.Environment["HUB_BRIDGE_KEY"] != "bk" {
		t.Fatalf("%q %v", app.Entrypoint, app.Environment)
	}
	if _, ok := app.Environment["NOT_ASKED"]; ok {
		t.Fatal("unrequested variable")
	}
	// Without a permission there is no proxy and no password of it.
	if app.Environment["HTTPS_PROXY"] != "" || strings.Contains(raw, "pk@") {
		t.Fatal(app.Environment)
	}

	d.Internet, d.ImageUser, d.Args, d.Secrets = true, true, nil, nil
	p, _ = render(t, input(d))
	app = p.Services["app"]
	if app.User != "1000:1000" || app.Environment["HTTPS_PROXY"] != "http://demo:pk@egress:8080" ||
		!slices.Equal(app.Entrypoint, []string{"/hub-bridge/hubd", "mcp-bridge", "--", "/srv", "--stdio"}) {
		t.Fatalf("%+v", app)
	}
	for _, user := range []string{"", "root", "0", "0:5", "node"} {
		in := input(d)
		in.Image.Config.User = user
		if _, err := Render(in); err == nil {
			t.Error("user accepted", user)
		}
	}
}

func TestRenderPackagesAndHTTP(t *testing.T) {
	d := good()
	d.Kind, d.Reference, d.Args = KindNPM, "@a/server@1.2.3", []string{"-x"}
	p, _ := render(t, input(d))
	app, install := p.Services["app"], p.Services["install"]
	if app.Image != NodeImage || install.Image != NodeImage || !strings.Contains(NodeImage, "@sha256:") ||
		!slices.Contains(install.Entrypoint, "--ignore-scripts") || !slices.Contains(install.Entrypoint, "@a/server@1.2.3") ||
		!slices.Contains(app.Volumes, "code:/code:ro") || !slices.Contains(install.Volumes, "code:/code") ||
		install.Environment["HTTPS_PROXY"] != "http://demo-install:ik@egress:8080" || !install.ReadOnly || install.User != "65532:65532" ||
		!slices.Equal(app.Entrypoint, []string{"/hub-bridge/hubd", "mcp-bridge", "--", "/hub-bridge/hubd", "apps", "npm-run", "/code", "@a/server", "--", "-x"}) {
		t.Fatalf("%+v\n%+v", app, install)
	}
	d.Kind, d.Reference = KindPyPI, "srv==2.0"
	p, _ = render(t, input(d))
	if !slices.Contains(p.Services["install"].Entrypoint, "--only-binary=:all:") || p.Services["app"].Image != PythonImage ||
		!strings.Contains(PythonImage, "@sha256:") {
		t.Fatalf("%+v", p.Services)
	}
	d.Kind, d.Reference, d.Port, d.Args = KindHTTP, "ghcr.io/x/demo:1", 8000, nil
	p, _ = render(t, input(d))
	app = p.Services["app"]
	if app.Entrypoint != nil || app.Command != nil || app.Environment["HUB_BRIDGE_KEY"] != "" || slices.Contains(app.Volumes, "bridge:/hub-bridge:ro") {
		t.Fatalf("%+v", app)
	}
	if got := d.URL(); got != "http://app-demo:8000/mcp" {
		t.Fatal(got)
	}
}

func TestEgressRules(t *testing.T) {
	open, lan, closed, npm := good(), good(), good(), good()
	open.Slug, open.Internet = "open", true
	lan.Slug, lan.LAN = "lan", []string{"NAS.local.:80"}
	closed.Slug = "closed"
	npm.Slug, npm.Kind, npm.Reference = "npm", KindNPM, "a@1.0.0"
	rules := Rules([]Installed{{open, Secrets{ProxyKey: "1"}}, {lan, Secrets{ProxyKey: "2"}}, {closed, Secrets{ProxyKey: "3"}},
		{npm, Secrets{ProxyKey: "4", InstallKey: "5"}}})
	var names []string
	for _, r := range rules {
		names = append(names, r.Name)
		if r.KeySHA256 == "" || len(r.KeySHA256) != 64 {
			t.Fatal(r)
		}
	}
	if !slices.Equal(names, []string{"open", "lan", "npm-install"}) || !rules[0].Internet || rules[1].Internet ||
		rules[1].LAN[0] != "nas.local:80" || !slices.Equal(rules[2].Only, []string{"registry.npmjs.org:443"}) {
		t.Fatalf("%+v", rules)
	}
}

func TestExchangeFiles(t *testing.T) {
	dir := Dir(t.TempDir())
	d := good()
	req := Request{Apps: []Wanted{{ID: testID, Definition: d, Revision: 1, State: StateRunning}}}
	if err := dir.SaveRequest(req); err != nil {
		t.Fatal(err)
	}
	if got, err := dir.Request(); err != nil || len(got.Apps) != 1 {
		t.Fatal(got, err)
	}
	// A request the web cannot have written is refused as a whole.
	for name, change := range map[string]func(*Request){
		"id":    func(r *Request) { r.Apps[0].ID = "x y" },
		"twice": func(r *Request) { r.Apps = append(r.Apps, r.Apps[0]) },
		"state": func(r *Request) { r.Apps[0].State = "odd" },
	} {
		bad := Request{Apps: slices.Clone(req.Apps)}
		change(&bad)
		raw, _ := json.Marshal(bad)
		if err := os.WriteFile(filepath.Join(string(dir), RequestFile), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := dir.Request(); err == nil {
			t.Error("accepted", name)
		}
	}
	// One bad definition is that app's alone.
	option := Request{Apps: slices.Clone(req.Apps)}
	option.Apps[0].Definition.Reference = "--privileged"
	if option.Check() != nil || option.Invalid()[testID] == "" {
		t.Error("an option as image", option.Invalid())
	}
	if err := os.Remove(filepath.Join(string(dir), RequestFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := dir.Request(); err == nil {
		t.Fatal("a missing request is not an empty one")
	}
	if err := dir.SaveStatuses([]Status{{ID: testID, State: StateFailed, Error: "x\nfake line\x1b"}}); err != nil {
		t.Fatal(err)
	}
	s, err := dir.Statuses()
	if err != nil || s[testID].State != StateFailed || strings.ContainsAny(s[testID].Error, "\n\x1b") {
		t.Fatal(s, err)
	}
	// Secrets are handed over in a private file.
	if err := dir.SaveSecrets(testID, Secrets{BridgeKey: "k"}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(string(dir), "app-secrets", testID+".env-json"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal(info, err)
	}
	if got, err := dir.Secrets(testID); err != nil || got.BridgeKey != "k" {
		t.Fatal(got, err)
	}
	if _, err := dir.Secrets("../demo"); err == nil {
		t.Fatal("path accepted")
	}
}

// Everything an image or a package says about itself is hostile text.
func TestHostileImageMetadata(t *testing.T) {
	d := good()
	d.ImageUser = true
	base := func() RenderInput {
		in := input(d)
		return in
	}
	for name, change := range map[string]func(*ImageConfig){
		"user newline":    func(c *ImageConfig) { c.Config.User = "1000\n    privileged: true" },
		"user variable":   func(c *ImageConfig) { c.Config.User = "${UID}" },
		"user group name": func(c *ImageConfig) { c.Config.User = "1000:docker" },
		"root group":      func(c *ImageConfig) { c.Config.User = "1000:0" },
		"root spelled":    func(c *ImageConfig) { c.Config.User = "00" },
		"huge uid":        func(c *ImageConfig) { c.Config.User = "4294967296" },
		"signed uid":      func(c *ImageConfig) { c.Config.User = "+5" },
		"entry newline":   func(c *ImageConfig) { c.Config.Entrypoint = []string{"/srv\nrm"} },
		"cmd escape":      func(c *ImageConfig) { c.Config.Cmd = []string{"\x1b[2J"} },
		"cmd nul":         func(c *ImageConfig) { c.Config.Cmd = []string{"a\x00"} },
		"cmd bidi":        func(c *ImageConfig) { c.Config.Cmd = []string{"a\u202eb"} },
		"cmd separator":   func(c *ImageConfig) { c.Config.Cmd = []string{"a\u2028b"} },
		"too many":        func(c *ImageConfig) { c.Config.Cmd = make([]string, 300) },
		"digest": func(c *ImageConfig) {
			c.ID, c.RepoDigests = "sha256:${X}", []string{"ghcr.io/x/demo@sha256:$(id)", "ghcr.io/x/demo@" + digest + "\n"}
		},
	} {
		in := base()
		change(in.Image)
		if raw, err := Render(in); err == nil {
			t.Errorf("%s accepted: %s", name, raw)
		}
	}
	// Variables are not replaced by Compose, and nothing else is taken over.
	raw := `[{"Id":"` + digest + `","RepoDigests":["ghcr.io/x/demo@` + digest + `"],"Config":{"User":"0010:0020",
		"Entrypoint":["/srv","${HOME}"],"Cmd":["$(id)","a: b # c"],"Env":["EVIL=${HOME}"],"WorkingDir":"/$EVIL\n",
		"Labels":{"cz.familyhub.app":"other","x":"${HOME}"},"ExposedPorts":{"22/tcp":{}},"Volumes":{"/data":{}}}}]`
	var images []ImageConfig
	if err := json.Unmarshal([]byte(raw), &images); err != nil {
		t.Fatal(err)
	}
	in := base()
	in.Image = &images[0]
	p, out := render(t, in)
	app := p.Services["app"]
	if app.User != "10:20" || app.Labels[LabelApp] != testID || strings.Contains(out, "EVIL") || strings.Contains(out, "22/tcp") ||
		strings.Contains(strings.ReplaceAll(out, "$$", ""), "$") ||
		!slices.Equal(app.Entrypoint[3:], []string{"/srv", "$${HOME}", "$$(id)", "a: b # c"}) {
		t.Fatalf("%+v\n%s", app, out)
	}
	// Secrets come from a file: they are held to the same rule.
	d.Secrets = []string{"TOKEN"}
	in = input(d)
	in.Secrets.Env = map[string]string{"TOKEN": "a\nB=1"}
	if _, err := Render(in); err == nil {
		t.Error("newline in a secret")
	}
}

func TestPackageEntryPoints(t *testing.T) {
	root := t.TempDir()
	put := func(name, content string) {
		t.Helper()
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put("node_modules/@a/one/package.json", `{"bin":"./cli.js"}`)
	put("node_modules/two/package.json", `{"bin":{"other":"a.js","two":"b.js"}}`)
	put("node_modules/bad/package.json", `{"bin":"../../../etc/passwd"}`)
	put("node_modules/nl/package.json", `{"bin":"a\nrm.js"}`)
	if _, err := NPMEntry(root, "nl"); err == nil {
		t.Error("a newline in a bin name")
	}
	put("Srv_X-2.0.dist-info/entry_points.txt", "[console_scripts]\nsrv-x = srv.main:run\n[other]\na = b\n")
	for name, want := range map[string]string{"@a/one": "node_modules/@a/one/cli.js", "two": "node_modules/two/b.js"} {
		if got, err := NPMEntry(root, name); err != nil || got != filepath.Join(root, want) {
			t.Error(name, got, err)
		}
	}
	if got, err := NPMEntry(root, "bad"); err == nil {
		t.Error("escaped", got)
	}
	if got, err := PyPIEntry(root, "srv.x"); err != nil || got != filepath.Join(root, "bin", "srv-x") {
		t.Error(got, err)
	}
}

// Without this the host answers on the app's network under its own address
// (found by scripts/apps-test.sh).
func TestNetworkHasNoHostAddress(t *testing.T) {
	d := Definition{Slug: "demo", Name: "x", Kind: KindNPM, Reference: "a@1.0.0", Memory: "256M", CPUs: "1"}
	raw, err := Render(RenderInput{Env: "apptest-1", ID: testID, Revision: 1, Definition: d, HubImage: "hub:1", Egress: "egress:8080"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"com.docker.network.bridge.gateway_mode_ipv4": "isolated"`) {
		t.Fatal(string(raw))
	}
}

// An image keeps its own working directory: its command may be relative to it.
func TestImageKeepsItsWorkingDirectory(t *testing.T) {
	d := Definition{Slug: "demo", Name: "x", Kind: KindImage, Reference: "sha256:" + strings.Repeat("a", 64), Command: []string{"x"}, Memory: "256M", CPUs: "1"}
	raw, err := Render(RenderInput{Env: "apptest", ID: testID, Revision: 1, Definition: d, HubImage: "hub:1", Egress: "egress:8080", Image: &ImageConfig{ID: d.Reference}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "working_dir") {
		t.Fatal(string(raw))
	}
}

// An image that declares a volume elsewhere would get an anonymous one: not
// limited, not backed up, left behind.
func TestImageVolumes(t *testing.T) {
	for path, ok := range map[string]bool{"/data": true, "/var/lib/x": false, "/data/sub": false, "/": false} {
		in := input(good())
		in.Image.Config.Volumes = map[string]struct{}{path: {}}
		if _, err := Render(in); (err == nil) != ok {
			t.Error(path, err)
		}
	}
}

// The files of the exchange are written by a container: a pipe or a link planted
// there must neither hang the helper nor be followed.
func TestPlantedRequestIsRefused(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, RequestFile)
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Skip(err)
	}
	if _, err := Dir(dir).Request(); err == nil {
		t.Fatal("a pipe read as a request")
	}
	other := filepath.Join(dir, "other.json")
	if err := errors.Join(os.Remove(path), os.WriteFile(other, []byte(`{"apps":[]}`), 0o600), os.Symlink(other, path)); err != nil {
		t.Fatal(err)
	}
	if _, err := Dir(dir).Request(); err == nil {
		t.Fatal("a link followed")
	}
}

// Only what a registry has under that very name runs, or an image of this
// computer by its id, which the helper asks the owner about.
func TestImageNamesItsRegistry(t *testing.T) {
	check := func(reference string) error {
		d := good()
		d.Reference = reference
		return d.Check()
	}
	for _, name := range []string{"nginx:1", "library/nginx:1", "familyhub:0.0.0-dev", "demo_web", "a/b@sha256:" + strings.Repeat("a", 64)} {
		if check(name) == nil {
			t.Error("accepted", name)
		}
	}
	for _, name := range []string{"docker.io/library/nginx:1", "ghcr.io/x/y", "localhost:5000/y:1", "sha256:" + strings.Repeat("a", 64)} {
		if err := check(name); err != nil {
			t.Error(name, err)
		}
	}
}

func TestPinnedIsTheDigestOfThatName(t *testing.T) {
	digest, id := "@sha256:"+strings.Repeat("d", 64), "sha256:"+strings.Repeat("a", 64)
	for reference, repo := range map[string]string{
		"ghcr.io/x/y:1": "ghcr.io/x/y", "docker.io/library/nginx:1": "nginx", "docker.io/mcp/server": "mcp/server",
		"index.docker.io/library/nginx": "nginx",
	} {
		c := ImageConfig{ID: id, RepoDigests: []string{"other.io/x/y" + digest, repo + digest}}
		if got, err := c.Pinned(reference); err != nil || got != repo+digest {
			t.Error(reference, got, err)
		}
	}
	// Built or tagged here, the registry never had it.
	for _, digests := range [][]string{nil, {"ghcr.io/x/other" + digest}} {
		c := ImageConfig{ID: id, RepoDigests: digests}
		if got, err := c.Pinned("ghcr.io/x/y:1"); err == nil {
			t.Error("pinned", got)
		}
	}
}

func TestTheHubRunsOnlySoManyApps(t *testing.T) {
	var r Request
	for i := range MaxApps + 2 {
		d := good()
		d.Slug = fmt.Sprintf("a%d", i)
		r.Apps = append(r.Apps, Wanted{ID: fmt.Sprintf("%08d-1111-1111-1111-111111111111", i), Definition: d, Revision: 1, State: StateRunning})
	}
	r.Apps[0].State = StateRemoved // does not count
	if got := r.Invalid(); len(got) != 1 || got[r.Apps[MaxApps+1].ID] == "" {
		t.Error(got)
	}
	if err := r.Check(); err != nil {
		t.Error(err)
	}
	for len(r.Apps) <= maxRequest {
		r.Apps = append(r.Apps, Wanted{ID: fmt.Sprintf("%08d-2222-1111-1111-111111111111", len(r.Apps)), Revision: 1, State: StateRemoved})
	}
	if r.Check() == nil {
		t.Error("a request without end accepted")
	}
}

// One rule for the planner and the install: what is not known is not small.
func TestJudgeSize(t *testing.T) {
	for want, cases := range map[SizeVerdict][][]int64{
		SizeOK:      {{}, {0}, {60, 40}},
		SizeOver:    {{101}, {60, 41}},
		SizeUnknown: {{-1}, {1, -1}, {500, -1}},
	} {
		for _, kbs := range cases {
			if got := JudgeSize(kbs, 100); got != want {
				t.Error(kbs, got, want)
			}
		}
	}
	if got := JudgeSize([]int64{-1}, 0); got != SizeOK {
		t.Error("no limit", got)
	}
}
