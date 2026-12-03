package observability

import (
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
)

// These counters count work on the derived indexes per indexed message, not
// fsyncs: the SQLite counter counts UserIndex.IndexMail commits only (the
// header and preview writes of the same message are further commits, not
// counted), and the Bleve counter counts successful Index calls, which scorch
// persists asynchronously and may batch into fewer bbolt commits.
var (
	indexSQLiteCommits atomic.Uint64
	indexBleveBatches  atomic.Uint64
)

// CountIndexSQLiteCommit records one committed UserIndex.IndexMail transaction.
func CountIndexSQLiteCommit() { indexSQLiteCommits.Add(1) }

// CountIndexBleveBatch records one successful per-user Bleve Index call for a mail.
func CountIndexBleveBatch() { indexBleveBatches.Add(1) }

// IndexSQLiteCommits is the number of UserIndex.IndexMail commits so far.
func IndexSQLiteCommits() uint64 { return indexSQLiteCommits.Load() }

// IndexBleveBatches is the number of successful per-user Bleve Index calls so far.
func IndexBleveBatches() uint64 { return indexBleveBatches.Load() }

func init() {
	factory.NewCounterFunc(prometheus.CounterOpts{Name: "bongo_index_sqlite_commits_total", Help: "UserIndex.IndexMail SQLite transactions committed. A delivery's header and preview writes are further SQLite commits and are not counted."},
		func() float64 { return float64(indexSQLiteCommits.Load()) })
	factory.NewCounterFunc(prometheus.CounterOpts{Name: "bongo_index_bleve_batches_total", Help: "Successful per-user Bleve Index calls for a mail. Scorch persists them asynchronously and may batch several into one bbolt commit; its merger adds commits of its own."},
		func() float64 { return float64(indexBleveBatches.Load()) })
}
