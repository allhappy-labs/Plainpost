package provider

import (
	"context"
	"sync"
)

// ChangeWatcher waits for changes on an IMAP connection of its own. It lets a
// mailbox that must hear of new mail at once (INBOX) IDLE while the session's
// own connection syncs or IDLEs on other folders. It issues no other command.
type ChangeWatcher interface {
	ProviderChangeStream
	Close() error
}

// ChangeWatcherOpener is a provider session that can open a ChangeWatcher.
type ChangeWatcherOpener interface {
	OpenChangeWatcher() (ChangeWatcher, error)
}

// changeWatcherRuntime is a session runtime that can open a second runtime of
// the same session for waits only.
type changeWatcherRuntime interface {
	newChangeWatcherRuntime() sessionRuntime
}

func (r *liveRuntime) newChangeWatcherRuntime() sessionRuntime {
	return &liveRuntime{s: r.s, now: r.now, pollInterval: r.pollInterval}
}

// OpenChangeWatcher opens a watcher that shares this session's credential
// (and its Gmail token refresh), so it needs no second session owner, and
// closes with the session. It is unsupported until a login has negotiated
// IDLE: on a polling server a second connection would find nothing sooner.
// The watcher connects on its first wait.
func (s *session) OpenChangeWatcher() (ChangeWatcher, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, NewError(TagClosed, RetryNever, 0, nil)
	}
	opener, ok := s.runtime.(changeWatcherRuntime)
	if !ok || s.capabilities.ChangeMode != ChangeIdle {
		return nil, NewError(TagUnsupported, RetryNever, 0, nil)
	}
	watcher := &sessionWatcher{s: s, runtime: opener.newChangeWatcherRuntime()}
	if s.watchers == nil {
		s.watchers = make(map[*sessionWatcher]struct{})
	}
	s.watchers[watcher] = struct{}{}
	return watcher, nil
}

type sessionWatcher struct {
	s       *session
	runtime sessionRuntime
	once    sync.Once
}

func (watcher *sessionWatcher) WaitForChange(ctx context.Context, request ChangeRequest) (ChangeSignal, error) {
	if err := watcher.s.validateChangeRequest(request); err != nil {
		return ChangeSignal{}, err
	}
	if err := ctx.Err(); err != nil {
		return ChangeSignal{}, NewError(TagUnavailable, RetryNever, 0, err)
	}
	// The session's in-flight count, not its command lane: Close drains the
	// wait before releasing the credential, and the session's own commands
	// do not queue behind it.
	watcher.s.mu.Lock()
	_, open := watcher.s.watchers[watcher]
	if watcher.s.closed || !open {
		watcher.s.mu.Unlock()
		return ChangeSignal{}, NewError(TagClosed, RetryNever, 0, nil)
	}
	watcher.s.inflight.Add(1)
	watcher.s.mu.Unlock()
	defer watcher.s.inflight.Done()
	signal, err := watcher.runtime.WaitForChange(ctx, request)
	// Closing the connection under an IDLE ends it like a deadline would;
	// a closed watcher reports that it closed, not that a poll is due.
	watcher.s.mu.Lock()
	_, open = watcher.s.watchers[watcher]
	watcher.s.mu.Unlock()
	if !open && ctx.Err() == nil {
		return ChangeSignal{}, NewError(TagClosed, RetryNever, 0, nil)
	}
	return signal, err
}

// Close closes the watcher's connection; it is idempotent.
func (watcher *sessionWatcher) Close() error {
	watcher.once.Do(func() {
		watcher.s.mu.Lock()
		delete(watcher.s.watchers, watcher)
		watcher.s.mu.Unlock()
		_ = watcher.runtime.Close()
	})
	return nil
}

var _ ChangeWatcherOpener = (*session)(nil)
