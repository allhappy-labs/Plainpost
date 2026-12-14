package accounttrust

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
	"github.com/google/uuid"
)

var (
	// ErrStaleParent: the change was built on another head.
	ErrStaleParent = errors.New("trust change parent is not the head")
	// ErrNotSigner: the caller is not the change's signer or the offer's
	// creator.
	ErrNotSigner = errors.New("caller did not sign the trust change")
	// ErrRefused: the change, offer or join request is well formed but the
	// Node refuses it (a validation failure, a used or expired offer, a bad
	// MAC). ErrNodeTarget and ErrRecoveryRefused are its specific forms.
	ErrRefused = errors.New("trust change refused")
	// ErrNodeTarget: a change targets the Node itself.
	ErrNodeTarget = fmt.Errorf("%w: %w", ErrRefused, trust.ErrNodeTarget)
	// ErrRecoveryRefused: a recovery use was sent to a route other than
	// /v1/recovery/use, or that route got anything else.
	ErrRecoveryRefused = fmt.Errorf("%w: %w", ErrRefused, trust.ErrRecoveryRefused)
	// ErrUpdateRequired: the change is signed under a key suite this Node does
	// not know, so a newer client made it. The Node needs updating; it is no
	// tampering (trust-transcript.md, Suites).
	ErrUpdateRequired = fmt.Errorf("%w: %w", ErrRefused, trust.ErrSuiteUnknown)
	// ErrOperatorAdmissionOff: the setup tool's admit and remove commands are
	// turned off on this Node.
	ErrOperatorAdmissionOff = errors.New("operator admission is turned off")
	// ErrChainRefusesOperator: this chain's policy says no operator admission,
	// so those commands are refused whatever the Node's setting.
	ErrChainRefusesOperator = fmt.Errorf("%w: the chain refuses it", ErrOperatorAdmissionOff)
	// ErrNotFound: no such offer or join request.
	ErrNotFound = errors.New("not found")
	// ErrInvalid: the request is malformed.
	ErrInvalid = errors.New("trust request is invalid")
)

const (
	// MaxChainPageEntries is the chain page size.
	MaxChainPageEntries = 32
	// MaxChainPageBytes bounds the entries of one chain page (beyond its first
	// entry), so the signed page, base64url in its document, stays within a
	// client's large-response bound (8 MiB).
	MaxChainPageBytes = 4 << 20
	// maxRemovalPageBytes bounds the entries of the page a removed device gets
	// on any route, whose response bound is 1 MiB: one 512-member entry fits.
	maxRemovalPageBytes = 640 << 10
	// ChainPageKind is the signed chain page.
	ChainPageKind = "node.trust-chain-page.v2"
	// maxJoinClockSkew bounds a join request's issuedAt, as signed requests.
	maxJoinClockSkew = 5 * time.Minute
	// MaxOfferWait bounds an approver's long-poll of its offer.
	MaxOfferWait = 25 * time.Second
)

type LocalAuthorityConfig struct {
	Store   LocalStore
	Account identity.AccountID
	Keys    NodeKeys
	// Endpoints are the Node's canonical client origins, first preferred.
	Endpoints []string
	// RecoveryAudience is this Node's host:port, which a recovery chain proof
	// binds. Empty: the recovery routes accept no proof.
	RecoveryAudience string
	// OperatorAdmission enables the setup tool's admit-device and
	// remove-device on a chain that allows them. Off by default.
	OperatorAdmission bool
	Clock             func() time.Time
	// OnRemoved is called after a removal is stored, so the device's held
	// requests can close. OnChanged is called after every head change.
	OnRemoved func(identity.DeviceID)
	OnChanged func()
}

// LocalAuthority orders the account's trust changes on the Node, which is
// the account: device-signed trust v2 states, join offers and requests, the
// setup tool's operator changes. It also serves the chain and the Node's
// descriptor.
type LocalAuthority struct {
	store             LocalStore
	account           identity.AccountID
	keys              NodeKeys
	nodeSigning       []byte
	nodeAgreement     []byte
	endpoints         []string
	recoveryAudience  string
	operatorAdmission bool
	clock             func() time.Time
	onRemoved         func(identity.DeviceID)
	onChanged         func()

	// order serializes locally ordered changes, so concurrent submissions
	// don't race on the head's CAS.
	order   sync.Mutex
	mu      sync.Mutex
	waiters map[account.ID]*offerWaiter
	// failures counts refused join requests per offer.
	failures map[account.ID]offerFailures
	// seen is the head the change callbacks last reported.
	seen trust.TrustCheckpoint
	// nudge is Nudge's signal; a running Watch listens on it.
	nudge duework.Signal
	// unprovenReads counts chain reads for recovery requests no key has proved.
	unprovenReads      int
	unprovenReadsSince time.Time
}

func NewLocalAuthority(config LocalAuthorityConfig) (*LocalAuthority, error) {
	if config.Store == nil || config.Account.IsZero() || config.Keys.NodeID.IsZero() {
		return nil, ErrRejected
	}
	if _, err := signLowS(config.Keys.SigningScalar, []byte("probe"), rand.Reader); err != nil {
		return nil, ErrRejected
	}
	for _, endpoint := range config.Endpoints {
		if parsed, err := url.Parse(endpoint); err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.Path != "" || parsed.RawQuery != "" {
			return nil, ErrRejected
		}
	}
	clock := config.Clock
	if clock == nil {
		clock = time.Now
	}
	return &LocalAuthority{store: config.Store, account: config.Account, keys: config.Keys, nodeSigning: config.Keys.SigningPublic(), nodeAgreement: config.Keys.AgreementPublic(), endpoints: append([]string(nil), config.Endpoints...), recoveryAudience: config.RecoveryAudience, operatorAdmission: config.OperatorAdmission, clock: clock, onRemoved: config.OnRemoved, onChanged: config.OnChanged, waiters: map[account.ID]*offerWaiter{}, failures: map[account.ID]offerFailures{}}, nil
}

func (authority *LocalAuthority) now() time.Time { return authority.clock().UTC() }

// StaleParentError carries the head a stale change must be rebuilt on.
type StaleParentError struct{ Head trust.TrustCheckpoint }

func (err StaleParentError) Error() string { return ErrStaleParent.Error() }
func (err StaleParentError) Unwrap() error { return ErrStaleParent }

func (authority *LocalAuthority) loadServing(ctx context.Context) (Head, account.TrustStateV2, error) {
	head, err := authority.store.Load(ctx)
	if err != nil {
		return Head{}, account.TrustStateV2{}, err
	}
	state, err := ParseHeadState(head.CommitWire)
	if err != nil {
		return Head{}, account.TrustStateV2{}, ErrUnavailable
	}
	return head, state, nil
}

