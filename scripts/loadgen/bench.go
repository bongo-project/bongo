//go:build unix

package main

import (
	"context"
	crand "crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

func init() {
	commands["bench"] = runBench
}

const (
	exitBenchDisagree = 5
	benchStopTimeout  = 2 * time.Minute
	// benchLeadIn is the fixed time the clients and the probe run before the
	// SMTP load starts, the same in every run.
	benchLeadIn = 3 * time.Second
	// The extra messages the fetch pass reads, at known sizes.
	benchSmallBytes = 4 << 10
	benchLargeBytes = 1 << 20
	benchFetchWarm  = 10
	// benchFetchBlocks is how many blocks of --bench-fetch-count fetches the
	// fetch pass times per message size; each figure is the median of the
	// blocks' figures (blockPercentileFigures).
	benchFetchBlocks = 5
)

// benchEnv is what every step of one benchmark shares.
type benchEnv struct {
	cfg     Config
	o       benchOptions
	spec    PlanSpec
	domain  string
	dir     string
	ports   benchPorts
	secret  string
	cert    string
	key     string
	state   string
	accts   []account
	rcpts   []string
	probeIx int
	fetchIx int
	stdout  io.Writer
	stderr  io.Writer
	note    func(string)
}

// benchRun is one run's record in the report.
type benchRun struct {
	Index       int                `json:"index"`
	Valid       bool               `json:"valid"`
	Figures     map[string]any     `json:"figures"`
	NotMeasured map[string]string  `json:"not_measured,omitempty"`
	Notes       []string           `json:"notes,omitempty"`
	SMTPExit    int                `json:"smtp_exit"`
	DrainedIn   float64            `json:"drain_seconds"`
	flat        map[string]float64 `json:"-"`
}

type benchMeta struct {
	Label           string            `json:"version"`
	Commit          string            `json:"commit,omitempty"`
	MachineType     string            `json:"machine_type,omitempty"`
	DiskType        string            `json:"disk_type,omitempty"`
	CPUs            int               `json:"cpus"`
	GOOS            string            `json:"goos"`
	GOARCH          string            `json:"goarch"`
	FileSystem      string            `json:"file_system,omitempty"`
	Users           int               `json:"users"`
	MessagesPerUser int               `json:"messages_per_user"`
	Seed            string            `json:"seed"`
	SizeMix         string            `json:"size_mix"`
	Runs            int               `json:"runs"`
	DurationSeconds float64           `json:"load_seconds"`
	Rate            float64           `json:"offered_rate"`
	Sources         map[string]string `json:"metric_sources"`
	Aggregate       string            `json:"aggregate"`
	Notes           []string          `json:"notes,omitempty"`
}

type benchDoc struct {
	Generated time.Time         `json:"generated"`
	Meta      benchMeta         `json:"meta"`
	Valid     bool              `json:"valid"`
	Runs      []benchRun        `json:"runs"`
	Figures   map[string]any    `json:"figures"`
	Partial   []string          `json:"figures_missing_in_some_runs,omitempty"`
	Agreement benchAgreement    `json:"agreement"`
	NotMeas   map[string]string `json:"not_measured,omitempty"`
}

func runBench(cfg Config, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	_, code := benchMain(ctx, cfg, stdout, stderr)
	return code
}

func refuse(stderr io.Writer, format string, a ...any) int {
	fmt.Fprintf(stderr, "loadgen: refused: "+format+"\n", a...)
	return exitRefuse
}

func benchMain(ctx context.Context, cfg Config, stdout, stderr io.Writer) (*benchDoc, int) {
	o := cfg.Bench
	switch {
	case o.Bin == "":
		return nil, refuse(stderr, "--bench-bongo-bin is required")
	case o.Dir == "":
		return nil, refuse(stderr, "--bench-dir is required")
	case o.Label == "":
		return nil, refuse(stderr, "--bench-label is required: a report with no version cannot be compared")
	case o.Runs < 1 || o.Runs > 10:
		return nil, refuse(stderr, "--bench-runs must be between 1 and 10")
	case o.Duration < 5*time.Second || o.Duration > time.Hour:
		return nil, refuse(stderr, "--bench-duration must be between 5s and 1h")
	case o.Rate <= 0 || o.Workers < 1 || o.FetchCount < 10 || o.IMAPActive < 0 || o.DAV < 0:
		return nil, refuse(stderr, "--bench-rate, --bench-smtp-workers, --bench-fetch-count, --bench-imap-active and --bench-dav need positive values (fetch count at least 10)")
	case o.CostMessages < 0 || o.CostRecipients < 1:
		return nil, refuse(stderr, "--bench-cost-messages must not be negative and --bench-cost-recipients must be at least 1")
	case o.Threshold < 0 || o.Settle < 0:
		return nil, refuse(stderr, "--bench-threshold and --bench-settle must not be negative")
	}
	if err := o.Rule.check(); err != nil {
		return nil, refuse(stderr, "%v", err)
	}
	domain, err := checkTestDomain(cfg.TestDomain)
	if err != nil {
		return nil, refuse(stderr, "%v", err)
	}
	spec, err := newPlanSpec(domain, cfg.Seed)
	if err != nil {
		return nil, refuse(stderr, "%v", err)
	}
	if spec.Users < 4 {
		return nil, refuse(stderr, "--users must be at least 4: the probe and the fetch pass each need an account of their own")
	}
	if o.CostRecipients > spec.Users-2 {
		return nil, refuse(stderr, "--bench-cost-recipients %d needs that many seeded accounts besides the probe and the fetch account; --users is %d", o.CostRecipients, spec.Users)
	}
	if spec.needsIMAP() {
		return nil, refuse(stderr, "--folder-mix must be INBOX only: the benchmark delivers over SMTP")
	}
	bin, err := filepath.Abs(o.Bin)
	if err != nil {
		return nil, refuse(stderr, "--bench-bongo-bin: %v", err)
	}
	if st, err := os.Stat(bin); err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0o111 == 0 {
		return nil, refuse(stderr, "--bench-bongo-bin %s is not an executable file", o.Bin)
	}
	switch o.CompressBlobs {
	case "", "on", "off":
	default:
		return nil, refuse(stderr, "--bench-compress-blobs must be on, off or empty, not %q", o.CompressBlobs)
	}
	if err := refuseInsideRepo(o.Dir); err != nil {
		return nil, refuse(stderr, "%v", err)
	}
	dir, err := filepath.Abs(o.Dir)
	if err != nil {
		return nil, refuse(stderr, "--bench-dir: %v", err)
	}
	if ents, err := os.ReadDir(dir); err == nil && len(ents) > 0 {
		return nil, refuse(stderr, "--bench-dir %s is not empty: a benchmark starts from nothing", o.Dir)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fmt.Fprintf(stderr, "loadgen: bench: %v\n", err)
		return nil, exitFail
	}
	o.Bin = bin

	e := &benchEnv{cfg: cfg, o: o, spec: spec, domain: domain, dir: dir, stdout: stdout, stderr: stderr}
	e.note = func(s string) { fmt.Fprintf(stdout, "bench: %s\n", s) }
	doc, code, err := e.run(ctx)
	if err != nil {
		// The scratch directory stays: the server logs say what went wrong.
		fmt.Fprintf(stderr, "loadgen: bench: %v (scratch directory kept: %s)\n", err, dir)
		return nil, exitFail
	}
	if !o.Keep {
		_ = os.RemoveAll(dir)
	}
	return doc, code
}

func (e *benchEnv) sub(name string, args ...string) (Config, error) {
	argv := []string{"--test-domain", e.domain}
	for _, t := range e.cfg.Allow {
		argv = append(argv, "--target-allow", t.String())
	}
	argv = append(argv, args...)
	var c Config
	fs := newFlagSet(name, &c, io.Discard)
	if err := fs.Parse(argv); err != nil {
		return Config{}, fmt.Errorf("%s flags: %w", name, err)
	}
	if err := Validate(c); err != nil {
		return Config{}, fmt.Errorf("%s: %w", name, err)
	}
	return c, nil
}

func (e *benchEnv) addr(port int) string { return fmt.Sprintf("127.0.0.1:%d", port) }

// hclOptions maps the flags that change the server configuration.
func (e *benchEnv) hclOptions() benchHCLOptions {
	o := benchHCLOptions{POP3: e.o.FetchProtocols}
	switch e.o.CompressBlobs {
	case "on":
		o.CompressBlobs = "true"
	case "off":
		o.CompressBlobs = "false"
	}
	return o
}

func (e *benchEnv) hclPath(runDir string) string { return filepath.Join(runDir, "bongo.hcl") }

// writeConfig writes the server configuration for a data directory.
func (e *benchEnv) writeConfig(runDir, dataDir string) error {
	return os.WriteFile(e.hclPath(runDir), []byte(benchHCL(dataDir, e.cert, e.key, e.ports, e.hclOptions())), 0o600)
}

func (e *benchEnv) start(runDir string) (*benchServer, error) {
	if err := checkPortsFree(e.ports); err != nil {
		return nil, err
	}
	return startServer(e.o.Bin, e.hclPath(runDir), e.secret, filepath.Join(runDir, "server.log"))
}

func (e *benchEnv) run(ctx context.Context) (*benchDoc, int, error) {
	var err error
	e.cert, e.key, err = writeBenchCert(e.dir)
	if err != nil {
		return nil, 0, err
	}
	raw := make([]byte, 32)
	if _, err := io.ReadFull(crand.Reader, raw); err != nil {
		return nil, 0, fmt.Errorf("secret: %w", err)
	}
	e.secret = base64.StdEncoding.EncodeToString(raw)
	secretFile := filepath.Join(e.dir, "session-secret")
	if err := os.WriteFile(secretFile, []byte(e.secret+"\n"), 0o600); err != nil {
		return nil, 0, fmt.Errorf("write secret: %w", err)
	}
	if e.ports, err = pickPorts(); err != nil {
		return nil, 0, err
	}
	e.state = filepath.Join(e.dir, "seed.state")

	rawBytes, msgs, err := e.seed(ctx, secretFile)
	if err != nil {
		return nil, 0, err
	}

	fsType, _, _, _ := fsInfo(e.dir)
	doc := &benchDoc{Generated: time.Now().UTC(), Valid: true}
	doc.Meta = benchMeta{
		Label: e.o.Label, Commit: e.o.Commit, MachineType: cpuModel(), DiskType: "local disk, type not detected", CPUs: runtime.NumCPU(),
		GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, FileSystem: fsType,
		Users: e.spec.Users, MessagesPerUser: e.spec.MPU, Seed: fmt.Sprint(e.spec.Seed), SizeMix: e.cfg.Seed.SizeMix,
		Runs: e.o.Runs, DurationSeconds: e.o.Duration.Seconds(), Rate: e.o.Rate,
		Sources:   map[string]string{},
		Aggregate: fmt.Sprintf("the median of %d run(s); with two runs, their mean", e.o.Runs),
	}
	var flats []map[string]float64
	for i := 1; i <= e.o.Runs; i++ {
		e.note(fmt.Sprintf("run %d of %d", i, e.o.Runs))
		r, err := e.once(ctx, i, rawBytes, msgs, doc.Meta.Sources)
		if err != nil {
			return nil, 0, fmt.Errorf("run %d: %w", i, err)
		}
		doc.Runs = append(doc.Runs, *r)
		flats = append(flats, r.flat)
		if !r.Valid {
			doc.Valid = false
		}
	}
	med, partial := medianFlat(flats)
	doc.Figures = nestFlat(med)
	doc.Partial = partial
	doc.Agreement = checkAgreement(flats, e.o.Threshold, e.o.Rule)
	doc.NotMeas = map[string]string{}
	for _, r := range doc.Runs {
		for k, v := range r.NotMeasured {
			doc.NotMeas[k] = v
		}
	}
	if len(doc.NotMeas) == 0 {
		doc.NotMeas = nil
	}
	if err := writeBenchReport(e.o.Out, doc); err != nil {
		return nil, 0, err
	}
	fmt.Fprintf(e.stdout, "bench: %s\nbench: report %s\n", doc.Agreement.Summary, e.o.Out)
	switch {
	case !doc.Valid:
		fmt.Fprintln(e.stderr, "loadgen: bench: a run was invalid (the generator saturated); the figures describe the generator, not the server")
		return doc, 3, nil
	case !doc.Agreement.RunsAgree:
		return doc, exitBenchDisagree, nil
	}
	return doc, exitOK, nil
}

// seed starts the server on empty data, creates the accounts and mail by the
// plan, appends the two fetch-pass messages, waits for the server to settle,
// stops it cleanly and keeps the bytes. It returns the raw mail bytes and the
// message count the data holds.
func (e *benchEnv) seed(ctx context.Context, secretFile string) (rawBytes, msgs int64, err error) {
	seedDir := filepath.Join(e.dir, "seed")
	if err := os.MkdirAll(seedDir, 0o700); err != nil {
		return 0, 0, fmt.Errorf("seed directory: %w", err)
	}
	if err := e.writeConfig(seedDir, filepath.Join(seedDir, "data")); err != nil {
		return 0, 0, err
	}
	e.note("seeding " + fmt.Sprint(e.spec.Users*e.spec.MPU) + " messages")
	srv, err := e.start(seedDir)
	if err != nil {
		return 0, 0, err
	}
	defer srv.kill()
	pr := newBenchProbe(e.cfg, e.ports)
	if _, err := pr.waitReady(ctx, srv, time.Now(), e.o.ReadyTimeout); err != nil {
		return 0, 0, fmt.Errorf("seed server: %w", err)
	}
	// The leader hosts the test domain a moment after it is elected.
	time.Sleep(2 * time.Second)

	c, err := e.sub("seed",
		"--users", fmt.Sprint(e.spec.Users), "--messages-per-user", fmt.Sprint(e.spec.MPU),
		"--seed", fmt.Sprint(e.spec.Seed), "--size-mix", e.cfg.Seed.SizeMix, "--folder-mix", e.cfg.Seed.FolderMix,
		"--dedup-share", fmt.Sprint(e.cfg.Seed.DedupShare), "--dedup-min-size", fmt.Sprint(e.cfg.Seed.DedupMin),
		"--attachment-pool", fmt.Sprint(e.cfg.Seed.PoolSize), "--body-text", e.cfg.Seed.BodyText,
		"--control-addr", e.addr(e.ports.Control), "--smtp-addr", e.addr(e.ports.SMTP),
		"--state-file", e.state, "--session-secret-file", secretFile)
	if err != nil {
		return 0, 0, err
	}
	if code := commands["seed"](c, io.Discard, e.stderr); code != exitOK {
		return 0, 0, fmt.Errorf("seed failed (exit %d)", code)
	}
	e.accts, err = loadSeedAccounts(e.state, e.domain)
	if err != nil {
		return 0, 0, err
	}
	if len(e.accts) != e.spec.Users {
		return 0, 0, fmt.Errorf("seed created %d of %d accounts", len(e.accts), e.spec.Users)
	}
	e.probeIx, e.fetchIx = len(e.accts)-1, len(e.accts)-2
	for i, a := range e.accts {
		if i != e.probeIx && i != e.fetchIx {
			e.rcpts = append(e.rcpts, a.email)
		}
	}
	if err := e.appendFetchMessages(ctx, pr); err != nil {
		return 0, 0, err
	}
	_, timedOut, err := pr.waitDrained(ctx, filepath.Join(seedDir, "data"), 250*time.Millisecond, 8, e.o.DrainTimeout)
	if err != nil {
		return 0, 0, fmt.Errorf("seed drain: %w", err)
	}
	if timedOut {
		return 0, 0, errors.New("the seeded mail was not delivered and indexed within --bench-drain-timeout")
	}
	time.Sleep(e.o.Settle)
	if err := srv.stop(benchStopTimeout); err != nil {
		return 0, 0, err
	}
	rawBytes = plannedRawBytes(e.spec) + benchSmallBytes + benchLargeBytes
	msgs = int64(e.spec.Users*e.spec.MPU) + 2
	return rawBytes, msgs, nil
}

// fetchTargets are the UIDs of the two known messages in the fetch account.
type fetchTargets struct {
	Small, Large imap.UID
}

func benchMessage(kind string, size int, domain string) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "From: bench@%s\r\nTo: fetch@%s\r\nSubject: bench fetch %s\r\nMessage-ID: <bench-fetch-%s@%s>\r\nX-Bench-Fetch: %s\r\nDate: Mon, 01 Jan 2026 00:00:00 +0000\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n",
		domain, domain, kind, kind, domain, kind)
	line := 0
	for b.Len() < size {
		fmt.Fprintf(&b, "bench fetch %s line %06d abcdefghijklmnopqrstuvwxyz 0123456789\r\n", kind, line)
		line++
	}
	return []byte(b.String()[:size])
}

