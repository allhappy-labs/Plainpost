package postgres

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantdb"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// NotificationOutbox is the Node PostgreSQL owner for immutable prepared
// ciphertext. It intentionally has no relay route or content-source methods.
type NotificationOutbox struct{ pool tenantdb.DB }

func (r *Repository) NewNotificationOutbox() (*NotificationOutbox, error) {
	if r == nil || r.pool == nil {
		return nil, fmt.Errorf("%w: notification outbox database", notification.ErrConflict)
	}
	return &NotificationOutbox{pool: r.pool}, nil
}

func (outbox *NotificationOutbox) Prepare(ctx context.Context, key notification.PublicationKey, build func() (notification.PreparedBatch, error)) (notification.StoredBatch, error) {
	if !validNotificationKey(key) || build == nil || outbox == nil || outbox.pool == nil {
		return notification.StoredBatch{}, fmt.Errorf("%w: notification publication", notification.ErrConflict)
	}
	// The transaction-scoped advisory lock provides the publication-key
	// serialization; Read Committed deliberately obtains its row snapshot after
	// a waiting contender acquires that lock, so it loads the winner's bytes.
	tx, err := outbox.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return notification.StoredBatch{}, opaqueNotificationError(err)
	}
	defer tx.Rollback(ctx)
	// Serialize absent-key build decisions across restart/concurrent workers.
	// Hash collisions only over-serialize; they cannot alias a publication.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(coalesce(current_setting('plainpost.tenant_id', true), '') || '/' || $1, $2))`, key.Account.String(), int64(key.Revision)); err != nil {
		return notification.StoredBatch{}, opaqueNotificationError(err)
	}
	var terminal bool
	var recipientSetDigest []byte
	err = tx.QueryRow(ctx, `SELECT terminal,recipient_set_digest FROM node_notification_publications WHERE account_id=$1 AND revision=$2 FOR UPDATE`, key.Account.String(), int64(key.Revision)).Scan(&terminal, &recipientSetDigest)
	if err == nil {
		if err := verifyNotificationTerminal(ctx, tx, key, terminal); err != nil {
			return notification.StoredBatch{}, err
		}
		stored, err := loadNotificationBatch(ctx, tx, key, terminal, recipientSetDigest)
		if err != nil {
			return notification.StoredBatch{}, err
		}
		if err := verifyStoredRecipientSet(ctx, tx, key, stored.RecipientSetDigest); err != nil {
			return notification.StoredBatch{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return notification.StoredBatch{}, opaqueNotificationError(err)
		}
		return stored, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return notification.StoredBatch{}, opaqueNotificationError(err)
	}
	prepared, err := build()
	if err != nil {
		return notification.StoredBatch{}, err
	}
	if err := validatePreparedBatch(key, prepared); err != nil {
		return notification.StoredBatch{}, err
	}
	terminal = len(prepared.Envelopes) == 0
	if _, err := tx.Exec(ctx, `INSERT INTO node_notification_publications(account_id,revision,recipient_set_digest,trust_epoch,trust_revision,trust_head,terminal) VALUES($1,$2,$3,$4,$5,$6,$7)`, key.Account.String(), int64(key.Revision), prepared.RecipientSetDigest[:], int64(prepared.RecipientSet.Epoch), int64(prepared.RecipientSet.Revision), prepared.RecipientSet.Head[:], terminal); err != nil {
		return notification.StoredBatch{}, opaqueNotificationError(err)
	}
	for _, recipient := range prepared.RecipientSet.Recipients {
		if _, err := tx.Exec(ctx, `INSERT INTO node_notification_publication_recipients(account_id,revision,recipient_device_id,routing_handle,agreement_public_key) VALUES($1,$2,$3,$4,$5)`, key.Account.String(), int64(key.Revision), recipient.DeviceID.String(), recipient.RoutingHandle[:], recipient.AgreementPublicKey); err != nil {
			return notification.StoredBatch{}, opaqueNotificationError(err)
		}
	}
	for _, item := range prepared.Envelopes {
		if _, err := tx.Exec(ctx, `INSERT INTO node_notification_envelopes(account_id,revision,envelope_digest,replay_id,recipient_device_id,routing_handle,agreement_public_key,producer_device_id,logical_mailbox_id,producer_generation,trust_epoch,trust_revision,trust_head,collapse_digest,expires_at,envelope) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16) ON CONFLICT(tenant_id,account_id,replay_id) DO NOTHING`, key.Account.String(), int64(key.Revision), item.Digest[:], item.Header.ReplayID[:], item.Recipient.DeviceID.String(), item.Recipient.RoutingHandle[:], item.Recipient.AgreementPublicKey, item.Header.ProducerDeviceID.String(), item.Header.LogicalMailboxID[:], int64(item.Header.ProducerAssignmentGeneration), int64(item.Header.TrustEpoch), int64(item.Header.TrustRevision), item.Header.TrustHead[:], item.Header.CollapseDigest[:], item.Header.ExpiresAt, item.Envelope); err != nil {
			return notification.StoredBatch{}, opaqueNotificationError(err)
		}
	}
	if err := recomputeNotificationTerminal(ctx, tx, key); err != nil {
		return notification.StoredBatch{}, err
	}
	terminal, err = notificationPublicationTerminal(ctx, tx, key)
	if err != nil {
		return notification.StoredBatch{}, err
	}
	stored, err := loadNotificationBatch(ctx, tx, key, terminal, prepared.RecipientSetDigest[:])
	if err != nil {
		return notification.StoredBatch{}, err
	}
	if err := verifyStoredRecipientSet(ctx, tx, key, stored.RecipientSetDigest); err != nil {
		return notification.StoredBatch{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return notification.StoredBatch{}, opaqueNotificationError(err)
	}
	return stored, nil
}

func notificationPublicationTerminal(ctx context.Context, tx pgx.Tx, key notification.PublicationKey) (bool, error) {
	var terminal bool
	if err := tx.QueryRow(ctx, `SELECT terminal FROM node_notification_publications WHERE account_id=$1 AND revision=$2`, key.Account.String(), int64(key.Revision)).Scan(&terminal); err != nil {
		return false, opaqueNotificationError(err)
	}
	return terminal, nil
}

// Claim takes a bounded due subset under one opaque lease generation. Empty
// nonterminal results mean another worker owns the work or backoff is active;
// callers must keep the projection publication retryable in that case.
func (outbox *NotificationOutbox) Claim(ctx context.Context, key notification.PublicationKey, lease notification.Lease, limit int) (notification.StoredBatch, error) {
	if !validNotificationKey(key) || lease == (notification.Lease{}) || limit < 1 || limit > 100 || outbox == nil || outbox.pool == nil {
		return notification.StoredBatch{}, fmt.Errorf("%w: notification claim", notification.ErrConflict)
	}
	tx, err := outbox.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return notification.StoredBatch{}, opaqueNotificationError(err)
	}
	defer tx.Rollback(ctx)
	// Exhausted retry rows become terminal without a 25th I/O attempt.
	if _, err := tx.Exec(ctx, `UPDATE node_notification_envelopes SET outcome='rejected',lease_generation=NULL,lease_until=NULL,completed_at=clock_timestamp(),updated_at=clock_timestamp() WHERE account_id=$1 AND revision=$2 AND (outcome IS NULL OR outcome='retryable') AND attempts>=24 AND (lease_until IS NULL OR lease_until<=clock_timestamp())`, key.Account.String(), int64(key.Revision)); err != nil {
		return notification.StoredBatch{}, opaqueNotificationError(err)
	}
	if err := recomputeNotificationTerminal(ctx, tx, key); err != nil {
		return notification.StoredBatch{}, err
	}
	var terminal bool
	var recipientSetDigest []byte
	if err := tx.QueryRow(ctx, `SELECT terminal,recipient_set_digest FROM node_notification_publications WHERE account_id=$1 AND revision=$2 FOR UPDATE`, key.Account.String(), int64(key.Revision)).Scan(&terminal, &recipientSetDigest); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return notification.StoredBatch{}, notification.ErrConflict
		}
		return notification.StoredBatch{}, opaqueNotificationError(err)
	}
	publicationDigest, digestOK := digest32(recipientSetDigest)
	if !digestOK {
		return notification.StoredBatch{}, notification.ErrConflict
	}
	if err := verifyNotificationTerminal(ctx, tx, key, terminal); err != nil {
		return notification.StoredBatch{}, err
	}
	if terminal {
		if err := tx.Commit(ctx); err != nil {
			return notification.StoredBatch{}, opaqueNotificationError(err)
		}
		return notification.StoredBatch{Key: key, RecipientSetDigest: publicationDigest, Terminal: true}, nil
	}
	all, err := loadNotificationBatch(ctx, tx, key, false, recipientSetDigest)
	if err != nil {
		return notification.StoredBatch{}, err
	}
	if err := verifyStoredRecipientSet(ctx, tx, key, all.RecipientSetDigest); err != nil {
		return notification.StoredBatch{}, err
	}
	rows, err := tx.Query(ctx, `WITH due AS (
		SELECT envelope_digest FROM node_notification_envelopes
		WHERE account_id=$1 AND revision=$2 AND (outcome IS NULL OR outcome='retryable')
			AND available_at<=clock_timestamp() AND (lease_until IS NULL OR lease_until<=clock_timestamp()) AND attempts<24
		ORDER BY available_at,envelope_digest LIMIT $3 FOR UPDATE SKIP LOCKED
	) UPDATE node_notification_envelopes AS envelope
	SET lease_generation=$4,lease_until=clock_timestamp()+interval '30 seconds',attempts=attempts+1,updated_at=clock_timestamp()
	FROM due WHERE envelope.account_id=$1 AND envelope.revision=$2 AND envelope.envelope_digest=due.envelope_digest
	RETURNING envelope.envelope_digest,envelope.replay_id,envelope.recipient_device_id,envelope.routing_handle,envelope.agreement_public_key,envelope.producer_device_id,envelope.logical_mailbox_id,envelope.producer_generation,envelope.trust_epoch,envelope.trust_revision,envelope.trust_head,envelope.collapse_digest,envelope.expires_at,envelope.envelope,envelope.outcome,envelope.lease_generation`, key.Account.String(), int64(key.Revision), limit, lease[:])
	if err != nil {
		return notification.StoredBatch{}, opaqueNotificationError(err)
	}
	batch := notification.StoredBatch{Key: key, RecipientSetDigest: publicationDigest}
	for rows.Next() {
		item, err := scanNotificationRow(rows, true)
		if err != nil {
			rows.Close()
			return notification.StoredBatch{}, err
		}
		batch.Envelopes = append(batch.Envelopes, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return notification.StoredBatch{}, opaqueNotificationError(err)
	}
	rows.Close()
	if err := tx.Commit(ctx); err != nil {
		return notification.StoredBatch{}, opaqueNotificationError(err)
	}
	return batch, nil
}

