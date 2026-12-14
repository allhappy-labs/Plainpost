package tenanterase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/calendar/google"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/snooze"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	// maxDrainWorkerRounds bounds the action worker passes of one run: each
	// pass claims a batch of due actions; the next tick takes the rest.
	maxDrainWorkerRounds = 64
	// The lane's session configuration bounds.
	drainMaxLogicalMailboxes  = 64
	drainMaxProviderMailboxes = 4096
	// folderListPage is the page size of a Snoozed folder listing.
	folderListPage = 200
)

// drain is the provider phase of one tenant's erase (workers_stopped →
// provider_drained) as one process works on it. Whether the phase is over is
// read from the database and the provider every tick, never from this
// struct: it only keeps the open lane and secret store between ticks, and
// the report so far, which every tick stores.
type drain struct {
	tenant tenant.ID
	report nodepostgres.EraseReport
	// microsoftRecorded: recordMicrosoftTokens has said its count.
	microsoftRecorded bool

	loaded     bool
	hasAccount bool
	account    identity.AccountID
	store      *secrets.PostgresSecretStore
	lane       *eraseLane
	// revoked are the Calendar connections counted by this process, should
	// a stored credential outlive its revocation.
	revoked map[string]bool
}

func newDrain(id tenant.ID, report nodepostgres.EraseReport) *drain {
	return &drain{tenant: id, report: report, revoked: map[string]bool{}}
}

// close ends the phase here: every session the lane opened is closed and the
// secret store with it.
func (d *drain) close() {
	if d == nil {
		return
	}
	if d.lane != nil {
		_ = d.lane.Close()
		d.lane = nil
	}
	if d.store != nil {
		d.store.Close()
		d.store = nil
	}
}

// sweep is one tick's listing of the account's Snoozed folders.
type sweep struct {
	// complete: every folder was listed (a missing folder counts as empty).
	complete bool
	// found is how many messages the folders held when listed.
	found int
	// unmoved are the Message-IDs of the messages whose move back failed.
	unmoved []string
}

// step runs one tick of the provider phase in the tenant's context, in the
// order the ruling sets:
//
//  1. every live snooze ends (its job cancelled), and every pending move into
//     a Snoozed folder is cancelled;
//  2. the action worker runs until no action is due, so a move into a folder
//     that a stopped runtime left running lands now;
//  3. once no snooze action is left in the queue, every Snoozed folder is
//     listed at the provider and emptied back to the Inbox (whatever the
//     projection shows, ended snoozes' mail included);
//  4. the worker runs again; pending scheduled sends are saved to Drafts;
//  5. once snoozes and sends are settled (or at the deadline), every Google
//     Calendar refresh token is revoked.
//
// The phase is over when no snooze is live, the queue holds nothing, a full
// listing found every folder empty, no send awaits and no Calendar token is
// left, or at the provider deadline, when what is left counts as failed.
// renew stores the report and extends the claim between steps; its error
// (the claim moved on) ends the tick.
func (s *Saga) step(ctx context.Context, d *drain, deadline time.Time, renew func(nodepostgres.EraseReport) error) (bool, error) {
	ctx = tenant.WithID(ctx, d.tenant)
	expired := !s.now().Before(deadline)
	if !d.loaded {
		account, err := s.Repository.LoadRuntimeAccount(ctx)
		switch {
		case errors.Is(err, mail.ErrNotFound):
			// A tenant that never finished genesis has no account: nothing
			// at the provider is the Node's.
			d.loaded = true
			return true, nil
		case err != nil:
			// Nothing can be read or counted without the account: retry,
			// past the deadline too.
			s.log("tenant_erase_account_unavailable")
			return false, nil
		}
		d.loaded, d.hasAccount, d.account = true, true, account
	}
	if !d.hasAccount {
		return true, nil
	}
	if d.store == nil {
		store, err := s.openSecretStore(ctx, d.tenant)
		if err != nil {
			s.log("tenant_erase_secret_store_unavailable")
			if expired {
				s.failUntried(ctx, d)
				return true, nil
			}
			return false, nil
		}
		d.store = store
		d.lane = newEraseLane(s.Opener, store, s.sessionViews, d.account)
	}
	d.lane.beginTick()
	s.recordMicrosoftTokens(ctx, d)

	// 1. End the live snoozes; no move into a folder starts any more.
	liveLeft := s.endSnoozes(ctx, d)
	if err := renew(d.report); err != nil {
		return false, err
	}
	// 2. Land what a stopped runtime left running.
	s.runActions(ctx, d)
	if err := renew(d.report); err != nil {
		return false, err
	}
	// 3. Empty the folders from the provider's listing.
	snoozeBusy := s.unfinished(ctx, d, snooze.ActionSource) > 0
	listing := sweep{}
	if !snoozeBusy {
		listing = s.sweepFolders(ctx, d)
		if err := renew(d.report); err != nil {
			return false, err
		}
	}
	// 4. Run what is queued; save the pending sends.
	s.runActions(ctx, d)
	sendsLeft := s.saveSends(ctx, d)
	if err := renew(d.report); err != nil {
		return false, err
	}
	snoozesSettled := liveLeft == 0 && !snoozeBusy && listing.complete && listing.found == 0
	sendsSettled := sendsLeft == 0
	queueEmpty := s.unfinished(ctx, d, "") == 0
	// 5. Calendar last, once nothing else is left: a revoked grant could be
	// the one a mail session still needs.
	calendarsLeft := 0
	if (snoozesSettled && sendsSettled && queueEmpty) || expired {
		calendarsLeft = s.revokeCalendars(ctx, d)
	}
	if snoozesSettled && sendsSettled && queueEmpty && calendarsLeft == 0 {
		return true, nil
	}
	if !expired {
		return false, nil
	}
	s.failAtDeadline(ctx, d, liveLeft, snoozesSettled, listing, sendsLeft, calendarsLeft)
	return true, nil
}

