package centrallink

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"errors"
	"io"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/linkwire"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

// Timings. Variables so tests can shorten them.
var (
	// CredentialRotateAfter matches Batch 1's daily rotation.
	CredentialRotateAfter = 24 * time.Hour
	// EntitlementsRefresh is how often the Node asks for its entitlements.
	EntitlementsRefresh = 6 * time.Hour
	// ProbeAfterNotFound spaces out the probes of a Central that answers the
	// link's routes 404 (no Central links there now).
	ProbeAfterNotFound = time.Hour
	// LoopInterval is the manager's idle tick (Config.Idle's default).
	LoopInterval = time.Minute
	// minBackoff and maxBackoff bound retries while Central is down.
	minBackoff = time.Second
	maxBackoff = 5 * time.Minute
	// credentialRetry and entitlementsRetry are the first waits after a failed
	// credential rotation and a failed entitlements read (retryAfter).
	credentialRetry   = 30 * time.Second
	entitlementsRetry = time.Minute
	// centralCallBound bounds the calls a request or an erase waits for.
	centralCallBound = 5 * time.Second
	maxChallenges    = 16
)

// Route errors.
var (
	ErrNotMember       = errors.New("the caller is not a device of the account")
	ErrPlatform        = errors.New("only an iPhone registers a push token")
	ErrUnknownHead     = errors.New("the push token's trust head is not one this Node holds")
	ErrChallenge       = errors.New("the link answers no challenge this Node holds")
	ErrLinkInvalid     = errors.New("Central's link doesn't verify for this Node")
	ErrCentralMismatch = errors.New("the link is for another Central than the Node's")
	ErrNoLink          = errors.New("the Node has no Central link")
)

// Repository is the Node's push-token and recipient storage.
type Repository interface {
	PutPushToken(context.Context, identity.AccountID, nodepostgres.PushTokenRow) error
	RemovePushToken(context.Context, identity.AccountID, identity.DeviceID) error
	PushTokens(context.Context, identity.AccountID) ([]nodepostgres.PushTokenRow, error)
	SetRoutingHandles(context.Context, identity.AccountID, []nodepostgres.RoutingHandleUpdate) error
	PushTokenRegistered(context.Context, identity.AccountID, identity.DeviceID, []byte) (bool, error)
}

// SyncState counts recipient changes against what Central acknowledged.
type SyncState interface {
	CentralLinkSyncGeneration(context.Context, identity.AccountID) (uint64, uint64, error)
	MarkCentralLinkChanged(context.Context, identity.AccountID) error
	MarkCentralLinkSynced(context.Context, identity.AccountID, uint64) error
	// CentralLinkOrdersNotBefore is when a trust head last removed a member
	// (Central voids deletion orders issued before it), or nil.
	CentralLinkOrdersNotBefore(context.Context, identity.AccountID) (*time.Time, error)
}

// Config assembles a Manager.
type Config struct {
	Account identity.AccountID
	Keys    accounttrust.NodeKeys
	Store   Store
	Trust   accounttrust.Store
	Repo    Repository
	Sync    SyncState
	Client  *Client
	// CentralOrigin is the Node's configured Central, or "" (a Node account
	// set up without one): then the device's origin is taken.
	CentralOrigin string
	// Manifests returns Central's root-authenticated manifests when the
	// Node has them mounted; nil function or nil result: none.
	Manifests func(time.Time) ([]account.SignedManifest, error)
	// Erasing reports whether an erase of this Node is under way or done
	// (durable: the erase journal past "prepared"). The manager then makes
	// no Central call. Nil: never.
	Erasing func(context.Context) bool
	// Gate is the process's erase fence (shared by every manager of the
	// process); nil: none.
	Gate   *Gate
	Clock  func() time.Time
	Random io.Reader
	// Idle is the longest wait between passes (jittered) when no retry or
	// timed upkeep of the stored link is due sooner; zero is LoopInterval. A
	// multi-mode tenant, whose link only this process writes and whose every
	// change wakes the manager, sets it long: the link's own times (credential
	// rotation and expiry, entitlements) then decide when it passes.
	Idle time.Duration
}

// ProblemNotEntitled is the problem code of Central's relay refusal for a
// link whose push entitlement lapsed (403).
const ProblemNotEntitled = "not-entitled"

// RelayRefusal is what a refusal of an envelope under the link means.
type RelayRefusal int

const (
	// RefusalLink: Central may not hold the recipient yet (the Node's list
	// is behind) or the credential needs resuming: resync and resume.
	RefusalLink RelayRefusal = iota
	// RefusalEntitlement: the link's push entitlement lapsed. Neither the
	// list nor the credential is at fault: no resync, no resume.
	RefusalEntitlement
)

// ClassifyRelayRefusal reads Central's relay answer under the link. The
// contract: 403 with problem code "not-entitled" is a lapsed push
// entitlement; any other 401, 403 or 404 is a link refusal.
func ClassifyRelayRefusal(status int, code string) RelayRefusal {
	if status == 403 && code == ProblemNotEntitled {
		return RefusalEntitlement
	}
	return RefusalLink
}

// syncMode says when a recipient sync goes.
type syncMode int

const (
	// syncIfChanged sends only a list that changed since Central last
	// acknowledged it, outside the backoff.
	syncIfChanged syncMode = iota
	// syncAgain sends even an unchanged list, outside the backoff (a relay
	// refusal).
	syncAgain
	// syncNow sends at once, backoff or not (start, a device's Turn On or
	// push token).
	syncNow
)

// Manager owns the Node's link: the routes' work, the recipient sync, the
// credential, entitlements and turning off.
type Manager struct {
	config Config
	mu     sync.Mutex // serializes record writes
	// opMu is held across a link's delete at Central (load, call, save) and across an install, so an install
	// never runs beside a delete of the link it is about to bring back. Taken before mu.
	opMu       sync.Mutex
	challengMu sync.Mutex
	challenges map[[32]byte]time.Time
	wake       duework.Signal

	stateMu          sync.Mutex
	syncBackoff      time.Duration
	nextSync         time.Time
	entitlementsAt   time.Time
	nextEntitlements time.Time
	nextDelete       time.Time
	deleteBackoff    time.Duration
	nextCredential   time.Time
	// credentialBackoff and entitlementsBackoff grow with each failed credential
	// rotation and entitlements read in a row and reset on a success.
	credentialBackoff   time.Duration
	entitlementsBackoff time.Duration
	// nextStoppedProbe is when a stopped link is next offered to Central (probeStopped).
	nextStoppedProbe time.Time
	// resumeWanted is set when Central refused a request under the link
	// (the relay or the recipient sync): the next pass resumes the
	// credential at once instead of waiting for its daily rotation.
	resumeWanted  bool
	nextResume    time.Time
	resumeBackoff time.Duration
	// syncWanted sends the next recipient sync even unchanged (Central
	// refused an envelope: its list may be behind); it respects the
	// backoff.
	syncWanted bool
	// recordDue is when the stored link next needs a timed pass (credential
	// rotation or expiry, entitlements refresh), zero for none; set by each
	// pass.
	recordDue time.Time
	// lastRefusal is the last relay refusal; resumeBackoff starts over only
	// after an hour without one, so a refusal a resume can't cure costs at
	// most one resume per 5 minutes.
	lastRefusal time.Time
	// notEntitled is set when Central's relay said the push entitlement
	// lapsed; cleared once the entitlements list push again.
	notEntitled bool
}

