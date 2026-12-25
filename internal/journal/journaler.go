package journal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// ErrAccountMissing is returned when a domain's journal account no longer
// exists. It is an error, never a silent skip: compliance copies must not be
// lost because an account was deleted.
var ErrAccountMissing = errors.New("journal account is missing")

// Queue is the outbound queue as the journaler uses it.
type Queue interface {
	Enqueue(msg *bongov1.OutboundMessage) error
	Get(id string) (*bongov1.OutboundMessage, error)
}

// RecipientResolver maps a local address to its account id.
type RecipientResolver interface {
	ResolveRecipient(email string) (string, error)
}

// Deps are the collaborators of a Journaler. Every field except Logger and
// Now is required.
type Deps struct {
	// Settings returns a domain's journal setting, nil when it has none.
	Settings func(domain string) (*bongov1.JournalSetting, error)
	Resolver RecipientResolver
	// UserDomain returns the domain of an account's primary address and
	// whether the account exists.
	UserDomain func(userID string) (domain string, exists bool, err error)
	// AliasOf returns the target of an alias domain (store.DomainAliasOf).
	// nil means no domain is an alias.
	AliasOf func(domain string) (target string, ok bool, err error)
	Blobs   *store.BlobStore
	Applier store.RaftApplier
	// Pebble is read to find a report that an earlier attempt already wrote.
	Pebble interface {
		Get(key []byte) ([]byte, error)
	}
	Queue  Queue
	Logger *slog.Logger
	Now    func() time.Time
}

// Journaler writes journal reports.
type Journaler struct {
	d Deps
}

// New returns a Journaler.
func New(d Deps) *Journaler {
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	return &Journaler{d: d}
}

// Message is one accepted message as it is about to be enqueued.
type Message struct {
	// EnvelopeSender is the MAIL FROM, "" for the null sender.
	EnvelopeSender string
	// AuthUserID is the authenticated sending account, "" for mail from
	// outside. It decides which domain's users are "the sender"; the envelope
	// sender never does.
	AuthUserID string
	// Local are the recipients delivered to local accounts, group members
	// included; External are the relay recipients. Bcc recipients are in
	// them.
	Local    []string
	External []string
	// Groups are the group addresses the sender addressed, for the report.
	Groups []string
	// GroupMembers lists, per address in Groups, the Local recipients that are
	// there only as members of that group.
	GroupMembers map[string][]string
	// BlobHash is the message as finally sent: the whole raw message, after
	// any footer was added, without internal headers such as X-Bongo-Group.
	BlobHash string

	// ID, Done and Mark make a retry write the same report once. ID gives a
	// stable key for the report of a domain (empty means a random id; the
	// report's own id is derived from the key and the message, see reportID), Done
	// reports whether a retry already recorded it, Mark records it. All are
	// optional; SMTP has no retry key and leaves them nil.
	ID   func(domain string) string
	Done func(domain string) (bool, error)
	Mark func(domain string) error
}

