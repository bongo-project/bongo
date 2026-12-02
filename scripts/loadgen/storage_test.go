package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func storageArgs(extra ...string) []string {
	return append([]string{"storage", "--target-allow", "127.0.0.1", "--test-domain", "bongo.test"}, extra...)
}

func TestShapeSpecs(t *testing.T) {
	tests := []struct {
		name    string
		o       storageOptions
		want    []shapeSpec
		wantErr string
	}{
		{
			name: "quick",
			o:    storageOptions{Scale: scaleQuick, SmallUsers: unsetShape, SmallMessages: unsetShape, LargeUsers: unsetShape, LargeMessages: unsetShape, EmptyUsers: unsetShape, SingleUsers: unsetShape},
			want: []shapeSpec{{"baseline", 0, 0}, {"empty", 100, 0}, {"single", 100, 1}, {"small", 200, 10}, {"large", 5, 200}},
		},
		{
			name: "full",
			o:    storageOptions{Scale: scaleFull, SmallUsers: unsetShape, SmallMessages: unsetShape, LargeUsers: unsetShape, LargeMessages: unsetShape, EmptyUsers: unsetShape, SingleUsers: unsetShape},
			want: []shapeSpec{{"baseline", 0, 0}, {"empty", 1000, 0}, {"single", 1000, 1}, {"small", 5000, 10}, {"large", 50, 2000}},
		},
		{
			name: "overrides win over the scale",
			o:    storageOptions{Scale: scaleFull, SmallUsers: 3, SmallMessages: 2, LargeUsers: 1, LargeMessages: 4, EmptyUsers: 5, SingleUsers: 6},
			want: []shapeSpec{{"baseline", 0, 0}, {"empty", 5, 0}, {"single", 6, 1}, {"small", 3, 2}, {"large", 1, 4}},
		},
		{name: "unknown scale", o: storageOptions{Scale: "huge"}, wantErr: "--storage-scale"},
		{
			name:    "negative override",
			o:       storageOptions{Scale: scaleQuick, SmallUsers: -5, SmallMessages: unsetShape, LargeUsers: unsetShape, LargeMessages: unsetShape, EmptyUsers: unsetShape, SingleUsers: unsetShape},
			wantErr: "must not be negative",
		},
		{
			name:    "no accounts",
			o:       storageOptions{Scale: scaleQuick, SmallUsers: 0, SmallMessages: unsetShape, LargeUsers: unsetShape, LargeMessages: unsetShape, EmptyUsers: unsetShape, SingleUsers: unsetShape},
			wantErr: "at least one account",
		},
		{
			name:    "no messages",
			o:       storageOptions{Scale: scaleQuick, SmallUsers: unsetShape, SmallMessages: 0, LargeUsers: unsetShape, LargeMessages: unsetShape, EmptyUsers: unsetShape, SingleUsers: unsetShape},
			wantErr: "at least one message",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := shapeSpecs(tt.o)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("got %v", got)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("shape %d = %+v, want %+v", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestDiskNeeded(t *testing.T) {
	if got := diskNeeded([]int64{10, 30, 20}, false); got != 300 {
		t.Errorf("without keep = %d, want 300", got)
	}
	if got := diskNeeded([]int64{10, 30, 20}, true); got != 600 {
		t.Errorf("with keep = %d, want 600", got)
	}
	if got := diskNeeded(nil, false); got != 0 {
		t.Errorf("no shapes = %d", got)
	}
}

func TestPlannedRawBytes(t *testing.T) {
	spec, err := newPlanSpec("bongo.test", SeedOptions{
		Users: 3, MessagesPerUser: 4, SizeMix: "2KB:1", FolderMix: "INBOX:1", DedupShare: 0, DedupMin: 32 << 10, PoolSize: 1, Seed: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := plannedRawBytes(spec)
	// 12 messages of 75% to 125% of 2 KiB.
	if got < 12*1536 || got > 12*2560 {
		t.Errorf("planned raw = %d, want between %d and %d", got, 12*1536, 12*2560)
	}
	if again := plannedRawBytes(spec); again != got {
		t.Errorf("plan is not deterministic: %d then %d", got, again)
	}
}

func TestValidateWorkDir(t *testing.T) {
	good := filepath.Join(t.TempDir(), "work")
	full := t.TempDir()
	if err := os.WriteFile(filepath.Join(full, "x"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, dir, want string
	}{
		{"absent", good, ""},
		{"empty existing", t.TempDir(), ""},
		{"empty string", "", "empty"},
		{"relative", "work", "absolute"},
		{"root", "/", "root"},
		{"not empty", full, "not empty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateWorkDir(tt.dir)
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
			if strings.Contains(err.Error(), "bulk-data-dir") {
				t.Errorf("error names the wrong flag: %v", err)
			}
		})
	}
}

func TestStorageRefusals(t *testing.T) {
	full := t.TempDir()
	if err := os.WriteFile(filepath.Join(full, "x"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"explicit users", storageArgs("--users", "5"), "--users and --messages-per-user are not accepted"},
		{"explicit messages", storageArgs("--messages-per-user", "5"), "--users and --messages-per-user are not accepted"},
		{"bad scale", storageArgs("--storage-scale", "huge"), "--storage-scale"},
		{"relative work dir", storageArgs("--storage-work-dir", "relative/dir"), "absolute"},
		{"non-empty work dir", storageArgs("--storage-work-dir", full), "not empty"},
		{"too many workers", storageArgs("--storage-workers", "500"), "between 1 and 128"},
		{"bad body text", storageArgs("--body-text", "lorem"), "--body-text"},
		{"production domain", []string{"storage", "--target-allow", "127.0.0.1", "--test-domain", "example.com"}, "test-domain"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out, errb bytes.Buffer
			code := run(tt.args, &out, &errb)
			if code != exitRefuse {
				t.Fatalf("exit = %d, want %d (stderr %q)", code, exitRefuse, errb.String())
			}
			if !strings.Contains(errb.String(), tt.want) {
				t.Errorf("stderr = %q, want it to contain %q", errb.String(), tt.want)
			}
		})
	}
	// The refusals leave the directory as found.
	entries, err := os.ReadDir(full)
	if err != nil || len(entries) != 1 {
		t.Errorf("work dir was changed: %v %v", entries, err)
	}
}

func TestStorageDefaultsBodyTextToWords(t *testing.T) {
	var cfg Config
	fs := newFlagSet("storage", &cfg, &bytes.Buffer{})
	if err := fs.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if cfg.Seed.BodyText != bodyTextWords {
		t.Errorf("storage body text = %q, want words", cfg.Seed.BodyText)
	}
	var seed Config
	sfs := newFlagSet("seed", &seed, &bytes.Buffer{})
	if err := sfs.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if seed.Seed.BodyText != bodyTextRandom {
		t.Errorf("seed body text = %q, want random", seed.Seed.BodyText)
	}
	if cfg.Storage.Workers != 4 {
		t.Errorf("storage workers = %d, want 4 (what the recorded runs used)", cfg.Storage.Workers)
	}
}

// TestStorageEndToEnd runs the whole measurement at the smallest sizes: every
// shape loads, the report is complete and the directories are removed. The
// full load is not a unit test.
func TestStorageEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("loads four small nodes")
	}
	dir := t.TempDir()
	work := filepath.Join(dir, "work")
	out := filepath.Join(dir, "report.json")
	var stdout, stderr bytes.Buffer
	code := run(storageArgs(
		"--storage-work-dir", work, "--storage-out", out,
		"--storage-small-users", "2", "--storage-small-messages", "3",
		"--storage-large-users", "2", "--storage-large-messages", "3",
		"--storage-empty-users", "2", "--storage-single-users", "2", "--storage-bleve-users", "1", "--storage-bleve-per-message-docs", "2",
		"--storage-workers", "2",
	), &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("exit = %d, stderr:\n%s", code, stderr.String())
	}
	if _, err := os.Stat(work); !os.IsNotExist(err) {
		t.Errorf("the work directory was not removed: %v", err)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var rep storageReport
	if err := json.Unmarshal(b, &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Schema != storageSchema || len(rep.Shapes) != 5 {
		t.Fatalf("report = schema %d, %d shapes", rep.Schema, len(rep.Shapes))
	}
	for _, name := range []string{"baseline", "empty", "single", "small", "large"} {
		s := rep.shape(name)
		if s == nil || s.Closed == nil || s.Open == nil || s.Compacted == nil || s.Pebble == nil || s.Raft == nil {
			t.Fatalf("shape %s incomplete: %+v", name, s)
		}
		var sum int64
		for _, c := range s.Closed.Classes {
			sum += c.Allocated
		}
		if sum != s.Closed.Total.Allocated {
			t.Errorf("%s: classes sum to %d, total %d", name, sum, s.Closed.Total.Allocated)
		}
	}
	small := rep.shape("small")
	if small.Messages != 6 || small.Blobs == nil || small.Figures[figCompacted].DiskPerMessage == nil {
		t.Errorf("small = %+v", small)
	}
	// The load rates include the serialised Raft recording, so the report must
	// say so next to them in both forms.
	if small.Load == nil || small.LoadRatesNote != loadRatesNote {
		t.Errorf("small load rates carry no note: %q", small.LoadRatesNote)
	}
	if !strings.Contains(stdout.String(), "not the loader's throughput") {
		t.Error("the summary's load line does not qualify the rates")
	}
	if small.Raft.Entries == 0 {
		t.Error("the Raft log replay recorded no entries")
	}
	if u := small.Open.class(clsSQLiteUserWAL); u.Files == 0 {
		t.Error("the open walk should see the SQLite -wal files")
	}
	if small.Closed.class(clsSQLiteUserWAL).Files != 0 {
		t.Error("the closed walk should not see -wal files")
	}
	if rep.OneEmpty == nil || rep.Bleve == nil || len(rep.Bleve.Batched) != len(bleveVariants) || !rep.Bleve.CrossCheckOK {
		t.Errorf("one empty account / bleve: %+v %+v", rep.OneEmpty, rep.Bleve)
	}
	if fm := rep.FirstMessage[figCompacted]; fm == nil || fm.Account == nil || fm.Account.Allocated <= 0 {
		t.Errorf("no first-message cost: %+v", rep.FirstMessage)
	}
	if rep.Account[figCompacted] == nil || rep.Account[figCompacted].Account == nil {
		t.Error("no fixed account cost")
	}
	if !strings.Contains(stdout.String(), "Shape large") || !strings.Contains(stdout.String(), "Bleve mapping comparison") {
		t.Errorf("summary is incomplete:\n%s", stdout.String())
	}
	if strings.Contains(string(b), "NaN") || strings.Contains(stdout.String(), "NaN") || strings.Contains(stdout.String(), "Inf") {
		t.Error("report holds a NaN or Inf")
	}
}
