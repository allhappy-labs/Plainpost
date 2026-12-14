package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/policy/schedule"
	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// undoSend (decision 13): a Direct account's Undo Send, due at the end of its window, carrying the source generation
// the host captured when the send started. Cancel deletes it until a claim takes it. At its due time one transaction
// claims it, compares the account's source generation with the job's, and reserves the (draft, hash) direct send
// intent with that expected generation (sqlite.ClaimUndoSend); the device outbox then sends the draft as any Direct
// send (SendDraft with ExpectedSourceGeneration). The intent's states make it send at most once across a crash:
// reserved → sent by the next claim; submitting or uncertain → never again (sendUncertain); sent → the job is done.
// A moved generation (the account joined a Node during the window) fails the job with sourceChanged and keeps the
// draft. A send that failed before it reached the server is retried (Backoff), up to MaxAttempts. A job whose account
// the host hasn't registered yet waits for it, unclaimed (Config.AccountReady, AccountRegistered).

func init() {
	register(sqlite.JobKindUndoSend, handler{build: buildUndoSend, check: checkUndoSend, run: runUndoSend})
}

func buildUndoSend(request ScheduleRequest) (sqlite.Job, error) {
	p := request.UndoSend
	if p == nil || p.DraftID == "" || len(p.ExpectedHash) != 64 || request.ExpectedSourceGeneration == nil ||
		request.ID == "" || request.AccountID == "" {
		return sqlite.Job{}, ErrInvalidJob
	}
	payload, err := json.Marshal(p)
	if err != nil {
		return sqlite.Job{}, err
	}
	return sqlite.Job{ID: request.ID, Kind: sqlite.JobKindUndoSend, AccountID: request.AccountID, DueAt: request.DueAt,
		Payload: payload, ExpectedSourceGeneration: request.ExpectedSourceGeneration}, nil
}

// checkUndoSend refuses an Undo Send whose draft isn't stored at the hash for the account: the job could never send.
func checkUndoSend(ctx context.Context, r *Runner, request ScheduleRequest) error {
	draft, found, err := r.cfg.Store.LoadDraft(ctx, request.UndoSend.DraftID)
	switch {
	case err != nil:
		return err
	case !found:
		return sqlite.ErrDraftNotFound
	case draft.AccountID != request.AccountID:
		return device.ErrWrongAccount
	case draft.ContentHash() != request.UndoSend.ExpectedHash:
		return sqlite.ErrDraftConflict
	}
	return nil
}

func runUndoSend(ctx context.Context, r *Runner, job sqlite.Job) outcome {
	if !r.accountReady(job.AccountID) && r.cfg.Now().Sub(job.DueAt) < schedule.MissedSendAfter {
		// Not claimed: the account's servers and credentials aren't known yet (the host registers after Open). A
		// job a crash left running keeps its reserved intent; the claim after the registration sends it. A day
		// past its time the claim decides (a Send Later is missed, an Undo Send of an account that is gone is
		// refused), so a removed account's job doesn't wait for ever.
		return outcome{waitAccount: true}
	}
	claim, err := r.cfg.Store.ClaimUndoSend(ctx, job.ID, r.cfg.Now())
	if err != nil {
		if ctx.Err() != nil {
			return outcome{interrupted: true}
		}
		return outcome{retry: true, retryMessage: err.Error(), claimFailed: true}
	}
	began := r.cfg.Now()
	if claim.Job.ClaimedAt != nil {
		began = *claim.Job.ClaimedAt
	}
	switch {
	case claim.FailedReason != "":
		return outcome{failReason: claim.FailedReason, failMessage: claim.FailedMessage, failWritten: true}
	case claim.SourceChanged:
		return sourceMovedOutcome(ctx, r, claim.Job)
	case claim.AlreadySent:
		// Finished in the claim's transaction; only the lateness report is left.
		return outcome{done: true, began: began}
	case !claim.Claimed:
		return outcome{skip: true}
	}
	generation := *claim.Job.ExpectedSourceGeneration
	// Once claimed, the send isn't cancelled by the loop's stop (a suspend, a window's end): a send cancelled
	// mid-DATA is uncertain and never resent. The engine's close and the SMTP timeouts still bound it; a pass that
	// outlives the stop budget is logged.
	_, err = r.cfg.Outbox.SendDraft(context.WithoutCancel(ctx), device.SendRequest{DraftID: claim.Payload.DraftID, ExpectedHash: claim.Payload.ExpectedHash,
		AccountID: job.AccountID, SentMailbox: claim.Payload.SentMailbox, ExpectedSourceGeneration: &generation,
		TrustAnchorsDER: r.cfg.TrustAnchorsDER})
	return undoSendOutcome(ctx, r, claim, began, err)
}

