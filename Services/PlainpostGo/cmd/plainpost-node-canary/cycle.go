package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/devicesim"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	sendDelay   = 60 * time.Second
	remindDelay = 120 * time.Second
	pollEvery   = 5 * time.Second
	// grace is how long past a due time (or an expected arrival) a check
	// keeps waiting before it counts as failed.
	grace = 5 * time.Minute
	inbox = "INBOX"
)

// stepTimeout bounds each device call a cycle makes. A call that runs past
// it (a Node stuck answering 503, a draft never filed) fails, so a stuck
// step ends the cycle with outcome error instead of hanging it.
var stepTimeout = 3 * time.Minute

// canaryDevice is what a cycle needs of a device; *devicesim.Device
// satisfies it.
type canaryDevice interface {
	SaveDraft(context.Context, devicesim.Draft) (string, error)
	ScheduleJob(context.Context, devicesim.Job) (string, error)
	Jobs(context.Context, identity.LogicalMailboxID, string) ([]devicesim.JobState, error)
	FindMessage(context.Context, identity.LogicalMailboxID, string) (devicesim.MessageLocation, bool, error)
	FindMessages(context.Context, identity.LogicalMailboxID, string) ([]devicesim.MessageLocation, error)
	DeleteMessages(context.Context, identity.LogicalMailboxID, []string) (string, error)
	ProviderSync(context.Context, identity.LogicalMailboxID) error
}

type cycleOutcome string

const (
	outcomeOK           cycleOutcome = "ok"
	outcomeSendFailed   cycleOutcome = "send_failed"
	outcomeRemindFailed cycleOutcome = "remind_failed"
	outcomeError        cycleOutcome = "error"
)

// allOutcomes is every outcome label, in exposition order.
var allOutcomes = []cycleOutcome{outcomeOK, outcomeSendFailed, outcomeRemindFailed, outcomeError}

// checkState is what a cycle learned about one check.
type checkState int

const (
	checkUnknown  checkState = iota // not reached, or its measurement was lost to an error
	checkMeasured                   // fired; the lateness is known
	checkMissed                     // scheduled, and never fired within its window
)

// cycleResult is one cycle's outcome. Send and Remind say whether the
// lateness of each check was measured, or the check never fired.
type cycleResult struct {
	Outcome              cycleOutcome
	SendLate, RemindLate time.Duration
	Send, Remind         checkState
	// CleanupFailed: the cycle's own test messages could not be deleted.
	CleanupFailed bool
}

// runCycle is runNamedCycle for a canary without a name in its subject.
func runCycle(ctx context.Context, device canaryDevice, logical identity.LogicalMailboxID, address string, clock func() time.Time, sleep func(context.Context, time.Duration) error) cycleResult {
	return runNamedCycle(ctx, "", device, logical, address, clock, sleep)
}