// verifyStoredRecipientSet reconstructs the independently persisted frozen
// recipient evidence, including empty/all-replay-suppressed publications.
func verifyStoredRecipientSet(ctx context.Context, tx pgx.Tx, key notification.PublicationKey, want [sha256.Size]byte) error {
	var epoch, revision int64
	var head []byte
	if err := tx.QueryRow(ctx, `SELECT trust_epoch,trust_revision,trust_head FROM node_notification_publications WHERE account_id=$1 AND revision=$2`, key.Account.String(), int64(key.Revision)).Scan(&epoch, &revision, &head); err != nil || epoch <= 0 || revision <= 0 || len(head) != 32 {
		return notification.ErrConflict
	}
	rows, err := tx.Query(ctx, `SELECT recipient_device_id,routing_handle,agreement_public_key FROM node_notification_publication_recipients WHERE account_id=$1 AND revision=$2 ORDER BY recipient_device_id LIMIT 6`, key.Account.String(), int64(key.Revision))
	if err != nil {
		return opaqueNotificationError(err)
	}
	defer rows.Close()
	set := notification.RecipientSet{Account: key.Account, Epoch: identity.TrustEpoch(epoch), Revision: uint64(revision)}
	copy(set.Head[:], head)
	for rows.Next() {
		var device string
		var route, agreement []byte
		if err := rows.Scan(&device, &route, &agreement); err != nil {
			return opaqueNotificationError(err)
		}
		parsed, err := identity.ParseDeviceID(device)
		if err != nil || len(route) != 32 {
			return notification.ErrConflict
		}
		var recipient notification.Recipient
		recipient.DeviceID = parsed
		copy(recipient.RoutingHandle[:], route)
		recipient.AgreementPublicKey = append([]byte(nil), agreement...)
		set.Recipients = append(set.Recipients, recipient)
	}
	if err := rows.Err(); err != nil || len(set.Recipients) > 5 {
		return notification.ErrConflict
	}
	sort.Slice(set.Recipients, func(left, right int) bool {
		return set.Recipients[left].DeviceID.String() < set.Recipients[right].DeviceID.String()
	})
	digest, err := notification.CanonicalRecipientSetDigest(set)
	if err != nil || digest != want {
		return notification.ErrConflict
	}
	return nil
}

