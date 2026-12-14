package device

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	coreidentity "github.com/allhappy-labs/plainpost/services/core/mail/identity"
	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Trigger is why a pass runs.
type Trigger int

// The triggers follow Swift's inbox sync jobs (LocalOperationRuntime, PlainpostTemporalAdapters):
//
//	trigger            Swift job                                 NewMail   flags without CONDSTORE
//	TriggerRefresh     manual (scope recent)                     no        every pass (reconcileRemoteState)
//	TriggerChange      realTimeSignal from IDLE (incremental)    yes       paced (Swift: never)
//	TriggerBackground  realTimeSignal from the periodic monitor  yes       paced (Swift: never)
//	                   or a BGTask (incremental)
//
// Swift raises an alert only from an incremental-scope sync (IncomingNotificationDisposition.forSync); a manual
// refresh only establishes the watermark. "Paced" is the provider's verifyIntervalWithoutModSeq: Swift's
// real-time passes never re-read flags, so a paced sweep is more than they did, and less than a refresh.
const (
	// TriggerRefresh: the user asked (launch, foreground, pull to refresh). Mailboxes reconcile: new mail, every
	// flag and expunges. It raises no NewMail.
	TriggerRefresh Trigger = iota
	// TriggerChange: IDLE saw INBOX change. Only INBOX, incremental: new mail and flag changes. New Inbox mail
	// inside the alert window raises NewMail.
	TriggerChange
	// TriggerBackground: a pass the host runs on its own (the foreground monitor's period, an iPhone BGTask).
	// Mailboxes reconcile as a refresh does, with the flag sweep paced, and new Inbox mail raises NewMail.
	TriggerBackground
)

// Request is one pass.
type Request struct {
	// AccountID: one account; "" syncs every registered account.
	AccountID string
	Trigger   Trigger
	// Historical reads the mail below the floor: Mailbox's ("" = every synced mailbox) whole history.
	Historical bool
	Mailbox    string
	// Mailboxes, when set, are the mailboxes a refresh syncs instead of the account's selection.
	Mailboxes []string
	// background runs the pass at background priority whatever its trigger (the engine's continuation, lane.go).
	background bool
}

// SyncNow runs one pass (Request) and returns when it ends. Accounts sync one after another; each account's passes
// take turns in its lane, the user's first (lane.go). The first account error is returned after every account has
// had its pass; a failure the engine retries quietly is a *RetryingError (health.go).
func (e *Engine) SyncNow(ctx context.Context, request Request) error {
	return e.syncNow(ctx, request, nil)
}

// syncNow is SyncNow, on session when one is given: the INBOX watch's own session, for the pass after the change
// it just saw (DS-P3). Each IDLE wake used to open a second connection and sign in again for that pass, ten
// commands to read one new message, beside the watch's session waiting to be used.
func (e *Engine) syncNow(ctx context.Context, request Request, session provider.ProviderSession) error {
	run, done, err := e.begin(ctx)
	if err != nil {
		return err
	}
	defer done()
	ids := []string{request.AccountID}
	if request.AccountID == "" {
		ids = e.cfg.Accounts.IDs()
	}
	var first error
	for _, id := range ids {
		if err := e.syncAccount(run, id, request, session); err != nil {
			if run.Err() != nil {
				if cause := context.Cause(run); cause != nil && !errors.Is(cause, context.Canceled) {
					return cause
				}
				return run.Err()
			}
			// A failure to show wins over one the engine retries quietly.
			var retrying *RetryingError
			if first == nil || (errors.As(first, &retrying) && !errors.As(err, &retrying)) {
				first = err
			}
			continue
		}
		// P4-d2: the rule moves and seen pushes this pass recorded go to the mutation journal.
		e.afterPass(run, id)
	}
	return first
}

// RunFor is a background window (a BGTask): every account's pass, ended at the deadline. Pages committed before it
// stay; the next pass continues from their cursors.
func (e *Engine) RunFor(ctx context.Context, deadline time.Time) error {
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	err := e.SyncNow(ctx, Request{Trigger: TriggerBackground})
	if errors.Is(err, context.DeadlineExceeded) || ctx.Err() == context.DeadlineExceeded {
		return nil
	}
	return err
}

