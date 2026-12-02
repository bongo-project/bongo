// Command startupbench measures how a single-node server starts over many
// accounts: time to ready, open file descriptors, and how many per-user SQLite
// databases and search indexes were open at once. It is a measurement harness,
// not part of CI and not shipped.
//
// It builds a data directory through the real agent (accounts through the
// normal create path, a few delivered messages each), then starts the server
// again over that directory in three ways:
//
//	clean     the clean-shutdown marker is present: no rebuild
//	rebuild   the marker is removed: every derived index is rebuilt
//	backfill  every row is marked pending, then one full header and preview
//	          backfill pass runs over the managers with no pacing
//
// Usage:
//
//	go run ./scripts/startupbench -accounts 1500 -msgs 3
//
// Descriptors are counted from /dev/fd every 50 ms (macOS and Linux). Nothing
// here logs through the server's log components; results go to stdout.
package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/bcrypt"
	_ "modernc.org/sqlite"

	"github.com/bongo-project/bongo/internal/agent"
	"github.com/bongo-project/bongo/internal/auth"
	"github.com/bongo-project/bongo/internal/cluster"
	"github.com/bongo-project/bongo/internal/config"
	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func main() {
	accounts := flag.Int("accounts", 1500, "number of accounts to create")
	msgs := flag.Int("msgs", 3, "messages delivered to each account")
	dir := flag.String("dir", "", "data directory to build and use (default: a new temporary one)")
	reuse := flag.Bool("reuse", false, "use an existing data directory built by an earlier run; skip seeding")
	keep := flag.Bool("keep", false, "keep the temporary data directory (a directory given with -dir is never removed)")
	observe := flag.Duration("observe", 20*time.Second, "how long to keep sampling after the server reports ready")
	workers := flag.Int("seed-workers", 16, "concurrent account creations while seeding")
	capDBs := flag.Int("max-open-user-dbs", 0, "storage.max_open_user_dbs (0 = the default)")
	capIdx := flag.Int("max-open-search-indexes", 0, "storage.max_open_search_indexes (0 = the default)")
	phases := flag.String("phases", "clean,rebuild,backfill", "phases to run")
	probeDocs := flag.Int("fdprobe-docs", 1, "documents indexed per search index during -fdprobe")
	fdprobe := flag.Int("fdprobe", 0, "if > 0: only measure descriptors per open user database and search index over this many accounts, then exit")
	flag.Parse()

	if *fdprobe > 0 {
		if err := probeDescriptors(*fdprobe, *probeDocs); err != nil {
			fatal(err)
		}
		return
	}

	created := false
	if *dir == "" {
		d, err := os.MkdirTemp("", "startupbench-")
		if err != nil {
			fatal(err)
		}
		*dir = d
		created = true
	}
	if shouldRemoveDir(created, *keep) {
		defer os.RemoveAll(*dir)
	}

	fmt.Printf("go=%s os=%s/%s cpus=%d accounts=%d msgs=%d dir=%s\n",
		runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), *accounts, *msgs, *dir)

	b := &bench{dir: *dir, capDBs: *capDBs, capIdx: *capIdx, observe: *observe}
	if !*reuse {
		start := time.Now()
		if err := b.seed(*accounts, *msgs, *workers); err != nil {
			fatal(err)
		}
		fmt.Printf("seed: %d accounts, %d messages each, took %s\n", *accounts, *msgs, time.Since(start).Round(time.Second))
	}
	for _, p := range strings.Split(*phases, ",") {
		var err error
		switch strings.TrimSpace(p) {
		case "clean":
			err = b.startPhase("clean restart (marker present)", false)
		case "rebuild":
			err = b.startPhase("full rebuild (marker removed)", true)
		case "backfill":
			err = b.backfillPhase()
		case "":
		default:
			err = fmt.Errorf("unknown phase %q", p)
		}
		if err != nil {
			fatal(err)
		}
	}
}

