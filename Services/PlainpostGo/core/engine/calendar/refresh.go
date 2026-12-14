package calendar

import (
	"context"
	"errors"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/google/uuid"
)

// Refreshes and the engine's loop (decision 9 for Direct accounts): the provider is asked by RefreshIfStale
// (throttled to one sync per connection per 30 s, single flight) when the app shows a window (CalendarRefresh), every
// 5 minutes while a window is subscribed, when a window read finds it stale (want), after the account's own commands
// settle, and once after a connection is made. Pass is the core's wake-group member ("calendar-direct").

const (
	// RefreshInterval is a subscribed window's refresh period.
	RefreshInterval = 5 * time.Minute
	// SubscriptionLease is how long a subscription lasts without being renewed (the apps renew it on every
	// calendarChanged{window}, as the Node route's).
	SubscriptionLease = 15 * time.Minute
	// LoopGap is the loop's pass interval without a nudge: leases expire on it (a retried claim, a reconcile).
	LoopGap = 30 * time.Second
	// wantedLimit bounds the windows remembered per account for a background refresh.
	wantedLimit = 4
	// wantedTTL: a window read longer ago than this is no longer refreshed.
	wantedTTL = 10 * time.Minute
)

type subscription struct {
	window calendar.Window
	until  time.Time
	next   time.Time
}

type wantedWindow struct {
	window  calendar.Window
	at      time.Time
	pending bool
}

// syncWindow is the window a connection's first sync and a resync read: its collections sync whole (the provider's
// checkpointed listing), so any window rebuilds them; this one also projects the coming weeks.
func (e *Engine) syncWindow() calendar.Window {
	now := e.cfg.Now().UTC()
	return calendar.Window{Start: now.Add(-24 * time.Hour), End: now.AddDate(0, 0, 30), Timezone: "UTC"}
}

func windowKey(w calendar.Window) string {
	return w.Start.UTC().Format(time.RFC3339) + "|" + w.End.UTC().Format(time.RFC3339) + "|" + w.Timezone
}

// want notes a stale window a read found, for the loop's background refresh.
func (e *Engine) want(accountID string, w calendar.Window) {
	e.mu.Lock()
	byKey := e.wanted[accountID]
	if byKey == nil {
		byKey = map[string]*wantedWindow{}
		e.wanted[accountID] = byKey
	}
	key := windowKey(w)
	entry := byKey[key]
	if entry == nil {
		if len(byKey) >= wantedLimit {
			var oldest string
			for k, v := range byKey {
				if oldest == "" || v.at.Before(byKey[oldest].at) {
					oldest = k
				}
			}
			delete(byKey, oldest)
		}
		entry = &wantedWindow{window: w}
		byKey[key] = entry
	}
	wasPending := entry.pending
	entry.at, entry.pending = e.cfg.Now(), true
	e.mu.Unlock()
	if !wasPending {
		e.nudge()
	}
}

// markFirstSync asks the loop to sync a new connection's calendars (they build the UID index the invitations need).
func (e *Engine) markFirstSync(accountID string, _ calendar.ConnectionID) {
	e.want(accountID, e.syncWindow())
}

// noteAccess keeps the last Google access problem a sync or setup met per account ("" clears it).
func (e *Engine) noteAccess(accountID string, access GoogleAccess) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.accessNotes == nil {
		e.accessNotes = map[string]GoogleAccess{}
	}
	if access == "" {
		delete(e.accessNotes, accountID)
	} else {
		e.accessNotes[accountID] = access
	}
}

func (e *Engine) access(accountID string) GoogleAccess {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.accessNotes[accountID]
}

// RefreshResult is one account's refreshed window.
type RefreshResult struct {
	RefreshedAt string
	Coverage    string
}