// Journal writes every report the message needs. It returns an error when any
// report could not be written; the caller then refuses the message with a
// temporary error and enqueues nothing.
//
// The report writes and the later enqueues are separate Raft writes and not
// atomic: a failure after a report was written, followed by a retry by the
// sender, gives a second report. That is deliberate (a duplicate is
// recoverable, a lost copy is not).
func (j *Journaler) Journal(ctx context.Context, m Message) error {
	if j == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cache := &lookups{j: j, settings: map[string]*bongov1.JournalSetting{}, setErr: map[string]error{},
		users: map[string]string{}, domains: map[string]string{}, aliases: map[string]string{}}

	sender := Identity{}
	if m.AuthUserID != "" {
		dom, exists, err := j.d.UserDomain(m.AuthUserID)
		if err != nil {
			return fmt.Errorf("journal: sender domain: %w", err)
		}
		if exists {
			if dom, err = cache.canonicalDomain(dom); err != nil {
				return err
			}
			sender = Identity{UserID: m.AuthUserID, Domain: dom}
		}
	}
	rcpts := make([]Rcpt, 0, len(m.Local)+len(m.External))
	viaGroups := map[string][]string{} // local recipient -> domains of its groups
	for g, members := range m.GroupMembers {
		dom, err := cache.canonicalDomain(g[strings.LastIndexByte(g, '@')+1:])
		if err != nil {
			return err
		}
		for _, addr := range members {
			key := strings.ToLower(addr)
			viaGroups[key] = append(viaGroups[key], dom)
		}
	}
	for _, addr := range m.Local {
		r := Rcpt{Address: addr}
		id, err := cache.resolve(addr)
		if err != nil {
			return err
		}
		if id != "" {
			dom, err := cache.userDomain(id)
			if err != nil {
				return err
			}
			r.UserID, r.Domain = id, dom
		}
		r.GroupDomains = viaGroups[strings.ToLower(addr)]
		rcpts = append(rcpts, r)
	}
	for _, addr := range m.External {
		rcpts = append(rcpts, Rcpt{Address: addr})
	}

	reports, err := Plan(sender, rcpts, cache.setting)
	if err != nil {
		return fmt.Errorf("journal: reading settings: %w", err)
	}
	var info *Info
	var boundary string
	var errs []error
	for _, rep := range reports {
		if m.Done != nil {
			done, err := m.Done(rep.Domain)
			if err != nil {
				errs = append(errs, fmt.Errorf("journal %s: %w", rep.Domain, err))
				continue
			}
			if done {
				continue
			}
		}
		if info == nil {
			b, in, err := j.inspect(m.BlobHash)
			if err != nil {
				return fmt.Errorf("journal: %w", err)
			}
			boundary, info = b, &in
		}
		groups, err := cache.groupsFor(rep, sender, m.Groups)
		if err != nil {
			errs = append(errs, fmt.Errorf("journal %s: %w", rep.Domain, err))
			continue
		}
		if err := j.write(m, rep, groups, boundary, *info); err != nil {
			errs = append(errs, err)
			continue
		}
		if m.Mark != nil {
			if err := m.Mark(rep.Domain); err != nil {
				errs = append(errs, fmt.Errorf("journal %s: recording report: %w", rep.Domain, err))
			}
		}
	}
	return errors.Join(errs...)
}

// groupsFor lists the group addresses a report may name: all of them when the
// sender is a user of the report's domain, otherwise only groups on that
// domain or on one of its alias domains, so one tenant's group addresses never
// reach another tenant's journal.
func (l *lookups) groupsFor(rep Report, sender Identity, groups []string) ([]string, error) {
	if sender.UserID != "" && sender.Domain == rep.Domain {
		return groups, nil
	}
	var out []string
	for _, g := range groups {
		at := strings.LastIndexByte(g, '@')
		if at < 0 {
			continue
		}
		dom, err := l.canonicalDomain(g[at+1:])
		if err != nil {
			return nil, err
		}
		if dom == strings.ToLower(rep.Domain) {
			out = append(out, g)
		}
	}
	return out, nil
}

// inspect scans the original once for a boundary that does not occur in it.
func (j *Journaler) inspect(hash string) (string, Info, error) {
	for range 3 {
		b, err := NewBoundary()
		if err != nil {
			return "", Info{}, err
		}
		rc, err := j.d.Blobs.Get(hash)
		if err != nil {
			return "", Info{}, fmt.Errorf("opening message: %w", err)
		}
		in, err := Inspect(rc, b)
		_ = rc.Close()
		if err != nil {
			return "", Info{}, err
		}
		if !in.BoundaryHit {
			return b, in, nil
		}
	}
	return "", Info{}, errors.New("no free boundary")
}

func (j *Journaler) write(m Message, rep Report, groups []string, boundary string, info Info) error {
	id := ""
	if m.ID != nil {
		id = m.ID(rep.Domain)
	}
	if id == "" {
		id = uuid.NewString()
	} else {
		id = reportID(id, m, rep, groups)
	}
	external := rep.Setting.UserId == ""
	in := ReportInput{
		Domain:         rep.Domain,
		JournalAddress: rep.Setting.Address,
		EnvelopeSender: m.EnvelopeSender,
		Recipients:     rep.Recipients,
		Groups:         groups,
		Direction:      rep.Direction,
		Original:       info,
		Boundary:       boundary,
		// An external report travels over SMTP, which cannot carry a binary
		// part; it embeds a base64 copy instead.
		Binary: external && info.CTE == cteBinary,
		Now:    j.d.Now(),
	}
	built, err := BuildReport(in)
	if err != nil {
		return fmt.Errorf("journal %s: %w", rep.Domain, err)
	}
	if external {
		return j.writeExternal(rep, id, m.BlobHash, built, in.Binary, info)
	}
	return j.writeLocal(rep, id, m.BlobHash, built, info)
}

