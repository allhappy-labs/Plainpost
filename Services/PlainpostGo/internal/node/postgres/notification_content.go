package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/rivo/uniseg"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	protocolnotification "github.com/allhappy-labs/plainpost/services/protocol/notification"
)

// NotificationContent revalidates a committed upsert against the exact live
// mailbox membership before allowing presentation text into the envelope.
// Provider state and message bodies never cross the Node relay interface.
func (repository *Repository) NotificationContent(ctx context.Context, accountID identity.AccountID, change mail.ProjectionChange) (notification.Content, bool, error) {
	evidence, eligible, err := repository.NotificationContentEvidence(ctx, accountID, change)
	return evidence.Content, eligible, err
}

func (repository *Repository) NotificationContentEvidence(ctx context.Context, accountID identity.AccountID, change mail.ProjectionChange) (notification.ContentEvidence, bool, error) {
	if repository == nil || repository.pool == nil || accountID.IsZero() || change.Validate() != nil || change.Kind != mail.ProjectionUpsert || change.BaselineSuppressed || change.MessageID == "" {
		return notification.ContentEvidence{}, false, mail.ErrConflict
	}
	var suppressed bool
	if err := repository.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM node_ingest_notification_suppressions WHERE account_id=$1 AND message_id=$2)
		OR EXISTS(SELECT 1 FROM node_rule_message_actions WHERE account_id=$1 AND logical_mailbox=$3 AND message_id=$2 AND action IN ('suppressNotification','moveToJunk'))
		OR EXISTS(`+snoozeReturnedMessageQuery+`)`,
		accountID.String(), string(change.MessageID), change.LogicalMailbox.Bytes()).Scan(&suppressed); err != nil {
		return notification.ContentEvidence{}, false, normalizeNodeError(err)
	}
	if suppressed {
		// An ingest hook (a rule that moved it to Junk, a reply that woke a snooze)
		// already decided this message does not notify. A message a mail rule junked
		// or silenced is never eligible: the decision commits with the message,
		// before publication. Mail a snooze brings back is not new mail either: the
		// return has its own push (or none), so a fresh message coming back from an
		// Undo, an Unsnooze or a short snooze never pushes twice. The reply that woke a
		// snooze is not one of its messages, so it still notifies.
		return notification.ContentEvidence{}, false, nil
	}
	var present bool
	err := repository.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM node_memberships membership JOIN node_provider_mailboxes provider ON provider.account_id=membership.account_id AND provider.logical_mailbox=membership.logical_mailbox AND provider.provider_mailbox_id=membership.provider_mailbox_id AND provider.epoch=membership.epoch AND provider.active JOIN node_provider_mailbox_roles role ON role.account_id=provider.account_id AND role.logical_mailbox=provider.logical_mailbox AND role.provider_mailbox_id=provider.provider_mailbox_id AND role.provider_epoch=provider.epoch AND role.special_use='inbox' WHERE membership.account_id=$1 AND membership.logical_mailbox=$2 AND membership.provider_mailbox_id=$3 AND membership.epoch=$4 AND membership.message_id=$5)`, accountID.String(), change.LogicalMailbox.Bytes(), change.Provider.ID, change.Provider.Epoch, string(change.MessageID)).Scan(&present)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return notification.ContentEvidence{}, false, nil
		}
		return notification.ContentEvidence{}, false, normalizeNodeError(err)
	}
	if !present {
		return notification.ContentEvidence{}, false, nil
	}
	message, err := repository.ReadMessage(ctx, accountID, change.MessageID)
	if err != nil {
		if errors.Is(err, mail.ErrNotFound) {
			return notification.ContentEvidence{}, false, nil
		}
		return notification.ContentEvidence{}, false, err
	}
	// The rules hook decides in the commit; should it have failed (its savepoint rolled
	// back), the account's rules are evaluated here, so a blocked sender still never
	// notifies.
	if silenced, err := repository.ruleSilencesNotification(ctx, accountID, change.LogicalMailbox, message); err != nil {
		if !persistentRuleReadError(err) {
			return notification.ContentEvidence{}, false, err // the batch retries
		}
		// Rules that can't be read for this message keep it silent rather than
		// holding back the whole account's publication: it fails closed alone.
		slog.Warn("node notification rules unreadable; message not pushed", "error_class", "rules_unreadable")
		return notification.ContentEvidence{}, false, nil
	} else if silenced {
		return notification.ContentEvidence{}, false, nil
	}
	unread, err := repository.NotificationBadge(ctx, accountID)
	if err != nil {
		return notification.ContentEvidence{}, false, err
	}
	preview := notification.PlainText(message.TextBody.Value)
	if preview == "" {
		preview = notification.PlainText(message.Body)
	}
	hints, err := repository.notificationHints(ctx, accountID, change.LogicalMailbox, message)
	if err != nil {
		return notification.ContentEvidence{}, false, err
	}
	identities := notificationIdentityTokens(change.LogicalMailbox, string(change.MessageID), string(change.ThreadID))
	return notification.ContentEvidence{Content: notification.Content{
		MailboxToken: identities.Mailbox,
		ThreadToken:  identities.Thread,
		MessageToken: identities.Message,
		Sender:       fitNotificationText(message.Sender, 160, 160),
		Subject:      fitNotificationText(message.Subject, 200, 200),
		Preview:      fitNotificationText(preview, 240, 240),
		Badge:        unread,
		Hints:        hints,
	}, ProviderArrival: message.ReceivedAt}, true, nil
}