// Refresh refreshes an account's window from the provider (RefreshIfStale), and subscribes it to the 5-minute
// refresh (subscribe) or ends its subscription. Without a window it refreshes the windows the account's reads asked
// for.
func (e *Engine) Refresh(ctx context.Context, accountID string, w *calendar.Window, subscribe bool) (RefreshResult, error) {
	inst, err := e.instance()
	if err != nil {
		return RefreshResult{}, err
	}
	now := e.cfg.Now()
	e.mu.Lock()
	switch {
	case subscribe && w != nil:
		e.subs[accountID] = &subscription{window: *w, until: now.Add(SubscriptionLease), next: now.Add(RefreshInterval)}
	case !subscribe:
		delete(e.subs, accountID)
	}
	e.mu.Unlock()
	if w == nil {
		e.refreshWanted(ctx, inst, accountID, true)
		return RefreshResult{}, nil
	}
	snapshot, err := e.refreshWindow(ctx, inst, accountID, *w)
	out := RefreshResult{Coverage: snapshot.Coverage}
	if !snapshot.RefreshedAt.IsZero() {
		out.RefreshedAt = snapshot.RefreshedAt.UTC().Format(time.RFC3339)
	}
	if err != nil && snapshot.Events == nil {
		return out, err
	}
	return out, nil
}

// EndSubscriptions ends every subscription (lifecycle(background), as the Node route's).
func (e *Engine) EndSubscriptions() {
	e.mu.Lock()
	e.subs = map[string]*subscription{}
	e.mu.Unlock()
}

// refreshWindow is one RefreshIfStale with its access bookkeeping and change event.
func (e *Engine) refreshWindow(ctx context.Context, inst *instance, accountID string, w calendar.Window) (calendar.WindowSnapshot, error) {
	a := e.accountID(accountID)
	// A connection whose calendars couldn't be listed again fails the refresh, so a resync stays due.
	owed := e.repairConnections(ctx, inst, accountID)
	cols, err := inst.store.Collections(ctx, a, nil)
	if err != nil {
		return calendar.WindowSnapshot{}, err
	}
	if len(cols) == 0 {
		return calendar.WindowSnapshot{Window: w, Events: []calendar.Event{}}, owed // no calendar: nothing refreshed
	}
	snapshot, err := inst.coordinator.RefreshIfStale(ctx, a, nil, w)
	if err == nil {
		err = owed
	}
	switch access, ok := GoogleAccessProblem(err); {
	case ok:
		e.noteAccess(accountID, access)
		e.changed(accountID, ScopeAccess)
	case err == nil:
		if e.access(accountID) != "" {
			e.noteAccess(accountID, "")
			e.changed(accountID, ScopeAccess)
		}
	}
	e.changed(accountID, ScopeWindow)
	e.changed(accountID, ScopeInvitations)
	return snapshot, err
}

