package device

import (
	"context"
	"errors"
	"fmt"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The X-GM-THRID backfill (Spec A phase 5, decision 10): a Direct Gmail account's threads follow Gmail's (the store's
// rule, core/store/sqlite/threading.go), and the rows it cached before the core read X-GM-THRID (an ImportPending
// copy of Swift's mail, rows a Sync Node fallback left) don't have one. The backfill gives it to them:
//   - It is a job of its own per account, in the background, that a pass which isn't an IDLE one starts when the
//     account has none running (kickThreadBackfill). It runs on its own session, as a pass does (Checkpoint stops
//     it, Close waits for it). A Sync Node account never backfills (decision 11), in fallback included, and nor does
//     an account whose backfill finished under its current source generation.
//   - Each synced mailbox, INBOX first: the cached UIDs whose messages still have no provider thread ID, a batch of
//     threadBackfillBatch at a time, one UID FETCH (UID X-GM-THRID) each, then one transaction that stores them and
//     rethreads (SetProviderThreadIDs). The host hears each batch's moves (MailboxChanged).
//   - When every mailbox has been read, the rule over the whole account (FinishThreadBackfill) and the marker.
//   - A batch's transaction and the final regroup hold the account's lock, so they never interleave with a pass's
//     pages or its existing-rows pass (which apply the rule to a snapshot); the FETCHes don't, so a pass (new mail
//     from IDLE, a refresh) waits at most for one batch's write.
//   - It resumes where a cancel or a failure left it: a batch's rows keep what they got, and the next job reads only
//     the rows still without one.
//
// Until a row has its X-GM-THRID it keeps its header ID, and a reply that arrives meanwhile carries its own, so it
// joins the rows its headers name (the rule's fallback onto rows without a provider thread ID): it never leaves its
// conversation while the backfill is pending.

// threadBackfillBatch bounds the UIDs of one backfill FETCH and its transaction (a variable for the tests).
var threadBackfillBatch = 500

// afterThreadBackfillBatch, when set (tests), runs after each committed batch.
var afterThreadBackfillBatch func()

// kickThreadBackfill starts the account's backfill job unless one is running. A Gmail account's job finds out
// whether there is anything to do; any other account has none.
func (e *Engine) kickThreadBackfill(account accounts.Account) {
	config, err := sessionConfig(account)
	if err != nil || config.Provider != provider.ProviderGmail {
		return
	}
	e.mu.Lock()
	if e.closed || e.threadBackfills[account.ID] {
		e.mu.Unlock()
		return
	}
	if e.threadBackfills == nil {
		e.threadBackfills = map[string]bool{}
	}
	e.threadBackfills[account.ID] = true
	e.mu.Unlock()
	finished := func() {
		e.mu.Lock()
		delete(e.threadBackfills, account.ID)
		e.mu.Unlock()
	}
	run, done, err := e.begin(e.lifetime)
	if err != nil {
		finished()
		return
	}
	safego.Go("device: thread backfill", e.fault, func() {
		defer done()
		defer finished()
		if err := e.threadBackfillJob(run, account); err != nil && run.Err() == nil {
			e.log(fmt.Sprintf("device sync: thread backfill: %v", err))
		}
	})
}

// threadBackfillJob is one run of the account's backfill.
func (e *Engine) threadBackfillJob(ctx context.Context, account accounts.Account) error {
	pending, mailboxes, err := e.cfg.Store.ThreadBackfillPending(ctx, account.ID)
	if err != nil || !pending {
		return err
	}
	unread := false
	for _, mailbox := range mailboxes {
		uids, err := e.cfg.Store.ThreadBackfillUIDs(ctx, account.ID, mailbox, 0, 1)
		if err != nil {
			return err
		}
		unread = unread || len(uids) > 0
	}
	if !unread {
		// Every cached row has its X-GM-THRID (an account the core synced from the start): no session needed.
		return e.finishThreadBackfill(ctx, account.ID)
	}
	var jobErr error
	err = e.cfg.Accounts.WithIMAPCredential(ctx, account.ID, func(secret string, xoauth2 bool) *failure.ProviderFailure {
		session, err := e.cfg.OpenSession(ctx, account, secret, xoauth2)
		if err != nil {
			jobErr = err
			return failureOf(err)
		}
		defer session.Close()
		jobErr = e.runThreadBackfill(ctx, session, account.ID, mailboxes)
		return failureOf(jobErr)
	})
	if jobErr == nil {
		jobErr = err
	}
	if errors.Is(jobErr, sqlite.ErrSourceChanged) {
		return nil // the account left Direct sync: it has no backfill any more
	}
	return jobErr
}

func (e *Engine) runThreadBackfill(ctx context.Context, session provider.ProviderSession, accountID string, mailboxes []sqlite.ThreadBackfillMailbox) error {
	fetcher, ok := session.(provider.GmailThreadIDFetcher)
	if !ok || session.Capabilities().Provider != provider.ProviderGmail {
		return nil
	}
	complete := true
	for _, mailbox := range mailboxes {
		read, err := e.backfillMailbox(ctx, fetcher, accountID, mailbox)
		if err != nil {
			return err
		}
		complete = complete && read
	}
	if !complete {
		return nil
	}
	return e.finishThreadBackfill(ctx, accountID)
}

// finishThreadBackfill is the backfill's last step under the account's lock: the rule over the whole account, then
// the marker.
func (e *Engine) finishThreadBackfill(ctx context.Context, accountID string) error {
	release, err := e.accountLane(accountID).acquire(ctx, priorityBackground)
	if err != nil {
		return err
	}
	seq, err := e.cfg.Store.FinishThreadBackfill(ctx, accountID)
	release()
	e.changed(accountID, seq)
	if errors.Is(err, sqlite.ErrSourceChanged) {
		return nil
	}
	return err
}

// backfillMailbox reads one mailbox generation's rows without a provider thread ID. read is false when the mailbox
// changed under it (its UIDVALIDITY): the next pass's sync and the next job take it up again. A mailbox that is gone
// has nothing left to read.
func (e *Engine) backfillMailbox(ctx context.Context, fetcher provider.GmailThreadIDFetcher, accountID string, mailbox sqlite.ThreadBackfillMailbox) (read bool, err error) {
	ref := provider.MailboxRef{Logical: logicalMailbox(accountID), Provider: mail.ProviderMailbox{ID: mailbox.Path, Epoch: 1},
		ExpectedUIDValidity: mailbox.UIDValidity}
	var after uint32
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		uids, err := e.cfg.Store.ThreadBackfillUIDs(ctx, accountID, mailbox, after, min(threadBackfillBatch, provider.MaxGmailThreadIDBatch))
		if err != nil || len(uids) == 0 {
			return err == nil, err
		}
		ids, err := fetcher.FetchGmailThreadIDs(ctx, ref, uids)
		if err != nil {
			var providerErr *provider.ProviderError
			if errors.As(err, &providerErr) {
				switch providerErr.Tag {
				case provider.TagConflict:
					return false, nil
				case provider.TagNotFound:
					return true, nil
				}
			}
			return false, fmt.Errorf("%s: %w", mailbox.Path, err)
		}
		release, err := e.accountLane(accountID).acquire(ctx, priorityBackground)
		if err != nil {
			return false, err
		}
		seq, err := e.cfg.Store.SetProviderThreadIDs(ctx, accountID, mailbox, ids)
		release()
		if err != nil {
			return false, err
		}
		e.changed(accountID, seq)
		after = uids[len(uids)-1]
		if afterThreadBackfillBatch != nil {
			afterThreadBackfillBatch()
		}
	}
}
