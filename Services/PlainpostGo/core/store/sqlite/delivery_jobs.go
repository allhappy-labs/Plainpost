package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// A send request's approval decision as a core job (core-account-registry design §2.2, CR-4; schema 28): the
// approvedDelivery and denySend kinds replace Swift's approved-delivery and deny-send durable jobs, so the core no
// longer asks the host whether an account has unfinished delivery jobs. core/engine/jobs' delivery.go runs them;
// this file is their store half: the payloads, the claim, the evidence a resumed delivery reads, and the two holds
// they place (a mail source switch, a new request for the draft).

// ApprovedDeliveryPayload is an approvedDelivery job's payload: the request the host's approval policy allowed, the
// approver, the delivery's key (absent: approved-delivery:<requestID>) and the account's Sent folder.
type ApprovedDeliveryPayload struct {
	RequestID      string `json:"requestID"`
	ActorID        string `json:"actorID"`
	IdempotencyKey string `json:"idempotencyKey,omitempty"`
	SentMailbox    string `json:"sentMailbox,omitempty"`
}

// DenySendPayload is a denySend job's payload.
type DenySendPayload struct {
	RequestID string `json:"requestID"`
	ActorID   string `json:"actorID"`
}

// unresolvedDeliveryJob is the condition on a core_jobs row (aliased j) that holds a switch and a re-request: an
// approval decision still to run, or a delivery that may have sent.
const unresolvedDeliveryJob = `j.kind IN ('approvedDelivery', 'denySend') AND (j.state IN ('scheduled', 'running')
    OR (j.kind = 'approvedDelivery' AND j.state = 'failed' AND j.failure_reason = 'sendUncertain'))`

// deliveryJobsUnresolved reports whether the account has an approval decision still to run or a delivery that may
// have sent: replaceMailSource's own half of the delivery-job fact (Swift's mailSourceJobsUnresolved), read in the
// switch's transaction.
func deliveryJobsUnresolved(ctx context.Context, tx sqlTx, accountID string) (bool, error) {
	var unresolved bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM core_jobs j WHERE j.account_id = ? AND `+unresolvedDeliveryJob+`)`,
		accountID).Scan(&unresolved)
	return unresolved, err
}

// DeliveryJobsUnresolved is deliveryJobsUnresolved outside a switch (tests, diagnostics).
func (d *DB) DeliveryJobsUnresolved(ctx context.Context, accountID string) (bool, error) {
	return deliveryJobsUnresolved(ctx, d.db, accountID)
}

// refuseReopeningForDeliveryJobs is refuseReopeningSendRequestJobs over core_jobs: an approvedDelivery job for the
// request that may have sent (failed sendUncertain), or may still send (scheduled or running), refuses replacing it.
func refuseReopeningForDeliveryJobs(ctx context.Context, tx sqlTx, requestID string) error {
	rows, err := tx.QueryContext(ctx, `SELECT state, coalesce(failure_reason, '') FROM core_jobs
        WHERE kind = 'approvedDelivery' AND json_extract(payload_json, '$.requestID') = ?`, requestID)
	if err != nil {
		return err
	}
	defer rows.Close()
	running := false
	for rows.Next() {
		var state, reason string
		if err := rows.Scan(&state, &reason); err != nil {
			return err
		}
		switch {
		case state == JobFailed && reason == JobFailedSendUncertain:
			return Refused(SendRequestPossiblySentMessage)
		case state == JobScheduled || state == JobRunning:
			running = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if running {
		return Refused(SendRequestApprovalRunningMessage)
	}
	return nil
}

// ClaimDeliveryJob takes an approval decision's job: running, one more attempt, claimed_at kept from the first
// claim (so attempts > 1 is a claim a crash or a stop interrupted). ok false: the job isn't scheduled or running
// any more (cancelled, finished). The claim commits durably (STO-4): the delivery follows it.
func (d *DB) ClaimDeliveryJob(ctx context.Context, id string, now time.Time) (job Job, ok bool, err error) {
	err = d.durableUpdate(ctx, func(tx *sql.Tx) error {
		job, ok, err = claimJob(ctx, tx, id, now)
		if err == nil && ok && !IsDeliveryKind(job.Kind) {
			ok, err = false, errors.New("core store: not an approval decision's job")
		}
		return err
	})
	return job, ok, err
}

// ApprovedDeliveryOfJob is the approvedDelivery mutation (core_mutations) the approvedDelivery job jobID started,
// found by the job ID its payload carries (device.ApprovedSend.JobID): the evidence a resumed job reads, so a crash
// after the delivery began never sends again. found false: the job never reached the outbox.
func (d *DB) ApprovedDeliveryOfJob(ctx context.Context, jobID string) (Mutation, bool, error) {
	m, err := scanMutation(d.queryRow(ctx, `SELECT `+mutationColumns+` FROM core_mutations
        WHERE kind = 'approvedDelivery' AND json_extract(payload_json, '$.jobID') = ? ORDER BY created_at DESC, rowid DESC LIMIT 1`,
		jobID).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return Mutation{}, false, nil
	}
	return m, err == nil, err
}