// Submit orders one device-signed change on the head (POST
// /v1/trust/commits): an admission (a join, or a recovery key), a removal, a
// suspension or a role change. parent must be the head; a change already in
// the chain is answered with the head. The caller must be the change's signer.
func (authority *LocalAuthority) Submit(ctx context.Context, principal sessionauth.Principal, parent trust.TrustCheckpoint, entryWire []byte) (Head, error) {
	entry, err := trust.DecodeHistoryEntryV2(entryWire)
	if err != nil {
		return Head{}, ErrInvalid
	}
	authority.order.Lock()
	defer authority.order.Unlock()
	head, previous, err := authority.loadServing(ctx)
	if err != nil {
		return Head{}, err
	}
	checkpoint := entry.Checkpoint()
	stored, err := authority.store.Commits(ctx)
	if err != nil {
		return Head{}, ErrUnavailable
	}
	for _, commit := range stored {
		if commit.Checkpoint == checkpoint {
			return head, nil
		}
	}
	if parent != head.Checkpoint {
		return head, StaleParentError{Head: head.Checkpoint}
	}
	if entry.State.SignerDeviceID != principal.ClientID {
		return head, ErrNotSigner
	}
	validation := trust.NodeValidationV2{Head: previous}
	effects := JoinEffects{}
	if entry.State.Transition.Kind == account.TransitionV2Admission && entry.EvidenceKind() == trust.EvidenceNodeJoinV2 {
		evidence, err := trust.DecodeNodeJoinEvidenceV2(entry.Evidence)
		if err != nil {
			return head, ErrInvalid
		}
		join, pending, err := authority.joinContext(ctx, evidence.Offer.OfferID, false)
		if err != nil {
			return head, err
		}
		validation.Join = &join
		offerID := join.Offer.OfferID
		effects = JoinEffects{ConsumeOffer: &offerID, Label: pending.Request.Label, LabelDevice: pending.Request.DeviceID}
	}
	return authority.apply(ctx, head, validation, entry, effects)
}

// joinContext loads the Node's own offer and pending device for an admission.
func (authority *LocalAuthority) joinContext(ctx context.Context, offerID account.ID, operator bool) (trust.NodeJoinContextV2, PendingJoin, error) {
	offer, found, err := authority.store.Offer(ctx, offerID)
	if err != nil {
		return trust.NodeJoinContextV2{}, PendingJoin{}, ErrUnavailable
	}
	if !found || offer.Used != nil || offer.Operator != operator {
		return trust.NodeJoinContextV2{}, PendingJoin{}, ErrRefused
	}
	pending, found, err := authority.store.Pending(ctx, offerID)
	if err != nil {
		return trust.NodeJoinContextV2{}, PendingJoin{}, ErrUnavailable
	}
	if !found {
		return trust.NodeJoinContextV2{}, PendingJoin{}, ErrRefused
	}
	return trust.NodeJoinContextV2{Offer: offer.Offer, Pending: pending.Pending, Now: authority.now()}, pending, nil
}

// apply validates entry as the head's successor and stores it with effects.
func (authority *LocalAuthority) apply(ctx context.Context, head Head, validation trust.NodeValidationV2, entry trust.HistoryEntryV2, effects JoinEffects) (Head, error) {
	verified, err := trust.ValidateNodeSuccessorV2(validation, entry)
	if err != nil {
		switch {
		case errors.Is(err, trust.ErrNodeTarget):
			return head, ErrNodeTarget
		case errors.Is(err, trust.ErrRecoveryRefused):
			return head, ErrRecoveryRefused
		case errors.Is(err, trust.ErrSuiteUnknown):
			return head, ErrUpdateRequired
		default:
			return head, ErrRefused
		}
	}
	commitWire, err := trust.EncodeTrustStateV2(verified.State)
	if err != nil {
		return head, ErrRefused
	}
	entryWire, err := trust.EncodeHistoryEntryV2(trust.HistoryEntryV2{State: verified.State, Evidence: entry.Evidence})
	if err != nil {
		return head, ErrRefused
	}
	checkpoint := trust.CheckpointOfV2(verified.State)
	previous := *verified.State.PreviousCommitDigest
	next := cloneHead(head)
	next.Revision, next.Checkpoint, next.CommitWire = head.Revision+1, checkpoint, commitWire
	written, err := authority.store.WriteWithJoin(ctx, head.Revision, next, []Commit{{Checkpoint: checkpoint, Previous: &previous, CommitWire: commitWire, EntryWire: entryWire}}, effects)
	switch {
	case err == nil:
	case errors.Is(err, ErrConflict):
		current, loadErr := authority.store.Load(ctx)
		if loadErr != nil {
			return head, ErrUnavailable
		}
		return current, StaleParentError{Head: current.Checkpoint}
	case errors.Is(err, ErrOfferUsed):
		return head, ErrRefused
	default:
		return head, ErrUnavailable
	}
	// Admins are shown every change no admin signed (Q1 c); the activity entry
	// that carries the notice is TF-13's. Until then the count is logged, with
	// no identifiers.
	slog.Info("sync node trust change applied", "kind", verified.State.Transition.Kind, "act", string(verified.Act), "admin_notices", len(verified.Notices), "epoch", checkpoint.Epoch.Uint64(), "revision", checkpoint.Revision)
	authority.mu.Lock()
	authority.seen = written.Checkpoint
	authority.mu.Unlock()
	authority.report([]account.TrustStateV2{verified.State})
	return written, nil
}

// operatorAdmissionAllowed is the setup tool's gate: this Node's setting and
// the chain's own policy, which every state signs.
func (authority *LocalAuthority) operatorAdmissionAllowed(ctx context.Context) error {
	if !authority.operatorAdmission {
		return ErrOperatorAdmissionOff
	}
	_, state, err := authority.loadServing(ctx)
	if err != nil {
		return err
	}
	if state.Policy.NoOperatorAdmission {
		return ErrChainRefusesOperator
	}
	return nil
}

// report runs the change callbacks for states that were just ordered.
func (authority *LocalAuthority) report(states []account.TrustStateV2) {
	for _, state := range states {
		for _, target := range removedTargets(state) {
			authority.wakeCreator(target)
			if authority.onRemoved != nil {
				authority.onRemoved(target)
			}
		}
	}
	if len(states) > 0 && authority.onChanged != nil {
		authority.onChanged()
	}
}