// unfinished counts the account's queued actions not ended (of source, when
// set); an error counts as one, so nothing is taken as finished on it.
func (s *Saga) unfinished(ctx context.Context, d *drain, source string) int {
	count, err := s.Repository.UnfinishedIngestActions(ctx, d.account, source)
	if err != nil {
		s.log("tenant_erase_queue_unavailable")
		return 1
	}
	return count
}

// endSnoozes ends every live snooze (EndForErase: its job cancelled, its
// pending moves in ended) and cancels every pending move into a Snoozed
// folder. Each snooze it ends counts as returned until the deadline says
// otherwise. It returns how many are still live (their end failed).
func (s *Saga) endSnoozes(ctx context.Context, d *drain) int {
	live, err := s.Repository.LiveSnoozes(ctx, d.account)
	if err != nil {
		s.log("tenant_erase_snoozes_unavailable")
		return 1
	}
	left := 0
	for _, snoozed := range live {
		var ended bool
		err := s.Repository.Transact(ctx, func(tx pgx.Tx) error {
			var err error
			ended, err = snooze.EndForErase(ctx, tx, s.Repository, s.Repository, snoozed)
			return err
		})
		if err != nil {
			s.log("tenant_erase_snooze_end_failed")
			left++
			continue
		}
		if ended {
			d.report.SnoozesReturned++
		}
	}
	if err := s.Repository.Transact(ctx, func(tx pgx.Tx) error {
		_, err := s.Repository.CancelPendingSnoozeInMovesInTx(ctx, tx, d.account)
		return err
	}); err != nil {
		s.log("tenant_erase_snooze_moves_in_unavailable")
		left++
	}
	return left
}

// runActions runs the tenant's queued provider actions on the erase lane
// until none is due.
func (s *Saga) runActions(ctx context.Context, d *drain) {
	store := &countingActionStore{ActionStore: s.Repository}
	// The queue's times are the database's (an action is due from when it
	// was queued), so the worker keeps the wall clock, not the saga's.
	worker := &ingest.ActionWorker{Store: store, Resolver: s.Repository, Lane: d.lane.run, Owner: "tenant-erase-" + s.Holder}
	if len(worker.Owner) > 128 {
		worker.Owner = worker.Owner[:128]
	}
	for round := 0; round < maxDrainWorkerRounds; round++ {
		store.claimed = 0
		if err := worker.RunOnce(ctx); err != nil {
			s.log("tenant_erase_actions_failed")
		}
		if store.claimed == 0 || ctx.Err() != nil {
			return
		}
	}
}

