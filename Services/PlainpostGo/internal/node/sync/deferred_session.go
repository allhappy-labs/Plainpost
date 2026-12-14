package sync

import (
	"context"
	"errors"
	stdsync "sync"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
)

// deferredSession stands in for a provider session that could not be opened
// when its owner was built (a missing credential, an unreadable secret store,
// a malformed Gmail credential, a missing OAuth client). Its mailbox still gets
// a worker: every provider call first tries to open the real session again and
// returns the open failure while it keeps failing, so the worker records it
// against that mailbox alone. An authentication failure parks the mailbox
// until its credential is replaced; a transient one is retried with backoff.
// Other mailboxes and the runtime start normally.
type deferredSession struct {
	factory ProviderSessionFactory
	config  provider.SessionConfig
	store   secrets.SecretStore
	profile provider.ProviderCapabilities

	mu      stdsync.Mutex
	session provider.ProviderSession
	closed  bool
}

func newDeferredSession(factory ProviderSessionFactory, config provider.SessionConfig, store secrets.SecretStore) *deferredSession {
	return &deferredSession{factory: factory, config: copyRuntimeSessionConfig(config), store: store, profile: provider.ProfileCapabilities(config)}
}

// open returns the real session, opening it on first success. Opens are
// serialized by the session owner's command lane and by mu.
func (deferred *deferredSession) open(ctx context.Context) (provider.ProviderSession, error) {
	deferred.mu.Lock()
	defer deferred.mu.Unlock()
	if deferred.closed {
		return nil, provider.NewError(provider.TagClosed, provider.RetryNever, 0, nil)
	}
	if deferred.session != nil {
		return deferred.session, nil
	}
	session, err := deferred.factory.Open(ctx, deferred.config, secrets.CorePort(deferred.store))
	if err != nil {
		if session != nil {
			_ = session.Close()
		}
		var providerErr *provider.ProviderError
		if !errors.As(err, &providerErr) {
			err = provider.NewError(provider.TagUnavailable, provider.RetrySafe, 0, err)
		}
		return nil, err
	}
	deferred.session = session
	return session, nil
}

// DownloadedBytes forwards the opened session's IMAP download count; it is
// zero until a session opens.
func (deferred *deferredSession) DownloadedBytes() uint64 {
	deferred.mu.Lock()
	session := deferred.session
	deferred.mu.Unlock()
	if counter, ok := session.(interface{ DownloadedBytes() uint64 }); ok {
		return counter.DownloadedBytes()
	}
	return 0
}

func (deferred *deferredSession) DiscoverMailboxes(ctx context.Context) (provider.MailboxCatalog, error) {
	session, err := deferred.open(ctx)
	if err != nil {
		return provider.MailboxCatalog{}, err
	}
	return session.DiscoverMailboxes(ctx)
}

func (deferred *deferredSession) Synchronize(ctx context.Context, request provider.SyncRequest) (provider.SyncPage, error) {
	session, err := deferred.open(ctx)
	if err != nil {
		return provider.SyncPage{}, err
	}
	return session.Synchronize(ctx, request)
}

func (deferred *deferredSession) FetchPart(ctx context.Context, request provider.PartRequest) (provider.FetchedPart, error) {
	session, err := deferred.open(ctx)
	if err != nil {
		return nil, err
	}
	return session.FetchPart(ctx, request)
}

func (deferred *deferredSession) Apply(ctx context.Context, operation provider.Operation) (provider.OperationOutcome, error) {
	session, err := deferred.open(ctx)
	if err != nil {
		return provider.OperationOutcome{}, err
	}
	return session.Apply(ctx, operation)
}

func (deferred *deferredSession) WaitForChange(ctx context.Context, request provider.ChangeRequest) (provider.ChangeSignal, error) {
	session, err := deferred.open(ctx)
	if err != nil {
		return provider.ChangeSignal{}, err
	}
	return session.WaitForChange(ctx, request)
}

// SearchText forwards the provider text search to the real session, opening it
// first. A session without the search answers TagUnsupported.
func (deferred *deferredSession) SearchText(ctx context.Context, request provider.TextSearch) (provider.TextSearchResult, error) {
	session, err := deferred.open(ctx)
	if err != nil {
		return provider.TextSearchResult{}, err
	}
	searcher, ok := session.(provider.TextSearcher)
	if !ok {
		return provider.TextSearchResult{}, provider.NewError(provider.TagUnsupported, provider.RetryNever, 0, nil)
	}
	return searcher.SearchText(ctx, request)
}

var _ provider.TextSearcher = (*deferredSession)(nil)

// OpenChangeWatcher opens a watcher on the real session once it is open.
func (deferred *deferredSession) OpenChangeWatcher() (provider.ChangeWatcher, error) {
	deferred.mu.Lock()
	session, closed := deferred.session, deferred.closed
	deferred.mu.Unlock()
	if closed {
		return nil, provider.NewError(provider.TagClosed, provider.RetryNever, 0, nil)
	}
	opener, ok := session.(provider.ChangeWatcherOpener)
	if !ok {
		return nil, provider.NewError(provider.TagUnsupported, provider.RetryNever, 0, nil)
	}
	return opener.OpenChangeWatcher()
}

// Capabilities are the opened session's, or the conservative profile facts
// until it opens.
func (deferred *deferredSession) Capabilities() provider.ProviderCapabilities {
	deferred.mu.Lock()
	session := deferred.session
	deferred.mu.Unlock()
	if session != nil {
		return session.Capabilities()
	}
	return deferred.profile
}

func (deferred *deferredSession) Close() error {
	deferred.mu.Lock()
	deferred.closed = true
	session := deferred.session
	deferred.session = nil
	deferred.mu.Unlock()
	if session != nil {
		return session.Close()
	}
	return nil
}

var (
	_ provider.ProviderSession     = (*deferredSession)(nil)
	_ provider.ChangeWatcherOpener = (*deferredSession)(nil)
)
