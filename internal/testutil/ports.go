package testutil

import (
	"crypto/rand"
	"math/big"
	"net"
	"strconv"
	"sync"
	"testing"
)

// The range FreePorts draws from. It lies below the ports the kernel hands out
// by itself, to ":0" listeners and to outgoing connections (from 32768 on Linux
// and 49152 on macOS and Windows), so a test in another package that runs in
// parallel does not take a drawn port by accident.
const (
	portRangeStart = 20000
	portRangeEnd   = 32000
)

var (
	drawnMu sync.Mutex
	drawn   = map[int]bool{}
)

// FreePorts returns n distinct loopback ports that are free for TCP and UDP.
//
// A port does not come back in one test process until thousands of others have
// been drawn. A small window remains
// between the check here and the caller's own bind, in which only another
// process drawing the same random port could take it. Tests that can bind ":0"
// and read the bound address should do that instead.
func FreePorts(t testing.TB, n int) []int {
	t.Helper()
	drawnMu.Lock()
	defer drawnMu.Unlock()
	if len(drawn) > (portRangeEnd-portRangeStart)/2 {
		clear(drawn)
	}
	ports := make([]int, 0, n)
	for range 100 * (n + 1) {
		if len(ports) == n {
			return ports
		}
		r, err := rand.Int(rand.Reader, big.NewInt(portRangeEnd-portRangeStart))
		if err != nil {
			t.Fatalf("FreePorts: %v", err)
		}
		port := portRangeStart + int(r.Int64())
		if drawn[port] || !portFree(port) {
			continue
		}
		drawn[port] = true
		ports = append(ports, port)
	}
	if len(ports) < n {
		t.Fatalf("FreePorts: found %d of %d free ports", len(ports), n)
	}
	return ports
}

func portFree(port int) bool {
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return false
	}
	defer func() { _ = l.Close() }()
	p, err := net.ListenPacket("udp", addr)
	if err != nil {
		return false
	}
	return p.Close() == nil
}