// shouldRemoveDir reports whether the data directory is removed on exit: only
// one the harness created itself, and only without -keep. A directory the
// operator named with -dir is never deleted.
func shouldRemoveDir(created, keep bool) bool {
	return created && !keep
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "startupbench:", err)
	os.Exit(1)
}

type bench struct {
	dir     string
	capDBs  int
	capIdx  int
	observe time.Duration
}

func (b *bench) config() (*config.Config, error) {
	cfg := config.Defaults()
	cfg.Server.Role = "server"
	cfg.Web.SessionSecret = "startupbench-session-secret-0123456789abcdef"
	cfg.Storage.DataDir = b.dir
	if b.capDBs > 0 {
		cfg.Storage.MaxOpenUserDBs = b.capDBs
	}
	if b.capIdx > 0 {
		cfg.Storage.MaxOpenSearchIndexes = b.capIdx
	}
	ports, err := freePorts(11)
	if err != nil {
		return nil, err
	}
	cfg.Server.BindAddr = "127.0.0.1"
	cfg.Web.Port = ports[0]
	cfg.Server.ControlAddr = net.JoinHostPort("127.0.0.1", fmt.Sprint(ports[1]))
	cfg.SMTP.Port = ports[2]
	cfg.SMTP.SubmissionPort = ports[3]
	cfg.IMAP.Port = ports[4]
	cfg.IMAP.PortTLS = ports[5]
	cfg.POP3.Port = ports[6]
	cfg.POP3.PortTLS = ports[7]
	cfg.Cluster.Raft.Port = ports[8]
	cfg.Cluster.PeerPort = ports[9]
	cfg.SMTP.SubmissionsPort = ports[10]
	cfg.Cluster.Gossip.Port = 0
	return cfg, nil
}