func (e *Engine) syncAccount(ctx context.Context, accountID string, request Request, shared provider.ProviderSession) error {
	account, ok := e.cfg.Accounts.Account(accountID)
	if !ok {
		return accounts.ErrUnknownAccount
	}
	pass := &passLane{lane: e.accountLane(accountID), priority: requestPriority(request)}
	release, err := pass.lane.acquire(ctx, pass.priority)
	if err != nil {
		return err
	}
	pass.release = release
	defer func() { pass.release() }()
	if _, ok := e.cfg.Accounts.Account(accountID); !ok {
		return accounts.ErrUnknownAccount // removed while this pass waited for the lane
	}
	e.remember(accountID)
	// The stored rows the core didn't thread by the account's rule (an ImportPending copy, legacy threads) get it first,
	// once per rule version, not again on a source switch (Spec A phase 5, decision 10; phase 6, decision 12). This runs only for an
	// account the device syncs itself (Direct, or Node-backed in fallback); an account in Node mode gets the same pass
	// from the Node mirror (core/store/sqlite, ensureThreadPass).
	if seq, err := e.cfg.Store.ThreadStoredMail(ctx, accountID); err != nil && !errors.Is(err, sqlite.ErrSourceChanged) {
		state := SyncState{AccountID: accountID, Phase: "failed", Error: err.Error()}
		if ctx.Err() != nil {
			state.Phase, state.Error = "stopped", ""
		}
		e.emitState(state)
		return err
	} else if seq > 0 && e.cfg.Events.MailboxChanged != nil {
		e.cfg.Events.MailboxChanged(accountID, "", seq)
	}
	var passErr error
	if shared != nil {
		// The caller's session, already signed in (the INBOX watch's, DS-P3): no connection of the pass's own.
		passErr = e.runPass(ctx, shared, account, request, pass)
	} else {
		e.emitState(SyncState{AccountID: accountID, Phase: "connecting"})
		err = e.cfg.Accounts.WithIMAPCredential(ctx, accountID, func(secret string, xoauth2 bool) *failure.ProviderFailure {
			session, err := e.cfg.OpenSession(ctx, account, secret, xoauth2)
			if err != nil {
				passErr = err
				return failureOf(err)
			}
			defer session.Close()
			passErr = e.runPass(ctx, session, account, request, pass)
			return failureOf(passErr)
		})
		if passErr == nil {
			passErr = err
		}
	}
	if pass.held() {
		e.setActivity(ctx, accountID, nil)
	}
	if errors.Is(passErr, sqlite.ErrSourceChanged) {
		// The account left Direct sync (it joined its Sync Node) during the pass: nothing more is written for it, and
		// its sync health is the Node's now.
		e.ForgetAccount(accountID)
		e.emitState(SyncState{AccountID: accountID, Phase: "stopped"})
		return nil
	}
	// The user pass's deferred work continues in the background, whatever this pass's outcome.
	defer func() { e.continueInBackground(accountID, pass.deferred) }()
	if passErr != nil {
		state := SyncState{AccountID: accountID, Phase: "failed", Error: passErr.Error()}
		if ctx.Err() != nil {
			state.Phase, state.Error = "stopped", ""
		}
		e.emitState(state)
		return e.recordOutcome(ctx, account, passErr)
	}
	_ = e.recordOutcome(ctx, account, nil)
	if e.cfg.FollowUps != nil {
		// A reply this pass stored completes its follow-up now, so the alert scheduled for its time is withdrawn.
		e.cfg.FollowUps(ctx, accountID)
	}
	e.emitState(SyncState{AccountID: accountID, Phase: "done"})
	if request.Trigger != TriggerChange {
		e.kickThreadBackfill(account) // thread_backfill.go: a Gmail account's X-GM-THRID backfill, in the background
	}
	return nil
}

// failureOf is a pass error as the credential retry reads it: a refused login is AuthFailed (refresh and retry
// once), anything else ends the pass.
func failureOf(err error) *failure.ProviderFailure {
	if err == nil {
		return nil
	}
	var providerErr *provider.ProviderError
	if errors.As(err, &providerErr) && providerErr.Tag == provider.TagAuthentication {
		return &failure.ProviderFailure{Kind: failure.AuthFailed, Phase: failure.PhaseAuth}
	}
	return &failure.ProviderFailure{Kind: failure.Rejected, Phase: failure.PhaseData}
}

