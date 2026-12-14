package sqlite

import (
	"sort"
	"strings"
)

// Types the Node ops share (P4-e2). JSON shapes are core-api-v1's: stableMessageKey, mirroredMembership,
// nodeMirrorScope.

// StableMessageKey is one provider coordinate of a message (Swift's StableMessageKey).
type StableMessageKey struct {
	AccountID   string `json:"accountID"`
	MailboxPath string `json:"mailboxPath"`
	UIDValidity int64  `json:"uidValidity"`
	UID         int64  `json:"uid"`
}

// MirroredMembership is one provider coordinate of a mirrored message with the Node's lower-case flag names
// (`answered`, `deleted`, `draft`, `flagged`, `seen`). Use NewMirroredMembership (or Normalized) so Flags are
// sorted, as Swift's init sorts them.
type MirroredMembership struct {
	Key   StableMessageKey `json:"key"`
	Flags []string         `json:"flags"`
}

// NewMirroredMembership is Swift's MirroredMembership(key:flags:): the flags sorted.
func NewMirroredMembership(key StableMessageKey, flags []string) MirroredMembership {
	sorted := append([]string{}, flags...)
	sort.Strings(sorted)
	return MirroredMembership{Key: key, Flags: sorted}
}

// Normalized is m with its flags sorted.
func (m MirroredMembership) Normalized() MirroredMembership {
	return NewMirroredMembership(m.Key, m.Flags)
}

func (m MirroredMembership) has(flag string) bool {
	for _, f := range m.Flags {
		if f == flag {
			return true
		}
	}
	return false
}

// IsSeen is Swift's isSeen.
func (m MirroredMembership) IsSeen() bool { return m.has("seen") }

// IsDeleted is Swift's isDeleted.
func (m MirroredMembership) IsDeleted() bool { return m.has("deleted") }

