package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/bongo-project/bongo/internal/cluster"
	"github.com/bongo-project/bongo/internal/version"
)

// The storage subcommand measures where the disk goes. It drives the bulk
// loader (same plan, same writes through the FSM's own apply code, so the
// layout is the server role's: pebble/, blobs/, metadata/, search/) into a
// fresh scratch directory per shape, then walks and classifies each directory.
// A running dev node is not used: the dev role keeps its Raft log in a
// temporary directory and its snapshots in memory, so its layout is not the
// one a server has, and SMTP delivery could not load a hundred thousand
// messages in reasonable time. Nothing under internal/ is changed.
//
// Shapes. baseline is a node with no accounts; empty has accounts and no mail;
// small has many accounts with few messages; large has few accounts with many.
// The fixed cost of an account is (empty - baseline) / accounts, and the cost
// of a message is what is left of a shape after the baseline and every
// account's fixed cost.

func init() {
	commands["storage"] = runStorage
	subcommandFlags["storage"] = addStorageFlags
}

const (
	scaleQuick = "quick"
	scaleFull  = "full"
)

type storageOptions struct {
	Scale         string
	SmallUsers    int
	SmallMessages int
	LargeUsers    int
	LargeMessages int
	EmptyUsers    int
	SingleUsers   int
	WorkDir       string
	Out           string
	Summary       string
	Machine       string
	Filesystem    string
	BleveUsers    int
	BlevePerMsg   int
	Workers       int
	Keep          bool
	// CompressBlobs loads blobs compressed, as storage.compress_blobs does.
	CompressBlobs bool
}

// defaultStorageWorkers is the worker count the recorded runs used. More
// workers make SQLITE_BUSY retries likelier on the large shape and raise the
// memory the load needs; one large-shape run at 8 workers was killed.
const defaultStorageWorkers = 4

// emptyShapeWorkers bounds the workers that create accounts with no mail.
const emptyShapeWorkers = 2

// unsetShape marks a shape flag the user did not give, so the scale decides.
const unsetShape = -1

func addStorageFlags(fs *flag.FlagSet, cfg *Config) {
	addPlanFlags(fs, &cfg.Seed)
	// The shapes decide the users and messages, so the plan's own counts are
	// refused when given; the sentinel tells a given value from the default.
	cfg.Seed.Users, cfg.Seed.MessagesPerUser = unsetShape, unsetShape
	fs.Lookup("users").DefValue = "not accepted: use the --storage-*-users flags"
	fs.Lookup("messages-per-user").DefValue = "not accepted: use the --storage-*-messages flags"
	// Synthetic words, not random letters, so the term dictionary and the
	// compression ratio are nearer to real mail.
	cfg.Seed.BodyText = bodyTextWords
	fs.Lookup("body-text").DefValue = bodyTextWords

	o := &cfg.Storage
	fs.StringVar(&o.Scale, "storage-scale", scaleQuick, "quick (200x10 small, 5x200 large, 100 empty, 100x1 single) or full (5000x10 small, 50x2000 large, 1000 empty, 1000x1 single)")
	fs.IntVar(&o.SmallUsers, "storage-small-users", unsetShape, "accounts in the many-small-accounts shape (default from the scale)")
	fs.IntVar(&o.SmallMessages, "storage-small-messages", unsetShape, "messages per account in the many-small-accounts shape (default from the scale)")
	fs.IntVar(&o.LargeUsers, "storage-large-users", unsetShape, "accounts in the few-large-accounts shape (default from the scale)")
	fs.IntVar(&o.LargeMessages, "storage-large-messages", unsetShape, "messages per account in the few-large-accounts shape (default from the scale)")
	fs.IntVar(&o.EmptyUsers, "storage-empty-users", unsetShape, "accounts with no mail in the empty shape (default from the scale)")
	fs.IntVar(&o.SingleUsers, "storage-single-users", unsetShape, "accounts with exactly one message in the single-message shape, which shows what an account's first message costs (default from the scale)")
	fs.StringVar(&o.WorkDir, "storage-work-dir", "", "absolute path of the scratch directory; must be absent or empty (default: a new temporary directory). Removed at the end unless --storage-keep")
	fs.StringVar(&o.Out, "storage-out", "", "write the machine-readable report (JSON) to this file")
	fs.StringVar(&o.Summary, "storage-summary", "", "write the human summary to this file (default: standard output)")
	fs.StringVar(&o.Machine, "storage-machine", "", "machine description recorded in the report (default: the CPU model)")
	fs.StringVar(&o.Filesystem, "storage-filesystem", "", "file system recorded in the report (default: detected)")
	fs.IntVar(&o.BleveUsers, "storage-bleve-users", 2, "accounts of the large shape whose documents feed the Bleve comparison (0 skips it)")
	fs.IntVar(&o.BlevePerMsg, "storage-bleve-per-message-docs", 300, "documents indexed one at a time in the Bleve comparison, as the server does")
	fs.IntVar(&o.Workers, "storage-workers", defaultStorageWorkers, "accounts loaded at once, at most 128; a load that fails with SQLITE_BUSY is repeated with half as many")
	fs.BoolVar(&o.CompressBlobs, "storage-compress-blobs", false, "load blobs zstd-compressed, as a server with storage.compress_blobs on stores them; the report then shows the saving the store really has next to the estimate")
	fs.BoolVar(&o.Keep, "storage-keep", false, "keep the scratch directory (it holds the generated passwords' state files)")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), storageHelp)
		fs.PrintDefaults()
	}
}

