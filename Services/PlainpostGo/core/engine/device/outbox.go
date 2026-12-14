package device

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/mail/compose"
	coreidentity "github.com/allhappy-labs/plainpost/services/core/mail/identity"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Sending (P4-d2): Swift's LocalDraftDeliveryService (a draft sent directly, with its DirectSendIntent states) and
// ApprovalSMTPService (an approved send request), with the account send of decision 12 (Graph first for
// Microsoft, token refresh and retry) and the Sent copy rule: APPEND to Sent unless the provider files sent mail
// itself (Gmail, Microsoft). Undo Send: a Direct account's is an undoSend job (core/engine/jobs, P6-j), which
// calls SendDraft at its due time with the job's source generation.
//
// The DirectSendIntent state machine: reserved → submitting → sent | uncertain. A failure proven to have happened
// before DATA (connect, TLS, sign-in, a refused sender or recipient) releases the intent, so the user can send
// again; anything after DATA began is uncertain, never resent: the (draft, hash) stays a barrier.

// SendRequest is SendDraft.
type SendRequest struct {
	DraftID      string
	ExpectedHash string
	// AccountID, when set, must be the draft's.
	AccountID string
	// SentMailbox is the account's Sent folder (accounts.sent_mailbox); "" uses the cached \Sent folder, else "Sent".
	SentMailbox string
	// TrustAnchorsDER: a test SMTP server's roots (the ffi passes them only with Config.allowTestAnchors).
	TrustAnchorsDER [][]byte
	// ExpectedSourceGeneration, when set, is the account's mail source generation the send was decided under (an
	// Undo Send job's, decision 13; P6-j): the intent's reservation and its move to submitting require the source
	// row at it and Direct (no implicit or Node-fallback allowance), else sqlite.ErrSourceChanged with the draft kept.
	ExpectedSourceGeneration *int64
}

// SendResult is a sent draft.
type SendResult struct {
	MessageID              string
	RemoteSentCopyAppended bool
	ViaGraph               bool
}

// ErrSendUncertain: the message may have been sent; it won't be sent again.
var ErrSendUncertain = errors.New("device: the send may have gone out; it won't be sent again")

// ErrLocalPersistence is PostSMTPPersistenceError.localPersistenceFailed: sent, but the local Sent copy couldn't
// be written.
var ErrLocalPersistence = errors.New("device: the message was sent, but saving its Sent copy failed")

// ComposeDraft is a stored draft as the renderer reads it.
func ComposeDraft(d sqlite.DraftRecord) compose.Draft {
	out := compose.Draft{ID: d.ID, From: d.From, To: d.To, Cc: d.Cc, Bcc: d.Bcc, Subject: d.Subject, BodyPlain: d.BodyPlain,
		BodyMarkdown: d.BodyMarkdown, InReplyTo: d.InReplyTo, References: d.References, RecipientNames: d.RecipientNames}
	for _, a := range d.Attachments {
		out.Attachments = append(out.Attachments, compose.Attachment{ID: a.ID, Filename: a.Filename, MIMEType: a.MIMEType, Data: a.Data})
	}
	return out
}

