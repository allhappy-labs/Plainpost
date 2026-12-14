package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail/bodytext"
)

// The Node mirror's mail-writing ops (FamilyMirror): ports of commitMirroredMessage, syncMirroredMemberships,
// withdrawSeenIntent, removeLegacyNodeHandleMailboxes, removeMirroredMessage, completeMirrorHydration and
// failMirrorHydration in SQLiteMailStore+NodeMailMirror.swift, with their private helpers. Each logs the message
// IDs whose list rows it changed under ChangeMailbox (decision 10).

func init() {
	RegisterOp(FamilyMirror, "CommitMirroredMessage", Op(commitMirroredMessage))
	RegisterOp(FamilyMirror, "SyncMirroredMemberships", Op(syncMirroredMemberships))
	RegisterOp(FamilyMirror, "WithdrawSeenIntent", Op(withdrawSeenIntent))
	RegisterOp(FamilyMirror, "RemoveLegacyNodeHandleMailboxes", Op(removeLegacyNodeHandleMailboxes))
	RegisterOp(FamilyMirror, "RemoveMirroredMessage", Op(removeMirroredMessage))
	RegisterOp(FamilyMirror, "CompleteMirrorHydration", Op(completeMirrorHydration))
	RegisterOp(FamilyMirror, "FailMirrorHydration", Op(failMirrorHydration))
}

// maximumMirroredMemberships is Swift's maximumMirroredMemberships.
const maximumMirroredMemberships = 200

// Swift's NodeMirrorHydrationState raw values.
const (
	hydrationPending  = "pending"
	hydrationComplete = "complete"
	hydrationFailed   = "failed"
)

// CommitMirroredMessageOp is commitMirroredMessage(_:metadata:scope:nodeMessageID:memberships:notification:
// preserveExistingBodies:hydration:nodeAttachmentIDs:providerThreadID:listUnsubscribe:). hydration is "pending" or
// "complete" ("failed" refuses invalidMirrorPayload, as in Swift). The core gives the message its thread and, when
// it is new, its category (decision 11, P5-h2): ProviderThreadID is the Node's thread ID for it (a Gmail one is
// stored, mirrorProviderThreadID), ListUnsubscribe its List-Unsubscribe header as the Node sends it.
type CommitMirroredMessageOp struct {
	Message                MirroredMessage                 `json:"message"`
	Metadata               SearchMetadata                  `json:"metadata"`
	Scope                  NodeMirrorScope                 `json:"scope"`
	NodeMessageID          string                          `json:"nodeMessageID"`
	Memberships            []MirroredMembership            `json:"memberships"`
	Notification           IncomingNotificationDisposition `json:"notification"`
	PreserveExistingBodies bool                            `json:"preserveExistingBodies"`
	Hydration              string                          `json:"hydration"`
	NodeAttachmentIDs      []string                        `json:"nodeAttachmentIDs"`
	ProviderThreadID       *string                         `json:"providerThreadID,omitempty"`
	ListUnsubscribe        *string                         `json:"listUnsubscribe,omitempty"`
}

// CommitMirroredMessageResult is Swift's IncomingMessageCommitResult plus the new-mail candidate the Swift
// wrapper turns into the Mac's local alert.
type CommitMirroredMessageResult struct {
	Kind                     string            `json:"kind"`
	MessageID                string            `json:"messageID"`
	InsertedMembership       bool              `json:"insertedMembership"`
	InsertedCanonicalMessage bool              `json:"insertedCanonicalMessage"`
	NewMailCandidate         *NewMailCandidate `json:"newMailCandidate,omitempty"`
}