const storageHelp = `usage: loadgen storage --target-allow H:P --test-domain D [--storage-scale quick|full] [--storage-out FILE] [flags]

Measures where the disk goes. Loads four fresh scratch data directories with
the bulk loader (a node with no accounts, accounts with no mail, many small
accounts, few large accounts), walks each, and reports bytes, files and inodes
per component: blobs, Pebble, the per-user SQLite files (with and without WAL),
the per-user Bleve indexes, the spool and the Raft log. It also estimates what
compression of the blobs would save and compares Bleve mappings (current, body
Store off, term vectors off, and both with the subject too).

Nothing is sent over a network, but the safety layer still applies, so
--target-allow and --test-domain are required. The server is not touched and
nothing in internal/ changes. Plan flags are those of "loadgen seed"; the
number of accounts and messages come from the shape flags instead, and
--users and --messages-per-user are refused. The body text defaults to words.

Run "make storage-report" for the quick scale. The full scale writes several
gigabytes and takes a long time. Figures from macOS (APFS) are not Linux
figures; record the machine and file system with every result.

`

// shapeSpecs resolves the four shapes from the scale and the overrides.
func shapeSpecs(o storageOptions) ([]shapeSpec, error) {
	var small, large, empty, single shapeSpec
	switch o.Scale {
	case scaleQuick:
		small = shapeSpec{"small", 200, 10}
		large = shapeSpec{"large", 5, 200}
		empty = shapeSpec{"empty", 100, 0}
		single = shapeSpec{"single", 100, 1}
	case scaleFull:
		small = shapeSpec{"small", 5000, 10}
		large = shapeSpec{"large", 50, 2000}
		empty = shapeSpec{"empty", 1000, 0}
		single = shapeSpec{"single", 1000, 1}
	default:
		return nil, fmt.Errorf("--storage-scale must be %s or %s, not %q", scaleQuick, scaleFull, o.Scale)
	}
	set := func(dst *int, v int, name string) error {
		if v == unsetShape {
			return nil
		}
		if v < 0 {
			return fmt.Errorf("--%s must not be negative", name)
		}
		*dst = v
		return nil
	}
	for _, s := range []struct {
		dst  *int
		v    int
		name string
	}{
		{&small.Users, o.SmallUsers, "storage-small-users"}, {&small.MessagesPerUser, o.SmallMessages, "storage-small-messages"},
		{&large.Users, o.LargeUsers, "storage-large-users"}, {&large.MessagesPerUser, o.LargeMessages, "storage-large-messages"},
		{&empty.Users, o.EmptyUsers, "storage-empty-users"}, {&single.Users, o.SingleUsers, "storage-single-users"},
	} {
		if err := set(s.dst, s.v, s.name); err != nil {
			return nil, err
		}
	}
	for _, s := range []shapeSpec{small, large, empty, single} {
		if s.Users < 1 {
			return nil, fmt.Errorf("the %s shape needs at least one account", s.Name)
		}
	}
	if small.MessagesPerUser < 1 || large.MessagesPerUser < 1 {
		return nil, errors.New("the small and large shapes need at least one message per account")
	}
	return []shapeSpec{{"baseline", 0, 0}, empty, single, small, large}, nil
}