// SendDraft sends a stored draft directly (deliverDirect / deliver(draftID:expectedHash:)).
func (e *Engine) SendDraft(ctx context.Context, request SendRequest) (SendResult, error) {
	run, done, err := e.beginCommit(ctx)
	if err != nil {
		return SendResult{}, err
	}
	defer done()
	ctx = run
	draft, found, err := e.cfg.Store.LoadDraft(ctx, request.DraftID)
	if err != nil {
		return SendResult{}, err
	}
	if !found {
		return SendResult{}, sqlite.ErrDraftNotFound
	}
	hash := draft.ContentHash()
	if request.ExpectedHash != "" && request.ExpectedHash != hash {
		return SendResult{}, sqlite.ErrDraftConflict
	}
	if request.AccountID != "" && request.AccountID != draft.AccountID {
		return SendResult{}, ErrWrongAccount
	}
	accountID := draft.AccountID
	// rejectCompletedOrUncertainSend.
	if state, err := e.cfg.Store.SendIntentState(ctx, draft.ID, hash); err != nil {
		return SendResult{}, err
	} else if state != "" && state != sqlite.SendReserved {
		return SendResult{}, &sqlite.SendIntentError{State: state}
	}
	var fence *sqlite.SourceFence
	if request.ExpectedSourceGeneration != nil {
		fence = &sqlite.SourceFence{AccountID: accountID, Generation: *request.ExpectedSourceGeneration}
	}
	state, err := e.cfg.Store.ReserveDirectSendFenced(ctx, draft.ID, hash, accountID, true, true, fence)
	if err != nil {
		return SendResult{}, err
	}
	if state != sqlite.SendReserved {
		return SendResult{}, &sqlite.SendIntentError{State: state}
	}
	if _, ok := e.cfg.Accounts.Account(accountID); !ok {
		_ = e.cfg.Store.ReleaseSend(context.WithoutCancel(ctx), draft.ID, hash, sqlite.SendReserved)
		return SendResult{}, refused("SMTP credentials are not available.")
	}
	message, err := compose.Render(ComposeDraft(draft), compose.DateHeader(e.cfg.Now()))
	if err != nil {
		_ = e.cfg.Store.ReleaseSend(context.WithoutCancel(ctx), draft.ID, hash, sqlite.SendReserved)
		var invalid *compose.ValidationError
		if errors.As(err, &invalid) {
			return SendResult{}, refused(invalid.Message)
		}
		return SendResult{}, err
	}
	if err := e.cfg.Store.MarkSendSubmittingFenced(ctx, draft.ID, hash, accountID, request.ExpectedSourceGeneration); err != nil {
		if errors.Is(err, sqlite.ErrSourceChanged) {
			// Not submitted: the reservation goes, so the draft (kept) can be sent again once the host decides anew.
			_ = e.cfg.Store.ReleaseSend(context.WithoutCancel(ctx), draft.ID, hash, sqlite.SendReserved)
		}
		return SendResult{}, err
	}
	sent, err := e.cfg.Accounts.Send(ctx, accountID, strings.TrimSpace(draft.From), message.EnvelopeRecipients, message.Bytes(), accounts.SendOptions{TrustAnchorsDER: request.TrustAnchorsDER})
	persist := context.WithoutCancel(ctx)
	if err != nil {
		if provenBeforeData(err) {
			_ = e.cfg.Store.ReleaseSend(persist, draft.ID, hash, sqlite.SendSubmitting)
			return SendResult{}, err
		}
		_ = e.cfg.Store.MarkSendUncertain(persist, draft.ID, hash)
		return SendResult{}, ErrSendUncertain
	}
	result := SendResult{MessageID: coreidentity.DirectSentMessageID(accountID, draft.ID), ViaGraph: sent.ViaGraph}
	sentMailbox := e.sentMailbox(persist, accountID, request.SentMailbox)
	appended, key, appendErr := e.sentCopy(persist, accountID, sentMailbox, message.Bytes(), "<"+draft.ID+"@plainpost.local>")
	result.RemoteSentCopyAppended = appended
	seq, err := e.recordSent(persist, sqlite.SentRecord{Draft: draft, MessageID: result.MessageID, SentMailbox: sentMailbox, DirectHash: hash},
		message.Bytes(), key, appendErr)
	if err != nil {
		_ = e.cfg.Store.MarkSendUncertain(persist, draft.ID, hash)
		if errors.Is(err, sqlite.ErrSourceChanged) {
			return SendResult{}, ErrSendUncertain
		}
		return SendResult{}, ErrLocalPersistence
	}
	e.changed(accountID, seq)
	e.syncSentAfterSend(accountID, sentMailbox, appendErr)
	return result, nil
}

// syncSentAfterSend wakes the journal for the send's own rows (the server draft's erase, a failed APPEND's retry),
// which a runner asleep on an earlier due time would otherwise leave until something else woke it; and syncs Sent
// in the background, so the send's answer never waits for it: the server's copy (the one appended, or the one Gmail
// and Microsoft file themselves) lands on the local copy. A failed APPEND leaves that to its retry; the server is
// likely out of reach now.
func (e *Engine) syncSentAfterSend(accountID, sentMailbox string, appendErr error) {
	e.KickJournal()
	if appendErr == nil {
		e.continueInBackground(accountID, []string{sentMailbox})
	}
}