func (outbox *NotificationOutbox) Mark(ctx context.Context, update notification.DeliveryUpdate) (notification.Outcome, error) {
	if !validNotificationKey(update.Key) || update.Digest == [sha256.Size]byte{} || update.Lease == (notification.Lease{}) || !validNotificationOutcome(update.Outcome) || outbox == nil || outbox.pool == nil {
		return "", fmt.Errorf("%w: notification delivery update", notification.ErrConflict)
	}
	var effective notification.Outcome
	err := outbox.transact(ctx, func(tx pgx.Tx) error {
		if update.Outcome == notification.OutcomeRetryable {
			var attempts int16
			err := tx.QueryRow(ctx, `UPDATE node_notification_envelopes SET outcome=CASE WHEN attempts>=24 THEN 'rejected' ELSE 'retryable' END,available_at=CASE WHEN attempts>=24 THEN available_at ELSE clock_timestamp()+make_interval(secs => LEAST(300, attempts)) END,lease_generation=NULL,lease_until=NULL,completed_at=CASE WHEN attempts>=24 THEN clock_timestamp() ELSE NULL END,updated_at=clock_timestamp() WHERE account_id=$1 AND revision=$2 AND envelope_digest=$3 AND lease_generation=$4 AND lease_until>clock_timestamp() AND (outcome IS NULL OR outcome='retryable') RETURNING attempts`, update.Key.Account.String(), int64(update.Key.Revision), update.Digest[:], update.Lease[:]).Scan(&attempts)
			if errors.Is(err, pgx.ErrNoRows) {
				return notification.ErrConflict
			}
			if err != nil {
				return err
			}
			if attempts >= 24 {
				effective = notification.OutcomeRejected
			} else {
				effective = notification.OutcomeRetryable
			}
		} else {
			result, err := tx.Exec(ctx, `UPDATE node_notification_envelopes SET outcome=$5,lease_generation=NULL,lease_until=NULL,completed_at=clock_timestamp(),updated_at=clock_timestamp() WHERE account_id=$1 AND revision=$2 AND envelope_digest=$3 AND lease_generation=$4 AND lease_until>clock_timestamp() AND (outcome IS NULL OR outcome='retryable')`, update.Key.Account.String(), int64(update.Key.Revision), update.Digest[:], update.Lease[:], string(update.Outcome))
			if err != nil {
				return err
			}
			if result.RowsAffected() != 1 {
				return notification.ErrConflict
			}
			effective = update.Outcome
		}
		return recomputeNotificationTerminal(ctx, tx, update.Key)
	})
	if err != nil {
		return "", err
	}
	return effective, nil
}

