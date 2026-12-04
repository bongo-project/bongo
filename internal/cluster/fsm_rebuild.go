package cluster

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"

	"github.com/bongo-project/bongo/internal/store"
)

// rebuildDerivedIndexes scans all Pebble keys and rebuilds SQLite and Bleve indexes.
// Called after Restore() to ensure derived indexes are consistent with the primary store.
func rebuildDerivedIndexes(ps *store.PebbleStore, blobs *store.BlobStore, metadata *store.MetadataManager, search SearchIndexer, logger *slog.Logger) error {
	// Rebuild user profiles into system.db.
	profileCount, err := rebuildProfiles(ps, metadata, search, logger)
	if err != nil {
		return err
	}

	// Rebuild mail indexes, and the contact and event documents that share
	// the per-user Bleve index.
	counts, err := rebuildMail(ps, blobs, metadata, search, logger)
	if err != nil {
		return err
	}

	// The per-user indexes now hold everything the current mapping needs. A
	// crash before this point leaves the mapping stale, so the next start
	// resets and rebuilds again.
	if mm, ok := search.(mappingManager); ok && search != nil && mm.MappingStale() {
		if err := mm.MarkMappingCurrent(); err != nil {
			return fmt.Errorf("recording search mapping version: %w", err)
		}
	}

	logger.Info("fsm: derived indexes rebuilt", "profiles", profileCount, "mails", counts.mails,
		"contacts", counts.contacts, "events", counts.events)
	return nil
}

// mappingManager is implemented by a search index whose per-user mapping is
// versioned (store.SearchManager). Test indexers need not implement it.
type mappingManager interface {
	MappingVersion() int
	MappingStale() bool
	ResetUserIndexes() error
	MarkMappingCurrent() error
}

// contactEventIndexer is the Bleve-only re-index of contacts and events, which
// the rebuild needs after a reset because only the stores write those
// documents.
type contactEventIndexer interface {
	IndexContact(userID, guid, displayName, email, phone, company string) error
	IndexEvent(userID, guid, title, description, location string, startTime, endTime int64) error
}

// rebuildCounts is what one rebuild pass indexed.
type rebuildCounts struct {
	mails, contacts, events int
}

const (
	rebuildProgressEvery    = 10 * time.Second
	rebuildProgressMessages = 10000
)

// forEachProfile calls fn for every parseable /user/{id}/profile record.
// Unreadable or unparseable records are logged and skipped.
func forEachProfile(ps *store.PebbleStore, logger *slog.Logger, fn func(userID string, profile *bongov1.UserProfile)) error {
	iter, err := ps.PrefixScan([]byte("/user/"))
	if err != nil {
		return err
	}
	defer iter.Close()

	for iter.Next() {
		key := string(iter.Key())
		// Exactly /user/{id}/profile, as in runDerivedIndexes. A suffix match
		// would also take /user/{id}/tag/profile and
		// /user/{id}/bayes/{cat}/profile and index them as the user's profile.
		parts := strings.SplitN(key, "/", 5)
		if len(parts) != 4 || parts[3] != "profile" {
			continue
		}

		val, err := iter.Value()
		if err != nil {
			logger.Warn("fsm rebuild: error reading profile value", "key", key, "error", err)
			continue
		}

		userID := parts[2]

		var profile bongov1.UserProfile
		if err := proto.Unmarshal(val, &profile); err != nil {
			logger.Warn("fsm rebuild: failed to parse UserProfile", "user", userID, "error", err)
			continue
		}
		fn(userID, &profile)
	}
	return nil
}

// profileEnabled is the users.enabled value derived from a Pebble profile. The
// profile is the source of truth, so a stale row can never re-enable an account.
func profileEnabled(profile *bongov1.UserProfile) int {
	if profile.Disabled {
		return 0
	}
	return 1
}

func rebuildProfiles(ps *store.PebbleStore, metadata *store.MetadataManager, search SearchIndexer, logger *slog.Logger) (int, error) {
	count := 0
	err := forEachProfile(ps, logger, func(userID string, profile *bongov1.UserProfile) {
		enabled := profileEnabled(profile)
		if metadata != nil && metadata.System != nil {
			_, err := metadata.System.DB().Exec(`
				INSERT INTO users (id, username, display_name, enabled, created_at, modified_at)
				VALUES (?, ?, ?, ?, unixepoch(), unixepoch())
				ON CONFLICT(id) DO UPDATE SET
					display_name = excluded.display_name,
				enabled = excluded.enabled,
					modified_at = unixepoch()
			`, userID, profile.Email, profile.DisplayName, enabled)
			if err != nil {
				logger.Warn("fsm rebuild: failed to update system.db user", "user", userID, "error", err)
			}
		}

		// Index in Bleve GAL.
		if search != nil {
			if err := search.IndexProfile(userID, profile.Email, profile.DisplayName); err != nil {
				logger.Warn("fsm rebuild: failed to index profile", "user", userID, "error", err)
			}
		}

		count++
	})
	return count, err
}

