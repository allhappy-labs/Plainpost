package notification

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/rivo/uniseg"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	protocolnotification "github.com/allhappy-labs/plainpost/services/protocol/notification"
)

const (
	maxRecipientsPerPublication = 5
	maxMessagesPerPublication   = 20
	maxEnvelopesPerPublication  = maxRecipientsPerPublication * maxMessagesPerPublication
	maxNotificationAge          = 15 * time.Minute
	// maxProviderClockAhead is how far in the Node's future a provider may
	// stamp a message's arrival and still have it notify: a provider's clock
	// can run a little ahead of the Node's.
	maxProviderClockAhead = 5 * time.Minute
)

type Outcome = protocolnotification.Outcome

const (
	OutcomeAccepted   = protocolnotification.OutcomeAccepted
	OutcomeIdempotent = protocolnotification.OutcomeIdempotent
	OutcomeRetryable  = protocolnotification.OutcomeRetryable
	OutcomeExpired    = protocolnotification.OutcomeExpired
	OutcomeRevoked    = protocolnotification.OutcomeRevoked
	OutcomeMalformed  = protocolnotification.OutcomeMalformed
	OutcomeRejected   = protocolnotification.OutcomeRejected
)

var ErrRetryable = protocolnotification.ErrRetryable
var ErrNotConfigured = protocolnotification.ErrNotConfigured

// PolicyMode is the user-selected presentation privacy level. The mode is
// applied before sealing; no plaintext policy decision crosses the relay.
type PolicyMode string

const (
	PolicyRich          PolicyMode = "rich_preview"
	PolicySenderSubject PolicyMode = "sender_subject"
	PolicyGeneric       PolicyMode = "generic"
	PolicyOff           PolicyMode = "off"
)

type MailboxPolicy struct {
	Mode    PolicyMode
	Version uint16
}

// PolicyState is the authenticated UI-facing policy projection. ScopeVersion
// remains monotonic even after a mailbox override is cleared; Version is the
// effective presentation version used by notification replay/dedupe.
type PolicyState struct {
	Mode         PolicyMode
	Version      uint16
	ScopeVersion uint16
	Override     bool
}

type PolicyUpdate struct {
	Mailbox        *identity.LogicalMailboxID
	Mode           PolicyMode
	Clear          bool
	Expected       uint16
	IdempotencyKey string
	Device         identity.DeviceID
	Epoch          uint64
}

type PolicyStore interface {
	NotificationPolicyState(context.Context, identity.AccountID, *identity.LogicalMailboxID) (PolicyState, error)
	ApplyNotificationPolicy(context.Context, identity.AccountID, PolicyUpdate) (PolicyState, error)
}

type PolicySource interface {
	NotificationPolicy(context.Context, identity.AccountID, identity.LogicalMailboxID) (MailboxPolicy, error)
}

type NotificationWatermark struct {
	Revision uint64
}

type WatermarkSource interface {
	NotificationWatermark(context.Context, identity.AccountID, identity.LogicalMailboxID) (NotificationWatermark, error)
	AdvanceNotificationWatermark(context.Context, identity.AccountID, identity.LogicalMailboxID, uint64) error
}

// RecipientSet is a frozen, canonical current iOS recipient snapshot. The
// source must exclude inactive, non-iOS, duplicate, wrong-account, stale-head,
// and malformed recipients before returning it.
type RecipientSet struct {
	Account    identity.AccountID
	Epoch      identity.TrustEpoch
	Revision   uint64
	Head       [sha256.Size]byte
	Recipients []Recipient
}

// RecipientAuthority is an injected current-account-trust seam. It returns
// no private keys, APNs tokens, endpoint data, or provider state.
type RecipientAuthority interface {
	Current(context.Context, identity.AccountID) (RecipientSet, error)
}

// LinkedAssignmentGeneration is the producer assignment generation every
// envelope carries. Push goes only through the Node's Central link, and
// Central checks no assignment under a link; the envelope header keeps the
// field and the iPhone's extension only needs it non-zero.
const LinkedAssignmentGeneration uint64 = 1 << 62

// ContentSource revalidates one identity-only committed change against the
// normalized projection. false means it is not a current new-Inbox message.
type ContentSource interface {
	NotificationContent(context.Context, identity.AccountID, mail.ProjectionChange) (Content, bool, error)
}

// ContentEvidenceSource is the Node-only extension of ContentSource. Arrival
// evidence is consumed for eligibility and never enters the shared envelope
// protocol or relay payload.
type ContentEvidenceSource interface {
	NotificationContentEvidence(context.Context, identity.AccountID, mail.ProjectionChange) (ContentEvidence, bool, error)
}