// provenBeforeData is LocalDraftDeliveryService.provenBeforeData: the send never reached DATA, so the intent can
// be released. Lost after DATA began (or an over-limit reply) is uncertain.
func provenBeforeData(err error) bool {
	var providerErr *accounts.ProviderError
	if errors.As(err, &providerErr) && providerErr.Failure != nil {
		f := providerErr.Failure
		switch f.Kind {
		case failure.Uncertain, failure.ResourceLimit:
			return false
		case failure.Cancelled, failure.Timeout, failure.Unavailable:
			return f.Phase != failure.PhaseData && f.Phase != failure.PhaseFinal
		}
		return true
	}
	var credential *accounts.CredentialError
	if errors.As(err, &credential) || errors.Is(err, accounts.ErrUnknownAccount) || errors.Is(err, accounts.ErrWrongAuth) {
		return true
	}
	return false
}

// ambiguous is SMTPDeliveryAmbiguity.isAmbiguous: an approved send that failed this way is delivery_uncertain.
func ambiguous(err error) bool { return !provenBeforeData(err) }

func (e *Engine) sentMailbox(ctx context.Context, accountID, requested string) string {
	if requested = strings.TrimSpace(requested); requested != "" {
		return requested
	}
	cached, err := e.cachedList(ctx, accountID)
	if err != nil {
		return "Sent"
	}
	return sentPath(cached)
}

// providerFilesSent is MailProviderProfile.providerFilesSentMessages: Gmail and Microsoft file the Sent copy when
// the account sends through their own SMTP server (and a Microsoft OAuth account sends through Graph).
func providerFilesSent(account accounts.Account) bool {
	host := strings.ToLower(strings.TrimSpace(account.SMTP.Host))
	return host == "smtp.gmail.com" || host == "smtp.office365.com" || account.Auth == accounts.AuthOAuthMicrosoft || account.Auth == accounts.AuthOAuthGoogle
}

type approvedDeliveryPayload struct {
	RequestID string `json:"requestID"`
	ActorID   string `json:"actorID"`
	// JobID is the approvedDelivery core job that started the delivery (CR-4; sqlite.ApprovedDeliveryOfJob).
	JobID string `json:"jobID,omitempty"`
}

// ApprovedSend is DeliverApprovedSend.
type ApprovedSend struct {
	RequestID   string
	ActorID     string
	OperationID string
	// IdempotencyKey, when set, keys the delivery (the browser reply's, as RequestSend answered it); "" is
	// "approved-delivery:<requestID>", where a finished delivery's key is reused by the next approval.
	IdempotencyKey  string
	SentMailbox     string
	TrustAnchorsDER [][]byte
	// JobID, when set, is the approvedDelivery core job delivering it (CR-4): the outbox row records it, so the
	// job resumed after a crash finds its own delivery and never starts a second one.
	JobID string
}