// runPass is IMAPSyncService.syncInbox on one session: list and cache the mailboxes, then sync each selected one,
// INBOX first. A mailbox that fails doesn't stop the others (its error is the pass's, after them). A background pass
// yields its lane to a waiting user pass at each mailbox and page boundary, then goes on (lane.go).
func (e *Engine) runPass(ctx context.Context, session provider.ProviderSession, account accounts.Account, request Request, pass *passLane) error {
	// A user pass that came while this background one signed in goes first.
	if pass.shouldYield() {
		if err := pass.yield(ctx); err != nil {
			return err
		}
	}
	// A pass after an INBOX change reads only INBOX: it takes the folders from the last pass that listed them
	// instead of listing them again for every new message (DS-P3). With none cached yet it lists them.
	var rows []store.SyncMailbox
	var listed []string
	if request.Trigger == TriggerChange {
		cached, err := e.cfg.Store.CachedMailboxes(ctx, account.ID)
		if err != nil {
			return err
		}
		for _, mailbox := range cached {
			row := store.SyncMailbox{AccountID: account.ID, Name: mailbox.Name, Path: mailbox.Path, Selectable: mailbox.Selectable}
			if mailbox.SpecialUse != "" {
				use := mailbox.SpecialUse
				row.SpecialUse = &use
			}
			rows = append(rows, row)
			listed = append(listed, mailbox.Path)
		}
	}
	if len(rows) == 0 {
		catalog, err := session.DiscoverMailboxes(ctx)
		if err != nil {
			return err
		}
		rows = mailboxRows(account.ID, catalog)
		changed, err := e.cfg.Store.CacheMailboxes(ctx, rows)
		if err != nil {
			return err
		}
		// Folders the server no longer lists leave the cache with their mail (DS-5).
		cached := make([]string, 0, len(rows))
		for _, row := range rows {
			cached = append(cached, row.Path)
		}
		pruned, erased, err := e.cfg.Store.PruneUnlistedMailboxes(ctx, account.ID, cached)
		if err != nil {
			return err
		}
		e.messagesErased(ctx, account.ID, erased)
		if (changed || pruned) && e.cfg.Events.MailboxChanged != nil {
			e.cfg.Events.MailboxChanged(account.ID, "", 0)
		}
		listed = listedPaths(catalog)
	}
	downloadComplete, recentLimit, err := e.cfg.Store.SyncPreferences(ctx, account.ID)
	if err != nil {
		return err
	}
	keepDays, err := e.cfg.Store.SyncKeepDays(ctx, account.ID)
	if err != nil {
		return err
	}
	preferences, err := e.cfg.Store.MailboxSyncPreferences(ctx, account.ID)
	if err != nil {
		return err
	}
	modes := mailboxModes(rows, preferences)
	var paths []string
	switch {
	case request.Trigger == TriggerChange:
		paths = []string{inboxPath(rows)}
	case request.Historical && request.Mailbox != "":
		paths = []string{request.Mailbox}
	case len(request.Mailboxes) > 0:
		paths = request.Mailboxes
	default:
		paths = selectedPaths(modes)
	}
	junk, err := e.cfg.Store.HasJunkMailbox(ctx, account.ID)
	if err != nil {
		return err
	}
	names := map[string]string{}
	for _, row := range rows {
		names[row.Path] = row.Name
	}
	inbox := inboxPath(rows)
	var first error
	var synced []string
	for _, mailboxPath := range paths {
		complete := downloadComplete || modes[mailboxPath] == "complete"
		component := coreidentity.MailboxComponent(mailboxPath, listed)
		target := mailboxTarget{path: mailboxPath, name: names[mailboxPath], component: component, inbox: mailboxPath == inbox}
		for {
			if pass.shouldYield() {
				e.setActivity(ctx, account.ID, nil)
				if err := pass.yield(ctx); err != nil {
					return err
				}
			}
			err := e.syncMailbox(ctx, session, account, target, request, recentLimit, keepDays, complete, junk, pass)
			if errors.Is(err, errYield) {
				continue // the user pass ran; this mailbox goes on from its cursor
			}
			if err == nil {
				synced = append(synced, mailboxPath)
			}
			if err != nil {
				if ctx.Err() != nil {
					return err
				}
				if mailboxSkipped(err) {
					// A mailbox deleted since the listing (the next listing drops it), or one the server won't let this
					// account open: that mailbox's problem, not the account's.
					e.log(fmt.Sprintf("device sync: %s skipped: %v", mailboxPath, err))
					break
				}
				if first == nil {
					first = fmt.Errorf("%s: %w", mailboxPath, err)
				}
				if sessionLost(err) {
					return first // the connection is gone: the next pass signs in again
				}
			}
			break
		}
	}
	e.recordUnseen(ctx, session, account, synced)
	return first
}

// mailboxTarget is one mailbox a pass syncs.
type mailboxTarget struct {
	path, name, component string
	inbox                 bool
}

// mailboxSkipped: the provider no longer has the mailbox, or refuses this account that one mailbox (a SELECT's
// NOPERM or AUTHORIZATIONFAILED; a refused sign-in fails the session before any mailbox).
func mailboxSkipped(err error) bool {
	var providerErr *provider.ProviderError
	return errors.As(err, &providerErr) && (providerErr.Tag == provider.TagNotFound || providerErr.Tag == provider.TagPermission)
}

// sessionLost: the session can't go on (signed out, closed, unreachable).
func sessionLost(err error) bool {
	var providerErr *provider.ProviderError
	if !errors.As(err, &providerErr) {
		return false
	}
	switch providerErr.Tag {
	case provider.TagAuthentication, provider.TagClosed, provider.TagUnavailable, provider.TagTLS:
		return true
	}
	return false
}