func NewManager(config Config) (*Manager, error) {
	if config.Account.IsZero() || config.Keys.NodeID.IsZero() || config.Store == nil || config.Trust == nil || config.Repo == nil || config.Sync == nil || config.Client == nil || (config.CentralOrigin != "" && !linkwire.ValidOrigin(config.CentralOrigin)) {
		return nil, ErrInvalid
	}
	if config.Clock == nil {
		config.Clock = time.Now
	}
	if config.Random == nil {
		config.Random = cryptorand.Reader
	}
	return &Manager{config: config, challenges: map[[32]byte]time.Time{}}, nil
}

func (manager *Manager) now() time.Time { return manager.config.Clock().UTC().Truncate(time.Second) }

// Wake asks the loop to run a pass now.
func (manager *Manager) Wake() { manager.wake.Notify() }

// head is the Node's current trust head state.
func (manager *Manager) head(ctx context.Context) (account.TrustStateV2, trust.TrustCheckpoint, error) {
	head, err := manager.config.Trust.Load(ctx)
	if err != nil {
		return account.TrustStateV2{}, trust.TrustCheckpoint{}, ErrUnavailable
	}
	state, err := accounttrust.ParseHeadState(head.CommitWire)
	if err != nil {
		return account.TrustStateV2{}, trust.TrustCheckpoint{}, ErrUnavailable
	}
	return state, head.Checkpoint, nil
}

// platformIOS is the platform whose devices hold an APNs route.
const platformIOS = "ios"

// memberPlatform is device's platform when it is a device of state that
// authenticates (accounttrust.Authenticates).
func memberPlatform(state account.TrustStateV2, device identity.DeviceID) (string, bool) {
	member, found := trust.MemberV2(state.Members, device)
	if !found || !accounttrust.Authenticates(member) {
		return "", false
	}
	return member.Platform, true
}

func iosMembers(state account.TrustStateV2) map[identity.DeviceID]bool {
	result := map[identity.DeviceID]bool{}
	for _, member := range state.Members {
		if member.Platform == platformIOS && accounttrust.Authenticates(member) {
			result[member.DeviceID] = true
		}
	}
	return result
}

// appMember checks principal is a device of the head that authenticates.
func (manager *Manager) appMember(ctx context.Context, principal sessionauth.Principal) (account.TrustStateV2, string, error) {
	if principal.AccountID != manager.config.Account || principal.ClientID.IsZero() {
		return account.TrustStateV2{}, "", ErrNotMember
	}
	state, _, err := manager.head(ctx)
	if err != nil {
		return account.TrustStateV2{}, "", err
	}
	platform, found := memberPlatform(state, principal.ClientID)
	if !found {
		return account.TrustStateV2{}, "", ErrNotMember
	}
	return state, platform, nil
}

// Challenge is POST /v1/central/link-challenge.
func (manager *Manager) Challenge(ctx context.Context, principal sessionauth.Principal) (linkwire.ChallengeResult, error) {
	if _, _, err := manager.appMember(ctx, principal); err != nil {
		return linkwire.ChallengeResult{}, err
	}
	now := manager.now()
	challenge := linkwire.Challenge{AccountID: manager.config.Account, ExpiresAt: now.Add(linkwire.ChallengeLifetime), NodeAgreementPublicKey: manager.config.Keys.AgreementPublic(), NodeID: manager.config.Keys.NodeID, NodeSigningPublicKey: manager.config.Keys.SigningPublic()}
	if _, err := io.ReadFull(manager.config.Random, challenge.Nonce[:]); err != nil {
		return linkwire.ChallengeResult{}, ErrUnavailable
	}
	payload, err := challenge.Encode()
	if err != nil {
		return linkwire.ChallengeResult{}, ErrUnavailable
	}
	document, err := linkwire.SignNodeDocument(linkwire.ChallengeKind, payload, manager.config.Keys.Sign)
	if err != nil {
		return linkwire.ChallengeResult{}, ErrUnavailable
	}
	manager.challengMu.Lock()
	for nonce, expires := range manager.challenges {
		if !now.Before(expires) {
			delete(manager.challenges, nonce)
		}
	}
	if len(manager.challenges) >= maxChallenges {
		// The oldest one goes: a device that asks again gets a fresh one.
		var oldest [32]byte
		var oldestAt time.Time
		for nonce, expires := range manager.challenges {
			if oldestAt.IsZero() || expires.Before(oldestAt) {
				oldest, oldestAt = nonce, expires
			}
		}
		delete(manager.challenges, oldest)
	}
	manager.challenges[challenge.Nonce] = challenge.ExpiresAt
	manager.challengMu.Unlock()
	return linkwire.ChallengeResult{CentralOrigin: manager.config.CentralOrigin, Challenge: document}, nil
}

// holdsChallenge reports whether nonce is an unexpired challenge of this
// Node; consume removes it.
func (manager *Manager) holdsChallenge(nonce [32]byte, now time.Time, consume bool) bool {
	manager.challengMu.Lock()
	defer manager.challengMu.Unlock()
	expires, found := manager.challenges[nonce]
	if !found || !now.Before(expires) {
		delete(manager.challenges, nonce)
		return false
	}
	if consume {
		delete(manager.challenges, nonce)
	}
	return true
}

func (manager *Manager) manifests(now time.Time) ([]account.SignedManifest, bool, error) {
	if manager.config.Manifests == nil {
		return nil, false, nil
	}
	manifests, err := manager.config.Manifests(now)
	if err != nil {
		return nil, true, ErrUnavailable
	}
	return manifests, len(manifests) > 0, nil
}