// DeliverApprovedSend is the approved-delivery job (deliverApprovedSend → ApprovalSMTPService.approveAndSend) for
// a Direct account: claim (→ sending), send, Sent copy, the local copy (identity.SentMessageID: one row with the synced
// Sent copy) and sent. A failure
// after DATA, or a crash while it runs, is delivery_uncertain and never resent. The draft stays (Swift's
// approval path doesn't delete it).
func (e *Engine) DeliverApprovedSend(ctx context.Context, request ApprovedSend) (SendResult, error) {
	run, done, err := e.beginCommit(ctx)
	if err != nil {
		return SendResult{}, err
	}
	defer done()
	ctx = run
	persist := context.WithoutCancel(ctx)
	sendRequest, found, err := e.cfg.Store.LoadSendRequest(ctx, request.RequestID)
	if err != nil {
		return SendResult{}, err
	}
	if !found {
		return SendResult{}, refused("Send request was not found.")
	}
	draft, found, err := e.cfg.Store.LoadDraft(ctx, sendRequest.DraftID)
	if err != nil {
		return SendResult{}, err
	}
	if !found {
		return SendResult{}, sqlite.ErrDraftNotFound
	}
	accountID := draft.AccountID
	source, err := e.cfg.Store.AccountDirectSource(ctx, accountID)
	if err != nil {
		return SendResult{}, err
	}
	if !source.Eligible(true) {
		return SendResult{}, sqlite.ErrSourceChanged
	}
	payload, _ := json.Marshal(approvedDeliveryPayload{RequestID: request.RequestID, ActorID: request.ActorID, JobID: request.JobID})
	key, replaceTerminal := "approved-delivery:"+request.RequestID, true
	if request.IdempotencyKey != "" {
		key, replaceTerminal = request.IdempotencyKey, false
	}
	row, inserted, err := e.cfg.Store.EnqueueMutation(ctx, sqlite.Mutation{Kind: sqlite.MutationApprovedDelivery, AccountID: accountID,
		IdempotencyKey: key, PayloadJSON: string(payload), State: sqlite.MutationRunning, MaxAttempts: 1}, replaceTerminal)
	if err != nil {
		return SendResult{}, err
	}
	if !inserted {
		return SendResult{}, refused("This send is already in progress.")
	}
	fail := func(state, status string, err error) (SendResult, error) {
		_ = e.cfg.Store.FinishMutation(persist, row.ID, state, err.Error())
		if seq, serr := e.cfg.Store.SetSendRequestStatus(persist, request.RequestID, status, ""); serr == nil {
			e.changed(accountID, seq)
		}
		return SendResult{}, err
	}
	hash := draft.ContentHash()
	if seq, err := e.cfg.Store.ClaimSendRequest(ctx, request.RequestID, request.ActorID, hash, request.OperationID); err != nil {
		_ = e.cfg.Store.FinishMutation(persist, row.ID, sqlite.MutationFailed, err.Error())
		return SendResult{}, err
	} else {
		e.changed(accountID, seq)
	}
	message, err := compose.Render(ComposeDraft(draft), compose.DateHeader(e.cfg.Now()))
	if err != nil {
		var invalid *compose.ValidationError
		if errors.As(err, &invalid) {
			err = refused(invalid.Message)
		}
		return fail(sqlite.MutationFailed, sqlite.RequestFailed, err)
	}
	if _, err := e.cfg.Accounts.Send(ctx, accountID, strings.TrimSpace(draft.From), message.EnvelopeRecipients, message.Bytes(), accounts.SendOptions{TrustAnchorsDER: request.TrustAnchorsDER}); err != nil {
		if ambiguous(err) {
			_, _ = fail(sqlite.MutationUncertain, sqlite.RequestDeliveryUncertain, err)
			return SendResult{}, ErrSendUncertain
		}
		return fail(sqlite.MutationFailed, sqlite.RequestFailed, err)
	}
	result := SendResult{MessageID: coreidentity.SentMessageID(accountID, draft.ID)}
	sentMailbox := e.sentMailbox(persist, accountID, request.SentMailbox)
	appended, serverKey, appendErr := e.sentCopy(persist, accountID, sentMailbox, message.Bytes(), "<"+draft.ID+"@plainpost.local>")
	result.RemoteSentCopyAppended = appended
	seq, err := e.recordSent(persist, sqlite.SentRecord{Draft: draft, MessageID: result.MessageID, SentMailbox: sentMailbox, RequestID: request.RequestID},
		message.Bytes(), serverKey, appendErr)
	if err != nil {
		_, _ = fail(sqlite.MutationUncertain, sqlite.RequestDeliveryUncertain, err)
		return SendResult{}, ErrLocalPersistence
	}
	e.changed(accountID, seq)
	e.syncSentAfterSend(accountID, sentMailbox, appendErr)
	_ = e.cfg.Store.FinishMutation(persist, row.ID, sqlite.MutationCompleted, "")
	return result, nil
}

// ClaimRoutedSend is claimSendRequestForDelivery(deliveryOperationID:) for an approved send the host's mail-intent
// router sends (a Sync Node account's, P4-f3): pending (approved by actorID with currentHash) or approved with currentHash
// → sending with operationID. The approval policy and the audit rows are the host's.
func (e *Engine) ClaimRoutedSend(ctx context.Context, requestID, actorID, currentHash, operationID string) error {
	sendRequest, found, err := e.cfg.Store.LoadSendRequest(ctx, requestID)
	if err != nil {
		return err
	}
	if !found {
		return refused("Send request not found.")
	}
	seq, err := e.cfg.Store.ClaimSendRequest(ctx, requestID, actorID, currentHash, operationID)
	if err == nil {
		e.changed(sendRequest.OwnerAccountID, seq)
	}
	return err
}

// SettleRoutedSend is settleRoutedSendRequest (P4-f3): the request moves once its routed intent settled; answers
// whether it moved.
func (e *Engine) SettleRoutedSend(ctx context.Context, requestID, status, operationID string) (bool, error) {
	sendRequest, found, err := e.cfg.Store.LoadSendRequest(ctx, requestID)
	if err != nil {
		return false, err
	}
	if !found {
		return false, refused("Send request not found.")
	}
	changed, seq, err := e.cfg.Store.SettleRoutedSendRequest(ctx, requestID, status, operationID)
	if err == nil && changed {
		e.changed(sendRequest.OwnerAccountID, seq)
	}
	return changed, err
}