type ContentEvidence struct {
	Content         Content
	ProviderArrival time.Time
}

// PublicationKey identifies one committed projection publication in the Node
// outbox. Account is local-only and never part of an envelope or relay request.
type PublicationKey struct {
	Account  identity.AccountID
	Revision uint64
}

// PreparedBatch is the exact, frozen ciphertext set written atomically before
// relay I/O. Empty is a durable terminal result, not an invitation to re-read
// later content or recipient state.
type PreparedBatch struct {
	Key                PublicationKey
	RecipientSet       RecipientSet
	RecipientSetDigest [sha256.Size]byte
	Envelopes          []StoredEnvelope
}

// StoredBatch is the outbox's immutable replay value. Terminal is true for
// an empty eligible result or when every stored envelope has a terminal mark.
type StoredBatch struct {
	Key                PublicationKey
	RecipientSetDigest [sha256.Size]byte
	Envelopes          []StoredEnvelope
	Terminal           bool
}

// StoredEnvelope retains only ciphertext and opaque routing authority needed
// to retry byte-for-byte. Content is never retained outside Envelope.
type StoredEnvelope struct {
	Recipient Recipient
	Header    Header
	Envelope  []byte
	Digest    [sha256.Size]byte
	Outcome   Outcome
	Lease     Lease
}

// Submission is the opaque Node-to-relay record. Account, content, provider,
// route token, and signing keys never enter this seam.
type Submission struct {
	Envelope                     []byte
	Digest                       [sha256.Size]byte
	RoutingHandle                [routingHandleBytes]byte
	RecipientID                  identity.DeviceID
	NodeID                       identity.DeviceID
	ProducerDeviceID             identity.DeviceID
	LogicalMailboxID             identity.LogicalMailboxID
	ProducerAssignmentGeneration uint64
	TrustEpoch                   identity.TrustEpoch
	TrustRevision                uint64
	TrustHead                    [sha256.Size]byte
	ExpiresAt                    time.Time
	CollapseDigest               [sha256.Size]byte
}

// DeliveryUpdate is the only mutable Node outbox transition.
type DeliveryUpdate struct {
	Key     PublicationKey
	Digest  [sha256.Size]byte
	Outcome Outcome
	Lease   Lease
}

// Lease is a one-use opaque claim generation. It is Node-local only and
// fences a delayed worker from acknowledging another worker's retry.
type Lease [16]byte

// Outbox keeps the read-or-build decision inside its transactional adapter.
// The build closure runs only for an absent key, preventing retry encryption
// under a newly admitted recipient set after restart or concurrent Publish.
type Outbox interface {
	Prepare(context.Context, PublicationKey, func() (PreparedBatch, error)) (StoredBatch, error)
	Claim(context.Context, PublicationKey, Lease, int) (StoredBatch, error)
	Mark(context.Context, DeliveryUpdate) (Outcome, error)
}

type Relay interface {
	Submit(context.Context, Submission) (Outcome, error)
}

// DeviceFilterSource reads the notification filter a recipient device set
// for itself (its notification_filter.v1 user record, payload opened). found
// is false when the device has none, or the record was written by another
// device: a device sets only its own filter.
type DeviceFilterSource interface {
	NotificationFilterRecord(ctx context.Context, account identity.AccountID, device identity.DeviceID) (payload []byte, found bool, err error)
}

type ProducerDependencies struct {
	Recipients RecipientAuthority
	Content    ContentSource
	Signer     NodeSigner
	Outbox     Outbox
	Relay      Relay
	Policy     PolicySource
	Watermarks WatermarkSource
	// Filters, when set, leaves out of a new-mail push each recipient whose
	// own filter would not alert on the message (nil sends to every one).
	Filters DeviceFilterSource
	Clock   func() time.Time
	Random  io.Reader
}

// Producer is the deep post-commit notification module. Publishing performs
// current content revalidation and durable preparation before any relay I/O;
// callers only receive a retryable/nonretryable result.
type Producer struct {
	recipients RecipientAuthority
	content    ContentSource
	signer     NodeSigner
	outbox     Outbox
	relay      Relay
	policy     PolicySource
	watermarks WatermarkSource
	filters    DeviceFilterSource
	clock      func() time.Time
	random     io.Reader
	randomMu   sync.Mutex
}

