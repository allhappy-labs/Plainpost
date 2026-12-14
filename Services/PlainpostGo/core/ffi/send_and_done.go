package ffi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"sync/atomic"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/engine/wake"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/policy/schedule"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/mailactionsv1"
)

// Send & Done in the core (docs/plans/2026-11-29-parity-core-design.md, section 1): ArmSendAndDone keeps "once these
// sends went out, mark this conversation Done" as an obligation in the store (sqlite/send_and_done.go), and the
// writer's sendAndDone member of the wake group keeps it, on the Mac service (the app may be closed) and in the
// iPhone's core (its foreground and RunFor windows):
//   - what the Done takes is read at the first arm, with the shell's reach (what its window hid): a reply that lands
//     later stays, and one no longer in the Inbox at the Done is skipped;
//   - the core tells a send's route: a job of this core's core_jobs is a device send, else a Node-backed account's
//     is the Node's scheduled_send;
//   - a device send: done is sent; waiting to try again is handed to the core's scheduler (the Mac's "Sending
//     later"), so the Done is made; failed, or gone (CancelJob deletes a scheduled row), is not sent;
//   - a Node send: listed past its due time is queued on the Node, so the Done is made, as is done; cancelled or
//     failed is not sent (a failure that may have sent is no send a Done can trust); a job not listed
//     sendAndDoneUnlisted after the arm never landed;
//   - every send gone: the person's archive of the snapshot (one PerformAction with the arm's undo window and the
//     undo title "Done", whose undo entry is the Done's Undo);
//   - CancelJob and CancelScheduledMail end the arms that name the job (cancelled): Undo Send takes the Done back;
//   - an arm none of whose ends came within schedule.MissedSendAfter ends expired.
//
// Every write after the first is a compare-and-set on the record's version, so a pass never writes back over a
// cancel, and each end is told once (a SendAndDoneEnded event); the ended record stays sendAndDoneKept for
// SendAndDoneStatus, then a pass drops it. Nudges: an arm, a send job's end (the runner's events), a cancel, and a
// Node mirror commit while a Node send is awaited. Waits back off; a wait on the Node never holds a RunFor window.

const (
	// sendAndDoneDueMargin: a send is looked at this long after its job's due time (the runner claims it then).
	sendAndDoneDueMargin = 2 * time.Second
	// sendAndDoneFirstWait and sendAndDoneLongestWait bound the back-off on a device send going out.
	sendAndDoneFirstWait   = time.Second
	sendAndDoneLongestWait = 30 * time.Second
	// sendAndDoneNodeGap is the least time between two reads of an account's Node listing, whatever the nudges.
	sendAndDoneNodeGap = 5 * time.Second
	// sendAndDoneNodeFirstWait and sendAndDoneNodeLongestWait bound the back-off on the Node (not listed yet, or not
	// reachable).
	sendAndDoneNodeFirstWait   = 5 * time.Second
	sendAndDoneNodeLongestWait = 5 * time.Minute
	// sendAndDoneStoreWait is the next look when the store couldn't be read.
	sendAndDoneStoreWait = 30 * time.Second
	// sendAndDoneUnlisted: a Node job not listed this long after the arm never landed.
	sendAndDoneUnlisted = time.Minute
	// sendAndDoneKept is how long an ended record answers SendAndDoneStatus.
	sendAndDoneKept = 10 * time.Minute
	// sendAndDoneSafetyGap is the loop's pass without a nudge: a backstop, not a poll.
	sendAndDoneSafetyGap = 30 * time.Minute
	// sendAndDoneUndoTitle is the Done's undo entry's title, the one the Mac's Done toast has.
	sendAndDoneUndoTitle = "Done"
	// sendAndDoneArmTries bounds an arm's compare-and-set against a pass writing the same record.
	sendAndDoneArmTries = 8
)

// sendAndDoneNow is the loop's clock (a test moves it).
var sendAndDoneNow = time.Now

