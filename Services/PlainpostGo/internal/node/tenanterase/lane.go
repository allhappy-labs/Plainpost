package tenanterase

import (
	"context"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"sync"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// SessionOpener opens one provider session (a *provider.Opener).
type SessionOpener interface {
	Open(ctx context.Context, config provider.SessionConfig, store host.SecretStore) (provider.ProviderSession, error)
}

// sessionViews loads the account's stored provider session configurations
// (the repository's LoadRuntimeProviderMailboxViewsForAccount).
type sessionViews func(ctx context.Context, account identity.AccountID) (map[identity.LogicalMailboxID]provider.SessionConfig, error)

// eraseLane is the erase's own ingest.MailboxLane: the tenant's workers have
// stopped, so it opens one session per logical mailbox from its stored
// import SessionConfig and the tenant's secret store, keeps it for the
// provider phase and closes them all at its end. A session whose work fails
// is closed and dropped (the next use opens a fresh one), and a session that
// cannot be opened is not tried again in the same tick.
type eraseLane struct {
	opener  SessionOpener
	store   secrets.SecretStore
	views   sessionViews
	account identity.AccountID

	mu         sync.Mutex
	configs    map[identity.LogicalMailboxID]provider.SessionConfig
	sessions   map[identity.LogicalMailboxID]provider.ProviderSession
	failedOpen map[identity.LogicalMailboxID]error
	closed     bool
}

func newEraseLane(opener SessionOpener, store secrets.SecretStore, views sessionViews, account identity.AccountID) *eraseLane {
	return &eraseLane{opener: opener, store: store, views: views, account: account, sessions: map[identity.LogicalMailboxID]provider.ProviderSession{}, failedOpen: map[identity.LogicalMailboxID]error{}}
}

// beginTick forgets the last tick's failed opens (and reloads the stored
// configurations), so each tick tries every mailbox once.
func (l *eraseLane) beginTick() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.failedOpen = map[identity.LogicalMailboxID]error{}
	l.configs = nil
}

// run is the lane (ingest.MailboxLane): fn runs on logical's session. When
// no session can be had, fn never runs and the error wraps
// ingest.ErrMailboxUnavailable, so an action waits without using an attempt.
func (l *eraseLane) run(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, fn func(provider.ProviderSession) error) error {
	session, err := l.session(ctx, account, logical)
	if err != nil {
		return fmt.Errorf("%w: %w", ingest.ErrMailboxUnavailable, err)
	}
	if err := fn(session); err != nil {
		l.evict(logical, session, err)
		return err
	}
	return nil
}

// evict closes and drops logical's session, if it is still session. A
// provider that could not be reached is not tried again this tick.
func (l *eraseLane) evict(logical identity.LogicalMailboxID, session provider.ProviderSession, cause error) {
	l.mu.Lock()
	current, ok := l.sessions[logical]
	if ok && current == session {
		delete(l.sessions, logical)
	}
	var providerError *provider.ProviderError
	if errors.As(cause, &providerError) && providerError.Tag == provider.TagUnavailable {
		l.failedOpen[logical] = cause
	}
	l.mu.Unlock()
	if ok && current == session {
		_ = session.Close()
	}
}

func (l *eraseLane) session(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) (provider.ProviderSession, error) {
	if l == nil || account != l.account {
		return nil, errors.New("tenant erase lane: another account")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil, errors.New("tenant erase lane is closed")
	}
	if session, ok := l.sessions[logical]; ok {
		return session, nil
	}
	if err, failed := l.failedOpen[logical]; failed {
		return nil, err
	}
	if l.configs == nil {
		configs, err := l.views(ctx, l.account)
		if err != nil {
			return nil, err
		}
		l.configs = configs
	}
	config, ok := l.configs[logical]
	if !ok {
		return nil, errors.New("tenant erase lane: the mailbox has no session configuration")
	}
	if l.opener == nil || l.store == nil {
		return nil, errors.New("tenant erase lane: no session opener")
	}
	session, err := l.opener.Open(ctx, config, secrets.CorePort(l.store))
	if err != nil {
		l.failedOpen[logical] = err
		return nil, err
	}
	l.sessions[logical] = session
	return session, nil
}

// Close closes every session the lane opened; later runs fail.
func (l *eraseLane) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	sessions := l.sessions
	l.sessions, l.closed = map[identity.LogicalMailboxID]provider.ProviderSession{}, true
	l.mu.Unlock()
	var joined error
	for _, session := range sessions {
		joined = errors.Join(joined, session.Close())
	}
	return joined
}