// Watch reports head changes this authority didn't make, such as the setup
// tool's admit-device and remove-device from another process, every interval
// and on each Nudge until ctx ends: held requests of removed devices close and
// held delta requests learn the head moved. It also prunes expired join offers.
func (authority *LocalAuthority) Watch(ctx context.Context, interval time.Duration) {
	<-authority.StartWatch(ctx, interval, nil)
}

// trustDueGap is the least time between two looks a due signal starts while
// the dispatcher keeps finding a join offer to prune (a prune that fails).
const trustDueGap = 5 * time.Second

// StartWatch is Watch on a duework.Task: between looks no goroutine waits (a
// tick is a timer, a nudge a listener). With due (multi mode: the
// dispatcher's duework.Trust, a join offer due to be pruned) the watch looks
// on each due wake, no sooner than trustDueGap after the last look, and on
// each Nudge, and otherwise only every interval (jittered): no other process
// writes a held tenant's head, and the prune's timing is the dispatcher's
// question. The channel is closed once ctx ended and no look runs.
func (authority *LocalAuthority) StartWatch(ctx context.Context, interval time.Duration, due *duework.Signal) <-chan struct{} {
	if authority == nil || ctx == nil {
		done := make(chan struct{})
		close(done)
		return done
	}
	if interval <= 0 {
		interval = 5 * time.Second
	}
	var lastStart atomic.Int64
	task := duework.NewTask(ctx, func(ctx context.Context) time.Time {
		started := time.Now()
		lastStart.Store(started.UnixNano())
		authority.observe(ctx)
		if due != nil {
			return time.Now().Add(duework.Jitter(interval))
		}
		return started.Add(interval)
	})
	release := authority.nudge.Listen(task.Wake)
	context.AfterFunc(ctx, release)
	if due != nil {
		context.AfterFunc(ctx, due.Listen(func() {
			task.DueBy(time.Unix(0, lastStart.Load()).Add(trustDueGap))
		}))
	}
	task.Start()
	return task.Done()
}

// Nudge asks Watch to look at the head now, as when this process wrote it
// past the authority (PostgresStore.SetWriteNotifier). It never blocks; nudges
// before the look coalesce into it.
func (authority *LocalAuthority) Nudge() {
	if authority == nil {
		return
	}
	authority.nudge.Notify()
}

func (authority *LocalAuthority) observe(ctx context.Context) {
	_ = authority.store.PruneOffers(ctx, authority.now())
	head, err := authority.store.Load(ctx)
	if err != nil {
		return
	}
	authority.mu.Lock()
	previous := authority.seen
	if head.Checkpoint == previous || previous == (trust.TrustCheckpoint{}) {
		// The first look only records where the head is.
		authority.seen = head.Checkpoint
		authority.mu.Unlock()
		return
	}
	authority.seen = head.Checkpoint
	authority.mu.Unlock()
	stored, err := authority.store.Commits(ctx)
	if err != nil {
		return
	}
	var changed []account.TrustStateV2
	for _, commit := range stored {
		if !checkpointAtOrBefore(previous, commit.Checkpoint) || commit.Checkpoint == previous || !checkpointAtOrBefore(commit.Checkpoint, head.Checkpoint) {
			continue
		}
		if parsed, err := ParseHeadState(commit.CommitWire); err == nil {
			changed = append(changed, parsed)
		}
	}
	if len(changed) == 0 {
		// The head moved without new commits here (a stop); still report it.
		if authority.onChanged != nil {
			authority.onChanged()
		}
		return
	}
	authority.report(changed)
}

// Head is the Node's current trust head.
func (authority *LocalAuthority) Head(ctx context.Context) (trust.TrustCheckpoint, error) {
	head, err := authority.store.Load(ctx)
	if err != nil {
		return trust.TrustCheckpoint{}, err
	}
	return head.Checkpoint, nil
}

// RegisterOffer stores a join code a member device shows (POST
// /v1/trust/join-offers). The offer is signed by its creator, the caller, a
// device that authenticates (an admin, or a member for their own person: the
// admission it later signs is held to that), and binds the digest of the MAC
// key the caller sends.
func (authority *LocalAuthority) RegisterOffer(ctx context.Context, principal sessionauth.Principal, offerWire []byte, macKey [32]byte) (JoinOffer, error) {
	offer, err := trust.DecodeNodeJoinOffer(offerWire)
	if err != nil || macKey == ([32]byte{}) {
		return JoinOffer{}, ErrInvalid
	}
	if offer.CreatorDeviceID != principal.ClientID {
		return JoinOffer{}, ErrNotSigner
	}
	_, state, err := authority.loadServing(ctx)
	if err != nil {
		return JoinOffer{}, err
	}
	creator, found := trust.MemberV2(state.Members, offer.CreatorDeviceID)
	now := authority.now()
	if !found || !Authenticates(creator) || offer.AccountID != authority.account || offer.NodeID != authority.keys.NodeID || offer.MACKeyDigest != trust.NodeJoinMACKeyDigest(macKey[:]) || !now.Before(offer.ExpiresAt) || offer.CreatedAt.After(now.Add(trust.NodeJoinClockSkew)) || !account.VerifyProtocolSignature(account.OperationNodeJoinOfferVerify, account.RoleDeviceSigning, creator.PublicBundle.SigningKey, trust.NodeJoinOfferTranscript(offer), offer.Signature) {
		return JoinOffer{}, ErrRefused
	}
	stored := JoinOffer{Offer: offer, Wire: append([]byte(nil), offerWire...), MACKey: macKey}
	if err := authority.store.PutOffer(ctx, stored, now); err != nil {
		if errors.Is(err, ErrConflict) {
			return JoinOffer{}, ErrRefused
		}
		return JoinOffer{}, ErrUnavailable
	}
	return stored, nil
}

// JoinReceipt answers a join request: the Node's signed record of the
// pending device. PendingDigest is SHA-256 of the pending record's wire.
type JoinReceipt struct {
	OfferID        account.ID
	DeviceID       identity.DeviceID
	PendingDigest  [32]byte
	ExpiresAt      time.Time
	ExistingMember bool
}