// validateWorkDir refuses a scratch directory that is relative, a symlink, the
// root or not empty.
func validateWorkDir(dir string) error {
	if dir == "" {
		return errors.New("--storage-work-dir is empty")
	}
	if err := validateDataDir(dir); err != nil {
		return errors.New(strings.ReplaceAll(err.Error(), "--bulk-data-dir", "--storage-work-dir"))
	}
	return nil
}

// plannedRawBytes sums the planned message sizes of a spec, which is what the
// load will write before overhead.
func plannedRawBytes(spec PlanSpec) int64 {
	var n int64
	for i := range spec.Users {
		for _, m := range spec.PlanUser(i).Messages {
			n += int64(m.Size)
		}
	}
	return n
}

// diskFactor is how many times the planned raw mail the run must have free. The
// default plan measured 6.6 to 7.9 times raw on disk (the Bleve index of its
// text-heavy messages dominates), so ten leaves room for the scratch copies.
const diskFactor = 10

// diskNeeded is the free space the run refuses to start below: diskFactor times the
// planned raw mail of the biggest shape (or of all of them with --storage-keep).
// The blobs, the indexes and the scratch copies together stay under that.
func diskNeeded(raws []int64, keep bool) int64 {
	var biggest, sum int64
	for _, r := range raws {
		biggest = max(biggest, r)
		sum += r
	}
	if keep {
		return diskFactor * sum
	}
	return diskFactor * biggest
}

// nearestExisting returns path or the closest ancestor that exists.
func nearestExisting(path string) string {
	for {
		if _, err := os.Lstat(path); err == nil {
			return path
		}
		parent := filepath.Dir(path)
		if parent == path {
			return path
		}
		path = parent
	}
}

func runStorage(cfg Config, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return storageMain(ctx, cfg, stdout, stderr)
}

