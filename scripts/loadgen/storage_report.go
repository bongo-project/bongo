package main

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"
)

const storageSchema = 1

// Figure sets: the as-left directory after a clean close, and the same after
// Pebble was flushed and compacted. The first is what a node holds soon after
// a load; the second is where the data settles.
const (
	figAsLeft    = "as_left"
	figCompacted = "compacted"
)

type storageEnv struct {
	BongoVersion   string `json:"bongo_version"`
	GitDescribe    string `json:"git_describe,omitempty"`
	GoVersion      string `json:"go_version"`
	GOOS           string `json:"goos"`
	GOARCH         string `json:"goarch"`
	CPU            string `json:"cpu"`
	CPUs           int    `json:"cpus"`
	Filesystem     string `json:"filesystem"`
	BlockSize      int64  `json:"filesystem_block_size"`
	AllocatedKnown bool   `json:"allocated_sizes_known"`
}

type storagePlan struct {
	Seed       uint64  `json:"seed"`
	Domain     string  `json:"test_domain"`
	SizeMix    string  `json:"size_mix"`
	FolderMix  string  `json:"folder_mix"`
	DedupShare float64 `json:"dedup_share"`
	DedupMin   int     `json:"dedup_min_size"`
	PoolSize   int     `json:"attachment_pool"`
	BodyText   string  `json:"body_text"`
	Workers    int     `json:"bulk_workers"`
}

// shapeSpec is one loaded shape's parameters.
type shapeSpec struct {
	Name            string `json:"name"`
	Users           int    `json:"users"`
	MessagesPerUser int    `json:"messages_per_user"`
}

// derived is the fixed cost of one account, from the empty shape less the
// baseline.
type derived struct {
	Account        *unitCost            `json:"account_fixed_cost"`
	AccountByClass map[string]*unitCost `json:"account_fixed_cost_by_class"`
}

// loadRatesNote qualifies every load rate in the storage report. Each applied
// command is also written to the Raft sidecar under one global mutex, so the
// workers serialise on it and the rates are lower than the bulk loader's own.
const loadRatesNote = "Load rates include recording every applied command to the Raft sidecar under one global mutex, a serialised write the bulk loader does not do; they are not the loader's throughput and only compare runs of this tool."

type shapeReport struct {
	shapeSpec
	Messages int64       `json:"messages"`
	RawBytes int64       `json:"raw_mail_bytes"`
	Load     *bulkResult `json:"load,omitempty"`
	// LoadRatesNote travels with Load so its rates are not quoted as the
	// loader's throughput: see loadRatesNote.
	LoadRatesNote string `json:"load_rates_note,omitempty"`
	// Open is the walk with every store open, which has the SQLite -wal and
	// -shm files; Closed is after the clean close; Compacted is after Pebble
	// was flushed and compacted.
	Open      *walkResult              `json:"walk_open"`
	Closed    *walkResult              `json:"walk_closed"`
	Compacted *walkResult              `json:"walk_compacted"`
	Pebble    *pebbleBreakdown         `json:"pebble_logical"`
	Raft      *raftReport              `json:"raft_log,omitempty"`
	Blobs     *blobReport              `json:"blobs,omitempty"`
	Figures   map[string]*shapeFigures `json:"figures,omitempty"`
	Seconds   float64                  `json:"seconds"`
	// Workers is how many accounts were loaded at once in the successful
	// attempt, and LoadAttempts how many attempts that took.
	Workers      int `json:"load_workers"`
	LoadAttempts int `json:"load_attempts"`
}

// accountFootprintReport is the exact on-disk entries of one empty account.
type accountFootprintReport struct {
	Files  int64 `json:"files"`
	Inodes int64 `json:"inodes"`
	Bytes  int64 `json:"allocated_bytes"`
}