// ReconcileUserEnabled makes users.enabled in system.db agree with the Pebble
// profiles. FSM replay skips entries up to the persisted applied index, so a
// node that restarts without a snapshot would otherwise keep a stale
// enabled=1 row for an account disabled while the index was behind. It only
// UPDATEs existing rows (no inserts, no search work) and returns how many it
// changed. Call it before the Raft node starts so it cannot race FSM applies.
func ReconcileUserEnabled(ps *store.PebbleStore, metadata *store.MetadataManager, logger *slog.Logger) (int, error) {
	if metadata == nil || metadata.System == nil {
		return 0, nil
	}
	changed := 0
	err := forEachProfile(ps, logger, func(userID string, profile *bongov1.UserProfile) {
		enabled := profileEnabled(profile)
		res, err := metadata.System.DB().Exec(
			`UPDATE users SET enabled = ?, modified_at = unixepoch() WHERE id = ? AND enabled <> ?`,
			enabled, userID, enabled)
		if err != nil {
			logger.Warn("fsm reconcile: failed to update users.enabled", "user", userID, "error", err)
			return
		}
		if n, err := res.RowsAffected(); err == nil {
			changed += int(n)
		}
	})
	return changed, err
}

// mailBorrower is implemented by a search index that can lend one user's index
// to a background walk (store.SearchManager). rebuildMail uses it when
// available so a rebuild never holds more than one per-user index open and
// does not flush the live cache; other indexers are called per message.
type mailBorrower interface {
	BorrowMail(userID string) (*store.BorrowedMailIndex, func(), error)
}

// rebuildMailScope holds the per-user databases a rebuild has borrowed. The
// scan visits a user's mail keys together, so it switches on a change of user,
// releasing the previous user first: at most one SQLite database and one
// search index are pinned at any time, and every return path calls close.
type rebuildMailScope struct {
	metadata *store.MetadataManager
	borrower mailBorrower
	logger   *slog.Logger

	userID     string
	sqlite     *store.UserIndex
	releaseSQL func()
	bleve      *store.BorrowedMailIndex
	releaseIdx func()
}

func (sc *rebuildMailScope) close() {
	if sc.releaseSQL != nil {
		sc.releaseSQL()
	}
	if sc.bleve != nil {
		sc.flush()
	}
	if sc.releaseIdx != nil {
		sc.releaseIdx()
	}
	sc.sqlite, sc.releaseSQL, sc.bleve, sc.releaseIdx = nil, nil, nil, nil
}

// flush writes the current user's queued mail documents.
func (sc *rebuildMailScope) flush() {
	n := sc.bleve.Pending()
	if err := sc.bleve.Flush(); err != nil {
		sc.logger.Warn("fsm rebuild: failed to index mail in bleve", "user", sc.userID, "messages", n, "error", err)
	}
}

// use makes userID the current user, borrowing its databases.
func (sc *rebuildMailScope) use(userID string) (switched bool) {
	if sc.userID == userID {
		return false
	}
	sc.close()
	sc.userID = userID
	if sc.metadata != nil {
		idx, release, err := sc.metadata.Borrow(userID)
		if err != nil {
			sc.logger.Warn("fsm rebuild: failed to open user sqlite index", "user", userID, "error", err)
		} else {
			sc.sqlite, sc.releaseSQL = idx, release
		}
	}
	if sc.borrower != nil {
		idx, release, err := sc.borrower.BorrowMail(userID)
		if err != nil {
			sc.logger.Warn("fsm rebuild: failed to open user search index", "user", userID, "error", err)
		} else {
			sc.bleve, sc.releaseIdx = idx, release
		}
	}
	return true
}