// StoredFlags are the flags as direct IMAP sync stores them (`\seen \flagged`), sorted.
func (m MirroredMembership) StoredFlags() string {
	stored := make([]string, 0, len(m.Flags))
	for _, f := range m.Flags {
		stored = append(stored, `\`+f)
	}
	sort.Strings(stored)
	return strings.Join(stored, " ")
}

// NodeMirrorScope is the account binding every mirror write is checked against (Swift's NodeMirrorScope).
type NodeMirrorScope struct {
	AccountID        string `json:"accountID"`
	NodeID           string `json:"nodeID"`
	LogicalMailboxID string `json:"logicalMailboxID"`
}

// SearchMetadata is Swift's IncomingMessageSearchMetadata as the search projection needs it.
type SearchMetadata struct {
	To                 []string                   `json:"to"`
	Cc                 []string                   `json:"cc"`
	Bcc                []string                   `json:"bcc"`
	Attachments        []SearchMetadataAttachment `json:"attachments"`
	MessageIdentifiers []string                   `json:"messageIdentifiers"`
}

// SearchMetadataAttachment is one attachment's searchable facts (Swift's IncomingMessageAttachmentMetadata).
type SearchMetadataAttachment struct {
	Filename string  `json:"filename"`
	MIMEType *string `json:"mimeType,omitempty"`
}

// projectSearchUpsert writes a Node op's message into the search projection (`mail_search_*`) inside the op's
// transaction, as the sync commit does (SQLiteMailSearchProjectionWriter.upsert(messageID:metadata:)): the
// device's own search finds Sync Node mail too. While a commit defers its message's writes (o.search), it records
// them instead.
func projectSearchUpsert(o *OpTx, messageID string, metadata SearchMetadata) error {
	attachments := make([]attachmentMeta, 0, len(metadata.Attachments))
	for _, a := range metadata.Attachments {
		attachments = append(attachments, attachmentMeta{Filename: a.Filename, MIMEType: a.MIMEType})
	}
	meta := &searchMetadata{to: metadata.To, cc: metadata.Cc, bcc: metadata.Bcc, attachments: attachments,
		identifiers: metadata.MessageIdentifiers}
	if p := o.search; p != nil && p.messageID == messageID {
		p.metadata, p.refreshed, p.pending = meta, false, true
		return nil
	}
	return upsertSearch(o.Ctx, o.Tx, messageID, meta)
}

// projectSearchRefresh is SQLiteMailStore.refreshSearchProjectionIfIndexable(messageID:) for a Node op (recorded
// while a commit defers its message's writes).
func projectSearchRefresh(o *OpTx, messageID string) error {
	if p := o.search; p != nil && p.messageID == messageID {
		p.refreshed, p.pending = true, true
		return nil
	}
	return refreshSearchIfIndexable(o.Ctx, o.Tx, messageID)
}

// deferredSearch holds a mirror commit's search writes for its message until the commit's end (P5-f). A commit
// upserted the document once per membership and then refreshed it after the memberships and the threading, and
// the refresh rewrote the row it had just written (its mailboxes, its to/cc from the messages row), so every
// mirrored message paid two or more FTS writes: 256 messages took 210 ms to commit where 88 ms without the index.
// The writes only ever depend on the rows at the time and on the document the last upsert stored, so one write at
// the end gives the same document: the last upsert's, or, when a refresh came after it, a refresh that takes the
// upsert's metadata as the stored row's (TestDeferredMirrorSearchWriteMatchesWritingEachTime).
type deferredSearch struct {
	messageID string
	metadata  *searchMetadata // the last upsert's
	refreshed bool            // a refresh came after the last upsert (or there was none)
	pending   bool
}

// deferMirrorSearch is whether commits defer their search writes (a test turns it off to compare).
var deferMirrorSearch = true

// deferSearch starts deferring messageID's search writes; the returned end stops (call it on every path), and
// flushSearch writes what was deferred.
func (o *OpTx) deferSearch(messageID string) (end func()) {
	if !deferMirrorSearch {
		return func() {}
	}
	o.search = &deferredSearch{messageID: messageID}
	return func() { o.search = nil }
}

// flushSearch makes the deferred writes as one.
func (o *OpTx) flushSearch() error {
	p := o.search
	o.search = nil
	switch {
	case p == nil || !p.pending:
		return nil
	case !p.refreshed:
		return upsertSearch(o.Ctx, o.Tx, p.messageID, p.metadata)
	case p.metadata == nil:
		return refreshSearchIfIndexable(o.Ctx, o.Tx, p.messageID)
	}
	indexable, err := searchIndexable(o.Ctx, o.Tx, p.messageID)
	if err != nil {
		return err
	}
	if !indexable {
		_, err := o.Tx.ExecContext(o.Ctx, `DELETE FROM mail_search_documents WHERE message_id = ?`, p.messageID)
		return err
	}
	stored := storedSearchMetadata(p.metadata)
	_, err = writeSearchDocumentOver(o.Ctx, o.Tx, p.messageID, nil, false, &stored)
	return err
}

// inboxFirstMemberships is Swift's inboxFirstMemberships: INBOX (any case) first, then by path bytes,
// UIDVALIDITY and UID.
func inboxFirstMemberships(memberships []MirroredMembership) []MirroredMembership {
	sorted := append([]MirroredMembership{}, memberships...)
	sort.SliceStable(sorted, func(i, j int) bool {
		left, right := sorted[i].Key, sorted[j].Key
		leftInbox, rightInbox := strings.EqualFold(left.MailboxPath, "INBOX"), strings.EqualFold(right.MailboxPath, "INBOX")
		if leftInbox != rightInbox {
			return leftInbox
		}
		if left.MailboxPath != right.MailboxPath {
			return left.MailboxPath < right.MailboxPath // Go compares strings by bytes
		}
		if left.UIDValidity != right.UIDValidity {
			return left.UIDValidity < right.UIDValidity
		}
		return left.UID < right.UID
	})
	return sorted
}

// The confirmed-change hold's helpers the mirror's writes call (Swift's ConfirmedMailChanges), ported in
// node_confirmed*.go:
//
//	func holdingConfirmedChanges(o *OpTx, messageID string, memberships []MirroredMembership) ([]MirroredMembership, error)
//	func keepConfirmedChangeExpiryAudit(o *OpTx, accountID, nodeMessageID, messageID string) error
//	func forgetConfirmedChange(o *OpTx, messageID string) error