// SubmitJoin accepts a joining device's request (POST /v1/join/requests,
// unauthenticated). The offer must exist, be unused and unexpired, the
// request must be signed by the device's key and MACed with the offer's key.
// Each offer takes one request; the same request again gets the same
// receipt.
func (authority *LocalAuthority) SubmitJoin(ctx context.Context, requestWire []byte, mac [32]byte) (JoinReceipt, error) {
	request, err := trust.DecodeNodeJoinRequest(requestWire)
	if err != nil {
		return JoinReceipt{}, ErrInvalid
	}
	// The request names this account and this Node; anything else is refused
	// before the offer is even looked at.
	if request.AccountID != authority.account || request.NodeID != authority.keys.NodeID {
		return JoinReceipt{}, ErrRefused
	}
	offer, found, err := authority.store.Offer(ctx, request.OfferID)
	if err != nil {
		return JoinReceipt{}, ErrUnavailable
	}
	now := authority.now()
	if !found || authority.exhausted(request.OfferID, now) {
		return JoinReceipt{}, ErrRefused
	}
	// A used offer takes nothing more, not even its own request again: the
	// device that used it is a member and polls its join status.
	if offer.Used != nil {
		return JoinReceipt{}, ErrRefused
	}
	expected := trust.NodeJoinRequestMAC(offer.MACKey, request)
	if !hmac.Equal(expected[:], mac[:]) {
		authority.fail(request.OfferID, offer.Offer.ExpiresAt)
		return JoinReceipt{}, ErrRefused
	}
	if existing, found, err := authority.store.Pending(ctx, request.OfferID); err != nil {
		return JoinReceipt{}, ErrUnavailable
	} else if found {
		if !bytes.Equal(existing.RequestWire, requestWire) {
			return JoinReceipt{}, ErrRefused
		}
		return authority.receipt(ctx, existing)
	}
	// An approver's clock may run ahead of the Node's by up to
	// trust.NodeJoinClockSkew; nothing is stored while the Node's clock is
	// further behind, so the code stays usable.
	if !now.Before(offer.Offer.ExpiresAt) || now.Before(offer.Offer.CreatedAt.Add(-trust.NodeJoinClockSkew)) || request.IssuedAt.Before(now.Add(-maxJoinClockSkew)) || request.IssuedAt.After(now.Add(maxJoinClockSkew)) {
		return JoinReceipt{}, ErrRefused
	}
	_, state, err := authority.loadServing(ctx)
	if err != nil {
		return JoinReceipt{}, err
	}
	for _, member := range state.Members {
		if member.Suite != account.SuiteP256V1 {
			// Another suite's keys are opaque here and never compared.
			if member.DeviceID == request.DeviceID {
				return JoinReceipt{}, ErrRefused
			}
			continue
		}
		sameDevice := member.DeviceID == request.DeviceID
		sameKey := bytes.Equal(member.PublicBundle.SigningKey, request.PublicBundle.SigningKey) || bytes.Equal(member.PublicBundle.AgreementKey, request.PublicBundle.AgreementKey)
		if sameDevice != sameKey || sameDevice && (member.Kind != account.RecordKindDevice || member.Platform != request.Platform || !equalKeys(member.PublicBundle, request.PublicBundle)) {
			// A member's ID with other keys, or a member's keys under another
			// ID, is never a join.
			return JoinReceipt{}, ErrRefused
		}
	}
	pending := trust.NewNodeJoinPending(request, now)
	pendingWire, err := trust.EncodeNodeJoinPending(pending)
	if err != nil {
		return JoinReceipt{}, ErrRefused
	}
	stored := PendingJoin{OfferID: request.OfferID, Request: request, RequestWire: append([]byte(nil), requestWire...), MAC: mac, Pending: pending, PendingWire: pendingWire}
	if err := authority.store.PutPending(ctx, stored); err != nil {
		if errors.Is(err, ErrConflict) {
			return JoinReceipt{}, ErrRefused
		}
		return JoinReceipt{}, ErrUnavailable
	}
	authority.wake(request.OfferID)
	return authority.receipt(ctx, stored)
}

func (authority *LocalAuthority) receipt(ctx context.Context, pending PendingJoin) (JoinReceipt, error) {
	_, state, err := authority.loadServing(ctx)
	if err != nil {
		return JoinReceipt{}, err
	}
	_, member := trust.MemberV2(state.Members, pending.Request.DeviceID)
	return JoinReceipt{OfferID: pending.OfferID, DeviceID: pending.Request.DeviceID, PendingDigest: sha256.Sum256(pending.PendingWire), ExpiresAt: pending.Pending.ExpiresAt, ExistingMember: member}, nil
}

// OfferState is an approver's view of its offer.
type OfferState struct {
	State   string
	Pending *PendingJoin
}

const (
	OfferWaiting   = "waiting"
	OfferRequested = "requested"
	OfferUsed      = "used"
	OfferExpired   = "expired"
)

// OfferStatus is the approver's long-poll of its own offer (GET
// /v1/trust/join-offers/{offerID}). It waits up to wait for a join request.
func (authority *LocalAuthority) OfferStatus(ctx context.Context, principal sessionauth.Principal, offerID account.ID, wait time.Duration) (OfferState, error) {
	if wait > MaxOfferWait {
		wait = MaxOfferWait
	}
	offer, found, err := authority.store.Offer(ctx, offerID)
	if err != nil {
		return OfferState{}, ErrUnavailable
	}
	if !found || offer.Operator || offer.Offer.CreatorDeviceID != principal.ClientID {
		return OfferState{}, ErrNotFound
	}
	// The waiter exists only for an offer the caller owns, and only while it
	// waits.
	changed, release := authority.waiter(offerID, principal.ClientID)
	defer release()
	pending, found, err := authority.store.Pending(ctx, offerID)
	if err != nil {
		return OfferState{}, ErrUnavailable
	}
	if !found && wait > 0 {
		remaining := offer.Offer.ExpiresAt.Sub(authority.now())
		if remaining < wait {
			wait = remaining
		}
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-changed:
			case <-timer.C:
			case <-ctx.Done():
			}
			timer.Stop()
			if pending, found, err = authority.store.Pending(ctx, offerID); err != nil {
				return OfferState{}, ErrUnavailable
			}
		}
	}
	state := OfferState{State: OfferWaiting}
	switch {
	case offer.Used != nil:
		state.State = OfferUsed
	case found && authority.now().Before(pending.Pending.ExpiresAt):
		state.State = OfferRequested
	case !authority.now().Before(offer.Offer.ExpiresAt) || found:
		state.State = OfferExpired
	}
	if found {
		state.Pending = &pending
	}
	return state, nil
}

// offerWaiter is the shared wake-up of the approver long-polls of one offer.
type offerWaiter struct {
	channel chan struct{}
	creator identity.DeviceID
	refs    int
}