// reportID derives the id of a report from the caller's retry key and what is
// reported. A report found under its id counts as written, and the key is the
// sender's choice: without the message in the id, a key used before would leave
// a different message, or the same one to other recipients, without a report.
func reportID(key string, m Message, rep Report, groups []string) string {
	rcpts := slices.Clone(rep.Recipients)
	slices.Sort(rcpts)
	named := slices.Clone(groups)
	slices.Sort(named)
	parts, _ := json.Marshal([]any{key, m.BlobHash, m.EnvelopeSender, rcpts, named})
	return uuid.NewSHA1(uuid.NameSpaceOID, parts).String()
}

func (j *Journaler) writeLocal(rep Report, guid, original string, b *Built, info Info) error {
	user := rep.Setting.UserId
	_, exists, err := j.d.UserDomain(user)
	if err != nil {
		return fmt.Errorf("journal %s: reading journal account: %w", rep.Domain, err)
	}
	if !exists {
		j.d.Logger.Error("journal: journal account missing", "domain", rep.Domain, "user", user)
		return fmt.Errorf("journal %s: %w", rep.Domain, ErrAccountMissing)
	}
	if j.d.Pebble != nil {
		if _, err := j.d.Pebble.Get([]byte("/user/" + user + "/mail/" + guid)); err == nil {
			return nil // an earlier attempt wrote it
		} else if !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("journal %s: %w", rep.Domain, err)
		}
	}
	skeleton, err := j.d.Blobs.Put(append(bytes.Clone(b.Prefix), b.Suffix...))
	if err != nil {
		j.d.Logger.Error("journal: storing report failed", "domain", rep.Domain, "error", err)
		return fmt.Errorf("journal %s: storing report: %w", rep.Domain, err)
	}
	meta := &bongov1.MailMeta{
		Guid:       guid,
		MessageId:  b.MessageID,
		Subject:    b.Subject,
		From:       "postmaster@" + rep.Domain,
		To:         []string{rep.Setting.Address},
		ReceivedAt: j.d.Now().Unix(),
		RawMessage: &bongov1.BlobRef{
			Hash:        skeleton,
			Size:        int64(len(b.Prefix)+len(b.Suffix)) + info.Size,
			ContentType: "message/rfc822",
		},
		// The original is shared, not copied: the report is the skeleton with
		// the original blob in the middle. Blob sync and the GC follow
		// Attachments, so the original stays as long as the report does.
		Attachments: []*bongov1.BlobRef{{Hash: original, Size: info.Size, ContentType: "message/rfc822"}},
		Layout: []*bongov1.MessageSegment{
			{Kind: bongov1.MessageSegment_LITERAL, Length: int64(len(b.Prefix))},
			{Kind: bongov1.MessageSegment_ATTACHMENT, AttachmentIndex: 0},
			{Kind: bongov1.MessageSegment_LITERAL, Length: int64(len(b.Suffix))},
		},
	}
	// No rules, antispam or quota check: a report is delivered whole.
	if err := store.DeliverMail(j.d.Applier, user, "INBOX", meta, 0); err != nil {
		j.d.Logger.Error("journal: delivering report failed", "domain", rep.Domain, "user", user, "guid", guid, "error", err)
		return fmt.Errorf("journal %s: delivering report: %w", rep.Domain, err)
	}
	j.d.Logger.Debug("journal: report written", "domain", rep.Domain, "mode", "local", "guid", guid, "recipients", len(rep.Recipients))
	return nil
}

