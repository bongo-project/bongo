//go:build !soakhooks

package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestOrphanGCCadenceIsProduction pins the values a release runs with; the
// soakhooks build is the only thing allowed to change them.
func TestOrphanGCCadenceIsProduction(t *testing.T) {
	if orphanGCInterval != 15*time.Minute {
		t.Errorf("orphanGCInterval = %v, want 15m", orphanGCInterval)
	}
	if orphanGCMinAge != time.Hour {
		t.Errorf("orphanGCMinAge = %v, want 1h", orphanGCMinAge)
	}
}

// TestDiskUsageCadenceIsProduction pins the sampler cadence the same way.
func TestDiskUsageCadenceIsProduction(t *testing.T) {
	if diskUsageFirst != 30*time.Second || diskUsageInterval != 10*time.Minute {
		t.Errorf("disk usage cadence = %v then %v, want 30s then 10m", diskUsageFirst, diskUsageInterval)
	}
}

// TestSoakHooksTagNeverInRelease fails if a release path passes the tag.
func TestSoakHooksTagNeverInRelease(t *testing.T) {
	root := filepath.Join("..", "..")
	files := []string{
		"deploy/Dockerfile",
		"deploy/update.Dockerfile",
		"scripts/package-release.sh",
		".github/workflows/release.yml",
		".github/workflows/publish-image.yml",
		".github/workflows/deploy.yml",
	}
	if entries, err := filepath.Glob(filepath.Join(root, "scripts", "loadtest-bundle", "*")); err == nil {
		for _, e := range entries {
			rel, _ := filepath.Rel(root, e)
			files = append(files, rel)
		}
	}
	for _, f := range files {
		raw, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			continue // missing file or a directory
		}
		if strings.Contains(string(raw), "soakhooks") {
			t.Errorf("%s mentions the soakhooks build tag", f)
		}
	}
	// The Makefile may use the tag only in the soak target.
	raw, err := os.ReadFile(filepath.Join(root, "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	var target string
	for _, line := range strings.Split(string(raw), "\n") {
		if name, _, ok := strings.Cut(line, ":"); ok && !strings.HasPrefix(line, "\t") && !strings.ContainsAny(name, " =$#") {
			target = name
		}
		if strings.Contains(line, "soakhooks") && target != "soak" && !strings.HasPrefix(strings.TrimSpace(line), "#") {
			t.Errorf("Makefile target %q uses the soakhooks tag", target)
		}
	}
}
