package ffi

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/engine/wake"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Auto Done in the core (docs/plans/2026-11-29-auto-done-in-core-design.md): the autoDone member of the writer's
// wake group marks Done (archives, as the rule's) the Inbox mail a Smart Inbox label with Auto Done gave its label,
// on every device's writer core, Direct and Node-backed accounts alike. It is the port of the Swift
// AutoDoneCoordinator's pass:
//   - the newest candidates (AutoDoneCandidates), 50 at a time;
//   - per candidate, its conversation's other Inbox messages not yet logged; the conversation is skipped when
//     AutoDoneConversation blocks it, and held (looked at again after heldDelay) while the host has it open or a reply
//     draft names it (SetAutoDoneHost's holds, while their lease lasts if they have one; the saved reply drafts);
//   - each message is archived (a store-first MailboxAction with the rule's actor and a stable operation ID), then
//     logged (MarkAutoDone); the first failure stops that conversation, and it and its candidate wait retryDelay.
//
// Nudges: SetAILabels, a label write that turns Auto Done on, a Direct pass's end, a Node mirror commit, an
// auto_done.v1 pull, SetAutoDoneHost. One pass at a time; a nudge during a pass runs one more (wake.Task).

const (
	// autoDoneRetryDelay is a failed archive's next try: store changes come fast, and this one may be why.
	autoDoneRetryDelay = 10 * time.Minute
	// autoDoneHeldDelay is when a held conversation is looked at again (not every close changes the store).
	autoDoneHeldDelay = time.Minute
	// autoDoneBatch is how many candidates a read takes.
	autoDoneBatch = 50
	// autoDoneSafetyGap is the loop's pass without a nudge: a backstop, not a poll.
	autoDoneSafetyGap = 30 * time.Minute
	// The saved reply drafts' ID prefix and creator (the apps' local drafts).
	autoDoneDraftPrefix  = "drf_"
	autoDoneDraftCreator = "local-user"
)

// autoDoneNow is the loop's clock (a test moves it).
var autoDoneNow = time.Now

// autoDoneArchiveFault, in tests, stands in for a message's archive: its answer ("" went) instead of the route's.
var autoDoneArchiveFault func(messageID string) string

// autoDoneState is the loop's state on one core.
type autoDoneState struct {
	nudge wake.Signal

	mu sync.Mutex
	// added: the member is in the wake group.
	added bool
	// messages and keys are the host's holds until holdUntil (zero: until the host's next call).
	messages  map[string]bool
	keys      map[string]bool
	holdUntil time.Time
	// retryAt is each failed message's next try (its candidate's too).
	retryAt map[string]time.Time
	// generation counts the resets (resetAutoDone): a pass that began before one doesn't write its retries back.
	generation uint64
	// failing: a failed message waits for its next try (AutoDoneStatus).
	failing bool
	// lastFailure is why the last archive failed, for diagnosis.
	lastFailure string
}

func init() {
	registerSubmit(submitSpec{Kind: api.SetAutoDoneHostKind, Has: func(r api.Request) bool { return r.SetAutoDoneHost != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, _ bool) api.ResponseEnvelope {
			return c.withDefinitionStore(ctx, api.SetAutoDoneHostKind, func(ctx context.Context, db *sqlite.DB) api.ResponseEnvelope {
				return c.setAutoDoneHost(ctx, db, *request.SetAutoDoneHost)
			})
		},
	})
	registerSubmit(submitSpec{Kind: api.AutoDoneStatusKind, Has: func(r api.Request) bool { return r.AutoDoneStatus != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, _ bool) api.ResponseEnvelope {
			if c.config.Role != api.CoreRoleWriter {
				return errorResponse(api.CoreErrorCodeForbidden, api.AutoDoneStatusKind+" needs the writer core")
			}
			c.autoDone.mu.Lock()
			failing := c.autoDone.failing
			c.autoDone.mu.Unlock()
			return okResponse(api.Result{AutoDoneStatusResult: &api.AutoDoneStatusResult{Failing: failing}})
		},
	})
	registerBounds("setAutoDoneHost", func(r api.Request, b *bounds) {
		s := r.SetAutoDoneHost
		if s == nil {
			return
		}
		b.items("messageIDs", len(s.MessageIDs), 0, api.SetAutoDoneHostMessageIDsMaxItems)
		for _, id := range s.MessageIDs {
			b.text("messageIDs[]", id, api.SetAutoDoneHostMessageIDsItemMinLength, api.SetAutoDoneHostMessageIDsItemMaxLength)
		}
		b.items("conversationKeys", len(s.ConversationKeys), 0, api.SetAutoDoneHostConversationKeysMaxItems)
		for _, key := range s.ConversationKeys {
			b.text("conversationKeys[]", key, api.SetAutoDoneHostConversationKeysItemMinLength, api.SetAutoDoneHostConversationKeysItemMaxLength)
		}
		b.optionalNumber("holdSeconds", s.HoldSeconds, api.SetAutoDoneHostHoldSecondsMinimum, api.SetAutoDoneHostHoldSecondsMaximum)
	})
}