type notificationBatchQuerier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func recomputeNotificationTerminal(ctx context.Context, tx pgx.Tx, key notification.PublicationKey) error {
	result, err := tx.Exec(ctx, `UPDATE node_notification_publications AS publication SET terminal=NOT EXISTS (SELECT 1 FROM node_notification_envelopes AS envelope WHERE envelope.account_id=publication.account_id AND envelope.revision=publication.revision AND (envelope.outcome IS NULL OR envelope.outcome='retryable')) WHERE account_id=$1 AND revision=$2`, key.Account.String(), int64(key.Revision))
	if err != nil {
		return opaqueNotificationError(err)
	}
	if result.RowsAffected() != 1 {
		return notification.ErrConflict
	}
	return nil
}

// verifyNotificationTerminal refuses a separately corrupted publication flag:
// the flag is a cache, never authority over the immutable envelope rows.
func verifyNotificationTerminal(ctx context.Context, tx pgx.Tx, key notification.PublicationKey, terminal bool) error {
	var pending bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM node_notification_envelopes WHERE account_id=$1 AND revision=$2 AND (outcome IS NULL OR outcome='retryable') LIMIT 1)`, key.Account.String(), int64(key.Revision)).Scan(&pending); err != nil {
		return opaqueNotificationError(err)
	}
	if terminal == pending {
		return notification.ErrConflict
	}
	var overflow bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM node_notification_envelopes WHERE account_id=$1 AND revision=$2 OFFSET 100 LIMIT 1)`, key.Account.String(), int64(key.Revision)).Scan(&overflow); err != nil {
		return opaqueNotificationError(err)
	}
	if overflow {
		return notification.ErrConflict
	}
	return nil
}