// syncMailbox pages one mailbox until the provider has nothing more: a first sync reads the newest recentLimit
// messages (all of them when complete), later passes read what changed, and a historical sync reads what the
// floor left.
//
// The target's component is the path's ID component among the listed mailboxes (identity.MailboxComponent): the
// local ID of a message without a Message-ID uses it, so two colliding folders' messages stay apart.
//
// A user pass (lane.go) reads no history below the floor, and reads one page of another mailbox's first download;
// it defers the rest to the background continuation (pass.deferMailbox). A background pass ends at a page boundary
// with errYield when a user pass waits.
func (e *Engine) syncMailbox(ctx context.Context, session provider.ProviderSession, account accounts.Account, target mailboxTarget, request Request, recentLimit int, keepDays *int, complete, junk bool, pass *passLane) error {
	mailboxPath, component := target.path, target.component
	ref := provider.MailboxRef{Logical: logicalMailbox(account.ID), Provider: mail.ProviderMailbox{ID: mailboxPath, Epoch: 1}}
	cursor, have, err := e.cfg.Store.SyncCursor(ctx, account.ID, mailboxPath)
	if err != nil {
		return err
	}
	// unfinished: a steady cursor at floor 0 whose history isn't complete. This build never stores one (a historical
	// sync keeps the recent window's floor until the history is in, a baseline that reads to the bottom completes the
	// history), so it is a history download an older build left half done, or a cursor from before HistoryComplete
	// existed. Any reconcile of it reads every message it lacks, so it is read as a historical sync, which ends with
	// the history complete; a user pass leaves it to the continuation, INBOX included.
	unfinished := have && cursor.Cursor != "" && !cursor.Baseline && cursor.Floor == 0 && !cursor.HistoryComplete
	historical := request.Historical || (complete && have && cursor.Floor > 0 && !cursor.HistoryComplete) || unfinished
	// widenWindow: Keep on this device (keepDays) grew beyond what this mailbox generation already synced.
	widenWindow := false
	if !complete && !historical && keepDays != nil && *keepDays > 0 && have && cursor.Cursor != "" && !cursor.Baseline && cursor.Floor > 0 && !cursor.HistoryComplete {
		recordedDays, err := e.cfg.Store.DirectWindowDays(ctx, account.ID, mailboxPath, cursor.UIDValidity)
		if err != nil {
			return err
		}
		if *keepDays > recordedDays {
			widenWindow = true
		}
	}
	user := pass.priority == priorityUser && !request.Historical
	if user && unfinished {
		pass.deferMailbox(mailboxPath)
		return nil
	}
	if user && (historical || widenWindow) {
		// The user's pass checks the recent window; history and window widening run in the continuation.
		historical = false
		widenWindow = false
		pass.deferMailbox(mailboxPath)
	}
	complete = complete || request.Historical
	// pageBudget: a user pass reads one page of another mailbox's first download and leaves the rest (0: no limit).
	pageBudget := 0
	if user && !target.inbox && (!have || cursor.Cursor == "" || cursor.Baseline) {
		pageBudget = 1
	}
	activity := &sqlite.SyncActivityRecord{MailboxPath: mailboxPath, MailboxName: target.name, Kind: "checking",
		StartedAt: unixSeconds(e.cfg.Now())}
	switch {
	case historical:
		activity.Kind = "history"
	case !have || cursor.Cursor == "" || cursor.Baseline:
		activity.Kind = "downloading"
	}
	e.setActivity(ctx, account.ID, activity)
	pages := 0
	// floor is what the requests read down to: 0 for a historical sync. The cursor keeps the recent window's floor
	// until the history is in, so a user pass meanwhile (which reads down to the stored floor) never reads history.
	floor := cursor.Floor
	if historical && have && !cursor.Baseline {
		floor = 0
	}
	phase := "recent-import"
	if complete || historical {
		phase = "backfill"
	}
	var generation store.MailboxGeneration
	recorded := false
	resets := 0
	// reconcileNow: an incremental page found the mailbox lost messages; the next page compares the membership.
	reconcileNow := false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		syncRequest := provider.SyncRequest{Mailbox: ref, PageSize: e.cfg.PageSize}
		baseline := !have || cursor.Cursor == "" || cursor.Baseline
		switch {
		case baseline:
			syncRequest.Mode = provider.SyncBaseline
			if have {
				syncRequest.Cursor = provider.ProviderCursor(cursor.Cursor)
			} else if !complete {
				if keepDays != nil && *keepDays > 0 {
					cutoff := e.cfg.Now().UTC().AddDate(0, 0, -*keepDays)
					syncRequest.Since = &cutoff
				} else {
					syncRequest.Newest = uint32(recentLimit)
				}
			}
		case request.Trigger == TriggerChange && !historical && !reconcileNow:
			syncRequest.Mode = provider.SyncIncremental
			syncRequest.Cursor = provider.ProviderCursor(cursor.Cursor)
			syncRequest.Floor = floor
		default:
			syncRequest.Mode = provider.SyncReconcile
			syncRequest.Cursor = provider.ProviderCursor(cursor.Cursor)
			syncRequest.Floor = floor
			syncRequest.CompareMembership = historical
			syncRequest.SweepFlags = request.Trigger == TriggerRefresh
			validity := cursor.UIDValidity
			syncRequest.Membership = func(ctx context.Context) ([]string, error) {
				return e.cfg.Store.MembershipUIDs(ctx, account.ID, mailboxPath, validity)
			}
		}
		var page provider.SyncPage
		err := e.guard("device sync: synchronize", func() (err error) {
			page, err = session.Synchronize(ctx, syncRequest)
			return err
		})
		if err != nil {
			return err
		}
		if !recorded || page.EpochReset {
			var erased []string
			generation, erased, err = e.cfg.Store.RecordMailboxGeneration(ctx, account.ID, mailboxPath, page.ObservedUIDValidity)
			if err != nil {
				return err
			}
			e.messagesErased(ctx, account.ID, erased)
			recorded = true
		}
		if page.EpochReset {
			// UIDVALIDITY changed: the generation's memberships and cursor are gone; start a first sync.
			if resets++; resets > 1 {
				return errors.New("UIDVALIDITY changed again during the pass")
			}
			// A mailbox whose whole history the device held gets its whole history again. Restarting it at the
			// recent window left everything older soft-deleted for good, mail the user had loaded on purpose
			// and starred mail included (DS-8). The old floor is a UID of the old generation: it says nothing
			// about the new one, so a mailbox that was only ever a window starts as a window again.
			complete = complete || (have && cursor.HistoryComplete)
			have, cursor, floor = false, store.MailboxSyncCursor{}, 0
			continue
		}
		next := store.MailboxSyncCursor{UIDValidity: page.ObservedUIDValidity, Cursor: string(page.NextCursor),
			Floor: cursor.Floor, HistoryComplete: cursor.HistoryComplete, Baseline: baseline && page.HasMore}
		if baseline && !have {
			next.Floor = page.Floor
		}
		if historical && !page.HasMore {
			next.Floor, next.HistoryComplete = 0, true
		}
		if baseline && !page.HasMore && next.Floor == 0 {
			// A baseline that read the mailbox to its bottom (no floor: a complete mailbox, or fewer messages than the
			// window) has its whole history: the carried-orphan sweep counts the mailbox covered (orphans.go).
			next.HistoryComplete = true
		}
		commit, calendarMessages, err := e.pageCommit(ctx, session, account, mailboxPath, component, page)
		if err != nil {
			return err
		}
		commit.Cursor = next
		commit.Phase = phase
		commit.Remaining = int(page.Remaining)
		commit.Complete = !page.HasMore
		commit.BaselineComplete = !page.HasMore
		if !baseline && generation == store.GenerationUnchanged && request.Trigger != TriggerRefresh && !historical {
			commit.Notification = store.NotifyCandidate
		}
		commit.AlertWindow = e.cfg.AlertWindow.Seconds()
		commit.Now = unixSeconds(e.cfg.Now())
		// CR-9: the rules are the core's own (core_mail_rules), and where they run is the routing table's: a Node's
		// account (in fallback too) records nothing here, so its Node's rules never run twice; its alert is silenced
		// the same (rules.NewMailEffects).
		ruleList, err := e.cfg.Store.SyncRules(ctx, account.ID)
		if err != nil {
			return err
		}
		routing, _ := e.cfg.Store.MailRuleRoute(ctx, account.ID, rules.PassNewMail)
		for _, rule := range ruleList {
			commit.Rules = append(commit.Rules, store.RuleDefinition{ID: rule.ID, LabelIDs: rule.LabelIDs})
		}
		commit.RulesApply = len(commit.Rules) > 0
		commit.JunkAvailable = junk
		result, err := e.cfg.Store.CommitSyncPage(ctx, commit, func(message store.IncomingMessage) (ruled store.RuleOutcome) {
			// A rule that panics on one message leaves that message unruled (and reports the fault) instead of
			// ending the page's transaction mid-way.
			_ = e.guard("device sync: rules", func() error {
				outcome := rules.Evaluate(ruleMessage(message), account.ID, ruleList)
				effects := rules.NewMailEffects(routing, outcome)
				ruled = store.RuleOutcome{Silence: effects.Suppress}
				if effects.Apply {
					ruled.MatchedRuleIDs = outcome.MatchedRuleIDs
					for _, action := range effects.Record {
						ruled.Actions = append(ruled.Actions, string(action))
					}
				}
				return nil
			})
			return ruled
		})
		if err != nil {
			return err
		}
		// P7-i1: the calendar hears what the page imported and erased, after the commit (its store reads the mail
		// file's present messages).
		e.messagesErased(ctx, account.ID, result.SoftDeleted)
		if e.cfg.CalendarParts != nil && len(calendarMessages) > 0 {
			e.cfg.CalendarParts(ctx, account.ID, calendarMessages)
		}
		if result.LastSeq > 0 && e.cfg.Events.MailboxChanged != nil {
			e.cfg.Events.MailboxChanged(account.ID, mailboxPath, result.LastSeq)
		}
		if len(result.NewMail) > 0 && e.cfg.Events.NewMail != nil {
			e.cfg.Events.NewMail(account.ID, result.NewMail, result.Suppressed)
		}
		e.emitState(SyncState{AccountID: account.ID, Mailbox: mailboxPath, Phase: "syncing", Completed: len(commit.Messages),
			Total: len(commit.Messages) + int(page.Remaining)})
		if !page.HasMore {
			if baseline && keepDays != nil && *keepDays > 0 && !complete {
				if err := e.cfg.Store.SetDirectWindowDays(ctx, account.ID, mailboxPath, next.UIDValidity, *keepDays); err != nil {
					return err
				}
			}
			if page.ReconcileNeeded && !reconcileNow {
				// An IDLE wake reads new mail only. This one saw that something left the mailbox (archived or
				// deleted by another client): the removal is read now, not at the next refresh (DS-6).
				reconcileNow = true
				cursor, have = next, true
				if !historical {
					floor = cursor.Floor
				}
				continue
			}
			if widenWindow && keepDays != nil && *keepDays > 0 && next.Floor > 0 && !next.HistoryComplete {
				return e.widenMailboxWindow(ctx, session, account, target, next, *keepDays, pass)
			}
			return nil
		}
		cursor, have = next, true
		if !historical {
			floor = cursor.Floor
		}
		if pages++; pageBudget > 0 && pages >= pageBudget {
			pass.deferMailbox(mailboxPath)
			return nil
		}
		if pass.shouldYield() {
			return errYield
		}
	}
}