func freePorts(n int) ([]int, error) {
	var ls []net.Listener
	var ports []int
	for range n {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		ls = append(ls, l)
		ports = append(ports, l.Addr().(*net.TCPAddr).Port)
	}
	for _, l := range ls {
		l.Close()
	}
	return ports, nil
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// run starts the agent and returns it once ready, with the time NewAgent and
// the wait for readiness took. stop shuts it down and waits.
func (b *bench) run() (a *agent.Agent, newDur, readyDur time.Duration, stop func() error, err error) {
	cfg, err := b.config()
	if err != nil {
		return nil, 0, 0, nil, err
	}
	t0 := time.Now()
	a, err = agent.NewAgent(cfg, quietLogger())
	if err != nil {
		return nil, 0, 0, nil, fmt.Errorf("NewAgent: %w", err)
	}
	newDur = time.Since(t0)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	for !a.Ready() {
		select {
		case err := <-done:
			cancel()
			return nil, 0, 0, nil, fmt.Errorf("Run exited before ready: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
		if time.Since(t0) > 30*time.Minute {
			cancel()
			return nil, 0, 0, nil, fmt.Errorf("not ready after 30 minutes")
		}
	}
	readyDur = time.Since(t0)
	stop = func() error {
		cancel()
		return <-done
	}
	return a, newDur, readyDur, stop, nil
}

func (b *bench) seed(accounts, msgs, workers int) error {
	auth.PasswordHashCost = bcrypt.MinCost // seeding only: the server is not measured on this
	a, _, _, stop, err := b.run()
	if err != nil {
		return err
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= accounts {
					return
				}
				if err := seedAccount(a, i, msgs); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		_ = stop()
		return err
	}
	return stop()
}

func seedAccount(a *agent.Agent, i, msgs int) error {
	email := fmt.Sprintf("user%05d@localhost", i)
	uid, err := auth.CreateUser(a, a.Metadata, email, fmt.Sprintf("User %d", i), "pass1234", false)
	if err != nil {
		return fmt.Errorf("creating %s: %w", email, err)
	}
	for m := range msgs {
		raw := fmt.Sprintf("From: sender@example.com\r\nTo: %s\r\nSubject: bench %d\r\nMessage-ID: <%d.%d@bench>\r\n\r\nbody of message %d for account %d\r\n", email, m, i, m, m, i)
		hash, err := a.Blobs.Put([]byte(raw))
		if err != nil {
			return err
		}
		meta := &bongov1.MailMeta{
			Guid:       fmt.Sprintf("%08x%08x", i, m),
			Subject:    fmt.Sprintf("bench %d", m),
			From:       "sender@example.com",
			To:         []string{email},
			ReceivedAt: int64(1700000000 + m),
			RawMessage: &bongov1.BlobRef{Hash: hash, Size: int64(len(raw))},
		}
		if err := store.DeliverMail(a, uid, "INBOX", meta, 0); err != nil {
			return fmt.Errorf("delivering to %s: %w", email, err)
		}
	}
	return nil
}

// fdCount returns the number of open descriptors of this process.
func fdCount() int {
	ents, err := os.ReadDir("/dev/fd")
	if err != nil {
		return -1
	}
	return len(ents)
}

type sampler struct {
	stop chan struct{}
	done chan struct{}
	peak atomic.Int64
	last atomic.Int64
}

func startSampler() *sampler {
	s := &sampler{stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(s.done)
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for {
			n := int64(fdCount())
			s.last.Store(n)
			if n > s.peak.Load() {
				s.peak.Store(n)
			}
			select {
			case <-s.stop:
				return
			case <-tick.C:
			}
		}
	}()
	return s
}

func (s *sampler) finish() (peak, steady int64) {
	close(s.stop)
	<-s.done
	return s.peak.Load(), s.last.Load()
}

func (b *bench) startPhase(name string, removeMarker bool) error {
	if removeMarker {
		err := os.Remove(filepath.Join(b.dir, cluster.DerivedIndexMarkerName))
		if err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	baseline := fdCount()
	s := startSampler()
	a, newDur, readyDur, stop, err := b.run()
	if err != nil {
		s.finish()
		return err
	}
	time.Sleep(b.observe)
	peak, steady := s.finish()
	report(name, baseline, newDur, readyDur, peak, steady, a)
	return stop()
}

func report(name string, baseline int, newDur, readyDur time.Duration, peak, steady int64, a *agent.Agent) {
	fmt.Printf("%s:\n", name)
	fmt.Printf("  NewAgent %s, ready after %s\n", newDur.Round(time.Millisecond), readyDur.Round(time.Millisecond))
	fmt.Printf("  open descriptors: baseline %d, peak %d, at end %d\n", baseline, peak, steady)
	fmt.Printf("  user SQLite: opens %d, peak open %d, open now %d\n", a.Metadata.OpenedTotal(), a.Metadata.PeakOpen(), a.Metadata.OpenCount())
	fmt.Printf("  search indexes: opens %d, peak open %d, open now %d\n", a.Search.OpenedTotal(), a.Search.PeakOpen(), a.Search.OpenCount())
}

// backfillPhase marks every row of every account pending, as an index built by
// an older version would leave it, then runs one full header and preview pass
// with no pacing over managers capped like the server's.
func (b *bench) backfillPhase() error {
	if err := b.markAllPending(); err != nil {
		return err
	}
	ps, err := store.NewPebbleStore(filepath.Join(b.dir, "pebble"))
	if err != nil {
		return fmt.Errorf("opening pebble (is the data directory in use?): %w", err)
	}
	defer ps.Close()
	blobs, err := store.NewBlobStore(b.dir)
	if err != nil {
		return err
	}
	var opts []store.MetadataManagerOption
	if b.capDBs > 0 {
		opts = append(opts, store.WithMaxOpen(b.capDBs))
	}
	mm, err := store.NewMetadataManager(b.dir, opts...)
	if err != nil {
		return err
	}
	defer mm.Close()

	baseline := fdCount()
	s := startSampler()
	t0 := time.Now()
	hb := cluster.NewHeaderBackfill(ps, blobs, mm, quietLogger())
	hb.SetPause(0)
	filledH := hb.RunPass(context.Background())
	pb := cluster.NewPreviewBackfill(ps, blobs, mm, quietLogger())
	pb.SetPause(0)
	filledP := pb.RunPass(context.Background())
	dur := time.Since(t0)
	peak, steady := s.finish()
	fmt.Printf("one full backfill pass (no pacing):\n")
	fmt.Printf("  header rows filled %d, preview rows filled %d, took %s\n", filledH, filledP, dur.Round(time.Millisecond))
	fmt.Printf("  open descriptors: baseline %d, peak %d, at end %d\n", baseline, peak, steady)
	fmt.Printf("  user SQLite: opens %d, peak open %d, open now %d\n", mm.OpenedTotal(), mm.PeakOpen(), mm.OpenCount())
	return nil
}

// markAllPending clears the derived header and preview columns of every user
// database, outside the server, one file at a time.
func (b *bench) markAllPending() error {
	files, err := filepath.Glob(filepath.Join(b.dir, "metadata", "users", "*", "*.db"))
	if err != nil {
		return err
	}
	for _, f := range files {
		db, err := sql.Open("sqlite", f+"?_pragma=busy_timeout(5000)")
		if err != nil {
			return err
		}
		_, err = db.Exec(`UPDATE maildocument SET to_me = NULL, headers_rev = NULL, preview = NULL`)
		cerr := db.Close()
		if err != nil {
			return fmt.Errorf("marking %s pending: %w", filepath.Base(f), err)
		}
		if cerr != nil {
			return cerr
		}
	}
	fmt.Printf("marked %d account databases pending\n", len(files))
	return nil
}

// probeDescriptors opens n user databases and n search indexes, uses each the
// way the server does (one write, one read), and prints the descriptors each
// held. The second figure repeats the read from four goroutines at once, which
// is when database/sql grows its idle connection pool.
func probeDescriptors(n, docs int) error {
	dir, err := os.MkdirTemp("", "fdprobe-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	mm, err := store.NewMetadataManager(dir, store.WithMaxOpen(n+1))
	if err != nil {
		return err
	}
	defer mm.Close()
	base := fdCount()
	for i := range n {
		u := fmt.Sprintf("probe%05d", i)
		if err := mm.IndexMail(u, "g1", "s", "f@example.com", 1, 10); err != nil {
			return err
		}
		if _, err := mm.QueryByTag(u, "x"); err != nil {
			return err
		}
	}
	seq := fdCount()
	for i := range n {
		u := fmt.Sprintf("probe%05d", i)
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = mm.QueryByTag(u, "x")
			}()
		}
		wg.Wait()
	}
	conc := fdCount()
	fmt.Printf("user SQLite database: %.2f descriptors each after one write and read, %.2f after four concurrent reads (%d databases, %d descriptors before)\n",
		float64(seq-base)/float64(n), float64(conc-base)/float64(n), n, base)

	sm, err := store.NewSearchManager(dir, store.WithMaxOpenIndexes(n+1))
	if err != nil {
		return err
	}
	defer sm.Close()
	base = fdCount()
	for i := range n {
		u := fmt.Sprintf("probe%05d", i)
		for d := range docs {
			if err := sm.IndexMail(u, fmt.Sprintf("g%d", d), "subject", "f@example.com", nil, "body text", int64(d), false, nil); err != nil {
				return err
			}
		}
		if _, err := sm.Search(u, "body", 5); err != nil {
			return err
		}
	}
	fmt.Printf("search index: %.2f descriptors each after %d documents and one search (%d indexes, %d descriptors before)\n",
		float64(fdCount()-base)/float64(n), docs, n, base)
	return nil
}
