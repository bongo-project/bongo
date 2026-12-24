package smtp

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/bongo-project/bongo/internal/netx"
)

func TestParseMTASTSPolicy(t *testing.T) {
	body := "version: STSv1\nmode: enforce\nmx: mail.example.com\nmx: *.example.net\nmax_age: 86400\n"
	p, err := parseMTASTSPolicy(body)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if p.Mode != "enforce" {
		t.Errorf("mode = %q, want enforce", p.Mode)
	}
	if len(p.MX) != 2 || p.MX[0] != "mail.example.com" {
		t.Errorf("mx = %v", p.MX)
	}
	if p.MaxAge != 86400 {
		t.Errorf("max_age = %d, want 86400", p.MaxAge)
	}
}

func TestParseMTASTSPolicy_Invalid(t *testing.T) {
	for _, body := range []string{
		"mode: enforce\nmx: a\n",             // no version
		"version: STSv1\nmode: bogus\nmx: a", // bad mode
	} {
		if _, err := parseMTASTSPolicy(body); err == nil {
			t.Errorf("expected error for %q", body)
		}
	}
}

func TestMXMatches(t *testing.T) {
	p := &MTASTSPolicy{MX: []string{"mail.example.com", "*.example.net"}}
	cases := []struct {
		host string
		want bool
	}{
		{"mail.example.com", true},
		{"MAIL.EXAMPLE.COM", true},   // case-insensitive
		{"mail.example.com.", true},  // trailing dot
		{"other.example.com", false}, // not listed, no wildcard for .com
		{"a.example.net", true},      // wildcard, one label
		{"a.b.example.net", false},   // wildcard matches only one leftmost label
		{"example.net", false},       // wildcard needs a label
	}
	for _, tc := range cases {
		if got := p.MXMatches(tc.host); got != tc.want {
			t.Errorf("MXMatches(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
}

func TestMTASTSCache_NoRecordReturnsNil(t *testing.T) {
	c := NewMTASTSCache(false)
	c.lookupTXT = func(context.Context, string) ([]string, error) { return nil, nil }
	got, err := c.PolicyFor(context.Background(), "example.com")
	if err != nil {
		t.Fatalf("PolicyFor: %v", err)
	}
	if got != nil {
		t.Errorf("expected nil policy for a domain with no MTA-STS record")
	}
}

func TestMTASTSCache_FetchCacheAndInvalidate(t *testing.T) {
	fetches := 0
	id := "20260101T000000"
	c := NewMTASTSCache(false)
	c.now = func() time.Time { return time.Unix(1_700_000_000, 0) }
	c.lookupTXT = func(_ context.Context, name string) ([]string, error) {
		return []string{"v=STSv1; id=" + id + ";"}, nil
	}
	c.fetch = func(context.Context, string) (string, error) {
		fetches++
		return "version: STSv1\nmode: enforce\nmx: mail.example.com\nmax_age: 86400\n", nil
	}

	p, err := c.PolicyFor(context.Background(), "example.com")
	if err != nil || p == nil || p.Mode != "enforce" {
		t.Fatalf("first PolicyFor: p=%v err=%v", p, err)
	}
	// Second call within TTL and same id -> served from cache, no re-fetch.
	if _, err := c.PolicyFor(context.Background(), "example.com"); err != nil {
		t.Fatalf("second PolicyFor: %v", err)
	}
	if fetches != 1 {
		t.Errorf("fetches = %d, want 1 (cached)", fetches)
	}

	// Policy id changes -> cache invalidated, re-fetch.
	id = "20260202T000000"
	if _, err := c.PolicyFor(context.Background(), "example.com"); err != nil {
		t.Fatalf("third PolicyFor: %v", err)
	}
	if fetches != 2 {
		t.Errorf("fetches = %d, want 2 (id changed -> refetch)", fetches)
	}
}

// A policy that was fetched once resists whoever controls DNS until its max_age
// ends.
func TestMTASTSCachedPolicySurvivesDNSTampering(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	const enforce = "version: STSv1\nmode: enforce\nmx: mail.example.com\nmax_age: 2592000\n" // 30 days
	record, body := []string{"v=STSv1; id=1;"}, enforce
	var dnsErr, fetchErr error
	fetches := 0
	c := NewMTASTSCache(false)
	c.now = func() time.Time { return now }
	c.lookupTXT = func(context.Context, string) ([]string, error) { return record, dnsErr }
	c.fetch = func(context.Context, string) (string, error) { fetches++; return body, fetchErr }
	enforced := func(when string) {
		t.Helper()
		if p, err := c.PolicyFor(t.Context(), "example.com"); err != nil || p == nil || p.Mode != MTASTSModeEnforce {
			t.Errorf("%s: policy %+v, err %v", when, p, err)
		}
	}
	enforced("first")

	dnsErr = errors.New("servfail")
	enforced("lookup fails")
	dnsErr, record = nil, nil
	enforced("record removed")
	record, fetchErr = []string{"v=STSv1; id=2;"}, errors.New("unreachable")
	fetches = 0
	enforced("new id, fetch fails")
	enforced("again")
	if fetches != 1 {
		t.Errorf("%d fetches right after a failure, want 1", fetches)
	}
	now = now.Add(mtaSTSRetryFetch)
	fetchErr, body = nil, "garbage"
	enforced("new id, not a policy")
	if fetches != 2 {
		t.Errorf("%d fetches, want 2", fetches)
	}
	now = now.Add(mtaSTSRefresh)
	fetchErr = errors.New("unreachable")
	enforced("a week later")

	now = now.Add(30 * 24 * time.Hour)
	if p, err := c.PolicyFor(t.Context(), "example.com"); p != nil || err == nil {
		t.Errorf("after max_age: policy %+v, err %v", p, err)
	}

	// The owner can still switch it off.
	fetchErr, body = nil, "version: STSv1\nmode: none\nmax_age: 60\n"
	now = now.Add(mtaSTSRetryFetch)
	if p, err := c.PolicyFor(t.Context(), "example.com"); err != nil || p == nil || p.Mode != MTASTSModeNone {
		t.Errorf("mode none: policy %+v, err %v", p, err)
	}
}

func TestMTASTSCacheIsBounded(t *testing.T) {
	c := NewMTASTSCache(false)
	keep := mtaSTSEntry{policy: &MTASTSPolicy{Mode: MTASTSModeEnforce}, expires: time.Now().Add(time.Hour)}
	c.put("kept.example", keep)
	for i := range mtaSTSMaxDomains + 10 {
		c.put(fmt.Sprintf("d%d.example", i), mtaSTSEntry{failedID: "1"})
	}
	if n := len(c.entries); n > mtaSTSMaxDomains {
		t.Errorf("%d entries", n)
	}
	if c.entries["kept.example"].policy == nil {
		t.Error("failures pushed out a policy in force")
	}
	for i := range mtaSTSMaxDomains + 10 {
		c.put(fmt.Sprintf("p%d.example", i), keep)
	}
	if n := len(c.entries); n > mtaSTSMaxDomains {
		t.Errorf("%d policies", n)
	}
}

func TestMTASTSFetchRefusesInternalHosts(t *testing.T) {
	c := NewMTASTSCache(false)
	if _, err := c.fetch(t.Context(), "https://127.0.0.1/.well-known/mta-sts.txt"); !errors.Is(err, netx.ErrForbiddenAddress) {
		t.Errorf("err %v, want ErrForbiddenAddress", err)
	}
	if _, err := NewMTASTSCache(true).fetch(t.Context(), "https://127.0.0.1:1/x"); !errors.Is(err, netx.ErrForbiddenPort) {
		t.Errorf("err %v, want ErrForbiddenPort", err)
	}
}