// waiter registers one long-poll of offerID by creator; release drops it
// and forgets the offer's entry when no poll is left.
func (authority *LocalAuthority) waiter(offerID account.ID, creator identity.DeviceID) (<-chan struct{}, func()) {
	authority.mu.Lock()
	defer authority.mu.Unlock()
	entry, ok := authority.waiters[offerID]
	if !ok {
		entry = &offerWaiter{channel: make(chan struct{}), creator: creator}
		authority.waiters[offerID] = entry
	}
	entry.refs++
	return entry.channel, func() {
		authority.mu.Lock()
		defer authority.mu.Unlock()
		entry.refs--
		if entry.refs <= 0 && authority.waiters[offerID] == entry {
			delete(authority.waiters, offerID)
		}
	}
}

func (authority *LocalAuthority) wake(offerID account.ID) {
	authority.mu.Lock()
	entry, ok := authority.waiters[offerID]
	delete(authority.waiters, offerID)
	authority.mu.Unlock()
	if ok {
		close(entry.channel)
	}
}

// wakeCreator ends the offer long-polls of a device the chain removed.
func (authority *LocalAuthority) wakeCreator(device identity.DeviceID) {
	authority.mu.Lock()
	var closing []chan struct{}
	for id, entry := range authority.waiters {
		if entry.creator == device {
			closing = append(closing, entry.channel)
			delete(authority.waiters, id)
		}
	}
	authority.mu.Unlock()
	for _, channel := range closing {
		close(channel)
	}
}

// offerFailures is the failed-request budget of one offer: a code takes at
// most maxOfferFailures wrong MACs, so nobody can try codes against an
// offer, and one offer's failures never lock out other joins.
type offerFailures struct {
	count     int
	expiresAt time.Time
}

const maxOfferFailures = 8

func (authority *LocalAuthority) exhausted(offerID account.ID, now time.Time) bool {
	authority.mu.Lock()
	defer authority.mu.Unlock()
	for id, entry := range authority.failures {
		if !now.Before(entry.expiresAt) {
			delete(authority.failures, id)
		}
	}
	return authority.failures[offerID].count >= maxOfferFailures
}

func (authority *LocalAuthority) fail(offerID account.ID, expiresAt time.Time) {
	authority.mu.Lock()
	defer authority.mu.Unlock()
	entry := authority.failures[offerID]
	entry.count++
	entry.expiresAt = expiresAt
	authority.failures[offerID] = entry
}

// JoinState is a joining device's view of its own request.
type JoinState struct {
	State string
	Head  trust.TrustCheckpoint
}

const (
	JoinPending  = "pending"
	JoinAdmitted = "admitted"
	JoinExpired  = "expired"
)

// JoinStatus answers the joining device's poll (GET
// /v1/join/requests/{offerID}, unauthenticated). proof is the device's
// signature over trust.NodeJoinStatusTranscript.
func (authority *LocalAuthority) JoinStatus(ctx context.Context, offerID account.ID, deviceID identity.DeviceID, issuedAt time.Time, proof []byte) (JoinState, error) {
	pending, found, err := authority.store.Pending(ctx, offerID)
	if err != nil {
		return JoinState{}, ErrUnavailable
	}
	now := authority.now()
	if !found || pending.Request.DeviceID != deviceID || issuedAt.Before(now.Add(-maxJoinClockSkew)) || issuedAt.After(now.Add(maxJoinClockSkew)) || !account.VerifyProtocolSignature(account.OperationNodeJoinStatusVerify, account.RoleDeviceSigning, pending.Request.PublicBundle.SigningKey, trust.NodeJoinStatusTranscript(offerID, deviceID, issuedAt), proof) {
		return JoinState{}, ErrNotFound
	}
	head, state, err := authority.loadServing(ctx)
	if err != nil {
		return JoinState{}, err
	}
	result := JoinState{State: JoinPending, Head: head.Checkpoint}
	if member, ok := trust.MemberV2(state.Members, deviceID); ok && member.Suite == account.SuiteP256V1 && equalKeys(member.PublicBundle, pending.Request.PublicBundle) {
		result.State = JoinAdmitted
	} else if !now.Before(pending.Pending.ExpiresAt) {
		result.State = JoinExpired
	}
	return result, nil
}

// SignedDocument is a Node-signed document: the payload's exact bytes and the
// Node's signature over trust.NodeDocumentTranscript(kind, payload).
type SignedDocument struct {
	Kind      string
	Payload   []byte
	Signature []byte
}

// Encode emits {"kind","payload","signature"} with base64url payload and
// signature, so a client verifies exactly the bytes the Node signed.
func (document SignedDocument) Encode() ([]byte, error) {
	return json.Marshal(struct {
		Kind      string `json:"kind"`
		Payload   string `json:"payload"`
		Signature string `json:"signature"`
	}{document.Kind, base64.RawURLEncoding.EncodeToString(document.Payload), base64.RawURLEncoding.EncodeToString(document.Signature)})
}

func (authority *LocalAuthority) sign(kind string, payload any) (SignedDocument, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return SignedDocument{}, ErrUnavailable
	}
	signature, err := authority.keys.Sign(trust.NodeDocumentTranscript(kind, raw))
	if err != nil {
		return SignedDocument{}, ErrUnavailable
	}
	return SignedDocument{Kind: kind, Payload: raw, Signature: signature}, nil
}

// SignReceipt signs a join receipt.
func (authority *LocalAuthority) SignReceipt(receipt JoinReceipt) (SignedDocument, error) {
	return authority.sign("node.join-receipt.v2", struct {
		AccountID      string `json:"accountID"`
		DeviceID       string `json:"deviceID"`
		ExistingMember bool   `json:"existingMember"`
		ExpiresAt      string `json:"expiresAt"`
		NodeID         string `json:"nodeID"`
		OfferID        string `json:"offerID"`
		PendingDigest  string `json:"pendingDigest"`
	}{authority.account.String(), receipt.DeviceID.String(), receipt.ExistingMember, receipt.ExpiresAt.UTC().Format(time.RFC3339), authority.keys.NodeID.String(), receipt.OfferID.String(), base64.RawURLEncoding.EncodeToString(receipt.PendingDigest[:])})
}

// SignJoinState signs a join status answer.
func (authority *LocalAuthority) SignJoinState(offerID account.ID, deviceID identity.DeviceID, state JoinState) (SignedDocument, error) {
	return authority.sign("node.join-status.v1", struct {
		AccountID string         `json:"accountID"`
		DeviceID  string         `json:"deviceID"`
		Head      checkpointWire `json:"head"`
		NodeID    string         `json:"nodeID"`
		OfferID   string         `json:"offerID"`
		State     string         `json:"state"`
	}{authority.account.String(), deviceID.String(), encodeCheckpoint(state.Head), authority.keys.NodeID.String(), offerID.String(), state.State})
}