// sendAndDoneNodeJob is one job of a Node listing.
type sendAndDoneNodeJob struct {
	State string
	DueAt time.Time
}

// sendAndDoneNodeJobs, in tests, stands in for the Node's listing of an account's sendLater jobs: ok false is a Node
// that couldn't be asked.
var sendAndDoneNodeJobs func(accountID string) (jobs map[string]sendAndDoneNodeJob, ok bool)

// sendAndDoneState is the loop's state on one core.
type sendAndDoneState struct {
	nudge wake.Signal
	mu    sync.Mutex
	added bool
	// waits counts each arm's looks that found a send still going, for the back-off (by arm ID).
	waits map[string]int
	// listedAt is when each account's Node listing was last read (sendAndDoneNodeGap).
	listedAt map[string]time.Time
	// holds: the last pass waits on a device send, this core's own work, which holds a RunFor window open; a wait on
	// the Node doesn't (Loop.Holds).
	holds atomic.Bool
	// nodeArms: the last pass left an arm waiting on a Node send, so a Node mirror commit nudges.
	nodeArms atomic.Bool
}

// backoff is first doubled per earlier wait, at most longest.
func backoff(waits int, first, longest time.Duration) time.Duration {
	d := first
	for i := 0; i < waits && d < longest; i++ {
		d *= 2
	}
	return min(d, longest)
}

func init() {
	registerSubmit(submitSpec{Kind: api.ArmSendAndDoneKind, Has: func(r api.Request) bool { return r.ArmSendAndDone != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, _ bool) api.ResponseEnvelope {
			return c.withDefinitionStore(ctx, api.ArmSendAndDoneKind, func(ctx context.Context, db *sqlite.DB) api.ResponseEnvelope {
				return c.armSendAndDone(ctx, db, *request.ArmSendAndDone)
			})
		},
	})
	registerRead(readSpec{
		Kind:        api.SendAndDoneStatusKind,
		Uncancelled: always,
		Has:         func(r api.Request) bool { return r.SendAndDoneStatus != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			record, found, err := db.SendAndDone(ctx, r.SendAndDoneStatus.ID)
			if err != nil {
				return api.Result{}, err
			}
			if !found {
				return api.Result{}, notFound("no Send & Done " + r.SendAndDoneStatus.ID)
			}
			out := &api.SendAndDoneStatusResult{AccountID: record.AccountID, MessageID: record.MessageID, Armed: record.Armed(),
				UndoEntryID: optional(record.UndoEntryID), Failure: optional(record.Failure)}
			if !record.Armed() {
				outcome := api.SendAndDoneOutcome(record.Outcome)
				out.Outcome = &outcome
			}
			return api.Result{SendAndDoneStatusResult: out}, nil
		},
	})
	registerBounds("armSendAndDone", func(r api.Request, b *bounds) {
		s := r.ArmSendAndDone
		if s == nil {
			return
		}
		b.text("id", s.ID, api.ArmSendAndDoneIDMinLength, api.ArmSendAndDoneIDMaxLength)
		b.text("accountID", s.AccountID, api.ArmSendAndDoneAccountIDMinLength, api.ArmSendAndDoneAccountIDMaxLength)
		b.text("messageID", s.MessageID, api.ArmSendAndDoneMessageIDMinLength, api.ArmSendAndDoneMessageIDMaxLength)
		b.items("sends", len(s.Sends), 0, api.ArmSendAndDoneSendsMaxItems)
		for _, send := range s.Sends {
			b.text("sends[].jobID", send.JobID, api.SendAndDoneSendJobIDMinLength, api.SendAndDoneSendJobIDMaxLength)
		}
		b.optionalNumber("undoWindowMs", s.UndoWindowMs, api.ArmSendAndDoneUndoWindowMsMinimum, api.ArmSendAndDoneUndoWindowMsMaximum)
		conversationLeftOutBounds(b, s.LeftOut)
	})
	registerBounds("sendAndDoneStatus", func(r api.Request, b *bounds) {
		if s := r.SendAndDoneStatus; s != nil {
			b.text("id", s.ID, api.SendAndDoneStatusIDMinLength, api.SendAndDoneStatusIDMaxLength)
		}
	})
}

