package netx

import (
	"net"
	"testing"
)

func TestClientAndSiteKey(t *testing.T) {
	for _, tc := range []struct{ in, client, site string }{
		{"203.0.113.7", "203.0.113.7", ""},
		{"::ffff:203.0.113.7", "203.0.113.7", ""},
		{"2001:db8:1:2:3:4:5:6", "2001:db8:1:2::/64", "2001:db8:1::/48"},
		{"2001:db8:1:2::9%eth0", "2001:db8:1:2::/64", "2001:db8:1::/48"},
		{"not an address", "not an address", ""},
		{"", "", ""},
	} {
		if c, s := ClientKey(tc.in), SiteKey(tc.in); c != tc.client || s != tc.site {
			t.Errorf("%q: client %q site %q, want %q and %q", tc.in, c, s, tc.client, tc.site)
		}
	}
}

func TestPerIPLimiterGroupsIPv6(t *testing.T) {
	const limit = 2
	l := NewPerIPLimiter(limit)
	host := func(net64, n byte) net.IP {
		ip := net.ParseIP("2001:db8:1::")
		ip[7], ip[15] = net64, n
		return ip
	}
	var held []net.IP
	take := func(ip net.IP) bool {
		ok := l.Acquire(ip)
		if ok {
			held = append(held, ip)
		}
		return ok
	}
	if !take(host(1, 1)) || !take(host(1, 2)) {
		t.Fatal("refused under the cap")
	}
	if take(host(1, 3)) {
		t.Fatal("a new address of the same /64 got its own cap")
	}
	for n := byte(2); n <= SiteAllowance; n++ {
		if !take(host(n, 1)) || !take(host(n, 2)) {
			t.Fatalf("/64 number %d refused under the site cap", n)
		}
	}
	if take(host(200, 1)) {
		t.Fatal("a /48 went over its cap")
	}
	if !l.Acquire(net.ParseIP("2001:db8:2::1")) {
		t.Fatal("another site refused")
	}
	l.Release(net.ParseIP("2001:db8:2::1"))
	for _, ip := range held {
		l.Release(ip)
	}
	if l.Len() != 0 {
		t.Fatalf("%d keys left after every release", l.Len())
	}
}
