package backup

import (
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// ErrUserNotFound means the address or id names no account in the snapshot.
var ErrUserNotFound = errors.New("no such account")

// Snapshot is the read-only, point-in-time view the collector needs.
// *store.PebbleSnapshot implements it.
type Snapshot interface {
	Get(key []byte) ([]byte, error)
	PrefixScan(prefix []byte) (store.Iterator, error)
}

// Collected is what a scan found besides the records it emitted.
type Collected struct {
	UserID  string
	Address string
	// Blobs are the distinct blob hashes the user's messages reference, sorted.
	Blobs []string
	Keys  int
	// AddressSkipped counts /system/address/ records that could not be
	// decoded and were passed over. AddressSkippedOwn is how many of those
	// are under the account's own primary address and so are missing from
	// the backup.
	AddressSkipped    int
	AddressSkippedOwn int
}

// Resolve finds the account an address (or a bare user id) names, reading the
// snapshot only.
func Resolve(snap Snapshot, who string) (userID, address string, err error) {
	who = strings.ToLower(strings.TrimSpace(who))
	if who == "" {
		return "", "", ErrUserNotFound
	}
	if strings.Contains(who, "@") {
		val, err := snap.Get([]byte("/system/address/" + who))
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return "", "", ErrUserNotFound
			}
			return "", "", fmt.Errorf("reading address record: %w", err)
		}
		var rec bongov1.AddressRecord
		if err := proto.Unmarshal(val, &rec); err != nil {
			return "", "", fmt.Errorf("decoding address record: %w", err)
		}
		if rec.UserId == "" {
			return "", "", ErrUserNotFound
		}
		userID = rec.UserId
	} else {
		userID = who
		if strings.Contains(userID, "/") {
			return "", "", ErrUserNotFound
		}
	}
	profile, err := readProfile(snap, userID)
	if err != nil {
		return "", "", err
	}
	return userID, profile.Email, nil
}

func readProfile(snap Snapshot, userID string) (*bongov1.UserProfile, error) {
	val, err := snap.Get([]byte("/user/" + userID + "/profile"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, ErrUserNotFound
		}
		return nil, fmt.Errorf("reading profile: %w", err)
	}
	var p bongov1.UserProfile
	if err := proto.Unmarshal(val, &p); err != nil {
		return nil, fmt.Errorf("decoding profile: %w", err)
	}
	return &p, nil
}

// excludedUserSegments are the parts of /user/{id}/ that never reach a backup.
// App passwords and device-link tickets are credentials; fetchstate is the
// worker's progress and is bound to the account's generation, so a restore
// starts it afresh.
var excludedUserSegments = []string{"apppassword/", "devicelink/", "fetchstate/"}

