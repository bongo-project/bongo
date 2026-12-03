//go:build soakhooks

package agent

import (
	"os"
	"time"
)

// The soak harness builds its own binary with this tag so the blob garbage
// collector's cadence fits a test run. No release target passes the tag.
func init() {
	if d, err := time.ParseDuration(os.Getenv("BONGO_SOAK_GC_INTERVAL")); err == nil && d > 0 {
		orphanGCInterval = d
	}
	if d, err := time.ParseDuration(os.Getenv("BONGO_SOAK_GC_MIN_AGE")); err == nil && d > 0 {
		orphanGCMinAge = d
	}
	if d, err := time.ParseDuration(os.Getenv("BONGO_SOAK_DISK_INTERVAL")); err == nil && d > 0 {
		diskUsageFirst, diskUsageInterval = d, d
	}
}
