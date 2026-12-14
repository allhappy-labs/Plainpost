package postgres

import (
	"bytes"
	"context"
	"sort"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/policy/unread"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// MailboxUnreadCountRow is the unread count of one active provider mailbox: its unread messages, and the
// conversations they belong to.
type MailboxUnreadCountRow struct {
	LogicalMailbox identity.LogicalMailboxID
	MailboxPath    string // provider mailbox ID (IMAP LIST name), as the mirror stores it
	Inbox          bool   // the mailbox holds the provider account's inbox role
	Unread         uint64
	// UnreadConversations is the distinct conversation keys among the unread messages, a message without a key
	// counting alone (unread.ConversationOf); the apps' Inbox counts it.
	UnreadConversations uint64
}

// unreadConversationSQL is the conversation an unread membership's message counts under (unread.ConversationOf):
// its conversation key, or "message:" and its ID, which no key spells (0106's CHECK).
const unreadConversationSQL = `COALESCE(message.conversation_key, 'message:' || membership.message_id)`

// unreadConversationJoinSQL joins each counted membership's message, for its conversation key.
const unreadConversationJoinSQL = `LEFT JOIN node_messages AS message ON message.account_id=membership.account_id AND message.id=membership.message_id`

// mailboxUnreadCountsSQL is the one unread count the Node reports: per active
// provider mailbox epoch, the distinct messages with a membership there that
// is neither seen nor deleted, leaving out messages whose removal the
// provider confirmed (as the client projection does), and messages a bulk
// mail job is still moving (a queued or running bulk_mail action; the device
// already hides them, and the provider sync after the job shows where they went). A provider that lists
// one message twice in a mailbox counts it once, as a device does. Each row
// also counts the conversations of its unread messages (distinct conversation
// keys, a message without one counting alone): the push badge is the sum of
// the inbox rows' conversations (NotificationBadge), and the mail-mode unread
// counts route lists the rows, so the badge and the apps' Inbox counts agree.
//
// unread.CountsTowardUnread and unread.Counts are its pure twin, and its filters
// are built from that package's constants; TestVectorLiveUnreadCounts checks
// both give the same counts over the Protocol/unread-v1 vectors.
var mailboxUnreadCountsSQL = `SELECT provider.logical_mailbox,provider.provider_mailbox_id,
		EXISTS (SELECT 1 FROM node_provider_mailbox_roles AS role WHERE role.account_id=provider.account_id AND role.logical_mailbox=provider.logical_mailbox AND role.provider_mailbox_id=provider.provider_mailbox_id AND role.provider_epoch=provider.epoch AND role.special_use='inbox') AS inbox,
		COUNT(DISTINCT membership.message_id) AS unread,
		COUNT(DISTINCT ` + unreadConversationSQL + `) FILTER (WHERE membership.message_id IS NOT NULL) AS conversations
	FROM node_provider_mailboxes AS provider
	LEFT JOIN node_memberships AS membership
		ON membership.account_id=provider.account_id
		AND membership.logical_mailbox=provider.logical_mailbox
		AND membership.provider_mailbox_id=provider.provider_mailbox_id
		AND membership.epoch=provider.epoch
		AND ` + unreadMembershipSQL + `
		AND NOT EXISTS (SELECT 1 FROM node_tombstones AS tombstone WHERE tombstone.account_id=membership.account_id AND tombstone.message_id=membership.message_id AND tombstone.provider_confirmed)
		AND NOT EXISTS (SELECT 1 FROM node_ingest_actions AS bulk WHERE bulk.account_id=membership.account_id AND bulk.message_id=membership.message_id AND bulk.state IN (` + sqlStringList(unread.InFlightStates) + `) AND bulk.source='` + unread.BulkMoveSource + `')
	` + unreadConversationJoinSQL + `
	WHERE provider.account_id=$1 AND provider.active
	GROUP BY provider.account_id,provider.logical_mailbox,provider.provider_mailbox_id,provider.epoch`

// unreadMembershipSQL is "the membership is neither seen nor deleted", written exactly as the predicate of the
// node_memberships_unread index (0114), so the planner can prove a count may read that index: the unread
// memberships alone, not every membership with its flags opened (NA-8). TestLiveUnreadCountsReadTheUnreadIndex
// holds the two together.
var unreadMembershipSQL = `NOT (COALESCE(membership.flags, '[]'::jsonb) ?| ARRAY[` + sqlStringList(unread.ExcludedFlags) + `])`

// inboxUnreadConversationsSQL is mailboxUnreadCountsSQL's conversation count for the mailboxes with the inbox role
// only, summed: the push badge, the number the apps' Inbox counts show (the scroll-past-window design, decision 6).
// The badge is computed with every notification, and needs no other folder's count.
var inboxUnreadConversationsSQL = `SELECT COUNT(DISTINCT (membership.logical_mailbox, membership.provider_mailbox_id, membership.epoch, ` + unreadConversationSQL + `))
	FROM node_provider_mailboxes AS provider
	JOIN node_memberships AS membership
		ON membership.account_id=provider.account_id
		AND membership.logical_mailbox=provider.logical_mailbox
		AND membership.provider_mailbox_id=provider.provider_mailbox_id
		AND membership.epoch=provider.epoch
		AND ` + unreadMembershipSQL + `
		AND NOT EXISTS (SELECT 1 FROM node_tombstones AS tombstone WHERE tombstone.account_id=membership.account_id AND tombstone.message_id=membership.message_id AND tombstone.provider_confirmed)
		AND NOT EXISTS (SELECT 1 FROM node_ingest_actions AS bulk WHERE bulk.account_id=membership.account_id AND bulk.message_id=membership.message_id AND bulk.state IN (` + sqlStringList(unread.InFlightStates) + `) AND bulk.source='` + unread.BulkMoveSource + `')
	` + unreadConversationJoinSQL + `
	WHERE provider.account_id=$1 AND provider.active
		AND EXISTS (SELECT 1 FROM node_provider_mailbox_roles AS role WHERE role.account_id=provider.account_id AND role.logical_mailbox=provider.logical_mailbox AND role.provider_mailbox_id=provider.provider_mailbox_id AND role.provider_epoch=provider.epoch AND role.special_use='inbox')`

// sqlStringList spells fixed identifiers as a SQL list of string literals.
func sqlStringList(values []string) string {
	quoted := make([]string, len(values))
	for index, value := range values {
		quoted[index] = "'" + strings.ReplaceAll(value, "'", "''") + "'"
	}
	return strings.Join(quoted, ",")
}

// MailboxUnreadCounts reads the unread count of every active provider mailbox
// of one Plainpost account, sorted by logical mailbox bytes, then mailbox
// path bytes. A mailbox without unread mail is listed with 0.
func (repository *Repository) MailboxUnreadCounts(ctx context.Context, account identity.AccountID) ([]MailboxUnreadCountRow, error) {
	if repository == nil || repository.pool == nil || ctx == nil || account.IsZero() {
		return nil, mail.ErrConflict
	}
	rows, err := repository.pool.Query(ctx, mailboxUnreadCountsSQL, account.String())
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	var result []MailboxUnreadCountRow
	for rows.Next() {
		var rawLogical []byte
		var row MailboxUnreadCountRow
		var unread, conversations int64
		if err := rows.Scan(&rawLogical, &row.MailboxPath, &row.Inbox, &unread, &conversations); err != nil {
			return nil, normalizeNodeError(err)
		}
		logical, err := identity.NewLogicalMailboxID(rawLogical)
		if err != nil || unread < 0 || conversations < 0 || conversations > unread {
			return nil, mail.ErrConflict
		}
		row.LogicalMailbox, row.Unread, row.UnreadConversations = logical, uint64(unread), uint64(conversations)
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, normalizeNodeError(err)
	}
	sort.Slice(result, func(left, right int) bool {
		if order := bytes.Compare(result[left].LogicalMailbox.Bytes(), result[right].LogicalMailbox.Bytes()); order != 0 {
			return order < 0
		}
		return result[left].MailboxPath < result[right].MailboxPath
	})
	return result, nil
}