// widenMailboxWindow backfills older mail below cursor.Floor down to now - keepDays when the user widens
// Keep on this device on a Direct mailbox. Commits pages without notifications or rules, lowers cursor.Floor
// cleanly, yields to user passes between pages, and records keepDays once the cutoff is reached.
func (e *Engine) widenMailboxWindow(ctx context.Context, session provider.ProviderSession, account accounts.Account,
	target mailboxTarget, cursor store.MailboxSyncCursor, keepDays int, pass *passLane) error {
	cutoff := e.cfg.Now().UTC().AddDate(0, 0, -keepDays)
	ref := provider.MailboxRef{Logical: logicalMailbox(account.ID), Provider: mail.ProviderMailbox{ID: target.path, Epoch: 1}}
	e.setActivity(ctx, account.ID, &sqlite.SyncActivityRecord{
		MailboxPath: target.path, MailboxName: target.name, Kind: "history", StartedAt: unixSeconds(e.cfg.Now()),
	})
	for cursor.Floor > 0 && !cursor.HistoryComplete {
		if err := ctx.Err(); err != nil {
			return err
		}
		if pass.shouldYield() {
			return errYield
		}
		request := provider.SyncRequest{
			Mailbox:  ref,
			Mode:     provider.SyncOlder,
			Cursor:   provider.ProviderCursor(cursor.Cursor),
			Floor:    cursor.Floor,
			PageSize: e.cfg.PageSize,
			Since:    &cutoff,
			Membership: func(ctx context.Context) ([]string, error) {
				return e.cfg.Store.MembershipUIDs(ctx, account.ID, target.path, cursor.UIDValidity)
			},
		}
		var page provider.SyncPage
		err := e.guard("device sync: widen window", func() (err error) {
			page, err = session.Synchronize(ctx, request)
			return err
		})
		if err != nil {
			return err
		}
		if page.EpochReset || page.ObservedUIDValidity != cursor.UIDValidity {
			return nil
		}
		if len(page.Changes) > 0 || page.Floor != cursor.Floor {
			commit, calendarMessages, err := e.pageCommit(ctx, session, account, target.path, target.component, page)
			if err != nil {
				return err
			}
			next := store.MailboxSyncCursor{
				UIDValidity:     cursor.UIDValidity,
				Cursor:          cursor.Cursor,
				Floor:           page.Floor,
				HistoryComplete: page.Floor == 0,
			}
			commit.Cursor = next
			commit.Older = &store.OlderPage{WindowFloor: next.Floor, WidenWindow: true}
			commit.Notification = store.NotifyNever
			commit.AlertWindow = e.cfg.AlertWindow.Seconds()
			commit.Now = unixSeconds(e.cfg.Now())
			result, err := e.cfg.Store.CommitSyncPage(ctx, commit, nil)
			if err != nil {
				return err
			}
			e.messagesErased(ctx, account.ID, result.SoftDeleted)
			if e.cfg.CalendarParts != nil && len(calendarMessages) > 0 {
				e.cfg.CalendarParts(ctx, account.ID, calendarMessages)
			}
			if result.LastSeq > 0 && e.cfg.Events.MailboxChanged != nil {
				e.cfg.Events.MailboxChanged(account.ID, target.path, result.LastSeq)
			}
			cursor = next
		}
		if !page.HasMore {
			break
		}
	}
	return e.cfg.Store.SetDirectWindowDays(ctx, account.ID, target.path, cursor.UIDValidity, keepDays)
}