// commitMirroredMessage ports commitMirroredMessage: commits one Node message into scope's account in one
// transaction: every membership through the direct-sync commit (INBOX first, so only an INBOX membership can
// notify), the membership flags, the Node link, and the removal of this account's memberships of the local
// message that no Node message lists any more. A key already held by another local message refuses with
// messageIdentityMismatch and nothing is written. preserveExistingBodies keeps a stored body when the Node page
// omitted it. A link that is already hydrated stays hydrated.
//
// Threading and category (decision 11, P5-h2): the message is written with its committed thread (a new one with
// the header formula's), then takes the account's rule over the stored set it joined (threading.go's rethread step:
// the header rule for a Sync Node account, in Node mode and fallback alike), moving any other message whose ID that
// changes through the ID-change transaction; the thread row is cached as the page writer caches it. The rethread
// step is the op list's: a run of commits shares one at its end, or before the next op that isn't a commit
// (flushMirrorThreads), each moved message logged once with its thread before the list. A new message's
// category is classify's over its From, Subject, preview and the Node's List-Unsubscribe.
//
// App-DB split (decision 10, core part first): Swift's writeIncomingMessage inserts the Mac's local new-mail alert
// (mac_new_mail_events, app DB) and the commit posts .operations when it did. The op instead returns
// newMailCandidate; the Swift wrapper applies the alert window, inserts the event and posts .operations.
func commitMirroredMessage(o *OpTx, in CommitMirroredMessageOp) (any, error) {
	if err := in.Notification.validate(); err != nil {
		return nil, err
	}
	if len(in.Message.Labels) > 0 {
		// The mirror always commits labels: []; importUserVisibleLabels (labels are definitions, app DB) isn't here.
		return nil, Refuse(RefusalInvalidMirrorPayload, "mirrored labels")
	}
	scope := in.Scope
	memberships := normalizedMemberships(in.Memberships)
	if err := validateMirroredMemberships(memberships, scope, in.NodeMessageID); err != nil {
		return nil, err
	}
	switch in.Hydration {
	case hydrationPending, hydrationComplete:
	case hydrationFailed:
		return nil, Refuse(RefusalInvalidMirrorPayload, "failed hydration")
	default:
		return nil, &InvalidOpError{Message: "hydration " + in.Hydration}
	}
	message := in.Message.normalized()
	if err := requireMirrorScope(o, scope); err != nil {
		return nil, err
	}
	if err := requireMirrorOwnedKeys(o, memberships, message.ID); err != nil {
		return nil, err
	}
	linked, err := mirrorLinkedMessageID(o, scope.AccountID, in.NodeMessageID)
	if err != nil {
		return nil, err
	}
	if linked != nil && *linked != message.ID {
		return nil, Refuse(RefusalMessageIdentityMismatch, "node message linked to another message")
	}
	// A confirmed change the Node doesn't show yet keeps the device's state: the copies it removed stay out, and
	// with none left the local copies stay as they are.
	memberships, err = holdingConfirmedChanges(o, message.ID, memberships)
	if err != nil {
		return nil, err
	}
	ordered := inboxFirstMemberships(memberships)
	summary := message
	if len(memberships) > 0 {
		summary = message.withMailboxPath(ordered[0].Key.MailboxPath)
	}
	if in.PreserveExistingBodies {
		var preview, body string
		var bodyHTML sql.NullString
		err := o.QueryRow("SELECT preview, "+bodyTextOf("messages.id")+", "+bodyHTMLOf("messages.id")+" FROM messages WHERE id = ?", message.ID).Scan(&preview, &body, &bodyHTML)
		switch {
		case err == nil:
			var html *string
			if bodyHTML.Valid {
				html = &bodyHTML.String
			}
			summary = summary.replacingBodies(preview, body, html)
		case !errors.Is(err, sql.ErrNoRows):
			return nil, err
		}
	}
	paths := make([]string, 0, len(memberships))
	for _, membership := range memberships {
		paths = append(paths, membership.Key.MailboxPath)
	}
	if err := ensureMirroredMailboxes(o, scope.AccountID, paths); err != nil {
		return nil, err
	}
	threads, err := prepareMirrorThread(o, scope.AccountID, message, in.ProviderThreadID, in.ListUnsubscribe)
	if err != nil {
		return nil, err
	}
	result := CommitMirroredMessageResult{Kind: "CommitMirroredMessageResult", MessageID: message.ID}
	defer o.deferSearch(message.ID)()
	for index, membership := range ordered {
		written, err := writeIncomingMessage(o, summary, in.Metadata, scope.AccountID, membership.Key.MailboxPath,
			membership.Key.UIDValidity, membership.Key.UID, in.Notification, threads)
		if err != nil {
			return nil, err
		}
		if index == 0 {
			result.InsertedCanonicalMessage = written.insertedCanonicalMessage
		}
		result.InsertedMembership = result.InsertedMembership || written.insertedMembership
		if result.NewMailCandidate == nil {
			result.NewMailCandidate = written.newMailCandidate
		}
	}
	if len(ordered) > 0 {
		if err := threads.thread(o, message); err != nil {
			return nil, err
		}
	}
	if _, err := o.Exec(`
		INSERT INTO node_mirror_message_links (
		    account_id, node_message_id, message_id, hydration_state, snapshot_generation
		) VALUES (?, ?, ?, ?, `+mirrorCurrentGenerationSQL+`)
		ON CONFLICT(account_id, node_message_id) DO UPDATE SET
		    message_id = excluded.message_id,
		    snapshot_generation = excluded.snapshot_generation,
		    audit_retry_at = NULL,
		    hydration_state = CASE
		        WHEN node_mirror_message_links.hydration_state = 'complete' THEN 'complete'
		        WHEN node_mirror_message_links.hydration_state = 'failed'
		            AND excluded.hydration_state != 'complete' THEN 'failed'
		        ELSE excluded.hydration_state END`,
		scope.AccountID, in.NodeMessageID, message.ID, in.Hydration, scope.AccountID); err != nil {
		return nil, err
	}
	if err := keepConfirmedChangeExpiryAudit(o, scope.AccountID, in.NodeMessageID, message.ID); err != nil {
		return nil, err
	}
	if len(memberships) > 0 {
		if err := applyMirrorMemberships(o, scope, in.NodeMessageID, message.ID, memberships, false); err != nil {
			return nil, err
		}
	}
	if _, err := o.Exec("DELETE FROM node_mirror_attachment_links WHERE message_id = ?", message.ID); err != nil {
		return nil, err
	}
	for ordinal, attachmentID := range in.NodeAttachmentIDs {
		if _, err := o.Exec("INSERT INTO node_mirror_attachment_links (message_id, ordinal, node_attachment_id) VALUES (?, ?, ?)",
			message.ID, ordinal, attachmentID); err != nil {
			return nil, err
		}
	}
	if err := o.flushSearch(); err != nil {
		return nil, err
	}
	o.Changed(ChangeMailbox, message.ID)
	return result, nil
}