// appendFetchMessages adds the small and the large message to the fetch
// account's INBOX and records where they landed.
func (e *benchEnv) appendFetchMessages(ctx context.Context, pr *benchProbe) error {
	a := e.accts[e.fetchIx]
	c, err := pr.imap.connect(ctx)
	if err != nil {
		return fmt.Errorf("fetch account connect: %s", classNames[classifyIMAP(err, false)])
	}
	defer c.Close()
	step := func(fn func() error) error { return imapBound(ctx, c, 2*time.Minute, fn) }
	if err := step(func() error { return c.Login(a.email, a.pw.Reveal()).Wait() }); err != nil {
		return fmt.Errorf("fetch account login: %s", classNames[classifyIMAP(err, true)])
	}
	for _, m := range []struct {
		kind string
		size int
	}{{"small", benchSmallBytes}, {"large", benchLargeBytes}} {
		raw := benchMessage(m.kind, m.size, e.domain)
		err := step(func() error {
			cmd := c.Append("INBOX", int64(len(raw)), nil)
			if _, err := cmd.Write(raw); err != nil {
				_ = cmd.Close()
				return err
			}
			if err := cmd.Close(); err != nil {
				return err
			}
			_, err := cmd.Wait()
			return err
		})
		if err != nil {
			return fmt.Errorf("append %s message: %s", m.kind, classNames[classifyIMAP(err, false)])
		}
	}
	uids, err := e.findFetchTargets(ctx, c)
	if err != nil {
		return err
	}
	data, _ := json.Marshal(uids)
	return os.WriteFile(filepath.Join(e.dir, "fetch-targets.json"), data, 0o600)
}