// armSendAndDone stores the arm, its snapshot read now with the shell's reach, and wakes the loop, which makes a Done
// with no sends at once. An arm of an ID still waiting keeps its snapshot and adds the sends it didn't name (a later
// arm never drops a send: a no-sends arm after a job's arm still waits for the job); an ended one stays as it ended.
func (c *core) armSendAndDone(ctx context.Context, db *sqlite.DB, s api.ArmSendAndDone) api.ResponseEnvelope {
	if !validSendAndDoneID(s.ID) {
		return errorResponse(api.CoreErrorCodeInvalidRequest, "a Send & Done ID is letters, digits, '.', '_' and '-'")
	}
	sends := make([]sqlite.SendAndDoneSend, 0, len(s.Sends))
	for _, send := range s.Sends {
		route, err := sendAndDoneRoute(ctx, db, s.AccountID, send.JobID)
		if err != nil {
			return mailErrorResponse(err)
		}
		sends = append(sends, sqlite.SendAndDoneSend{JobID: send.JobID, Route: route})
	}
	for range sendAndDoneArmTries {
		existing, found, err := db.SendAndDone(ctx, s.ID)
		if err != nil {
			return mailErrorResponse(err)
		}
		if !found {
			takes, err := sendAndDoneTakes(ctx, db, s)
			if err != nil {
				return mailErrorResponse(err)
			}
			record := sqlite.SendAndDoneRecord{ID: s.ID, AccountID: s.AccountID, MessageID: s.MessageID, MessageIDs: takes,
				ArmedAt: sqlite.TimeSeconds(sendAndDoneNow()), Sends: sends}
			if s.UndoWindowMs != nil {
				record.UndoWindowMs = *s.UndoWindowMs
			}
			inserted, err := db.InsertSendAndDone(ctx, record)
			if err != nil {
				return mailErrorResponse(err)
			}
			if inserted {
				c.nudgeSendAndDone()
				return okResponse(api.Result{Accepted: &api.Accepted{}})
			}
			continue // armed meanwhile: merge into that one
		}
		if !existing.Armed() || existing.Making {
			return okResponse(api.Result{Accepted: &api.Accepted{}})
		}
		merged, added := mergeSendAndDoneSends(existing.Sends, sends)
		if !added {
			c.nudgeSendAndDone()
			return okResponse(api.Result{Accepted: &api.Accepted{}})
		}
		existing.Sends = merged
		wrote, err := db.UpdateSendAndDone(ctx, existing)
		if err != nil {
			return mailErrorResponse(err)
		}
		if wrote {
			c.nudgeSendAndDone()
			return okResponse(api.Result{Accepted: &api.Accepted{}})
		}
	}
	return errorResponse(api.CoreErrorCodeStoreRefused, "Send & Done "+s.ID+" kept changing; arm it again")
}

// mergeSendAndDoneSends is have with the sends of more it doesn't name, and whether there were any.
func mergeSendAndDoneSends(have, more []sqlite.SendAndDoneSend) ([]sqlite.SendAndDoneSend, bool) {
	named := map[string]bool{}
	for _, send := range have {
		named[send.JobID] = true
	}
	out := append([]sqlite.SendAndDoneSend{}, have...)
	for _, send := range more {
		if !named[send.JobID] {
			named[send.JobID] = true
			out = append(out, send)
		}
	}
	return out, len(out) > len(have)
}

// sendAndDoneRoute is where jobID runs: this core's job (device), else the Node of a Node-backed account. A Direct
// account's job that is gone was undone before the arm: as a device send, it ends cancelled.
func sendAndDoneRoute(ctx context.Context, db *sqlite.DB, account, jobID string) (string, error) {
	if _, found, err := db.LoadJob(ctx, jobID); err != nil {
		return "", err
	} else if found {
		return sqlite.SendAndDoneRouteDevice, nil
	}
	source, err := db.AccountMailSourceOf(ctx, account)
	if err != nil {
		return "", err
	}
	if source.IsNodeBacked() {
		return sqlite.SendAndDoneRouteNode, nil
	}
	return sqlite.SendAndDoneRouteDevice, nil
}