// CancelSendRequest is SQLiteMailStore.cancelSendRequest: the pending request becomes cancelled (the canonical
// pending → cancelled transition only); nothing is sent and the request's other members are kept. The audit row is
// the host's.
func (e *Engine) CancelSendRequest(ctx context.Context, requestID string) error {
	sendRequest, found, err := e.cfg.Store.LoadSendRequest(ctx, requestID)
	if err != nil {
		return err
	}
	if !found {
		return refused("Send request not found.")
	}
	seq, err := e.cfg.Store.SetSendRequestStatus(ctx, requestID, sqlite.RequestCancelled, "")
	if err == nil {
		e.changed(sendRequest.OwnerAccountID, seq)
	}
	return err
}

// DenySend is the deny-send job: the request becomes denied by actorID; nothing is sent.
func (e *Engine) DenySend(ctx context.Context, requestID, actorID string) error {
	sendRequest, found, err := e.cfg.Store.LoadSendRequest(ctx, requestID)
	if err != nil {
		return err
	}
	if !found {
		return refused("Send request was not found.")
	}
	seq, err := e.cfg.Store.SetSendRequestStatus(ctx, requestID, sqlite.RequestDenied, actorID)
	if err == nil {
		e.changed(sendRequest.OwnerAccountID, seq)
	}
	return err
}

// Calendar mail (phase 7 plan, decision 8; P7-e1): the device calendar's iMIP messages (a REPLY, an organizer's
// REQUEST or update) go through this outbox, asynchronously. The calendar's worker hands a frozen message to
// SubmitPreparedMIME and records its delivery step queued; the journal's runner (journal.go, the outbox lane) sends
// it, and the outcome hook (Events.CalendarMail) settles the step. Exactly once:
//   - The enqueue is idempotent by the submission's ID (the row's unique idempotency key): a second enqueue of the
//     same ID answers the existing row and its state, never a second row. So a crash between the enqueue and the
//     step's queued record is harmless: the step is still pending, its next claim enqueues again and finds the row.
//   - The row is due at once: calendar mail has no Undo Send delay (P6-j's undoSend jobs never carry it).
//   - The pre-send fence runs in this lane just before SMTP (Config.CalendarFence: the connection and the step's
//     generation still current, the step still queued; and the account's mail source still Direct, P6-e's rule): a
//     failed fence cancels the row and the step fails as superseded.
//   - The outbox's uncertain-send semantics apply unchanged: a send that may have been accepted (after DATA began,
//     or a crash while the row ran, RecoverRunning) is uncertain and never sent again.

// MutationCalendarMail is a calendar iMIP message in the outbox.
const MutationCalendarMail = sqlite.MutationCalendarMail

// calendarMailAttempts is how many times a send that fails before DATA is tried before the row fails.
const calendarMailAttempts = 5

// PreparedMIME is one calendar message for the outbox: calendar.MailSubmission's frozen bytes.
type PreparedMIME struct {
	// SubmissionID keys the row (calendar.MailSubmission.ID).
	SubmissionID string
	AccountID    string
	// MessageID is the message's Message-ID (its Sent copy's).
	MessageID string
	From      string
	To        []string
	MIME      []byte
}

// Prepared MIME states (PreparedMIMEOutcome.State).
const (
	PreparedQueued    = "queued"
	PreparedSent      = "sent"
	PreparedFailed    = "failed"
	PreparedUncertain = "uncertain"
	// PreparedCancelled: the pre-send fence refused the row; nothing was sent.
	PreparedCancelled = "cancelled"
)

// PreparedMIMEOutcome is a calendar message's state in the outbox.
type PreparedMIMEOutcome struct {
	SubmissionID string
	AccountID    string
	State        string
	// SentCopy is the Sent copy's state of a sent message: provider_managed, appended or missing.
	SentCopy string
	// Message is a bounded reason of a failed, uncertain or cancelled row.
	Message string
}

// ErrCalendarSuperseded is the pre-send fence's refusal: the message's connection, generation or step is no longer
// current. The row is cancelled; anything else the fence answers is retried.
var ErrCalendarSuperseded = errors.New("device: the calendar message was superseded before it was sent")