func (j *Journaler) writeExternal(rep Report, id, original string, b *Built, binary bool, info Info) error {
	if j.d.Queue == nil {
		j.d.Logger.Error("journal: outbound queue unavailable", "domain", rep.Domain)
		return fmt.Errorf("journal %s: outbound queue not configured", rep.Domain)
	}
	if _, err := j.d.Queue.Get(id); err == nil {
		return nil // an earlier attempt queued it
	}
	out := &bongov1.OutboundMessage{
		Id: id,
		// The null reverse-path: a failure to deliver the report must not
		// bounce into the domain. The report is signed for the From domain.
		SenderEmail: "",
		Recipients:  []string{rep.Setting.Address},
		Origin:      bongov1.OutboundOrigin_OUTBOUND_ORIGIN_LOCAL,
		MessageGuid: b.MessageID,
	}
	if binary {
		rc, err := j.d.Blobs.Get(original)
		if err != nil {
			return fmt.Errorf("journal %s: opening message: %w", rep.Domain, err)
		}
		defer rc.Close()
		enc := WrapBase64(rc)
		// Closing the pipe reader releases the encoder goroutine when the
		// store stops reading early.
		defer enc.Close()
		hash, _, err := j.d.Blobs.PutReader(io.MultiReader(bytes.NewReader(b.Prefix), enc, bytes.NewReader(b.Suffix)))
		if err != nil {
			j.d.Logger.Error("journal: storing report failed", "domain", rep.Domain, "error", err)
			return fmt.Errorf("journal %s: storing report: %w", rep.Domain, err)
		}
		out.BlobHash = hash
	} else {
		skeleton, err := j.d.Blobs.Put(append(bytes.Clone(b.Prefix), b.Suffix...))
		if err != nil {
			j.d.Logger.Error("journal: storing report failed", "domain", rep.Domain, "error", err)
			return fmt.Errorf("journal %s: storing report: %w", rep.Domain, err)
		}
		out.BlobHash = skeleton
		out.Attachments = []*bongov1.BlobRef{{Hash: original, Size: info.Size, ContentType: "message/rfc822"}}
		out.Layout = []*bongov1.MessageSegment{
			{Kind: bongov1.MessageSegment_LITERAL, Length: int64(len(b.Prefix))},
			{Kind: bongov1.MessageSegment_ATTACHMENT, AttachmentIndex: 0},
			{Kind: bongov1.MessageSegment_LITERAL, Length: int64(len(b.Suffix))},
		}
	}
	if err := j.d.Queue.Enqueue(out); err != nil {
		j.d.Logger.Error("journal: queueing report failed", "domain", rep.Domain, "error", err)
		return fmt.Errorf("journal %s: queueing report: %w", rep.Domain, err)
	}
	j.d.Logger.Debug("journal: report written", "domain", rep.Domain, "mode", "external", "id", id, "recipients", len(rep.Recipients))
	return nil
}

// lookups memoises the reads of one Journal call: a group of 1000 members
// resolves each address once, and each domain's setting is read once.
type lookups struct {
	j        *Journaler
	settings map[string]*bongov1.JournalSetting
	setErr   map[string]error
	users    map[string]string
	domains  map[string]string
	aliases  map[string]string
}

// canonicalDomain returns domain lower case, or its target when it is an alias
// domain.
func (l *lookups) canonicalDomain(domain string) (string, error) {
	domain = strings.ToLower(domain)
	if domain == "" {
		return "", nil
	}
	if d, ok := l.aliases[domain]; ok {
		return d, nil
	}
	out := domain
	if l.j.d.AliasOf != nil {
		target, ok, err := l.j.d.AliasOf(domain)
		if err != nil {
			return "", fmt.Errorf("journal: reading alias domain: %w", err)
		}
		if ok {
			out = target
		}
	}
	l.aliases[domain] = out
	return out, nil
}

func (l *lookups) setting(domain string) (*bongov1.JournalSetting, error) {
	if s, ok := l.settings[domain]; ok {
		return s, nil
	}
	if err, ok := l.setErr[domain]; ok {
		return nil, err
	}
	s, err := l.j.d.Settings(domain)
	if err != nil {
		l.setErr[domain] = err
		return nil, err
	}
	l.settings[domain] = s
	return s, nil
}

func (l *lookups) resolve(addr string) (string, error) {
	key := strings.ToLower(addr)
	if id, ok := l.users[key]; ok {
		return id, nil
	}
	id, err := l.j.d.Resolver.ResolveRecipient(addr)
	if err != nil {
		// Not local, unavailable or a group: not a user of any domain here.
		// Anything else (a store read failure wraps its cause; the resolver's
		// plain "not a local address" does not) must not drop the recipient
		// from a report, so it fails the call.
		if !errors.Is(err, store.ErrRecipientUnavailable) && !errors.Is(err, store.ErrRecipientGroup) && errors.Unwrap(err) != nil {
			return "", fmt.Errorf("journal: resolving recipient: %w", err)
		}
		id = ""
	}
	l.users[key] = id
	return id, nil
}

func (l *lookups) userDomain(userID string) (string, error) {
	if d, ok := l.domains[userID]; ok {
		return d, nil
	}
	d, _, err := l.j.d.UserDomain(userID)
	if err != nil {
		return "", fmt.Errorf("journal: recipient domain: %w", err)
	}
	if d, err = l.canonicalDomain(d); err != nil {
		return "", err
	}
	l.domains[userID] = d
	return d, nil
}