func scanNotificationRow(rows pgx.Rows, claimed bool) (notification.StoredEnvelope, error) {
	var digest, replay, route, agreement, head, collapse, envelope, lease []byte
	var recipientID, producerID string
	var mailbox []byte
	var generation, epoch, revision int64
	var expires time.Time
	var outcome *string
	if err := rows.Scan(&digest, &replay, &recipientID, &route, &agreement, &producerID, &mailbox, &generation, &epoch, &revision, &head, &collapse, &expires, &envelope, &outcome, &lease); err != nil {
		return notification.StoredEnvelope{}, opaqueNotificationError(err)
	}
	item, err := scanStoredNotificationEnvelope(digest, replay, recipientID, route, agreement, producerID, mailbox, generation, epoch, revision, head, collapse, expires, envelope, outcome)
	if err != nil {
		return notification.StoredEnvelope{}, err
	}
	if claimed && len(lease) != 16 {
		return notification.StoredEnvelope{}, notification.ErrConflict
	}
	if len(lease) == 16 {
		copy(item.Lease[:], lease)
	}
	return item, nil
}

func loadNotificationBatch(ctx context.Context, query notificationBatchQuerier, key notification.PublicationKey, terminal bool, recipientSetDigest []byte) (notification.StoredBatch, error) {
	digest, ok := digest32(recipientSetDigest)
	if !ok {
		return notification.StoredBatch{}, notification.ErrConflict
	}
	rows, err := query.Query(ctx, `SELECT envelope_digest,replay_id,recipient_device_id,routing_handle,agreement_public_key,producer_device_id,logical_mailbox_id,producer_generation,trust_epoch,trust_revision,trust_head,collapse_digest,expires_at,envelope,outcome FROM node_notification_envelopes WHERE account_id=$1 AND revision=$2 ORDER BY envelope_digest LIMIT 101`, key.Account.String(), int64(key.Revision))
	if err != nil {
		return notification.StoredBatch{}, opaqueNotificationError(err)
	}
	defer rows.Close()
	batch := notification.StoredBatch{Key: key, RecipientSetDigest: digest, Terminal: terminal}
	for rows.Next() {
		var digest, replay, route, agreement, head, collapse, envelope []byte
		var recipientID, producerID string
		var mailbox []byte
		var generation, epoch, revision int64
		var expires time.Time
		var outcome *string
		if err := rows.Scan(&digest, &replay, &recipientID, &route, &agreement, &producerID, &mailbox, &generation, &epoch, &revision, &head, &collapse, &expires, &envelope, &outcome); err != nil {
			return notification.StoredBatch{}, opaqueNotificationError(err)
		}
		item, err := scanStoredNotificationEnvelope(digest, replay, recipientID, route, agreement, producerID, mailbox, generation, epoch, revision, head, collapse, expires, envelope, outcome)
		if err != nil {
			return notification.StoredBatch{}, err
		}
		batch.Envelopes = append(batch.Envelopes, item)
		if len(batch.Envelopes) > 100 {
			return notification.StoredBatch{}, notification.ErrConflict
		}
	}
	if err := rows.Err(); err != nil {
		return notification.StoredBatch{}, opaqueNotificationError(err)
	}
	if !terminal && len(batch.Envelopes) == 0 {
		return notification.StoredBatch{}, notification.ErrConflict
	}
	return batch, nil
}