// ChainPage is one page of the stored chain after a position.
type ChainPage struct {
	Entries [][]byte
	Head    trust.TrustCheckpoint
	Labels  map[identity.DeviceID]string
	More    bool
	// RecoveryHold: this Node was restored and no member device has confirmed its head since.
	RecoveryHold bool
}

// Chain returns up to limit stored entries after after, or from the first
// stored commit when after is nil (the genesis). A page holds at most
// budget bytes of entries (MaxChainPageBytes when budget is 0), and always at
// least one entry, so a page of 512-member states stays within a client's
// response bound.
func (authority *LocalAuthority) Chain(ctx context.Context, after *trust.TrustCheckpoint, limit int) (ChainPage, error) {
	return authority.chain(ctx, after, limit, MaxChainPageBytes)
}

func (authority *LocalAuthority) chain(ctx context.Context, after *trust.TrustCheckpoint, limit, budget int) (ChainPage, error) {
	if limit <= 0 || limit > MaxChainPageEntries {
		limit = MaxChainPageEntries
	}
	head, err := authority.store.Load(ctx)
	if err != nil {
		return ChainPage{}, err
	}
	commits, err := authority.store.Commits(ctx)
	if err != nil {
		return ChainPage{}, ErrUnavailable
	}
	start := 0
	if after != nil {
		start = -1
		for index, commit := range commits {
			if commit.Checkpoint == *after {
				start = index + 1
				break
			}
		}
		if start < 0 {
			return ChainPage{}, ErrNotFound
		}
	}
	held, err := authority.store.RecoveryRoutesHeld(ctx)
	if err != nil {
		return ChainPage{}, ErrUnavailable
	}
	page := ChainPage{Head: head.Checkpoint, Labels: map[identity.DeviceID]string{}, RecoveryHold: held}
	size := 0
	for index := start; index < len(commits); index++ {
		if !checkpointAtOrBefore(commits[index].Checkpoint, head.Checkpoint) {
			break
		}
		if commits[index].EntryWire == nil {
			// Every commit of a Node account keeps its entry; one without
			// can't be served.
			return ChainPage{}, ErrUnavailable
		}
		if len(page.Entries) == limit || len(page.Entries) > 0 && size+len(commits[index].EntryWire) > budget {
			page.More = true
			break
		}
		size += len(commits[index].EntryWire)
		page.Entries = append(page.Entries, append([]byte(nil), commits[index].EntryWire...))
	}
	labels, err := authority.store.Labels(ctx)
	if err != nil {
		return ChainPage{}, err
	}
	if state, err := ParseHeadState(head.CommitWire); err == nil {
		for _, member := range state.Members {
			if label, ok := labels[member.DeviceID]; ok {
				page.Labels[member.DeviceID] = label
			}
		}
	}
	return page, nil
}

// SignChainPage signs page for the request whose digest is requestDigest.
func (authority *LocalAuthority) SignChainPage(page ChainPage, requestDigest [32]byte) (SignedDocument, error) {
	entries := make([]json.RawMessage, 0, len(page.Entries))
	for _, entry := range page.Entries {
		entries = append(entries, json.RawMessage(entry))
	}
	labels := make(map[string]string, len(page.Labels))
	for id, label := range page.Labels {
		labels[id.String()] = label
	}
	return authority.sign(ChainPageKind, struct {
		AccountID     string            `json:"accountID"`
		Entries       []json.RawMessage `json:"entries"`
		Head          checkpointWire    `json:"head"`
		Labels        map[string]string `json:"labels"`
		More          bool              `json:"more"`
		NodeID        string            `json:"nodeID"`
		RecoveryHold  bool              `json:"recoveryHold"`
		RequestDigest string            `json:"requestDigest"`
	}{authority.account.String(), entries, encodeCheckpoint(page.Head), labels, page.More, authority.keys.NodeID.String(), page.RecoveryHold, base64.RawURLEncoding.EncodeToString(requestDigest[:])})
}

// RemovedFrom returns the position a removed device's chain page starts
// after: the parent of the latest commit that removed it.
func (authority *LocalAuthority) RemovedFrom(ctx context.Context, device identity.DeviceID) (trust.TrustCheckpoint, error) {
	commits, err := authority.store.Commits(ctx)
	if err != nil {
		return trust.TrustCheckpoint{}, ErrUnavailable
	}
	for index := len(commits) - 1; index > 0; index-- {
		state, err := ParseHeadState(commits[index].CommitWire)
		if err != nil {
			continue
		}
		for _, target := range removedTargets(state) {
			if target == device {
				return commits[index-1].Checkpoint, nil
			}
		}
	}
	return trust.TrustCheckpoint{}, ErrNotFound
}

// Descriptor signs the Node's endpoint list (GET /v1/node/descriptor).
func (authority *LocalAuthority) Descriptor(ctx context.Context) (SignedDocument, error) {
	head, err := authority.store.Load(ctx)
	if err != nil {
		return SignedDocument{}, err
	}
	endpoints := append([]string{}, authority.endpoints...)
	return authority.sign("node.descriptor.v1", struct {
		AccountID  string         `json:"accountID"`
		Endpoints  []string       `json:"endpoints"`
		Head       checkpointWire `json:"head"`
		IssuedAt   string         `json:"issuedAt"`
		NodeID     string         `json:"nodeID"`
		SigningKey string         `json:"signingKey"`
	}{authority.account.String(), endpoints, encodeCheckpoint(head.Checkpoint), authority.now().Truncate(time.Second).Format(time.RFC3339), authority.keys.NodeID.String(), base64.RawURLEncoding.EncodeToString(authority.nodeSigning)})
}

// OperatorOffer is a join code minted by the Node's setup tool.
type OperatorOffer struct {
	Offer trust.NodeJoinOffer
	URL   string
}

