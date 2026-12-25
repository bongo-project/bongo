package netx

import "net/netip"

// SiteAllowance is how many times the allowance of one client network an IPv6
// site (/48) gets. A provider often routes a whole /48 to one customer, who
// can then use 65,536 networks.
const SiteAllowance = 8

// ClientKey returns the key a per-client limit counts addr under: the address
// itself for IPv4 (an IPv4-mapped IPv6 address counts as IPv4) and the /64 for
// IPv6, because one host can use every address of its /64. A string that is
// not an address is returned unchanged.
func ClientKey(addr string) string {
	a, err := netip.ParseAddr(addr)
	if err != nil {
		return addr
	}
	a = a.Unmap().WithZone("")
	if a.Is4() {
		return a.String()
	}
	p, _ := a.Prefix(64) // cannot fail: the address is IPv6 without a zone
	return p.String()
}

// SiteKey returns the /48 of an IPv6 addr, and "" for anything else. A limit
// that counts ClientKey counts SiteKey too, with SiteAllowance times the
// allowance.
func SiteKey(addr string) string {
	a, err := netip.ParseAddr(addr)
	if err != nil {
		return ""
	}
	a = a.Unmap().WithZone("")
	if a.Is4() {
		return ""
	}
	p, _ := a.Prefix(48) // cannot fail: the address is IPv6 without a zone
	return p.String()
}
