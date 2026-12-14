package secrets

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// StateNotices follows migration 0100's secret-state change notices for every
// secret store of a process. The database sends one on commit of every
// change to a tenant's node_secret_key_state row and every update or delete
// of its node_secrets rows, whichever process or tool wrote it, so a store
// may keep its key state (and a write-once secret's sealed envelope) across
// reads while the process follows the notices: each notice invalidates what
// the tenant's stores keep.
//
// A store keeps nothing while the process does not follow (before the
// listen starts, and whenever its connection is lost): it then reads the key
// state in every read's transaction, as without notices. Starting or
// stopping following, and a notice that cannot be read, invalidate every
// tenant: a notice may have been missed.
type StateNotices struct {
	mu        sync.Mutex
	following bool
	// epoch changes whenever every tenant is invalidated.
	epoch uint64
	// tenants counts the notices each tenant had in this epoch.
	tenants map[tenant.ID]uint64
}

// noticeToken is what a store records beside what it keeps: it stays valid
// while the token StateNotices reports for the tenant is unchanged.
type noticeToken struct{ epoch, tenant uint64 }

func NewStateNotices() *StateNotices {
	return &StateNotices{tenants: make(map[tenant.ID]uint64)}
}

// token reports the tenant's current token; false while not following.
func (n *StateNotices) token(id tenant.ID) (noticeToken, bool) {
	if n == nil {
		return noticeToken{}, false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.following {
		return noticeToken{}, false
	}
	return noticeToken{epoch: n.epoch, tenant: n.tenants[id]}, true
}

// Following reports whether the notices are followed.
func (n *StateNotices) Following() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.following
}

// StartFollowing is called once LISTEN took effect: whatever was kept before
// may have missed a notice, so every tenant is invalidated.
func (n *StateNotices) StartFollowing() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.invalidateAllLocked()
	n.following = true
}

// StopFollowing is called when the listen connection is lost.
func (n *StateNotices) StopFollowing() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.invalidateAllLocked()
	n.following = false
}

// Notice applies one payload: a tenant ID. Any other payload (0100 sends
// "*" for a TRUNCATE) invalidates every tenant.
func (n *StateNotices) Notice(payload string) {
	id, err := tenant.ParseID(payload)
	n.mu.Lock()
	defer n.mu.Unlock()
	if err != nil {
		n.invalidateAllLocked()
		return
	}
	n.tenants[id]++
}

func (n *StateNotices) invalidateAllLocked() {
	n.epoch++
	clear(n.tenants)
}

// keyStateFollowMin and keyStateFollowSpread bound how long a store keeps a
// key state (and a write-once envelope, and a passed AdmissionReady) while it
// follows the notices: every change invalidates it at once, so this only
// limits how long anything lives without one. Each keep draws its own life
// in [keyStateFollowMin, keyStateFollowMin+keyStateFollowSpread), so the
// stores of the tenants a process activated together do not all expire, and
// read again, in the same second.
const (
	keyStateFollowMin    = 8 * time.Minute
	keyStateFollowSpread = 4 * time.Minute
)

// keyStateFollowTTL is one keep's life (see keyStateFollowMin).
func keyStateFollowTTL() time.Duration {
	return keyStateFollowMin + rand.N(keyStateFollowSpread)
}

// stateToken is the token of everything this store keeps: the process's
// notices for its tenant and the store's own change counter.
type stateToken struct {
	notices noticeToken
	local   uint64
}

// SetStateNotices makes the store keep its key state and write-once
// envelopes for tenant id while notices are followed. Call it before the
// store is shared. A store without it keeps nothing.
func (s *PostgresSecretStore) SetStateNotices(notices *StateNotices, id tenant.ID) {
	if notices == nil || id.IsZero() {
		return
	}
	s.notices, s.tenant = notices, id
}

// currentToken is the token to record before a read; false when nothing may
// be kept (not following, or a context for another tenant).
func (s *PostgresSecretStore) currentToken(ctx context.Context) (stateToken, bool) {
	if s.notices == nil {
		return stateToken{}, false
	}
	if id, ok := tenant.IDFrom(ctx); !ok || id != s.tenant {
		return stateToken{}, false
	}
	notices, ok := s.notices.token(s.tenant)
	if !ok {
		return stateToken{}, false
	}
	return stateToken{notices: notices, local: s.localChanges.Load()}, true
}

// changed records a change this store made (a key-state change, a secret
// write or delete, a retired key): whatever it kept is dropped. It runs
// after the change committed, so a read that raced it recorded the older
// counter and is not kept.
func (s *PostgresSecretStore) changed() {
	s.localChanges.Add(1)
	s.forgetAdmissionReady()
	s.keptState.Store(nil)
	s.keptMu.Lock()
	clear(s.keptEnvelopes)
	s.keptMu.Unlock()
}

// keptKeyState is a validated key state and the token it was read under.
type keptKeyState struct {
	token stateToken
	st    keyState
	until time.Time
}

// keptEnvelope is a write-once secret's sealed envelope and the token it was
// read under. It holds no plaintext.
type keptEnvelope struct {
	token    stateToken
	envelope envelope
	until    time.Time
}

// validToken reports whether something read under token, and kept until
// until, may still be used.
func (s *PostgresSecretStore) validToken(ctx context.Context, token stateToken, until time.Time) bool {
	current, ok := s.currentToken(ctx)
	return ok && current == token && time.Now().Before(until)
}

// keptState returns the kept key state while it is valid.
func (s *PostgresSecretStore) keptKeyState(ctx context.Context) (keyState, bool) {
	kept := s.keptState.Load()
	if kept == nil || !s.validToken(ctx, kept.token, kept.until) {
		return keyState{}, false
	}
	return kept.st, true
}

// keepKeyState keeps st, validated and read after token was taken.
func (s *PostgresSecretStore) keepKeyState(token stateToken, st keyState, readAt time.Time) {
	if s.localChanges.Load() != token.local {
		return
	}
	s.keptState.Store(&keptKeyState{token: token, st: st, until: readAt.Add(keyStateFollowTTL())})
}

// forgetKeyState drops the kept key state (an envelope it did not accept).
func (s *PostgresSecretStore) forgetKeyState() { s.keptState.Store(nil) }

// acceptsVersion reports whether st lets an envelope sealed at version be
// read: the active version, or the target while rewrapping.
func acceptsVersion(st keyState, version KeyVersion) bool {
	return version == st.active || (st.state == "rewrapping" && version == st.target)
}