// setAutoDoneHost stores the AI switch and replaces the holds; a change, or holds let go, wakes the loop.
func (c *core) setAutoDoneHost(ctx context.Context, db *sqlite.DB, s api.SetAutoDoneHost) api.ResponseEnvelope {
	changed, err := db.SetAutoDoneHostEnabled(ctx, s.Enabled)
	if err != nil {
		return mailErrorResponse(err)
	}
	// A lease (holdSeconds) for a host in another process, which renews it while it runs (the Mac app over its
	// service); none for one in this process (the iPhone app), whose holds last until it says otherwise: a suspended
	// app can't renew while the core still runs passes in its background windows, and a quit one ends the core too.
	var holdUntil time.Time
	if s.HoldSeconds != nil {
		holdUntil = autoDoneNow().Add(time.Duration(*s.HoldSeconds) * time.Second)
	}
	messages, keys := map[string]bool{}, map[string]bool{}
	for _, id := range s.MessageIDs {
		messages[id] = true
	}
	for _, key := range s.ConversationKeys {
		keys[key] = true
	}
	a := &c.autoDone
	a.mu.Lock()
	// Letting a conversation go (closing it, or opening another in its place) may free one: look at once rather than
	// at the held timer.
	released := !autoDoneCovers(messages, a.messages) || !autoDoneCovers(keys, a.keys)
	a.messages, a.keys, a.holdUntil = messages, keys, holdUntil
	a.mu.Unlock()
	if changed || released {
		c.nudgeAutoDone()
	}
	return okResponse(api.Result{Accepted: &api.Accepted{}})
}

// autoDoneCovers is whether every hold of old is still in held.
func autoDoneCovers(held, old map[string]bool) bool {
	for id := range old {
		if !held[id] {
			return false
		}
	}
	return true
}

// addAutoDoneMember adds the autoDone loop to the core's wake group, once (the writer's first startJobs).
func (c *core) addAutoDoneMember() {
	a := &c.autoDone
	a.mu.Lock()
	added := a.added
	a.added = true
	a.mu.Unlock()
	if !added {
		c.jobs.loops.Add("autoDone", wake.Loop{Nudge: &a.nudge, Gap: autoDoneSafetyGap}, c.autoDonePass)
	}
}

// nudgeAutoDone wakes the loop: something may have made (or freed) a candidate.
func (c *core) nudgeAutoDone() {
	if c.config.Role == api.CoreRoleWriter {
		c.autoDone.nudge.Notify()
	}
}

// resetAutoDone forgets the retries of a store that went (ResetStore's swap): its messages aren't this store's.
func (c *core) resetAutoDone() {
	a := &c.autoDone
	a.mu.Lock()
	a.retryAt, a.failing = nil, false
	a.generation++
	a.mu.Unlock()
	c.nudgeAutoDone()
}

// autoDoneCandidate is a candidate with its label.
type autoDoneCandidate = sqlite.AutoDoneCandidate