// sendAndDoneTakes is what the Done of s takes, read as the shell read what it hid (ConversationSiblings, copies
// mailbox INBOX, with s's reach and leftOut): the conversation's other copies, then the message.
func sendAndDoneTakes(ctx context.Context, db *sqlite.DB, s api.ArmSendAndDone) ([]string, error) {
	if s.Reach != nil && s.Reach.Scope == api.SendAndDoneReachScopeMessage {
		return []string{s.MessageID}, nil
	}
	requireMember := s.Reach != nil && s.Reach.RequireMember != nil && *s.Reach.RequireMember
	leftOut := sqlite.SiblingsLeftOut{Folders: map[string][]string{}}
	if s.LeftOut != nil {
		for _, f := range s.LeftOut.Folders {
			leftOut.Folders[f.AccountID] = append(leftOut.Folders[f.AccountID], f.Paths...)
		}
		leftOut.OwnAddresses = s.LeftOut.OwnAddresses
	}
	siblings, err := db.ConversationSiblings(ctx, []string{s.MessageID},
		sqlite.SiblingCopies{Kind: "mailbox", Path: "INBOX", RequireMember: requireMember}, leftOut)
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, sibling := range siblings[s.MessageID] {
		if sibling.ID != s.MessageID {
			out = append(out, sibling.ID)
		}
	}
	return append(out, s.MessageID), nil
}

func validSendAndDoneID(id string) bool {
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
			return false
		}
	}
	return id != ""
}

// addSendAndDoneMember adds the sendAndDone loop to the core's wake group, once (the writer's first startJobs).
func (c *core) addSendAndDoneMember() {
	s := &c.sendAndDone
	s.mu.Lock()
	added := s.added
	s.added = true
	s.mu.Unlock()
	if !added {
		c.jobs.loops.Add("sendAndDone", wake.Loop{Nudge: &s.nudge, Gap: sendAndDoneSafetyGap, Holds: s.holds.Load}, c.sendAndDonePass)
	}
}

// nudgeSendAndDone wakes the loop: a send may have ended.
func (c *core) nudgeSendAndDone() {
	if c.config.Role == api.CoreRoleWriter {
		c.sendAndDone.nudge.Notify()
	}
}

// nudgeSendAndDoneForNode wakes the loop for a Node's change (a mirror commit), only while a Node send is awaited;
// the listing it reads is rate-limited per account (sendAndDoneNodeGap).
func (c *core) nudgeSendAndDoneForNode() {
	if c.sendAndDone.nodeArms.Load() {
		c.nudgeSendAndDone()
	}
}

// cancelSendAndDone ends the arms waiting on jobID as cancelled: the send was undone. One whose Done is being made
// stays: its sends already went. The caller holds the store.
func (c *core) cancelSendAndDone(ctx context.Context, jobID string) {
	db := c.sync.store
	if db == nil || jobID == "" {
		return
	}
	ctx = context.WithoutCancel(ctx)
	records, err := db.SendAndDones(ctx)
	if err != nil {
		return
	}
	for _, record := range records {
		if !namesJob(record, jobID) {
			continue
		}
		for range sendAndDoneArmTries {
			if !record.Armed() || record.Making || c.endSendAndDone(ctx, db, record, api.SendAndDoneOutcomeCancelled, "", "") {
				break
			}
			fresh, found, err := db.SendAndDone(ctx, record.ID) // a pass wrote it meanwhile: cancel that one
			if err != nil || !found {
				break
			}
			record = fresh
		}
	}
}

