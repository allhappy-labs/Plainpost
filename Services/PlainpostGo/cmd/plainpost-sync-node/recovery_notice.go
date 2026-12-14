package main

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	protocolnotification "github.com/allhappy-labs/plainpost/services/protocol/notification"
)

// recoveryNotifier writes the push every other device gets when a recovery key
// is used, in the commit's own transaction. There is no delay on a recovery, so
// this notice is the owner's warning. It concerns the account, so it needs no
// mailbox: an account with none yet is still told.
func recoveryNotifier(repository *nodepostgres.Repository, accountID identity.AccountID) func(ctx context.Context, tx pgx.Tx, notice accounttrust.RecoveryNotice) error {
	return func(ctx context.Context, tx pgx.Tx, notice accounttrust.RecoveryNotice) error {
		publisher := notification.EventPublisher{Sealer: repository.ContentSealer()}
		device := recoveryDeviceNoun(notice.Platform)
		text := fmt.Sprintf("A recovery key added a new %s on %s. If this wasn't you, remove it and replace your recovery key.", device, notice.At.UTC().Format("2 Jan"))
		return publisher.PublishEvent(ctx, tx, accountID.String(), notification.Event{
			ID: notice.EventID, Kind: protocolnotification.KindRecoveryKeyUsed, MailboxID: identity.EncodeLogicalMailboxID(notification.AccountNoticeMailbox(accountID)),
			ThreadID: "service-notice", MessageID: "service-notice:" + notice.EventID, Sender: "Plainpost Sync", Subject: text,
		})
	}
}

// recoveryDeviceNoun names a platform in the recovery notice. A platform the
// Node doesn't know is "device".
func recoveryDeviceNoun(platform string) string {
	switch platform {
	case "macos":
		return "Mac"
	case "ios":
		return "iPhone or iPad"
	case "android":
		return "Android device"
	case "windows":
		return "Windows PC"
	default:
		return "device"
	}
}