func rebuildMail(ps *store.PebbleStore, blobs *store.BlobStore, metadata *store.MetadataManager, search SearchIndexer, logger *slog.Logger) (rebuildCounts, error) {
	var counts rebuildCounts
	iter, err := ps.PrefixScan([]byte("/user/"))
	if err != nil {
		return counts, err
	}
	defer iter.Close()

	scope := &rebuildMailScope{metadata: metadata, logger: logger}
	if b, ok := search.(mailBorrower); ok && search != nil {
		scope.borrower = b
	}
	defer scope.close()

	started := time.Now()
	lastLog := started
	lastCount := 0
	users := 0
	progress := func() {
		logger.Info("fsm rebuild: progress", "users", users, "mails", counts.mails,
			"contacts", counts.contacts, "events", counts.events,
			"elapsed", time.Since(started).Round(time.Second).String())
		lastLog = time.Now()
		lastCount = counts.mails
	}
	// The user's addresses, looked up once per user rather than per message.
	addrs := make(map[string]map[string]bool)
	pebbleAddrs := pebbleUserAddresses(ps, logger)
	for iter.Next() {
		key := string(iter.Key())
		parts := strings.SplitN(key, "/", 5) // ["", "user", "{id}", "mail", "{guid}"]
		if len(parts) < 5 {
			continue
		}
		userID := parts[2]
		guid := parts[4]
		switch parts[3] {
		case "mail":
		case "contact", "event":
			if search != nil {
				if scope.use(userID) {
					users++
				}
				rebuildContactEvent(scope, search, parts[3], userID, iter, logger, &counts)
			}
			continue
		default:
			continue
		}

		val, err := iter.Value()
		if err != nil {
			logger.Warn("fsm rebuild: error reading mail value", "key", key, "error", err)
			continue
		}

		var meta bongov1.MailMeta
		if err := proto.Unmarshal(val, &meta); err != nil {
			logger.Warn("fsm rebuild: failed to parse MailMeta", "user", userID, "guid", guid, "error", err)
			continue
		}

		if scope.use(userID) {
			users++
		}

		// Index into per-user SQLite.
		if scope.sqlite != nil {
			if err := scope.sqlite.IndexMail(guid, meta.Subject, meta.From, meta.ReceivedAt, meta.GetRawMessage().GetSize()); err != nil {
				logger.Warn("fsm rebuild: failed to index mail in sqlite", "user", userID, "guid", guid, "error", err)
			} else {
				mine, ok := addrs[userID]
				if !ok {
					// The addresses table is not part of this rebuild, so it
					// may lag the Pebble records the scan above already read.
					extra, aerr := metadata.UserAddresses(userID)
					if aerr != nil {
						logger.Warn("fsm rebuild: failed to read user addresses", "user", userID, "error", aerr)
					}
					mine = pebbleAddrs[userID]
					if mine == nil {
						mine = make(map[string]bool)
					}
					for a := range extra {
						mine[a] = true
					}
					addrs[userID] = mine
				}
				if err := fillMailHeaders(scope.sqlite, guid, &meta, mine, false); err != nil {
					logger.Warn("fsm rebuild: failed to index mail headers", "user", userID, "guid", guid, "error", err)
				}
			}
		}

		// Same content extraction as the live indexer, so a rebuilt index is
		// equivalent to one built incrementally. Without the body a restore
		// silently produced an index that could not answer body searches.
		var body string
		if metadata != nil || search != nil {
			var (
				preview string
				hasAtt  bool
				ok      bool
			)
			body, preview, hasAtt, ok = mailContent(blobs, &meta, logger)
			if ok && scope.sqlite != nil {
				if err := scope.sqlite.SetMailPreview(guid, preview, hasAtt); err != nil {
					logger.Warn("fsm rebuild: failed to store mail preview", "user", userID, "guid", guid, "error", err)
				}
			}
		}

		// Index into Bleve.
		if search != nil {
			hasAttachment := len(meta.Attachments) > 0
			var err error
			switch {
			case scope.bleve != nil:
				// Batched: one Bleve write per DefaultBatchDocs messages, and
				// the rest when the scan moves to the next user.
				err = scope.bleve.QueueMail(guid, meta.Subject, meta.From, meta.To, body, meta.ReceivedAt, hasAttachment, meta.Tags)
			case scope.borrower == nil:
				err = search.IndexMail(userID, guid, meta.Subject, meta.From, meta.To, body, meta.ReceivedAt, hasAttachment, meta.Tags)
			default:
				err = fmt.Errorf("search index unavailable")
			}
			if err != nil {
				logger.Warn("fsm rebuild: failed to index mail in bleve", "user", userID, "guid", guid, "error", err)
			}
		}

		counts.mails++
		if counts.mails-lastCount >= rebuildProgressMessages || time.Since(lastLog) >= rebuildProgressEvery {
			progress()
		}
	}

	return counts, nil
}

