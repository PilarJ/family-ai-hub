package apps

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"familyhub/internal/i18n"
)

// The helper is level triggered: on every pass it compares what should run (the
// accepted request) with what does (Docker) and with what it prepared itself.
// The status file is only written from this, never read for a decision.
// Whatever carries our label and is not wanted exactly so is stopped or removed.

// Container is what "docker inspect" says about one container.
type Container struct {
	ID         string
	Labels     map[string]string
	Running    bool
	Restarting bool
	Health     string // of the container's healthcheck, "" without one
	Networks   []string
}

// Network is one labelled network.
type Network struct {
	Name     string
	Internal bool
	Isolated bool // the host has no address on it
	Labels   map[string]string
}

// Volume is one labelled volume.
type Volume struct {
	Name   string
	Labels map[string]string
	KB     int64 // space it takes on the disk, -1 when it could not be measured
	Failed bool  // this volume was measured and the measurement did not work
	Late   bool  // not measured in time, for the first time or for lack of a turn
}

// Observed is the state of Docker.
type Observed struct {
	Containers []Container // of this environment's apps
	Hub        []Container // gateway and egress of the Hub
	Networks   []Network
	Volumes    []Volume
	Subnets    []string // of every Docker network on this computer
}

// Prepared is an app the helper has installed completely.
type Prepared struct {
	Spec       string
	Definition Definition
	Secrets    Secrets
	Pinned     string
	LockHash   string
}

// Failure is an install or start that did not work; it is not repeated until the
// wanted state changes.
type Failure struct {
	Spec  string `json:"spec"`
	Error string `json:"error"`
}

// PlanInput is everything a pass decides by.
type PlanInput struct {
	Env    string
	Wanted []Wanted
	// On is the part "mcp"; off stops everything.
	On bool
	// May is false when the request could not be read and the last accepted one
	// is used: nothing new is installed or started.
	May        bool
	Seen       Observed
	Prepared   map[string]Prepared
	Failed     map[string]Failure
	HasSecrets map[string]bool // an install is possible
	LimitKB    int64           // of one app's volumes together, 0 = no limit
	// Missing names the apps the last backup left out, by id: "limit" or "error".
	Missing map[string]string

	invalid map[string]string // by Request.Invalid, set by Plan and Report
}

// gatewayUp tells whether the only way to the apps works. Without it they are
// stopped, not only reported.
func gatewayUp(hub []Container) bool {
	return slices.ContainsFunc(hub, func(c Container) bool {
		return c.Labels[serviceLabel] == "gateway" && c.Running && !c.Restarting && c.Health == "healthy"
	})
}

// SizeVerdict is how measured volumes stand against the limit.
type SizeVerdict string

const (
	SizeOK      SizeVerdict = "ok"
	SizeOver    SizeVerdict = "over"
	SizeUnknown SizeVerdict = "unknown"
)

// JudgeSize adds up sizes in KiB, -1 for one that could not be measured. It is
// the one rule of the planner and of an install. A limit of 0 is no limit.
func JudgeSize(kbs []int64, limitKB int64) SizeVerdict {
	if limitKB <= 0 {
		return SizeOK
	}
	var sum int64
	for _, kb := range kbs {
		if kb < 0 {
			return SizeUnknown
		}
		sum += kb
	}
	if sum > limitKB {
		return SizeOver
	}
	return SizeOK
}

func sizeOf(in PlanInput, id string) SizeVerdict {
	var kbs []int64
	for _, v := range in.Seen.Volumes {
		if v.Labels[LabelApp] == id {
			kbs = append(kbs, v.KB)
		}
	}
	return JudgeSize(kbs, in.LimitKB)
}

// late: nothing is known of this app only because its measuring ran out of
// time once, or did not get its turn in the pass.
func late(in PlanInput, id string) bool {
	unknown := func(v Volume) bool { return v.Labels[LabelApp] == id && v.KB < 0 }
	return sizeOf(in, id) == SizeUnknown &&
		!slices.ContainsFunc(in.Seen.Volumes, func(v Volume) bool { return unknown(v) && !v.Late })
}