// NewOperatorOffer mints a Node-signed join code and stores its offer. The
// returned URL carries the code's secret; nothing else keeps it.
func (authority *LocalAuthority) NewOperatorOffer(ctx context.Context, entropy io.Reader) (OperatorOffer, error) {
	if err := authority.operatorAdmissionAllowed(ctx); err != nil {
		return OperatorOffer{}, err
	}
	if len(authority.endpoints) == 0 {
		return OperatorOffer{}, ErrUnavailable
	}
	if entropy == nil {
		entropy = rand.Reader
	}
	if _, _, err := authority.loadServing(ctx); err != nil {
		return OperatorOffer{}, err
	}
	id, err := uuid.NewRandomFromReader(entropy)
	if err != nil {
		return OperatorOffer{}, ErrUnavailable
	}
	secret := make([]byte, 32)
	if _, err := io.ReadFull(entropy, secret); err != nil {
		return OperatorOffer{}, ErrUnavailable
	}
	macKey, err := trust.DeriveNodeJoinMACKey(secret)
	if err != nil {
		return OperatorOffer{}, ErrUnavailable
	}
	now := authority.now().Truncate(time.Second)
	offer := trust.NodeJoinOffer{OfferID: account.ID(id), AccountID: authority.account, NodeID: authority.keys.NodeID, CreatorDeviceID: authority.keys.NodeID, MACKeyDigest: trust.NodeJoinMACKeyDigest(macKey[:]), CreatedAt: now, ExpiresAt: now.Add(trust.MaxNodeJoinOfferLifetime)}
	if offer.Signature, err = authority.keys.Sign(trust.NodeJoinOfferTranscript(offer)); err != nil {
		return OperatorOffer{}, ErrUnavailable
	}
	wire, err := trust.EncodeNodeJoinOffer(offer)
	if err != nil {
		return OperatorOffer{}, ErrUnavailable
	}
	if err := authority.store.PutOffer(ctx, JoinOffer{Offer: offer, Wire: wire, MACKey: macKey, Operator: true}, now); err != nil {
		return OperatorOffer{}, ErrUnavailable
	}
	return OperatorOffer{Offer: offer, URL: JoinURL(authority.endpoints[0], authority.keys.NodeID, authority.nodeSigning, authority.account, offer.OfferID, secret, offer.ExpiresAt)}, nil
}

// JoinURL is the join code: plainpost-join:v1?o=&n=&k=&a=&i=&s=&e=, with k
// the SHA-256 of the Node's signing key and e the expiry in Unix seconds.
func JoinURL(origin string, nodeID identity.DeviceID, nodeSigning []byte, accountID identity.AccountID, offerID account.ID, secret []byte, expiresAt time.Time) string {
	digest := sha256.Sum256(nodeSigning)
	query := url.Values{}
	query.Set("o", origin)
	query.Set("n", nodeID.String())
	query.Set("k", base64.RawURLEncoding.EncodeToString(digest[:]))
	query.Set("a", accountID.String())
	query.Set("i", offerID.String())
	query.Set("s", base64.RawURLEncoding.EncodeToString(secret))
	query.Set("e", strconv.FormatInt(expiresAt.Unix(), 10))
	// Fixed order, as the design writes it.
	ordered := ""
	for index, key := range []string{"o", "n", "k", "a", "i", "s", "e"} {
		if index > 0 {
			ordered += "&"
		}
		ordered += key + "=" + url.QueryEscape(query.Get(key))
	}
	return "plainpost-join:v1?" + ordered
}

// OperatorPending reports the join request made with an operator offer, if
// any.
func (authority *LocalAuthority) OperatorPending(ctx context.Context, offerID account.ID) (PendingJoin, bool, error) {
	offer, found, err := authority.store.Offer(ctx, offerID)
	if err != nil {
		return PendingJoin{}, false, ErrUnavailable
	}
	if !found || !offer.Operator {
		return PendingJoin{}, false, ErrNotFound
	}
	return authority.store.Pending(ctx, offerID)
}

// OperatorAdmit admits the device that joined with an operator offer, with a
// state the Node signs. person names an existing person, whose role the new
// record takes: the Node admits a device for any person, an admin's included,
// so on a chain that allows operator admission the operator is trusted as an
// admin is (trust-transcript.md, Suites; every such admission is an admin
// notice). nil admits a new person as member, except on a personal chain,
// whose one person it is.
func (authority *LocalAuthority) OperatorAdmit(ctx context.Context, offerID account.ID, person *account.PersonID) (Head, account.DeviceTrustRecordV2, error) {
	var admitted account.DeviceTrustRecordV2
	if err := authority.operatorAdmissionAllowed(ctx); err != nil {
		return Head{}, admitted, err
	}
	authority.order.Lock()
	defer authority.order.Unlock()
	head, previous, err := authority.loadServing(ctx)
	if err != nil {
		return Head{}, admitted, err
	}
	offer, found, err := authority.store.Offer(ctx, offerID)
	if err != nil {
		return head, admitted, ErrUnavailable
	}
	if !found || !offer.Operator {
		return head, admitted, ErrNotFound
	}
	join, pending, err := authority.joinContext(ctx, offerID, true)
	if err != nil {
		return head, admitted, err
	}
	if _, member := trust.MemberV2(previous.Members, pending.Request.DeviceID); member {
		// An existing member needs no commit; it connects with its own key.
		existing, _ := trust.MemberV2(previous.Members, pending.Request.DeviceID)
		return head, existing, nil
	}
	personID, role, err := operatorPerson(previous, person, authority.keys.entropy())
	if err != nil {
		return head, admitted, err
	}
	evidenceWire, err := trust.EncodeNodeJoinEvidenceV2(trust.NodeJoinEvidenceV2{Offer: offer.Offer, Request: pending.Request, Pending: pending.Pending})
	if err != nil {
		return head, admitted, ErrRefused
	}
	revision := previous.Revision + 1
	record := account.DeviceTrustRecordV2{AccountID: authority.account, Epoch: previous.Epoch, Revision: revision, DeviceID: pending.Request.DeviceID, PersonID: personID, Kind: account.RecordKindDevice, Platform: pending.Request.Platform, Role: role, Suite: account.SuiteP256V1, PublicBundle: pending.Request.PublicBundle, SignerDeviceID: authority.keys.NodeID}
	if record.Signature, err = authority.keys.Sign(account.TrustRecordV2Transcript(record)); err != nil {
		return head, admitted, ErrUnavailable
	}
	members := append(append([]account.DeviceTrustRecordV2(nil), previous.Members...), record)
	sortMembers(members)
	parent := account.TrustCommitV2Digest(previous)
	next := account.TrustStateV2{AccountID: authority.account, Epoch: previous.Epoch, Revision: revision, PreviousCommitDigest: &parent, Transition: account.TrustTransitionV2{Kind: account.TransitionV2Admission, TargetDeviceIDs: []identity.DeviceID{record.DeviceID}, PriorRecordDigests: []account.PriorRecordDigest{}, EvidenceDigest: trust.EvidenceDigestV2(evidenceWire)}, Policy: previous.Policy, Members: members, SignerDeviceID: authority.keys.NodeID}
	if next.Signature, err = authority.keys.Sign(account.TrustStateV2Transcript(next)); err != nil {
		return head, admitted, ErrUnavailable
	}
	id := offerID
	written, err := authority.apply(ctx, head, trust.NodeValidationV2{Head: previous, Join: &join}, trust.HistoryEntryV2{State: next, Evidence: evidenceWire}, JoinEffects{ConsumeOffer: &id, Label: pending.Request.Label, LabelDevice: pending.Request.DeviceID})
	if err != nil {
		return written, admitted, err
	}
	return written, record, nil
}