// countingActionStore counts the actions each worker pass claims.
type countingActionStore struct {
	ingest.ActionStore
	claimed int
}

func (c *countingActionStore) ClaimIngestActions(ctx context.Context, owner string, now time.Time, lease time.Duration, limit int, class ingest.ActionClass) ([]ingest.ClaimedAction, error) {
	claims, err := c.ActionStore.ClaimIngestActions(ctx, owner, now, lease, limit, class)
	c.claimed += len(claims)
	return claims, err
}

// sweepFolders lists every Snoozed folder of the account at the provider
// and moves each message in it back to the Inbox. A folder the provider no
// longer has is empty.
func (s *Saga) sweepFolders(ctx context.Context, d *drain) sweep {
	folders, err := s.Repository.SnoozeFolderPaths(ctx, d.account)
	if err != nil {
		s.log("tenant_erase_snooze_folders_unavailable")
		return sweep{}
	}
	result := sweep{complete: true}
	for logical, paths := range folders {
		err := d.lane.run(ctx, d.account, logical, func(session provider.ProviderSession) error {
			return s.sweepMailbox(ctx, d, session, logical, paths, &result)
		})
		if err != nil {
			s.log("tenant_erase_snooze_folder_unavailable")
			result.complete = false
		}
	}
	return result
}

// sweepMailbox empties one logical mailbox's Snoozed folders on session.
func (s *Saga) sweepMailbox(ctx context.Context, d *drain, session provider.ProviderSession, logical identity.LogicalMailboxID, paths []string, result *sweep) error {
	catalog, err := session.DiscoverMailboxes(ctx)
	if err != nil {
		return err
	}
	existing := map[string]bool{}
	for _, mailbox := range catalog.Mailboxes {
		existing[mailbox.ID] = true
	}
	var inbox provider.MailboxRef
	inboxResolved := false
	for _, path := range paths {
		if !existing[path] {
			continue
		}
		folder := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: path, Epoch: 1}}
		if known, err := s.Repository.ResolveNodeActionMailboxPath(ctx, d.account, logical, path); err == nil {
			folder = known
		}
		type listed struct{ rawID, rfcID string }
		var messages []listed
		cursor := provider.ProviderCursor("")
		for {
			page, err := session.Synchronize(ctx, provider.SyncRequest{Mailbox: folder, Cursor: cursor, Mode: provider.SyncBaseline, PageSize: folderListPage})
			if err != nil {
				return err
			}
			if page.ObservedUIDValidity != 0 {
				folder.ExpectedUIDValidity = page.ObservedUIDValidity
			}
			for _, change := range page.Changes {
				if change.Kind != provider.ChangeUpsert && change.Kind != provider.ChangeSkipped {
					continue
				}
				entry := listed{rawID: change.Ref.RawID}
				if change.Message != nil {
					entry.rfcID = change.Message.RFCMessageID
				}
				messages = append(messages, entry)
			}
			if !page.HasMore {
				break
			}
			cursor = page.NextCursor
		}
		result.found += len(messages)
		if len(messages) == 0 {
			continue
		}
		if !inboxResolved {
			if inbox, err = s.Repository.ResolveNodeActionSpecialUse(ctx, d.account, logical, provider.SpecialUseInbox); err != nil {
				return err
			}
			inboxResolved = true
		}
		var moveErr error
		for index, message := range messages {
			operation := provider.Operation{ID: fmt.Sprintf("tenant-erase-unsnooze-%d", index), Kind: provider.OperationMove,
				Move: &provider.MoveOperation{Ref: provider.ProviderMessageRef{Mailbox: folder, RawID: message.rawID}, Destination: inbox}}
			outcome, err := session.Apply(ctx, operation)
			if err != nil || outcome.State != provider.OutcomeApplied {
				result.unmoved = append(result.unmoved, message.rfcID)
				if err != nil {
					moveErr = err
				}
			}
		}
		if moveErr != nil {
			return moveErr
		}
	}
	return nil
}