// SyncMirroredMembershipsOp is syncMirroredMemberships(scope:nodeMessageID:memberships:).
type SyncMirroredMembershipsOp struct {
	Scope         NodeMirrorScope      `json:"scope"`
	NodeMessageID string               `json:"nodeMessageID"`
	Memberships   []MirroredMembership `json:"memberships"`
}

// BoolResult is the result of an op whose Swift method returns a Bool.
type BoolResult struct {
	Kind  string `json:"kind"`
	Value bool   `json:"value"`
}

// syncMirroredMemberships ports syncMirroredMemberships, re-coordination without content: sets the linked
// message's memberships in this account to exactly memberships (plus those other Node messages own). False when
// the Node message is not linked.
func syncMirroredMemberships(o *OpTx, in SyncMirroredMembershipsOp) (any, error) {
	result := BoolResult{Kind: "SyncMirroredMembershipsResult"}
	scope := in.Scope
	memberships := normalizedMemberships(in.Memberships)
	if err := validateMirroredMemberships(memberships, scope, in.NodeMessageID); err != nil {
		return nil, err
	}
	if err := requireMirrorScope(o, scope); err != nil {
		return nil, err
	}
	linked, err := mirrorLinkedMessageID(o, scope.AccountID, in.NodeMessageID)
	if err != nil || linked == nil {
		return result, err
	}
	messageID := *linked
	if err := requireMirrorOwnedKeys(o, memberships, messageID); err != nil {
		return nil, err
	}
	memberships, err = holdingConfirmedChanges(o, messageID, memberships)
	if err != nil {
		return nil, err
	}
	if len(memberships) > 0 {
		paths := make([]string, 0, len(memberships))
		for _, membership := range memberships {
			paths = append(paths, membership.Key.MailboxPath)
		}
		if err := ensureMirroredMailboxes(o, scope.AccountID, paths); err != nil {
			return nil, err
		}
		if err := applyMirrorMemberships(o, scope, in.NodeMessageID, messageID, memberships, true); err != nil {
			return nil, err
		}
	}
	if _, err := o.Exec("UPDATE node_mirror_message_links SET audit_retry_at = NULL WHERE account_id = ? AND node_message_id = ?",
		scope.AccountID, in.NodeMessageID); err != nil {
		return nil, err
	}
	if err := keepConfirmedChangeExpiryAudit(o, scope.AccountID, in.NodeMessageID, messageID); err != nil {
		return nil, err
	}
	o.Changed(ChangeMailbox, messageID)
	result.Value = true
	return result, nil
}

// WithdrawSeenIntentOp is withdrawSeenIntent(messageID:desiredSeen:).
type WithdrawSeenIntentOp struct {
	MessageID   string `json:"messageID"`
	DesiredSeen bool   `json:"desiredSeen"`
}

// withdrawSeenIntent ports withdrawSeenIntent: a read or unread change shown before its Sync Node answered ended
// without taking effect, so the message shows its provider read state again, as its mirrored flags last had it
// (INBOX first, else the lowest copy). A newer change (the seen intent now wants the other state) is kept. True
// when the intent was withdrawn (Swift then posts .mailbox; logged here).
func withdrawSeenIntent(o *OpTx, in WithdrawSeenIntentOp) (any, error) {
	result := BoolResult{Kind: "WithdrawSeenIntentResult"}
	desired, err := desiredSeenState(o, in.MessageID)
	if err != nil {
		return nil, err
	}
	if desired == nil || *desired != in.DesiredSeen {
		return result, nil
	}
	if _, err := o.Exec("DELETE FROM message_seen_intents WHERE message_id = ?", in.MessageID); err != nil {
		return nil, err
	}
	var flags sql.NullString
	observedSeen := !in.DesiredSeen
	err = o.QueryRow(decidingCopyFlagsSQL, in.MessageID).Scan(&flags)
	switch {
	case err == nil:
		observedSeen, _ = copyState(flags.String)
	case !errors.Is(err, sql.ErrNoRows):
		return nil, err
	}
	if _, err := o.Exec("UPDATE messages SET is_seen = ? WHERE id = ?", boolInt(observedSeen), in.MessageID); err != nil {
		return nil, err
	}
	if err := projectSearchRefresh(o, in.MessageID); err != nil {
		return nil, err
	}
	o.Changed(ChangeMailbox, in.MessageID)
	result.Value = true
	return result, nil
}