// findFetchTargets looks the two messages up by their header, so the UIDs do
// not depend on what the server answers to APPEND.
func (e *benchEnv) findFetchTargets(ctx context.Context, c *imapclient.Client) (fetchTargets, error) {
	var t fetchTargets
	for _, k := range []struct {
		kind string
		into *imap.UID
	}{{"small", &t.Small}, {"large", &t.Large}} {
		var data *imap.SearchData
		err := imapBound(ctx, c, time.Minute, func() error {
			if _, err := c.Select("INBOX", &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
				return err
			}
			var e error
			data, e = c.UIDSearch(&imap.SearchCriteria{
				Header: []imap.SearchCriteriaHeaderField{{Key: "X-Bench-Fetch", Value: k.kind}},
			}, nil).Wait()
			return e
		})
		if err != nil {
			return t, fmt.Errorf("find the %s message: %s", k.kind, classNames[classifyIMAP(err, false)])
		}
		uids := data.AllUIDs()
		if len(uids) != 1 {
			return t, fmt.Errorf("found %d %s messages, want 1", len(uids), k.kind)
		}
		*k.into = uids[0]
	}
	return t, nil
}

func writeBenchReport(path string, doc *benchDoc) error {
	if err := writeSummaryFile(path, doc); err != nil {
		return err
	}
	md := strings.TrimSuffix(path, filepath.Ext(path)) + ".md"
	var b strings.Builder
	doc.writeMarkdown(&b)
	return writeFileAtomic(md, []byte(b.String()))
}