// sendPayload is the part of a scheduled_send payload the erase reads.
type sendPayload struct {
	DraftID string `json:"draft_id"`
}

// saveSends saves every pending scheduled send (scheduled, or left running
// by a stopped runtime whose lease expired) to its mailbox's Drafts: the
// draft's exact RFC 5322 bytes are appended there, then the job is
// cancelled. A send whose draft is gone is cancelled without a count. It
// returns how many are still pending: those whose append failed this tick
// and those still running under a live lease.
func (s *Saga) saveSends(ctx context.Context, d *drain) int {
	jobs, err := s.Repository.ScheduledJobsAwaiting(ctx, d.account, scheduler.KindScheduledSend)
	if err != nil {
		s.log("tenant_erase_sends_unavailable")
		return 1
	}
	// A send running under a live lease is waited for: once its lease
	// expires it is saved like any other (or, at the deadline, failed).
	left, err := s.Repository.ScheduledJobsRunning(ctx, d.account, scheduler.KindScheduledSend)
	if err != nil {
		s.log("tenant_erase_sends_unavailable")
		left = 1
	}
	for _, job := range jobs {
		saved, final := s.saveSend(ctx, d, job)
		if !final {
			left++
			continue
		}
		var cancelled bool
		if err := s.Repository.Transact(ctx, func(tx pgx.Tx) error {
			var err error
			cancelled, err = s.Repository.CancelAwaitingScheduledJobInTx(ctx, tx, d.account, job.ID)
			return err
		}); err != nil {
			s.log("tenant_erase_send_cancel_failed")
			left++
			continue
		}
		if !cancelled {
			continue
		}
		switch saved {
		case sendSaved:
			d.report.SendsSaved++
		case sendFailed:
			d.report.SendsFailed++
		}
	}
	return left
}

type sendResult int

const (
	sendGone sendResult = iota
	sendSaved
	sendFailed
)

// saveSend appends one pending send's draft to Drafts. final is false when
// the next tick should try again.
func (s *Saga) saveSend(ctx context.Context, d *drain, job scheduler.Job) (sendResult, bool) {
	var payload sendPayload
	if err := json.Unmarshal(job.Payload, &payload); err != nil || mail.DraftID(payload.DraftID).Validate() != nil {
		return sendFailed, true
	}
	draft, err := s.Repository.ReadDraft(ctx, d.account, mail.DraftID(payload.DraftID))
	switch {
	case errors.Is(err, mail.ErrNotFound):
		return sendGone, true
	case errors.Is(err, contentseal.ErrCorrupt):
		return sendFailed, true
	case err != nil:
		s.log("tenant_erase_draft_unreadable")
		return sendFailed, false
	case draft.DeletedAt != nil || len(draft.RFC5322) == 0:
		return sendGone, true
	}
	logical := draft.LogicalMailbox
	destination, err := s.Repository.ResolveNodeActionSpecialUse(ctx, d.account, logical, provider.SpecialUseDrafts)
	if errors.Is(err, mail.ErrMailboxNotObserved) {
		// Drafts exists but the account's first sync has not observed it yet:
		// the next tick tries again, until the provider deadline fails it.
		s.log("tenant_erase_drafts_not_observed")
		return sendFailed, false
	}
	if errors.Is(err, mail.ErrNotFound) {
		return sendFailed, true
	}
	if err != nil {
		return sendFailed, false
	}
	operation := provider.Operation{ID: "tenant-erase-draft-" + job.ID, Kind: provider.OperationAppend, Append: &provider.AppendOperation{
		Destination: destination, Message: append([]byte(nil), draft.RFC5322...), MessageID: draft.RFCMessageID, Purpose: provider.AppendDraft,
	}}
	var outcome provider.OperationOutcome
	err = d.lane.run(ctx, d.account, logical, func(session provider.ProviderSession) error {
		var applyErr error
		outcome, applyErr = session.Apply(ctx, operation)
		return applyErr
	})
	if err != nil {
		var providerError *provider.ProviderError
		if errors.As(err, &providerError) && providerError.Retry == provider.RetryNever && !errors.Is(err, ingest.ErrMailboxUnavailable) {
			return sendFailed, true
		}
		s.log("tenant_erase_draft_append_failed")
		return sendFailed, false
	}
	if outcome.State != provider.OutcomeApplied {
		return sendFailed, true
	}
	return sendSaved, true
}