// pageCommit turns a provider page into the store's writes: each upsert as Swift imports it (a verification mail is
// deleted on the server instead, as Swift does), each metadata change as flags, each expunge.
//
// With a calendar-parts hook (Config.CalendarParts) it also answers each imported message's calendar leaves, their
// payloads fetched on this connection (calendarLeaves).
func (e *Engine) pageCommit(ctx context.Context, session provider.ProviderSession, account accounts.Account, mailboxPath, component string, page provider.SyncPage) (store.SyncPageCommit, []CalendarPartsMessage, error) {
	commit := store.SyncPageCommit{AccountID: account.ID, MailboxPath: mailboxPath, UIDValidity: page.ObservedUIDValidity}
	var calendarMessages []CalendarPartsMessage
	for _, change := range page.Changes {
		uid, err := strconv.ParseUint(change.Ref.RawID, 10, 32)
		if err != nil {
			continue
		}
		switch change.Kind {
		case provider.ChangeUpsert:
			if change.Message == nil {
				continue
			}
			// Each message imports under its own guard (ENG-5): a panic fails the page, so its cursor stays; the same
			// message panicking poisonAfter times in a row is skipped (the cursor remembers it), so it can't hold the
			// mailbox, or crash-loop the app, for good.
			var imported upsertImport
			err := e.guard("device sync: import message", func() (err error) {
				imported, err = e.importUpsert(ctx, session, account, mailboxPath, component, page, change, uint32(uid))
				return err
			})
			if panicErr, contained := safego.As(err); contained {
				if !e.poisoned(account.ID, mailboxPath, page.ObservedUIDValidity, uint32(uid)) {
					return store.SyncPageCommit{}, nil, err
				}
				e.log(fmt.Sprintf("device sync: skipped UID %d in %s after %d panics in a row: %v", uid, mailboxPath, poisonAfter, panicErr))
				commit.Skipped = append(commit.Skipped, uint32(uid))
				continue
			}
			if err != nil {
				return store.SyncPageCommit{}, nil, err
			}
			e.clearPoison(account.ID, mailboxPath, page.ObservedUIDValidity, uint32(uid))
			if imported.skipped {
				// Until an expunge removes it, the cursor remembers it: a membership check reads it again otherwise.
				commit.Skipped = append(commit.Skipped, uint32(uid))
				continue
			}
			commit.Messages = append(commit.Messages, imported.message)
			if imported.calendar != nil {
				calendarMessages = append(calendarMessages, *imported.calendar)
			}
		case provider.ChangeMetadata:
			commit.Flags = append(commit.Flags, store.FlagUpdate{UID: uint32(uid), Flags: flagStrings(change.Flags, change.Labels)})
		case provider.ChangeMembershipRemoved:
			commit.Removed = append(commit.Removed, uint32(uid))
		}
	}
	return commit, calendarMessages, nil
}