func namesJob(record sqlite.SendAndDoneRecord, jobID string) bool {
	for _, send := range record.Sends {
		if send.JobID == jobID {
			return true
		}
	}
	return false
}

// endSendAndDone records record's end over the version it was read at and, once that write held, tells the host:
// false when another write (a cancel, a pass) came first, which then is the end told.
func (c *core) endSendAndDone(ctx context.Context, db *sqlite.DB, record sqlite.SendAndDoneRecord, outcome api.SendAndDoneOutcome,
	undoEntryID, failure string) bool {
	record.Outcome, record.UndoEntryID, record.Failure = string(outcome), undoEntryID, failure
	record.EndedAt = sqlite.TimeSeconds(sendAndDoneNow())
	wrote, err := db.UpdateSendAndDone(ctx, record)
	if err != nil {
		c.log(api.LogEventLevelWarning, "send and done: the end of "+record.ID+" wasn't kept: "+err.Error(), "")
		return false
	}
	if !wrote {
		return false
	}
	c.emit(api.CoreEvent{SendAndDoneEnded: &api.SendAndDoneEnded{ID: record.ID, AccountID: record.AccountID,
		MessageID: record.MessageID, Outcome: outcome, UndoEntryID: optional(undoEntryID), Failure: optional(failure)}})
	return true
}

// sendAndDoneLook is what one look at an arm wants next: a pass in wait (zero: none), and whether that wait is this
// core's own work (holds a RunFor window) or the Node's.
type sendAndDoneLook struct {
	wait  time.Duration
	holds bool
	node  bool
}

func (l *sendAndDoneLook) want(other sendAndDoneLook) {
	if other.wait <= 0 {
		return
	}
	if l.wait == 0 || other.wait < l.wait {
		l.wait = other.wait
	}
	l.holds = l.holds || other.holds
	l.node = l.node || other.node
}

// sendAndDonePass looks at every arm: ends the ones whose sends settled, marks Done the ones whose sends all went, and
// drops the ended ones past sendAndDoneKept. It answers how soon it wants the next pass (zero: no wish).
func (c *core) sendAndDonePass(ctx context.Context) time.Duration {
	if c.config.Role != api.CoreRoleWriter {
		return 0
	}
	state := &c.sendAndDone
	records, ok := withWriterStore(c, func(db *sqlite.DB) ([]sqlite.SendAndDoneRecord, error) { return db.SendAndDones(ctx) })
	if !ok {
		state.holds.Store(false)
		return sendAndDoneStoreWait
	}
	now := sendAndDoneNow()
	var next sendAndDoneLook
	listings := map[string]nodeListing{}
	armed := map[string]bool{}
	for _, record := range records {
		if ctx.Err() != nil {
			break
		}
		if !record.Armed() {
			if now.Sub(timeFromSeconds(record.EndedAt)) >= sendAndDoneKept {
				withWriterStore(c, func(db *sqlite.DB) (bool, error) { return true, db.DeleteSendAndDone(ctx, record.ID) })
			}
			continue
		}
		armed[record.ID] = true
		next.want(c.sendAndDoneStep(ctx, record, now, listings))
	}
	state.mu.Lock()
	for id := range state.waits {
		if !armed[id] {
			delete(state.waits, id)
		}
	}
	state.mu.Unlock()
	state.holds.Store(next.holds)
	state.nodeArms.Store(next.node)
	return next.wait
}

// sendAndDoneWaits is how often arm id was found still waiting; counted counts this look.
func (c *core) sendAndDoneWaits(id string, counted bool) int {
	s := &c.sendAndDone
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.waits == nil {
		s.waits = map[string]int{}
	}
	n := s.waits[id]
	if counted {
		s.waits[id] = n + 1
	}
	return n
}

// nodeListing is one account's Node listing for a pass: job ID → job; ok false when the Node couldn't be asked;
// limited when the last read was too recent (sendAndDoneNodeGap), with the wait until the next one may go.
type nodeListing struct {
	jobs    map[string]sendAndDoneNodeJob
	ok      bool
	limited time.Duration
}