func scanStoredNotificationEnvelope(digest, replay []byte, recipientID string, route, agreement []byte, producerID string, mailbox []byte, generation, epoch, revision int64, head, collapse []byte, expires time.Time, envelope []byte, outcome *string) (notification.StoredEnvelope, error) {
	var result notification.StoredEnvelope
	recipient, err := identity.ParseDeviceID(recipientID)
	if err != nil || len(digest) != sha256.Size || len(replay) != sha256.Size || len(route) != 32 || len(agreement) != 65 || len(mailbox) != 32 || generation <= 0 || len(head) != sha256.Size || len(collapse) != sha256.Size || len(envelope) == 0 || len(envelope) > 4096 || epoch <= 0 || revision <= 0 || expires.IsZero() {
		return result, notification.ErrConflict
	}
	producer, err := identity.ParseDeviceID(producerID)
	if err != nil {
		return result, notification.ErrConflict
	}
	if outcome != nil && !validNotificationOutcome(notification.Outcome(*outcome)) {
		return result, notification.ErrConflict
	}
	copy(result.Digest[:], digest)
	copy(result.Header.ReplayID[:], replay)
	copy(result.Recipient.RoutingHandle[:], route)
	result.Recipient.DeviceID = recipient
	result.Recipient.AgreementPublicKey = append([]byte(nil), agreement...)
	result.Header.RecipientRoutingHandle = result.Recipient.RoutingHandle
	result.Header.RecipientDeviceID = recipient
	result.Header.NodeID = producer
	result.Header.ProducerDeviceID = producer
	copy(result.Header.LogicalMailboxID[:], mailbox)
	result.Header.ProducerAssignmentGeneration = uint64(generation)
	result.Header.TrustEpoch = identity.TrustEpoch(epoch)
	result.Header.TrustRevision = uint64(revision)
	copy(result.Header.TrustHead[:], head)
	copy(result.Header.CollapseDigest[:], collapse)
	result.Header.ExpiresAt = expires.UTC()
	result.Envelope = append([]byte(nil), envelope...)
	if outcome != nil {
		result.Outcome = notification.Outcome(*outcome)
	}
	if result.Digest != sha256.Sum256(result.Envelope) {
		return notification.StoredEnvelope{}, notification.ErrConflict
	}
	canonical, err := notification.ParseOpaqueHeader(result.Envelope)
	if err != nil || canonical.ReplayID != result.Header.ReplayID || canonical.RecipientRoutingHandle != result.Header.RecipientRoutingHandle || canonical.RecipientDeviceID != result.Header.RecipientDeviceID || canonical.ProducerDeviceID != result.Header.ProducerDeviceID || canonical.LogicalMailboxID != result.Header.LogicalMailboxID || canonical.ProducerAssignmentGeneration != result.Header.ProducerAssignmentGeneration || canonical.TrustEpoch != result.Header.TrustEpoch || canonical.TrustRevision != result.Header.TrustRevision || canonical.TrustHead != result.Header.TrustHead || canonical.CollapseDigest != result.Header.CollapseDigest || !canonical.ExpiresAt.Equal(result.Header.ExpiresAt) {
		return notification.StoredEnvelope{}, notification.ErrConflict
	}
	result.Header = canonical
	return result, nil
}

