package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/convkey"
	"github.com/allhappy-labs/plainpost/services/core/policy/threading"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// messages.conversation_key (schema 23; conversation-key-v1, the conversation-state design §2.2). A key is a pure
// function of one message's own headers (convkey.Key), so a writer computes it where it writes the headers and a
// rethread never touches it. The writers:
//   - the sync (writeMessage): the key the device engine computed from the provider's headers
//     (store.IncomingMessage.ConversationKey), else the stored headers' (storedConversationKey);
//   - a sent copy (RecordSent): the stored headers';
//   - the Node mirror (writeIncomingMessage): the Node's key, which every node-sync-v1 message carries
//     (MirroredMessage.ConversationKey), else the mirrored headers'.
// Every other writer of a message row is a DEBUG seed and leaves it NULL.

// storedConversationKey is the conversation key of a message from the headers the store keeps for it: the Message-ID,
// the In-Reply-To (one value), the References, the sent date (the Date header, else the arrival), the From and the
// subject. A local key (no root, and no date or no From) hashes the account and the message's row ID. nil (SQL NULL)
// when there is no key: a local one without an account or an ID.
func storedConversationKey(accountID, messageID string, rfcMessageID, inReplyTo *string, references []string,
	sentAt *float64, from, subject string) any {
	message := convkey.Message{References: references, From: from, Subject: subject, AccountID: accountID,
		ProviderStableID: messageID}
	if rfcMessageID != nil {
		message.MessageID = *rfcMessageID
	}
	if inReplyTo != nil {
		message.InReplyTo = []string{*inReplyTo}
	}
	if sentAt != nil {
		// The key reads whole seconds; a fraction is dropped toward the past, as convkey drops it.
		message.Date = time.Unix(int64(math.Floor(*sentAt)), 0).UTC()
	}
	key, err := convkey.Key(message)
	if err != nil {
		return nil
	}
	return key
}

// conversationKeyColumn is the value a writer stores: given (another writer's computation from the original
// headers, which wins), else the stored headers' key.
func conversationKeyColumn(given string, stored func() any) any {
	if given != "" && convkey.Valid(given) {
		return given
	}
	return stored()
}

// conversationKeySet is a conversation's anchor and key set (conversation-key-v1's key sets; the design's §2.3) over
// the account's stored messages it holds: the anchor is the conversation key of the top of the parent chain (the
// header rule, threader.walk) of its earliest message (threading.Earlier), which convkey.KeySets computes from the
// headers; the key set is the anchor, then the messages' distinct keys, ascending, at most convkey.MaxKeys. Gmail
// thread aliases (gmt1_) aren't in it: they hash the account's address, which the core doesn't hold (#30). "" and nil
// when no message is the account's or the top has no key.
func (d *DB) conversationKeySet(ctx context.Context, accountID string, messages []store.MessageSummary) (string, []string, error) {
	t := newThreader(ctx, d.db, accountID)
	set := map[string]bool{}
	var earliest *threadRow
	for _, m := range messages {
		row, err := t.row(m.ID)
		if err != nil {
			return "", nil, err
		}
		if row == nil {
			continue
		}
		if m.ConversationKey != nil {
			set[*m.ConversationKey] = true
		}
		if earliest == nil || threading.Earlier(row.message(""), earliest.message("")) {
			earliest = row
		}
	}
	if earliest == nil {
		return "", nil, nil
	}
	top, _, err := t.walk(earliest, false)
	if err != nil {
		return "", nil, err
	}
	var anchor sql.NullString
	if err := d.queryRow(ctx, `SELECT conversation_key FROM messages WHERE id = ? AND `+visible(""), top.id).Scan(&anchor); err != nil &&
		!errors.Is(err, sql.ErrNoRows) {
		return "", nil, fmt.Errorf("core store: conversation anchor: %w", err)
	}
	if !anchor.Valid || anchor.String == "" {
		return "", nil, nil
	}
	delete(set, anchor.String)
	rest := make([]string, 0, len(set))
	for key := range set {
		rest = append(rest, key)
	}
	sort.Strings(rest)
	keys := append([]string{anchor.String}, rest...)
	if len(keys) > convkey.MaxKeys {
		keys = keys[:convkey.MaxKeys]
	}
	return anchor.String, keys, nil
}