// overLimit: what cannot be measured counts as too big, an app must not escape
// its limit by being hard to measure. A late measurement is not yet that: what
// runs goes on and nothing is started.
func overLimit(in PlanInput, id string) bool {
	if late(in, id) {
		return !slices.ContainsFunc(in.Seen.Containers, func(c Container) bool { return c.Labels[LabelApp] == id && c.Running })
	}
	return sizeOf(in, id) != SizeOK
}

func (in PlanInput) running(w Wanted) bool {
	return w.running(in.On) && in.May && in.invalid[w.ID] == "" && gatewayUp(in.Seen.Hub) && !overLimit(in, w.ID)
}

// Action is one fixed step for the shell.
type Action struct {
	Verb string
	Args []string
}

func (a Action) String() string { return strings.Join(append([]string{a.Verb}, a.Args...), " ") }

// Decision is the outcome of a pass.
type Decision struct {
	Actions []Action
	Failed  map[string]Failure // new ones, to remember
	Rules   []Installed        // apps whose egress is open now
}

const serviceLabel = "com.docker.compose.service"

// Names of Docker objects that may go to the shell.
var safeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

func (w Wanted) running(on bool) bool { return on && w.State == StateRunning }

func egressWanted(d Definition) bool { return d.Internet || len(d.LAN) > 0 }

func onlyNetwork(c Container, name string) bool {
	return len(c.Networks) == 1 && c.Networks[0] == name
}

func networkFits(seen Observed, id, name string) bool {
	return slices.ContainsFunc(seen.Networks, func(n Network) bool {
		return n.Name == name && n.Internal && n.Isolated && n.Labels[LabelApp] == id
	})
}

// kept returns the one container that is exactly the wanted app.
func kept(in PlanInput, w Wanted) (Container, bool) {
	spec, project := Spec(w), Project(in.Env, w.Definition.Slug)
	if w.State == StateRemoved || in.Prepared[w.ID].Spec != spec || in.Failed[w.ID].Spec == spec ||
		!networkFits(in.Seen, w.ID, project) {
		return Container{}, false
	}
	for _, c := range in.Seen.Containers {
		if c.Labels[LabelApp] == w.ID && c.Labels[LabelSpec] == spec && c.Labels[serviceLabel] == "app" &&
			onlyNetwork(c, project) {
			return c, true
		}
	}
	return Container{}, false
}

func on(hub []Container, service, network string) (id string, attached bool) {
	for _, c := range hub {
		if c.Labels[serviceLabel] == service {
			return c.ID, slices.Contains(c.Networks, network)
		}
	}
	return "", false
}

