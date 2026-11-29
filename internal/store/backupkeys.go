package store

import (
	"strings"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// MailMetaBlobHashes returns every blob hash a MailMeta references: the raw
// message (the skeleton of a split message) and each attachment blob. It is
// the one definition of "which blobs does this message need", shared by the
// blob GC's reference set and the account backup so the two cannot drift.
func MailMetaBlobHashes(meta *bongov1.MailMeta) []string {
	var out []string
	if meta.GetRawMessage().GetHash() != "" {
		out = append(out, meta.RawMessage.Hash)
	}
	for _, att := range meta.GetAttachments() {
		if att.GetHash() != "" {
			out = append(out, att.Hash)
		}
	}
	return out
}

// ACLKinds lists the grant kinds, in a fixed order.
func ACLKinds() []string { return append([]string(nil), aclKinds...) }

// ACLGivenPrefix is the prefix of every forward grant key an owner has given
// for one kind. It ends in "/", so owner "ab" never matches "abc".
func ACLGivenPrefix(kind, owner string) []byte { return aclOwnerPrefix(kind, owner) }

// ACLHeldPrefix is the prefix of the reverse markers of every grant a user
// holds directly (not through a group). It ends in "/".
func ACLHeldPrefix(userID string) []byte { return aclGranteePrefix(GranteeUser(userID)) }

// ACLForwardKeyOfReverse returns the forward key that a reverse marker names.
// ok is false when the key is not a well-formed reverse marker.
func ACLForwardKeyOfReverse(revKey []byte) (fwd []byte, ok bool) {
	if !strings.HasPrefix(string(revKey), "/aclrev/") {
		return nil, false
	}
	ref, ok := parseACLKey(string(revKey))
	if !ok {
		return nil, false
	}
	return ref.forwardKey(), true
}
