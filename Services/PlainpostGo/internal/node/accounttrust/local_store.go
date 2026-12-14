package accounttrust

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

// ErrOfferUsed means a join offer is unknown or was already consumed.
var ErrOfferUsed = errors.New("join offer is unknown or already used")

// JoinOffer is a stored join code: the creator-signed offer and the MAC key
// derived from the code's secret.
type JoinOffer struct {
	Offer    trust.NodeJoinOffer
	Wire     []byte
	MACKey   [32]byte
	Operator bool
	// Used is the digest of the commit that consumed the offer.
	Used *[32]byte
}

// PendingJoin is an offer's one verified join request.
type PendingJoin struct {
	OfferID     account.ID
	Request     trust.NodeJoinRequest
	RequestWire []byte
	MAC         [32]byte
	Pending     trust.NodeJoinPending
	PendingWire []byte
}

// JoinEffects are written with a locally ordered head: the offer an
// admission consumes and the admitted device's label.
type JoinEffects struct {
	ConsumeOffer *account.ID
	Label        string
	LabelDevice  identity.DeviceID
	// RecoveryNotice, when set, is published in the head's own transaction.
	RecoveryNotice *RecoveryNotice
}

// LocalStore is the Store of a Node that orders its account's trust: it also
// holds join offers, pending devices and device labels, and writes a head
// together with its join effects.
type LocalStore interface {
	Store
	PutOffer(ctx context.Context, offer JoinOffer, now time.Time) error
	Offer(ctx context.Context, id account.ID) (JoinOffer, bool, error)
	PutPending(ctx context.Context, pending PendingJoin) error
	Pending(ctx context.Context, offerID account.ID) (PendingJoin, bool, error)
	Labels(ctx context.Context) (map[identity.DeviceID]string, error)
	WriteWithJoin(ctx context.Context, expected uint64, next Head, commits []Commit, effects JoinEffects) (Head, error)
	// RecoveryRoutesHeld says the Node was restored since a member device last confirmed its head.
	// ConfirmRecoveryRoutes records that one has.
	RecoveryRoutesHeld(ctx context.Context) (bool, error)
	ConfirmRecoveryRoutes(ctx context.Context) error
	// PruneOffers wipes expired offers' MAC keys and drops offers a day
	// after they expired.
	PruneOffers(ctx context.Context, now time.Time) error
	// DiscardUnactivated clears everything an interrupted genesis stored.
	// Only a Node with no active account may call it.
	DiscardUnactivated(ctx context.Context) error
}

// MemoryLocalStore is the in-process LocalStore for tests.
type MemoryLocalStore struct {
	*MemoryStore
	// restoreGeneration counts restores; confirmed is the one a device last confirmed.
	restoreGeneration, confirmed uint64
	// RecoveryNotices are the notices written with a head.
	RecoveryNotices []RecoveryNotice
	mu              sync.Mutex
	offers          map[account.ID]JoinOffer
	pending         map[account.ID]PendingJoin
	labels          map[identity.DeviceID]string
}

func NewMemoryLocalStore() *MemoryLocalStore {
	return &MemoryLocalStore{MemoryStore: NewMemoryStore(), offers: map[account.ID]JoinOffer{}, pending: map[account.ID]PendingJoin{}, labels: map[identity.DeviceID]string{}}
}

