package testutil

import (
	"net"
	"strconv"
	"testing"
)

func TestFreePortsDistinctAndBelowEphemeralRange(t *testing.T) {
	seen := map[int]bool{}
	for range 50 {
		for _, p := range FreePorts(t, 12) {
			if seen[p] {
				t.Fatalf("port %d drawn twice", p)
			}
			seen[p] = true
			if p < portRangeStart || p >= portRangeEnd {
				t.Errorf("port %d is outside %d to %d", p, portRangeStart, portRangeEnd)
			}
		}
	}
}

func TestPortFreeSeesTCPAndUDP(t *testing.T) {
	port := FreePorts(t, 1)[0]
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))

	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	if portFree(port) {
		t.Error("a port with a TCP listener counts as free")
	}
	_ = l.Close()

	p, err := net.ListenPacket("udp", addr)
	if err != nil {
		t.Fatal(err)
	}
	if portFree(port) {
		t.Error("a port with a UDP socket counts as free")
	}
	_ = p.Close()
	if !portFree(port) {
		t.Error("a released port does not count as free")
	}
}
