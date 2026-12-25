package store

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// ThreadNode represents a single message in a conversation thread.
type ThreadNode struct {
	GUID       string
	MessageID  string
	InReplyTo  string
	Subject    string
	From       string
	ReceivedAt int64
	Flags      int32
	Children   []*ThreadNode
	Depth      int
}

// ThreadSummary represents a complete conversation thread.
type ThreadSummary struct {
	Root     *ThreadNode
	AllNodes []*ThreadNode
	Count    int
}

// ThreadStore builds conversation threads from In-Reply-To chains.
type ThreadStore struct {
	pebble    *PebbleStore
	mailboxes *MailboxStore
}

// NewThreadStore creates a ThreadStore.
func NewThreadStore(pebble *PebbleStore, mailboxes *MailboxStore) *ThreadStore {
	return &ThreadStore{pebble: pebble, mailboxes: mailboxes}
}

// BuildThread constructs a conversation thread starting from the given message GUID.
// It walks up In-Reply-To to find the root, then scans for all children.
func (s *ThreadStore) BuildThread(userID, mailGUID string) (*ThreadSummary, error) {
	// Build a cache of message_id -> MailMeta for all user messages.
	msgIDToMeta := &sync.Map{}
	guidToMeta := make(map[string]*bongov1.MailMeta)

	iter, err := s.pebble.PrefixScan([]byte(fmt.Sprintf("/user/%s/mail/", userID)))
	if err != nil {
		return nil, fmt.Errorf("scanning user mail: %w", err)
	}
	defer iter.Close()

	for iter.Next() {
		val, err := iter.Value()
		if err != nil {
			continue
		}
		var meta bongov1.MailMeta
		if err := proto.Unmarshal(val, &meta); err != nil {
			continue
		}
		guidToMeta[meta.Guid] = &meta
		if meta.MessageId != "" {
			msgIDToMeta.Store(meta.MessageId, &meta)
		}
	}

	// Find the starting message.
	startMeta, ok := guidToMeta[mailGUID]
	if !ok {
		return nil, fmt.Errorf("message not found: %s", mailGUID)
	}

	// Walk up to find the root.
	root := startMeta
	visited := make(map[string]bool)
	for root.InReplyTo != "" && !visited[root.InReplyTo] {
		visited[root.InReplyTo] = true
		if parent, ok := msgIDToMeta.Load(root.InReplyTo); ok {
			root = parent.(*bongov1.MailMeta)
		} else {
			break
		}
	}

	// Build tree from root.
	// Index: message_id -> children (meta objects whose InReplyTo matches)
	childIndex := make(map[string][]*bongov1.MailMeta)
	for _, meta := range guidToMeta {
		if meta.InReplyTo != "" {
			childIndex[meta.InReplyTo] = append(childIndex[meta.InReplyTo], meta)
		}
	}

	var allNodes []*ThreadNode
	rootNode := buildNode(root, childIndex, 0, make(map[string]bool, len(guidToMeta)), &allNodes)

	return &ThreadSummary{
		Root:     rootNode,
		AllNodes: allNodes,
		Count:    len(allNodes),
	}, nil
}

// maxThreadDepth bounds the depth of a thread tree; replies nested deeper are
// left out of it.
const maxThreadDepth = 1000

// buildNode recursively builds a ThreadNode tree. The headers it follows are
// the senders' own: a message can name itself or a later one as its parent, and
// several can share one Message-ID. seen holds the GUIDs already in the tree,
// so each message appears once and the walk ends. Without it a loop overflows
// the stack, which stops the process.
func buildNode(meta *bongov1.MailMeta, childIndex map[string][]*bongov1.MailMeta, depth int, seen map[string]bool, allNodes *[]*ThreadNode) *ThreadNode {
	seen[meta.Guid] = true
	node := &ThreadNode{
		GUID:       meta.Guid,
		MessageID:  meta.MessageId,
		InReplyTo:  meta.InReplyTo,
		Subject:    meta.Subject,
		From:       meta.From,
		ReceivedAt: meta.ReceivedAt,
		Flags:      meta.Flags,
		Depth:      depth,
	}
	*allNodes = append(*allNodes, node)

	if depth >= maxThreadDepth {
		return node
	}
	children := childIndex[meta.MessageId]
	sort.Slice(children, func(i, j int) bool {
		return children[i].ReceivedAt < children[j].ReceivedAt
	})

	for _, child := range children {
		if seen[child.Guid] {
			continue
		}
		childNode := buildNode(child, childIndex, depth+1, seen, allNodes)
		node.Children = append(node.Children, childNode)
	}

	return node
}

// ThreadIndex answers which thread each message of one user belongs to, from a
// single scan of the user's mail. It holds ids only, never the messages.
type ThreadIndex struct {
	msgs    map[string]threadLink // by GUID
	byMsgID map[string]string     // Message-ID to GUID, the first in key order
	named   map[string]int        // Message-ID to the number of messages naming it as an ancestor
	roots   map[string]string     // GUID to root GUID, filled by Root
}

type threadLink struct{ messageID, inReplyTo string }

// Index scans the user's mail once.
func (s *ThreadStore) Index(userID string) (*ThreadIndex, error) {
	iter, err := s.pebble.PrefixScan([]byte(fmt.Sprintf("/user/%s/mail/", userID)))
	if err != nil {
		return nil, fmt.Errorf("scanning user mail: %w", err)
	}
	defer iter.Close()

	x := &ThreadIndex{
		msgs:    map[string]threadLink{},
		byMsgID: map[string]string{},
		named:   map[string]int{},
		roots:   map[string]string{},
	}
	for iter.Next() {
		val, err := iter.Value()
		if err != nil {
			continue
		}
		var meta bongov1.MailMeta
		if err := proto.Unmarshal(val, &meta); err != nil {
			continue
		}
		x.msgs[meta.Guid] = threadLink{meta.MessageId, meta.InReplyTo}
		if _, dup := x.byMsgID[meta.MessageId]; !dup && meta.MessageId != "" {
			x.byMsgID[meta.MessageId] = meta.Guid
		}
		ancestors := map[string]bool{meta.InReplyTo: true}
		for _, id := range strings.Fields(strings.ReplaceAll(meta.References, "><", "> <")) {
			ancestors[id] = true
		}
		delete(ancestors, "")
		for id := range ancestors {
			x.named[id]++
		}
	}
	return x, nil
}

// Root returns the GUID of the message that starts guid's thread, following
// In-Reply-To. The headers are the senders' own and can form a loop, which has
// no first message; the walk stops where it closes. Every message on the way
// gets the same answer, so all lookups together walk each message once.
func (x *ThreadIndex) Root(guid string) string {
	var path []string
	onPath := map[string]bool{}
	root := guid
	for {
		if known, ok := x.roots[root]; ok {
			root = known
			break
		}
		path = append(path, root)
		onPath[root] = true
		parent, ok := x.byMsgID[x.msgs[root].inReplyTo]
		if !ok || onPath[parent] {
			break
		}
		root = parent
	}
	for _, g := range path {
		x.roots[g] = root
	}
	return root
}

// Count returns the number of messages in the thread that starts at rootGUID:
// the message itself and every one that names it as an ancestor.
func (x *ThreadIndex) Count(rootGUID string) int {
	id := x.msgs[rootGUID].messageID
	if id == "" {
		return 1
	}
	return 1 + x.named[id]
}