// upsertImport is one upserted message as a page commits it: the row and its calendar leaves, or skipped (a
// verification mail).
type upsertImport struct {
	message  store.IncomingMessage
	calendar *CalendarPartsMessage
	skipped  bool
}

// importUpsert is pageCommit's import of one upserted message.
func (e *Engine) importUpsert(ctx context.Context, session provider.ProviderSession, account accounts.Account, mailboxPath, component string, page provider.SyncPage, change provider.ProviderMessageChange, uid uint32) (upsertImport, error) {
	if isVerification(change.Message, account.Email) {
		ref := change.Ref
		ref.Mailbox.ExpectedUIDValidity = page.ObservedUIDValidity
		// Swift marks it \Deleted and expunges that UID. The provider's delete moves to a configured
		// Trash, which a device session has none of, so it is marked \Deleted: every client hides it,
		// and the next expunge (any client's) removes it.
		_, err := session.Apply(ctx, provider.Operation{ID: "verification-" + change.Ref.RawID, Kind: provider.OperationSetFlags,
			SetFlags: &provider.SetFlagsOperation{Ref: ref, Add: []provider.MessageFlag{provider.FlagDeleted}}})
		if err != nil {
			e.log(fmt.Sprintf("device sync: deleting a verification mail failed: %v", err))
		}
		return upsertImport{skipped: true}, nil
	}
	message := incomingMessage(account.ID, mailboxPath, component, page.ObservedUIDValidity, uid, change.Message)
	message.ProviderThreadID = gmailThreadID(session.Capabilities().Provider, change.Message)
	if len(change.Message.Parts) > 0 {
		attachments, err := fetchAttachments(ctx, session, change.Ref, change.Message)
		if err != nil {
			if ctx.Err() != nil {
				return upsertImport{}, ctx.Err()
			}
			e.log(fmt.Sprintf("device sync: %v", err))
		}
		message.Attachments = attachments
	}
	imported := upsertImport{message: message}
	if e.cfg.CalendarParts != nil {
		entry := CalendarPartsMessage{ID: message.ID}
		if len(change.Message.CalendarParts) > 0 {
			leaves, err := calendarLeaves(ctx, session, change.Ref, change.Message.CalendarParts, message.Attachments)
			if err != nil {
				return upsertImport{}, err
			}
			entry.Parts = leaves
		}
		imported.calendar = &entry
	}
	return imported, nil
}

// messagesErased tells the calendar which messages are gone (Config.MessagesErased): it forgets what it keeps of them.
func (e *Engine) messagesErased(ctx context.Context, accountID string, ids []string) {
	if e.cfg.MessagesErased != nil && len(ids) > 0 {
		e.cfg.MessagesErased(ctx, accountID, ids)
	}
}

func ruleMessage(m store.IncomingMessage) rules.Message {
	message := rules.Message{From: m.RuleFrom, To: m.To, CC: m.CC, Subject: m.Subject, References: m.References}
	if m.RFCMessageID != nil {
		message.RFCMessageID = *m.RFCMessageID
	}
	if m.InReplyTo != nil {
		message.InReplyTo = []string{*m.InReplyTo}
	}
	return message
}

