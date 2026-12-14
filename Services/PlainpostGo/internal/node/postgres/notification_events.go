package postgres

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	protocolnotification "github.com/allhappy-labs/plainpost/services/protocol/notification"
)

func (r *Repository) PendingNotificationEvents(ctx context.Context, account identity.AccountID, limit int) ([]notification.StoredEvent, error) {
	if r == nil || r.pool == nil || account.IsZero() || limit < 1 {
		return nil, errors.New("notification events read is invalid")
	}
	rows, err := r.pool.Query(ctx, "SELECT event_id,sequence,logical_mailbox,kind,thread_id,message_id,sender,subject,preview,preview_sealed,created_at FROM node_notification_events WHERE account_id=$1 AND published_at IS NULL ORDER BY sequence LIMIT $2", account.String(), limit)
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	var events []notification.StoredEvent
	var sealed [][]byte
	for rows.Next() {
		event := notification.StoredEvent{Account: account}
		var sequence int64
		var logical []byte
		var kind string
		var created time.Time
		var previewSealed []byte
		if err := rows.Scan(&event.EventID, &sequence, &logical, &kind, &event.ThreadID, &event.MessageID, &event.Sender, &event.Subject, &event.Preview, &previewSealed, &created); err != nil {
			return nil, normalizeNodeError(err)
		}
		parsed, ok := protocolnotification.ParseKind(kind)
		mailbox, err := identity.NewLogicalMailboxID(logical)
		if !ok || err != nil {
			return nil, errors.New("stored notification event is invalid")
		}
		event.Sequence, event.Kind, event.LogicalMailbox, event.CreatedAt = uint64(sequence), parsed, mailbox, created.UTC()
		events = append(events, event)
		sealed = append(sealed, previewSealed)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	corrupt := 0
	for i := range events {
		preview, err := r.openText(ctx, contentseal.NotificationPreview, notificationEventRow(account.String(), events[i].EventID), events[i].Preview, sealed[i])
		if errors.Is(err, contentseal.ErrCorrupt) {
			// A preview that can never open must not hold back every later
			// push of the account: the event goes out without its preview. A
			// key outage (ErrUnavailable) still keeps the events pending.
			preview, err = "", nil
			corrupt++
		}
		if err != nil {
			return nil, err
		}
		events[i].Preview = preview
	}
	if corrupt > 0 {
		slog.Warn("notification event previews do not open; publishing without them", "error_class", "preview_corrupt", "events", corrupt)
	}
	return events, nil
}

func (r *Repository) MarkNotificationEvent(ctx context.Context, account identity.AccountID, eventID, outcome string) error {
	if r == nil || r.pool == nil || account.IsZero() || (outcome != "published" && outcome != "skipped") {
		return errors.New("notification event outcome is invalid")
	}
	_, err := r.pool.Exec(ctx, "UPDATE node_notification_events SET published_at=clock_timestamp(),outcome=$3 WHERE account_id=$1 AND event_id=$2 AND published_at IS NULL", account.String(), eventID, outcome)
	return normalizeNodeError(err)
}