// rebuildContactEvent re-indexes one contact or event record into the user's
// Bleve index, with the fields ContactStore and EventStore index.
func rebuildContactEvent(scope *rebuildMailScope, search SearchIndexer, kind, userID string, iter store.Iterator, logger *slog.Logger, counts *rebuildCounts) {
	val, err := iter.Value()
	if err != nil {
		logger.Warn("fsm rebuild: error reading "+kind+" value", "user", userID, "error", err)
		return
	}
	switch kind {
	case "contact":
		var c bongov1.Contact
		if err := proto.Unmarshal(val, &c); err != nil {
			logger.Warn("fsm rebuild: failed to parse Contact", "user", userID, "error", err)
			return
		}
		switch {
		case scope.bleve != nil:
			err = scope.bleve.IndexContact(c.Guid, c.DisplayName, c.Email, c.Phone, c.Company)
		case scope.borrower == nil:
			ci, ok := search.(contactEventIndexer)
			if !ok {
				return
			}
			err = ci.IndexContact(userID, c.Guid, c.DisplayName, c.Email, c.Phone, c.Company)
		default:
			err = fmt.Errorf("search index unavailable")
		}
		if err != nil {
			logger.Warn("fsm rebuild: failed to index contact in bleve", "user", userID, "guid", c.Guid, "error", err)
			return
		}
		counts.contacts++
	case "event":
		var e bongov1.Event
		if err := proto.Unmarshal(val, &e); err != nil {
			logger.Warn("fsm rebuild: failed to parse Event", "user", userID, "error", err)
			return
		}
		switch {
		case scope.bleve != nil:
			err = scope.bleve.IndexEvent(e.Guid, e.Title, e.Description, e.Location, e.StartTime, e.EndTime)
		case scope.borrower == nil:
			ci, ok := search.(contactEventIndexer)
			if !ok {
				return
			}
			err = ci.IndexEvent(userID, e.Guid, e.Title, e.Description, e.Location, e.StartTime, e.EndTime)
		default:
			err = fmt.Errorf("search index unavailable")
		}
		if err != nil {
			logger.Warn("fsm rebuild: failed to index event in bleve", "user", userID, "guid", e.Guid, "error", err)
			return
		}
		counts.events++
	}
}

// pebbleUserAddresses groups the /system/address/ records by owning user. It
// is the source of truth that the derived addresses table mirrors.
func pebbleUserAddresses(ps *store.PebbleStore, logger *slog.Logger) map[string]map[string]bool {
	out := make(map[string]map[string]bool)
	const prefix = "/system/address/"
	iter, err := ps.PrefixScan([]byte(prefix))
	if err != nil {
		logger.Warn("fsm rebuild: scanning addresses failed", "error", err)
		return out
	}
	defer iter.Close()
	for iter.Next() {
		val, err := iter.Value()
		if err != nil {
			continue
		}
		var rec bongov1.AddressRecord
		if err := proto.Unmarshal(val, &rec); err != nil || rec.UserId == "" {
			continue
		}
		if out[rec.UserId] == nil {
			out[rec.UserId] = make(map[string]bool)
		}
		out[rec.UserId][store.NormaliseAddress(strings.TrimPrefix(string(iter.Key()), prefix))] = true
	}
	return out
}

// ReconcileOrphanUsers deletes users rows (and their aliases rows and GAL
// entries) whose /user/{id}/profile is absent from Pebble. Such a row blocks
// CheckAddressFree for an address no account owns. Only a definite not-found
// counts as absent: any other read error skips the row, because deleting on an
// I/O error would drop live accounts. Call it before the Raft node starts, on
// every node: replay or a snapshot restore re-creates any row whose profile
// has simply not been applied yet. Returns the number of users rows removed.
func ReconcileOrphanUsers(ps *store.PebbleStore, metadata *store.MetadataManager, search SearchIndexer, logger *slog.Logger) (int, error) {
	if metadata == nil || metadata.System == nil {
		return 0, nil
	}
	ids, err := metadata.System.ListUserIDs()
	if err != nil {
		return 0, fmt.Errorf("listing users: %w", err)
	}
	db := metadata.System.DB()
	removed := 0
	for _, id := range ids {
		if _, err := ps.Get([]byte("/user/" + id + "/profile")); err == nil {
			continue
		} else if !errors.Is(err, store.ErrNotFound) {
			logger.Warn("orphan users reconcile: profile check failed", "user", id, "error", err)
			continue
		}
		if _, err := db.Exec("DELETE FROM users WHERE id = ?", id); err != nil {
			logger.Warn("orphan users reconcile: deleting users row failed", "user", id, "error", err)
			continue
		}
		removed++
		if _, err := db.Exec("DELETE FROM aliases WHERE target_user_id = ?", id); err != nil {
			logger.Warn("orphan users reconcile: deleting aliases failed", "user", id, "error", err)
		}
		if search != nil {
			if err := search.DeleteProfile(id); err != nil {
				logger.Warn("orphan users reconcile: deleting GAL entry failed", "user", id, "error", err)
			}
		}
	}
	return removed, nil
}
