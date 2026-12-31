package connect

import (
	"net"
	"net/url"
)

// LocalOnly reports an address that opens on the computer running the Hub and
// nowhere else.
func LocalOnly(address string) bool {
	u, err := url.Parse(address)
	if err != nil {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return u.Hostname() == "localhost" || ip != nil && ip.IsLoopback()
}