// Plan decides the steps of one pass. Stopping comes first.
func Plan(in PlanInput) Decision {
	out := Decision{Failed: map[string]Failure{}}
	// A crash loop is a failed start.
	failed := maps.Clone(in.Failed)
	if failed == nil {
		failed = map[string]Failure{}
	}
	for _, w := range in.Wanted {
		if c, ok := kept(in, w); ok && c.Restarting && in.running(w) {
			f := Failure{Spec: Spec(w), Error: i18n.T("Aplikace se po spuštění opakovaně ukončuje.")}
			failed[w.ID], out.Failed[w.ID] = f, f
		}
	}
	in.Failed = failed
	in.invalid = Request{Apps: in.Wanted}.Invalid()

	var containers, disconnect, networks, volumes, install, attach, start []Action
	step := func(list *[]Action, verb string, args ...string) {
		for _, a := range args {
			if !safeName.MatchString(a) && verb != "install" {
				return
			}
		}
		*list = append(*list, Action{verb, args})
	}

	wanted := map[string]Wanted{}
	keep := map[string]string{} // container id -> app id
	open := map[string]bool{}   // network of an app that may have the Hub's services
	for _, w := range in.Wanted {
		wanted[w.ID] = w
		d, project := w.Definition, Project(in.Env, w.Definition.Slug)
		c, ok := kept(in, w)
		if ok {
			keep[c.ID] = w.ID
			if !in.running(w) {
				if c.Running || c.Restarting {
					step(&containers, "stop", c.ID)
				}
				continue
			}
			open[project] = true
			services := []string{"gateway"}
			if egressWanted(d) {
				services = append(services, "egress")
				out.Rules = append(out.Rules, Installed{d, in.Prepared[w.ID].Secrets})
			} else if id, attached := on(in.Seen.Hub, "egress", project); attached {
				step(&disconnect, "disconnect", project, id)
			}
			for _, service := range services {
				if id, attached := on(in.Seen.Hub, service, project); id != "" && !attached {
					step(&attach, "attach", c.ID, id, project, service)
				}
			}
			if !c.Running {
				step(&start, "start", w.ID, d.Slug, c.ID)
			}
			continue
		}
		if w.State != StateRemoved && in.On && in.May && in.invalid[w.ID] == "" && in.HasSecrets[w.ID] && in.Failed[w.ID].Spec != Spec(w) {
			step(&install, "install", w.ID, d.Slug, d.Kind, d.Reference)
		}
	}

	for _, c := range in.Seen.Containers {
		if keep[c.ID] == "" {
			step(&containers, "rm", c.ID)
		}
	}
	kepts := slices.Collect(maps.Values(keep))
	for _, n := range in.Seen.Networks {
		stays := slices.Contains(kepts, n.Labels[LabelApp]) && n.Internal && n.Isolated &&
			n.Name == Project(in.Env, wanted[n.Labels[LabelApp]].Definition.Slug)
		if stays && open[n.Name] {
			continue
		}
		for _, h := range in.Seen.Hub {
			if slices.Contains(h.Networks, n.Name) {
				step(&disconnect, "disconnect", n.Name, h.ID)
			}
		}
		if !stays {
			step(&networks, "rmnet", n.Name)
		}
	}
	for _, v := range in.Seen.Volumes {
		w, known := wanted[v.Labels[LabelApp]]
		data := strings.HasSuffix(v.Name, "-data")
		if data && known && w.State == StateRemoved && w.RemoveData || !data && (!known || w.State == StateRemoved) {
			step(&volumes, "rmvol", v.Name)
		}
	}
	out.Actions = slices.Concat(containers, disconnect, networks, volumes, install, attach, start)
	return out
}

// Report says how every wanted app really is.
func Report(in PlanInput) []Status {
	var out []Status
	in.invalid = Request{Apps: in.Wanted}.Invalid()
	for _, w := range in.Wanted {
		spec, ready := Spec(w), in.Prepared[w.ID]
		s := Status{ID: w.ID, Slug: w.Definition.Slug, Revision: w.Revision, Pinned: ready.Pinned, LockHash: ready.LockHash}
		switch c, ok := kept(in, w); {
		case w.State == StateRemoved:
			here := func(labels map[string]string) bool { return labels[LabelApp] == w.ID }
			if slices.ContainsFunc(in.Seen.Containers, func(c Container) bool { return here(c.Labels) }) ||
				slices.ContainsFunc(in.Seen.Networks, func(n Network) bool { return here(n.Labels) }) ||
				slices.ContainsFunc(in.Seen.Volumes, func(v Volume) bool {
					return here(v.Labels) && (w.RemoveData || !strings.HasSuffix(v.Name, "-data"))
				}) {
				continue
			}
			s.State = StateRemoved
		case !in.May:
			s.State, s.Error = StateStopped, i18n.T("Požadavek na aplikace nejde přečíst, proto všechny stojí. Uložte některou z nich znovu.")
		case in.invalid[w.ID] != "":
			s.State, s.Error = StateStopped, i18n.T("Aplikace stojí: ")+in.invalid[w.ID]
		case in.Failed[w.ID].Spec == spec:
			s.State, s.Error = StateFailed, in.Failed[w.ID].Error
		case overLimit(in, w.ID):
			if late(in, w.ID) {
				s.State, s.Error = StateStopped, i18n.T("Velikost dat aplikace se nepodařilo změřit včas, proto se teď nespustí. Zkusí se to znovu (docs/mcp-servers.md).")
				break
			}
			if sizeOf(in, w.ID) == SizeUnknown {
				s.State, s.Reason, s.Error = StateFailed, ReasonUnmeasured, i18n.T("Velikost dat aplikace se nepodařilo zjistit, proto stojí. Pro další pokus ji zastavte a znovu spusťte.")
				break
			}
			s.State, s.Reason, s.Error = StateFailed, ReasonLimit, fmt.Sprintf(i18n.T("Aplikace zabírá na disku víc, než dovoluje limit %d MB, proto stojí. ")+
				i18n.T("Odeberte ji i s daty, nebo limit zvyšte (docs/mcp-servers.md)."), in.LimitKB/1024)
		case ok:
			project := Project(in.Env, w.Definition.Slug)
			_, gateway := on(in.Seen.Hub, "gateway", project)
			_, egress := on(in.Seen.Hub, "egress", project)
			s.State = StateStopped
			if in.running(w) && c.Running && !c.Restarting && gateway && (egress || !egressWanted(w.Definition)) {
				s.State, s.Error = StateRunning, closedEntries(w.Definition, in.Seen.Subnets)
				if late(in, w.ID) {
					s.Error = strings.TrimSpace(i18n.T("Velikost dat aplikace se nepodařilo změřit včas: limit místa se teď nehlídá, zkusí se to znovu (docs/mcp-servers.md). ") + s.Error)
				}
			} else if w.running(in.On) && !gatewayUp(in.Seen.Hub) {
				s.Error = i18n.T("Brána neběží, aplikace proto stojí.")
			}
		default:
			continue
		}
		if why := in.Missing[w.ID]; why != "" && s.Error == "" && s.State != StateRemoved {
			s.Error = i18n.T("Data této aplikace v poslední záloze CHYBÍ: nepodařilo se je přečíst.")
			if why == "limit" {
				s.Error = i18n.T("Data této aplikace v poslední záloze CHYBÍ: přesahují limit.")
			}
		}
		out = append(out, s)
	}
	return out
}

