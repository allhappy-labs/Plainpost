package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/policy/convkey"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// messageConversationKey is node_messages.conversation_key (conversation-key-v1; the
// conversation-state design, §2.2): a pure function of the message's own headers, so the
// projection commit and the backfill compute the same value. The synthetic key reads the Date
// header (sent_at) and the first From addr-spec. On the Node a local key's mail account ID is the
// account and its provider stable ID the Node message ID, which already names the logical mailbox
// (IMAP IDs hash it, Gmail's are scoped per mailbox): the key then matches only in that mailbox.
// nil when no key can be computed, which needs an empty account or message ID.
func messageConversationKey(account string, id mail.MessageID, rfcMessageID string, inReplyTo, references []string, sentAt *time.Time, from []mail.Address, subject string) *string {
	message := convkey.Message{MessageID: rfcMessageID, InReplyTo: inReplyTo, References: references, Subject: subject,
		AccountID: account, ProviderStableID: string(id)}
	if sentAt != nil {
		message.Date = *sentAt
	}
	if len(from) > 0 {
		message.From = from[0].Mailbox
	}
	key, err := convkey.Key(message)
	if err != nil {
		return nil
	}
	return &key
}

// MessageConversationKey is message's conversation key as the projection commit stores it for account
// (node_messages.conversation_key), "" when there is none. The client API serves it for a row stored before 0106
// that the backfill hasn't reached, so a device never waits on the backfill for a message's key.
func MessageConversationKey(account identity.AccountID, message mail.Message) string {
	key := messageConversationKey(account.String(), message.ID, message.RFCMessageID, message.InReplyTo, message.References,
		message.SentAt, message.From, message.Subject)
	if key == nil {
		return ""
	}
	return *key
}

// DefaultConversationKeyFillLimit is the most rows one FillConversationKeys batch fills.
const DefaultConversationKeyFillLimit = 500

// FillConversationKeys computes node_messages.conversation_key for up to limit of the context's
// tenant's rows that have none (stored before 0106, or since by a binary that doesn't write it),
// from the headers the row stores, in one transaction. A row a live writer holds is skipped (FOR
// UPDATE SKIP LOCKED): that writer stores its key. done is true when fewer than limit rows were
// left to fill.
func (r *Repository) FillConversationKeys(ctx context.Context, limit int) (filled int, done bool, err error) {
	if r == nil || r.pool == nil || limit < 1 {
		return 0, false, errors.New("conversation key fill is invalid")
	}
	id, err := r.TenantOf(ctx)
	if err != nil {
		return 0, false, err
	}
	// READ COMMITTED, as the content backfill: the batch locks only the rows it fills, and a
	// serializable read of a range writers keep adding to would fail and retry.
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return 0, false, normalizeNodeError(err)
	}
	defer tx.Rollback(ctx)
	err = func() error {
		rows, err := tx.Query(ctx, `SELECT account_id::text,id,COALESCE(rfc_message_id,''),in_reply_to,message_references,sent_at,from_addresses,subject
			FROM node_messages WHERE tenant_id=$1::uuid AND conversation_key IS NULL ORDER BY account_id,id LIMIT $2 FOR UPDATE SKIP LOCKED`, id.String(), limit)
		if err != nil {
			return err
		}
		var accounts, ids, keys []string
		visited := 0
		for rows.Next() {
			visited++
			var account, messageID, rfcMessageID, subject string
			var inReplyTo, references, from []byte
			var sentAt *time.Time
			if err := rows.Scan(&account, &messageID, &rfcMessageID, &inReplyTo, &references, &sentAt, &from, &subject); err != nil {
				rows.Close()
				return err
			}
			var replyIDs, referenceIDs []string
			var fromAddresses []mail.Address
			if err := errors.Join(json.Unmarshal(inReplyTo, &replyIDs), json.Unmarshal(references, &referenceIDs), json.Unmarshal(from, &fromAddresses)); err != nil {
				rows.Close()
				return err
			}
			key := messageConversationKey(account, mail.MessageID(messageID), rfcMessageID, replyIDs, referenceIDs, sentAt, fromAddresses, subject)
			if key == nil {
				continue
			}
			accounts, ids, keys = append(accounts, account), append(ids, messageID), append(keys, *key)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(keys) > 0 {
			tag, err := tx.Exec(ctx, `UPDATE node_messages m SET conversation_key=v.key
				FROM unnest($2::uuid[],$3::text[],$4::text[]) AS v(account_id,id,key)
				WHERE m.tenant_id=$1::uuid AND m.account_id=v.account_id AND m.id=v.id AND m.conversation_key IS NULL`, id.String(), accounts, ids, keys)
			if err != nil {
				return err
			}
			filled = int(tag.RowsAffected())
		}
		done = visited < limit
		return nil
	}()
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		return 0, false, normalizeNodeError(err)
	}
	return filled, done, nil
}
