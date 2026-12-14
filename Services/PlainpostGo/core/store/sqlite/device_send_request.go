package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/sendrequest"
)

// P4-d3: a draft's send request (SQLiteMailStore.requestSend and authorizeAndEnqueueApprovedDelivery): the pending
// send_requests row SendRequestPolicy makes (core/policy/sendrequest), written in Swift's encoding so Swift's
// approval queue keeps reading it through the attach. A draft has one request ID, so asking again replaces the
// earlier request, refused while an earlier approval can still send the message or may have sent it. With an
// idempotency key (the browser reply), an earlier delivery under that key, or an unfinished or uncertain one for
// the same request and actor, answers instead (the receipt), as Swift's durable job lookup does; the delivery
// itself is DeliverApprovedSend under that key. The audit row stays the host's (the audit table is Swift's).

// Swift's refusal texts (SQLiteMailStore.sendRequest*Message).
const (
	SendRequestInProgressMessage      = "This message was already approved or sent. Check Sent before asking to send it again."
	SendRequestPossiblySentMessage    = "This message may already have been sent. Check Sent before asking to send it again."
	SendRequestApprovalRunningMessage = "This message's approved send hasn't finished yet (it's waiting, paused or running). Wait for it before asking again."
	idempotencyKeyMismatchMessage     = "The idempotency key belongs to a different delivery."
	uncertainReceiptMismatchMessage   = "A prior uncertain delivery receipt does not match this draft."
	receiptMismatchMessage            = "A prior delivery receipt does not match the current draft."
)

// ErrDraftAccessDenied is authorizeAndEnqueueApprovedDelivery's permissionDenied: the draft isn't this client's.
var ErrDraftAccessDenied = errors.New("This client cannot access that draft.")

// PolicyDraft is what SendRequestPolicy reads of a stored draft.
func PolicyDraft(d DraftRecord) sendrequest.Draft {
	d.normalize()
	return sendrequest.Draft{ID: d.ID, ContentHash: d.ContentHash(), AIGenerated: d.AIGenerated, Subject: d.Subject, BodyPlain: d.BodyPlain,
		To: len(d.To), Cc: len(d.Cc), Bcc: len(d.Bcc), Attachments: len(d.Attachments)}
}

// referenceDate is Foundation's reference date (2001-01-01 UTC): JSONEncoder's default Date encoding counts from it.
var referenceDate = time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)

// sendRequestPayload is SendRequest as SQLiteMailStore's sorted-keys JSONEncoder writes a new request: nil
// optionals left out, expiresAt as seconds since the reference date.
type sendRequestPayload struct {
	DraftID            string   `json:"draftID"`
	ExpiresAt          float64  `json:"expiresAt"`
	ID                 string   `json:"id"`
	Reason             *string  `json:"reason,omitempty"`
	RequestedBy        string   `json:"requestedBy"`
	RequestedDraftHash string   `json:"requestedDraftHash"`
	RiskFlags          []string `json:"riskFlags"`
	RiskScore          int      `json:"riskScore"`
	Status             string   `json:"status"`
}

// SendRequestPayloadJSON is a new request's send_requests.payload_json.
func SendRequestPayloadJSON(r sendrequest.Request) (string, error) {
	flags := r.RiskFlags
	if flags == nil {
		flags = []string{}
	}
	payload, err := json.Marshal(sendRequestPayload{DraftID: r.DraftID, ExpiresAt: r.ExpiresAt.Sub(referenceDate).Seconds(), ID: r.ID,
		Reason: r.Reason, RequestedBy: r.RequestedBy, RequestedDraftHash: r.RequestedDraftHash, RiskFlags: flags, RiskScore: r.RiskScore,
		Status: RequestPending})
	return string(payload), err
}

// RequestSendInput is a RequestSend.
type RequestSendInput struct {
	DraftID      string
	ExpectedHash *string
	Actor        sendrequest.Actor
	Reason       *string
	// IdempotencyKey, when set, is the delivery's key (the browser reply's "browser-send:<key>"): an earlier
	// delivery answers as the receipt.
	IdempotencyKey string
	// RequiredDraftIDPrefix, when set, limits the actor to its own drafts with that ID prefix.
	RequiredDraftIDPrefix *string
	Now                   time.Time
}

// RequestSendResult is the request as stored, and the delivery that answers the idempotency key, if any.
type RequestSendResult struct {
	Request StoredSendRequest
	Receipt *Mutation
	Seq     int64
}