func NewProducer(dependencies ProducerDependencies) (*Producer, error) {
	if dependencies.Recipients == nil || dependencies.Content == nil || dependencies.Signer == nil || dependencies.Outbox == nil || dependencies.Relay == nil || dependencies.Signer.NodeID().IsZero() {
		return nil, fmt.Errorf("%w: notification producer dependency", ErrNotConfigured)
	}
	if dependencies.Clock == nil {
		dependencies.Clock = time.Now
	}
	if dependencies.Random == nil {
		dependencies.Random = cryptorand.Reader
	}
	return &Producer{recipients: dependencies.Recipients, content: dependencies.Content, signer: dependencies.Signer, outbox: dependencies.Outbox, relay: dependencies.Relay, policy: dependencies.Policy, watermarks: dependencies.Watermarks, filters: dependencies.Filters, clock: dependencies.Clock, random: dependencies.Random}, nil
}

// Publish accepts only a committed identity-only projection. It never calls a
// provider and returns ErrRetryable only after a durable retryable mark.
func (producer *Producer) Publish(ctx context.Context, projection mail.CommittedProjection) error {
	if producer == nil || projection.Validate() != nil {
		return fmt.Errorf("%w: committed notification publication", ErrConflict)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	key := PublicationKey{Account: projection.Account, Revision: projection.Revision}
	stored, err := producer.outbox.Prepare(ctx, key, func() (PreparedBatch, error) {
		return producer.prepare(ctx, key, projection)
	})
	if err != nil {
		return err
	}
	if stored.Key != key {
		return fmt.Errorf("%w: notification outbox key", ErrConflict)
	}
	if producer.watermarks != nil {
		seen := make(map[identity.LogicalMailboxID]struct{}, len(projection.Changes))
		for _, change := range projection.Changes {
			if change.LogicalMailbox == (identity.LogicalMailboxID{}) {
				continue
			}
			if _, ok := seen[change.LogicalMailbox]; ok {
				continue
			}
			seen[change.LogicalMailbox] = struct{}{}
			if err := producer.watermarks.AdvanceNotificationWatermark(ctx, key.Account, change.LogicalMailbox, key.Revision); err != nil {
				return retryableNotificationError(err)
			}
		}
	}
	_, err = producer.deliverStored(ctx, key, stored)
	return err
}

// deliverStored claims and relays a prepared batch's pending envelopes. It
// reports whether the relay accepted at least one envelope of the batch.
func (producer *Producer) deliverStored(ctx context.Context, key PublicationKey, stored StoredBatch) (bool, error) {
	if stored.Terminal {
		return anyDelivered(stored.Envelopes), nil
	}
	var lease Lease
	if err := producer.readRandom(lease[:]); err != nil {
		return false, ErrRetryable
	}
	claimed, err := producer.outbox.Claim(ctx, key, lease, maxEnvelopesPerPublication)
	if err != nil {
		return false, retryableNotificationError(err)
	}
	if claimed.Key != key || len(claimed.Envelopes) > maxEnvelopesPerPublication {
		return false, fmt.Errorf("%w: notification outbox claim", ErrConflict)
	}
	if claimed.Terminal {
		return anyDelivered(claimed.Envelopes), nil
	}
	if len(claimed.Envelopes) == 0 {
		// A nonterminal row is leased by another worker or awaiting backoff; it
		// must hold the projection publication open rather than masquerade as
		// a successful idempotent send.
		return false, ErrRetryable
	}
	delivered := false
	for _, item := range claimed.Envelopes {
		if item.Outcome != "" && item.Outcome != OutcomeRetryable {
			delivered = delivered || deliveredOutcome(item.Outcome)
			continue
		}
		outcome, err := producer.deliver(ctx, key, item)
		if err != nil {
			return false, err
		}
		delivered = delivered || deliveredOutcome(outcome)
	}
	return delivered, nil
}

func deliveredOutcome(outcome Outcome) bool {
	return outcome == OutcomeAccepted || outcome == OutcomeIdempotent
}

func anyDelivered(envelopes []StoredEnvelope) bool {
	for _, item := range envelopes {
		if deliveredOutcome(item.Outcome) {
			return true
		}
	}
	return false
}

// PublishEvent prepares and relays one typed event under its event key. An
// event older than the envelope lifetime is recorded as an empty terminal
// batch instead of being sent late. delivered is false when nothing reached
// the relay's accepted state (stale, policy off, rejected or revoked).
func (producer *Producer) PublishEvent(ctx context.Context, event StoredEvent) (delivered bool, err error) {
	if producer == nil || event.Account.IsZero() || event.Sequence == 0 || event.Sequence >= EventPublicationKeyBase || event.Kind == protocolnotification.KindNewMail || !event.Kind.Valid() || event.LogicalMailbox == (identity.LogicalMailboxID{}) {
		return false, fmt.Errorf("%w: notification event", ErrConflict)
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	key := EventPublicationKey(event.Account, event.Sequence)
	stored, err := producer.outbox.Prepare(ctx, key, func() (PreparedBatch, error) {
		return producer.prepareEvent(ctx, key, event)
	})
	if err != nil {
		return false, err
	}
	if stored.Key != key {
		return false, fmt.Errorf("%w: notification outbox key", ErrConflict)
	}
	return producer.deliverStored(ctx, key, stored)
}

func (producer *Producer) prepareEvent(ctx context.Context, key PublicationKey, event StoredEvent) (PreparedBatch, error) {
	set, err := producer.recipients.Current(ctx, key.Account)
	if err != nil {
		return PreparedBatch{}, retryableNotificationError(err)
	}
	if err := validateRecipientSet(set, key.Account); err != nil {
		return PreparedBatch{}, err
	}
	prepared := PreparedBatch{Key: key, RecipientSet: set, RecipientSetDigest: recipientSetDigest(set)}
	if len(set.Recipients) == 0 {
		return prepared, nil
	}
	issued := producer.clock().UTC().Truncate(time.Second)
	if !event.CreatedAt.IsZero() && issued.Sub(event.CreatedAt) > maxNotificationAge {
		return prepared, nil
	}
	policy := MailboxPolicy{Mode: PolicyRich, Version: 1}
	if producer.policy != nil {
		if policy, err = producer.policy.NotificationPolicy(ctx, key.Account, event.LogicalMailbox); err != nil {
			return PreparedBatch{}, retryableNotificationError(err)
		}
	}
	if err := validateMailboxPolicy(policy); err != nil {
		return PreparedBatch{}, err
	}
	mode := policy.Mode
	if mode == PolicyOff {
		// A service notice is the owner's warning. "Off" is about mail: the notice goes, with
		// nothing but the generic words.
		if !event.Kind.AlwaysDelivered() {
			return prepared, nil
		}
		mode = PolicyGeneric
	}
	tokens := protocolnotification.DeriveIdentityTokens(event.LogicalMailbox, event.MessageID, event.ThreadID)
	content := applyEventPolicy(Content{Kind: event.Kind, MailboxToken: tokens.Mailbox, ThreadToken: tokens.Thread, MessageToken: tokens.Message, Sender: event.Sender, Subject: event.Subject, Preview: event.Preview, Badge: event.Badge}, mode)
	if err := validateContent(content); err != nil {
		return PreparedBatch{}, err
	}
	messageDigest := eventDigest(key.Account, event.EventID)
	for _, recipient := range set.Recipients {
		replay := replayDigest(key, messageDigest, recipient.DeviceID, policy.Version)
		collapse := collapseDigest(recipient, messageDigest, content.ThreadToken)
		stamp := StampFor(set, recipient)
		input := EnvelopeInput{Account: key.Account, Recipient: recipient, NodeID: producer.signer.NodeID(), ProducerDeviceID: producer.signer.NodeID(), LogicalMailboxID: event.LogicalMailbox, ProducerAssignmentGeneration: LinkedAssignmentGeneration, TrustEpoch: stamp.Epoch, TrustRevision: stamp.Revision, TrustHead: stamp.Head, PolicyVersion: policy.Version, MessageDigest: messageDigest, ReplayID: replay, CollapseDigest: collapse, IssuedAt: issued, Content: content}
		wire, err := producer.seal(ctx, input)
		if err != nil {
			return PreparedBatch{}, retryableNotificationError(err)
		}
		input.Content = Content{}
		prepared.Envelopes = append(prepared.Envelopes, StoredEnvelope{Recipient: cloneRecipient(recipient), Header: headerFromInput(input), Envelope: append([]byte(nil), wire...), Digest: sha256.Sum256(wire)})
	}
	return prepared, nil
}

func (producer *Producer) prepare(ctx context.Context, key PublicationKey, projection mail.CommittedProjection) (PreparedBatch, error) {
	set, err := producer.recipients.Current(ctx, key.Account)
	if err != nil {
		return PreparedBatch{}, retryableNotificationError(err)
	}
	if err := validateRecipientSet(set, key.Account); err != nil {
		return PreparedBatch{}, err
	}
	digest := recipientSetDigest(set)
	prepared := PreparedBatch{Key: key, RecipientSet: set, RecipientSetDigest: digest}
	if len(set.Recipients) == 0 {
		// Nothing to seal for anyone: a terminal empty batch.
		slog.Info("notification skipped", "reason", "no_recipients", "revision", key.Revision)
		return prepared, nil
	}
	issued := producer.clock().UTC().Truncate(time.Second)
	filters := producer.recipientFilters(key.Account)
	messages := 0
	seenMessages := make(map[[sha256.Size]byte]struct{}, len(projection.Changes))
	for _, change := range projection.Changes {
		if change.Kind != mail.ProjectionUpsert || change.BaselineSuppressed || change.MessageID == "" || change.ThreadID == "" {
			continue
		}
		if producer.watermarks != nil {
			watermark, err := producer.watermarks.NotificationWatermark(ctx, key.Account, change.LogicalMailbox)
			if err != nil {
				return PreparedBatch{}, retryableNotificationError(err)
			}
			if key.Revision <= watermark.Revision {
				slog.Info("notification skipped", "reason", "watermark", "revision", key.Revision, "watermark", watermark.Revision)
				continue
			}
		}
		messageDigest := committedMessageDigest(key.Account, change)
		if _, duplicate := seenMessages[messageDigest]; duplicate {
			continue
		}
		seenMessages[messageDigest] = struct{}{}
		var content Content
		var providerArrival time.Time
		var eligible bool
		var err error
		if source, ok := producer.content.(ContentEvidenceSource); ok {
			var evidence ContentEvidence
			evidence, eligible, err = source.NotificationContentEvidence(ctx, key.Account, change)
			content, providerArrival = evidence.Content, evidence.ProviderArrival
		} else {
			content, eligible, err = producer.content.NotificationContent(ctx, key.Account, change)
		}
		if err != nil {
			return PreparedBatch{}, retryableNotificationError(err)
		}
		if !eligible {
			slog.Info("notification skipped", "reason", "ineligible", "revision", key.Revision)
			continue
		}
		if !providerArrival.IsZero() && (providerArrival.After(issued.Add(maxProviderClockAhead)) || issued.Sub(providerArrival) > maxNotificationAge) {
			slog.Info("notification skipped", "reason", "arrival_window", "arrival", providerArrival, "issued", issued)
			continue
		}
		policy := MailboxPolicy{Mode: PolicyRich, Version: 1}
		if producer.policy != nil {
			policy, err = producer.policy.NotificationPolicy(ctx, key.Account, change.LogicalMailbox)
			if err != nil {
				return PreparedBatch{}, retryableNotificationError(err)
			}
		}
		if err := validateMailboxPolicy(policy); err != nil {
			return PreparedBatch{}, err
		}
		content = applyMailboxPolicy(content, policy.Mode)
		if policy.Mode == PolicyOff {
			slog.Info("notification skipped", "reason", "policy_off")
			continue
		}
		if messages == maxMessagesPerPublication {
			// The bound is on what one publication pushes, not a reason to fail it. Failing here never ended:
			// the publisher retried the same revision, nothing after it was pushed, and the account's pushes
			// stopped until the burst aged out of the arrival window (NS-3). The first messages are pushed;
			// the badge they carry counts the rest.
			slog.Info("notification skipped", "reason", "publication_bound", "revision", key.Revision)
			break
		}
		if err := validateContent(content); err != nil {
			// Text the envelope refuses never costs the alert: it goes out
			// generic instead.
			slog.Warn("notification content refused; sending it generic", "error", err)
			content = applyMailboxPolicy(content, PolicyGeneric)
			if err := validateContent(content); err != nil {
				return PreparedBatch{}, err
			}
		}
		content = fitContentHints(content)
		messages++
		facts := filterFacts(content)
		for _, recipient := range set.Recipients {
			if !filters.shouldAlert(ctx, recipient.DeviceID, facts) {
				slog.Info("notification skipped", "reason", "device_filter", "revision", key.Revision, "recipient", recipient.DeviceID.String())
				continue
			}
			replay := replayDigest(key, messageDigest, recipient.DeviceID, policy.Version)
			collapse := collapseDigest(recipient, messageDigest, content.ThreadToken)
			generation := LinkedAssignmentGeneration
			stamp := StampFor(set, recipient)
			wire, err := producer.seal(ctx, EnvelopeInput{Account: key.Account, Recipient: recipient, NodeID: producer.signer.NodeID(), ProducerDeviceID: producer.signer.NodeID(), LogicalMailboxID: change.LogicalMailbox, ProducerAssignmentGeneration: generation, TrustEpoch: stamp.Epoch, TrustRevision: stamp.Revision, TrustHead: stamp.Head, PolicyVersion: policy.Version, MessageDigest: messageDigest, ReplayID: replay, CollapseDigest: collapse, IssuedAt: issued, Content: content})
			if err != nil {
				// Mounted signer/RNG adapters can fail with implementation-specific
				// diagnostics. Publish exposes only its closed retry/conflict surface.
				return PreparedBatch{}, retryableNotificationError(err)
			}
			header := headerFromInput(EnvelopeInput{Recipient: recipient, NodeID: producer.signer.NodeID(), ProducerDeviceID: producer.signer.NodeID(), LogicalMailboxID: change.LogicalMailbox, ProducerAssignmentGeneration: generation, TrustEpoch: stamp.Epoch, TrustRevision: stamp.Revision, TrustHead: stamp.Head, PolicyVersion: policy.Version, MessageDigest: messageDigest, ReplayID: replay, CollapseDigest: collapse, IssuedAt: issued})
			prepared.Envelopes = append(prepared.Envelopes, StoredEnvelope{Recipient: cloneRecipient(recipient), Header: header, Envelope: append([]byte(nil), wire...), Digest: sha256.Sum256(wire)})
		}
	}
	return prepared, nil
}

func (producer *Producer) deliver(ctx context.Context, key PublicationKey, item StoredEnvelope) (Outcome, error) {
	if !validStoredEnvelope(item) || item.Lease == (Lease{}) {
		return "", fmt.Errorf("%w: stored notification envelope", ErrConflict)
	}
	set, err := producer.recipients.Current(ctx, key.Account)
	if err != nil {
		return "", retryableNotificationError(err)
	}
	if err := validateRecipientSet(set, key.Account); err != nil {
		// A malformed authority answer is not evidence of revocation. Do not
		// terminalize an otherwise retryable durable envelope on corruption.
		return "", err
	}
	// Central checks no assignment generation or trust head under the
	// link: an envelope goes as long as its recipient's route and key are
	// still current.
	if !setContainsRoute(set, item) {
		_, err := producer.outbox.Mark(ctx, DeliveryUpdate{Key: key, Digest: item.Digest, Outcome: OutcomeRevoked, Lease: item.Lease})
		return "", retryableNotificationError(err)
	}
	if !producer.clock().UTC().Before(item.Header.ExpiresAt) {
		_, err := producer.outbox.Mark(ctx, DeliveryUpdate{Key: key, Digest: item.Digest, Outcome: OutcomeExpired, Lease: item.Lease})
		return "", retryableNotificationError(err)
	}
	submission := Submission{Envelope: append([]byte(nil), item.Envelope...), Digest: item.Digest, RoutingHandle: item.Header.RecipientRoutingHandle, RecipientID: item.Header.RecipientDeviceID, NodeID: item.Header.NodeID, ProducerDeviceID: item.Header.ProducerDeviceID, LogicalMailboxID: item.Header.LogicalMailboxID, ProducerAssignmentGeneration: item.Header.ProducerAssignmentGeneration, TrustEpoch: item.Header.TrustEpoch, TrustRevision: item.Header.TrustRevision, TrustHead: item.Header.TrustHead, ExpiresAt: item.Header.ExpiresAt, CollapseDigest: item.Header.CollapseDigest}
	outcome, err := producer.relay.Submit(ctx, submission)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if terminal, ok := terminalRelayOutcome(err); ok {
			effective, markErr := producer.outbox.Mark(ctx, DeliveryUpdate{Key: key, Digest: item.Digest, Outcome: terminal, Lease: item.Lease})
			if markErr != nil {
				return "", retryableNotificationError(markErr)
			}
			if effective == OutcomeRetryable {
				return "", ErrRetryable
			}
			return effective, nil
		}
		effective, markErr := producer.outbox.Mark(ctx, DeliveryUpdate{Key: key, Digest: item.Digest, Outcome: OutcomeRetryable, Lease: item.Lease})
		if markErr != nil {
			return "", retryableNotificationError(markErr)
		}
		if effective == OutcomeRetryable {
			return "", ErrRetryable
		}
		return effective, nil
	}
	if !validOutcome(outcome) {
		return "", fmt.Errorf("%w: relay outcome", ErrConflict)
	}
	effective, err := producer.outbox.Mark(ctx, DeliveryUpdate{Key: key, Digest: item.Digest, Outcome: outcome, Lease: item.Lease})
	if err != nil {
		return "", retryableNotificationError(err)
	}
	if effective == OutcomeRetryable {
		return "", ErrRetryable
	}
	return effective, nil
}

func terminalRelayOutcome(err error) (Outcome, bool) {
	switch {
	case errors.Is(err, ErrUnauthorized):
		return OutcomeRevoked, true
	case errors.Is(err, ErrExpired):
		return OutcomeExpired, true
	case errors.Is(err, ErrMalformed):
		return OutcomeMalformed, true
	case errors.Is(err, ErrConflict):
		return OutcomeRejected, true
	default:
		return "", false
	}
}

// StampFor is the trust head recipient's envelopes carry within set: its own
// stamp, or the set's head.
func StampFor(set RecipientSet, recipient Recipient) RecipientStamp {
	if !recipient.Stamp.IsZero() {
		return recipient.Stamp
	}
	return RecipientStamp{Epoch: set.Epoch, Revision: set.Revision, Head: set.Head}
}

func validateRecipientSet(set RecipientSet, account identity.AccountID) error {
	if account.IsZero() || set.Account != account || set.Epoch == 0 || uint64(set.Epoch) > math.MaxInt64 || set.Revision == 0 || set.Revision > math.MaxInt64 || set.Head == [sha256.Size]byte{} || len(set.Recipients) > maxRecipientsPerPublication {
		return fmt.Errorf("%w: notification recipient set", ErrConflict)
	}
	previous := ""
	for _, recipient := range set.Recipients {
		if recipient.DeviceID.IsZero() || recipient.RoutingHandle == [routingHandleBytes]byte{} || !validP256Point(recipient.AgreementPublicKey) || recipient.DeviceID.String() <= previous {
			return fmt.Errorf("%w: notification recipient", ErrConflict)
		}
		previous = recipient.DeviceID.String()
	}
	return nil
}

func recipientSetDigest(set RecipientSet) [sha256.Size]byte {
	value := make([]byte, 0, 64+len(set.Recipients)*(16+routingHandleBytes+p256PublicKeyBytes))
	value = append(value, []byte("Plainpost.ProducerNotification.v2.recipient-set\x00")...)
	value = append(value, []byte(set.Account.String())...)
	var number [8]byte
	binary.BigEndian.PutUint64(number[:], set.Epoch.Uint64())
	value = append(value, number[:]...)
	binary.BigEndian.PutUint64(number[:], set.Revision)
	value = append(value, number[:]...)
	value = append(value, set.Head[:]...)
	for _, recipient := range set.Recipients {
		value = append(value, []byte(recipient.DeviceID.String())...)
		value = append(value, recipient.RoutingHandle[:]...)
		value = append(value, recipient.AgreementPublicKey...)
		// The recipient's own head stamp (the Central link) is left out on
		// purpose: the outbox re-derives this digest from the stored
		// recipient rows, which keep no stamp, and every stored envelope's
		// stamp is already in its signed header, stored and checked byte
		// for byte, and re-checked against the recipient's current stamp
		// before each send (setContains).
	}
	return sha256.Sum256(value)
}

// CanonicalRecipientSetDigest validates and hashes a canonical frozen trust
// snapshot. It is the sole persistence-facing digest operation, so adapters
// cannot accidentally hash malformed recipient coordinates.
func CanonicalRecipientSetDigest(set RecipientSet) ([sha256.Size]byte, error) {
	if err := validateRecipientSet(set, set.Account); err != nil {
		return [sha256.Size]byte{}, err
	}
	return recipientSetDigest(set), nil
}

func committedMessageDigest(account identity.AccountID, change mail.ProjectionChange) [sha256.Size]byte {
	value := []byte("Plainpost.ProducerNotification.v2.message\x00" + account.String() + "\x00")
	value = append(value, change.LogicalMailbox.Bytes()...)
	value = append(value, []byte("\x00"+string(change.MessageID))...)
	return sha256.Sum256(value)
}

func validateMailboxPolicy(policy MailboxPolicy) error {
	if policy.Version == 0 {
		return fmt.Errorf("%w: notification policy version", ErrConflict)
	}
	switch policy.Mode {
	case PolicyRich, PolicySenderSubject, PolicyGeneric, PolicyOff:
		return nil
	default:
		return fmt.Errorf("%w: notification policy mode", ErrConflict)
	}
}

func applyMailboxPolicy(content Content, mode PolicyMode) Content {
	switch mode {
	case PolicySenderSubject:
		content.Preview = ""
	case PolicyGeneric:
		// Keep the protocol's required sender/subject fields valid while
		// replacing all provider-derived presentation data with fixed text.
		// The iOS generic renderer ignores these fields and shows its own
		// constant fallback; their only purpose here is envelope validity.
		content.Sender = "Plainpost"
		content.Subject = "New mail is available."
		content.Preview = ""
		content.Hints = ContentHints{}
	}
	return content
}

// fitContentHints makes room for the hints in the bounded plaintext, cutting
// whole characters from the preview and then the subject. A hint is worth more
// than the text it displaces, since without it the phone can't sort the alert;
// should no text make room, the hints go instead, the text stays whole, and the
// phone just alerts.
func fitContentHints(content Content) Content {
	if content.Hints == (ContentHints{}) {
		return content
	}
	fitted := content
	fitted.Preview = cutTrailingBytes(fitted.Preview, protocolnotification.ContentPlaintextOverflow(fitted), 0)
	fitted.Subject = cutTrailingBytes(fitted.Subject, protocolnotification.ContentPlaintextOverflow(fitted), 1)
	if protocolnotification.ContentPlaintextOverflow(fitted) > 0 {
		content.Hints = ContentHints{}
		return content
	}
	return fitted
}

// cutTrailingBytes removes at least excess bytes from the end of value on
// character boundaries, keeping at least the first keep characters.
func cutTrailingBytes(value string, excess, keep int) string {
	if excess <= 0 {
		return value
	}
	limit := len(value) - excess
	kept, characters := 0, 0
	graphemes := uniseg.NewGraphemes(value)
	for graphemes.Next() {
		size := len(graphemes.Str())
		if kept+size > limit && characters >= keep {
			break
		}
		kept += size
		characters++
	}
	return value[:kept]
}

func replayDigest(key PublicationKey, message [sha256.Size]byte, recipient identity.DeviceID, policy uint16) [sha256.Size]byte {
	// Publication revision intentionally does not enter replay identity: the
	// same committed message for the same recipient/policy is one notification
	// even when a later projection watermark replays that upsert.
	value := append([]byte("Plainpost.ProducerNotification.v2.replay\x00"+key.Account.String()+"\x00"+recipient.String()+"\x00"+fmt.Sprintf("%d", policy)+"\x00"), message[:]...)
	return sha256.Sum256(value)
}

func collapseDigest(recipient Recipient, message [sha256.Size]byte, thread string) [sha256.Size]byte {
	// APNs collapse IDs are provider coalescing coordinates, not UI grouping
	// identifiers. Include the message identity so two unread messages in one
	// conversation are both delivered; the extension derives conversation
	// grouping independently from mailboxToken/threadToken.
	value := append(append([]byte("Plainpost.ProducerNotification.v2.collapse\x00"), recipient.RoutingHandle[:]...), []byte(thread)...)
	value = append(value, message[:]...)
	return sha256.Sum256(value)
}

func validStoredEnvelope(item StoredEnvelope) bool {
	canonical, err := ParseOpaqueHeader(item.Envelope)
	return err == nil && canonical == item.Header && item.Digest == sha256.Sum256(item.Envelope) && len(item.Envelope) > 0 && item.Header.RecipientDeviceID == item.Recipient.DeviceID && item.Header.RecipientRoutingHandle == item.Recipient.RoutingHandle && validP256Point(item.Recipient.AgreementPublicKey)
}

// setContainsRoute reports whether item's recipient still has the same route
// and key in set.
func setContainsRoute(set RecipientSet, item StoredEnvelope) bool {
	for _, recipient := range set.Recipients {
		if recipient.DeviceID == item.Recipient.DeviceID && recipient.RoutingHandle == item.Recipient.RoutingHandle && bytes.Equal(recipient.AgreementPublicKey, item.Recipient.AgreementPublicKey) {
			return true
		}
	}
	return false
}

func validOutcome(outcome Outcome) bool {
	switch outcome {
	case OutcomeAccepted, OutcomeIdempotent, OutcomeRetryable, OutcomeExpired, OutcomeRevoked, OutcomeMalformed, OutcomeRejected:
		return true
	default:
		return false
	}
}

func cloneRecipient(value Recipient) Recipient {
	return Recipient{DeviceID: value.DeviceID, RoutingHandle: value.RoutingHandle, AgreementPublicKey: append([]byte(nil), value.AgreementPublicKey...), Stamp: value.Stamp}
}

func retryableNotificationError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrConflict) {
		return err
	}
	return ErrRetryable
}

func (producer *Producer) readRandom(value []byte) error {
	producer.randomMu.Lock()
	defer producer.randomMu.Unlock()
	_, err := io.ReadFull(producer.random, value)
	return err
}

func (producer *Producer) seal(ctx context.Context, input EnvelopeInput) ([]byte, error) {
	producer.randomMu.Lock()
	defer producer.randomMu.Unlock()
	return SealEnvelope(ctx, producer.random, input, producer.signer)
}