func storageMain(ctx context.Context, cfg Config, stdout, stderr io.Writer) int {
	o := cfg.Storage
	refuse := func(err error) int {
		fmt.Fprintf(stderr, "loadgen: storage: %v\n", err)
		return exitRefuse
	}
	if cfg.Seed.Users != unsetShape || cfg.Seed.MessagesPerUser != unsetShape {
		return refuse(errors.New("--users and --messages-per-user are not accepted: the shapes set them; use --storage-scale and the --storage-*-users and --storage-*-messages flags"))
	}
	domain, err := checkTestDomain(cfg.TestDomain)
	if err != nil {
		return refuse(err)
	}
	if o.Workers < 1 || o.Workers > 128 {
		return refuse(errors.New("--storage-workers must be between 1 and 128"))
	}
	if o.BleveUsers < 0 || o.BlevePerMsg < 0 {
		return refuse(errors.New("--storage-bleve-users and --storage-bleve-per-message-docs must not be negative"))
	}
	shapes, err := shapeSpecs(o)
	if err != nil {
		return refuse(err)
	}
	workDir := o.WorkDir
	if workDir == "" {
		if workDir, err = os.MkdirTemp("", "bongo-storage-"); err != nil {
			return refuse(fmt.Errorf("create scratch directory: %w", err))
		}
	} else {
		if err := validateWorkDir(workDir); err != nil {
			return refuse(err)
		}
		if err := os.MkdirAll(workDir, 0o700); err != nil {
			return refuse(fmt.Errorf("create scratch directory: %w", err))
		}
	}
	if !o.Keep {
		defer os.RemoveAll(workDir)
	} else {
		fmt.Fprintf(stderr, "storage: keeping %s (state files hold generated passwords)\n", workDir)
	}

	run := &storageRun{cfg: cfg, domain: domain, workDir: workDir, progress: stderr}
	specs := map[string]PlanSpec{}
	var raws []int64
	for _, sh := range shapes {
		if sh.Users == 0 {
			continue
		}
		so := cfg.Seed
		so.Users, so.MessagesPerUser = sh.Users, sh.MessagesPerUser
		spec, err := newPlanSpec(domain, so)
		if err != nil {
			return refuse(err)
		}
		if err := checkAddress(spec.sender(), domain); err != nil {
			return refuse(err)
		}
		for i := range spec.Users {
			if err := checkAddress(spec.email(i), domain); err != nil {
				return refuse(err)
			}
		}
		specs[sh.Name] = spec
		raws = append(raws, plannedRawBytes(spec))
	}
	fsType, block, avail, ferr := fsInfo(nearestExisting(workDir))
	if ferr != nil {
		fmt.Fprintf(stderr, "storage: file system details unavailable: %v\n", ferr)
	}
	if need := diskNeeded(raws, o.Keep); avail >= 0 && avail < need {
		return refuse(fmt.Errorf("not enough free space: %s available, %s needed (%d times the planned raw mail)", human(avail), human(need), diskFactor))
	}
	if block <= 0 {
		block = 4096
		fmt.Fprintln(stderr, "storage: block size unknown, using 4096 for block rounding")
	}
	run.block = block

	report := &storageReport{Schema: storageSchema, Started: time.Now().UTC(), Scale: o.Scale}
	report.Env = storageEnv{
		BongoVersion: version.Version, GitDescribe: gitDescribe(), GoVersion: runtime.Version(),
		GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, CPU: firstNonEmpty(o.Machine, cpuModel()), CPUs: runtime.NumCPU(),
		Filesystem: firstNonEmpty(o.Filesystem, fsType), BlockSize: block, AllocatedKnown: true,
	}
	first := specs["small"]
	report.Plan = storagePlan{
		Seed: first.Seed, Domain: domain, SizeMix: canonMix(first.Sizes), FolderMix: canonMix(first.Folders),
		DedupShare: first.DedupShare, DedupMin: first.DedupMin, PoolSize: first.PoolSize,
		BodyText: first.BodyText, Workers: o.Workers,
	}
	for _, sh := range shapes {
		sr, err := run.runShape(ctx, sh, specs[sh.Name], report)
		if err != nil {
			fmt.Fprintf(stderr, "loadgen: storage: shape %s: %v\n", sh.Name, err)
			return exitFail
		}
		if !sr.Closed.AllocatedKnown {
			report.Env.AllocatedKnown = false
		}
		report.Shapes = append(report.Shapes, sr)
	}
	report.Seconds = time.Since(report.Started).Seconds()
	report.derive()
	report.Notes = storageNotes(report)

	if o.Out != "" {
		if err := writeSummaryFile(o.Out, report); err != nil {
			fmt.Fprintf(stderr, "loadgen: storage: %v\n", err)
			return exitFail
		}
	}
	var sb strings.Builder
	report.writeSummary(&sb)
	if o.Summary != "" {
		if err := writeFileAtomic(o.Summary, []byte(sb.String())); err != nil {
			fmt.Fprintf(stderr, "loadgen: storage: %v\n", err)
			return exitFail
		}
	} else {
		fmt.Fprint(stdout, sb.String())
	}
	return exitOK
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// gitDescribe is best effort: the tool may run from a release bundle.
func gitDescribe() string {
	out, err := exec.Command("git", "describe", "--tags", "--always", "--dirty").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// storageNotes are the caveats that go with every report.
func storageNotes(r *storageReport) []string {
	notes := []string{
		"Loaded with the bulk loader (the FSM's own apply code at Raft index 0): Pebble, blobs, SQLite and Bleve are the server's layout, but no Raft log is written, so the Raft figures come from replaying the loader's commands into a scratch store, and the spool is always empty (it holds mail only while it is in flight).",
		"The bulk loader writes Bleve documents in batches of 256 or 8 MiB; the server indexes one message at a time. The per-message rows of the Bleve comparison show the difference.",
		fmt.Sprintf("Message text is synthetic (--body-text %s); attachments are random bytes. A check against a real corpus is still to come.", r.Plan.BodyText),
		fmt.Sprintf("Measured on %s with file system %s. Linux ext4 figures are still to come where a figure depends on the file system.", r.Env.GOOS, orNA(r.Env.Filesystem)),
		loadRatesNote,
		"Pebble as left is dominated by the WAL and level 0 tables; the compacted figures are where it settles, and are the ones to set targets from. Hard links (Pebble checkpoints in Raft snapshots) are counted once by device and inode.",
	}
	if r.Bleve != nil && !r.Bleve.CrossCheckOK {
		notes = append(notes, "The Bleve cross-check is outside its tolerance: the rebuilt indexes do not match the loaded ones, so read the variant sizes as relative only.")
	}
	return notes
}

// storageRun holds what every shape of one run shares.
type storageRun struct {
	cfg      Config
	domain   string
	workDir  string
	block    int64
	progress io.Writer
}

func (r *storageRun) say(format string, a ...any) {
	fmt.Fprintf(r.progress, "storage: "+format+"\n", a...)
}

// maxLoadAttempts bounds how often a shape is loaded again after SQLITE_BUSY.
const maxLoadAttempts = 3

// isSQLiteBusy reports the "database is locked" failure of a load, which the
// shared system.db can raise when many accounts are created at once.
func isSQLiteBusy(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "SQLITE_BUSY") || strings.Contains(err.Error(), "database is locked"))
}

