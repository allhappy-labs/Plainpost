package device

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail/compose"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The local Sent copy (docs/plans/2026-12-03-sent-copy-design.md): the message that went out, as a sync of the
// server's copy would store it, at once and offline too. SentCopy reads the exact sent bytes with the sync's reader;
// the store writes them with the sync's row mapping (RecordSent); the APPEND's APPENDUID binds the copy to the
// server's; and a Sent APPEND that failed is retried by a sentCopyAppend row of the mutation journal.

// SentCopy is the local Sent copy of a message this device (or its Sync Node) sent: raw is the exact bytes that went
// out (compose.Render's Message.Bytes()), read by the reader and mapping a Sent sync reads the server's copy with
// (provider.NormalizeMIMEMessage, incomingMessage, attachmentRows), so the copy shows what went out (the HTML body,
// the attachments with their bytes, the recipients) and the server's copy lands on it unchanged. It is \Seen, its
// INTERNALDATE is sentAt, and it carries the draft's Bcc, which no header names.
func SentCopy(draft sqlite.DraftRecord, raw []byte, sentAt time.Time) (store.IncomingMessage, error) {
	normalized, err := provider.NormalizeMIMEMessage(bytes.NewReader(raw))
	if err != nil {
		return store.IncomingMessage{}, fmt.Errorf("device: reading the sent message: %w", err)
	}
	if normalized.RFCMessageID == "" {
		// A draft ID with letters outside ASCII (a local message ID keeps its folder's) gives a Message-ID the reader
		// refuses: the copy keeps the one it went out with, so it is still the draft's message.
		normalized.RFCMessageID = "<" + draft.ID + "@plainpost.local>"
	}
	// The header block as a sync fetches it (BODY.PEEK[HEADER]: through the blank line), for the classifier.
	header := raw
	if end := bytes.Index(raw, []byte("\r\n\r\n")); end >= 0 {
		header = raw[:end+4]
	}
	normalized.RawHeader = string(header)
	normalized.ReceivedAt = sentAt
	normalized.Flags = []provider.MessageFlag{provider.FlagSeen}
	message := incomingMessage(draft.AccountID, "", "", 0, 0, &normalized)
	if len(normalized.Parts) > 0 {
		// The message went out, so its copy is never refused over an attachment: as a sync does, a part past the limits
		// ends the list there and the parts before it are kept; a message whose parts don't decode
		// (DecodeMIMEAttachments answers none then) keeps none.
		decoded, _ := provider.DecodeMIMEAttachments(bytes.NewReader(raw))
		payloads := make(map[string][]byte, len(decoded))
		for _, part := range decoded {
			payloads[part.Descriptor.Path] = part.Bytes
		}
		message.Attachments, _ = attachmentRows(&normalized, false, func(part provider.PartDescriptor) ([]byte, error) {
			payload, ok := payloads[part.Path]
			if !ok {
				return nil, errors.New("not decoded")
			}
			return payload, nil
		})
	}
	for _, bcc := range draft.Bcc {
		if address := compose.Parts(strings.TrimSpace(bcc)).Address; address != "" {
			message.BCC = append(message.BCC, address)
		}
	}
	return message, nil
}

// sentCopyAttempts bounds a sentCopyAppend row: with the journal's backoff (min(300 s, 2^attempt·2 s)) about an hour
// of retries while the server stays unreachable.
const sentCopyAttempts = 10

// sentCopyRetryDelay is how long after the failed APPEND the retry is first tried (a variable for tests).
var sentCopyRetryDelay = 30 * time.Second

type sentCopyPayload struct {
	MessageID   string `json:"messageID"`
	SentMailbox string `json:"sentMailbox"`
	// RFCMessageID is the message's Message-ID, which the retry searches Sent for before it appends.
	RFCMessageID string `json:"rfcMessageID"`
	// MIME is the exact bytes that went out.
	MIME []byte `json:"mime"`
}

func sentCopyKey(messageID string) string { return "sent-copy:" + messageID }

// sentCopyRetry is the sentCopyAppend row of a sent message whose Sent APPEND failed: RecordSent queues it with the
// local copy.
func (e *Engine) sentCopyRetry(accountID, messageID, sentMailbox, rfcMessageID string, mime []byte) (*sqlite.Mutation, error) {
	payload, err := json.Marshal(sentCopyPayload{MessageID: messageID, SentMailbox: sentMailbox, RFCMessageID: rfcMessageID, MIME: mime})
	if err != nil {
		return nil, err
	}
	return &sqlite.Mutation{Kind: sqlite.MutationSentCopy, AccountID: accountID, MessageID: messageID,
		IdempotencyKey: sentCopyKey(messageID), PayloadJSON: string(payload), MaxAttempts: sentCopyAttempts,
		AvailableAt: sqlite.TimeSeconds(e.cfg.Now().Add(sentCopyRetryDelay))}, nil
}