// RemoveLegacyNodeHandleMailboxesOp is removeLegacyNodeHandleMailboxes().
type RemoveLegacyNodeHandleMailboxesOp struct{}

// removeLegacyNodeHandleMailboxes ports removeLegacyNodeHandleMailboxes: removes folder rows an earlier build
// seeded from the Node catalog's mailbox handles, which are opaque and never match a mirrored message's folder.
func removeLegacyNodeHandleMailboxes(o *OpTx, _ RemoveLegacyNodeHandleMailboxesOp) (any, error) {
	removed, err := o.Exec(`
		DELETE FROM mailboxes
		WHERE id LIKE 'mbx\_%\_node\_%' ESCAPE '\'
		  AND account_id IN (SELECT account_id FROM account_mail_sources WHERE kind = 'node_backed')`)
	if err != nil {
		return nil, err
	}
	if n, _ := removed.RowsAffected(); n > 0 {
		o.Changed(ChangeMailbox) // the folder list changed; no message did
	}
	return KindResult{Kind: "RemoveLegacyNodeHandleMailboxesResult"}, nil
}

// RemoveMirroredMessageOp is removeMirroredMessage(nodeMessageID:scope:).
type RemoveMirroredMessageOp struct {
	NodeMessageID string          `json:"nodeMessageID"`
	Scope         NodeMirrorScope `json:"scope"`
}

// removeMirroredMessage ports removeMirroredMessage (a tombstone, or a removal that left the Node message no
// membership in this account): removes its memberships (keeping those other Node messages own) and its link. A
// message left with no membership is marked deleted, not erased. False when unlinked.
func removeMirroredMessage(o *OpTx, in RemoveMirroredMessageOp) (any, error) {
	if err := requireMirrorScope(o, in.Scope); err != nil {
		return nil, err
	}
	messageID, removed, err := removeMirrorLinked(o, in.Scope, in.NodeMessageID, false)
	if err != nil {
		return nil, err
	}
	if removed {
		o.Changed(ChangeMailbox, messageID)
	}
	return BoolResult{Kind: "RemoveMirroredMessageResult", Value: removed}, nil
}

// MirrorHydrationAttachment is Swift's IncomingMessageAttachmentPayload as hydration stores it.
type MirrorHydrationAttachment struct {
	PartPath  string  `json:"partPath"`
	Filename  string  `json:"filename"`
	MIMEType  *string `json:"mimeType,omitempty"`
	ByteCount int     `json:"byteCount"`
	SHA256    string  `json:"sha256"`
	Data      []byte  `json:"data"`
	ContentID *string `json:"contentID,omitempty"`
}

// Swift's IncomingMessageAttachmentPayload limits.
const (
	maximumAttachmentCount           = 256
	maximumDecodedBytesPerAttachment = 50 * 1024 * 1024
	maximumAggregateDecodedBytes     = 100 * 1024 * 1024
)

// CompleteMirrorHydrationOp is completeMirrorHydration(messageID:scope:textBody:htmlBody:attachments:).
type CompleteMirrorHydrationOp struct {
	MessageID   string                      `json:"messageID"`
	Scope       NodeMirrorScope             `json:"scope"`
	TextBody    *string                     `json:"textBody,omitempty"`
	HTMLBody    *string                     `json:"htmlBody,omitempty"`
	Attachments []MirrorHydrationAttachment `json:"attachments"`
}

// CompleteMirrorHydration applies one CompleteMirrorHydration op as ApplyOps does, without encoding it (MR-P2).
// As JSON the attachment bytes were written as base64, parsed and decoded again, each a copy of the payload or
// more: hydrating two 40 MiB attachments allocated 1.39 GiB, on a phone. Here the op's bytes go to SQLite as
// they are.
func (d *DB) CompleteMirrorHydration(ctx context.Context, in CompleteMirrorHydrationOp, now func() time.Time) error {
	if now == nil {
		now = time.Now
	}
	return d.Update(ctx, func(tx *sql.Tx) error {
		o := &OpTx{Ctx: ctx, Tx: tx, Now: now}
		if _, err := completeMirrorHydration(o, in); err != nil {
			return err
		}
		if err := o.flushMirrorThreads(); err != nil {
			return err
		}
		return o.flush()
	})
}

