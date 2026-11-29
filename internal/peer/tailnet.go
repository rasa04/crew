package peer

// Tailscale: the only network peers are dialed or taken on.

import (
	"cmp"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"syscall"
)

// Rooms go between devices over Tailscale only, whose WireGuard encrypts
// them, or within this machine: on a plain network they would go in the
// clear. Entries are signed either way; this keeps them from being read.
var tailnets = []netip.Prefix{netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("fd7a:115c:a1e0::/48")}

// OnTailnet: whether addr (host:port) is a Tailscale address or this machine's.
func OnTailnet(addr string) bool {
	ap, err := netip.ParseAddrPort(addr)
	if err != nil {
		return false
	}
	ip := ap.Addr().Unmap()
	return ip.IsLoopback() || tailscale(ip)
}

func tailscale(ip netip.Addr) bool {
	return slices.ContainsFunc(tailnets, func(p netip.Prefix) bool { return p.Contains(ip) })
}

// tailnetIPs: this machine's Tailscale addresses, IPv4 first.
func tailnetIPs() []netip.Addr {
	addrs, _ := net.InterfaceAddrs()
	var out []netip.Addr
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil && tailscale(p.Addr().Unmap()) {
			out = append(out, p.Addr().Unmap())
		}
	}
	slices.SortStableFunc(out, func(a, b netip.Addr) int { return cmp.Compare(a.BitLen(), b.BitLen()) })
	return out
}

// dialTailnet refuses a peer whose name resolved off Tailscale.
func dialTailnet(_, address string, _ syscall.RawConn) error {
	if !OnTailnet(address) {
		return fmt.Errorf("%s is not on Tailscale: devices sync over Tailscale only", address)
	}
	return nil
}

// onlyTailnet turns away a peer that came over a plain network.
func onlyTailnet(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !OnTailnet(r.RemoteAddr) {
			http.Error(w, "devices sync over Tailscale only", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}