// repairConnections mends, before a refresh, what an account's connections lost or an older build left them:
//   - more than one enabled Google connection: every Direct Google connection runs on the account's one calendar
//     grant, so the extras list the same calendars twice. All but googleConnection's pick are removed.
//   - an enabled connection with no calendar stored: the collections are cache (a cache-version change or a reset
//     drops them while the connection rows stay), and only a setup writes them, so such a connection showed with no
//     calendar and synced nothing. Its calendars are listed again from the provider, under the IDs its setup gave
//     them, at most once per RefreshInterval. A Google access problem is noted as a refresh notes it.
//
// It answers the listings that failed: those calendars are still owed.
func (e *Engine) repairConnections(ctx context.Context, inst *instance, accountID string) error {
	a := e.accountID(accountID)
	rows, err := inst.store.Connections(ctx, a)
	if err != nil {
		return nil
	}
	listed, err := listedConnections(ctx, inst, a)
	if err != nil {
		return nil
	}
	var due []calendar.Connection
	var extras []calendar.Connection
	keep, hasGoogle := googleConnection(rows, listed)
	now := e.cfg.Now()
	e.mu.Lock()
	for _, row := range rows {
		switch {
		case !row.Enabled:
		case hasGoogle && row.Kind == "google" && row.ID != keep.ID:
			extras = append(extras, row)
		case !listed[row.ID]:
			key := listingKey{a, row.ID, row.Generation}
			if last, tried := inst.listedAt[key]; tried && now.Sub(last) < RefreshInterval {
				continue
			}
			if inst.listedAt == nil {
				inst.listedAt = map[listingKey]time.Time{}
			}
			inst.listedAt[key] = now
			due = append(due, row)
		}
	}
	e.mu.Unlock()
	if len(extras) == 0 && len(due) == 0 {
		return nil
	}
	if err := e.directAuthority(ctx, accountID); err != nil {
		return nil
	}
	for _, row := range extras {
		_, err := e.Disconnect(ctx, DisconnectRequest{AccountID: accountID, OperationID: uuid.NewString(), ConnectionID: string(row.ID),
			ExpectedGeneration: row.Generation})
		// A concurrent repair removed it first (its generation moved on): nothing to say.
		if err != nil && ctx.Err() == nil && !errors.Is(err, calendar.ErrStaleGeneration) && !errors.Is(err, calendar.ErrConflict) {
			e.log("calendar repair: a second google connection kept: " + calendar.CalendarErrorCode(err))
		}
	}
	var owed []error
	for _, row := range due {
		err := e.listAgain(ctx, inst, row)
		if err != nil {
			owed = append(owed, err)
		}
		switch access, ok := GoogleAccessProblem(err); {
		case err == nil:
			e.changed(accountID, ScopeConnections)
		case ok:
			e.noteAccess(accountID, access)
			e.changed(accountID, ScopeAccess)
		case ctx.Err() == nil:
			e.log("calendar repair: calendars not listed again: " + calendar.CalendarErrorCode(err))
		}
	}
	return errors.Join(owed...)
}

// listingKey is one connection generation whose calendars repairConnections listed again.
type listingKey struct {
	account    identity.AccountID
	connection calendar.ConnectionID
	generation uint64
}

// listAgain stores a connection's calendars from its provider, as its setup stored them.
func (e *Engine) listAgain(ctx context.Context, inst *instance, conn calendar.Connection) error {
	provider, err := e.providerFactory()(ctx, conn)
	if err != nil {
		return err
	}
	found, err := provider.Collections(ctx)
	if err != nil {
		return err
	}
	return inst.store.PutCollections(ctx, conn.Account, conn.ID, conn.Generation, connectionCollections(conn.ID, found))
}

// refreshWanted refreshes the windows an account's reads found stale (all of them when force).
func (e *Engine) refreshWanted(ctx context.Context, inst *instance, accountID string, force bool) bool {
	now := e.cfg.Now()
	e.mu.Lock()
	var due []calendar.Window
	for key, entry := range e.wanted[accountID] {
		if now.Sub(entry.at) > wantedTTL {
			delete(e.wanted[accountID], key)
			continue
		}
		if entry.pending || force {
			entry.pending = false
			due = append(due, entry.window)
		}
	}
	e.mu.Unlock()
	ok := true
	for _, w := range due {
		if ctx.Err() != nil {
			return false
		}
		if _, err := e.refreshWindow(ctx, inst, accountID, w); err != nil {
			ok = false
		}
	}
	return ok
}