// verifyCentralDocument checks a Central document with the mounted
// manifests when the Node has them, else with pinned.
func (manager *Manager) verifyCentralDocument(document linkwire.CentralDocument, pinned *linkwire.PinnedKey, now time.Time) (bool, error) {
	manifests, mounted, err := manager.manifests(now)
	if err != nil {
		return false, err
	}
	if mounted {
		return document.VerifyWithManifests(manifests, now), nil
	}
	if pinned == nil {
		return false, nil
	}
	return document.VerifyWithPinnedKey(*pinned), nil
}

// openLink checks Central's link document names this Node and opens the
// credential sealed to it.
func (manager *Manager) openLink(document linkwire.CentralDocument, sealed linkwire.SealedCredential, now time.Time) (linkwire.LinkDocument, [32]byte, error) {
	link, err := linkwire.DecodeLinkDocument(document.Payload)
	if err != nil || link.AccountID != manager.config.Account || link.NodeID != manager.config.Keys.NodeID || link.NodeSigningKeyDigest != linkwire.NodeSigningKeyDigest(manager.config.Keys.SigningPublic()) || link.Mapped {
		return linkwire.LinkDocument{}, [32]byte{}, ErrLinkInvalid
	}
	if !now.Before(sealed.CredentialExpiresAt) {
		return linkwire.LinkDocument{}, [32]byte{}, ErrLinkInvalid
	}
	credential, err := linkwire.OpenCredential(sealed, manager.config.Keys.AgreementScalar, linkwire.SealBinding{AccountID: manager.config.Account, LinkID: link.LinkID, NodeID: manager.config.Keys.NodeID})
	if err != nil {
		return linkwire.LinkDocument{}, [32]byte{}, ErrLinkInvalid
	}
	return link, credential, nil
}

// Install is PUT /v1/central/link.
func (manager *Manager) Install(ctx context.Context, principal sessionauth.Principal, install linkwire.LinkInstall) (linkwire.LinkState, error) {
	if !manager.enter(ctx) {
		return linkwire.LinkState{}, ErrUnavailable
	}
	defer manager.config.Gate.Leave()
	if _, _, err := manager.appMember(ctx, principal); err != nil {
		return linkwire.LinkState{}, err
	}
	if manager.config.CentralOrigin != "" && install.Origin != manager.config.CentralOrigin {
		return linkwire.LinkState{}, ErrCentralMismatch
	}
	now := manager.now()
	verified, err := manager.verifyCentralDocument(install.Link, &install.CentralKey, now)
	if err != nil {
		return linkwire.LinkState{}, err
	}
	if !verified {
		return linkwire.LinkState{}, ErrLinkInvalid
	}
	link, credential, err := manager.openLink(install.Link, install.SealedCredential, now)
	if err != nil {
		return linkwire.LinkState{}, err
	}
	// The challenge is consumed here, before anything is written: two
	// installs of one challenge can't both pass. A failed write below costs
	// the device a new challenge.
	if link.ChallengeNonce == nil || !manager.holdsChallenge(*link.ChallengeNonce, now, true) {
		return linkwire.LinkState{}, ErrChallenge
	}
	pinned := install.CentralKey
	record := Record{State: linkwire.StateOn, LinkID: link.LinkID, Origin: install.Origin, Credential: credential, CredentialIssuedAt: now, CredentialExpiresAt: install.SealedCredential.CredentialExpiresAt, CentralKey: &pinned}
	// A delete of the link's previous life may be in flight: Central reuses an active link's ID when
	// notifications are turned on again, and accepts the previous credential until the new one is first used.
	// A delete that lands after Central reissued the link retires it, and the Node would then hold a link
	// Central refuses (NL-7). The install waits for that delete, then uses the new credential once: that ends
	// the previous credential, and tells whether the link is still there.
	// A first link has no previous life to race with and is not confirmed.
	manager.opMu.Lock()
	_, _, relinked, loadErr := manager.config.Store.Load(ctx)
	manager.mu.Lock()
	err = manager.replace(ctx, record)
	manager.mu.Unlock()
	if err == nil && (relinked || loadErr != nil) {
		err = manager.confirmInstalled(ctx, record)
	}
	manager.opMu.Unlock()
	if err != nil {
		return linkwire.LinkState{}, err
	}
	manager.resetSchedules()
	if err := manager.config.Sync.MarkCentralLinkChanged(ctx, manager.config.Account); err != nil {
		slog.Warn("central link sync mark failed", "error", err)
	}
	// Register the recipients and fetch the entitlements at once, bounded:
	// a Central that is slow only delays it to the loop.
	bounded, cancel := context.WithTimeout(ctx, centralCallBound)
	manager.passInner(bounded, true)
	cancel()
	manager.Wake()
	return manager.State(ctx)
}