// runNamedCycle sends the canary a message with Send Later, snoozes it with
// Remind Me, and measures how late each fired. Cycles never overlap, and each
// ends by deleting the messages it made (see cleanup): the next cycle uses a
// new subject, so nothing else would ever remove them.
func runNamedCycle(ctx context.Context, name string, device canaryDevice, logical identity.LogicalMailboxID, address string, clock func() time.Time, sleep func(context.Context, time.Duration) error) (result cycleResult) {
	c := cycleRun{ctx: ctx, device: device, logical: logical, clock: clock, sleep: sleep}
	start := clock().UTC()
	stamp := start.Format(time.RFC3339)
	subject := "Plainpost canary " + stamp
	if name != "" {
		subject = "Plainpost canary " + name + " " + stamp
	}
	unique := strconv.FormatInt(start.UnixNano(), 36)
	draftID := "canary-draft-" + unique
	defer func() { result.CleanupFailed = c.cleanup(subject) != nil }()

	saveErr := c.step(func(ctx context.Context) error {
		_, err := device.SaveDraft(ctx, devicesim.Draft{Logical: logical, ID: draftID, From: address, To: []string{address}, Subject: subject, Body: "Plainpost canary message."})
		return err
	})
	if saveErr != nil {
		return cycleResult{Outcome: outcomeError}
	}
	sendDue := clock().Add(sendDelay)
	payload, _ := json.Marshal(map[string]any{"draft_id": draftID, "to": []string{address}, "subject": subject})
	sendJob := "canary-send-" + unique
	state, err := c.schedule(devicesim.Job{Logical: logical, ID: sendJob, Kind: "scheduled_send", DueAt: sendDue, Payload: payload})
	if err != nil {
		return cycleResult{Outcome: outcomeError}
	}
	if state != "applied" {
		return cycleResult{Outcome: outcomeSendFailed}
	}

	sendLate, polled := c.awaitJob("scheduled_send", sendJob, sendDue)
	switch polled {
	case pollMissed:
		return cycleResult{Outcome: outcomeSendFailed, Send: checkMissed}
	case pollError:
		return cycleResult{Outcome: outcomeError}
	}
	result.Send, result.SendLate = checkMeasured, sendLate

	// The sent message reaches INBOX.
	location, polled := c.awaitMessage(subject, clock().Add(grace), func(l devicesim.MessageLocation, found bool) bool {
		return found && slices.Contains(l.MailboxPaths, inbox)
	})
	switch polled {
	case pollMissed:
		// The job ran but nothing was delivered: the send did not happen.
		return cycleResult{Outcome: outcomeSendFailed, Send: checkMissed}
	case pollError:
		result.Outcome = outcomeError // the send's lateness is still good
		return result
	}

	remindDue := clock().Add(remindDelay)
	payload, _ = json.Marshal(map[string]string{"message_id": location.MessageID, "subject": subject, "sender": address})
	remindJob := "canary-remind-" + unique
	state, err = c.schedule(devicesim.Job{Logical: logical, ID: remindJob, Kind: "snooze_return", DueAt: remindDue, Payload: payload})
	if err != nil {
		result.Outcome = outcomeError
		return result
	}
	if state != "applied" {
		result.Outcome = outcomeRemindFailed
		return result
	}
	deadline := remindDue.Add(grace)

	// It is seen in a folder other than INBOX (absence from the projection
	// proves nothing), then back in INBOX: the return the user sees.
	var back time.Time
	steps := []func(devicesim.MessageLocation, bool) bool{
		func(l devicesim.MessageLocation, found bool) bool {
			return found && !slices.Contains(l.MailboxPaths, inbox)
		},
		func(l devicesim.MessageLocation, found bool) bool {
			if found && slices.Contains(l.MailboxPaths, inbox) {
				back = clock()
				return true
			}
			return false
		},
	}
	for _, step := range steps {
		switch _, polled = c.awaitMessage(subject, deadline, step); polled {
		case pollMissed:
			result.Outcome, result.Remind = outcomeRemindFailed, checkMissed
			return result
		case pollError:
			result.Outcome = outcomeError
			return result
		}
	}
	// The "Back in your Inbox" push goes out when the job ends, so the reminder fired at the
	// later of the message's return and the job's end; a job that never ends never pushed.
	ended, polled := c.awaitJob("snooze_return", remindJob, remindDue)
	switch polled {
	case pollMissed:
		result.Outcome, result.Remind = outcomeRemindFailed, checkMissed
		return result
	case pollError:
		result.Outcome = outcomeError
		return result
	}
	result.Outcome, result.Remind, result.RemindLate = outcomeOK, checkMeasured, max(0, back.Sub(remindDue), ended)
	return result
}

type cycleRun struct {
	ctx     context.Context
	device  canaryDevice
	logical identity.LogicalMailboxID
	clock   func() time.Time
	sleep   func(context.Context, time.Duration) error
}

// step runs call with its own stepTimeout deadline under the cycle's ctx.
func (c cycleRun) step(call func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(c.ctx, stepTimeout)
	defer cancel()
	return call(ctx)
}