// The shapes of "docker inspect".
type inspected struct {
	ID     string `json:"Id"`
	Name   string
	Config struct{ Labels map[string]string }
	State  struct {
		Running    bool
		Restarting bool
		Health     struct{ Status string }
	}
	NetworkSettings struct{ Networks map[string]json.RawMessage }
	Internal        bool
	Options         map[string]string
	Labels          map[string]string
	IPAM            struct{ Config []struct{ Subnet string } }
}

// ParseObserved reads what "docker inspect" printed of containers, containers
// of the Hub, networks and volumes, as one document. All must be there: a
// part that is missing is not the same as none.
func ParseObserved(raw []byte) (Observed, error) {
	var out Observed
	var doc struct {
		Containers, Hub, Networks, Volumes, AllNetworks *[]inspected
		Sizes                                           *[]struct {
			Name string
			KB   int64
			Late bool
		}
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return out, err
	}
	if doc.Containers == nil || doc.Hub == nil || doc.Networks == nil || doc.Volumes == nil || doc.Sizes == nil || doc.AllNetworks == nil {
		return out, errors.New(i18n.T("neúplný popis stavu Dockeru"))
	}
	box := func(v inspected) Container {
		return Container{ID: v.ID, Labels: v.Config.Labels, Running: v.State.Running, Restarting: v.State.Restarting,
			Health:   v.State.Health.Status,
			Networks: slices.Sorted(maps.Keys(v.NetworkSettings.Networks))}
	}
	for _, v := range *doc.Containers {
		out.Containers = append(out.Containers, box(v))
	}
	for _, v := range *doc.Hub {
		out.Hub = append(out.Hub, box(v))
	}
	for _, v := range *doc.Networks {
		out.Networks = append(out.Networks, Network{Name: v.Name, Internal: v.Internal, Labels: v.Labels,
			Isolated: v.Options["com.docker.network.bridge.gateway_mode_ipv4"] == "isolated"})
	}
	for _, v := range *doc.AllNetworks {
		for _, c := range v.IPAM.Config {
			if c.Subnet != "" {
				out.Subnets = append(out.Subnets, c.Subnet)
			}
		}
	}
	sizes, lateOnes := map[string]int64{}, map[string]bool{}
	for _, v := range *doc.Sizes {
		sizes[v.Name], lateOnes[v.Name] = v.KB, v.Late
	}
	for _, v := range *doc.Volumes {
		kb, measured := sizes[v.Name]
		failed := measured && kb < 0 && !lateOnes[v.Name]
		if !measured || kb < 0 {
			kb = -1 // the rest of the observation still counts
		}
		out.Volumes = append(out.Volumes, Volume{Name: v.Name, Labels: v.Labels, KB: kb, Failed: failed, Late: lateOnes[v.Name]})
	}
	return out, nil
}
