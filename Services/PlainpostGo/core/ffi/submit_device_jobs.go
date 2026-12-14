package ffi

import (
	"context"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/jobs"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/switcher"
	"github.com/allhappy-labs/plainpost/services/core/policy/schedule"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// A Direct account's Send Later and follow-ups on a device that declares it keeps jobs alive (core-account-registry
// design §3.1, CR-11): the runner's directSendLater and directFollowUp kinds take the platform's device jobs
// (jobsDeps.deviceJobs) as an input, the device sync pass checks follow-ups after each account's pass
// (followUpCheck), and the switcher hands the jobs to a Node and back through switchDeviceJobs. jobsDeps.deviceJobs
// is Config.deviceJobs, read once at Open (CR-7): a platform that declares none (the iPhone) gets needsSync from the
// router and the runner, and the switcher has no port. A send job comes up before the host registers its account
// (the registry is the host's, sent after Open): it waits for it unclaimed (jobs.Config.AccountReady), and
// registerAccount tells the runner.

// followUpCheck is the device engine's FollowUps hook over the writer's current runner.
func (c *core) followUpCheck(ctx context.Context, accountID string) {
	if runner := c.jobs.runner.Load(); runner != nil {
		runner.CheckFollowUps(ctx, accountID)
	}
}

// switchDeviceJobs is the switcher's DeviceJobs port: nil unless the platform declared a device job.
func (c *core) switchDeviceJobs() switcher.DeviceJobs {
	if len(c.jobs.deviceJobs) == 0 {
		return nil
	}
	return deviceJobs{c}
}

// deviceJobs is switcher.DeviceJobs over the writer's current runner and router.
type deviceJobs struct{ c *core }

func (d deviceJobs) runner() (*jobs.Runner, error) {
	if runner := d.c.jobs.runner.Load(); runner != nil {
		return runner, nil
	}
	return nil, sqlite.ErrReadOnly
}

func (d deviceJobs) Pending(ctx context.Context, account string) ([]switcher.DeviceJob, error) {
	runner, err := d.runner()
	if err != nil {
		return nil, err
	}
	pending, err := runner.PendingDeviceJobs(ctx, account)
	if err != nil {
		return nil, err
	}
	out := make([]switcher.DeviceJob, len(pending))
	for i, job := range pending {
		out[i] = switcher.DeviceJob{JobID: job.JobID, Kind: switcher.DeviceJobKind(job.Kind), DueAt: job.DueAt, DraftID: job.DraftID,
			To: job.To, Subject: job.Subject, Alerts: job.Alerts, Sent: job.Sent, HeldLocally: job.HeldLocally, Parked: job.Parked}
	}
	return out, nil
}

// SaveForNode saves the Send Later's draft to the account's Node through the router (a Node draft save, as the
// apps' Send Later saves first): the revision and digest it names are the scheduled_send's pin.
func (d deviceJobs) SaveForNode(ctx context.Context, account string, job switcher.DeviceJob) (switcher.NodeDraftSave, error) {
	defer d.c.useStore()()
	r, store := d.c.sync.router, d.c.sync.store
	if r == nil || store == nil {
		return switcher.NodeDraftSave{}, sqlite.ErrReadOnly
	}
	draft, found, err := store.LoadDraft(ctx, job.DraftID)
	switch {
	case err != nil:
		return switcher.NodeDraftSave{}, err
	case !found || draft.AccountID != account:
		return switcher.NodeDraftSave{Refused: true, Message: "the draft is gone"}, nil
	}
	dispatch, err := r.SaveDraftIntent(ctx, draft.ID, &draft, router.NewOperationID(), &router.SendLaterSave{CarriesMarkdown: draft.BodyMarkdown != nil})
	if err != nil {
		return switcher.NodeDraftSave{}, err
	}
	switch {
	case dispatch.SavedRevision != "":
		return switcher.NodeDraftSave{Saved: true, Digest: dispatch.SavedDigest, Revision: dispatch.SavedRevision}, nil
	case dispatch.Outcome == router.OutcomeFailed:
		return switcher.NodeDraftSave{Refused: true, Message: dispatch.Failure}, nil
	}
	return switcher.NodeDraftSave{}, nil
}

func (d deviceJobs) HandedOff(ctx context.Context, account, jobID string) error {
	runner, err := d.runner()
	if err != nil {
		return err
	}
	return runner.HandedOffDeviceJob(ctx, account, jobID)
}

func (d deviceJobs) NotHandedOff(ctx context.Context, account, jobID, message string) error {
	runner, err := d.runner()
	if err != nil {
		return err
	}
	return runner.NotHandedOffDeviceJob(ctx, account, jobID, message)
}

func (d deviceJobs) Adopt(ctx context.Context, account string, job switcher.AdoptedDeviceJob) error {
	runner, err := d.runner()
	if err != nil {
		return err
	}
	adopted := jobs.AdoptedDeviceJob{JobID: job.JobID, Kind: string(job.Kind), DueAt: job.DueAt, DraftID: job.DraftID,
		ExpectedSourceGeneration: job.ExpectedSourceGeneration, To: job.To, Subject: job.Subject, Alerts: job.Alerts}
	if registered, ok := d.c.accounts.Account(account); ok {
		adopted.From = registered.Email
	}
	return runner.AdoptDeviceJob(ctx, account, adopted)
}

func (d deviceJobs) Remove(ctx context.Context, account, jobID string) error {
	runner, err := d.runner()
	if err != nil {
		return err
	}
	return runner.RemoveDeviceJob(ctx, account, jobID)
}

// sendLaterNodeHold is jobs.Config.NodeHold: what the switcher knows of a Send Later's copy on the account's Node
// (a bounded read of the Node's scheduled_send list). A core with no switcher yet can't ask.
func (c *core) sendLaterNodeHold(ctx context.Context, account, jobID string) schedule.NodeHold {
	sw, err := c.nodeSwitcher()
	if err != nil || sw == nil {
		return schedule.NodeHoldUnknown
	}
	ctx, cancel := context.WithTimeout(ctx, sendLaterHoldTimeout)
	defer cancel()
	return sw.SendLaterHold(ctx, account, jobID)
}

// sendLaterHoldTimeout bounds the runner's wait on the Node's answer.
const sendLaterHoldTimeout = 15 * time.Second
