package apps

import (
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"

	"familyhub/internal/i18n"
)

// Unmeasured returns the apps, by id with their Spec, whose volumes could not be
// measured and are not to be measured again. before is what the last pass
// returned. An app leaves the list when it is no longer to run or was saved
// anew: stopping and starting it is how the owner asks for another try.
func Unmeasured(in PlanInput, before map[string]string) map[string]string {
	out := map[string]string{}
	for _, w := range in.Wanted {
		if w.State != StateRunning {
			continue
		}
		failed := in.LimitKB > 0 && slices.ContainsFunc(in.Seen.Volumes, func(v Volume) bool {
			return v.Labels[LabelApp] == w.ID && v.Failed
		})
		if spec := Spec(w); failed || before[w.ID] == spec {
			out[w.ID] = spec
		}
	}
	return out
}

// VolumesOf names the volumes of the apps in ids.
func VolumesOf(in PlanInput, ids map[string]string) []string {
	var out []string
	for _, v := range in.Seen.Volumes {
		if ids[v.Labels[LabelApp]] != "" && safeName.MatchString(v.Name) {
			out = append(out, v.Name)
		}
	}
	return out
}

// closedEntries tells the owner which entries of the home network the proxy
// refuses because Docker uses the same addresses on this computer.
func closedEntries(d Definition, subnets []string) string {
	var out []string
	for _, entry := range d.LAN {
		host, _, err := net.SplitHostPort(strings.TrimSpace(entry))
		if err != nil {
			continue
		}
		a, err := netip.ParseAddr(host)
		if err != nil {
			continue
		}
		for _, s := range subnets {
			if p, err := netip.ParsePrefix(s); err == nil && p.Contains(a.Unmap()) {
				out = append(out, fmt.Sprintf(i18n.T("Položka domácí sítě %s je zavřená: stejné adresy (%s) používá na tomto počítači Docker (docs/mcp-servers.md)."), entry, s))
				break
			}
		}
	}
	return strings.Join(out, " ")
}