// calendarStoredCredential is the client API's stored calendar credential
// (clientapi.calendarStoredCredential): a generation, the setup operation and
// the provider credential JSON. A clientapi guard test writes it with the
// client API's own encoder and reads it with CalendarRefreshToken.
type calendarStoredCredential struct {
	Generation  uint64
	OperationID string
	Credential  []byte
}

// googleCalendarCredentials lists the account's Google Calendar connections
// with a stored credential still there.
func (s *Saga) googleCalendarCredentials(ctx context.Context, d *drain) ([]secrets.SecretRef, error) {
	connections, err := s.Repository.Connections(ctx, d.account)
	if err != nil {
		return nil, err
	}
	var refs []secrets.SecretRef
	for _, connection := range connections {
		if connection.Kind != "google" || d.revoked[string(connection.ID)] {
			continue
		}
		id, err := uuid.Parse(string(connection.ID))
		if err != nil {
			continue
		}
		ref, err := secrets.NewCalendarSecretRef(d.account, id, secrets.SecretKindCalendarOAuthCredential)
		if err != nil {
			continue
		}
		refs = append(refs, ref)
	}
	return refs, nil
}

// revokeCalendars revokes the refresh token of every Google Calendar
// connection at Google, then deletes the stored credential, so a later
// holder never counts it twice. It returns how many are still pending.
func (s *Saga) revokeCalendars(ctx context.Context, d *drain) int {
	connections, err := s.Repository.Connections(ctx, d.account)
	if err != nil {
		s.log("tenant_erase_calendars_unavailable")
		return 1
	}
	left := 0
	for _, connection := range connections {
		if connection.Kind != "google" || d.revoked[string(connection.ID)] {
			continue
		}
		id, err := uuid.Parse(string(connection.ID))
		if err != nil {
			continue
		}
		ref, err := secrets.NewCalendarSecretRef(d.account, id, secrets.SecretKindCalendarOAuthCredential)
		if err != nil {
			continue
		}
		raw, err := d.store.Get(ctx, ref)
		if errors.Is(err, secrets.ErrNotFound) {
			continue
		}
		if err != nil {
			s.log("tenant_erase_calendar_credential_unavailable")
			left++
			continue
		}
		token := CalendarRefreshToken(raw)
		clear(raw)
		if len(token) == 0 {
			_ = d.store.Delete(ctx, ref)
			continue
		}
		err = google.Revoke(ctx, s.HTTP, token)
		clear(token)
		switch {
		case err == nil:
			d.report.CalendarRevoked++
		case errors.Is(err, google.ErrRevokeRefused):
			d.report.CalendarFailed++
		default:
			s.log("tenant_erase_calendar_revoke_failed")
			left++
			continue
		}
		d.revoked[string(connection.ID)] = true
		if err := d.store.Delete(ctx, ref); err != nil && !errors.Is(err, secrets.ErrNotFound) {
			s.log("tenant_erase_calendar_credential_delete_failed")
		}
	}
	return left
}

// CalendarRefreshToken reads the refresh token out of a Google Calendar
// credential as the client API stores it; nil when there is none. The
// caller wipes the result.
func CalendarRefreshToken(raw []byte) []byte {
	var stored calendarStoredCredential
	if json.Unmarshal(raw, &stored) != nil {
		return nil
	}
	defer clear(stored.Credential)
	var credential google.Credential
	if json.Unmarshal(stored.Credential, &credential) != nil || credential.RefreshToken == "" {
		return nil
	}
	return []byte(credential.RefreshToken)
}