// ErrCalendarNotReady is the pre-send fence's "not yet" (a calendar carry-over is pending: the operation may only not
// have come over): the row waits and is tried again without spending a send attempt.
var ErrCalendarNotReady = errors.New("device: the calendar can't answer the pre-send check yet")

type calendarMailPayload struct {
	SubmissionID string   `json:"submissionID"`
	MessageID    string   `json:"messageID"`
	From         string   `json:"from"`
	To           []string `json:"to"`
	MIME         []byte   `json:"mime"`
}

type calendarMailResult struct {
	SentCopy string `json:"sentCopy,omitempty"`
	Message  string `json:"message,omitempty"`
}

func calendarMailKey(submissionID string) string { return "calendar-mail:" + submissionID }

// SubmitPreparedMIME enqueues a calendar message, once per submission ID, and answers its row's state. A row that
// already ended answers its outcome (the caller settles its step with it).
func (e *Engine) SubmitPreparedMIME(ctx context.Context, m PreparedMIME) (PreparedMIMEOutcome, error) {
	if m.SubmissionID == "" || m.AccountID == "" || strings.TrimSpace(m.From) == "" || len(m.To) == 0 || len(m.MIME) == 0 {
		return PreparedMIMEOutcome{}, refused("A calendar message needs its ID, account, sender, recipients and body.")
	}
	run, done, err := e.beginCommit(ctx)
	if err != nil {
		return PreparedMIMEOutcome{}, err
	}
	defer done()
	payload, err := json.Marshal(calendarMailPayload{SubmissionID: m.SubmissionID, MessageID: m.MessageID, From: m.From, To: m.To, MIME: m.MIME})
	if err != nil {
		return PreparedMIMEOutcome{}, err
	}
	// Due at once (AvailableAt zero is now): no Undo Send delay for iMIP.
	row, inserted, err := e.cfg.Store.EnqueueMutation(run, sqlite.Mutation{Kind: sqlite.MutationCalendarMail, AccountID: m.AccountID,
		IdempotencyKey: calendarMailKey(m.SubmissionID), PayloadJSON: string(payload), MaxAttempts: calendarMailAttempts}, false)
	if err != nil {
		return PreparedMIMEOutcome{}, err
	}
	if !inserted && (row.Kind != sqlite.MutationCalendarMail || row.AccountID != m.AccountID) {
		return PreparedMIMEOutcome{}, refused("Another outbox row holds this calendar message's ID.")
	}
	if inserted {
		e.KickJournal()
	}
	return calendarMailOutcome(m.SubmissionID, row), nil
}

// PreparedMIMEState answers a calendar message's state by its submission ID (found false: nothing was enqueued).
func (e *Engine) PreparedMIMEState(ctx context.Context, submissionID string) (PreparedMIMEOutcome, bool, error) {
	row, found, err := e.cfg.Store.MutationByKey(ctx, calendarMailKey(submissionID))
	if err != nil || !found || row.Kind != sqlite.MutationCalendarMail {
		return PreparedMIMEOutcome{}, false, err
	}
	return calendarMailOutcome(submissionID, row), true, nil
}

func calendarMailOutcome(submissionID string, row sqlite.Mutation) PreparedMIMEOutcome {
	out := PreparedMIMEOutcome{SubmissionID: submissionID, AccountID: row.AccountID}
	var result calendarMailResult
	if row.LastError != "" && json.Unmarshal([]byte(row.LastError), &result) != nil {
		result.Message = row.LastError
	}
	switch row.State {
	case sqlite.MutationQueued, sqlite.MutationRunning:
		out.State = PreparedQueued
	case sqlite.MutationCompleted:
		out.State, out.SentCopy = PreparedSent, result.SentCopy
	case sqlite.MutationFailed:
		out.State, out.Message = PreparedFailed, result.Message
	case sqlite.MutationCancelled:
		out.State, out.Message = PreparedCancelled, result.Message
	default:
		out.State, out.Message = PreparedUncertain, result.Message
	}
	return out
}