// autoDonePass is the loop's pass: how soon it wants the next one (a retry or a held conversation), zero for no wish.
func (c *core) autoDonePass(ctx context.Context) time.Duration {
	if c.config.Role != api.CoreRoleWriter {
		return 0
	}
	a := &c.autoDone
	enabled, ok := withWriterStore(c, func(db *sqlite.DB) (bool, error) { return db.AutoDoneHostEnabled(ctx) })
	if !ok || !enabled {
		if ok {
			// AI off: no Auto Done, so nothing waits to be tried again (the line would say it will).
			a.mu.Lock()
			a.retryAt, a.failing = nil, false
			a.mu.Unlock()
		}
		return 0
	}
	a.mu.Lock()
	generation := a.generation
	retryAt := make(map[string]time.Time, len(a.retryAt))
	for id, at := range a.retryAt {
		retryAt[id] = at
	}
	a.mu.Unlock()

	attempted := map[string]bool{}
	held, marked := false, false
	drafts := c.autoDoneDraftKeys(ctx)
	tc, ok := withWriterStore(c, func(db *sqlite.DB) (sqlite.TriageContext, error) { return autoDoneTriage(ctx, db) })
	if !ok {
		return autoDoneHeldDelay
	}
	for ctx.Err() == nil {
		limit := autoDoneBatch + len(retryAt) + len(attempted)
		found, ok := withWriterStore(c, func(db *sqlite.DB) ([]autoDoneCandidate, error) {
			return db.AutoDoneCandidates(ctx, tc, limit, nil)
		})
		if !ok {
			break
		}
		now := autoDoneNow()
		var batch []autoDoneCandidate
		for _, candidate := range found {
			if attempted[candidate.MessageID] || retryAt[candidate.MessageID].After(now) {
				continue
			}
			batch = append(batch, candidate)
			if len(batch) == autoDoneBatch {
				break
			}
		}
		if len(batch) == 0 {
			break
		}
		for _, candidate := range batch {
			if ctx.Err() != nil {
				break
			}
			if attempted[candidate.MessageID] {
				continue
			}
			attempted[candidate.MessageID] = true
			conversation, keys, blocked, ok := c.autoDoneConversation(ctx, tc, candidate, attempted)
			if !ok || blocked {
				continue // unreadable counts as kept
			}
			if c.autoDoneHeld(conversation, keys, drafts) {
				held = true
				continue
			}
			if c.autoDoneMark(ctx, conversation, candidate, retryAt) {
				marked = true
			}
		}
	}
	if marked {
		c.requestUserRecordPass() // a Node-backed account's auto_done.v1 records go now
	}
	// A try that is due and wasn't a candidate any more has nothing left to wait for.
	now := autoDoneNow()
	for id, at := range retryAt {
		if !at.After(now) && !attempted[id] {
			delete(retryAt, id)
		}
	}
	a.mu.Lock()
	if a.generation == generation {
		a.retryAt = retryAt
		a.failing = len(retryAt) > 0
	}
	a.mu.Unlock()
	var next time.Duration
	for _, at := range retryAt {
		if wait := max(at.Sub(now), time.Millisecond); next == 0 || wait < next {
			next = wait
		}
	}
	if held && (next == 0 || autoDoneHeldDelay < next) {
		next = autoDoneHeldDelay
	}
	return next
}

// autoDoneConversation is candidate's conversation as Auto Done takes it: its other Inbox messages not yet logged,
// then the candidate (each marked attempted), whether it is blocked, and its keys. ok false when it can't be read.
func (c *core) autoDoneConversation(ctx context.Context, tc sqlite.TriageContext, candidate autoDoneCandidate,
	attempted map[string]bool) ([]string, []string, bool, bool) {
	type read struct {
		conversation, keys []string
		blocked            bool
	}
	out, ok := withWriterStore(c, func(db *sqlite.DB) (read, error) {
		siblings, err := db.ConversationSiblings(ctx, []string{candidate.MessageID},
			sqlite.SiblingCopies{Kind: "mailbox", Path: "INBOX", RequireMember: true}, sqlite.SiblingsLeftOut{})
		if err != nil {
			return read{}, err
		}
		others := make([]string, 0, len(siblings[candidate.MessageID]))
		for _, sibling := range siblings[candidate.MessageID] {
			others = append(others, sibling.ID)
		}
		logged, err := db.AutoDoneLogged(ctx, others)
		if err != nil {
			return read{}, err
		}
		done := map[string]bool{}
		for _, id := range logged {
			done[id] = true
		}
		var r read
		for _, id := range others {
			if !done[id] {
				r.conversation = append(r.conversation, id)
			}
		}
		for _, id := range others {
			attempted[id] = true
		}
		r.conversation = append(r.conversation, candidate.MessageID)
		// One message the person wants kept keeps them all.
		r.blocked, r.keys, err = db.AutoDoneConversation(ctx, tc, candidate.LabelID, r.conversation)
		return r, err
	})
	return out.conversation, out.keys, out.blocked, ok
}