// mailboxRows are the listed mailboxes as Swift caches them (IMAPSyncService.accountMailboxes): ID
// mbx_<account>_<stable path>, disambiguated among the listing when two paths collide (identity.MailboxIDs, PRV-5),
// the last path component as the name, the special-use attribute.
func mailboxRows(accountID string, catalog provider.MailboxCatalog) []store.SyncMailbox {
	rows := make([]store.SyncMailbox, 0, len(catalog.Mailboxes))
	ids := coreidentity.MailboxIDs(accountID, listedPaths(catalog))
	for _, m := range catalog.Mailboxes {
		row := store.SyncMailbox{ID: ids[m.ID], AccountID: accountID, Name: lastComponent(m.ID, m.Delimiter),
			Path: m.ID, Selectable: m.Selectable}
		if attribute := specialUseAttribute(m.SpecialUse); attribute != "" {
			row.SpecialUse = &attribute
		}
		rows = append(rows, row)
	}
	return rows
}

// listedPaths are the catalog's mailbox paths, as LIST sent them.
func listedPaths(catalog provider.MailboxCatalog) []string {
	paths := make([]string, 0, len(catalog.Mailboxes))
	for _, m := range catalog.Mailboxes {
		paths = append(paths, m.ID)
	}
	return paths
}

func specialUseAttribute(use provider.SpecialUse) string {
	switch use {
	case provider.SpecialUseSent:
		return `\Sent`
	case provider.SpecialUseDrafts:
		return `\Drafts`
	case provider.SpecialUseTrash:
		return `\Trash`
	case provider.SpecialUseJunk:
		return `\Junk`
	case provider.SpecialUseArchive:
		return `\Archive`
	case provider.SpecialUseAll:
		return `\All`
	}
	return ""
}

// lastComponent is the name Swift gives a mailbox (IMAPProtocolSession.listMailboxes): the path's last non-empty
// component split by the server's hierarchy delimiter (its first character; "/" when LIST said NIL), else the
// whole path.
func lastComponent(path, delimiter string) string {
	separator := "/"
	if delimiter != "" {
		_, size := utf8.DecodeRuneInString(delimiter)
		separator = delimiter[:size]
	}
	parts := strings.Split(path, separator)
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i] != "" {
			return parts[i]
		}
	}
	return path
}

func inboxPath(rows []store.SyncMailbox) string {
	for _, row := range rows {
		if strings.EqualFold(row.Path, "INBOX") {
			return row.Path
		}
	}
	return "INBOX"
}

// mailboxModes is MailboxSyncSelection.effectiveModes(availableMailboxes:): INBOX and the selectable Sent, Archive
// and Drafts mailboxes sync recent mail by default, everything else is off, and the account's explicit choices
// win.
func mailboxModes(rows []store.SyncMailbox, preferences map[string]string) map[string]string {
	key := func(path string) string {
		if strings.EqualFold(path, "INBOX") {
			return "\x00inbox"
		}
		return "\x01" + path
	}
	defaults := map[string]string{}
	canonical := map[string]string{}
	for _, row := range rows {
		if !row.Selectable {
			continue
		}
		if _, ok := canonical[key(row.Path)]; !ok {
			canonical[key(row.Path)] = row.Path
		}
		if row.SpecialUse != nil {
			switch strings.ToLower(*row.SpecialUse) {
			case `\inbox`, `\sent`, `\archive`, `\drafts`:
				defaults[key(row.Path)] = "recent"
			}
		}
	}
	explicit := map[string]string{}
	for p, mode := range preferences {
		if _, ok := canonical[key(p)]; !ok {
			// A preference for a folder the server no longer lists selects nothing: syncing it failed every pass
			// with not-found, and the pass stopped there (DS-5). It applies again if the folder comes back.
			continue
		}
		explicit[key(p)] = mode
	}
	if _, ok := canonical["\x00inbox"]; !ok {
		canonical["\x00inbox"] = "INBOX"
	}
	modes := map[string]string{}
	for k, p := range canonical {
		mode, ok := explicit[k]
		if !ok {
			mode, ok = defaults[k]
		}
		if !ok {
			mode = "off"
			if k == "\x00inbox" {
				mode = "recent"
			}
		}
		modes[p] = mode
	}
	return modes
}

// selectedPaths are the mailboxes a pass syncs, INBOX first, then by name.
func selectedPaths(modes map[string]string) []string {
	var inbox string
	var rest []string
	for p, mode := range modes {
		if mode == "off" {
			continue
		}
		if strings.EqualFold(p, "INBOX") {
			inbox = p
			continue
		}
		rest = append(rest, p)
	}
	slices.SortFunc(rest, func(l, r string) int {
		if c := strings.Compare(strings.ToLower(l), strings.ToLower(r)); c != 0 {
			return c
		}
		return strings.Compare(l, r)
	})
	if inbox != "" {
		return append([]string{inbox}, rest...)
	}
	return rest
}

// logicalMailbox is the provider logical mailbox ID a device account's session uses (sessionConfig derives the
// same).
func logicalMailbox(accountID string) identity.LogicalMailboxID {
	digest := sha256.Sum256([]byte("plainpost-device-account\x00" + accountID))
	logical, _ := identity.NewLogicalMailboxID(digest[:])
	return logical
}

func unixSeconds(t time.Time) float64 {
	return float64(t.UnixNano()) / 1e9
}
