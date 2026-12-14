package notification

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	protocolnotification "github.com/allhappy-labs/plainpost/services/protocol/notification"
)

// EventTx is the feature's transaction (a pgx.Tx).
type EventTx = pgx.Tx

// EventPublicationKeyBase starts the event key space in the envelope outbox:
// (account, 2^62 + event sequence) never meets a projection revision.
const EventPublicationKeyBase uint64 = 1 << 62

func EventPublicationKey(account identity.AccountID, sequence uint64) PublicationKey {
	return PublicationKey{Account: account, Revision: EventPublicationKeyBase + sequence}
}

// Event is one typed push. The Node derives the opaque tokens from the IDs.
// Sender and Subject are the push's title and subtitle (e.g. "No reply from
// Ada yet", the thread subject); Preview is optional body text.
type Event struct {
	ID        string // idempotent per account
	Kind      protocolnotification.Kind
	MailboxID string // identity.EncodeLogicalMailboxID spelling
	ThreadID  string
	MessageID string
	Sender    string
	Subject   string
	Preview   string
}

// EventPublisher records events. Sealer seals the preview (the only content
// column of an event); without one an event with a preview is refused with
// tenantkeys.ErrUnavailable.
type EventPublisher struct {
	Sealer *contentseal.Sealer
}

// PublishEvent records ev in the caller's transaction; a drain relays it after
// commit. Publishing the same ID twice is a no-op, even concurrently: the loser of a
// race burns a sequence number (gaps are harmless) and inserts nothing.
func (p EventPublisher) PublishEvent(ctx context.Context, tx EventTx, accountID string, ev Event) error {
	account, err := identity.ParseAccountID(accountID)
	if err != nil {
		return fmt.Errorf("%w: event account", ErrConflict)
	}
	mailbox, err := identity.ParseLogicalMailboxID(ev.MailboxID)
	if err != nil || tx == nil || ev.Kind == protocolnotification.KindNewMail || !ev.Kind.Valid() || ev.ID == "" || len(ev.ID) > 200 || ev.ThreadID == "" || ev.MessageID == "" || strings.TrimSpace(ev.Sender) == "" || strings.TrimSpace(ev.Subject) == "" {
		return fmt.Errorf("%w: notification event", ErrConflict)
	}
	if _, err := tx.Exec(ctx, "INSERT INTO node_notification_event_heads(account_id) VALUES($1) ON CONFLICT DO NOTHING", account.String()); err != nil {
		return err
	}
	// Fast path for a plain repeat; the ON CONFLICT below covers a concurrent one.
	var exists bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM node_notification_events WHERE account_id=$1 AND event_id=$2)", account.String(), ev.ID).Scan(&exists); err != nil || exists {
		return err
	}
	// The preview is the event's only content column: it is stored sealed
	// (bound to the account and event ID), never as plaintext.
	previewSealed, err := p.Sealer.Seal(ctx, contentseal.NotificationPreview, contentseal.Row(account.String(), ev.ID), []byte(truncateUTF8(PlainText(ev.Preview), 240)))
	if err != nil {
		return err
	}
	var sequence int64
	if err := tx.QueryRow(ctx, "UPDATE node_notification_event_heads SET sequence=sequence+1 WHERE account_id=$1 RETURNING sequence", account.String()).Scan(&sequence); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "INSERT INTO node_notification_events(account_id,event_id,sequence,logical_mailbox,kind,thread_id,message_id,sender,subject,preview,preview_sealed) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,'',$10) ON CONFLICT (tenant_id, account_id, event_id) DO NOTHING",
		account.String(), ev.ID, sequence, mailbox.Bytes(), ev.Kind.String(), ev.ThreadID, ev.MessageID, truncateUTF8(ev.Sender, 160), truncateUTF8(ev.Subject, 200), previewSealed)
	return err
}

// StoredEvent is a recorded event read back for publication.
type StoredEvent struct {
	Account        identity.AccountID
	EventID        string
	Sequence       uint64
	Kind           protocolnotification.Kind
	LogicalMailbox identity.LogicalMailboxID
	ThreadID       string
	MessageID      string
	Sender         string
	Subject        string
	Preview        string
	CreatedAt      time.Time
	Badge          uint16
}

func eventDigest(account identity.AccountID, eventID string) [sha256.Size]byte {
	return sha256.Sum256([]byte("Plainpost.ProducerNotification.v2.event\x00" + account.String() + "\x00" + eventID))
}

// AccountNoticeMailbox addresses an event about the account itself, which belongs
// to no mailbox: it is derived from the account and names no mail.
func AccountNoticeMailbox(account identity.AccountID) identity.LogicalMailboxID {
	digest := sha256.Sum256(append([]byte("Plainpost.AccountNoticeMailbox.v1"), account[:]...))
	mailbox, err := identity.NewLogicalMailboxID(digest[:])
	if err != nil {
		panic(err) // a SHA-256 is always a mailbox ID's size
	}
	return mailbox
}

func applyEventPolicy(content Content, mode PolicyMode) Content {
	switch mode {
	case PolicySenderSubject:
		content.Preview = ""
	case PolicyGeneric:
		content.Sender = "Plainpost"
		content.Subject = content.Kind.GenericText()
		content.Preview = ""
	}
	return content
}

func truncateUTF8(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	value = value[:limit]
	for !utf8.ValidString(value) {
		value = value[:len(value)-1]
	}
	return value
}
