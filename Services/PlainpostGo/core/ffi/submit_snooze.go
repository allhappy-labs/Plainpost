package ffi

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/engine/jobs"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/switcher"
	"github.com/allhappy-labs/plainpost/services/core/policy/snooze"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// A Direct account's snoozes and Remind Me on this device (phase 6 plan, decision 19; P6-d1g): ScheduleJob's
// directSnooze and directRemind (submit_jobs.go hands them to the runner, core/engine/jobs snooze.go), the JobDue
// event, the mail changes a snooze makes (MailboxChanged for the account's Inbox), and the switcher's LocalSnoozes
// port over the writer's current runner (a Direct↔Node switch hands the snoozes to the Node and pulls them back).

// snoozeRequest is ScheduleJob's snooze for the runner.
func snoozeRequest(s *api.SnoozeJob) *jobs.SnoozeRequest {
	if s == nil {
		return nil
	}
	out := &jobs.SnoozeRequest{MessageID: s.MessageID, Subject: s.Subject, Sender: s.Sender, ConversationKey: s.ConversationKey,
		OwnAddresses: s.OwnAddresses}
	if s.Mode != nil {
		out.Mode = string(*s.Mode)
	}
	return out
}

// coreSnoozeJob is a snooze job's payload as the API reads it (nil for another kind, or a payload that isn't one).
func coreSnoozeJob(j sqlite.Job) *api.SnoozeJob {
	if !sqlite.IsDirectSnoozeKind(j.Kind) {
		return nil
	}
	p, err := snooze.DecodeReturnPayload(j.Payload)
	if err != nil {
		return nil
	}
	return apiSnooze(p, snooze.ConversationKeyOf(j.Payload))
}

func apiSnooze(p snooze.ReturnPayload, conversationKey string) *api.SnoozeJob {
	mode := api.CoreReminderMode(p.Mode)
	out := &api.SnoozeJob{MessageID: p.MessageID, Subject: p.Subject, Sender: p.Sender, Mode: &mode}
	if conversationKey != "" {
		out.ConversationKey = &conversationKey
	}
	return out
}

func (c *core) emitJobDue(due jobs.Due) {
	c.emit(api.CoreEvent{JobDue: &api.JobDue{JobID: due.JobID, JobKind: api.CoreJobKind(due.Kind), AccountID: due.AccountID,
		DueAt: sqlite.TimeSeconds(due.DueAt), EndedAt: sqlite.TimeSeconds(due.EndedAt), End: api.CoreJobDueEnd(due.End),
		Notify: due.Notify, Recorded: due.Recorded, MessageID: due.MessageID, Subject: due.Subject, Sender: due.Sender}})
	c.remindersChanged(true, due.AccountID) // a reminder came due: the lists read it at once
}

// switchSnoozes is the switcher's LocalSnoozes: an installed port, else the writer's local snoozes.
func (c *core) switchSnoozes(installed switcher.LocalSnoozes) switcher.LocalSnoozes {
	if installed != nil {
		return installed
	}
	return localSnoozes{c}
}

// localSnoozes is switcher.LocalSnoozes over the writer's current runner (a reset's new runner included).
type localSnoozes struct{ c *core }

func (l localSnoozes) runner() (*jobs.Runner, error) {
	if runner := l.c.jobs.runner.Load(); runner != nil {
		return runner, nil
	}
	return nil, sqlite.ErrReadOnly
}

func (l localSnoozes) Pending(ctx context.Context, account string) ([]switcher.LocalSnooze, error) {
	runner, err := l.runner()
	if err != nil {
		return nil, err
	}
	pending, err := runner.PendingSnoozes(ctx, account)
	if err != nil {
		return nil, err
	}
	out := make([]switcher.LocalSnooze, len(pending))
	for i, s := range pending {
		out[i] = switcher.LocalSnooze{JobID: s.JobID, Kind: switcher.SnoozeKind(s.Kind), DueAt: s.DueAt, Payload: s.Payload}
	}
	return out, nil
}

func (l localSnoozes) Remove(ctx context.Context, account, jobID string) error {
	runner, err := l.runner()
	if err != nil {
		return err
	}
	return runner.RemoveSnooze(ctx, account, jobID)
}

func (l localSnoozes) ReturnNow(ctx context.Context, account string, s switcher.LocalSnooze) error {
	runner, err := l.runner()
	if err != nil {
		return err
	}
	return runner.ReturnSnoozeNow(ctx, account, jobs.LocalSnooze{JobID: s.JobID, Kind: string(s.Kind), DueAt: s.DueAt, Payload: s.Payload})
}

func (l localSnoozes) Adopt(ctx context.Context, account string, s switcher.LocalSnooze) error {
	runner, err := l.runner()
	if err != nil {
		return err
	}
	return runner.AdoptSnooze(ctx, account, jobs.LocalSnooze{JobID: s.JobID, Kind: string(s.Kind), DueAt: s.DueAt, Payload: s.Payload})
}