func digest32(value []byte) ([sha256.Size]byte, bool) {
	var result [sha256.Size]byte
	if len(value) != len(result) {
		return result, false
	}
	copy(result[:], value)
	return result, result != [sha256.Size]byte{}
}

func validatePreparedBatch(key notification.PublicationKey, prepared notification.PreparedBatch) error {
	digest, err := notification.CanonicalRecipientSetDigest(prepared.RecipientSet)
	if prepared.Key != key || prepared.RecipientSet.Account != key.Account || prepared.RecipientSetDigest == [sha256.Size]byte{} || err != nil || digest != prepared.RecipientSetDigest || len(prepared.Envelopes) > 100 {
		return notification.ErrConflict
	}
	seen := make(map[[sha256.Size]byte]struct{}, len(prepared.Envelopes))
	var producer identity.DeviceID
	for _, item := range prepared.Envelopes {
		canonical, parseErr := notification.ParseOpaqueHeader(item.Envelope)
		if item.Outcome != "" || parseErr != nil || canonical != item.Header || item.Digest != sha256.Sum256(item.Envelope) || len(item.Envelope) == 0 || len(item.Envelope) > 4096 || item.Recipient.DeviceID.IsZero() || item.Header.RecipientDeviceID != item.Recipient.DeviceID || item.Header.RecipientRoutingHandle != item.Recipient.RoutingHandle || item.Header.ProducerDeviceID.IsZero() || item.Header.LogicalMailboxID == (identity.LogicalMailboxID{}) || item.Header.ProducerAssignmentGeneration == 0 || item.Header.CollapseDigest == [sha256.Size]byte{} || item.Header.ExpiresAt.IsZero() || len(item.Recipient.AgreementPublicKey) != 65 {
			return notification.ErrConflict
		}
		if producer.IsZero() {
			producer = item.Header.ProducerDeviceID
		} else if producer != item.Header.ProducerDeviceID {
			return notification.ErrConflict
		}
		member := false
		for _, recipient := range prepared.RecipientSet.Recipients {
			if recipient.DeviceID == item.Recipient.DeviceID && recipient.RoutingHandle == item.Recipient.RoutingHandle && string(recipient.AgreementPublicKey) == string(item.Recipient.AgreementPublicKey) {
				// The envelope carries the recipient's head: its own stamp
				// under a Central link, else the set's.
				stamp := notification.StampFor(prepared.RecipientSet, recipient)
				member = item.Header.TrustEpoch == stamp.Epoch && item.Header.TrustRevision == stamp.Revision && item.Header.TrustHead == stamp.Head
				break
			}
		}
		if !member {
			return notification.ErrConflict
		}
		if _, duplicate := seen[item.Digest]; duplicate {
			return notification.ErrConflict
		}
		seen[item.Digest] = struct{}{}
	}
	return nil
}

func validNotificationKey(key notification.PublicationKey) bool {
	return !key.Account.IsZero() && key.Revision > 0 && key.Revision <= math.MaxInt64
}

func validNotificationOutcome(outcome notification.Outcome) bool {
	switch outcome {
	case notification.OutcomeAccepted, notification.OutcomeIdempotent, notification.OutcomeRetryable, notification.OutcomeExpired, notification.OutcomeRevoked, notification.OutcomeMalformed, notification.OutcomeRejected:
		return true
	default:
		return false
	}
}

func (outbox *NotificationOutbox) transact(ctx context.Context, run func(pgx.Tx) error) error {
	tx, err := outbox.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return opaqueNotificationError(err)
	}
	defer tx.Rollback(ctx)
	if err := run(tx); err != nil {
		if errors.Is(err, notification.ErrConflict) {
			return err
		}
		return opaqueNotificationError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return opaqueNotificationError(err)
	}
	return nil
}

func opaqueNotificationError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return notification.ErrRetryable
}