type storageReport struct {
	Schema  int                 `json:"schema_version"`
	Started time.Time           `json:"started"`
	Seconds float64             `json:"seconds"`
	Scale   string              `json:"scale"`
	Env     storageEnv          `json:"environment"`
	Plan    storagePlan         `json:"plan"`
	Shapes  []*shapeReport      `json:"shapes"`
	Account map[string]*derived `json:"fixed_cost_per_account"`
	// FirstMessage is what an account's first message adds to an account with
	// no mail (single shape less empty shape, per account): the SQLite file,
	// the Bleve index and the message itself.
	FirstMessage map[string]*derived     `json:"first_message_cost_per_account"`
	OneEmpty     *accountFootprintReport `json:"one_empty_account"`
	Bleve        *bleveReport            `json:"bleve,omitempty"`
	Notes        []string                `json:"notes"`
}

func (r *storageReport) shape(name string) *shapeReport {
	for _, s := range r.Shapes {
		if s.Name == name {
			return s
		}
	}
	return nil
}

// derive fills the fixed account cost and every shape's figures, for both the
// as-left and the compacted walks.
func (r *storageReport) derive() {
	base, empty := r.shape("baseline"), r.shape("empty")
	r.Account = map[string]*derived{}
	if base == nil || empty == nil {
		return
	}
	pick := func(s *shapeReport, set string) *walkResult {
		if set == figCompacted {
			return s.Compacted
		}
		return s.Closed
	}
	for _, set := range []string{figAsLeft, figCompacted} {
		acct, by := accountCosts(pick(empty, set), pick(base, set), empty.Users)
		r.Account[set] = &derived{Account: acct, AccountByClass: by}
		if single := r.shape("single"); single != nil {
			if r.FirstMessage == nil {
				r.FirstMessage = map[string]*derived{}
			}
			first, firstBy := accountCosts(pick(single, set), pick(empty, set), single.Users)
			r.FirstMessage[set] = &derived{Account: first, AccountByClass: firstBy}
		}
		for _, s := range r.Shapes {
			if s.Figures == nil {
				s.Figures = map[string]*shapeFigures{}
			}
			f := deriveFigures(pick(s, set), pick(base, set), s.Users, s.Messages, s.RawBytes, acct, by)
			s.Figures[set] = &f
		}
	}
}

// ---- text summary ----

// human formats a byte count.
func human(n int64) string {
	const k = 1024.0
	f := float64(n)
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GiB", f/(k*k*k))
	case n >= 1<<20:
		return fmt.Sprintf("%.2f MiB", f/(k*k))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", f/k)
	}
	return fmt.Sprintf("%d B", n)
}

func fnum(v *float64, format string) string {
	if v == nil {
		return "n/a"
	}
	return fmt.Sprintf(format, *v)
}

func fbytes(v *float64) string {
	if v == nil {
		return "n/a"
	}
	return human(int64(*v))
}

func ubytes(u *unitCost) string {
	if u == nil {
		return "n/a"
	}
	return human(int64(u.Allocated))
}

