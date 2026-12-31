// Package netguard is the only way out of the Hub to addresses chosen by
// somebody else: it resolves names itself, checks every address and connects to
// the checked one.
package netguard

import (
	"net/netip"
	"slices"
	"strings"
)

// Class says who may be reached at an address.
type Class int

const (
	Public    Class = iota // the internet
	Private                // home network, containers, VPN: only with the owner's exception
	Loopback               // this container itself: only with the owner's exception
	Forbidden              // never: link-local, metadata, multicast, reserved, tunnels
)

func prefixes(list ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(list))
	for i, p := range list {
		out[i] = netip.MustParsePrefix(p)
	}
	return out
}

var (
	// Cloud metadata services that live outside the link-local range.
	metadata = map[netip.Addr]bool{
		netip.MustParseAddr("fd00:ec2::254"):   true,
		netip.MustParseAddr("100.100.100.200"): true,
		netip.MustParseAddr("168.63.129.16"):   true,
		netip.MustParseAddr("192.0.0.192"):     true,
	}
	privateRanges = prefixes("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "fc00::/7")
	// Special-purpose IPv4 blocks and IPv6 blocks that embed an IPv4 address.
	reserved = prefixes("0.0.0.0/8", "169.254.0.0/16", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24",
		"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
		"2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20")
	globalV6 = netip.MustParsePrefix("2000::/3")
)

// Classify judges an address. An IPv4-mapped IPv6 address is judged as the IPv4
// address it stands for.
func Classify(a netip.Addr) Class {
	a = a.Unmap()
	switch {
	case !a.IsValid() || a.Zone() != "" || metadata[a]:
		return Forbidden
	case a.IsLoopback():
		return Loopback
	}
	for _, p := range privateRanges {
		if p.Contains(a) {
			return Private
		}
	}
	for _, p := range reserved {
		if p.Contains(a) {
			return Forbidden
		}
	}
	// Only global unicast is public in IPv6; NAT64, link-local, site-local,
	// multicast and the unspecified address all fall outside it.
	if a.Is6() && !globalV6.Contains(a) {
		return Forbidden
	}
	return Public
}

// DockerName reports a name by which a container reaches the computer it runs on
// or another container of the Hub. None of them is a device in the home.
func DockerName(host string) bool {
	host = CanonicalHost(host)
	for _, suffix := range []string{".docker.internal", ".containers.internal", ".lima.internal", ".orb.internal", ".localhost"} {
		if strings.HasSuffix("."+host, suffix) {
			return true
		}
	}
	return slices.ContainsFunc(strings.Split(host, "."), func(label string) bool {
		return strings.HasPrefix(label, "familyhub-")
	})
}