// completeMirrorHydration ports completeMirrorHydration: stores hydrated bodies (nil keeps the stored one; an empty
// HTML body clears it) with the preview every sync path makes, the attachment payloads (at most 256, 50 MiB each
// and 100 MiB together), and marks the message hydrated.
func completeMirrorHydration(o *OpTx, in CompleteMirrorHydrationOp) (any, error) {
	if !validHydrationAttachments(in.Attachments) {
		return nil, Refuse(RefusalInvalidMirrorPayload, "hydration attachments")
	}
	if err := requireMirrorScope(o, in.Scope); err != nil {
		return nil, err
	}
	if err := requireMirrorLinked(o, in.Scope, in.MessageID); err != nil {
		return nil, err
	}
	if in.TextBody != nil {
		// The text alone: the row keeps the HTML it has, and gets none when it is new.
		if _, err := o.Exec(`INSERT INTO message_bodies (message_id, body_text) VALUES (?, ?)
			ON CONFLICT(message_id) DO UPDATE SET body_text = excluded.body_text`, in.MessageID, *in.TextBody); err != nil {
			return nil, err
		}
	}
	if in.HTMLBody != nil {
		var html any
		if *in.HTMLBody != "" {
			html = *in.HTMLBody
		}
		if _, err := o.Exec(`INSERT INTO message_bodies (message_id, body_html) VALUES (?, ?)
			ON CONFLICT(message_id) DO UPDATE SET body_html = excluded.body_html`, in.MessageID, html); err != nil {
			return nil, err
		}
	}
	if in.TextBody != nil || in.HTMLBody != nil {
		// The preview of the bodies the message now has (a nil part kept the stored one): its text's, else its
		// HTML's when it has no text.
		var text string
		var html sql.NullString
		if err := o.QueryRow("SELECT body_text, body_html FROM message_bodies WHERE message_id = ?", in.MessageID).
			Scan(&text, &html); err != nil {
			return nil, err
		}
		if _, err := o.Exec("UPDATE messages SET preview = ? WHERE id = ?",
			bodytext.MessagePreview(text, html.String, bodytext.DefaultPreviewLimit), in.MessageID); err != nil {
			return nil, err
		}
	}
	if _, err := o.Exec("DELETE FROM incoming_message_attachments WHERE message_id = ?", in.MessageID); err != nil {
		return nil, err
	}
	for ordinal, attachment := range in.Attachments {
		data := attachment.Data
		if data == nil {
			data = []byte{} // payload is NOT NULL; Swift binds empty Data as an empty blob
		}
		if _, err := o.Exec(`
			INSERT INTO incoming_message_attachments (
			    message_id, part_path, ordinal, filename, mime_type, byte_count, sha256, payload, content_id
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			in.MessageID, attachment.PartPath, ordinal, attachment.Filename, attachment.MIMEType, attachment.ByteCount,
			attachment.SHA256, data, attachment.ContentID); err != nil {
			return nil, err
		}
	}
	if _, err := o.Exec("UPDATE node_mirror_message_links SET hydration_state = 'complete' WHERE account_id = ? AND message_id = ?",
		in.Scope.AccountID, in.MessageID); err != nil {
		return nil, err
	}
	if err := projectSearchRefresh(o, in.MessageID); err != nil {
		return nil, err
	}
	o.Changed(ChangeMailbox, in.MessageID)
	return KindResult{Kind: "CompleteMirrorHydrationResult"}, nil
}

// FailMirrorHydrationOp is failMirrorHydration(messageID:scope:now:jitter:).
type FailMirrorHydrationOp struct {
	MessageID string          `json:"messageID"`
	Scope     NodeMirrorScope `json:"scope"`
	Now       float64         `json:"now"`
	Jitter    float64         `json:"jitter"`
}

// failMirrorHydration ports failMirrorHydration: a hydration attempt failed, so it is retried after
// 60 s · 2^attempts (capped at one day) times jitter (clamped to 0.5…1), not on every pass.
func failMirrorHydration(o *OpTx, in FailMirrorHydrationOp) (any, error) {
	if err := requireMirrorScope(o, in.Scope); err != nil {
		return nil, err
	}
	if err := requireMirrorLinked(o, in.Scope, in.MessageID); err != nil {
		return nil, err
	}
	var attempts sql.NullInt64
	if err := o.QueryRow("SELECT MAX(hydration_attempts) FROM node_mirror_message_links WHERE account_id = ? AND message_id = ?",
		in.Scope.AccountID, in.MessageID).Scan(&attempts); err != nil {
		return nil, err
	}
	delay := math.Min(60*math.Pow(2, float64(min(attempts.Int64, 20))), 86_400) * math.Min(math.Max(in.Jitter, 0.5), 1)
	if _, err := o.Exec(`
		UPDATE node_mirror_message_links
		SET hydration_state = 'failed', hydration_attempts = hydration_attempts + 1, hydration_next_at = ?
		WHERE account_id = ? AND message_id = ? AND hydration_state != 'complete'`,
		in.Now+delay, in.Scope.AccountID, in.MessageID); err != nil {
		return nil, err
	}
	return KindResult{Kind: "FailMirrorHydrationResult"}, nil
}

// validHydrationAttachments is Swift's validHydrationAttachments.
func validHydrationAttachments(attachments []MirrorHydrationAttachment) bool {
	if len(attachments) > maximumAttachmentCount {
		return false
	}
	paths := map[string]bool{}
	total := 0
	for _, attachment := range attachments {
		if paths[attachment.PartPath] {
			return false
		}
		paths[attachment.PartPath] = true
		for _, segment := range strings.Split(attachment.PartPath, ".") {
			value, err := strconv.Atoi(segment)
			if err != nil || value <= 0 || strconv.Itoa(value) != segment {
				return false
			}
		}
		if attachment.Filename == "" || attachment.ByteCount != len(attachment.Data) ||
			attachment.ByteCount > maximumDecodedBytesPerAttachment {
			return false
		}
		total += attachment.ByteCount
		if total > maximumAggregateDecodedBytes {
			return false
		}
	}
	return true
}

func normalizedMemberships(memberships []MirroredMembership) []MirroredMembership {
	list := make([]MirroredMembership, len(memberships))
	for i, membership := range memberships {
		list[i] = membership.Normalized()
	}
	return list
}

// validateMirroredMemberships is Swift's validateMirroredMemberships: a Node message ID, 1…200 distinct keys of
// the scope's account with a path, a positive UIDVALIDITY and UID.
func validateMirroredMemberships(memberships []MirroredMembership, scope NodeMirrorScope, nodeMessageID string) error {
	if nodeMessageID == "" || len(memberships) == 0 || len(memberships) > maximumMirroredMemberships {
		return Refuse(RefusalInvalidMirrorPayload, "memberships")
	}
	seen := map[StableMessageKey]bool{}
	for _, membership := range memberships {
		key := membership.Key
		if key.AccountID != scope.AccountID || key.MailboxPath == "" || key.UIDValidity <= 0 || key.UID <= 0 || seen[key] {
			return Refuse(RefusalInvalidMirrorPayload, "membership key")
		}
		seen[key] = true
	}
	return nil
}

// requireMirrorOwnedKeys is Swift's requireOwnedKeys: never overwrites; every key must be free or already this
// message's.
func requireMirrorOwnedKeys(o *OpTx, memberships []MirroredMembership, messageID string) error {
	for _, membership := range memberships {
		key := membership.Key
		var owner string
		err := o.QueryRow(`
			SELECT message_id FROM mailbox_messages
			WHERE account_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid = ?`,
			key.AccountID, key.MailboxPath, key.UIDValidity, key.UID).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if owner != messageID {
			return Refuse(RefusalMessageIdentityMismatch, "key held by another message")
		}
	}
	return nil
}

// mirrorLinkedMessageID is Swift's linkedMessageID.
func mirrorLinkedMessageID(o *OpTx, accountID, nodeMessageID string) (*string, error) {
	var messageID string
	err := o.QueryRow("SELECT message_id FROM node_mirror_message_links WHERE account_id = ? AND node_message_id = ?",
		accountID, nodeMessageID).Scan(&messageID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &messageID, nil
}

// requireMirrorLinked is Swift's requireLinked.
func requireMirrorLinked(o *OpTx, scope NodeMirrorScope, messageID string) error {
	var linked bool
	if err := o.QueryRow("SELECT EXISTS(SELECT 1 FROM node_mirror_message_links WHERE account_id = ? AND message_id = ?)",
		scope.AccountID, messageID).Scan(&linked); err != nil {
		return err
	}
	if !linked {
		return Refuse(RefusalMirrorScopeChanged, "message not linked")
	}
	return nil
}

// applyMirrorMemberships is Swift's applyMemberships: sets this Node message's memberships of messageID in the
// account to exactly memberships, records their ownership, and updates flags and the message's seen and deleted
// state (a pending local seen intent wins, as in direct sync).
func applyMirrorMemberships(o *OpTx, scope NodeMirrorScope, nodeMessageID, messageID string, memberships []MirroredMembership, insertMissing bool) error {
	keeping := map[StableMessageKey]bool{}
	for _, membership := range memberships {
		keeping[membership.Key] = true
	}
	leftInbox, err := removeUnownedMirrorMemberships(o, scope, nodeMessageID, messageID, keeping)
	if err != nil {
		return err
	}
	if err := dropEmptyLocalSentMailbox(o, scope.AccountID); err != nil {
		return err
	}
	for _, membership := range memberships {
		key := membership.Key
		if insertMissing {
			if _, err := o.Exec(`
				INSERT OR IGNORE INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id)
				VALUES (?, ?, ?, ?, ?)`, key.AccountID, key.MailboxPath, key.UIDValidity, key.UID, messageID); err != nil {
				return err
			}
		}
		if _, err := o.Exec(`
			UPDATE mailbox_messages SET flags = ?
			WHERE account_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid = ?`,
			membership.StoredFlags(), key.AccountID, key.MailboxPath, key.UIDValidity, key.UID); err != nil {
			return err
		}
		if _, err := o.Exec(`
			INSERT OR REPLACE INTO node_mirror_membership_links (
			    account_id, node_message_id, mailbox_path, uid_validity, uid
			) VALUES (?, ?, ?, ?, ?)`, key.AccountID, nodeMessageID, key.MailboxPath, key.UIDValidity, key.UID); err != nil {
			return err
		}
	}
	if leftInbox {
		// An Inbox copy went: once the new copies are in (an Inbox copy under a new UID, after a UIDVALIDITY reset
		// or a placeholder's replacement, never left), a message with no Inbox copy left this device's Inbox, and
		// Auto Done never takes it again (decision 5's leftInbox).
		if err := noteAutoDoneLeftInbox(o.Ctx, o.Tx, messageID); err != nil {
			return err
		}
	}
	// The state is the message's, decided by one of all its copies (message_copy_state.go), not by the copies of
	// the one Node message being committed: a message linked to several Node messages otherwise took the state of
	// whichever was committed last (MR-3).
	preferred := inboxFirstMemberships(memberships)[0]
	seen, deleted := preferred.IsSeen(), preferred.IsDeleted()
	var flags sql.NullString
	switch err := o.QueryRow(decidingCopyFlagsSQL, messageID).Scan(&flags); {
	case err == nil:
		seen, deleted = copyState(flags.String)
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	if _, err := o.Exec(`
		UPDATE messages SET
		    is_seen = COALESCE((SELECT desired_seen FROM message_seen_intents WHERE message_id = ?), ?),
		    is_deleted = ?
		WHERE id = ?`, messageID, seen, deleted, messageID); err != nil {
		return err
	}
	if _, err := o.Exec("DELETE FROM message_seen_intents WHERE message_id = ? AND desired_seen = ?",
		messageID, seen); err != nil {
		return err
	}
	return projectSearchRefresh(o, messageID)
}

// dropEmptyLocalSentMailbox removes the folder row a local Sent copy made (mbx_<account>_sent, RecordSent) once it
// holds nothing and the mirror shows the account's own Sent folder: the Node's copy replaced the local one, which
// may have been filed under a Sent path the Node doesn't use.
func dropEmptyLocalSentMailbox(o *OpTx, accountID string) error {
	local := "mbx_" + accountID + "_sent"
	_, err := o.Exec(`DELETE FROM mailboxes WHERE id = ?
        AND NOT EXISTS(SELECT 1 FROM mailbox_messages mm WHERE mm.account_id = ? AND mm.mailbox_path = mailboxes.path COLLATE NOCASE)
        AND EXISTS(SELECT 1 FROM mailboxes other WHERE other.account_id = ? AND other.id <> ? AND other.special_use = '\Sent' COLLATE NOCASE)`,
		local, accountID, accountID, local)
	return err
}

// removeUnownedMirrorMemberships is Swift's removeUnownedMemberships: removes the account's memberships of
// messageID that are not in keeping and that no other Node message (linked to this message) owns. It reports whether
// an Inbox copy went (the caller notes leftInbox once its own copies are in).
func removeUnownedMirrorMemberships(o *OpTx, scope NodeMirrorScope, nodeMessageID, messageID string, keeping map[StableMessageKey]bool) (bool, error) {
	type row struct {
		key   StableMessageKey
		owner sql.NullString
	}
	rows, err := o.Query(`
		SELECT mm.mailbox_path, mm.uid_validity, mm.uid, link.node_message_id AS owner
		FROM mailbox_messages mm
		LEFT JOIN node_mirror_membership_links link
		    ON link.account_id = mm.account_id AND link.mailbox_path = mm.mailbox_path
		    AND link.uid_validity = mm.uid_validity AND link.uid = mm.uid
		WHERE mm.account_id = ? AND mm.message_id = ?`, scope.AccountID, messageID)
	if err != nil {
		return false, err
	}
	var list []row
	leftInbox := false
	for rows.Next() {
		r := row{key: StableMessageKey{AccountID: scope.AccountID}}
		if err := rows.Scan(&r.key.MailboxPath, &r.key.UIDValidity, &r.key.UID, &r.owner); err != nil {
			rows.Close()
			return false, err
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, err
	}
	rows.Close()
	for _, r := range list {
		if keeping[r.key] {
			continue
		}
		if r.owner.Valid && r.owner.String != nodeMessageID {
			ownerMessage, err := mirrorLinkedMessageID(o, scope.AccountID, r.owner.String)
			if err != nil {
				return false, err
			}
			if ownerMessage != nil && *ownerMessage == messageID {
				continue
			}
		}
		key := r.key
		if _, err := o.Exec(`
			DELETE FROM mailbox_messages
			WHERE account_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid = ?`,
			key.AccountID, key.MailboxPath, key.UIDValidity, key.UID); err != nil {
			return false, err
		}
		if _, err := o.Exec(`
			DELETE FROM node_mirror_membership_links
			WHERE account_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid = ?`,
			key.AccountID, key.MailboxPath, key.UIDValidity, key.UID); err != nil {
			return false, err
		}
		leftInbox = leftInbox || isInboxPath(key.MailboxPath)
	}
	return leftInbox, nil
}

// removeMirrorLinked is Swift's removeLinked; it also returns the local message ID. ownedOnly (the sweep) removes
// the memberships this link owns and, while another link to the message remains, leaves unowned ones (for example
// added by direct sync during fallback) alone; with no link left it removes them too. A tombstone removes every
// membership no other link owns. False when the Node message is not linked.
func removeMirrorLinked(o *OpTx, scope NodeMirrorScope, nodeMessageID string, ownedOnly bool) (string, bool, error) {
	linked, err := mirrorLinkedMessageID(o, scope.AccountID, nodeMessageID)
	if err != nil || linked == nil {
		return "", false, err
	}
	messageID := *linked
	removeUnowned := true
	if ownedOnly {
		if _, err := o.Exec(`
			DELETE FROM mailbox_messages
			WHERE message_id = ? AND EXISTS (
			    SELECT 1 FROM node_mirror_membership_links link
			    WHERE link.account_id = mailbox_messages.account_id AND link.node_message_id = ?
			      AND link.mailbox_path = mailbox_messages.mailbox_path
			      AND link.uid_validity = mailbox_messages.uid_validity AND link.uid = mailbox_messages.uid
			      AND link.account_id = ?)`, messageID, nodeMessageID, scope.AccountID); err != nil {
			return "", false, err
		}
		// With no other Node message left for this local message, nothing on the Node vouches for its unowned
		// memberships either: remove them all, as a tombstone would.
		var successorLinked bool
		if err := o.QueryRow(`
			SELECT EXISTS(SELECT 1 FROM node_mirror_message_links
			WHERE account_id = ? AND message_id = ? AND node_message_id != ?)`,
			scope.AccountID, messageID, nodeMessageID).Scan(&successorLinked); err != nil {
			return "", false, err
		}
		removeUnowned = !successorLinked
	}
	if removeUnowned {
		leftInbox, err := removeUnownedMirrorMemberships(o, scope, nodeMessageID, messageID, nil)
		if err != nil {
			return "", false, err
		}
		if leftInbox {
			// Its Inbox copy went with its Node message: Auto Done never takes it again (decision 5's leftInbox).
			if err := noteAutoDoneLeftInbox(o.Ctx, o.Tx, messageID); err != nil {
				return "", false, err
			}
		}
	}
	if _, err := o.Exec("DELETE FROM node_mirror_message_links WHERE account_id = ? AND node_message_id = ?",
		scope.AccountID, nodeMessageID); err != nil {
		return "", false, err
	}
	if _, err := o.Exec(`
		UPDATE messages SET is_deleted = 1 WHERE id = ?
		AND NOT EXISTS (SELECT 1 FROM mailbox_messages WHERE message_id = ?)`, messageID, messageID); err != nil {
		return "", false, err
	}
	if err := forgetConfirmedChange(o, messageID); err != nil {
		return "", false, err
	}
	if err := projectSearchRefresh(o, messageID); err != nil {
		return "", false, err
	}
	return messageID, true, nil
}

// ensureMirroredMailboxes is Swift's ensureMirroredMailboxes: each provider folder a mirrored message is in
// becomes one of the account's folders, as Direct sync lists them. A folder the account already has stays.
func ensureMirroredMailboxes(o *OpTx, accountID string, paths []string) error {
	done := map[string]bool{}
	for _, path := range paths {
		if done[path] {
			continue
		}
		done[path] = true
		var exists bool
		if err := o.QueryRow("SELECT EXISTS(SELECT 1 FROM mailboxes WHERE account_id = ? AND path = ?)", accountID, path).Scan(&exists); err != nil {
			return err
		}
		if exists {
			continue
		}
		digest := sha256.Sum256([]byte(path))
		name := path
		for _, part := range strings.Split(path, "/") {
			if part != "" {
				name = part // Swift's split(separator:) omits empty pieces; the last one names the folder
			}
		}
		if _, err := o.Exec("INSERT INTO mailboxes (id, account_id, name, path, special_use) VALUES (?, ?, ?, ?, ?)",
			"mbx_"+accountID+"_mirror_"+hex.EncodeToString(digest[:12]), accountID, name, path, mirroredSpecialUse(path)); err != nil {
			return err
		}
	}
	return nil
}

// mirroredSpecialUse is Swift's mirroredSpecialUse: the special use of a provider folder known by its name
// alone (Gmail's system folders and the generic names the Node recognizes); nil otherwise.
func mirroredSpecialUse(path string) *string {
	var use string
	switch swiftLowercased(path) {
	case "inbox":
		use = `\Inbox`
	case "[gmail]/sent mail", "[google mail]/sent mail", "sent", "sent messages", "sent items":
		use = `\Sent`
	case "[gmail]/drafts", "[google mail]/drafts", "drafts":
		use = `\Drafts`
	case "[gmail]/trash", "[google mail]/trash", "[gmail]/bin", "trash", "deleted", "deleted messages", "deleted items":
		use = `\Trash`
	case "[gmail]/spam", "[google mail]/spam", "junk", "spam":
		use = `\Junk`
	case "[gmail]/all mail", "[google mail]/all mail", "all":
		use = `\All`
	case "archive":
		use = `\Archive`
	default:
		return nil
	}
	return &use
}

// desiredSeenState is Swift's desiredSeenState(messageID:database:).
func desiredSeenState(o *OpTx, messageID string) (*bool, error) {
	var desired bool
	err := o.QueryRow("SELECT desired_seen FROM message_seen_intents WHERE message_id = ?", messageID).Scan(&desired)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &desired, nil
}
