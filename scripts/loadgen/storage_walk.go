package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// The classes a data directory's files fall into. Every file and directory
// lands in exactly one, "other" included, so the classes always sum to the
// total.
const (
	clsBlobs         = "blobs"
	clsPebble        = "pebble"
	clsSQLiteUser    = "sqlite_user"
	clsSQLiteUserWAL = "sqlite_user_wal"
	clsSQLiteUserSHM = "sqlite_user_shm"
	clsSQLiteSystem  = "sqlite_system"
	clsBleveUser     = "bleve_user"
	clsBleveGAL      = "bleve_gal"
	clsSpool         = "spool"
	clsRaftSnapshots = "raft_snapshots"
	clsMarkers       = "markers"
	clsOther         = "other"
)

// storageClasses is the report order.
var storageClasses = []string{
	clsBlobs, clsPebble, clsSQLiteUser, clsSQLiteUserWAL, clsSQLiteUserSHM, clsSQLiteSystem,
	clsBleveUser, clsBleveGAL, clsSpool, clsRaftSnapshots, clsMarkers, clsOther,
}

// classifyPath maps a path relative to the data directory, with forward slashes,
// to its class. A directory takes the class of the files it holds, so a blob
// fan-out directory counts as blobs.
func classifyPath(rel string) string {
	first, rest, _ := strings.Cut(rel, "/")
	switch first {
	case "blobs":
		return clsBlobs
	case "pebble":
		return clsPebble
	case "spool":
		return clsSpool
	case "raft-snapshots":
		return clsRaftSnapshots
	case "bulkload.incomplete", "derived-indexes.clean":
		return clsMarkers
	case "metadata":
		switch {
		case rest == "users" || strings.HasPrefix(rest, "users/"):
			base := rest
			switch {
			case strings.HasSuffix(base, "-wal"):
				return clsSQLiteUserWAL
			case strings.HasSuffix(base, "-shm"):
				return clsSQLiteUserSHM
			}
			return clsSQLiteUser
		default:
			// metadata itself, system.db and its -wal and -shm.
			return clsSQLiteSystem
		}
	case "search":
		if rest == "gal" || strings.HasPrefix(rest, "gal/") {
			return clsBleveGAL
		}
		return clsBleveUser
	}
	return clsOther
}

// measure is the cost of one set of files.
type measure struct {
	Files      int64 `json:"files"`
	Dirs       int64 `json:"dirs"`
	Apparent   int64 `json:"apparent_bytes"`
	Allocated  int64 `json:"allocated_bytes"`
	LinkedSkip int64 `json:"hard_links_skipped,omitempty"`
}

// Inodes is the files plus the directories: each uses one.
func (m measure) Inodes() int64 { return m.Files + m.Dirs }

func (m *measure) add(o measure) {
	m.Files += o.Files
	m.Dirs += o.Dirs
	m.Apparent += o.Apparent
	m.Allocated += o.Allocated
	m.LinkedSkip += o.LinkedSkip
}

// walkResult is one walk of a data directory.
type walkResult struct {
	Classes map[string]*measure `json:"classes"`
	Total   measure             `json:"total"`
	// AllocatedKnown is false when the platform cannot report allocated
	// blocks; Allocated then equals Apparent.
	AllocatedKnown bool `json:"allocated_known"`
}

// class returns the measure of a class, never nil.
func (w *walkResult) class(name string) measure {
	if m := w.Classes[name]; m != nil {
		return *m
	}
	return measure{}
}

func (w *walkResult) addTo(cls string, m measure) {
	c := w.Classes[cls]
	if c == nil {
		c = &measure{}
		w.Classes[cls] = c
	}
	c.add(m)
	w.Total.add(m)
}

type fileKey struct{ dev, ino uint64 }

// walkDataDir classifies and totals everything under root. It uses Lstat and
// never follows a symlink (a link counts as the small file it is). A file with
// several hard links counts once, by device and inode: Raft snapshots are
// Pebble checkpoints, which link the tables.
func walkDataDir(root string) (*walkResult, error) {
	res := &walkResult{Classes: map[string]*measure{}, AllocatedKnown: true}
	seen := map[fileKey]bool{}
	if _, err := os.Lstat(root); err != nil {
		return nil, fmt.Errorf("walk %s: %w", root, err)
	}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			// A file that vanishes while a store is open (a temporary table)
			// is not an error.
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if path == root {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return fmt.Errorf("relative path: %w", err)
		}
		info, err := d.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("stat %s: %w", rel, err)
		}
		cls := classifyPath(filepath.ToSlash(rel))
		alloc, known := fileAllocated(info)
		if !known {
			res.AllocatedKnown = false
			alloc = info.Size()
		}
		if info.IsDir() {
			res.addTo(cls, measure{Dirs: 1, Allocated: alloc})
			return nil
		}
		if dev, ino, ok := fileIdentity(info); ok && info.Mode().IsRegular() {
			k := fileKey{dev, ino}
			if seen[k] {
				res.addTo(cls, measure{LinkedSkip: 1})
				return nil
			}
			seen[k] = true
		}
		res.addTo(cls, measure{Files: 1, Apparent: info.Size(), Allocated: alloc})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk %s: %w", root, err)
	}
	if !res.AllocatedKnown {
		for _, c := range res.Classes {
			c.Allocated = c.Apparent
		}
		res.Total.Allocated = res.Total.Apparent
	}
	return res, nil
}

// dirMeasure totals one directory tree (for a single index or account).
func dirMeasure(dir string) (measure, error) {
	w, err := walkDataDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return measure{}, nil
		}
		return measure{}, err
	}
	return w.Total, nil
}

// accountFootprint counts the files and inodes one account owns on disk, from
// its own metadata and search entries (Pebble and the blob store are shared,
// so they are not part of it).
func accountFootprint(dataDir, userID string) (measure, error) {
	var total measure
	entries, err := os.ReadDir(filepath.Join(dataDir, "metadata", "users"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return total, fmt.Errorf("read metadata users: %w", err)
	}
	for _, e := range entries {
		if e.Name() != userID+".db" && !strings.HasPrefix(e.Name(), userID+".db-") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		alloc, known := fileAllocated(info)
		if !known {
			alloc = info.Size()
		}
		total.add(measure{Files: 1, Apparent: info.Size(), Allocated: alloc})
	}
	idx, err := dirMeasure(filepath.Join(dataDir, "search", "users", userID))
	if err != nil {
		return total, err
	}
	total.add(idx)
	return total, nil
}
