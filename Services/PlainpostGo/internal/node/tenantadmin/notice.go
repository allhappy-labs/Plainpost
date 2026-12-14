package tenantadmin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	protocolnotification "github.com/allhappy-labs/plainpost/services/protocol/notification"
)

const (
	noticeRoute       = "notice"
	kindNoticeRequest = "node-admin.notice-request.v1"
	noticeSender      = "Plainpost Sync"
	noticeThread      = "service-notice"
)

// noticeTexts are the notices Sync Control may ask for and their push text.
var noticeTexts = map[string]string{
	"erase_in_7_days": "Plainpost Sync will erase your data in 7 days. Open Plainpost to keep it.",
	"erase_in_1_day":  "Plainpost Sync will erase your data tomorrow. Open Plainpost to keep it.",
}

// datedNoticeTexts are those that name a date, which the request gives (P3-5's beta end).
var datedNoticeTexts = map[string]string{
	"beta_ends_in_30_days": "Your free Plainpost Sync beta ends on %s. Choose a plan to keep using it. Your mail stays in your email account.",
	"beta_ends_in_7_days":  "Your free Plainpost Sync beta ends on %s. Choose a plan to keep using it. Your mail stays in your email account.",
	// Central's sign-in changes (email-passkey sign-in design §3): the change's date, and a held passkey's start.
	"sign_in_changed":      "A way to sign in to your Plainpost account changed on %s. If this wasn't you, open Settings › Plainpost Sync › Sign-in methods.",
	"sign_in_passkey_hold": "A passkey was added to your Plainpost account after a sign-in with an emailed code. It starts working on %s unless you cancel it in Settings › Plainpost Sync › Sign-in methods.",
}

// noticeText is what a notice says. A dated kind needs its date, and no other takes one.
func noticeText(notice string, at *time.Time) (string, bool) {
	if text, known := noticeTexts[notice]; known {
		return text, at == nil
	}
	text, known := datedNoticeTexts[notice]
	if !known || at == nil {
		return "", false
	}
	return fmt.Sprintf(text, at.UTC().Format("2 January 2006")), true
}

var noticeIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// noticeRecorder records one notice for every account of a tenant; a repeated
// request ID records nothing more.
type noticeRecorder interface {
	RecordServiceNotice(ctx context.Context, id tenant.ID, requestID, text string) error
}

// repositoryNotices writes each account's event in its tenant's context, where
// the existing drain publishes it. It is addressed to the account, so one with
// no mailbox is warned too.
type repositoryNotices struct {
	repository *nodepostgres.Repository
}

func (n repositoryNotices) RecordServiceNotice(ctx context.Context, id tenant.ID, requestID, text string) error {
	ctx = tenant.WithID(ctx, id)
	publisher := notification.EventPublisher{Sealer: n.repository.ContentSealer()}
	return n.repository.Transact(ctx, func(tx pgx.Tx) error {
		accounts, err := n.repository.ServiceNoticeAccounts(ctx, tx)
		if err != nil {
			return err
		}
		for _, account := range accounts {
			if err := publisher.PublishEvent(ctx, tx, account.String(), notification.Event{
				ID: "service-notice:" + requestID, Kind: protocolnotification.KindServiceNotice, MailboxID: identity.EncodeLogicalMailboxID(notification.AccountNoticeMailbox(account)),
				ThreadID: noticeThread, MessageID: noticeThread + ":" + requestID, Sender: noticeSender, Subject: text,
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

type noticeRequest struct {
	At     *string `json:"at"`
	ID     *string `json:"id"`
	Kind   *string `json:"kind"`
	Notice *string `json:"notice"`
}

func decodeNoticeRequest(w http.ResponseWriter, r *http.Request) (requestID, text string, err error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if err != nil {
		return "", "", errInvalidRequest
	}
	if err := exactMembers(body, "id", "kind", "notice"); err != nil {
		if err := exactMembers(body, "at", "id", "kind", "notice"); err != nil {
			return "", "", err
		}
	}
	var request noticeRequest
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return "", "", errInvalidRequest
	}
	if request.Kind == nil || *request.Kind != kindNoticeRequest || request.ID == nil || !noticeIDPattern.MatchString(*request.ID) || request.Notice == nil {
		return "", "", errInvalidRequest
	}
	var at *time.Time
	if request.At != nil {
		parsed, err := time.Parse(time.RFC3339, *request.At)
		if err != nil {
			return "", "", errInvalidRequest
		}
		at = &parsed
	}
	text, known := noticeText(*request.Notice, at)
	if !known {
		return "", "", errInvalidRequest
	}
	return *request.ID, text, nil
}

// notice answers POST /admin/v1/tenants/{id}/notice with 204. Sync Control's
// warning step retries until it gets one, so a repeated ID does nothing.
func (h *handler) notice(w http.ResponseWriter, r *http.Request, id tenant.ID) {
	requestID, text, err := decodeNoticeRequest(w, r)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, codeInvalidRequest)
		return
	}
	if h.notices == nil || h.directoryReader == nil {
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	h.directory.Forget(id)
	record, found, err := h.directoryReader.ByID(r.Context(), id)
	switch {
	case err != nil:
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	case !found:
		erased, readErr := h.erasedTenant(r.Context(), id)
		switch {
		case readErr != nil:
			writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		case erased:
			writeProblem(w, http.StatusConflict, codeTenantErasing)
		default:
			writeProblem(w, http.StatusNotFound, codeNotFound)
		}
		return
	case record.Installation:
		writeProblem(w, http.StatusNotFound, codeNotFound)
		return
	case record.Lifecycle == tenant.Erasing:
		writeProblem(w, http.StatusConflict, codeTenantErasing)
		return
	}
	if err := h.notices.RecordServiceNotice(r.Context(), id, requestID, text); err != nil {
		if !errors.Is(err, context.Canceled) {
			slog.Warn("tenant admin notice", "code", "tenant_notice_failed")
		}
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