// StoredSendRequest is a send_requests row's members the host shows.
type StoredSendRequest struct {
	ID                 string
	DraftID            string
	RequestedBy        string
	Status             string
	RequestedDraftHash string
	RiskScore          int
	RiskFlags          []string
	Reason             *string
	AccountID          string
}

func storedSendRequest(ctx context.Context, tx sqlTx, id string) (StoredSendRequest, bool, error) {
	var payload string
	var owner sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT payload_json, owner_account_id FROM send_requests WHERE id = ?`, id).Scan(&payload, &owner)
	if errors.Is(err, sql.ErrNoRows) {
		return StoredSendRequest{}, false, nil
	}
	if err != nil {
		return StoredSendRequest{}, false, err
	}
	var p struct {
		DraftID            string   `json:"draftID"`
		RequestedBy        string   `json:"requestedBy"`
		Status             string   `json:"status"`
		RequestedDraftHash string   `json:"requestedDraftHash"`
		RiskScore          int      `json:"riskScore"`
		RiskFlags          []string `json:"riskFlags"`
		Reason             *string  `json:"reason"`
	}
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		return StoredSendRequest{}, false, err
	}
	if p.RiskFlags == nil {
		p.RiskFlags = []string{}
	}
	return StoredSendRequest{ID: id, DraftID: p.DraftID, RequestedBy: p.RequestedBy, Status: p.Status, RequestedDraftHash: p.RequestedDraftHash,
		RiskScore: p.RiskScore, RiskFlags: p.RiskFlags, Reason: p.Reason, AccountID: owner.String}, true, nil
}

// RequestSend is requestSend (no idempotency key) or authorizeAndEnqueueApprovedDelivery's authorization (with
// one), in one write transaction.
func (d *DB) RequestSend(ctx context.Context, in RequestSendInput) (RequestSendResult, error) {
	var out RequestSendResult
	err := d.Update(ctx, func(tx *sql.Tx) error {
		draft, found, err := loadDraft(ctx, tx, in.DraftID)
		if err != nil {
			return err
		}
		if !found {
			return ErrDraftNotFound
		}
		if in.RequiredDraftIDPrefix != nil && (!strings.HasPrefix(draft.ID, *in.RequiredDraftIDPrefix) || draft.CreatedBy != in.Actor.ID) {
			return ErrDraftAccessDenied
		}
		hash := draft.ContentHash()
		if in.ExpectedHash != nil && *in.ExpectedHash != hash {
			return ErrDraftConflict
		}
		candidate, err := sendrequest.RequestSend(PolicyDraft(draft), in.Actor, in.Reason, in.Now)
		if err != nil {
			return err
		}
		if in.IdempotencyKey != "" {
			receipt, request, err := deliveryReceipt(ctx, tx, in, candidate.ID, hash)
			if err != nil || receipt != nil {
				out.Receipt, out.Request = receipt, request
				return err
			}
		}
		if err := refuseReopeningSendRequest(ctx, tx, candidate.ID); err != nil {
			return err
		}
		// retireFinishedDecisionJobs: a finished approval's key is free for the new request's own job.
		if _, err := tx.ExecContext(ctx, `UPDATE core_mutations SET idempotency_key = 'retired:' || id || ':' || idempotency_key
            WHERE idempotency_key = ? AND state IN ('completed', 'failed', 'cancelled')`, "approved-delivery:"+candidate.ID); err != nil {
			return err
		}
		payload, err := SendRequestPayloadJSON(candidate)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO send_requests (id, payload_json, owner_account_id, ownership_kind)
            VALUES (?, ?, ?, 'account')`, candidate.ID, payload, draft.AccountID); err != nil {
			return err
		}
		out.Request = StoredSendRequest{ID: candidate.ID, DraftID: candidate.DraftID, RequestedBy: candidate.RequestedBy, Status: RequestPending,
			RequestedDraftHash: candidate.RequestedDraftHash, RiskScore: candidate.RiskScore, RiskFlags: candidate.RiskFlags, Reason: candidate.Reason,
			AccountID: draft.AccountID}
		out.Seq, err = AppendChange(ctx, tx, ChangeSendRequests, []string{candidate.ID})
		return err
	})
	return out, err
}