// sentCopy APPENDs the sent bytes to Sent with \Seen, unless the provider files it. It reports whether a copy was
// appended and, when the server named it (APPENDUID), its (UIDVALIDITY, UID); a failure is logged and returned for
// the caller's retry (the local copy shows the message meanwhile).
func (e *Engine) sentCopy(ctx context.Context, accountID, sentMailbox string, message []byte, messageID string) (bool, *[2]int64, error) {
	account, ok := e.cfg.Accounts.Account(accountID)
	if !ok || providerFilesSent(account) {
		return false, nil, nil
	}
	appended := false
	var key *[2]int64
	err := e.withSession(ctx, accountID, func(session provider.ProviderSession) error {
		var err error
		appended, key, err = e.appendSent(ctx, session, accountID, sentMailbox, message, messageID)
		return err
	})
	if err != nil {
		e.log("sent copy: " + err.Error())
	}
	return appended, key, err
}

// appendSent is one APPEND of a sent message to Sent on session.
func (e *Engine) appendSent(ctx context.Context, session provider.ProviderSession, accountID, sentMailbox string, message []byte,
	messageID string) (bool, *[2]int64, error) {
	validity, err := e.uidValidity(ctx, session, sentMailbox)
	if err != nil {
		return false, nil, err
	}
	outcome, err := session.Apply(ctx, provider.Operation{ID: "sent-" + newID(), Kind: provider.OperationAppend, Append: &provider.AppendOperation{
		Destination: mailboxRef(accountID, sentMailbox, validity), Flags: []provider.MessageFlag{provider.FlagSeen},
		Message: message, MessageID: messageID, Purpose: provider.AppendSentCopy}})
	if err != nil {
		return false, nil, err
	}
	if outcome.State != provider.OutcomeApplied {
		return false, nil, refused("The server didn't take the Sent copy.")
	}
	// The runtime names a UID only under the UIDVALIDITY it selected, the one the APPEND's APPENDUID named.
	if uid, err := strconv.ParseInt(outcome.DestinationRawID, 10, 64); err == nil && uid > 0 && validity > 0 {
		return true, &[2]int64{int64(validity), uid}, nil
	}
	return true, nil, nil
}

// runSentCopy is the journal's retry of a Sent APPEND that failed after the send: it never submits the message
// again. A copy already in Sent (an earlier APPEND whose answer was lost) is found by its Message-ID and bound;
// otherwise the stored bytes are appended once and the local copy is bound to what the server named. An error
// retries the row (journal.go: transient ones up to its attempts).
func (e *Engine) runSentCopy(ctx context.Context, row sqlite.Mutation) error {
	var payload sentCopyPayload
	if err := json.Unmarshal([]byte(row.PayloadJSON), &payload); err != nil || payload.MessageID == "" || len(payload.MIME) == 0 {
		return refused("unreadable Sent copy")
	}
	source, err := e.cfg.Store.AccountDirectSource(ctx, row.AccountID)
	if err != nil {
		return err
	}
	if !source.Eligible(true) {
		// The account follows its Sync Node now, which owns its Sent folder.
		return sqlite.ErrSourceChanged
	}
	var key *[2]int64
	err = e.withSession(ctx, row.AccountID, func(session provider.ProviderSession) error {
		if finder, ok := session.(provider.MessageFinder); ok && payload.RFCMessageID != "" {
			validity, uids, err := finder.FindMessage(ctx, payload.SentMailbox, payload.RFCMessageID)
			if err != nil {
				return err
			}
			if len(uids) > 0 {
				if uid, err := strconv.ParseInt(uids[0], 10, 64); err == nil && uid > 0 && validity > 0 {
					key = &[2]int64{int64(validity), uid}
				}
				return nil
			}
		}
		_, appended, err := e.appendSent(ctx, session, row.AccountID, payload.SentMailbox, payload.MIME, payload.RFCMessageID)
		key = appended
		return err
	})
	if err != nil {
		return err
	}
	persist := context.WithoutCancel(ctx)
	if key != nil {
		seq, err := e.cfg.Store.BindSentCopy(persist, row.AccountID, payload.SentMailbox, payload.MessageID, key[0], key[1])
		if err != nil {
			return err
		}
		e.changed(row.AccountID, seq)
	} else {
		// No coordinate named: the next Sent sync files the server's copy on the local one.
		e.continueInBackground(row.AccountID, []string{payload.SentMailbox})
	}
	return e.cfg.Store.FinishMutation(persist, row.ID, sqlite.MutationCompleted, "")
}

// recordSent writes the local Sent copy of a sent message: SentCopy of the bytes that went out, filed at the
// APPEND's coordinate (key) when there is one, with the durable retry of a failed APPEND (appendErr) queued beside it.
// record carries the draft and the transitions; its Copy, ServerKey and RetryAppend are filled here.
func (e *Engine) recordSent(ctx context.Context, record sqlite.SentRecord, raw []byte, key *[2]int64, appendErr error) (int64, error) {
	sentAt := e.cfg.Now()
	message, err := SentCopy(record.Draft, raw, sentAt)
	if err != nil {
		// The message went out: its transitions are still recorded, and the Sent sync brings the server's copy.
		e.log("sent copy: " + err.Error())
		message = store.IncomingMessage{}
	}
	record.Copy, record.ServerKey = message, key
	if appendErr != nil {
		retry, err := e.sentCopyRetry(record.Draft.AccountID, record.MessageID, record.SentMailbox, "<"+record.Draft.ID+"@plainpost.local>", raw)
		if err != nil {
			return 0, err
		}
		record.RetryAppend = retry
	}
	return e.cfg.Store.RecordSent(ctx, record, sentAt)
}