// notificationHints are what the recipient's notification extension sorts the
// alert by: the mailbox's own address, the first From address, and whether the
// message has a List-Unsubscribe header. A mailbox with no import has no address,
// and the phone alerts for what it can't place.
func (repository *Repository) notificationHints(ctx context.Context, accountID identity.AccountID, logical identity.LogicalMailboxID, message mail.Message) (notification.ContentHints, error) {
	var accountAddress string
	err := repository.pool.QueryRow(ctx, "SELECT provider_identity_normalized FROM node_provider_imports WHERE account_id=$1 AND logical_mailbox=$2", accountID.String(), logical.Bytes()).Scan(&accountAddress)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return notification.ContentHints{}, normalizeNodeError(err)
	}
	var fromAddress string
	if len(message.From) > 0 {
		fromAddress = message.From[0].Mailbox
	}
	return notification.NewContentHints(accountAddress, fromAddress, message.ListUnsubscribe != ""), nil
}

// NotificationBadge is the account's unread Inbox conversations, capped at
// MaxBadge: the sum of the inbox rows' conversations of mailboxUnreadCountsSQL,
// the same count the mail-mode unread counts route reports to the apps for
// their Inbox counts.
func (repository *Repository) NotificationBadge(ctx context.Context, accountID identity.AccountID) (uint16, error) {
	var unread int64
	if err := repository.pool.QueryRow(ctx, inboxUnreadConversationsSQL, accountID.String()).Scan(&unread); err != nil {
		return 0, normalizeNodeError(err)
	}
	if unread > notification.MaxBadge {
		unread = notification.MaxBadge
	}
	return uint16(unread), nil
}

func notificationIdentityTokens(logical identity.LogicalMailboxID, message, thread string) notification.IdentityTokens {
	return protocolnotification.DeriveIdentityTokens(logical, message, thread)
}

// Legacy fixture helper retained only for pre-v2 test vectors. Production
// content uses notificationIdentityTokens above and never includes provider
// epoch in an identity.
func notificationDeepLinkToken(logical identity.LogicalMailboxID, provider string, epoch uint64, message, thread string) string {
	value := make([]byte, 0, 128)
	value = append(value, []byte("plainpost.notification.deep-link.v1\x00")...)
	value = append(value, logical.Bytes()...)
	value = append(value, 0)
	value = append(value, provider...)
	value = append(value, 0)
	value = append(value, fmt.Sprintf("%d", epoch)...)
	value = append(value, 0)
	value = append(value, message...)
	value = append(value, 0)
	value = append(value, thread...)
	digest := sha256.Sum256(value)
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

func boundNotificationText(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if uniseg.GraphemeClusterCount(value) <= limit {
		return value
	}
	var builder strings.Builder
	graphemes := uniseg.NewGraphemes(value)
	for count := 0; count < limit && graphemes.Next(); count++ {
		builder.WriteString(graphemes.Str())
	}
	return builder.String()
}

// fitNotificationText bounds text to whole characters within both a character
// and the envelope's byte limit; multibyte text would otherwise overflow it.
func fitNotificationText(value string, characters, bytes int) string {
	value = boundNotificationText(value, characters)
	if len(value) <= bytes {
		return value
	}
	var builder strings.Builder
	graphemes := uniseg.NewGraphemes(value)
	for graphemes.Next() {
		if builder.Len()+len(graphemes.Str()) > bytes {
			break
		}
		builder.WriteString(graphemes.Str())
	}
	return builder.String()
}

var _ notification.ContentSource = (*Repository)(nil)
var _ notification.ContentEvidenceSource = (*Repository)(nil)