// sendAndDoneStep moves one arm on and answers when to look again.
func (c *core) sendAndDoneStep(ctx context.Context, record sqlite.SendAndDoneRecord, now time.Time,
	listings map[string]nodeListing) sendAndDoneLook {
	end := func(outcome api.SendAndDoneOutcome) sendAndDoneLook {
		withWriterStore(c, func(db *sqlite.DB) (bool, error) {
			return c.endSendAndDone(context.WithoutCancel(ctx), db, record, outcome, "", ""), nil
		})
		return sendAndDoneLook{}
	}
	if record.Making { // a pass that stopped while making it (a crash): the same Done again (its key is the arm's)
		return c.makeSendAndDone(ctx, record)
	}
	armedAt := timeFromSeconds(record.ArmedAt)
	waits := c.sendAndDoneWaits(record.ID, false)
	var look sendAndDoneLook
	pending, changed := false, false
	for i := range record.Sends {
		send := &record.Sends[i]
		if send.Sent {
			continue
		}
		state, wait := c.sendAndDoneSendState(ctx, record.AccountID, send, armedAt, now, waits, listings, &changed)
		switch state {
		case sendGone:
			send.Sent, changed = true, true
		case sendNotSent:
			return end(api.SendAndDoneOutcomeNotSent)
		case sendCancelled:
			return end(api.SendAndDoneOutcomeCancelled)
		default:
			pending = true
			look.want(wait)
		}
	}
	if pending {
		if now.Sub(armedAt) >= schedule.MissedSendAfter {
			return end(api.SendAndDoneOutcomeExpired)
		}
		if changed {
			wrote, _ := withWriterStore(c, func(db *sqlite.DB) (bool, error) {
				return db.UpdateSendAndDone(context.WithoutCancel(ctx), record)
			})
			if !wrote { // a cancel or an arm wrote it meanwhile: look at that one now
				return sendAndDoneLook{wait: time.Millisecond, holds: true}
			}
		}
		c.sendAndDoneWaits(record.ID, true)
		return look
	}
	record.Making = true
	wrote, _ := withWriterStore(c, func(db *sqlite.DB) (bool, error) { return db.UpdateSendAndDone(context.WithoutCancel(ctx), record) })
	if !wrote {
		return sendAndDoneLook{wait: time.Millisecond, holds: true}
	}
	record.Version++
	return c.makeSendAndDone(ctx, record)
}

// makeSendAndDone makes record's Done and ends it, done or failed.
func (c *core) makeSendAndDone(ctx context.Context, record sqlite.SendAndDoneRecord) sendAndDoneLook {
	undoEntryID, failure := c.sendAndDoneArchive(ctx, record)
	outcome := api.SendAndDoneOutcomeDone
	if failure != "" {
		c.log(api.LogEventLevelInfo, "send and done: "+failure, "")
		outcome, undoEntryID = api.SendAndDoneOutcomeFailed, ""
	}
	withWriterStore(c, func(db *sqlite.DB) (bool, error) {
		return c.endSendAndDone(context.WithoutCancel(ctx), db, record, outcome, undoEntryID, failure), nil
	})
	return sendAndDoneLook{}
}

// sendState is how a send stands.
type sendState int

const (
	sendWaiting sendState = iota
	sendGone
	sendNotSent
	sendCancelled
)

