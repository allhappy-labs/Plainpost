package device

import (
	"context"
	"errors"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
)

// idleWait is how long one IDLE lasts before the watch starts over (RFC 2177 asks for under 29 minutes).
const idleWait = 25 * time.Minute

// SetIdle turns the INBOX watch on or off (the Mac writer keeps it on; the iPhone never idles). On, every
// registered account with real-time monitoring on (sync_preferences.real_time_monitoring_enabled, true without a
// row; IMAPIdleSupervisor's rule) gets a watch: its own session that IDLEs on INBOX (or polls a server without
// IDLE) and runs an incremental INBOX pass whenever INBOX changes. Accounts registered later, and a changed
// preference, get theirs from WatchAccounts.
func (e *Engine) SetIdle(on bool) {
	e.mu.Lock()
	e.idleOn = on
	if !on {
		for id, cancel := range e.idle {
			cancel()
			delete(e.idle, id)
		}
	}
	e.mu.Unlock()
	if on {
		e.WatchAccounts()
	}
}

// Resume restarts the watches a Checkpoint stopped (lifecycle foreground).
func (e *Engine) Resume() {
	e.mu.Lock()
	e.journalPaused = false
	e.mu.Unlock()
	e.WatchAccounts()
	e.KickJournal()
}

// WatchAccounts starts a watch for each registered account with real-time monitoring on that has none, and stops
// the watches of accounts no longer registered or with monitoring turned off, when IDLE is on. A preference the
// store can't read leaves that account's watch as it is.
func (e *Engine) WatchAccounts() {
	e.watchMu.Lock() // one reconcile at a time, so an older preference read never lands after a newer one
	defer e.watchMu.Unlock()
	e.mu.Lock()
	on := e.idleOn && !e.closed
	e.mu.Unlock()
	if !on {
		return
	}
	ids := e.cfg.Accounts.IDs()
	wanted := map[string]bool{}
	unknown := map[string]bool{}
	for _, id := range ids {
		monitored, err := e.cfg.Store.RealTimeMonitoring(e.lifetime, id)
		if err != nil {
			e.log("device sync: INBOX watch: " + err.Error())
			unknown[id] = true
			continue
		}
		wanted[id] = monitored
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.idleOn || e.closed {
		return
	}
	keep := map[string]bool{}
	for _, id := range ids {
		if unknown[id] {
			keep[id] = true
			continue
		}
		if !wanted[id] {
			continue
		}
		keep[id] = true
		if _, running := e.idle[id]; running {
			continue
		}
		ctx, cancel := context.WithCancel(e.lifetime)
		e.idle[id] = cancel
		e.passes.add()
		safego.Go("device: INBOX watch", e.fault, func() {
			defer e.passes.done()
			e.watch(ctx, id)
		})
	}
	for id, cancel := range e.idle {
		if !keep[id] {
			cancel()
			delete(e.idle, id)
		}
	}
}

// watch is one account's INBOX watch until ctx ends. It keeps one session across waits, so the provider reports a
// UIDNEXT that moved once, not on every wait; a failure closes it, and the next wait signs in again (with a
// refreshed token when the old one expired). The wait before it opens again starts at IdleRetry and doubles to 5
// minutes over consecutive sessions that failed before their first wait ended; a session that got past it (one
// that worked, then dropped, as servers and networks drop long connections) starts the back-off over (ENG-3).
func (e *Engine) watch(ctx context.Context, accountID string) {
	retry := e.cfg.IdleRetry
	for ctx.Err() == nil {
		// A session that panicked counts as one that never got past its first wait.
		waited := false
		err := e.guard("device: INBOX watch session", func() error {
			var err error
			waited, err = e.watchSession(ctx, accountID)
			return err
		})
		if ctx.Err() != nil || errors.Is(err, accounts.ErrUnknownAccount) {
			return
		}
		if err != nil {
			e.log("device sync: INBOX watch: " + err.Error())
		}
		if waited {
			retry = e.cfg.IdleRetry
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(retry):
		}
		retry = min(retry*2, 5*time.Minute)
	}
}

// watchSession signs in once and waits on INBOX until the session fails or ctx ends, running an incremental INBOX
// pass after every change. waited: at least one wait ended without an error.
func (e *Engine) watchSession(ctx context.Context, accountID string) (waited bool, _ error) {
	account, ok := e.cfg.Accounts.Account(accountID)
	if !ok {
		return false, accounts.ErrUnknownAccount
	}
	var watchErr error
	err := e.cfg.Accounts.WithIMAPCredential(ctx, accountID, func(secret string, xoauth2 bool) *failure.ProviderFailure {
		session, err := e.cfg.OpenSession(ctx, account, secret, xoauth2)
		if err != nil {
			watchErr = err
			return failureOf(err)
		}
		defer session.Close()
		ref := provider.MailboxRef{Logical: logicalMailbox(accountID), Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
		for waits := 0; ctx.Err() == nil; waits++ {
			cursor, found, err := e.cfg.Store.SyncCursor(ctx, accountID, "INBOX")
			if err != nil {
				watchErr = err
				return nil
			}
			if !found || cursor.Cursor == "" {
				// No INBOX pass yet (a new account, or the first start after the store split): a wait needs
				// the cursor a pass leaves, so run one first instead of failing the watch into its backoff.
				if err := e.SyncNow(ctx, Request{AccountID: accountID, Trigger: TriggerChange}); err != nil && ctx.Err() == nil {
					e.log("device sync: INBOX pass before the first watch: " + err.Error())
				}
				if cursor, found, err = e.cfg.Store.SyncCursor(ctx, accountID, "INBOX"); err != nil || !found || cursor.Cursor == "" {
					if err != nil {
						watchErr = err
					} else {
						watchErr = errors.New("device sync: INBOX has no cursor after a pass")
					}
					return nil
				}
			}
			signal, err := session.WaitForChange(ctx, provider.ChangeRequest{Mailbox: ref, Cursor: provider.ProviderCursor(cursor.Cursor), MaximumWait: idleWait})
			if err != nil {
				watchErr = err
				if waits == 0 {
					// A refused first sign-in gets the token retry; a later failure just reopens.
					return failureOf(err)
				}
				return nil
			}
			waited = true
			if signal.Kind == provider.SignalPollDue {
				continue
			}
			// On this session: it is signed in and its wait just ended (DS-P3). A pass that fails here leaves
			// the session to the next wait, which fails in turn when the connection is the cause, and the
			// watch opens again.
			if err := e.syncNow(ctx, Request{AccountID: accountID, Trigger: TriggerChange}, session); err != nil && ctx.Err() == nil {
				e.log("device sync: INBOX pass after a change: " + err.Error())
			}
		}
		return nil
	})
	if watchErr == nil {
		watchErr = err
	}
	return waited, watchErr
}