// failAtDeadline is the provider deadline: everything left counts as failed,
// the untried included. The snoozes this erase ended were counted returned
// as they ended; those whose mail a full listing still found (or all, without
// a full listing) move to failed.
func (s *Saga) failAtDeadline(ctx context.Context, d *drain, liveLeft int, snoozesSettled bool, listing sweep, sendsLeft, calendarsLeft int) {
	if liveLeft > 0 {
		if live, err := s.Repository.LiveSnoozes(ctx, d.account); err == nil {
			liveLeft = len(live)
		}
		d.report.SnoozesFailed += liveLeft
	}
	if !snoozesSettled {
		failed := d.report.SnoozesReturned
		if listing.complete {
			ids := make([]string, 0, len(listing.unmoved))
			for _, id := range listing.unmoved {
				if id != "" {
					ids = append(ids, id)
				}
			}
			if held, err := s.Repository.CancelledSnoozesHolding(ctx, d.account, ids); err == nil {
				failed = min(failed, held)
			}
		}
		d.report.SnoozesReturned -= failed
		d.report.SnoozesFailed += failed
	}
	d.report.SendsFailed += sendsLeft
	d.report.CalendarFailed += calendarsLeft
}

// failUntried is the provider deadline when the tenant's secret store never
// opened: nothing could be tried, so the database's count of each kind of
// item counts as failed, the snoozes already ended included.
func (s *Saga) failUntried(ctx context.Context, d *drain) {
	d.report.SnoozesFailed += d.report.SnoozesReturned
	d.report.SnoozesReturned = 0
	if live, err := s.Repository.LiveSnoozes(ctx, d.account); err == nil {
		d.report.SnoozesFailed += len(live)
	}
	if jobs, err := s.Repository.ScheduledJobsAwaiting(ctx, d.account, scheduler.KindScheduledSend); err == nil {
		d.report.SendsFailed += len(jobs)
	}
	if running, err := s.Repository.ScheduledJobsRunning(ctx, d.account, scheduler.KindScheduledSend); err == nil {
		d.report.SendsFailed += running
	}
	if refs, err := s.googleCalendarCredentials(ctx, d); err == nil {
		d.report.CalendarFailed += len(refs)
	}
}

// recordMicrosoftTokens says once how many Outlook accounts' tokens this erase only
// forgets. Microsoft has no revocation call for a token holder, so destroying the key
// is what makes them unreadable; the app links to the person's Microsoft app
// permissions page. Fixed vocabulary and a count: no address reaches the log, and the
// count stays out of the erase report, whose keys a database CHECK closes (0080).
func (s *Saga) recordMicrosoftTokens(ctx context.Context, d *drain) {
	if d.microsoftRecorded {
		return
	}
	configs, err := s.sessionViews(ctx, d.account)
	if err != nil {
		return // the next tick counts them
	}
	d.microsoftRecorded = true
	count := 0
	for _, config := range configs {
		if config.UsesMicrosoftOAuth() {
			count++
		}
	}
	if count > 0 {
		slog.Info("tenant erase", "code", "tenant_erase_microsoft_tokens_not_revoked", "count", count)
	}
}

// sessionViews loads the account's enabled session configurations, one per
// logical mailbox.
func (s *Saga) sessionViews(ctx context.Context, account identity.AccountID) (map[identity.LogicalMailboxID]provider.SessionConfig, error) {
	views, err := s.Repository.LoadRuntimeProviderMailboxViewsForAccount(ctx, account, drainMaxLogicalMailboxes, drainMaxProviderMailboxes)
	if err != nil {
		return nil, err
	}
	configs := map[identity.LogicalMailboxID]provider.SessionConfig{}
	for _, view := range views {
		configs[view.ProviderMailbox.Logical] = view.Session
	}
	return configs, nil
}

func (s *Saga) log(code string) {
	slog.Warn("tenant erase", "code", code)
}