func (store *MemoryLocalStore) PutOffer(ctx context.Context, offer JoinOffer, _ time.Time) error {
	if ctx == nil || ctx.Err() != nil {
		return ErrUnavailable
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if existing, ok := store.offers[offer.Offer.OfferID]; ok {
		if string(existing.Wire) != string(offer.Wire) || existing.MACKey != offer.MACKey || existing.Operator != offer.Operator {
			return ErrConflict
		}
		return nil
	}
	offer.Wire = append([]byte(nil), offer.Wire...)
	offer.Used = nil
	store.offers[offer.Offer.OfferID] = offer
	return nil
}

func (store *MemoryLocalStore) Offer(ctx context.Context, id account.ID) (JoinOffer, bool, error) {
	if ctx == nil || ctx.Err() != nil {
		return JoinOffer{}, false, ErrUnavailable
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	offer, ok := store.offers[id]
	return offer, ok, nil
}

func (store *MemoryLocalStore) PutPending(ctx context.Context, pending PendingJoin) error {
	if ctx == nil || ctx.Err() != nil {
		return ErrUnavailable
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if existing, ok := store.pending[pending.OfferID]; ok {
		if string(existing.RequestWire) != string(pending.RequestWire) || existing.MAC != pending.MAC {
			return ErrConflict
		}
		return nil
	}
	store.pending[pending.OfferID] = pending
	return nil
}

func (store *MemoryLocalStore) Pending(ctx context.Context, offerID account.ID) (PendingJoin, bool, error) {
	if ctx == nil || ctx.Err() != nil {
		return PendingJoin{}, false, ErrUnavailable
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	pending, ok := store.pending[offerID]
	return pending, ok, nil
}

func (store *MemoryLocalStore) Labels(ctx context.Context) (map[identity.DeviceID]string, error) {
	if ctx == nil || ctx.Err() != nil {
		return nil, ErrUnavailable
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	result := make(map[identity.DeviceID]string, len(store.labels))
	for id, label := range store.labels {
		result[id] = label
	}
	return result, nil
}

// MarkRestored is what a restore's activation does.
func (store *MemoryLocalStore) MarkRestored() {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.restoreGeneration++
}

func (store *MemoryLocalStore) RecoveryRoutesHeld(context.Context) (bool, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.restoreGeneration > store.confirmed, nil
}

func (store *MemoryLocalStore) ConfirmRecoveryRoutes(context.Context) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.confirmed = store.restoreGeneration
	return nil
}

func (store *MemoryLocalStore) WriteWithJoin(ctx context.Context, expected uint64, next Head, commits []Commit, effects JoinEffects) (Head, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if effects.ConsumeOffer != nil {
		offer, ok := store.offers[*effects.ConsumeOffer]
		if !ok || offer.Used != nil {
			return Head{}, ErrOfferUsed
		}
	}
	written, err := store.MemoryStore.Write(ctx, expected, next, commits)
	if err != nil {
		return Head{}, err
	}
	if effects.RecoveryNotice != nil {
		store.RecoveryNotices = append(store.RecoveryNotices, *effects.RecoveryNotice)
	}
	if effects.ConsumeOffer != nil {
		offer := store.offers[*effects.ConsumeOffer]
		digest := written.Checkpoint.CommitDigest
		offer.Used, offer.MACKey = &digest, [32]byte{}
		store.offers[*effects.ConsumeOffer] = offer
	}
	if effects.Label != "" {
		store.labels[effects.LabelDevice] = effects.Label
	}
	return written, nil
}

func (store *MemoryLocalStore) PruneOffers(ctx context.Context, now time.Time) error {
	if ctx == nil || ctx.Err() != nil {
		return ErrUnavailable
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	for id, offer := range store.offers {
		if !now.Before(offer.Offer.ExpiresAt) {
			offer.MACKey = [32]byte{}
			store.offers[id] = offer
		}
		if offer.Offer.ExpiresAt.Before(now.Add(-24 * time.Hour)) {
			delete(store.offers, id)
			delete(store.pending, id)
		}
	}
	return nil
}

func (store *MemoryLocalStore) DiscardUnactivated(ctx context.Context) error {
	if ctx == nil || ctx.Err() != nil {
		return ErrUnavailable
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	store.MemoryStore.mu.Lock()
	store.MemoryStore.head, store.MemoryStore.commits = nil, make(map[[2]uint64]Commit)
	store.MemoryStore.mu.Unlock()
	store.offers, store.pending, store.labels = map[account.ID]JoinOffer{}, map[account.ID]PendingJoin{}, map[identity.DeviceID]string{}
	return nil
}

func (store *PostgresStore) PruneOffers(ctx context.Context, now time.Time) error {
	if store == nil || ctx == nil {
		return ErrUnavailable
	}
	if err := store.secrets.PruneJoinOffers(ctx, now); err != nil {
		return ErrUnavailable
	}
	return nil
}

func (store *PostgresStore) DiscardUnactivated(ctx context.Context) error {
	if store == nil || ctx == nil {
		return ErrUnavailable
	}
	if err := store.secrets.DiscardUnactivatedTrust(ctx); err != nil {
		return ErrUnavailable
	}
	return nil
}

// PutOffer stores a join offer in node_join_offers.
func (store *PostgresStore) PutOffer(ctx context.Context, offer JoinOffer, now time.Time) error {
	if store == nil || ctx == nil {
		return ErrUnavailable
	}
	err := store.secrets.PutJoinOffer(ctx, secrets.JoinOfferRow{OfferID: offer.Offer.OfferID, Account: store.account, Creator: offer.Offer.CreatorDeviceID, Operator: offer.Operator, OfferWire: offer.Wire, MACKey: offer.MACKey, ExpiresAt: offer.Offer.ExpiresAt}, now)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, secrets.ErrConflict):
		return ErrConflict
	case errors.Is(err, secrets.ErrInvalid):
		return ErrRejected
	default:
		return ErrUnavailable
	}
}

func (store *PostgresStore) Offer(ctx context.Context, id account.ID) (JoinOffer, bool, error) {
	if store == nil || ctx == nil {
		return JoinOffer{}, false, ErrUnavailable
	}
	row, found, err := store.secrets.LoadJoinOffer(ctx, id)
	if err != nil {
		return JoinOffer{}, false, ErrUnavailable
	}
	if !found || row.Account != store.account {
		return JoinOffer{}, false, nil
	}
	offer, err := trust.DecodeNodeJoinOffer(row.OfferWire)
	if err != nil || offer.OfferID != id {
		return JoinOffer{}, false, ErrRejected
	}
	return JoinOffer{Offer: offer, Wire: row.OfferWire, MACKey: row.MACKey, Operator: row.Operator, Used: row.UsedCommitDigest}, true, nil
}

func (store *PostgresStore) PutPending(ctx context.Context, pending PendingJoin) error {
	if store == nil || ctx == nil {
		return ErrUnavailable
	}
	err := store.secrets.PutPendingDevice(ctx, secrets.PendingDeviceRow{OfferID: pending.OfferID, Account: store.account, Device: pending.Request.DeviceID, RequestWire: pending.RequestWire, RequestMAC: pending.MAC, PendingWire: pending.PendingWire, ExpiresAt: pending.Pending.ExpiresAt})
	switch {
	case err == nil:
		return nil
	case errors.Is(err, secrets.ErrConflict):
		return ErrConflict
	case errors.Is(err, secrets.ErrInvalid):
		return ErrRejected
	default:
		return ErrUnavailable
	}
}

func (store *PostgresStore) Pending(ctx context.Context, offerID account.ID) (PendingJoin, bool, error) {
	if store == nil || ctx == nil {
		return PendingJoin{}, false, ErrUnavailable
	}
	row, found, err := store.secrets.LoadPendingDevice(ctx, offerID)
	if err != nil {
		return PendingJoin{}, false, ErrUnavailable
	}
	if !found || row.Account != store.account {
		return PendingJoin{}, false, nil
	}
	request, err := trust.DecodeNodeJoinRequest(row.RequestWire)
	if err != nil {
		return PendingJoin{}, false, ErrRejected
	}
	pending, err := trust.DecodeNodeJoinPending(row.PendingWire)
	if err != nil || pending.OfferID != offerID || pending.DeviceID != request.DeviceID || pending.RequestDigest != trust.NodeJoinRequestDigest(request) {
		return PendingJoin{}, false, ErrRejected
	}
	return PendingJoin{OfferID: offerID, Request: request, RequestWire: row.RequestWire, MAC: row.RequestMAC, Pending: pending, PendingWire: row.PendingWire}, true, nil
}

func (store *PostgresStore) Labels(ctx context.Context) (map[identity.DeviceID]string, error) {
	if store == nil || ctx == nil {
		return nil, ErrUnavailable
	}
	labels, err := store.secrets.DeviceLabels(ctx, store.account)
	if err != nil {
		return nil, ErrUnavailable
	}
	return labels, nil
}

func (store *PostgresStore) RecoveryRoutesHeld(ctx context.Context) (bool, error) {
	if store == nil || ctx == nil {
		return false, ErrUnavailable
	}
	held, err := store.secrets.RecoveryRoutesHeld(ctx, store.account)
	if err != nil {
		return false, ErrUnavailable
	}
	return held, nil
}

func (store *PostgresStore) ConfirmRecoveryRoutes(ctx context.Context) error {
	if store == nil || ctx == nil {
		return ErrUnavailable
	}
	if err := store.secrets.ConfirmRecoveryRoutes(ctx, store.account); err != nil {
		return ErrUnavailable
	}
	return nil
}

func (store *PostgresStore) WriteWithJoin(ctx context.Context, expected uint64, next Head, commits []Commit, effects JoinEffects) (Head, error) {
	if store == nil || ctx == nil {
		return Head{}, ErrUnavailable
	}
	join := secrets.JoinEffects{CommitDigest: next.Checkpoint.CommitDigest, LabelDevice: effects.LabelDevice, Label: effects.Label, Members: headMembers(next)}
	if notice := effects.RecoveryNotice; notice != nil && store.recoveryNotifier != nil {
		join.InTransaction = func(ctx context.Context, tx pgx.Tx) error { return store.recoveryNotifier(ctx, tx, *notice) }
	}
	if effects.ConsumeOffer != nil {
		id := [16]byte(*effects.ConsumeOffer)
		join.ConsumeOffer = &id
	}
	recovery := join.InTransaction
	return store.write(ctx, expected, next, commits, func(plain []byte, rows []secrets.TrustCommitRow, persons func(context.Context, pgx.Tx) error) (secrets.TrustHeadRecord, error) {
		effects := join
		if persons != nil {
			effects.InTransaction = func(ctx context.Context, tx pgx.Tx) error {
				if recovery != nil {
					if err := recovery(ctx, tx); err != nil {
						return err
					}
				}
				return persons(ctx, tx)
			}
		}
		return store.secrets.CompareAndSwapTrustHeadWithJoin(ctx, store.account, store.node, expected, plain, rows, effects)
	})
}

var (
	_ LocalStore = (*MemoryLocalStore)(nil)
	_ LocalStore = (*PostgresStore)(nil)
)
