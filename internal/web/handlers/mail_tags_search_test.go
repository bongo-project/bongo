package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

const tagSearchRawMessage = "From: sender@example.com\r\n" +
	"To: user1@example.com\r\n" +
	"Subject: Test subject\r\n" +
	"\r\n" +
	"the quick brown pumpernickel jumped over the lazy dog\r\n"

// tagSearchEnv is a mailTagsTestEnv with a real blob store and search index.
type tagSearchEnv struct {
	*mailTagsTestEnv
	blobs  *store.BlobStore
	search *store.SearchManager
}

func newTagSearchEnv(t *testing.T, withBlobs bool) *tagSearchEnv {
	t.Helper()
	env := newMailTagsTestEnv(t)
	dir := t.TempDir()
	bs, err := store.NewBlobStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	sm, err := store.NewSearchManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sm.Close() })
	h := NewMailHandler(env.ps, nil, env.mailboxes, discardLogger())
	if withBlobs {
		h = NewMailHandler(env.ps, bs, env.mailboxes, discardLogger())
	}
	h.SetApplier(env.applier)
	h.SetTagStore(env.tags)
	h.SetSearch(sm)
	env.handler = h
	return &tagSearchEnv{mailTagsTestEnv: env, blobs: bs, search: sm}
}

// seedIndexed seeds a message whose MailMeta names rawHash (or a missing blob
// when rawHash is empty) and indexes it the way delivery does, body included.
func (env *tagSearchEnv) seedIndexed(t *testing.T, userID, mailbox, guid, rawHash string) uint32 {
	t.Helper()
	uid := env.seedMessage(t, userID, mailbox, guid, nil)
	key := []byte(fmt.Sprintf("/user/%s/mail/%s", userID, guid))
	val, err := env.ps.Get(key)
	if err != nil {
		t.Fatal(err)
	}
	var meta bongov1.MailMeta
	if err := proto.Unmarshal(val, &meta); err != nil {
		t.Fatal(err)
	}
	meta.RawMessage = &bongov1.BlobRef{Hash: rawHash, Size: int64(len(tagSearchRawMessage))}
	val, _ = proto.Marshal(&meta)
	if err := env.applier.ApplyCommand(&bongov1.RaftCommand{Op: bongov1.Op_OP_PUT, Key: key, Value: val}, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := env.search.IndexMail(userID, guid, meta.Subject, meta.From, meta.To,
		"the quick brown pumpernickel jumped over the lazy dog", meta.ReceivedAt, false, nil); err != nil {
		t.Fatal(err)
	}
	return uid
}

func searchHits(t *testing.T, sm *store.SearchManager, userID, q string) int {
	t.Helper()
	got, err := sm.Search(userID, q, 50)
	if err != nil {
		t.Fatalf("Search(%q): %v", q, err)
	}
	return len(got)
}

// TestTagChangeKeepsBodySearchable pins that tagging, singly or in bulk,
// leaves the message findable by its body now that the index stores no body to
// carry over: the handler takes the text from the blob.
func TestTagChangeKeepsBodySearchable(t *testing.T) {
	for _, bulk := range []bool{false, true} {
		t.Run(fmt.Sprintf("bulk=%v", bulk), func(t *testing.T) {
			env := newTagSearchEnv(t, true)
			hash, err := env.blobs.Put([]byte(tagSearchRawMessage))
			if err != nil {
				t.Fatal(err)
			}
			uid1 := env.seedIndexed(t, "user1", "INBOX", "m1", hash)
			uid2 := env.seedIndexed(t, "user1", "INBOX", "m2", hash)

			if got := searchHits(t, env.search, "user1", "pumpernickel"); got != 2 {
				t.Fatalf("setup: body hits = %d, want 2", got)
			}

			var w interface{ Result() *http.Response }
			if bulk {
				rec := doBulkTagsRequest(t, env.handler, "user1", map[string]any{
					"action": "add", "tags": []string{"work"},
					"message_ids": []map[string]any{{"mailbox": "INBOX", "uid": uid1}, {"mailbox": "INBOX", "uid": uid2}},
				})
				w = rec
			} else {
				w = doTagsRequest(t, env.handler, "user1", "INBOX", uid1, map[string]any{"action": "add", "tags": []string{"work"}})
			}
			if code := w.Result().StatusCode; code != http.StatusOK {
				t.Fatalf("status = %d", code)
			}

			want := 2
			if !bulk {
				want = 1
			}
			if got := searchHits(t, env.search, "user1", "pumpernickel"); got != 2 {
				t.Errorf("body hits after tagging = %d, want 2: tagging destroyed searchability", got)
			}
			if got := searchHits(t, env.search, "user1", "tags:work"); got != want {
				t.Errorf("tags:work hits = %d, want %d: the tag did not reach the index", got, want)
			}
		})
	}
}

// TestTagChangeWithUnreadableBlobDoesNotBlankBody pins the degraded path: the
// request still succeeds and the tag lands in Pebble, and the Bleve document is
// left alone rather than re-indexed with an empty body.
func TestTagChangeWithUnreadableBlobDoesNotBlankBody(t *testing.T) {
	tests := []struct {
		name      string
		withBlobs bool
		rawHash   string
	}{
		{"blob missing from the store", true, strings.Repeat("a", 64)},
		{"no blob store", false, strings.Repeat("a", 64)},
	}
	for _, tt := range tests {
		for _, bulk := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/bulk=%v", tt.name, bulk), func(t *testing.T) {
				env := newTagSearchEnv(t, tt.withBlobs)
				uid := env.seedIndexed(t, "user1", "INBOX", "m1", tt.rawHash)

				code := 0
				if bulk {
					code = doBulkTagsRequest(t, env.handler, "user1", map[string]any{
						"action": "add", "tags": []string{"work"},
						"message_ids": []map[string]any{{"mailbox": "INBOX", "uid": uid}},
					}).Code
				} else {
					code = doTagsRequest(t, env.handler, "user1", "INBOX", uid, map[string]any{"action": "add", "tags": []string{"work"}}).Code
				}
				if code != http.StatusOK {
					t.Fatalf("status = %d, want 200", code)
				}

				val, err := env.ps.Get([]byte("/user/user1/mail/m1"))
				if err != nil {
					t.Fatal(err)
				}
				var meta bongov1.MailMeta
				if err := proto.Unmarshal(val, &meta); err != nil {
					t.Fatal(err)
				}
				b, _ := json.Marshal(meta.Tags)
				if string(b) != `["work"]` {
					t.Errorf("tags in Pebble = %s, want [work]", b)
				}
				if got := searchHits(t, env.search, "user1", "pumpernickel"); got != 1 {
					t.Errorf("body hits = %d, want 1: an unreadable blob blanked the indexed body", got)
				}
			})
		}
	}
}