// confirmInstalled rotates the freshly installed link's credential once. A link Central refuses outright, a
// resume included, was retired after it was issued: the record is taken back and the install fails, so the device
// asks Central for a new link instead of the Node keeping one that can't push. A Central that can't be reached
// leaves the install as it is; the loop finds out.
func (manager *Manager) confirmInstalled(ctx context.Context, record Record) error {
	bounded, cancel := context.WithTimeout(ctx, centralCallBound)
	defer cancel()
	sealed, err := manager.config.Client.Credential(bounded, record, false)
	if errors.Is(err, ErrRefused) {
		sealed, err = manager.config.Client.Credential(bounded, record, true)
	}
	if errors.Is(err, ErrRefused) {
		manager.mu.Lock()
		defer manager.mu.Unlock()
		if current, revision, found, loadErr := manager.config.Store.Load(ctx); loadErr == nil && found && current.LinkID == record.LinkID {
			if _, saveErr := manager.config.Store.Save(ctx, revision, Record{State: linkwire.StateOff}); saveErr != nil {
				slog.Warn("central link off save failed", "error", saveErr)
			}
		}
		return ErrLinkInvalid
	}
	if err != nil {
		return nil
	}
	credential, err := linkwire.OpenCredential(sealed, manager.config.Keys.AgreementScalar, linkwire.SealBinding{AccountID: manager.config.Account, LinkID: record.LinkID, NodeID: manager.config.Keys.NodeID})
	if err != nil {
		return nil
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	current, revision, found, err := manager.config.Store.Load(ctx)
	if err != nil || !found || current.State != linkwire.StateOn || current.LinkID != record.LinkID {
		return nil
	}
	current.Credential, current.CredentialIssuedAt, current.CredentialExpiresAt = credential, manager.now(), sealed.CredentialExpiresAt
	if _, err := manager.config.Store.Save(ctx, revision, current); err != nil {
		slog.Warn("central link credential save failed", "error", err)
	}
	return nil
}

// enter passes the erase fence: false (and nothing to Leave) once the Node
// is being erased. A true answer must be ended with config.Gate.Leave().
func (manager *Manager) enter(ctx context.Context) bool {
	if !manager.config.Gate.Enter() {
		return false
	}
	if manager.erasing(ctx) {
		manager.config.Gate.Leave()
		return false
	}
	return true
}

func (manager *Manager) erasing(ctx context.Context) bool {
	return manager.config.Erasing != nil && manager.config.Erasing(ctx)
}

// replace writes record over whatever is stored. Callers hold mu.
func (manager *Manager) replace(ctx context.Context, record Record) error {
	for attempt := 0; attempt < 4; attempt++ {
		_, revision, _, err := manager.config.Store.Load(ctx)
		if err != nil && !errors.Is(err, ErrInvalid) {
			return ErrUnavailable
		}
		if _, err := manager.config.Store.Save(ctx, revision, record); errors.Is(err, ErrConflict) {
			continue
		} else if err != nil {
			return ErrUnavailable
		}
		return nil
	}
	return ErrUnavailable
}

func (manager *Manager) resetSchedules() {
	manager.stateMu.Lock()
	manager.syncBackoff, manager.nextSync = 0, time.Time{}
	manager.entitlementsAt, manager.nextEntitlements = time.Time{}, time.Time{}
	manager.deleteBackoff, manager.nextDelete = 0, time.Time{}
	manager.nextCredential = time.Time{}
	manager.credentialBackoff, manager.entitlementsBackoff = 0, 0
	manager.stateMu.Unlock()
}

// retryAfter is the wait before the next try of a call to Central that failed, given the wait before the last one:
// first, then doubled up to maxBackoff, each spread by jitter. A fixed retry kept every linked tenant calling a
// Central that was down every 30 or 60 seconds, in step, and all of them at once when it came back (NL-4).
func retryAfter(previous, first time.Duration) (backoff, wait time.Duration) {
	backoff = first
	if previous >= first {
		backoff = min(previous*2, maxBackoff)
	}
	return backoff, duework.Jitter(backoff)
}

// State is the route answer and /v1/status's centralLink.
func (manager *Manager) State(ctx context.Context) (linkwire.LinkState, error) {
	record, _, found, err := manager.config.Store.Load(ctx)
	if err != nil {
		return linkwire.LinkState{}, ErrUnavailable
	}
	if !found || record.State == linkwire.StateOff {
		return linkwire.LinkState{State: linkwire.StateOff}, nil
	}
	if record.State == linkwire.StateOn && record.Unsupported {
		// Central has no link routes now: no push goes until it has.
		return linkwire.LinkState{State: linkwire.StateStopped}, nil
	}
	state := linkwire.LinkState{State: record.State}
	manager.stateMu.Lock()
	notEntitled := manager.notEntitled
	manager.stateMu.Unlock()
	if record.State == linkwire.StateOn && notEntitled {
		// Empty features alone would read like a list not fetched yet.
		state.Reason = linkwire.LinkReasonNotEntitled
	}
	if record.State == linkwire.StateOn && len(record.Entitlements) > 0 && !notEntitled {
		if document, err := linkwire.DecodeCentralDocument(record.Entitlements, linkwire.EntitlementsKind); err == nil {
			if entitlements, err := linkwire.DecodeEntitlements(document.Payload); err == nil {
				expires := entitlements.ExpiresAt
				state.Features, state.ExpiresAt = entitlements.Features, &expires
			}
		}
	}
	return state, nil
}

// StatusObject is /v1/status's optional "centralLink" member: present
// while the Node has a link (on or turning off).
func (manager *Manager) StatusObject(ctx context.Context) ([]byte, bool) {
	state, err := manager.State(ctx)
	if err != nil || state.State == linkwire.StateOff {
		return nil, false
	}
	object, err := linkwire.StatusObject(state)
	if err != nil {
		return nil, false
	}
	return object, true
}

// Record is the stored link, for the push runtime.
func (manager *Manager) Record(ctx context.Context) (Record, bool, error) {
	record, _, found, err := manager.config.Store.Load(ctx)
	return record, found, err
}

// TurnOff is DELETE /v1/central/link: push stops at once; the Node deletes
// the link at Central now if it can, else later.
func (manager *Manager) TurnOff(ctx context.Context) (linkwire.LinkState, error) {
	if !manager.enter(ctx) {
		return linkwire.LinkState{}, ErrUnavailable
	}
	defer manager.config.Gate.Leave()
	manager.mu.Lock()
	record, revision, found, err := manager.config.Store.Load(ctx)
	if err != nil {
		manager.mu.Unlock()
		return linkwire.LinkState{}, ErrUnavailable
	}
	if !found || record.State == linkwire.StateOff {
		manager.mu.Unlock()
		return linkwire.LinkState{State: linkwire.StateOff}, nil
	}
	if record.State == linkwire.StateOn || record.State == linkwire.StateStopped {
		record.State = linkwire.StateTurningOff
		record.Entitlements = nil
		if _, err := manager.config.Store.Save(ctx, revision, record); err != nil {
			manager.mu.Unlock()
			return linkwire.LinkState{}, ErrUnavailable
		}
	}
	manager.mu.Unlock()
	manager.resetSchedules()
	bounded, cancel := context.WithTimeout(ctx, centralCallBound)
	manager.retryDelete(bounded)
	cancel()
	manager.Wake()
	return manager.State(ctx)
}

func (manager *Manager) deleteAtCentral(ctx context.Context, record Record) error {
	return DeleteLink(ctx, manager.config.Client, manager.config.Keys, manager.config.Account, record)
}

// DeleteLink deletes record's link at Central; a refused credential is
// resumed once (it may have rotated in flight), and a link Central refuses
// or no longer has counts as deleted.
func DeleteLink(ctx context.Context, client *Client, keys accounttrust.NodeKeys, accountID identity.AccountID, record Record) error {
	err := client.Delete(ctx, record)
	if !errors.Is(err, ErrRefused) {
		return err
	}
	sealed, err := client.Credential(ctx, record, true)
	if errors.Is(err, ErrRefused) || errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	credential, err := linkwire.OpenCredential(sealed, keys.AgreementScalar, linkwire.SealBinding{AccountID: accountID, LinkID: record.LinkID, NodeID: keys.NodeID})
	if err != nil {
		return ErrUnavailable
	}
	record.Credential = credential
	err = client.Delete(ctx, record)
	if errors.Is(err, ErrRefused) {
		return nil
	}
	return err
}

// retryDelete runs the delete of a link that is turning off and, on
// success, records the link off.
func (manager *Manager) retryDelete(ctx context.Context) {
	manager.opMu.Lock()
	defer manager.opMu.Unlock()
	record, _, found, err := manager.config.Store.Load(ctx)
	if err != nil || !found || record.State != linkwire.StateTurningOff {
		return
	}
	if err := manager.deleteAtCentral(ctx, record); err != nil {
		manager.stateMu.Lock()
		manager.deleteBackoff = nextBackoff(manager.deleteBackoff)
		manager.nextDelete = manager.config.Clock().Add(manager.deleteBackoff)
		manager.stateMu.Unlock()
		slog.Warn("central link delete failed; retrying", "error", err)
		return
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	current, revision, found, err := manager.config.Store.Load(ctx)
	if err != nil || !found || current.State != linkwire.StateTurningOff || current.LinkID != record.LinkID {
		return
	}
	if _, err := manager.config.Store.Save(ctx, revision, Record{State: linkwire.StateOff}); err != nil {
		slog.Warn("central link off save failed", "error", err)
	}
	manager.stateMu.Lock()
	manager.deleteBackoff, manager.nextDelete = 0, time.Time{}
	manager.stateMu.Unlock()
}

func nextBackoff(current time.Duration) time.Duration {
	if current < minBackoff {
		return minBackoff
	}
	current *= 2
	if current > maxBackoff {
		return maxBackoff
	}
	return current
}

// DeletionOrder is POST /v1/central/link/deletion-order.
func (manager *Manager) DeletionOrder(ctx context.Context, principal sessionauth.Principal) (linkwire.DeletionOrderResult, error) {
	if _, _, err := manager.appMember(ctx, principal); err != nil {
		return linkwire.DeletionOrderResult{}, err
	}
	record, _, found, err := manager.config.Store.Load(ctx)
	if err != nil {
		return linkwire.DeletionOrderResult{}, ErrUnavailable
	}
	if !found || record.State == linkwire.StateOff {
		return linkwire.DeletionOrderResult{}, ErrNoLink
	}
	payload, err := linkwire.DeletionOrder{IssuedAt: manager.now(), LinkID: record.LinkID, NodeID: manager.config.Keys.NodeID}.Encode()
	if err != nil {
		return linkwire.DeletionOrderResult{}, ErrUnavailable
	}
	order, err := linkwire.SignNodeDocument(linkwire.DeletionOrderKind, payload, manager.config.Keys.Sign)
	if err != nil {
		return linkwire.DeletionOrderResult{}, ErrUnavailable
	}
	return linkwire.DeletionOrderResult{Order: order, Origin: record.Origin}, nil
}

// PutPushToken is PUT /v1/devices/self/push-token.
func (manager *Manager) PutPushToken(ctx context.Context, principal sessionauth.Principal, token linkwire.PushToken) (string, error) {
	commit, platform, err := manager.appMember(ctx, principal)
	if err != nil {
		return "", err
	}
	// APNs is the only transport served, and only an iPhone holds an APNs
	// route; the Node stores it as one (node_push_tokens), so a second
	// transport brings its own Node column with it.
	if platform != platformIOS || token.Transport != linkwire.TransportAPNs {
		return "", ErrPlatform
	}
	if err := manager.checkPushTokenHead(ctx, commit, principal.ClientID, token.TrustHead); err != nil {
		return "", err
	}
	row := nodepostgres.PushTokenRow{DeviceID: principal.ClientID, APNsToken: token.Token, Topic: token.Topic, Environment: token.Environment, AgreementPublicKey: token.AgreementPublicKey, TrustHead: token.TrustHead}
	if err := manager.config.Repo.PutPushToken(ctx, manager.config.Account, row); err != nil {
		return "", ErrUnavailable
	}
	record, _, found, err := manager.config.Store.Load(ctx)
	if err == nil && found && record.Active() && manager.enter(ctx) {
		bounded, cancel := context.WithTimeout(ctx, centralCallBound)
		manager.syncRecipients(bounded, record, syncNow)
		cancel()
		manager.config.Gate.Leave()
	}
	manager.Wake()
	registered, err := manager.config.Repo.PushTokenRegistered(ctx, manager.config.Account, principal.ClientID, token.Token)
	if err == nil && registered && found && record.Active() {
		return linkwire.PushTokenRegistered, nil
	}
	return linkwire.PushTokenWaiting, nil
}

// checkPushTokenHead: the head a device stamps its envelopes with must be
// the Node's current head or a commit in its stored chain, and the device
// must be a member there too, so a device can't claim a head the Node never
// held. (It is a member of the current head: authorization checked that.)
func (manager *Manager) checkPushTokenHead(ctx context.Context, current account.TrustStateV2, device identity.DeviceID, head trust.TrustCheckpoint) error {
	if head.Epoch == 0 || head.Revision == 0 {
		return ErrUnknownHead
	}
	stored, err := manager.config.Trust.Load(ctx)
	if err != nil {
		return ErrUnavailable
	}
	if stored.Checkpoint == head {
		return nil
	}
	commits, err := manager.config.Trust.Commits(ctx)
	if err != nil {
		return ErrUnavailable
	}
	for _, commit := range commits {
		if commit.Checkpoint != head {
			continue
		}
		parsed, err := accounttrust.ParseHeadState(commit.CommitWire)
		if err != nil || account.TrustCommitV2Digest(parsed) != head.CommitDigest {
			return ErrUnknownHead
		}
		if _, member := memberPlatform(parsed, device); !member {
			return ErrUnknownHead
		}
		return nil
	}
	return ErrUnknownHead
}

// DeletePushToken is DELETE /v1/devices/self/push-token.
func (manager *Manager) DeletePushToken(ctx context.Context, principal sessionauth.Principal) error {
	if _, _, err := manager.appMember(ctx, principal); err != nil {
		return err
	}
	if err := manager.config.Repo.RemovePushToken(ctx, manager.config.Account, principal.ClientID); err != nil {
		return ErrUnavailable
	}
	manager.Wake()
	return nil
}

// Recipients builds the link's recipient list: every iPhone of the head
// with a push token.
func (manager *Manager) Recipients(ctx context.Context) ([]linkwire.Recipient, []nodepostgres.PushTokenRow, error) {
	commit, _, err := manager.head(ctx)
	if err != nil {
		return nil, nil, err
	}
	members := iosMembers(commit)
	tokens, err := manager.config.Repo.PushTokens(ctx, manager.config.Account)
	if err != nil {
		return nil, nil, ErrUnavailable
	}
	var recipients []linkwire.Recipient
	var kept []nodepostgres.PushTokenRow
	for _, token := range tokens {
		if !members[token.DeviceID] {
			continue
		}
		kept = append(kept, token)
		recipients = append(recipients, linkwire.Recipient{DeviceID: token.DeviceID, Transport: linkwire.TransportAPNs, Token: token.APNsToken, Topic: token.Topic, Environment: token.Environment})
	}
	sort.Slice(recipients, func(i, j int) bool { return recipients[i].DeviceID.String() < recipients[j].DeviceID.String() })
	if len(recipients) > linkwire.MaxRecipients {
		recipients = recipients[:linkwire.MaxRecipients]
	}
	return recipients, kept, nil
}

// syncRecipients sends the whole list (see syncMode) and records Central's
// handles. It reports whether Central holds the current list.
func (manager *Manager) syncRecipients(ctx context.Context, record Record, mode syncMode) bool {
	generation, synced, err := manager.config.Sync.CentralLinkSyncGeneration(ctx, manager.config.Account)
	if err != nil {
		return false
	}
	manager.stateMu.Lock()
	if manager.syncWanted && mode == syncIfChanged {
		mode = syncAgain
	}
	wait := manager.config.Clock().Before(manager.nextSync)
	manager.stateMu.Unlock()
	if mode == syncIfChanged && generation <= synced {
		return true
	}
	if wait && mode != syncNow {
		return false
	}
	recipients, tokens, err := manager.Recipients(ctx)
	if err != nil {
		return false
	}
	notBefore, err := manager.config.Sync.CentralLinkOrdersNotBefore(ctx, manager.config.Account)
	if err != nil {
		return false
	}
	routes, err := manager.config.Client.Recipients(ctx, record, linkwire.RecipientList{OrdersNotBefore: notBefore, Recipients: recipients})
	if err != nil {
		manager.stateMu.Lock()
		manager.syncBackoff = nextBackoff(manager.syncBackoff)
		manager.nextSync = manager.config.Clock().Add(manager.syncBackoff)
		manager.stateMu.Unlock()
		manager.centralAnswered(ctx, record, err)
		slog.Warn("central link recipient sync failed; retrying", "error", err)
		return false
	}
	manager.centralAnswered(ctx, record, nil)
	var updates []nodepostgres.RoutingHandleUpdate
	for _, route := range routes {
		for _, token := range tokens {
			if token.DeviceID == route.DeviceID {
				updates = append(updates, nodepostgres.RoutingHandleUpdate{DeviceID: route.DeviceID, APNsToken: token.APNsToken, RoutingHandle: route.RoutingHandle})
			}
		}
	}
	if err := manager.config.Repo.SetRoutingHandles(ctx, manager.config.Account, updates); err != nil {
		return false
	}
	if err := manager.config.Sync.MarkCentralLinkSynced(ctx, manager.config.Account, generation); err != nil {
		return false
	}
	manager.stateMu.Lock()
	manager.syncBackoff, manager.nextSync, manager.syncWanted = 0, time.Time{}, false
	manager.stateMu.Unlock()
	return true
}

// centralAnswered keeps the link's standing with Central current after a
// request under it: a 401/403 asks for a resume (only the credential
// route's own refusal on resume stops the link); a 404/405 marks Central
// as having no link routes (the link is kept and tried again hourly); a
// clock-skewed refusal is only logged; any answer clears an earlier 404.
func (manager *Manager) centralAnswered(ctx context.Context, record Record, err error) {
	switch {
	case err == nil:
		if record.Unsupported {
			manager.setUnsupported(ctx, record, false)
		}
	case errors.Is(err, ErrNotFound):
		manager.setUnsupported(ctx, record, true)
	case errors.Is(err, ErrClockSkew):
		slog.Warn("central link: the Node's clock and Central's are too far apart; check the server's time")
	case errors.Is(err, ErrRefused):
		manager.wantResume()
	}
}

// setUnsupported records whether Central answers the link's routes.
func (manager *Manager) setUnsupported(ctx context.Context, record Record, unsupported bool) {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	current, revision, found, err := manager.config.Store.Load(ctx)
	if err != nil || !found || current.LinkID != record.LinkID || current.Unsupported == unsupported || current.State != linkwire.StateOn {
		return
	}
	current.Unsupported = unsupported
	if _, err := manager.config.Store.Save(ctx, revision, current); err != nil {
		slog.Warn("central link standing save failed", "error", err)
		return
	}
	if unsupported {
		slog.Warn("Central answers the link's routes 404: it has no Central links now; push holds and the Node asks again hourly")
		manager.stateMu.Lock()
		manager.nextCredential = manager.config.Clock().Add(ProbeAfterNotFound)
		manager.stateMu.Unlock()
	} else {
		slog.Info("Central answers the link's routes again")
	}
}

// RelayRefused is told when Central refused an envelope under the link,
// with its status and problem code (ClassifyRelayRefusal). A link refusal
// resyncs the recipient list and resumes the credential, both within their
// backoff; an entitlement refusal does neither: it is logged and shown (no
// features) until the entitlements list push again.
func (manager *Manager) RelayRefused(status int, code string) {
	if ClassifyRelayRefusal(status, code) == RefusalEntitlement {
		manager.stateMu.Lock()
		first := !manager.notEntitled
		manager.notEntitled = true
		manager.entitlementsAt = time.Time{}
		manager.stateMu.Unlock()
		if first {
			slog.Warn("Central's relay says this link's push entitlement lapsed; push holds until it is renewed")
		}
		manager.Wake()
		return
	}
	manager.stateMu.Lock()
	manager.syncWanted = true
	manager.stateMu.Unlock()
	manager.wantResume()
	manager.Wake()
}

func (manager *Manager) wantResume() {
	now := manager.config.Clock()
	manager.stateMu.Lock()
	if now.Sub(manager.lastRefusal) > time.Hour {
		manager.resumeBackoff = 0
	}
	manager.lastRefusal = now
	manager.resumeWanted = true
	manager.stateMu.Unlock()
}

// refreshCredential rotates the credential daily and resumes an expired one;
// after Central refused a request under the link it resumes at once
// (bounded: at most once a minute, backing off to 5 minutes). A resume
// Central refuses for good stops the link (StateStopped): push through it
// can't work again until a member device turns it on.
func (manager *Manager) refreshCredential(ctx context.Context, record Record) {
	now := manager.config.Clock()
	manager.stateMu.Lock()
	wanted := manager.resumeWanted && !now.Before(manager.nextResume)
	wait := now.Before(manager.nextCredential)
	manager.stateMu.Unlock()
	due := !now.Before(record.CredentialIssuedAt.Add(CredentialRotateAfter)) || !now.Before(record.CredentialExpiresAt)
	if record.Unsupported {
		// Only an hourly probe while Central has no link routes.
		if wait {
			return
		}
		wanted, due = false, true
	} else if !wanted && (wait || !due) {
		return
	}
	resume := wanted || (!record.Unsupported && !now.Before(record.CredentialExpiresAt))
	if wanted {
		manager.stateMu.Lock()
		manager.resumeWanted = false
		manager.resumeBackoff = nextBackoff(manager.resumeBackoff)
		if manager.resumeBackoff < time.Minute {
			manager.resumeBackoff = time.Minute
		}
		manager.nextResume = now.Add(manager.resumeBackoff)
		manager.stateMu.Unlock()
	}
	sealed, err := manager.config.Client.Credential(ctx, record, resume)
	if errors.Is(err, ErrRefused) && !resume {
		resume = true
		sealed, err = manager.config.Client.Credential(ctx, record, true)
	}
	if err != nil {
		switch {
		case errors.Is(err, ErrNotFound):
			// No link routes at Central (a rollback): not a refusal.
			manager.setUnsupported(ctx, record, true)
			manager.stateMu.Lock()
			manager.nextCredential = now.Add(ProbeAfterNotFound)
			manager.stateMu.Unlock()
		case resume && errors.Is(err, ErrRefused):
			// Only the credential route's own refusal of a resume (the
			// link's key alone) stops the link.
			slog.Warn("Central refused the link for good; push through it stopped until notifications are turned on again", "error", err)
			manager.stop(ctx, record)
		case errors.Is(err, ErrClockSkew):
			slog.Warn("central link: the Node's clock and Central's are too far apart; check the server's time")
			manager.stateMu.Lock()
			manager.nextCredential = now.Add(maxBackoff)
			manager.stateMu.Unlock()
		default:
			manager.stateMu.Lock()
			var wait time.Duration
			manager.credentialBackoff, wait = retryAfter(manager.credentialBackoff, credentialRetry)
			manager.nextCredential = now.Add(wait)
			manager.stateMu.Unlock()
		}
		return
	}
	manager.stateMu.Lock()
	manager.credentialBackoff = 0
	manager.stateMu.Unlock()
	credential, err := linkwire.OpenCredential(sealed, manager.config.Keys.AgreementScalar, linkwire.SealBinding{AccountID: manager.config.Account, LinkID: record.LinkID, NodeID: manager.config.Keys.NodeID})
	if err != nil {
		return
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	current, revision, found, err := manager.config.Store.Load(ctx)
	if err != nil || !found || current.State != linkwire.StateOn || current.LinkID != record.LinkID {
		return
	}
	current.Credential, current.CredentialIssuedAt, current.CredentialExpiresAt = credential, manager.now(), sealed.CredentialExpiresAt
	if current.Unsupported {
		current.Unsupported = false
		slog.Info("Central answers the link's routes again")
	}
	if _, err := manager.config.Store.Save(ctx, revision, current); err != nil {
		slog.Warn("central link credential save failed", "error", err)
	}
	// resumeBackoff isn't reset here: a refusal a resume doesn't cure must
	// not cost a rotation a minute (wantResume starts it over after an
	// hour without refusals).
}

// stop records that Central refused the link for good.
func (manager *Manager) stop(ctx context.Context, record Record) {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	current, revision, found, err := manager.config.Store.Load(ctx)
	if err != nil || !found || current.State != linkwire.StateOn || current.LinkID != record.LinkID {
		return
	}
	current.State, current.Entitlements = linkwire.StateStopped, nil
	if _, err := manager.config.Store.Save(ctx, revision, current); err != nil {
		slog.Warn("central link stop save failed", "error", err)
	}
	manager.stateMu.Lock()
	manager.nextStoppedProbe = manager.config.Clock().Add(duework.Jitter(ProbeAfterNotFound))
	manager.stateMu.Unlock()
}

// probeStopped asks Central, about once an hour, whether it takes a stopped link back: a resume under the link's key.
// A refusal that stopped the link need not be Central's last word (its link row inactive during a migration, an
// edge in front of it answering 403), and nothing else tried again, so push stayed off until a member device turned
// notifications on by hand (NL-5). A link Central really ended keeps being refused and stays stopped.
func (manager *Manager) probeStopped(ctx context.Context, record Record) {
	now := manager.config.Clock()
	manager.stateMu.Lock()
	wait := now.Before(manager.nextStoppedProbe)
	if !wait {
		manager.nextStoppedProbe = now.Add(duework.Jitter(ProbeAfterNotFound))
	}
	manager.stateMu.Unlock()
	if wait {
		return
	}
	sealed, err := manager.config.Client.Credential(ctx, record, true)
	if err != nil {
		return
	}
	credential, err := linkwire.OpenCredential(sealed, manager.config.Keys.AgreementScalar, linkwire.SealBinding{AccountID: manager.config.Account, LinkID: record.LinkID, NodeID: manager.config.Keys.NodeID})
	if err != nil {
		return
	}
	manager.mu.Lock()
	current, revision, found, err := manager.config.Store.Load(ctx)
	if err != nil || !found || current.State != linkwire.StateStopped || current.LinkID != record.LinkID {
		manager.mu.Unlock()
		return
	}
	current.State = linkwire.StateOn
	current.Credential, current.CredentialIssuedAt, current.CredentialExpiresAt = credential, manager.now(), sealed.CredentialExpiresAt
	_, err = manager.config.Store.Save(ctx, revision, current)
	manager.mu.Unlock()
	if err != nil {
		slog.Warn("central link resume save failed", "error", err)
		return
	}
	slog.Info("Central takes the link again; push through it is back on")
	manager.resetSchedules()
	manager.Wake()
}

// refreshEntitlements fetches and verifies the entitlements; a document
// that doesn't verify is ignored and the last good one kept. Nothing gates
// on them on the Node: they are only displayed.
func (manager *Manager) refreshEntitlements(ctx context.Context, record Record, force bool) {
	now := manager.config.Clock()
	manager.stateMu.Lock()
	due := force || manager.entitlementsAt.IsZero() || now.Sub(manager.entitlementsAt) >= EntitlementsRefresh
	wait := !force && now.Before(manager.nextEntitlements)
	manager.stateMu.Unlock()
	if !due || wait {
		return
	}
	document, raw, err := manager.config.Client.Entitlements(ctx, record)
	if err != nil {
		manager.centralAnswered(ctx, record, err)
		manager.stateMu.Lock()
		var wait time.Duration
		manager.entitlementsBackoff, wait = retryAfter(manager.entitlementsBackoff, entitlementsRetry)
		manager.nextEntitlements = now.Add(wait)
		manager.stateMu.Unlock()
		return
	}
	manager.stateMu.Lock()
	manager.entitlementsAt = now
	manager.entitlementsBackoff = 0
	manager.stateMu.Unlock()
	verified, err := manager.verifyCentralDocument(document, record.CentralKey, manager.now())
	if err != nil || !verified {
		slog.Warn("central link entitlements didn't verify; keeping the last good ones")
		return
	}
	entitlements, err := linkwire.DecodeEntitlements(document.Payload)
	if err != nil || entitlements.LinkID != record.LinkID || entitlements.NodeID != manager.config.Keys.NodeID {
		return
	}
	manager.entitlementsChecked(entitlements)
	manager.mu.Lock()
	defer manager.mu.Unlock()
	current, revision, found, err := manager.config.Store.Load(ctx)
	if err != nil || !found || current.State != linkwire.StateOn || current.LinkID != record.LinkID || bytes.Equal(current.Entitlements, raw) {
		return
	}
	current.Entitlements = raw
	if _, err := manager.config.Store.Save(ctx, revision, current); err != nil {
		slog.Warn("central link entitlements save failed", "error", err)
	}
}

// entitlementsChecked notes what the last verified entitlements say about
// push: listing it ends an entitlement refusal.
func (manager *Manager) entitlementsChecked(entitlements linkwire.Entitlements) {
	if !entitlements.Has(linkwire.FeaturePush, manager.config.Clock()) {
		return
	}
	manager.stateMu.Lock()
	manager.notEntitled = false
	manager.stateMu.Unlock()
}

// pass runs one round of the link's upkeep, unless the Node is being
// erased (the fence and the erase journal).
func (manager *Manager) pass(ctx context.Context, force bool) {
	if !manager.enter(ctx) {
		return
	}
	defer manager.config.Gate.Leave()
	manager.passInner(ctx, force)
}

func (manager *Manager) passInner(ctx context.Context, force bool) {
	record, _, found, err := manager.config.Store.Load(ctx)
	if err != nil {
		return
	}
	if !found {
		manager.setRecordDue(time.Time{})
		return
	}
	defer manager.noteRecordDue(ctx)
	switch record.State {
	case linkwire.StateOn:
		manager.refreshCredential(ctx, record)
		if fresh, _, ok, err := manager.config.Store.Load(ctx); err == nil && ok {
			record = fresh
		}
		if record.State != linkwire.StateOn || record.Unsupported {
			// Central has no link routes: only the hourly credential probe
			// above asks it again.
			return
		}
		mode := syncIfChanged
		if force {
			mode = syncNow
		}
		manager.syncRecipients(ctx, record, mode)
		manager.refreshEntitlements(ctx, record, force)
	case linkwire.StateStopped:
		manager.probeStopped(ctx, record)
	case linkwire.StateTurningOff:
		manager.stateMu.Lock()
		wait := manager.config.Clock().Before(manager.nextDelete)
		manager.stateMu.Unlock()
		if !wait || force {
			manager.retryDelete(ctx)
		}
	}
}

// Run keeps the link up until ctx ends: a forced pass at start (the
// recipient list is sent on every start), then a pass on every wake, when the
// earliest retry the last passes scheduled falls due, and at least every
// LoopInterval. A change that needs a pass sooner wakes it: the routes', and
// every trust head this process writes (the recipient generation moves with
// the members), through the trust store's write notifier.
func (manager *Manager) Run(ctx context.Context) {
	<-manager.Start(ctx)
}

// Start is Run on a duework.Task: between passes no goroutine waits (the
// next pass is a timer, a wake a listener). The channel is closed once ctx
// ended and no pass runs.
func (manager *Manager) Start(ctx context.Context) <-chan struct{} {
	forced := true
	task := duework.NewTask(ctx, func(ctx context.Context) time.Time {
		manager.pass(ctx, forced)
		forced = false
		return time.Now().Add(manager.nextWait())
	})
	release := manager.wake.Listen(task.Wake)
	context.AfterFunc(ctx, release)
	task.Start()
	return task.Done()
}

// noteRecordDue records when the stored link next needs a timed pass: a link
// that is on rotates its credential daily (or at its expiry) and refreshes its
// entitlements; a probe of a Central without link routes, and every retry,
// are already in the manager's schedule.
func (manager *Manager) noteRecordDue(ctx context.Context) {
	record, _, found, err := manager.config.Store.Load(ctx)
	if err != nil {
		// Unknown: pass again within the short idle tick.
		manager.setRecordDue(manager.config.Clock().Add(LoopInterval))
		return
	}
	var due time.Time
	if found && record.State == linkwire.StateOn && !record.Unsupported {
		due = record.CredentialIssuedAt.Add(CredentialRotateAfter)
		if record.CredentialExpiresAt.Before(due) {
			due = record.CredentialExpiresAt
		}
		manager.stateMu.Lock()
		entitlements := manager.entitlementsAt
		manager.stateMu.Unlock()
		if !entitlements.IsZero() && entitlements.Add(EntitlementsRefresh).Before(due) {
			due = entitlements.Add(EntitlementsRefresh)
		}
	}
	manager.setRecordDue(due)
}

func (manager *Manager) setRecordDue(at time.Time) {
	manager.stateMu.Lock()
	manager.recordDue = at
	manager.stateMu.Unlock()
}

// nextWait is how long Run waits for a wake: until the earliest scheduled
// retry (a recipient sync, a delete, a credential or resume, entitlements) or
// timed upkeep of the stored link still ahead, at most Config.Idle (jittered;
// LoopInterval when unset) and at least minBackoff.
func (manager *Manager) nextWait() time.Duration {
	now := manager.config.Clock()
	wait := LoopInterval
	if manager.config.Idle > 0 {
		wait = duework.Jitter(manager.config.Idle)
	}
	manager.stateMu.Lock()
	for _, at := range []time.Time{manager.nextSync, manager.nextDelete, manager.nextCredential, manager.nextEntitlements, manager.nextResume, manager.nextStoppedProbe, manager.recordDue} {
		if until := at.Sub(now); at.After(now) && until < wait {
			wait = until
		}
	}
	manager.stateMu.Unlock()
	return max(wait, minBackoff)
}