// writeSummary prints the human summary.
func (r *storageReport) writeSummary(w io.Writer) {
	p := func(format string, a ...any) { fmt.Fprintf(w, format, a...) }
	e := r.Env
	p("Storage report (schema %d), scale %s\n", r.Schema, r.Scale)
	p("bongo %s (git %s), %s, %s/%s, %d CPUs\n", e.BongoVersion, orNA(e.GitDescribe), e.GoVersion, e.GOOS, e.GOARCH, e.CPUs)
	p("CPU: %s\nFile system: %s, block size %d bytes\n", orNA(e.CPU), orNA(e.Filesystem), e.BlockSize)
	if !e.AllocatedKnown {
		p("Allocated sizes are unknown on this platform; allocated figures equal apparent sizes.\n")
	}
	p("Body text: %s. Seed %d. Size mix %s. Dedup share %g, pool %d, workers %d.\n\n",
		r.Plan.BodyText, r.Plan.Seed, r.Plan.SizeMix, r.Plan.DedupShare, r.Plan.PoolSize, r.Plan.Workers)

	for _, s := range r.Shapes {
		r.writeShape(w, s)
	}

	p("== Fixed cost of an account with no mail ==\n")
	for _, set := range []string{figAsLeft, figCompacted} {
		d := r.Account[set]
		if d == nil || d.Account == nil {
			p("%s: n/a\n", set)
			continue
		}
		p("%-10s %s allocated, %.1f files, %.1f inodes per account\n", set+":", human(int64(d.Account.Allocated)), d.Account.Files, d.Account.Inodes)
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		for _, cls := range storageClasses {
			if c := d.AccountByClass[cls]; c != nil && (c.Allocated != 0 || c.Files != 0) {
				fmt.Fprintf(tw, "  %s\t%s\t%.2f files\n", cls, human(int64(c.Allocated)), c.Files)
			}
		}
		tw.Flush()
	}
	p("== What an account's first message costs (single shape less empty shape, per account) ==\n")
	for _, set := range []string{figAsLeft, figCompacted} {
		d := r.FirstMessage[set]
		if d == nil || d.Account == nil {
			p("%s: n/a\n", set)
			continue
		}
		p("%-10s %s allocated, %.1f files, %.1f inodes per account\n", set+":", human(int64(d.Account.Allocated)), d.Account.Files, d.Account.Inodes)
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		for _, cls := range storageClasses {
			if c := d.AccountByClass[cls]; c != nil && (c.Allocated >= 1 || c.Allocated <= -1 || c.Files != 0) {
				fmt.Fprintf(tw, "  %s\t%s\t%.2f files\n", cls, human(int64(c.Allocated)), c.Files)
			}
		}
		tw.Flush()
	}
	p("\n")
	if o := r.OneEmpty; o != nil {
		p("One empty account owns %d per-user files, %d inodes, %s allocated (its SQLite database and Bleve index are made on its first message; its cost is Pebble keys and a GAL entry in shared files).\n", o.Files, o.Inodes, human(o.Bytes))
	}
	p("\n")

	if b := r.Bleve; b != nil {
		r.writeBleve(w, b)
	}
	p("== Notes ==\n")
	for _, n := range r.Notes {
		p("- %s\n", n)
	}
}

func orNA(s string) string {
	if s == "" {
		return "n/a"
	}
	return s
}