// runCalendarMail is the outbox lane's send of one calendar message. It finishes the row itself (sent, failed,
// cancelled, uncertain) and returns an error only when nothing reached the server, so the runner may try again.
func (e *Engine) runCalendarMail(ctx context.Context, row sqlite.Mutation) error {
	var payload calendarMailPayload
	if err := json.Unmarshal([]byte(row.PayloadJSON), &payload); err != nil || payload.SubmissionID == "" {
		e.finishCalendarMail(ctx, row, sqlite.MutationFailed, calendarMailResult{Message: "unreadable calendar message"})
		return nil
	}
	// The pre-send fence, just before SMTP: the account still Direct (P6-e), then the calendar's own check.
	source, err := e.cfg.Store.AccountDirectSource(ctx, row.AccountID)
	if err != nil {
		return err
	}
	if !source.Eligible(false) {
		e.finishCalendarMail(ctx, row, sqlite.MutationCancelled, calendarMailResult{Message: "the account's mail source changed"})
		return nil
	}
	if e.cfg.CalendarFence == nil {
		return errCalendarFenceUnavailable
	}
	if err := e.cfg.CalendarFence(ctx, payload.SubmissionID, row.AccountID); err != nil {
		if errors.Is(err, ErrCalendarSuperseded) {
			e.finishCalendarMail(ctx, row, sqlite.MutationCancelled, calendarMailResult{Message: "superseded"})
			return nil
		}
		return err // the calendar couldn't answer now (a reset, a busy store): nothing was sent, try again
	}
	if _, ok := e.cfg.Accounts.Account(row.AccountID); !ok {
		e.finishCalendarMail(ctx, row, sqlite.MutationFailed, calendarMailResult{Message: "the account is gone"})
		return nil
	}
	_, err = e.cfg.Accounts.Send(ctx, row.AccountID, strings.TrimSpace(payload.From), payload.To, payload.MIME, accounts.SendOptions{TrustAnchorsDER: e.cfg.TrustAnchorsDER})
	persist := context.WithoutCancel(ctx)
	if err != nil {
		if !provenBeforeData(err) {
			e.finishCalendarMail(persist, row, sqlite.MutationUncertain, calendarMailResult{Message: "the send may have gone out"})
			return nil
		}
		if transient(err) && row.Attempt < row.MaxAttempts {
			return err
		}
		e.finishCalendarMail(persist, row, sqlite.MutationFailed, calendarMailResult{Message: truncateReason(err.Error())})
		return nil
	}
	sentCopy := "missing"
	if account, ok := e.cfg.Accounts.Account(row.AccountID); ok && providerFilesSent(account) {
		sentCopy = "provider_managed"
	} else if appended, _, _ := e.sentCopy(persist, row.AccountID, e.sentMailbox(persist, row.AccountID, ""), payload.MIME, payload.MessageID); appended {
		sentCopy = "appended"
	}
	e.finishCalendarMail(persist, row, sqlite.MutationCompleted, calendarMailResult{SentCopy: sentCopy})
	return nil
}

var errCalendarFenceUnavailable = errors.New("device: the calendar fence isn't attached yet")

// finishCalendarMail ends a calendar message's row and tells the calendar (Events.CalendarMail). A lost hook is
// harmless: the calendar reconciles its queued steps against PreparedMIMEState.
func (e *Engine) finishCalendarMail(ctx context.Context, row sqlite.Mutation, state string, result calendarMailResult) {
	raw, _ := json.Marshal(result)
	if err := e.cfg.Store.FinishMutation(ctx, row.ID, state, string(raw)); err != nil {
		e.log("calendar mail: " + err.Error())
		return
	}
	row.State, row.LastError = state, string(raw)
	if e.cfg.Events.CalendarMail != nil {
		var payload calendarMailPayload
		_ = json.Unmarshal([]byte(row.PayloadJSON), &payload)
		e.cfg.Events.CalendarMail(calendarMailOutcome(payload.SubmissionID, row))
	}
}

func truncateReason(s string) string {
	if len(s) > 240 {
		return s[:240]
	}
	return s
}

// AccountIdentity is a device account's provider identity, as its sessions derive it (sessionConfig): the calendar
// keys its store by the account ID and sends from the logical mailbox (phase 7 P7-e1).
func AccountIdentity(accountID string) (identity.AccountID, identity.LogicalMailboxID) {
	return identity.AccountID(uuid.NewSHA1(uuid.NameSpaceURL, []byte("plainpost-device:"+accountID))), logicalMailbox(accountID)
}

// MessageRef is a stored message's provider coordinates in one of its mailboxes.
func MessageRef(accountID, mailboxPath string, uidValidity uint32, uid int64) provider.ProviderMessageRef {
	return provider.ProviderMessageRef{Mailbox: mailboxRef(accountID, mailboxPath, uidValidity), RawID: strconv.FormatInt(uid, 10)}
}