// Pass is the engine's loop pass: the resync after a reset, the worker, the queued deliveries' reconciliation, the
// invitation reconciler, then the subscribed and wanted windows. It answers how soon it wants the next pass.
func (e *Engine) Pass(ctx context.Context) time.Duration {
	inst := e.current()
	if inst == nil {
		return 0
	}
	e.retryRetiredCredentials(ctx, inst)
	accountIDs := e.reconcileSources(ctx, inst, e.connectedAccounts(ctx, inst))
	e.mu.Lock()
	resyncing, quiesced := inst.resyncing, inst.quiesced
	e.mu.Unlock()
	again := time.Duration(0)
	if resyncing {
		// F1: every connection's calendars sync again before the worker's fence reads them.
		all := true
		for _, id := range accountIDs {
			if _, err := e.refreshWindow(ctx, inst, id, e.syncWindow()); err != nil {
				all = false
			}
		}
		if all && ctx.Err() == nil {
			e.mu.Lock()
			inst.resyncing = false
			e.mu.Unlock()
			if !quiesced {
				inst.worker.Pause(false)
				if inst.reconciler != nil {
					inst.reconciler.Pause(false)
				}
			}
		} else {
			again = LoopGap
		}
	}
	if err := inst.worker.RunOnce(ctx); err != nil && ctx.Err() == nil {
		e.log("calendar worker: " + calendar.CalendarErrorCode(err))
	}
	e.reconcileQueued(ctx, inst)
	if inst.reconciler != nil {
		for _, id := range accountIDs {
			if ctx.Err() != nil {
				break
			}
			if err := inst.reconciler.RunOnce(ctx, e.accountID(id)); err != nil && ctx.Err() == nil {
				e.log("calendar invitations: " + calendar.CalendarErrorCode(err))
			}
		}
	}
	// P7-i1: the invitations new mail brought, a missing leaf and old mail's on-demand discovery (ingest.go); not
	// while a ResetStore's bounded wait holds the store still.
	if !quiesced && e.ingestPass(ctx, inst) {
		again = LoopGap / 30
	}
	now := e.cfg.Now()
	e.mu.Lock()
	type dueWindow struct {
		account string
		window  calendar.Window
	}
	var due []dueWindow
	for id, sub := range e.subs {
		if now.After(sub.until) {
			delete(e.subs, id)
			continue
		}
		if !now.Before(sub.next) {
			sub.next = now.Add(RefreshInterval)
			due = append(due, dueWindow{id, sub.window})
		}
		if wait := sub.next.Sub(now); again == 0 || wait < again {
			again = wait
		}
	}
	wantedAccounts := make([]string, 0, len(e.wanted))
	for id := range e.wanted {
		wantedAccounts = append(wantedAccounts, id)
	}
	e.mu.Unlock()
	for _, d := range due {
		if ctx.Err() != nil {
			break
		}
		_, _ = e.refreshWindow(ctx, inst, d.account, d.window)
	}
	for _, id := range wantedAccounts {
		if ctx.Err() != nil {
			break
		}
		e.refreshWanted(ctx, inst, id, false)
	}
	e.mu.Lock()
	sourcesDue := !inst.sourcesChecked && e.cfg.Direct != nil
	e.mu.Unlock()
	if sourcesDue && (again == 0 || again > LoopGap) {
		again = LoopGap
	}
	return again
}

// reconcileSources disconnects the connected accounts whose mail a Node serves and answers the others (SW-4). A
// switch flips the mail source and then runs the calendar half once: a crash in between, or a disconnect that
// failed, left the device calendar syncing an account that is no longer Direct, with nothing to notice it. The
// check runs once per attached store, and again after a switch's disconnect fails; an unreadable source keeps it
// due. No wait for work in flight: this pass is the only one that would run it.
func (e *Engine) reconcileSources(ctx context.Context, inst *instance, accountIDs []string) []string {
	e.mu.Lock()
	checked := inst.sourcesChecked
	e.mu.Unlock()
	if checked || e.cfg.Direct == nil {
		return accountIDs
	}
	done := true
	direct := accountIDs[:0:0]
	for _, id := range accountIDs {
		isDirect, err := e.cfg.Direct(ctx, id)
		if err != nil {
			done = false
			direct = append(direct, id)
			continue
		}
		if isDirect {
			direct = append(direct, id)
			continue
		}
		e.log("calendar: " + id + " is no longer Direct; disconnecting its device calendar")
		if err := e.sourceChanged(ctx, id, true, 0); err != nil {
			done = false
			e.log("calendar: disconnect after a switch: " + calendar.CalendarErrorCode(err))
		}
	}
	if done && ctx.Err() == nil {
		e.mu.Lock()
		inst.sourcesChecked = true
		e.mu.Unlock()
	}
	return direct
}