// sendAndDoneSendState is send's state, and when a waiting one is worth looking at again. A Node send's due time,
// once listed, is kept on send (changed).
func (c *core) sendAndDoneSendState(ctx context.Context, account string, send *sqlite.SendAndDoneSend, armedAt, now time.Time,
	waits int, listings map[string]nodeListing, changed *bool) (sendState, sendAndDoneLook) {
	if send.Route == sqlite.SendAndDoneRouteDevice {
		type read struct {
			job   sqlite.Job
			found bool
		}
		got, ok := withWriterStore(c, func(db *sqlite.DB) (read, error) {
			job, found, err := db.LoadJob(ctx, send.JobID)
			return read{job, found}, err
		})
		switch {
		case !ok:
			return sendWaiting, sendAndDoneLook{wait: sendAndDoneStoreWait, holds: true}
		case !got.found:
			return sendCancelled, sendAndDoneLook{} // CancelJob deletes a scheduled job
		case got.job.State == sqlite.JobDone:
			return sendGone, sendAndDoneLook{}
		case got.job.State == sqlite.JobFailed:
			return sendNotSent, sendAndDoneLook{}
		case got.job.State == sqlite.JobScheduled && got.job.Attempts > 0:
			// It didn't reach the server and waits to try again: the core holds it ("Sending later"), as a scheduler
			// does, so the Done is made now, as the Mac made it then.
			return sendGone, sendAndDoneLook{}
		}
		if due := got.job.RunAt.Add(sendAndDoneDueMargin); due.After(now) {
			return sendWaiting, sendAndDoneLook{wait: due.Sub(now), holds: true}
		}
		return sendWaiting, sendAndDoneLook{wait: backoff(waits, sendAndDoneFirstWait, sendAndDoneLongestWait), holds: true}
	}
	queuedPast := func() bool {
		return send.DueAt > 0 && !timeFromSeconds(send.DueAt).Add(sendAndDoneDueMargin).After(now)
	}
	listing, read := listings[account]
	if !read {
		listing = c.sendAndDoneNodeListing(ctx, account, now)
		listings[account] = listing
	}
	nodeWait := func(d time.Duration) sendAndDoneLook { return sendAndDoneLook{wait: d, node: true} }
	switch {
	case listing.limited > 0:
		if queuedPast() {
			return sendGone, sendAndDoneLook{}
		}
		return sendWaiting, nodeWait(listing.limited)
	case !listing.ok:
		// The Node can't be asked: one it listed whose time passed is queued there (the Done is made); else wait.
		if queuedPast() {
			return sendGone, sendAndDoneLook{}
		}
		return sendWaiting, nodeWait(backoff(waits, sendAndDoneNodeFirstWait, sendAndDoneNodeLongestWait))
	}
	job, listed := listing.jobs[send.JobID]
	if !listed {
		if now.Sub(armedAt) >= sendAndDoneUnlisted {
			return sendNotSent, sendAndDoneLook{} // an uncertain hand-off whose schedule never landed
		}
		return sendWaiting, nodeWait(min(backoff(waits, sendAndDoneNodeFirstWait, sendAndDoneNodeLongestWait),
			armedAt.Add(sendAndDoneUnlisted).Sub(now)))
	}
	if due := sqlite.TimeSeconds(job.DueAt); due != send.DueAt {
		send.DueAt, *changed = due, true
	}
	switch job.State {
	case "done":
		return sendGone, sendAndDoneLook{}
	case "cancelled":
		return sendCancelled, sendAndDoneLook{}
	case "failed":
		return sendNotSent, sendAndDoneLook{}
	}
	if queuedPast() {
		return sendGone, sendAndDoneLook{} // queued on the Node past its Undo window: handed to its scheduler
	}
	return sendWaiting, nodeWait(job.DueAt.Add(sendAndDoneDueMargin).Sub(now))
}