// runShape loads one shape into its own directory, measures it and removes it.
// A load that fails with SQLITE_BUSY is deleted and run again with half the
// workers (the bulk loader has no resume); the report records the attempts.
func (r *storageRun) runShape(ctx context.Context, sh shapeSpec, spec PlanSpec, report *storageReport) (*shapeReport, error) {
	workers := r.cfg.Storage.Workers
	for attempt := 1; ; attempt++ {
		sr, err := r.runShapeOnce(ctx, sh, spec, report, workers)
		if err == nil {
			sr.LoadAttempts, sr.Workers = attempt, workers
			return sr, nil
		}
		if !isSQLiteBusy(err) || attempt == maxLoadAttempts || ctx.Err() != nil || workers == 1 {
			return nil, err
		}
		workers = max(1, workers/2)
		r.say("shape %s: the load hit SQLITE_BUSY; loading it again with %d workers", sh.Name, workers)
		if rerr := os.RemoveAll(filepath.Join(r.workDir, sh.Name)); rerr != nil {
			return nil, errors.Join(err, rerr)
		}
	}
}

func (r *storageRun) runShapeOnce(ctx context.Context, sh shapeSpec, spec PlanSpec, report *storageReport, shapeWorkers int) (*shapeReport, error) {
	o := r.cfg.Storage
	start := time.Now()
	shapeDir := filepath.Join(r.workDir, sh.Name)
	dataDir := filepath.Join(shapeDir, "data")
	if err := os.MkdirAll(shapeDir, 0o700); err != nil {
		return nil, fmt.Errorf("create shape directory: %w", err)
	}
	if err := validateDataDir(dataDir); err != nil {
		return nil, err
	}
	r.say("shape %s: %d accounts x %d messages", sh.Name, sh.Users, sh.MessagesPerUser)

	sr := &shapeReport{shapeSpec: sh}
	rec, err := newRaftRecorder(filepath.Join(shapeDir, "raft.sidecar"))
	if err != nil {
		return nil, err
	}
	var capture *docCapture
	docsPath := filepath.Join(shapeDir, "documents.sidecar")
	hooks := &loaderHooks{onApply: rec.record}
	if sh.Name == "large" && o.BleveUsers > 0 {
		if capture, err = newDocCapture(docsPath, o.BleveUsers); err != nil {
			return nil, err
		}
		hooks.onIndexMail = capture.hook
		hooks.onUser = capture.user
	}
	hooks.afterIdle = func() error {
		w, err := walkDataDir(dataDir)
		sr.Open = w
		return err
	}

	if sh.Users == 0 {
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		ls, err := openLoaderStoresHooked(dataDir, logger, false, hooks)
		if err != nil {
			return nil, err
		}
		if _, err := ls.drain(time.Hour); err != nil {
			return nil, err
		}
		// The marker a finished bulk load leaves, so the baseline differs from
		// the other shapes by accounts and mail only.
		if err := cluster.WriteDerivedIndexMarker(dataDir, 0); err != nil {
			return nil, fmt.Errorf("write marker: %w", err)
		}
	} else {
		statePath := filepath.Join(shapeDir, "state")
		if err := checkStatePath(statePath, dataDir); err != nil {
			return nil, err
		}
		// Accounts with no mail make nothing but system.db writes (the address
		// record), and many workers at once can fail with SQLITE_BUSY there.
		// A couple of workers is enough: the cost is the bcrypt hash.
		workers := shapeWorkers
		if sh.MessagesPerUser == 0 {
			workers = min(workers, emptyShapeWorkers)
		}
		res, err := bulkLoad(ctx, spec, bulkOptions{DataDir: dataDir, Hostname: "localhost", Workers: workers, hooks: hooks, CompressBlobs: r.cfg.Storage.CompressBlobs}, statePath, r.progress)
		if err != nil {
			return nil, err
		}
		sr.Load = res
		sr.LoadRatesNote = loadRatesNote
		sr.Messages, sr.RawBytes = res.Messages, res.Bytes
		if res.Warnings > 0 {
			r.say("shape %s: %d server-code warnings during the load: %v", sh.Name, res.Warnings, res.WarningSamples)
		}
	}
	if err := rec.close(); err != nil {
		return nil, err
	}
	if capture != nil {
		if err := capture.close(); err != nil {
			return nil, err
		}
	}

	if sr.Closed, err = walkDataDir(dataDir); err != nil {
		return nil, err
	}
	// Reopen Pebble: sum its content, note which blobs messages hold, then
	// flush and compact to see where it settles.
	kinds := blobKinds{}
	if sr.Pebble, err = r.scanAndCompact(filepath.Join(dataDir, "pebble"), kinds); err != nil {
		return nil, err
	}
	if sr.Compacted, err = walkDataDir(dataDir); err != nil {
		return nil, err
	}
	if sh.Name == "empty" {
		// An account with no mail owns no per-user SQLite file or Bleve
		// index (both are created on its first message), so this is usually
		// zero; the report says so.
		if id := sr.Pebble.FirstUser; id != "" {
			m, err := accountFootprint(dataDir, id)
			if err != nil {
				return nil, err
			}
			report.OneEmpty = &accountFootprintReport{Files: m.Files, Inodes: m.Inodes(), Bytes: m.Allocated}
		}
	}
	if sr.Messages > 0 {
		r.say("shape %s: blobs", sh.Name)
		if sr.Blobs, err = measureBlobs(dataDir, kinds, r.block); err != nil {
			return nil, err
		}
	}
	r.say("shape %s: raft log replay", sh.Name)
	if sr.Raft, err = replayRaftLog(filepath.Join(shapeDir, "raft.sidecar"), filepath.Join(shapeDir, "raftlog"), sr.Messages); err != nil {
		return nil, err
	}
	if capture != nil {
		r.say("shape %s: bleve comparison", sh.Name)
		if report.Bleve, err = runBleveComparison(r.workDir, docsPath, dataDir, o.BlevePerMsg); err != nil {
			return nil, err
		}
	}
	if !o.Keep {
		if err := os.RemoveAll(shapeDir); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("remove shape directory: %w", err)
		}
	}
	sr.Seconds = time.Since(start).Seconds()
	return sr, nil
}

func (r *storageRun) scanAndCompact(pebbleDir string, kinds blobKinds) (*pebbleBreakdown, error) {
	ps, err := openQuietPebble(pebbleDir)
	if err != nil {
		return nil, fmt.Errorf("reopen pebble: %w", err)
	}
	bd, serr := scanPebble(ps.DB(), kinds.noteMail)
	cerr := serr
	if cerr == nil {
		if cerr = ps.DB().Flush(); cerr == nil {
			cerr = ps.DB().Compact([]byte{0x00}, []byte{0xFF, 0xFF}, true)
		}
	}
	if err := errors.Join(cerr, ps.Close()); err != nil {
		return nil, fmt.Errorf("pebble breakdown: %w", err)
	}
	return bd, nil
}
