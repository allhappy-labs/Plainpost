// Package unread says which message memberships the Node counts as unread, the count behind every folder's
// unread number and the app badge. It is part of the mail core's policy, and the pure twin of the SQL in
// internal/node/postgres/unread_counts.go (mailboxUnreadCountsSQL, which builds its filters from the constants here): the Protocol/unread-v1 vectors
// pin this package (TestVectorUnreadCounts), and TestVectorLiveUnreadCounts checks the SQL gives the same counts
// over the same rows in a real database.
//
// The Swift app's twin is FolderUnread in Sources/PlainpostDB/FolderUnread.swift (Tests/PlainpostDBTests/UnreadVectorTests.swift).
package unread

import "sort"

// ExcludedFlags are the membership flags that keep a membership out of the count.
var ExcludedFlags = []string{"seen", "deleted"}

// BulkMoveSource is the ingest action source whose queued moves leave the count: a bulk mail job's. It is the
// Node's ingest.BulkMailSource (internal/node/ingest pins the two together).
const BulkMoveSource = "bulk_mail"

// InFlightStates are the ingest action states of a move that hasn't finished yet.
var InFlightStates = []string{"pending", "running"}

// Membership is one membership of a message in a provider mailbox, with the message's states the count looks at.
type Membership struct {
	MessageID string
	// Mailbox is the provider mailbox ID (the IMAP LIST name).
	Mailbox string
	// Epoch is the provider mailbox epoch the membership belongs to (one per UIDVALIDITY).
	Epoch uint64
	// Flags are the membership's flags ("seen", "deleted", "flagged", …).
	Flags []string
	// RemovalConfirmed is a tombstone of the message that the provider confirmed.
	RemovalConfirmed bool
	// Moves are the message's queued ingest actions.
	Moves []Move
	// ConversationKey is the message's conversation key (node_messages.conversation_key, conversation-key-v1); ""
	// when it has none, and the message then counts as a conversation of its own.
	ConversationKey string
}

// Move is one queued ingest action of a message.
type Move struct {
	Source string
	State  string
}

// Mailbox is one provider mailbox epoch of the account. A UIDVALIDITY change retires the epoch and opens the
// next one under the same ID; the retired epoch's memberships stay until they are purged, and count nowhere.
type Mailbox struct {
	ID    string
	Epoch uint64
	// Inbox is true when the mailbox holds the provider account's inbox role.
	Inbox bool
	// Active is false for a retired epoch (a UIDVALIDITY change): it lists no count at all.
	Active bool
}

// Count is one active mailbox's unread count: Unread messages, and the Conversations they belong to (distinct
// conversation keys among them, a message without a key counting alone). The Node reports Conversations for the
// inbox only; an Inbox counts conversations, as its list shows them (the scroll-past-window design, decision 5).
type Count struct {
	Mailbox       string
	Inbox         bool
	Unread        uint64
	Conversations uint64
}

// BulkMoveInFlight reports whether move is a bulk mail job's move that hasn't finished: the device already hides
// its message, so it leaves every count.
func BulkMoveInFlight(move Move) bool {
	return move.Source == BulkMoveSource && contains(InFlightStates, move.State)
}

// CountsTowardUnread reports whether one membership counts toward its mailbox's unread number: neither seen nor
// deleted, no removal the provider confirmed, and no bulk mail move still under way. Muted, snoozed, Trash and
// Junk mail counts like any other in its own folder (a snooze moves its mail to the Snoozed folder, so it counts
// there); only the inbox rows add up to the badge.
func CountsTowardUnread(membership Membership) bool {
	for _, flag := range membership.Flags {
		if contains(ExcludedFlags, flag) {
			return false
		}
	}
	if membership.RemovalConfirmed {
		return false
	}
	for _, move := range membership.Moves {
		if BulkMoveInFlight(move) {
			return false
		}
	}
	return true
}

// Counts is the unread count of every active mailbox epoch, sorted by mailbox ID: the distinct messages with a
// membership in that mailbox and epoch that counts (a provider that lists one message twice in a mailbox counts it
// once), and the distinct conversations among them (ConversationOf). A mailbox without unread mail is listed with 0; a retired epoch isn't listed, and its memberships count
// nowhere, even under the mailbox's current epoch. Mailbox IDs compare exactly, as the SQL joins them: IMAP names
// are case-sensitive (RFC 3501 section 5.1), and the Node's import keeps the server's one spelling of INBOX.
func Counts(mailboxes []Mailbox, memberships []Membership) []Count {
	type key struct {
		mailbox string
		epoch   uint64
	}
	counted := make(map[key]map[string]bool, len(mailboxes))
	conversations := make(map[key]map[string]bool, len(mailboxes))
	for _, membership := range memberships {
		if !CountsTowardUnread(membership) {
			continue
		}
		at := key{membership.Mailbox, membership.Epoch}
		if counted[at] == nil {
			counted[at] = map[string]bool{}
			conversations[at] = map[string]bool{}
		}
		counted[at][membership.MessageID] = true
		conversations[at][ConversationOf(membership)] = true
	}
	var result []Count
	for _, mailbox := range mailboxes {
		if !mailbox.Active {
			continue
		}
		at := key{mailbox.ID, mailbox.Epoch}
		result = append(result, Count{Mailbox: mailbox.ID, Inbox: mailbox.Inbox, Unread: uint64(len(counted[at])),
			Conversations: uint64(len(conversations[at]))})
	}
	sort.Slice(result, func(left, right int) bool { return result[left].Mailbox < result[right].Mailbox })
	return result
}

// ConversationOf is the conversation a membership's message counts under: its conversation key, or, without one,
// the message itself ("message:" and its ID, which no conversation key can spell: postgres mailboxUnreadCountsSQL).
func ConversationOf(membership Membership) string {
	if membership.ConversationKey != "" {
		return membership.ConversationKey
	}
	return "message:" + membership.MessageID
}

// Badge is the push badge's count before its cap: the inbox rows' unread conversations, summed (postgres
// NotificationBadge), the number the app's Inbox counts show.
func Badge(counts []Count) uint64 {
	var badge uint64
	for _, count := range counts {
		if count.Inbox {
			badge += count.Conversations
		}
	}
	return badge
}

func contains(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}