// approvedDeliveries are the approved-delivery mutations for a request, newest first.
func approvedDeliveries(ctx context.Context, tx sqlTx, requestID string) ([]Mutation, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+mutationColumns+` FROM core_mutations
        WHERE kind = 'approvedDelivery' AND json_extract(payload_json, '$.requestID') = ? ORDER BY created_at DESC, rowid DESC`, requestID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Mutation
	for rows.Next() {
		m, err := scanMutation(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func deliveryPayload(m Mutation) (requestID, actorID string) {
	var p struct {
		RequestID string `json:"requestID"`
		ActorID   string `json:"actorID"`
	}
	_ = json.Unmarshal([]byte(m.PayloadJSON), &p)
	return p.RequestID, p.ActorID
}

// deliveryReceipt is authorizeAndEnqueueApprovedDelivery's reuse: the delivery under the key (it must be this
// request's, by this actor, over this draft and hash), else an uncertain one for the request and actor, else an
// unfinished one, else a completed one while the request still says it sent (or is sending or approved).
func deliveryReceipt(ctx context.Context, tx sqlTx, in RequestSendInput, requestID, hash string) (*Mutation, StoredSendRequest, error) {
	request, found, err := storedSendRequest(ctx, tx, requestID)
	if err != nil {
		return nil, StoredSendRequest{}, err
	}
	matches := func(checkHash bool) bool {
		return found && request.DraftID == in.DraftID && request.RequestedBy == in.Actor.ID && (!checkHash || request.RequestedDraftHash == hash)
	}
	if existing, ok, err := mutationByKey(ctx, tx, in.IdempotencyKey); err != nil {
		return nil, StoredSendRequest{}, err
	} else if ok {
		existingRequest, existingActor := deliveryPayload(existing)
		if existing.Kind != MutationApprovedDelivery || existingRequest != requestID || existingActor != in.Actor.ID || !matches(true) {
			return nil, StoredSendRequest{}, Refused(idempotencyKeyMismatchMessage)
		}
		return &existing, request, nil
	}
	all, err := approvedDeliveries(ctx, tx, requestID)
	if err != nil {
		return nil, StoredSendRequest{}, err
	}
	var prior []Mutation
	for _, m := range all {
		if r, a := deliveryPayload(m); r == requestID && a == in.Actor.ID {
			prior = append(prior, m)
		}
	}
	for _, m := range prior {
		if m.State == MutationUncertain {
			if !matches(false) {
				return nil, StoredSendRequest{}, Refused(uncertainReceiptMismatchMessage)
			}
			return &m, request, nil
		}
	}
	completedIsReceipt := found && (request.Status == RequestSent || request.Status == RequestSending || request.Status == RequestApproved)
	var reusable *Mutation
	for i := range prior {
		if prior[i].State == MutationQueued || prior[i].State == MutationRunning {
			reusable = &prior[i]
			break
		}
	}
	if reusable == nil && completedIsReceipt {
		for i := range prior {
			if prior[i].State == MutationCompleted {
				reusable = &prior[i]
				break
			}
		}
	}
	if reusable != nil {
		if !matches(true) {
			return nil, StoredSendRequest{}, Refused(receiptMismatchMessage)
		}
		return reusable, request, nil
	}
	return nil, StoredSendRequest{}, nil
}

// refuseReopeningSendRequest: a request may be replaced only when no earlier approval can still send it or may
// have sent it (its status, every approved-delivery mutation for it, whatever its key or actor, and every
// approvedDelivery job for it).
func refuseReopeningSendRequest(ctx context.Context, tx sqlTx, id string) error {
	request, found, err := storedSendRequest(ctx, tx, id)
	if err != nil {
		return err
	}
	if found {
		switch request.Status {
		case RequestApproved, RequestSending, RequestSent:
			return Refused(SendRequestInProgressMessage)
		case RequestDeliveryUncertain:
			return Refused(SendRequestPossiblySentMessage)
		}
	}
	deliveries, err := approvedDeliveries(ctx, tx, id)
	if err != nil {
		return err
	}
	for _, m := range deliveries {
		if m.State == MutationUncertain {
			return Refused(SendRequestPossiblySentMessage)
		}
	}
	for _, m := range deliveries {
		if m.State == MutationQueued || m.State == MutationRunning {
			return Refused(SendRequestApprovalRunningMessage)
		}
	}
	// CR-4: an approvedDelivery job (scheduled, running, or failed sendUncertain) holds it the same way.
	return refuseReopeningForDeliveryJobs(ctx, tx, id)
}