// connectedAccounts are the registered accounts with a connection in the store.
func (e *Engine) connectedAccounts(ctx context.Context, inst *instance) []string {
	var out []string
	for _, id := range e.cfg.Accounts.IDs() {
		rows, err := inst.store.Connections(ctx, e.accountID(id))
		if err != nil {
			continue
		}
		for _, c := range rows {
			if c.Enabled {
				out = append(out, id)
				break
			}
		}
	}
	return out
}

// SourceChanged is the account switch's calendar half (decision 16), Direct → Node: the account's undispatched and
// in-flight work gets a bounded chance to finish against the provider, then every connection is disconnected (its
// rows dropped, its CalDAV password deleted, the Google grant untouched): what is still pending fails, what was in
// flight is uncertain, and a queued message is cancelled by the outbox's fence (the account is no longer Direct).
// Node → Direct has nothing to move: Access answers connect.
func (e *Engine) SourceChanged(ctx context.Context, accountID string, toNode bool, bound time.Duration) error {
	err := e.sourceChanged(ctx, accountID, toNode, bound)
	if err != nil && toNode && e.cfg.Nudge != nil {
		e.cfg.Nudge() // the next pass tries the disconnect again (reconcileSources)
	}
	return err
}

func (e *Engine) sourceChanged(ctx context.Context, accountID string, toNode bool, bound time.Duration) error {
	if !toNode {
		e.changed(accountID, ScopeAccess)
		return nil
	}
	inst, err := e.instance()
	if err != nil {
		return err
	}
	a := e.accountID(accountID)
	deadline := time.Now().Add(bound)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		steps, err := inst.store.UnsettledSteps(ctx)
		if err != nil || steps == 0 && inst.worker.InFlight() == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.setupMu.Lock()
	defer e.setupMu.Unlock()
	rows, err := inst.store.Connections(ctx, a)
	if err != nil {
		return err
	}
	var errs []error
	for _, c := range rows {
		if !c.Enabled {
			continue
		}
		inst.coordinator.Stop(a, c.ID)
		op := calendar.SetupRecord{Account: a, Connection: c.ID, ExpectedGeneration: c.Generation, Generation: c.Generation + 1,
			TrustEpoch: DeviceTrustEpoch, OperationID: "source-change-" + string(c.ID), Digest: sourceChangeDigest(c)}
		if _, err := inst.store.DisconnectCalendar(ctx, op); err != nil {
			errs = append(errs, err)
		}
	}
	e.lookups.clear()
	e.mu.Lock()
	delete(e.subs, accountID)
	delete(e.wanted, accountID)
	delete(e.ingest, accountID)
	e.mu.Unlock()
	e.noteAccess(accountID, "")
	e.changed(accountID, ScopeConnections)
	e.changed(accountID, ScopeWindow)
	e.changed(accountID, ScopeAccess)
	if len(errs) > 0 {
		// The next pass disconnects what this one couldn't (reconcileSources).
		e.mu.Lock()
		inst.sourcesChecked = false
		e.mu.Unlock()
	}
	return errors.Join(errs...)
}

func sourceChangeDigest(c calendar.Connection) [32]byte {
	var d [32]byte
	copy(d[:], "device-calendar-source-change-v1")
	copy(d[16:], c.ID)
	return d
}