func (r *storageReport) writeShape(w io.Writer, s *shapeReport) {
	p := func(format string, a ...any) { fmt.Fprintf(w, format, a...) }
	p("== Shape %s: %d accounts x %d messages (%d messages, raw mail %s) ==\n", s.Name, s.Users, s.MessagesPerUser, s.Messages, human(s.RawBytes))
	if l := s.Load; l != nil {
		p("Load (rates include the serialised Raft recording; not the loader's throughput): %.1fs, %.1f messages/s, %.1f MB/s, %.1f accounts/s, index drain %.1fs, %d log warnings, %d workers, %d attempt(s)\n",
			l.Seconds, l.MessagesPerSec, l.BytesPerSec/(1<<20), l.UsersPerSec, l.IndexDrain, l.Warnings, s.Workers, s.LoadAttempts)
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "class\tfiles\tdirs\tapparent\tallocated (closed)\tallocated (open)\tallocated (compacted)\n")
	for _, cls := range storageClasses {
		c, o, k := s.Closed.class(cls), s.Open.class(cls), s.Compacted.class(cls)
		if c.Inodes() == 0 && o.Inodes() == 0 && k.Inodes() == 0 {
			continue
		}
		fmt.Fprintf(tw, "%s\t%d\t%d\t%s\t%s\t%s\t%s\n", cls, c.Files, c.Dirs, human(c.Apparent), human(c.Allocated), human(o.Allocated), human(k.Allocated))
	}
	fmt.Fprintf(tw, "total\t%d\t%d\t%s\t%s\t%s\t%s\n", s.Closed.Total.Files, s.Closed.Total.Dirs,
		human(s.Closed.Total.Apparent), human(s.Closed.Total.Allocated), human(s.Open.Total.Allocated), human(s.Compacted.Total.Allocated))
	tw.Flush()
	po := s.Open
	p("Per-user SQLite, stores open: %s main files, %s -wal, %s -shm (%s with WAL). After the clean close the WAL is checkpointed away: %s.\n",
		human(po.class(clsSQLiteUser).Allocated), human(po.class(clsSQLiteUserWAL).Allocated), human(po.class(clsSQLiteUserSHM).Allocated),
		human(po.class(clsSQLiteUser).Allocated+po.class(clsSQLiteUserWAL).Allocated+po.class(clsSQLiteUserSHM).Allocated),
		human(s.Closed.class(clsSQLiteUser).Allocated))

	for _, set := range []string{figAsLeft, figCompacted} {
		f := s.Figures[set]
		if f == nil {
			continue
		}
		p("[%s, less the empty node] disk %s; per message %s; per account %s; disk to raw mail %sx; files per message %s, inodes per message %s; files per account %s, inodes per account %s\n",
			set, human(f.DiskTotal), fbytes(f.DiskPerMessage), fbytes(f.DiskPerAccount), fnum(f.RatioToRaw, "%.2f"),
			fnum(f.FilesPerMessage, "%.2f"), fnum(f.InodesPerMessage, "%.2f"), fnum(f.FilesPerAccount, "%.2f"), fnum(f.InodesPerAccount, "%.2f"))
		if f.BytesPerInode != nil && f.InodesRunOutFirst != nil {
			verdict := "bytes run out first"
			if *f.InodesRunOutFirst {
				verdict = "inodes run out first"
			}
			p("  %.0f allocated bytes per inode against ext4's default of %d bytes per inode: on a default ext4, %s\n",
				*f.BytesPerInode, ext4DefaultInodeRatio, verdict)
		}
		if f.Marginal != nil {
			p("  marginal per message (accounts' fixed cost taken out): %s, %.2f files, %.2f inodes\n", human(int64(f.Marginal.Allocated)), f.Marginal.Files, f.Marginal.Inodes)
			names := make([]string, 0, len(f.MarginalByClass))
			for cls, u := range f.MarginalByClass {
				if u != nil && (u.Allocated >= 1 || u.Allocated <= -1) {
					names = append(names, cls)
				}
			}
			sort.Strings(names)
			var parts []string
			for _, cls := range names {
				parts = append(parts, fmt.Sprintf("%s %s", cls, human(int64(f.MarginalByClass[cls].Allocated))))
			}
			p("  by class: %s\n", strings.Join(parts, ", "))
		}
	}

	if pb := s.Pebble; pb != nil && pb.Total.Keys > 0 {
		p("Pebble logical content (key + value, before compression) against %s on disk as left and %s compacted:\n",
			human(s.Closed.class(clsPebble).Allocated), human(s.Compacted.class(clsPebble).Allocated))
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		for _, cls := range pebbleKeyClasses {
			if k := pb.Classes[cls]; k != nil {
				fmt.Fprintf(tw, "  %s\t%d keys\t%s\n", cls, k.Keys, human(k.Bytes()))
			}
		}
		fmt.Fprintf(tw, "  total\t%d keys\t%s\n", pb.Total.Keys, human(pb.Total.Bytes()))
		tw.Flush()
	}
	if rl := s.Raft; rl != nil {
		p("Raft log (replayed into a scratch store; bulk applies at index 0 and writes none): %d entries, %s of payload; on disk %s as left, %s compacted; per message %s entries, %s payload, %s on disk, %s compacted\n",
			rl.Entries, human(rl.PayloadBytes), human(rl.OnDisk.Allocated), human(rl.Compacted.Allocated),
			fnum(rl.EntriesPerMessage, "%.2f"), fbytes(rl.PayloadBytesPerMessage), fbytes(rl.OnDiskBytesPerMessage), fbytes(rl.CompactedBytesPerMessage))
	}
	if b := s.Blobs; b != nil {
		writeBlobs(w, b)
	}
	p("\n")
}