// undoSendOutcome classifies the outbox's answer.
func undoSendOutcome(ctx context.Context, r *Runner, claim sqlite.UndoSendClaim, began time.Time, err error) outcome {
	var intent *sqlite.SendIntentError
	var refusal *sqlite.ActionRefusal
	var providerErr *accounts.ProviderError
	switch {
	case err == nil, errors.Is(err, device.ErrLocalPersistence):
		// Sent (a local Sent copy that couldn't be written is the sync's to bring back).
		return outcome{done: true, began: began}
	case errors.Is(err, device.ErrSendUncertain):
		return outcome{failReason: sqlite.JobFailedSendUncertain, failMessage: err.Error()}
	case errors.As(err, &intent):
		if intent.State == sqlite.SendSent {
			return outcome{done: true, began: began}
		}
		return outcome{failReason: sqlite.JobFailedSendUncertain, failMessage: err.Error()}
	case errors.Is(err, sqlite.ErrSourceChanged):
		// The claim's reservation goes with the job, so the kept draft can be sent again once the host decides anew.
		_ = r.cfg.Store.ReleaseSend(context.WithoutCancel(ctx), claim.Payload.DraftID, claim.Payload.ExpectedHash, sqlite.SendReserved)
		if claim.Job.Kind == sqlite.JobKindDirectSendLater {
			return sourceMovedOutcome(ctx, r, claim.Job)
		}
		return outcome{failReason: sqlite.JobFailedSourceChanged, failMessage: "the account's mail source changed"}
	case errors.Is(err, sqlite.ErrDraftNotFound):
		state, stateErr := r.cfg.Store.SendIntentState(context.WithoutCancel(ctx), claim.Payload.DraftID, claim.Payload.ExpectedHash)
		if stateErr == nil && state == sqlite.SendSent {
			return outcome{done: true, began: began}
		}
		return outcome{failReason: sqlite.JobFailedDraftMissing, failMessage: "the draft is gone"}
	case errors.Is(err, sqlite.ErrDraftConflict), errors.Is(err, sqlite.ErrDraftMismatch):
		return outcome{failReason: sqlite.JobFailedDraftChanged, failMessage: "the draft changed since it was sent"}
	case errors.As(err, &refusal), errors.Is(err, device.ErrWrongAccount), errors.Is(err, accounts.ErrUnknownAccount):
		return outcome{failReason: sqlite.JobFailedRefused, failMessage: err.Error()}
	case errors.As(err, &providerErr) && providerErr.Failure != nil && !retryable(providerErr.Failure.Kind):
		// Before the stop check: the send ran uncancelled, so a refusal is the provider's answer even when the
		// loop stopped meanwhile, and another claim would only be refused again.
		return outcome{failReason: sqlite.JobFailedRefused, failMessage: err.Error()}
	case ctx.Err() != nil, errors.Is(err, device.ErrClosed):
		// Stopped mid-send (the loop stopped, or the engine closed for a reset or the core's close) before the
		// server took it (the outbox released the intent or left it reserved): the next pass claims the job again.
		return outcome{interrupted: true}
	case credentialsUnreadable(err) && schedule.DeviceCredentialsWait(claim.Job.DueAt, r.cfg.Now()):
		// The host couldn't read the account's credentials (a locked Mac keychain): nothing was sent. Wait without
		// counting an attempt, as for an account the host hasn't registered, until the 24-hour rule decides.
		return outcome{reopen: CredentialWait}
	}
	return outcome{retry: true, retryMessage: err.Error()}
}

// credentialsUnreadable: the vault answered an error for the account's secret (the host's own failure, a locked
// keychain), not that it holds none. A missing secret needs a new sign-in and isn't waited for.
func credentialsUnreadable(err error) bool {
	var credential *accounts.CredentialError
	return errors.As(err, &credential) && !errors.Is(credential.Err, host.ErrSecretNotFound)
}

// sourceMovedOutcome is a Send Later the source fence stopped (the account joined a Node): the Node's hand-off may
// already hold it (a scheduled_send under the job's ID, which sends it once), and then it is handed over here, never
// failed. A Node that couldn't be asked is asked again for schedule.HandOffSettleWait; with no copy it fails
// sourceChanged, the draft kept.
func sourceMovedOutcome(ctx context.Context, r *Runner, job sqlite.Job) outcome {
	hold := schedule.NodeHoldAbsent
	if r.cfg.NodeHold != nil {
		hold = r.cfg.NodeHold(ctx, job.AccountID, job.ID)
	}
	if ctx.Err() != nil {
		return outcome{interrupted: true}
	}
	switch schedule.DeviceSourceMoved(job.DueAt, r.cfg.Now(), hold) {
	case schedule.SourceMovedHandedOver:
		return outcome{handedOver: true}
	case schedule.SourceMovedWait:
		return outcome{reopen: SourceMovedWait}
	}
	return outcome{failReason: sqlite.JobFailedSourceChanged, failMessage: "the account's mail source changed"}
}

// retryable: a provider failure another attempt may get past (the network, the server's availability). A refused
// sign-in, sender, recipient or message would be refused again.
func retryable(kind failure.Kind) bool {
	switch kind {
	case failure.Unavailable, failure.Timeout, failure.Cancelled, failure.TLS, failure.ResourceLimit:
		return true
	}
	return false
}