// ErrPersonNotFound: the setup tool named a person the chain does not hold,
// or a new person on a personal chain.
var ErrPersonNotFound = fmt.Errorf("%w: no such person", ErrNotFound)

// operatorPerson is the person and role an operator admission gives the new
// device: the named person's, the personal chain's one person's, or a new
// person as member.
func operatorPerson(state account.TrustStateV2, person *account.PersonID, entropy io.Reader) (account.PersonID, string, error) {
	roles := map[account.PersonID]string{}
	for _, member := range state.Members {
		if !member.PersonID.IsZero() {
			roles[member.PersonID] = member.Role
		}
	}
	if person == nil && state.Policy.Audience == account.AudiencePersonal {
		for id := range roles {
			value := id
			person = &value
		}
	}
	if person != nil {
		role, found := roles[*person]
		if !found || (role != account.RoleAdmin && role != account.RoleMember) {
			return account.PersonID{}, "", ErrPersonNotFound
		}
		return *person, role, nil
	}
	id, err := uuid.NewRandomFromReader(entropy)
	if err != nil {
		return account.PersonID{}, "", ErrUnavailable
	}
	return account.PersonID(id), account.RoleMember, nil
}

// OperatorRemove removes a device with a state the Node signs. A recovery key
// is no device to the setup tool, and the Node never removes itself.
//
// A chain whose policy says no operator admission refuses this too: only its
// members and a recovery use change its device list.
func (authority *LocalAuthority) OperatorRemove(ctx context.Context, target identity.DeviceID) (Head, error) {
	if err := authority.operatorAdmissionAllowed(ctx); err != nil {
		return Head{}, err
	}
	authority.order.Lock()
	defer authority.order.Unlock()
	head, previous, err := authority.loadServing(ctx)
	if err != nil {
		return Head{}, err
	}
	prior, found := trust.MemberV2(previous.Members, target)
	if !found {
		return head, ErrNotFound
	}
	if prior.Kind == account.RecordKindNode {
		return head, ErrNodeTarget
	}
	if prior.Kind != account.RecordKindDevice {
		return head, ErrNotFound
	}
	evidenceWire, err := trust.EncodeNodeOperatorRemovalEvidenceV2(trust.NodeOperatorRemovalEvidenceV2{AccountID: authority.account, NodeID: authority.keys.NodeID, TargetDeviceID: target, IssuedAt: authority.now().Truncate(time.Second)})
	if err != nil {
		return head, ErrRefused
	}
	members := make([]account.DeviceTrustRecordV2, 0, len(previous.Members)-1)
	for _, member := range previous.Members {
		if member.DeviceID != target {
			members = append(members, member)
		}
	}
	parent := account.TrustCommitV2Digest(previous)
	next := account.TrustStateV2{AccountID: authority.account, Epoch: previous.Epoch, Revision: previous.Revision + 1, PreviousCommitDigest: &parent, Transition: account.TrustTransitionV2{Kind: account.TransitionV2Revocation, TargetDeviceIDs: []identity.DeviceID{target}, PriorRecordDigests: []account.PriorRecordDigest{{DeviceID: target, RecordDigest: account.TrustRecordV2Digest(prior)}}, EvidenceDigest: trust.EvidenceDigestV2(evidenceWire)}, Policy: previous.Policy, Members: members, SignerDeviceID: authority.keys.NodeID}
	if next.Signature, err = authority.keys.Sign(account.TrustStateV2Transcript(next)); err != nil {
		return head, ErrUnavailable
	}
	return authority.apply(ctx, head, trust.NodeValidationV2{Head: previous}, trust.HistoryEntryV2{State: next, Evidence: evidenceWire}, JoinEffects{})
}

// SeedGenesis gives an empty store the account's genesis, as validated by
// trust.ValidateNodeGenesisV2, with the owner's label. Seeding the same
// genesis again returns the stored head; any other head is ErrRefused: a Node
// takes one genesis.
func SeedGenesis(ctx context.Context, store LocalStore, genesis trust.HistoryEntryV2, label string) (Head, error) {
	if store == nil || ctx == nil {
		return Head{}, ErrUnavailable
	}
	checkpoint := genesis.Checkpoint()
	sameGenesis := func() (Head, error) {
		head, err := store.Load(ctx)
		if err != nil {
			return Head{}, err
		}
		if head.FromGenesis && head.Base == checkpoint && head.Checkpoint == checkpoint && head.Revision == 1 {
			return head, nil
		}
		return Head{}, ErrRefused
	}
	if head, err := sameGenesis(); err == nil || !errors.Is(err, ErrNotSeeded) {
		return head, err
	}
	commitWire, err := trust.EncodeTrustStateV2(genesis.State)
	if err != nil {
		return Head{}, ErrRejected
	}
	entryWire, err := trust.EncodeHistoryEntryV2(genesis)
	if err != nil {
		return Head{}, ErrRejected
	}
	head := Head{Revision: 1, Checkpoint: checkpoint, CommitWire: commitWire, Base: checkpoint, FromGenesis: true}
	effects := JoinEffects{}
	if label != "" {
		effects = JoinEffects{Label: label, LabelDevice: genesis.State.SignerDeviceID}
	}
	written, err := store.WriteWithJoin(ctx, 0, head, []Commit{{Checkpoint: checkpoint, CommitWire: commitWire, EntryWire: entryWire}}, effects)
	if errors.Is(err, ErrConflict) {
		// Another writer seeded first.
		return sameGenesis()
	}
	return written, err
}

func equalKeys(left, right account.DeviceBundle) bool {
	return bytes.Equal(left.SigningKey, right.SigningKey) && bytes.Equal(left.AgreementKey, right.AgreementKey)
}

func sortMembers(members []account.DeviceTrustRecordV2) {
	sort.Slice(members, func(left, right int) bool {
		return bytes.Compare(members[left].DeviceID[:], members[right].DeviceID[:]) < 0
	})
}
