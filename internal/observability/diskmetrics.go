package observability

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// DiskComponents are the component label values of bongo_disk_bytes.
var DiskComponents = []string{"pebble", "raft_log", "raft_snapshots", "blobs", "sqlite", "search", "spool"}

// DiskBytes is the disk each storage component uses, in allocated bytes
// (blocks times 512, as the filesystem counts them). The components are
// disjoint: raft_log is the part of the data Pebble that holds the Raft log
// and is not in pebble. blobs is the blob store's own counters, as stored on
// disk, and has no sample until they are seeded. Set by a background sampler
// on every node, never per scrape.
var DiskBytes = factory.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "bongo_disk_bytes",
		Help: "Disk used by a storage component in allocated bytes, from the last background sample. component is pebble, raft_log, raft_snapshots, blobs, sqlite, search or spool. raft_log is an estimate of sstable bytes only.",
	},
	[]string{"component"},
)

// DiskUsageSampled is when DiskBytes was last measured, as Unix seconds.
var DiskUsageSampled = factory.NewGauge(
	prometheus.GaugeOpts{
		Name: "bongo_disk_usage_sampled_timestamp_seconds",
		Help: "Unix time of the sample behind bongo_disk_bytes; 0 before the first sample, which is taken about 30 seconds after start.",
	},
)

// RaftLogEntries is the number of entries in this node's Raft log (last index
// minus first index plus one), from the same sample as DiskBytes.
var RaftLogEntries = factory.NewGauge(
	prometheus.GaugeOpts{
		Name: "bongo_raft_log_entries",
		Help: "Entries in the Raft log on this node, from the last disk usage sample.",
	},
)

// PublishDiskUsage sets the disk gauges from one sample. A component absent
// from bytes has no value rather than reading 0.
func PublishDiskUsage(bytes map[string]int64, raftEntries uint64, sampled time.Time) {
	for _, c := range DiskComponents {
		if v, ok := bytes[c]; ok {
			DiskBytes.WithLabelValues(c).Set(float64(v))
		} else {
			DiskBytes.DeleteLabelValues(c)
		}
	}
	RaftLogEntries.Set(float64(raftEntries))
	DiskUsageSampled.Set(float64(sampled.Unix()))
}