// RemoveAccount erases an account's calendar rows, in both groups, deleting its CalDAV passwords first (and retiring
// those only a kept calendar file names, through the store's retired secrets).
func (e *Engine) RemoveAccount(ctx context.Context, accountID string) error {
	e.setupMu.Lock()
	defer e.setupMu.Unlock()
	inst, err := e.instance()
	if err != nil {
		return err
	}
	a := e.accountID(accountID)
	rows, err := inst.store.Connections(ctx, a)
	if err != nil {
		return err
	}
	// Retain the durable key list until the host confirms every deletion. A failed
	// RemoveAccount can then be retried, including after a process restart.
	for _, c := range rows {
		if c.Kind == "caldav" {
			if err := e.dropCredentials(ctx, a, []calendar.ConnectionID{c.ID}); err != nil {
				return err
			}
		}
	}
	// The calendar grant goes with the account (DeleteAccountSecrets deletes it as well, from its derived ref).
	if err := e.cfg.Accounts.DeleteGoogleCalendarGrant(ctx, accountID); err != nil {
		return err
	}
	e.mu.Lock()
	delete(e.subs, accountID)
	delete(e.wanted, accountID)
	delete(e.accessNotes, accountID)
	delete(e.ingest, accountID)
	e.mu.Unlock()
	// EraseAccount, not RemoveAccount: a kept or waiting calendar file's CalDAV connections of the account are retired
	// under its device ID (main's were deleted above; a repeat delete is a no-op), not dropped with their rows.
	return inst.store.EraseAccount(ctx, a, accountID)
}

// EraseAccount is account deletion's calendar half (P7-u3: the apps delete an account with PurgeAccountMail, then
// RemoveAccount without deleteSecrets, which must not erase a calendar since the registry also uses it when an account
// merely stops being registered). It erases the account's rows in both groups as RemoveAccount does (a Node-backed
// account's pending intents move to their heir), but never waits on the host: the CalDAV passwords are deleted in the
// background after the commit (the store's SecretsRetired), retried by the pass until the host confirmed them. Erasing an account with no rows is a no-op, so a deletion
// recovery's repeat is fine. The account's Google Calendar grant is deleted in the background as well.
func (e *Engine) EraseAccount(ctx context.Context, accountID string) error {
	e.setupMu.Lock()
	defer e.setupMu.Unlock()
	inst, err := e.instance()
	if err != nil {
		return err
	}
	a := e.accountID(accountID) // remembers the device ID, so SecretsRetired finds it after the source is gone
	if rows, err := inst.store.Connections(ctx, a); err == nil {
		for _, c := range rows {
			inst.coordinator.Stop(a, c.ID)
		}
	}
	e.lookups.clear()
	e.mu.Lock()
	delete(e.subs, accountID)
	delete(e.wanted, accountID)
	delete(e.accessNotes, accountID)
	delete(e.ingest, accountID)
	e.mu.Unlock()
	// The store records the account's CalDAV secrets as retired in the same commit, until the host deleted them.
	if err := inst.store.EraseAccount(ctx, a, accountID); err != nil {
		return err
	}
	// The calendar grant (SPEC-H 8.1) goes too, in the background like the CalDAV passwords (this never waits on the
	// host). Its ref is derived from the ID, so the deletion needs no registration.
	detached := context.WithoutCancel(ctx)
	e.background("calendar google grant: erasure", func() {
		forget, cancel := context.WithTimeout(detached, time.Minute)
		defer cancel()
		if err := e.cfg.Accounts.DeleteGoogleCalendarGrant(forget, accountID); err != nil {
			e.log("calendar google grant: erasure failed")
		}
	})
	e.changed(accountID, ScopeConnections)
	e.changed(accountID, ScopeWindow)
	e.changed(accountID, ScopeInvitations)
	e.changed(accountID, ScopeAccess)
	return nil
}

// ForgetMessages erases what the calendar keeps about erased messages (the device's message erasure, P7-i1): their
// invitations, reconciliation jobs, links, calendar leaves and discovery markers, and their place in the ingest queue.
func (e *Engine) ForgetMessages(ctx context.Context, accountID string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	inst, err := e.instance()
	if err != nil {
		return err
	}
	e.mu.Lock()
	if queue := e.ingest[accountID]; queue != nil {
		for _, id := range ids {
			delete(queue, id)
		}
	}
	e.mu.Unlock()
	if err := inst.store.ForgetMessages(ctx, e.accountID(accountID), ids); err != nil {
		return err
	}
	e.changed(accountID, ScopeInvitations)
	return nil
}
