package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// moveMessageKept is how long the Node remembers which message a move concerned: far past any reconciliation
// window, short enough that the table stays small.
const moveMessageKept = "30 days"

// RememberMoveMessage notes which message the recorded move operationID concerns: the one that holds the source
// membership now. A move whose answer is lost can then be checked against the projection (ObserveMove) after the
// message has left its source, when nothing else says which message it was (NS-2). A source that holds no such
// membership notes nothing; a move noted before stays as it was. It also drops the account's old notes.
func (r *Repository) RememberMoveMessage(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, operationID string, source mail.DraftProviderReference) error {
	if r == nil || r.pool == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) || operationID == "" || len(operationID) > 512 || source.Mailbox.Validate() != nil || source.RawID == "" || len(source.RawID) > 512 {
		return mail.ErrConflict
	}
	return r.transact(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM node_operation_move_messages WHERE account_id=$1 AND recorded_at < clock_timestamp()-$2::interval", account.String(), moveMessageKept); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO node_operation_move_messages(account_id,operation_id,message_id)
			SELECT $1,$3,membership.message_id FROM node_memberships AS membership
			WHERE membership.account_id=$1 AND membership.logical_mailbox=$2 AND membership.provider_mailbox_id=$4 AND membership.epoch=$5 AND membership.raw_id=$6
			ON CONFLICT (tenant_id,account_id,operation_id) DO NOTHING`, account.String(), logical.Bytes(), operationID, source.Mailbox.ID, source.Mailbox.Epoch, source.RawID)
		return err
	})
}

// MoveObservation is what the projection says of a move whose outcome is unknown. It means something only when the
// source's and the destination's views were first brought to an authoritative checkpoint.
type MoveObservation struct {
	// InSource: the source membership the move named is still there.
	InSource bool
	// MessageKnown: the Node noted which message the move concerned (RememberMoveMessage). Without it nothing
	// can be said of the destination.
	MessageKnown bool
	// InDestination: that message has a membership in the destination mailbox.
	InDestination bool
}

// Applied: the message left its source and is in the destination.
func (observation MoveObservation) Applied() bool {
	return observation.MessageKnown && !observation.InSource && observation.InDestination
}

// NotApplied: the message is still in its source and not in the destination, so the move did not happen and
// repeating it cannot duplicate anything.
func (observation MoveObservation) NotApplied() bool {
	return observation.MessageKnown && observation.InSource && !observation.InDestination
}

// ObserveMove reads MoveObservation for the move operationID from source to destination.
func (r *Repository) ObserveMove(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, operationID string, source mail.DraftProviderReference, destination mail.ProviderMailbox) (MoveObservation, error) {
	if r == nil || r.pool == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) || operationID == "" || destination.Validate() != nil {
		return MoveObservation{}, mail.ErrConflict
	}
	var observation MoveObservation
	var err error
	if observation.InSource, err = r.HasAuthoritativeProviderMembership(ctx, account, logical, source); err != nil {
		return MoveObservation{}, err
	}
	var messageID string
	err = r.pool.QueryRow(ctx, "SELECT message_id FROM node_operation_move_messages WHERE account_id=$1 AND operation_id=$2", account.String(), operationID).Scan(&messageID)
	if errors.Is(err, pgx.ErrNoRows) {
		return observation, nil
	}
	if err != nil {
		return MoveObservation{}, normalizeNodeError(err)
	}
	observation.MessageKnown = true
	err = r.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM node_memberships AS membership
		JOIN node_provider_mailboxes AS active ON active.account_id=membership.account_id AND active.logical_mailbox=membership.logical_mailbox
			AND active.provider_mailbox_id=membership.provider_mailbox_id AND active.epoch=membership.epoch AND active.active
		WHERE membership.account_id=$1 AND membership.logical_mailbox=$2 AND membership.provider_mailbox_id=$3 AND membership.epoch=$4 AND membership.message_id=$5)`,
		account.String(), logical.Bytes(), destination.ID, destination.Epoch, messageID).Scan(&observation.InDestination)
	if err != nil {
		return MoveObservation{}, normalizeNodeError(err)
	}
	return observation, nil
}