// autoDoneTriage is the context Auto Done reads with: the registered accounts' own addresses (a conversation the
// account wrote in is kept) and the stored definitions (the senders pinned to Important), as the Swift
// coordinator's coreTriageContext.
func autoDoneTriage(ctx context.Context, db *sqlite.DB) (sqlite.TriageContext, error) {
	accounts, err := db.RegistryAccounts(ctx)
	if err != nil {
		return sqlite.TriageContext{}, err
	}
	tc := sqlite.TriageContext{Stored: sqlite.TriageParts{Splits: true, Overrides: true, Returns: true},
		Now: autoDoneNow(), Location: time.Local}
	for _, a := range accounts {
		tc.Accounts = append(tc.Accounts, sqlite.TriageAccount{AccountID: a.ID, Address: a.Email})
	}
	return tc, nil
}

// autoDoneDraftKeys are the conversations the saved reply drafts answer (ReplyDraftThreads): a pass holds them.
func (c *core) autoDoneDraftKeys(ctx context.Context) map[string]bool {
	threads, _ := withWriterStore(c, func(db *sqlite.DB) ([]sqlite.ReplyDraftThread, error) {
		return db.ReplyDraftThreads(ctx, autoDoneDraftPrefix, autoDoneDraftCreator)
	})
	out := map[string]bool{}
	for _, t := range threads {
		out[t.ThreadID] = true
	}
	return out
}

// autoDoneHeld is whether the person has the conversation open or a reply draft names it (the host's holds while
// their lease lasts, if they have one, and the saved reply drafts).
func (c *core) autoDoneHeld(conversation, keys []string, drafts map[string]bool) bool {
	for _, key := range keys {
		if drafts[key] {
			return true
		}
	}
	a := &c.autoDone
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.holdUntil.IsZero() && !autoDoneNow().Before(a.holdUntil) {
		return false // the lease ended: a host that quit holds nothing
	}
	for _, id := range conversation {
		if a.messages[id] {
			return true
		}
	}
	for _, key := range keys {
		if a.keys[key] {
			return true
		}
	}
	return false
}

// autoDoneMark archives then logs each of ids, stopping at the first failure: what failed and its candidate wait
// for their own next try. The log says which ones are done. It reports whether it logged any.
func (c *core) autoDoneMark(ctx context.Context, ids []string, candidate autoDoneCandidate, retryAt map[string]time.Time) (marked bool) {
	for _, id := range ids {
		if ctx.Err() != nil {
			return marked
		}
		if failure := c.autoDoneArchive(ctx, id); failure != "" {
			next := autoDoneNow().Add(autoDoneRetryDelay)
			retryAt[id], retryAt[candidate.MessageID] = next, next
			c.autoDone.mu.Lock()
			c.autoDone.lastFailure = failure
			c.autoDone.mu.Unlock()
			c.log(api.LogEventLevelInfo, "auto done: "+failure, "")
			// Its store-first change wrote leftInbox as it took the Inbox copy out; the failure put the copy back, so
			// the row would keep the retry away for good.
			withWriterStore(c, func(db *sqlite.DB) (bool, error) { return db.ForgetAutoDoneLeftInbox(context.WithoutCancel(ctx), id) })
			return marked
		}
		account := candidate.AccountID
		if owner, ok := withWriterStore(c, func(db *sqlite.DB) (string, error) { return db.AccountOfMessage(ctx, id) }); ok && owner != "" {
			account = owner
		}
		fresh, ok := withWriterStore(c, func(db *sqlite.DB) (bool, error) {
			return db.MarkAutoDone(context.WithoutCancel(ctx), id, candidate.LabelID, account)
		})
		if !ok {
			c.log(api.LogEventLevelWarning, "auto done: the log didn't take "+id, "")
		}
		marked = marked || fresh
	}
	for _, id := range ids {
		delete(retryAt, id)
	}
	return marked
}