// cleanup deletes the messages this cycle made: every message whose subject
// is exactly the cycle's own (it carries the canary's name and the cycle's
// start time), the Sent copy and the delivered copy alike. Nothing else in
// the mailbox can match, so a cycle never touches mail it did not create.
// It is a no-op when the cycle's context has ended or nothing was delivered.
func (c cycleRun) cleanup(subject string) error {
	if c.ctx.Err() != nil {
		return nil
	}
	return c.step(func(ctx context.Context) error {
		found, err := c.device.FindMessages(ctx, c.logical, subject)
		if err != nil || len(found) == 0 {
			return err
		}
		ids := make([]string, 0, len(found))
		for _, location := range found {
			ids = append(ids, location.MessageID)
		}
		state, err := c.device.DeleteMessages(ctx, c.logical, ids)
		if err == nil && state != "applied" {
			err = fmt.Errorf("canary: cleanup delete = %s", state)
		}
		return err
	})
}

// schedule is ScheduleJob as one step.
func (c cycleRun) schedule(job devicesim.Job) (state string, err error) {
	err = c.step(func(ctx context.Context) error {
		state, err = c.device.ScheduleJob(ctx, job)
		return err
	})
	return state, err
}

type pollResult int

const (
	pollOK     pollResult = iota
	pollMissed            // the deadline passed without the awaited state
	pollError             // the device was failing when the deadline passed, or the context ended
)

// poll runs check every pollEvery until it reports done or the deadline
// passes; each check is one step, cut off after stepTimeout. A failing check
// is asked again: only a device still failing at the deadline is an error,
// and a cancelled context is one at once.
func (c cycleRun) poll(deadline time.Time, check func(context.Context) (bool, error)) pollResult {
	for {
		var done bool
		err := c.step(func(ctx context.Context) (err error) {
			done, err = check(ctx)
			return err
		})
		if c.ctx.Err() != nil {
			return pollError
		}
		if err == nil && done {
			return pollOK
		}
		if !c.clock().Before(deadline) {
			if err != nil {
				return pollError
			}
			return pollMissed
		}
		if c.sleep(c.ctx, pollEvery) != nil {
			return pollError
		}
	}
}

// awaitJob polls until job id of kind is done, up to due+grace, and returns
// how late it fired: its lateBySeconds (when it began over 2 min late) or
// else when it was seen done. A snooze_return fires at its end, so for it the
// time seen done is the lateness. A job that failed counts as one that never
// fired.
func (c cycleRun) awaitJob(kind, id string, due time.Time) (late time.Duration, result pollResult) {
	failed := false
	result = c.poll(due.Add(grace), func(ctx context.Context) (bool, error) {
		jobs, err := c.device.Jobs(ctx, c.logical, kind)
		if err != nil {
			return false, err
		}
		seen := c.clock()
		for _, job := range jobs {
			if job.ID != id {
				continue
			}
			switch job.State {
			case "done":
				late = max(0, seen.Sub(due))
				if job.LateBySeconds != nil && kind != "snooze_return" {
					late = time.Duration(*job.LateBySeconds) * time.Second
				}
				return true, nil
			case "failed":
				failed = true
				return true, nil
			}
		}
		return false, nil
	})
	if result == pollOK && failed {
		return 0, pollMissed
	}
	return late, result
}

// awaitMessage syncs the provider and looks for the message until ok accepts
// what it sees, up to deadline.
func (c cycleRun) awaitMessage(subject string, deadline time.Time, ok func(devicesim.MessageLocation, bool) bool) (location devicesim.MessageLocation, result pollResult) {
	result = c.poll(deadline, func(ctx context.Context) (bool, error) {
		if err := c.device.ProviderSync(ctx, c.logical); err != nil {
			return false, err
		}
		l, found, err := c.device.FindMessage(ctx, c.logical, subject)
		if err != nil {
			return false, err
		}
		if ok(l, found) {
			location = l
			return true, nil
		}
		return false, nil
	})
	return location, result
}

// String is for logs.
func (r cycleResult) String() string {
	return fmt.Sprintf("outcome=%s send_late=%.0fs remind_late=%.0fs cleanup_failed=%t", r.Outcome, r.SendLate.Seconds(), r.RemindLate.Seconds(), r.CleanupFailed)
}
