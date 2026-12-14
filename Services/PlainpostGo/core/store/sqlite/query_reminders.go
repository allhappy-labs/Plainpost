package sqlite

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The reminder returns' lookups (P5-T2a): the Swift reads of SQLiteMailStore+ReminderReturns that joined the app DB's
// reminder_returns to the core's messages. The returns stay in the app DB (plan decision 8); the host passes the ones
// it asks about, and these read the mail they name.

// ReminderLookup is one return as the host holds it: Key (its job ID) is echoed back.
type ReminderLookup struct {
	Key           string
	AccountID     string
	RFCMessageIDs []string
}

// ReminderMessage is a live Inbox message a return names.
type ReminderMessage struct {
	MessageID string
	FromEmail string
}

// ReminderMatch is what one return names: its live Inbox messages, newest first, and whether any message it names is
// in the asked conversation.
type ReminderMatch struct {
	Key            string
	LiveInbox      []ReminderMessage
	InConversation bool
}

// ReminderReturnMessages answers, for each return in order, the live Inbox messages of its account it names by
// Message-ID, newest first (sent time, then ID: Swift newReminderReturns' and returnedReminderMessageIDs' reads), and,
// when conversationOf is set, whether any message it names (any folder, deleted included) is that message or shares
// its thread in its account (markReminderSeen's).
func (d *DB) ReminderReturnMessages(ctx context.Context, returns []ReminderLookup, conversationOf string) ([]ReminderMatch, error) {
	out := make([]ReminderMatch, len(returns))
	var anchor struct {
		ok        bool
		id        string
		accountID sql.NullString
		threadID  sql.NullString
	}
	if conversationOf != "" {
		rows, err := d.query(ctx, `SELECT id, account_id, thread_id FROM messages WHERE id = ? AND `+visible(""), conversationOf)
		if err != nil {
			return nil, fmt.Errorf("core store: reminder returns: %w", err)
		}
		if rows.Next() {
			anchor.ok = true
			err = rows.Scan(&anchor.id, &anchor.accountID, &anchor.threadID)
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return nil, fmt.Errorf("core store: reminder returns: %w", err)
		}
	}
	for i, r := range returns {
		out[i] = ReminderMatch{Key: r.Key, LiveInbox: []ReminderMessage{}}
		ids := firstOccurrences(r.RFCMessageIDs)
		if len(ids) == 0 {
			continue
		}
		b := &binder{}
		account := b.bind(r.AccountID)
		list := b.list(ids)
		conversation := "0"
		if anchor.ok && anchor.accountID.Valid && anchor.accountID.String == r.AccountID {
			conversation = "t.id = " + b.bind(anchor.id)
			if anchor.threadID.Valid {
				conversation = "(" + conversation + " OR t.thread_id = " + b.bind(anchor.threadID.String) + ")"
			}
		}
		rows, err := d.query(ctx, `SELECT t.id, t.from_email, COALESCE(`+liveInboxSQL+`, 0) AS live, COALESCE(`+conversation+`, 0) AS here
            FROM messages t
            WHERE t.account_id = `+account+` AND t.rfc_message_id IN (`+list+`) AND `+visible("t")+`
            ORDER BY t.sent_at DESC, t.id DESC`, b.args...)
		if err != nil {
			return nil, fmt.Errorf("core store: reminder returns: %w", err)
		}
		for rows.Next() {
			var id, from string
			var live, here bool
			if err := rows.Scan(&id, &from, &live, &here); err != nil {
				rows.Close()
				return nil, fmt.Errorf("core store: reminder returns: %w", err)
			}
			if live {
				out[i].LiveInbox = append(out[i].LiveInbox, ReminderMessage{MessageID: id, FromEmail: from})
			}
			out[i].InConversation = out[i].InConversation || here
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, fmt.Errorf("core store: reminder returns: %w", err)
		}
	}
	return out, nil
}

// ReminderChip is a row's reminder chip: when its conversation came back.
type ReminderChip struct {
	MessageID  string
	ReturnedAt float64
}

// ReminderChipsOf is ReminderChips for message IDs the host holds (isReturnedReminder; Swift's withReminderReturns until P5-r2): the
// stored ones whose conversation has an unseen return, in request order, duplicates once.
func (d *DB) ReminderChipsOf(ctx context.Context, tc TriageContext, messageIDs []string) ([]ReminderChip, error) {
	ids := firstOccurrences(messageIDs)
	rows := make([]store.MailboxListMessage, len(ids))
	for i, id := range ids {
		rows[i].ID = id
	}
	if err := d.ReminderChips(ctx, tc, rows); err != nil {
		return nil, err
	}
	out := []ReminderChip{}
	for _, row := range rows {
		if row.ReturnedReminderAt != nil {
			out = append(out, ReminderChip{MessageID: row.ID, ReturnedAt: *row.ReturnedReminderAt})
		}
	}
	return out, nil
}

// ConversationFacts is one message's conversation as the lists group it (conversationKeySQL; found false for a message
// the store doesn't have), and whether the newest live message of it (any folder, by sent time; not deleted, not a
// draft) is from its account's own address, ignoring case (Swift newestLiveMessageIsFromAccount). addresses maps an
// account ID to its address; an account without one has none.
func (d *DB) ConversationFacts(ctx context.Context, messageID string, addresses map[string]string) (key string, found, fromAccount bool, err error) {
	rows, err := d.query(ctx, `SELECT `+conversationKeySQL+`, m.account_id FROM messages m WHERE m.id = ? AND `+visible("m"), messageID)
	if err != nil {
		return "", false, false, fmt.Errorf("core store: conversation facts: %w", err)
	}
	var accountID sql.NullString // NULL on a legacy row: no account, so no address
	if rows.Next() {
		found = true
		err = rows.Scan(&key, &accountID)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return "", false, false, fmt.Errorf("core store: conversation facts: %w", err)
	}
	address, ok := addresses[accountID.String]
	if !found || !accountID.Valid || !ok {
		return key, found, false, nil
	}
	rows, err = d.query(ctx, `SELECT n.from_email = ?2 COLLATE NOCASE
        FROM messages m
        JOIN messages n ON n.account_id = m.account_id AND (
            n.id = m.id OR n.thread_id = m.thread_id
            OR (m.thread_id LIKE 'thr\_uid\_%' ESCAPE '\' AND n.thread_id LIKE 'thr\_uid\_%' ESCAPE '\'
                AND plainpost_normalized_subject(n.subject) = plainpost_normalized_subject(m.subject))
        )
        WHERE m.id = ?1 AND `+liveRow("n")+` AND n.mailbox_path NOT LIKE '%drafts'
          AND NOT EXISTS (
              SELECT 1 FROM mailbox_messages other
              WHERE other.message_id = n.id AND (LOWER(other.flags) LIKE '%draft%' OR other.mailbox_path LIKE '%drafts')
          )
        ORDER BY n.sent_at DESC, n.id DESC LIMIT 1`, messageID, address)
	if err != nil {
		return "", false, false, fmt.Errorf("core store: conversation facts: %w", err)
	}
	if rows.Next() {
		var from sql.NullBool
		if err = rows.Scan(&from); err == nil {
			fromAccount = from.Valid && from.Bool
		}
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return "", false, false, fmt.Errorf("core store: conversation facts: %w", err)
	}
	return key, found, fromAccount, nil
}
