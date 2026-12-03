//go:build unix

package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
)

// fetchProtocolsPass times the same two messages as the IMAP fetch pass over
// POP3 (RETR) and over the web (the message download of the mail UI), so a
// change to how blobs are stored is measured on every protocol that reads
// them. The figures land in the fetch section under pop3_small, pop3_large,
// web_small and web_large, where report-compare already gates fetch.*.p50_ms
// and fetch.*.p99_ms.
func (e *benchEnv) fetchProtocolsPass(ctx context.Context, a account, t fetchTargets, x *benchExtras) error {
	if err := e.fetchPOP3(ctx, a, x); err != nil {
		return err
	}
	return e.fetchWeb(ctx, a, t, x)
}

var benchFetchTargets = []struct {
	name string
	size int
}{{"small", benchSmallBytes}, {"large", benchLargeBytes}}

// fetchPOP3 finds the two messages by size and header (POP3 numbers messages
// by position, not by IMAP UID), then times RETR of each.
func (e *benchEnv) fetchPOP3(ctx context.Context, a account, x *benchExtras) error {
	dial := guardedDial(e.cfg, dialFor(e.cfg))
	d := newPOP3Dialer(fmt.Sprintf("127.0.0.1:%d", e.ports.POP3TLS), pop3TLSImplicit, true, dial, time.Minute)
	c, err := d.connect(ctx)
	if err != nil {
		return fmt.Errorf("pop3 fetch connect: %w", err)
	}
	defer c.Close()
	login := func(user, pass string) error {
		if _, err := c.cmd("USER %s", user); err != nil {
			return err
		}
		_, err := c.cmd("PASS %s", pass)
		return err
	}
	if err := login(a.email, a.pw.Reveal()); err != nil {
		return fmt.Errorf("pop3 fetch login: %w", err)
	}
	sizes, err := c.listSizes()
	if err != nil {
		return fmt.Errorf("pop3 fetch list: %w", err)
	}
	for _, m := range benchFetchTargets {
		n, err := c.findBenchMessage(sizes, m.name, m.size)
		if err != nil {
			return fmt.Errorf("pop3 fetch %s: %w", m.name, err)
		}
		var ms []float64
		for i := range benchFetchWarm + e.o.FetchCount {
			start := time.Now()
			if _, err := c.cmd("RETR %d", n); err != nil {
				return fmt.Errorf("pop3 fetch %s: %w", m.name, err)
			}
			got, err := io.Copy(io.Discard, c.tp.DotReader())
			if err != nil {
				return fmt.Errorf("pop3 fetch %s body: %w", m.name, err)
			}
			if int(got) < m.size*9/10 {
				return fmt.Errorf("pop3 fetch %s returned %d bytes, want about %d", m.name, got, m.size)
			}
			if i >= benchFetchWarm {
				ms = append(ms, millis(time.Since(start)))
			}
		}
		x.Fetch["pop3_"+m.name] = percentileFigures(ms)
	}
	_, _ = c.cmd("QUIT")
	return nil
}

// listSizes returns the size of every message by number.
func (c *pop3Conn) listSizes() (map[int]int, error) {
	if _, err := c.cmd("LIST"); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(c.tp.DotReader())
	if err != nil {
		return nil, err
	}
	sizes := map[int]int{}
	for _, l := range strings.Split(string(data), "\n") {
		var n, size int
		if _, err := fmt.Sscanf(strings.TrimSpace(l), "%d %d", &n, &size); err == nil {
			sizes[n] = size
		}
	}
	return sizes, nil
}

// findBenchMessage returns the number of the message of about size bytes whose
// X-Bench-Fetch header is kind.
func (c *pop3Conn) findBenchMessage(sizes map[int]int, kind string, size int) (int, error) {
	for n, s := range sizes {
		if s < size*99/100 || s > size*101/100 {
			continue
		}
		if _, err := c.cmd("TOP %d 0", n); err != nil {
			return 0, err
		}
		hdr, err := io.ReadAll(c.tp.DotReader())
		if err != nil {
			return 0, err
		}
		if strings.Contains(string(hdr), "X-Bench-Fetch: "+kind) {
			return n, nil
		}
	}
	return 0, fmt.Errorf("no message of about %d bytes with X-Bench-Fetch: %s", size, kind)
}

// fetchWeb signs in to the web interface and times the download of each
// message (GET /mail/INBOX/{uid}/export), which reads the raw message from the
// blob store.
func (e *benchEnv) fetchWeb(ctx context.Context, a account, t fetchTargets, x *benchExtras) error {
	dial := guardedDial(e.cfg, dialFor(e.cfg))
	hc, _ := newHTTPClient(dial, true, time.Minute, nil)
	jar, err := cookiejar.New(nil)
	if err != nil {
		return fmt.Errorf("web fetch cookie jar: %w", err)
	}
	hc.Jar = jar
	base := fmt.Sprintf("https://127.0.0.1:%d", e.ports.Web)

	form := url.Values{"email": {a.email}, "password": {a.pw.Reveal()}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/login", strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("web fetch login: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", base)
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("web fetch login: %w", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther && resp.StatusCode != http.StatusFound {
		return fmt.Errorf("web fetch login answered %d, want a redirect", resp.StatusCode)
	}

	for _, m := range []struct {
		name string
		uid  imap.UID
		size int
	}{{"small", t.Small, benchSmallBytes}, {"large", t.Large, benchLargeBytes}} {
		u := fmt.Sprintf("%s/mail/INBOX/%d/export", base, m.uid)
		var ms []float64
		for i := range benchFetchWarm + e.o.FetchCount {
			start := time.Now()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
			if err != nil {
				return fmt.Errorf("web fetch %s: %w", m.name, err)
			}
			resp, err := hc.Do(req)
			if err != nil {
				return fmt.Errorf("web fetch %s: %w", m.name, err)
			}
			got, err := io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				return fmt.Errorf("web fetch %s body: %w", m.name, err)
			}
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("web fetch %s answered %d", m.name, resp.StatusCode)
			}
			if int(got) < m.size*9/10 {
				return fmt.Errorf("web fetch %s returned %d bytes, want about %d", m.name, got, m.size)
			}
			if i >= benchFetchWarm {
				ms = append(ms, millis(time.Since(start)))
			}
		}
		x.Fetch["web_"+m.name] = percentileFigures(ms)
	}
	return nil
}
