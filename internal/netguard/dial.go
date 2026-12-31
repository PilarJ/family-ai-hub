package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

var (
	// ErrBlocked means the address may not be reached.
	ErrBlocked = errors.New("netguard: address is not allowed")
	// ErrInsecure means plain HTTP without the owner's exception.
	ErrInsecure = errors.New("netguard: https is required")
	// ErrResolve means the name has no usable address.
	ErrResolve = errors.New("netguard: name cannot be resolved")
	// ErrDial means no checked address accepted the connection.
	ErrDial = errors.New("netguard: connection failed")
)

// Resolver is the part of net.Resolver the policy needs.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// Policy decides where connections may go. The zero value reaches public
// addresses only.
type Policy struct {
	// Allow reports whether the owner permitted a non-public address for
	// exactly this "host:port" (lower case, see JoinHostPort).
	Allow func(hostport string) bool
	// NoLoopback keeps loopback closed even for allowed targets.
	NoLoopback bool
	Resolver   Resolver // nil uses the system resolver
	Dial       func(ctx context.Context, network, address string) (net.Conn, error)
}

// CanonicalPort accepts a port number from 1 to 65535 in digits and returns it
// without leading zeros. Service names and signs are refused: "025", "+25" and
// "smtp" must not be different targets from "25".
func CanonicalPort(port string) (string, bool) {
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		return "", false
	}
	return strconv.FormatUint(n, 10), true
}

// CanonicalHost is the one spelling of a host: lower case without trailing
// dots, an IP address in its standard form (IPv4-mapped as IPv4).
func CanonicalHost(host string) string {
	host = strings.TrimRight(strings.ToLower(host), ".")
	if a, err := netip.ParseAddr(host); err == nil {
		return a.Unmap().String()
	}
	return host
}

// JoinHostPort is the canonical form of a target used in exceptions.
func JoinHostPort(host, port string) string {
	if p, ok := CanonicalPort(port); ok {
		port = p
	}
	return net.JoinHostPort(CanonicalHost(host), port)
}

func (p *Policy) allowed(hostport string) bool { return p.Allow != nil && p.Allow(hostport) }

// Resolve looks the name up once and returns the addresses, or an error when any
// of them may not be reached. A name that mixes public and private answers is
// refused whole.
//
// Names are reached over IPv4 only. A home device usually has a global IPv6
// address too, which nothing can tell from a server on the internet. An IPv6
// address is reached only when it is written as such and excepted by the owner.
// What remains: the router's own public IPv4 address counts as the internet, and
// a port it forwards or its administration on that address can be reached.
func (p *Policy) Resolve(ctx context.Context, host, port string) ([]netip.Addr, error) {
	host = CanonicalHost(host)
	port, ok := CanonicalPort(port)
	if !ok || host == "" {
		return nil, fmt.Errorf("%w: bad target", ErrBlocked)
	}
	exception := p.allowed(JoinHostPort(host, port))
	var list []netip.Addr
	if a, err := netip.ParseAddr(host); err == nil {
		if a.Unmap().Is6() && !exception {
			return nil, fmt.Errorf("%w: %s", ErrBlocked, host)
		}
		list = []netip.Addr{a}
	} else {
		var r Resolver = net.DefaultResolver
		if p.Resolver != nil {
			r = p.Resolver
		}
		if list, err = r.LookupNetIP(ctx, "ip", host); err != nil || len(list) == 0 {
			return nil, fmt.Errorf("%w: %s", ErrResolve, host)
		}
		list = slices.DeleteFunc(slices.Clone(list), func(a netip.Addr) bool { return !a.Unmap().Is4() })
		if len(list) == 0 {
			return nil, fmt.Errorf("%w: %s", ErrBlocked, host)
		}
	}
	out := make([]netip.Addr, len(list))
	for i, a := range list {
		switch class := Classify(a); {
		case class == Public:
		case class == Forbidden, !exception, class == Loopback && p.NoLoopback:
			return nil, fmt.Errorf("%w: %s", ErrBlocked, host)
		}
		out[i] = a.Unmap()
	}
	return out, nil
}

// DialContext connects to an address that passed the check. The name is not
// resolved again, so a later DNS answer cannot redirect the connection.
func (p *Policy) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := splitTarget(address)
	if err != nil {
		return nil, err
	}
	list, err := p.Resolve(ctx, host, port)
	if err != nil {
		return nil, err
	}
	return p.DialChecked(ctx, network, port, list)
}

func splitTarget(address string) (host, port string, err error) {
	host, port, err = net.SplitHostPort(address)
	port, ok := CanonicalPort(port)
	if err != nil || !ok {
		return "", "", ErrBlocked
	}
	return CanonicalHost(host), port, nil
}

// DialChecked connects to the first of the already checked addresses that answers.
func (p *Policy) DialChecked(ctx context.Context, network, port string, list []netip.Addr) (net.Conn, error) {
	conn, _, err := p.DialFirst(ctx, network, port, list)
	return conn, err
}

// DialFirst is DialChecked that also says which address answered. network is
// "tcp"; the family follows the address.
func (p *Policy) DialFirst(ctx context.Context, network, port string, list []netip.Addr) (net.Conn, netip.Addr, error) {
	dial := p.Dial
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	for _, a := range list {
		family := network + "6"
		if a.Is4() {
			family = network + "4"
		}
		conn, err := dial(ctx, family, net.JoinHostPort(a.String(), port))
		if err == nil {
			return conn, a, nil
		}
		if ctx.Err() != nil {
			return nil, netip.Addr{}, fmt.Errorf("%w: %w", ErrDial, ctx.Err())
		}
	}
	return nil, netip.Addr{}, ErrDial
}