// sendAndDoneNodeListing reads account's sendLater jobs where they run (the router's ScheduledMail), at most once per
// sendAndDoneNodeGap.
func (c *core) sendAndDoneNodeListing(ctx context.Context, account string, now time.Time) nodeListing {
	s := &c.sendAndDone
	s.mu.Lock()
	if last, ok := s.listedAt[account]; ok && now.Sub(last) < sendAndDoneNodeGap && !now.Before(last) {
		s.mu.Unlock()
		return nodeListing{limited: sendAndDoneNodeGap - now.Sub(last)}
	}
	if s.listedAt == nil {
		s.listedAt = map[string]time.Time{}
	}
	s.listedAt[account] = now
	s.mu.Unlock()
	if sendAndDoneNodeJobs != nil {
		jobs, ok := sendAndDoneNodeJobs(account)
		return nodeListing{jobs: jobs, ok: ok}
	}
	response := c.dispatch(ctx, api.RequestEnvelope{Request: api.Request{ScheduledMail: &api.ScheduledMail{AccountID: account,
		ScheduleKind: api.MailScheduleKind(router.ScheduleSendLater)}}}, true)
	if !response.Ok || response.Result == nil || response.Result.ScheduledMailResult == nil ||
		response.Result.ScheduledMailResult.Outcome != api.MailScheduleOutcome(router.ScheduleApplied) {
		return nodeListing{}
	}
	jobs := map[string]sendAndDoneNodeJob{}
	for _, job := range response.Result.ScheduledMailResult.Jobs {
		jobs[job.JobID] = sendAndDoneNodeJob{State: job.State, DueAt: timeFromSeconds(job.DueAt)}
	}
	return nodeListing{jobs: jobs, ok: true}
}

// sendAndDoneArchive is the person's Done of record's snapshot: the ones of its messages still in the Inbox (a copy
// archived meanwhile is skipped), the conversation's other copies first, as one PerformAction (mailArchive) through
// the router, so Direct and Node-backed accounts are alike. The idempotency key is the arm's, so a repeat after a
// crash is the same action. It answers the undo entry and, when the Done didn't go, why; none left to take is a Done
// with no undo entry.
func (c *core) sendAndDoneArchive(ctx context.Context, record sqlite.SendAndDoneRecord) (string, string) {
	takes := record.MessageIDs
	if len(takes) == 0 {
		takes = []string{record.MessageID}
	}
	inInbox, ok := withWriterStore(c, func(db *sqlite.DB) (map[string]bool, error) { return db.InboxMembers(ctx, takes) })
	if !ok {
		return "", "the conversation of " + record.MessageID + " couldn't be read"
	}
	ids := []mailactionsv1.MessageID{}
	for _, id := range takes {
		if inInbox[id] {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return "", ""
	}
	surface := api.ActionActorSurfaceUi
	title := sendAndDoneUndoTitle
	request := api.PerformAction{
		Action:         mailactionsv1.Action{Archive: &mailactionsv1.Archive{MessageIDs: ids}},
		Actor:          api.ActionActor{Origin: api.ActionActorOriginHuman, Surface: &surface},
		Context:        api.ActionContext{Attended: true},
		IdempotencyKey: sendAndDoneKey(record.ID),
		UndoTitle:      &title,
	}
	if record.UndoWindowMs > 0 {
		window := record.UndoWindowMs
		request.UndoWindowMs = &window
	}
	response := c.dispatch(ctx, api.RequestEnvelope{Request: api.Request{PerformAction: &request}}, true)
	if !response.Ok {
		if response.Error != nil {
			return "", string(response.Error.Code) + ": " + response.Error.Message
		}
		return "", "the Done failed"
	}
	result := response.Result.ActionResult
	if result == nil {
		return "", "the Done answered nothing"
	}
	undoEntryID := ""
	if result.Undo != nil {
		undoEntryID = deref(result.Undo.UndoEntryID)
	}
	for _, target := range result.Targets {
		if target.ID == record.MessageID && target.Outcome == api.ActionTargetResultOutcomeFailed {
			return undoEntryID, "the Done of " + record.MessageID + " was refused: " + deref(target.Failure)
		}
	}
	if result.Status == api.ActionResultStatusFailed || result.Status == api.ActionResultStatusDenied {
		return undoEntryID, "the Done was " + string(result.Status) + ": " + deref(result.Reason)
	}
	return undoEntryID, ""
}

// sendAndDoneKey is the arm's PerformAction idempotency key: a UUID-shaped digest of its ID.
func sendAndDoneKey(id string) string {
	sum := sha256.Sum256([]byte("plainpost.send-and-done\x00" + id))
	h := hex.EncodeToString(sum[:16])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}