func writeBlobs(w io.Writer, b *blobReport) {
	p := func(format string, a ...any) { fmt.Fprintf(w, format, a...) }
	p("Blobs: %d files, %s apparent, %s allocated (block size %d). Per-file overhead %s (%s a file); fan-out %d directories take %s.\n",
		b.Files, human(b.Apparent), human(b.Allocated), b.BlockSize, human(b.PerFileOverhead), fbytes(perItem(b.PerFileOverhead, b.Files)),
		b.FanOutDirs, human(b.FanOutAllocated))
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "  size\tfiles\tapparent\tallocated\n")
	for _, h := range b.Histogram {
		fmt.Fprintf(tw, "  %s\t%d\t%s\t%s\n", h.Label, h.Files, human(h.Apparent), human(h.Allocated))
	}
	tw.Flush()
	p("Compression estimate (in memory, %d workers; speeds are MiB/s per thread):\n", b.Workers)
	tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "  set\talgo\tfiles\traw\tcompressed\tsaving\tcompressed in blocks\tsaving in blocks\tcompress\tdecompress\n")
	for _, name := range []string{"all", blobKindMessage, blobKindAttach, blobKindOrphaned} {
		c := b.Compression[name]
		if c == nil || c.Files == 0 {
			continue
		}
		for _, a := range []struct {
			n string
			f algoFigures
		}{{"flate", c.Flate}, {"zstd", c.Zstd}} {
			fmt.Fprintf(tw, "  %s\t%s\t%d\t%s\t%s\t%s%%\t%s\t%s%%\t%s\t%s\n", name, a.n, c.Files, human(c.Raw), human(a.f.Compressed),
				fnum(a.f.SavingPercent, "%.1f"), human(a.f.CompressedAllocated), fnum(a.f.SavingAllocatedPercent, "%.1f"),
				fnum(a.f.CompressMBps, "%.0f"), fnum(a.f.DecompressMBps, "%.0f"))
		}
	}
	tw.Flush()
	if c := b.Compression["all"]; c != nil && c.Files > 0 {
		p("As stored: %d of %d blob files are compressed; raw %s is %s on disk (%s%% saved), %s allocated against %s if raw (%s%% saved in blocks).\n",
			c.StoredCompressedFiles, c.Files, human(c.Raw), human(c.StoredBytes), fnum(c.StoredSavingPercent, "%.1f"),
			human(c.StoredAllocated), human(c.RawAllocated), fnum(c.StoredSavingAllocatedPercent, "%.1f"))
	}
}

func (r *storageReport) writeBleve(w io.Writer, b *bleveReport) {
	p := func(format string, a ...any) { fmt.Fprintf(w, format, a...) }
	p("== Bleve mapping comparison: %d users, %d documents, %s of indexed text (%s a document) ==\n", b.Users, b.Documents, human(b.TextBytes), fbytes(perItem(b.TextBytes, b.Documents)))
	for _, grp := range []struct {
		title string
		rs    []*bleveResult
	}{
		{"Batched, as the bulk loader writes (256 documents or 8 MiB)", b.Batched},
		{fmt.Sprintf("One document at a time, as the server writes (first %d documents of one user)", b.PerMessageDocs), b.PerMessage},
	} {
		p("%s\n", grp.title)
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintf(tw, "  variant\tdocuments\tallocated as closed\tallocated settled\tfiles settled\tvs current\tdocs/s\ttext MiB/s\n")
		for _, x := range grp.rs {
			fmt.Fprintf(tw, "  %s\t%d\t%s\t%s\t%d\t%sx\t%s\t%s\n", x.Variant, x.Docs, human(x.Index.Allocated), human(x.Settled.Allocated), x.Settled.Files,
				fnum(x.AllocatedRatio, "%.2f"), fnum(x.DocsPerSecond, "%.0f"), fnum(x.MiBPerSecond, "%.1f"))
		}
		tw.Flush()
	}
	if e, o := b.EmptyIndex, b.OneSmallDocIndex; e != nil && o != nil {
		p("Fixed cost of one per-user index under the current mapping: %s in %d files with no document, %s in %d files with one one-line message.\n",
			human(e.Settled.Allocated), e.Settled.Files, human(o.Settled.Allocated), o.Settled.Files)
	}
	status := "within"
	if !b.CrossCheckOK {
		status = "OUTSIDE"
	}
	p("Cross-check: the loaded indexes of these users take %s; the tool's rebuild under the unchanged mapping takes %s (%s%% difference, %s %.0f%%).\n\n",
		human(b.LoadedAllocated), human(b.CurrentBatchedAllocated), fnum(b.CrossCheckDiffPercent, "%.1f"), status, crossCheckTolerance)
}