// autoDoneArchive is the rule's archive of messageID (TF-14): the store-first MailboxAction the Mac's coordinator
// sent, journaled through the router with the rule's actor and no undo window, so Direct and Node-backed accounts
// archive alike and the activity log has the rule's entry. The operation ID is stable per message and try, so a
// repeat (a crash before the log) is the same operation. It answers why it failed ("" when it went).
func (c *core) autoDoneArchive(ctx context.Context, messageID string) string {
	if autoDoneArchiveFault != nil {
		return autoDoneArchiveFault(messageID)
	}
	owner, ok := withWriterStore(c, func(db *sqlite.DB) (string, error) { return db.AccountOfMessage(ctx, messageID) })
	if !ok || owner == "" {
		return "message " + messageID + " isn't stored"
	}
	operationID, ok := withWriterStore(c, func(db *sqlite.DB) (string, error) { return autoDoneOperationID(ctx, db, messageID) })
	if !ok {
		return "no operation ID for " + messageID
	}
	window := int64(0)
	actor := ruleActor
	envelope := api.RequestEnvelope{Actor: &actor, Request: api.Request{MailboxAction: &api.MailboxAction{
		AccountID: owner, MessageID: messageID, Action: api.MailboxActionActionArchive, OperationID: &operationID,
		UndoWindowMs: &window}}}
	response := c.dispatch(ctx, envelope, true)
	if !response.Ok {
		if response.Error != nil {
			return string(response.Error.Code) + ": " + response.Error.Message
		}
		return "the archive failed"
	}
	if d := response.Result; d != nil && d.MailIntentDispatch != nil && d.MailIntentDispatch.Outcome == api.MailIntentDispatchOutcomeFailed {
		return "the archive was refused: " + deref(d.MailIntentDispatch.Failure) + " " + deref(d.MailIntentDispatch.Detail)
	}
	return ""
}

// autoDoneOperationID is messageID's archive operation: the first of its stable IDs whose journal row didn't fail,
// so a retry after a failed try journals a new row and a repeat of one still going is the same operation.
func autoDoneOperationID(ctx context.Context, db *sqlite.DB, messageID string) (string, error) {
	return autoDoneOperationIDWith(messageID, func(id string) (bool, error) {
		record, err := db.MailIntent(ctx, id)
		return record != nil && record.State == sqlite.MailIntentFailed, err
	})
}

// autoDoneAttemptID is messageID's stable archive operation ID for its try attempt.
func autoDoneAttemptID(messageID string, attempt uint64) string {
	return router.OperationIDDerivedFrom("plainpost.auto-done\x00" + messageID + "\x00" + strconv.FormatUint(attempt, 10))
}

// autoDoneOperationIDWith is autoDoneOperationID over failed (whether an ID's journal row failed). A try is journaled
// only once every earlier one failed, so the failed tries are a prefix of the attempts: it finds the first one left
// by doubling, then halving (a few reads, however many tries failed), and never answers a failed try's ID, which the
// journal would answer `failed` again for good.
func autoDoneOperationIDWith(messageID string, failed func(string) (bool, error)) (string, error) {
	isFailed := func(attempt uint64) (bool, error) { return failed(autoDoneAttemptID(messageID, attempt)) }
	// low is a failed try (or -1 as none); high one that isn't.
	low, high := int64(-1), uint64(0)
	for {
		did, err := isFailed(high)
		if err != nil {
			return "", err
		}
		if !did {
			break
		}
		low = int64(high)
		high = high*2 + 1
	}
	for uint64(low+1) < high {
		mid := uint64(low+1) + (high-uint64(low+1))/2
		did, err := isFailed(mid)
		if err != nil {
			return "", err
		}
		if did {
			low = int64(mid)
		} else {
			high = mid
		}
	}
	return autoDoneAttemptID(messageID, high), nil
}

// withWriterStore runs f on the writer's store, held for f only (the archive takes it again itself); ok false when
// no store is open or f failed.
func withWriterStore[T any](c *core, f func(*sqlite.DB) (T, error)) (T, bool) {
	release := c.useStore()
	defer release()
	var zero T
	if c.sync.store == nil {
		return zero, false
	}
	out, err := f(c.sync.store)
	if err != nil {
		return zero, false
	}
	return out, true
}
