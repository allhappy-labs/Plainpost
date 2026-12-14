package snooze

import (
	"context"
	"maps"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const testAccount = "6f1d3c1e-2b8a-4e5f-9c7d-0a1b2c3d4e5f"

var (
	testNow     = time.Date(2026, 10, 19, 6, 0, 0, 0, time.UTC)
	testLogical = identity.LogicalMailboxID([32]byte{1})
	testMailbox = identity.EncodeLogicalMailboxID(testLogical)
)

func account() identity.AccountID {
	id, _ := identity.ParseAccountID(testAccount)
	return id
}

type inlineTx struct{}

func (inlineTx) Transact(_ context.Context, fn func(pgx.Tx) error) error { return fn(nil) }

// rollbackTx runs fn as one transaction over the snooze rows: a failed fn leaves the rows as
// they were before it.
type rollbackTx struct{ snoozes *fakeSnoozes }

func (r rollbackTx) Transact(_ context.Context, fn func(pgx.Tx) error) error {
	saved := maps.Clone(r.snoozes.rows)
	err := fn(nil)
	if err != nil {
		r.snoozes.rows = saved
	}
	return err
}

type fakeFolders struct {
	path            string
	found, synced   bool
	registered      []string
	registerErr     error // EnsureProviderMailbox's answer, after recording the call
	saved, replaced int
	syncAfterChecks int
	checks          int
}

func (f *fakeFolders) SnoozeFolder(context.Context, identity.AccountID, identity.LogicalMailboxID) (string, bool, bool, error) {
	f.checks++
	if f.syncAfterChecks > 0 && f.checks >= f.syncAfterChecks {
		f.synced = true
	}
	return f.path, f.found, f.synced, nil
}

func (f *fakeFolders) SaveSnoozeFolder(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, path string) (string, error) {
	f.saved++
	if !f.found {
		f.path, f.found = path, true
	}
	return f.path, nil
}

func (f *fakeFolders) ReplaceSnoozeFolder(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, from, to string) (string, error) {
	if f.found && f.path == from {
		f.path = to
		f.replaced++
	}
	return f.path, nil
}

func (f *fakeFolders) EnsureProviderMailbox(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, path string, _ uint64) error {
	f.registered = append(f.registered, path)
	return f.registerErr
}

type fakeCreatorSession struct {
	provider.ProviderSession
	name    string
	err     error
	created int
}

func (f *fakeCreatorSession) CreateMailbox(context.Context, []string) (string, error) {
	f.created++
	return f.name, f.err
}

func laneFor(session provider.ProviderSession) ingest.MailboxLane {
	return func(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, fn func(provider.ProviderSession) error) error {
		return fn(session)
	}
}

type fakeRuntime struct{ reconfigured int }

func (f *fakeRuntime) Reconfigure(context.Context, identity.AccountID) error {
	f.reconfigured++
	return nil
}

type fakeActions struct {
	actions []ingest.Action
	status  *fakeStatus // when set, each queued action is recorded as pending
}

func (f *fakeActions) Enqueue(_ context.Context, _ ingest.Tx, action ingest.Action) (string, error) {
	f.actions = append(f.actions, action)
	if f.status != nil {
		f.status.set(action.Source, action.SourceRef, action.MessageID, "pending")
	}
	return "action", nil
}

type fakeStatus struct {
	states     map[string]map[string]string // "source|ref" → message → state
	lastErrors map[string]map[string]string // "source|ref" → message → last_error
	// earlier are older, finished actions of a "source|ref" (e.g. failed rescues of a copy),
	// listed before the ones in states.
	earlier map[string][]postgres.IngestActionState
}

func newFakeStatus() *fakeStatus {
	return &fakeStatus{states: map[string]map[string]string{}, lastErrors: map[string]map[string]string{}, earlier: map[string][]postgres.IngestActionState{}}
}

// addFailed records an earlier action of (source, ref) for message that failed at completed.
func (f *fakeStatus) addFailed(source, ref, message string, completed time.Time) {
	key := source + "|" + ref
	f.earlier[key] = append(f.earlier[key], postgres.IngestActionState{ID: message + "-failed", MessageID: message, State: "failed", LastError: "refused", CompletedAt: completed})
}

// setError records an action's last_error, e.g. "not_found" for a move whose message was gone.
func (f *fakeStatus) setError(source, ref, message, lastError string) {
	key := source + "|" + ref
	if f.lastErrors[key] == nil {
		f.lastErrors[key] = map[string]string{}
	}
	f.lastErrors[key][message] = lastError
}

func (f *fakeStatus) set(source, ref, message, state string) {
	key := source + "|" + ref
	if f.states[key] == nil {
		f.states[key] = map[string]string{}
	}
	f.states[key][message] = state
}

// finish moves every action of (source, ref) to state.
func (f *fakeStatus) finish(source, ref, state string) {
	for message := range f.states[source+"|"+ref] {
		f.states[source+"|"+ref][message] = state
	}
}

func (f *fakeStatus) IngestActionStatus(_ context.Context, _ identity.AccountID, source, ref string) ([]postgres.IngestActionState, error) {
	result := append([]postgres.IngestActionState(nil), f.earlier[source+"|"+ref]...)
	for message, state := range f.states[source+"|"+ref] {
		result = append(result, postgres.IngestActionState{ID: message, MessageID: message, State: state, LastError: f.lastErrors[source+"|"+ref][message]})
	}
	return result, nil
}

// summary renders actions as "move m1 → Plainpost/Snoozed", "move m1 → inbox", "unread m2".
func (f *fakeActions) summary() []string {
	var lines []string
	for _, action := range f.actions {
		switch action.Kind {
		case ingest.ActionSetSeen:
			lines = append(lines, "unread "+action.MessageID)
		default:
			destination := action.DestinationPath
			if destination == "" {
				destination = action.DestinationRole
			}
			lines = append(lines, "move "+action.MessageID+" → "+destination)
		}
	}
	return lines
}

type fakeEvents struct{ events []notification.Event }

func (f *fakeEvents) PublishEvent(_ context.Context, _ notification.EventTx, _ string, ev notification.Event) error {
	f.events = append(f.events, ev)
	return nil
}

type fakeJobs struct {
	dueNow, failed []string
	notScheduled   bool // the job already left 'scheduled' (it came due, or was cancelled)
}

func (f *fakeJobs) MakeScheduledJobDueInTx(_ context.Context, _ pgx.Tx, _ identity.AccountID, jobID string, _ time.Time) (bool, error) {
	f.dueNow = append(f.dueNow, jobID)
	return true, nil
}

func (f *fakeJobs) FailScheduledJobInTx(_ context.Context, _ pgx.Tx, _ identity.AccountID, jobID, reason string) (bool, error) {
	if f.notScheduled {
		return false, nil
	}
	f.failed = append(f.failed, jobID+": "+reason)
	return true, nil
}

type fakeSnoozes struct {
	inbox   postgres.ThreadInbox
	rows    map[string]postgres.Snooze
	present []postgres.SnoozeRef // in the folder
	inInbox []postgres.SnoozeRef // back in the Inbox
	// cancelPending is the status fake whose pending actions CancelPendingIngestActionsInTx ends.
	cancelPending *fakeStatus
	stranded      []string // the job IDs StrandedSnoozes walks, newest first
	strandedAsked []string // the cursor's job of each StrandedSnoozes call
	touched       []string // TouchEndedSnoozeInTx's jobs
}

func newFakeSnoozes() *fakeSnoozes {
	return &fakeSnoozes{
		inbox: postgres.ThreadInbox{LogicalMailbox: testLogical, ThreadID: "T", Subject: "Plans", Sender: "Ada",
			Refs: []postgres.SnoozeRef{{MessageID: "m1", RFCMessageID: "<m1@x>"}, {MessageID: "m2", RFCMessageID: "<m2@x>"}}},
		rows: map[string]postgres.Snooze{},
	}
}

func (f *fakeSnoozes) InboxThreadMembers(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, message mail.MessageID) (postgres.ThreadInbox, error) {
	for _, ref := range f.inbox.Refs {
		if ref.MessageID == string(message) {
			return f.inbox, nil
		}
	}
	return postgres.ThreadInbox{}, mail.ErrNotFound
}

func (f *fakeSnoozes) InsertSnooze(_ context.Context, _ pgx.Tx, s postgres.Snooze) error {
	f.rows[s.JobID] = s
	return nil
}

func (f *fakeSnoozes) ThreadHasLiveSnooze(_ context.Context, _ pgx.Tx, _ identity.AccountID, logical identity.LogicalMailboxID, threadID string) (bool, error) {
	for _, s := range f.rows {
		if s.LogicalMailbox == logical && s.ThreadID == threadID &&
			(s.State == postgres.SnoozeAwaitingFolder || s.State == postgres.SnoozeActive || s.State == postgres.SnoozeReturning) {
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeSnoozes) SnoozeByJob(_ context.Context, _ identity.AccountID, jobID string) (postgres.Snooze, error) {
	s, ok := f.rows[jobID]
	if !ok {
		return postgres.Snooze{}, mail.ErrNotFound
	}
	return s, nil
}

func (f *fakeSnoozes) SetSnoozeState(_ context.Context, _ pgx.Tx, _ identity.AccountID, jobID, to string, from ...string) (bool, error) {
	s, ok := f.rows[jobID]
	if !ok {
		return false, nil
	}
	for _, state := range from {
		if s.State == state {
			s.State = to
			f.rows[jobID] = s
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeSnoozes) SetSnoozeFolder(_ context.Context, _ pgx.Tx, _ identity.AccountID, jobID, folder string) error {
	s := f.rows[jobID]
	s.FolderPath = folder
	f.rows[jobID] = s
	return nil
}

func (f *fakeSnoozes) SetSnoozeWake(_ context.Context, _ pgx.Tx, _ identity.AccountID, jobID string, wakeAt time.Time, mode string) error {
	s := f.rows[jobID]
	s.WakeAt = wakeAt
	s.Mode = mode
	f.rows[jobID] = s
	return nil
}

func (f *fakeSnoozes) AwaitingFolderSnoozes(context.Context, int) ([]postgres.Snooze, error) {
	var result []postgres.Snooze
	for _, s := range f.rows {
		if s.State == postgres.SnoozeAwaitingFolder {
			result = append(result, s)
		}
	}
	return result, nil
}

func (f *fakeSnoozes) RefsStillInFolder(context.Context, identity.AccountID, identity.LogicalMailboxID, string, []postgres.SnoozeRef) ([]postgres.SnoozeRef, error) {
	return f.present, nil
}

func (f *fakeSnoozes) RefsInInbox(context.Context, identity.AccountID, identity.LogicalMailboxID, []postgres.SnoozeRef) ([]postgres.SnoozeRef, error) {
	return f.inInbox, nil
}

func (f *fakeSnoozes) WakeableSnoozes(_ context.Context, _ pgx.Tx, _ identity.AccountID, threadID string, references []string) ([]postgres.Snooze, error) {
	var result []postgres.Snooze
	for _, s := range f.rows {
		if s.State != postgres.SnoozeActive {
			continue
		}
		match := threadID != "" && s.ThreadID == threadID
		for _, ref := range s.Refs {
			for _, reference := range references {
				match = match || ref.RFCMessageID == reference
			}
		}
		if match {
			result = append(result, s)
		}
	}
	return result, nil
}

func (f *fakeSnoozes) MarkReplyWake(ctx context.Context, tx pgx.Tx, account identity.AccountID, jobID string) error {
	if err := f.MarkEarlyWake(ctx, tx, account, jobID); err != nil {
		return err
	}
	s := f.rows[jobID]
	s.WakeReason = postgres.SnoozeWakeReply
	f.rows[jobID] = s
	return nil
}

func (f *fakeSnoozes) MarkEarlyWake(_ context.Context, _ pgx.Tx, _ identity.AccountID, jobID string) error {
	s, ok := f.rows[jobID]
	if !ok || s.State != postgres.SnoozeActive {
		return mail.ErrNotFound
	}
	s.EarlyWake = true
	f.rows[jobID] = s
	return nil
}

func (f *fakeSnoozes) RecentlyFinishedSnoozes(context.Context, time.Time, int) ([]postgres.Snooze, error) {
	var result []postgres.Snooze
	for _, s := range f.rows {
		switch s.State {
		case postgres.SnoozeReturned, postgres.SnoozeCancelled, postgres.SnoozeFailed:
			result = append(result, s)
		}
	}
	return result, nil
}

// StrandedSnoozes is every ended snooze in stranded (the slow sweep's answer), in order, after
// the cursor's job; the fake ignores the window.
func (f *fakeSnoozes) StrandedSnoozes(_ context.Context, _ time.Time, after postgres.SnoozeCursor, limit int) ([]postgres.Snooze, error) {
	f.strandedAsked = append(f.strandedAsked, after.JobID)
	var result []postgres.Snooze
	seen := after.JobID == ""
	for _, job := range f.stranded {
		if !seen {
			seen = job == after.JobID
			continue
		}
		if len(result) < limit {
			result = append(result, f.rows[job])
		}
	}
	return result, nil
}

func (f *fakeSnoozes) TouchEndedSnoozeInTx(_ context.Context, _ pgx.Tx, _ identity.AccountID, jobID string) error {
	f.touched = append(f.touched, jobID)
	return nil
}

func (f *fakeSnoozes) LiveSnoozeRefKeys(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, except string) (map[string]bool, error) {
	held := map[string]bool{}
	for job, s := range f.rows {
		if job == except || (s.State != postgres.SnoozeAwaitingFolder && s.State != postgres.SnoozeActive && s.State != postgres.SnoozeReturning) {
			continue
		}
		for _, ref := range s.Refs {
			for _, key := range []string{ref.MessageID, ref.RFCMessageID} {
				if key != "" {
					held[key] = true
				}
			}
		}
	}
	return held, nil
}

// cancelPending, when set, is the status fake whose pending actions a rescue cancels.
func (f *fakeSnoozes) CancelPendingIngestActionsInTx(_ context.Context, _ pgx.Tx, _ identity.AccountID, source, ref string) (int, error) {
	if f.cancelPending == nil {
		return 0, nil
	}
	cancelled := 0
	for message, state := range f.cancelPending.states[source+"|"+ref] {
		if state == "pending" {
			f.cancelPending.states[source+"|"+ref][message] = "failed"
			cancelled++
		}
	}
	return cancelled, nil
}

// fakeSilencer answers SnoozeReturnSilenced: silenced for the listed message IDs, or err.
type fakeSilencer struct {
	silenced map[string]bool
	err      error
	asked    []string
}

func (f *fakeSilencer) SnoozeReturnSilenced(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, _, messageID string) (bool, error) {
	f.asked = append(f.asked, messageID)
	if f.err != nil {
		return false, f.err
	}
	return f.silenced[messageID], nil
}

// fakeSenders is the wake hook's own-address set and rule records.
type fakeSenders struct {
	own      []string
	rules    [][]byte
	identity string
	err      error // every read's answer when set
	reads    int
}

func (f *fakeSenders) FollowUpOwnAddresses(context.Context, pgx.Tx, identity.AccountID, identity.LogicalMailboxID) ([]string, error) {
	f.reads++
	return f.own, f.err
}

func (f *fakeSenders) RuleRecordsTx(context.Context, pgx.Tx, identity.AccountID) ([][]byte, error) {
	f.reads++
	return f.rules, f.err
}

func (f *fakeSenders) ProviderIdentityTx(context.Context, pgx.Tx, identity.AccountID, identity.LogicalMailboxID) (string, error) {
	return f.identity, f.err
}

// fakeSync is the sync fence: each call runs onSync (the folder's copies reach the projection).
type fakeSync struct {
	calls  int
	err    error
	onSync func()
	// folders are each scoped fence's folders (NS-P2).
	folders [][]string
}

func (f *fakeSync) RequestMailboxSync(ctx context.Context, account identity.AccountID, _ identity.LogicalMailboxID, folders []string) error {
	f.folders = append(f.folders, folders)
	return f.RequestProviderSync(ctx, account)
}

func (f *fakeSync) RequestProviderSync(context.Context, identity.AccountID) error {
	f.calls++
	if f.err != nil {
		return f.err
	}
	if f.onSync != nil {
		f.onSync()
	}
	return nil
}

type fakeRecords struct {
	payloads map[string][]byte
	err      error
	device   identity.DeviceID
}

func (f *fakeRecords) WriteReminderReturn(_ context.Context, _ pgx.Tx, _ identity.AccountID, jobID string, payload []byte, node identity.DeviceID) error {
	if f.err != nil {
		return f.err
	}
	if f.payloads == nil {
		f.payloads = map[string][]byte{}
	}
	f.payloads[jobID], f.device = payload, node
	return nil
}