// Collect scans the snapshot for everything that belongs to userID and passes
// each key and value to emit, in a stable order. Prefixes always end in "/",
// so user "ab" never matches "abc".
func Collect(snap Snapshot, userID string, emit func(key, value []byte) error) (*Collected, error) {
	profile, err := readProfile(snap, userID)
	if err != nil {
		return nil, err
	}
	out := &Collected{UserID: userID, Address: profile.Email}
	blobs := map[string]struct{}{}

	// A key can be reached twice (a grant the user gave to themselves), so
	// each key is emitted once.
	seen := map[string]struct{}{}
	send := func(k, v []byte) error {
		if _, dup := seen[string(k)]; dup {
			return nil
		}
		seen[string(k)] = struct{}{}
		out.Keys++
		return emit(k, v)
	}

	// scan runs fn over every record under prefix. Errors name the kind of
	// record and the user id, never a key: keys carry addresses and folder
	// names, and these errors reach the log.
	scan := func(kind string, prefix []byte, fn func(k, v []byte) error) error {
		it, err := snap.PrefixScan(prefix)
		if err != nil {
			return fmt.Errorf("scanning %s records of user %s: %w", kind, userID, err)
		}
		for it.Next() {
			v, err := it.Value()
			if err != nil {
				_ = it.Close()
				return fmt.Errorf("reading a %s record of user %s: %w", kind, userID, err)
			}
			if err := fn(it.Key(), v); err != nil {
				_ = it.Close()
				return fmt.Errorf("%s record of user %s: %w", kind, userID, err)
			}
		}
		if err := it.Close(); err != nil {
			return fmt.Errorf("closing scan of %s records of user %s: %w", kind, userID, err)
		}
		return nil
	}

	// (a) the user's own keys.
	userPrefix := "/user/" + userID + "/"
	fetchPrefix := userPrefix + "fetch/"
	calendarPrefix := userPrefix + "calendar/"
	err = scan("account", []byte(userPrefix), func(k, v []byte) error {
		rest := string(k)[len(userPrefix):]
		for _, ex := range excludedUserSegments {
			if strings.HasPrefix(rest, ex) {
				return nil
			}
		}
		if strings.HasPrefix(string(k), fetchPrefix) {
			var acct bongov1.FetchAccount
			if err := proto.Unmarshal(v, &acct); err != nil {
				return fmt.Errorf("decoding fetch account: %w", err)
			}
			acct.Credential = nil
			cleaned, err := proto.MarshalOptions{Deterministic: true}.Marshal(&acct)
			if err != nil {
				return fmt.Errorf("encoding fetch account: %w", err)
			}
			v = cleaned
		}
		if guid, ok := strings.CutPrefix(string(k), calendarPrefix); ok && guid != "" && !strings.Contains(guid, "/") {
			cleaned, err := stripCalendarSecrets(v)
			if err != nil {
				return err
			}
			v = cleaned
		}
		if _, _, ok := store.ParseMailMetaKey(k); ok {
			var meta bongov1.MailMeta
			if err := proto.Unmarshal(v, &meta); err != nil {
				return fmt.Errorf("decoding mail meta: %w", err)
			}
			for _, h := range store.MailMetaBlobHashes(&meta) {
				blobs[h] = struct{}{}
			}
		}
		return send(k, v)
	})
	if err != nil {
		return nil, err
	}

	// (b) address records of the user, and aliases that route to them.
	// An undecodable record (any account's) is skipped and counted, not
	// fatal: one damaged record must not stop every account's backup.
	email := strings.ToLower(profile.Email)
	ownAddressKey := "/system/address/" + email
	err = scan("address", []byte("/system/address/"), func(k, v []byte) error {
		var rec bongov1.AddressRecord
		if err := proto.Unmarshal(v, &rec); err != nil {
			out.AddressSkipped++
			if string(k) == ownAddressKey {
				out.AddressSkippedOwn++
			}
			return nil
		}
		if rec.UserId != userID {
			return nil
		}
		return send(k, v)
	})
	if err != nil {
		return nil, err
	}
	err = scan("alias", []byte("/system/alias/"), func(k, v []byte) error {
		target := strings.ToLower(strings.TrimSpace(string(v)))
		if target == "" || (target != email && target != userID) {
			return nil
		}
		return send(k, v)
	})
	if err != nil {
		return nil, err
	}

	// (c) grants given, then held (reverse marker plus the forward grant).
	for _, kind := range store.ACLKinds() {
		if err := scan("grant given", store.ACLGivenPrefix(kind, userID), send); err != nil {
			return nil, err
		}
	}
	err = scan("grant held", store.ACLHeldPrefix(userID), func(k, v []byte) error {
		if err := send(k, v); err != nil {
			return err
		}
		fwd, ok := store.ACLForwardKeyOfReverse(k)
		if !ok {
			return nil
		}
		fv, err := snap.Get(fwd)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			return fmt.Errorf("reading the forward grant: %w", err)
		}
		return send(fwd, fv)
	})
	if err != nil {
		return nil, err
	}

	// (d) group memberships and the groups they name.
	var groupIDs []string
	memberPrefix := "/system/groupmember/" + userID + "/"
	err = scan("group membership", []byte(memberPrefix), func(k, v []byte) error {
		groupIDs = append(groupIDs, string(k)[len(memberPrefix):])
		return send(k, v)
	})
	if err != nil {
		return nil, err
	}
	for _, gid := range groupIDs {
		gv, err := snap.Get(store.GroupKey(gid))
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			return nil, fmt.Errorf("reading a group of user %s: %w", userID, err)
		}
		if err := send(store.GroupKey(gid), gv); err != nil {
			return nil, err
		}
	}

	for h := range blobs {
		out.Blobs = append(out.Blobs, h)
	}
	sort.Strings(out.Blobs)
	return out, nil
}

// stripCalendarSecrets removes the credentials a calendar record carries: the
// publish token (the feed capability) and the feed password hash, and the
// subscription's source URL, which may hold a token. The URL is cut to its
// scheme and host so the owner can see which feed it was; a restore must not
// fetch it as is but ask for the full URL again, and a published calendar
// comes back unpublished (publishing again makes a new link).
func stripCalendarSecrets(v []byte) ([]byte, error) {
	var cal bongov1.Calendar
	if err := proto.Unmarshal(v, &cal); err != nil {
		return nil, fmt.Errorf("decoding calendar: %w", err)
	}
	cal.Published = false
	cal.PublishToken = nil
	cal.PublishPasswordHash = ""
	if sub := cal.GetSubscription(); sub != nil {
		sub.SourceUrl = urlOrigin(sub.SourceUrl)
	}
	out, err := proto.MarshalOptions{Deterministic: true}.Marshal(&cal)
	if err != nil {
		return nil, fmt.Errorf("encoding calendar: %w", err)
	}
	return out, nil
}

// urlOrigin returns scheme://host[:port] of raw, or "" when raw does not
// parse or has no host. User information, path, query and fragment go.
func urlOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host}).String()
}
