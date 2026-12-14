package sqlite

import (
	"database/sql"
	"fmt"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/policy/notifyfilter"
	"github.com/allhappy-labs/plainpost/services/core/policy/threading"
)

// The direct-sync commit of one membership, as the Node mirror runs it: a port of SQLiteMailStore's
// writeIncomingMessage (SQLiteMailStore.swift) with its helpers recordBcc, recordListUnsubscribe,
// acknowledgeDesiredSeenIfObserved and releaseCompletedRuleHolds. The mirror passes no persisted attachments, so
// that branch isn't here. Not here either (app DB): importUserVisibleLabels (the mirror commits labels: [];
// commitMirroredMessage refuses others) and applyLocalNotificationState (mac_new_mail_events), whose guard
// becomes the returned newMailCandidate.

// MirroredMessage is the part of Swift's MessageSummary writeIncomingMessage reads, as the Swift wrapper encodes
// it after MessageSummary's init normalised it, without the thread and category the core computes (mirrorThread).
// labels must be empty (labels_json is then "[]");
// listUnsubscribeJSON is the message's ListUnsubscribe as Swift's JSONEncoder wrote it (stored as is), nil when
// the message carries none.
type MirroredMessage struct {
	ID                  string   `json:"id"`
	From                string   `json:"from"`
	FromDisplayName     *string  `json:"fromDisplayName,omitempty"`
	Subject             string   `json:"subject"`
	Preview             string   `json:"preview"`
	Body                string   `json:"body"`
	BodyHTML            *string  `json:"bodyHTML,omitempty"`
	Labels              []string `json:"labels,omitempty"`
	IsSeen              bool     `json:"isSeen"`
	MailboxPath         string   `json:"mailboxPath"`
	IsDeleted           bool     `json:"isDeleted"`
	SentAt              *float64 `json:"sentAt,omitempty"`
	RFCMessageID        *string  `json:"rfcMessageID,omitempty"`
	InReplyTo           *string  `json:"inReplyTo,omitempty"`
	References          []string `json:"references"`
	ReplyTo             *string  `json:"replyTo,omitempty"`
	To                  []string `json:"to"`
	Cc                  []string `json:"cc"`
	ListUnsubscribeJSON *string  `json:"listUnsubscribeJSON,omitempty"`
	// ConversationKey is the message's conversation key (conversation-key-v1) as the Node sent it (node-sync-v1's
	// message.conversationKey, computed at ingest from every header the Node stored); "" leaves it to the store,
	// which keys the mirrored headers.
	ConversationKey string `json:"conversationKey,omitempty"`
}

// normalized applies the parts of MessageSummary's memberwise init that withMailboxPath and replacingBodies run
// again: an empty body is the preview when there is no HTML body, an empty HTML body is none. (Trimming of the optional strings is left to
// the Swift side, which built the summary with the same init.)
func (m MirroredMessage) normalized() MirroredMessage {
	if m.BodyHTML != nil && *m.BodyHTML == "" {
		m.BodyHTML = nil
	}
	if m.Body == "" && m.BodyHTML == nil {
		m.Body = m.Preview
	}
	return m
}

// withMailboxPath is MessageSummary.withMailboxPath (it keeps listUnsubscribe).
func (m MirroredMessage) withMailboxPath(path string) MirroredMessage {
	m.MailboxPath = path
	return m.normalized()
}

// replacingBodies is Swift's replacingBodies(of:preview:body:bodyHTML:). Like Swift, which rebuilds the summary
// with the memberwise init, it drops listUnsubscribe (the stored value then stays as it is).
func (m MirroredMessage) replacingBodies(preview, body string, bodyHTML *string) MirroredMessage {
	m.Preview = preview
	m.Body = body
	m.BodyHTML = bodyHTML
	m.ListUnsubscribeJSON = nil
	return m.normalized()
}

// Swift's IncomingNotificationDisposition cases.
const (
	dispositionIneligible         = "ineligible"
	dispositionEstablishWatermark = "establishWatermark"
	dispositionCandidate          = "candidate"
)

// IncomingNotificationDisposition is Swift's IncomingNotificationDisposition: kind "ineligible",
// "establishWatermark" or "candidate" with an optional providerArrivalAt (a candidate without one never alerts).
type IncomingNotificationDisposition struct {
	Kind              string   `json:"kind"`
	ProviderArrivalAt *float64 `json:"providerArrivalAt,omitempty"`
}

func (d IncomingNotificationDisposition) validate() error {
	switch d.Kind {
	case dispositionIneligible, dispositionEstablishWatermark:
		if d.ProviderArrivalAt != nil {
			return &InvalidOpError{Message: "notification: providerArrivalAt on " + d.Kind}
		}
	case dispositionCandidate:
	default:
		return &InvalidOpError{Message: "notification kind " + d.Kind}
	}
	return nil
}

// arrival is Swift's providerArrivalAt: a candidate's arrival date, else nil.
func (d IncomingNotificationDisposition) arrival() *float64 {
	if d.Kind != dispositionCandidate {
		return nil
	}
	return d.ProviderArrivalAt
}

// NewMailCandidate is a fresh Inbox arrival that may raise the Mac's local new-mail alert: Swift's
// applyLocalNotificationState guard before its alert-window check held (an INBOX membership, the canonical message
// and the membership both inserted, a candidate disposition with an arrival date). The Swift wrapper applies the
// window, inserts mac_new_mail_events and posts .operations.
type NewMailCandidate struct {
	AccountID         string  `json:"accountID"`
	MessageID         string  `json:"messageID"`
	ProviderArrivalAt float64 `json:"providerArrivalAt"`
}

type incomingWrite struct {
	insertedMembership       bool
	insertedCanonicalMessage bool
	newMailCandidate         *NewMailCandidate
}

// writeIncomingMessage is Swift's writeIncomingMessage(persistedAttachments: nil) inside the op's transaction:
// the canonical message upsert (with threads' committed thread, header ID and provider thread, and the category a
// new row gets), Bcc and List-Unsubscribe, the seen-intent acknowledgement, the membership, the rule-hold release,
// the provisional key's removal, the arrival date, and the search projection.
func writeIncomingMessage(
	o *OpTx, message MirroredMessage, metadata SearchMetadata, accountID, mailboxPath string,
	uidValidity, uid int64, disposition IncomingNotificationDisposition, threads *mirrorThread,
) (incomingWrite, error) {
	var w incomingWrite
	var exists bool
	if err := o.QueryRow("SELECT EXISTS(SELECT 1 FROM messages WHERE id = ?)", message.ID).Scan(&exists); err != nil {
		return w, err
	}
	w.insertedCanonicalMessage = !exists
	// Swift binds every value as text; the columns' affinities store is_seen/is_deleted as integers and sent_at
	// as a real, as Go's typed values do here.
	var sentAt any
	if message.SentAt != nil {
		sentAt = *message.SentAt
	}
	if _, err := o.Exec(`
		INSERT INTO messages (id, account_id, thread_id, from_email, from_display_name, subject, preview, smart_category, labels_json, is_seen, mailbox_path, is_deleted, sent_at, rfc_message_id, in_reply_to, references_json, reply_to_email, to_emails, cc_emails, provider_thread_id, header_thread_id, conversation_key)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
		    provider_thread_id = COALESCE(excluded.provider_thread_id, messages.provider_thread_id),
		    header_thread_id = CASE WHEN messages.account_id IS excluded.account_id THEN messages.header_thread_id
		        ELSE excluded.header_thread_id END,
		    account_id = excluded.account_id, thread_id = excluded.thread_id, from_email = excluded.from_email,
		    from_display_name = excluded.from_display_name, subject = excluded.subject,
		    preview = excluded.preview,
		    labels_json = messages.labels_json,
		    is_seen = COALESCE(
		        (SELECT desired_seen FROM message_seen_intents WHERE message_id = excluded.id),
		        excluded.is_seen
		    ), mailbox_path = excluded.mailbox_path,
		    is_deleted = excluded.is_deleted, sent_at = excluded.sent_at,
		    rfc_message_id = excluded.rfc_message_id, in_reply_to = excluded.in_reply_to,
		    references_json = excluded.references_json, reply_to_email = excluded.reply_to_email,
		    to_emails = excluded.to_emails, cc_emails = excluded.cc_emails, conversation_key = excluded.conversation_key`,
		message.ID, accountID, threads.committed, message.From, message.FromDisplayName, message.Subject,
		message.Preview, threads.category, foundationJSONArray(message.Labels),
		boolInt(message.IsSeen), message.MailboxPath, boolInt(message.IsDeleted), sentAt, message.RFCMessageID,
		message.InReplyTo, foundationJSONArray(message.References), message.ReplyTo,
		strings.Join(message.To, "\n"), strings.Join(message.Cc, "\n"), threads.providerColumn(), threads.row.header,
		conversationKeyColumn(message.ConversationKey, func() any {
			return storedConversationKey(accountID, message.ID, message.RFCMessageID, message.InReplyTo, message.References,
				message.SentAt, message.From, message.Subject)
		}),
	); err != nil {
		return w, err
	}
	if _, err := o.Exec(messageBodyUpsertSQL, message.ID, message.Body, message.BodyHTML); err != nil {
		return w, err
	}
	// recordBcc: a copy that doesn't name a Bcc never erases what another copy recorded.
	if len(metadata.Bcc) > 0 {
		if _, err := o.Exec("UPDATE messages SET bcc_emails = ? WHERE id = ?", strings.Join(metadata.Bcc, "\n"), message.ID); err != nil {
			return w, err
		}
	}
	// recordListUnsubscribe: likewise for List-Unsubscribe.
	if message.ListUnsubscribeJSON != nil {
		if _, err := o.Exec("UPDATE messages SET list_unsubscribe_json = ? WHERE id = ?", *message.ListUnsubscribeJSON, message.ID); err != nil {
			return w, err
		}
	}
	// acknowledgeDesiredSeenIfObserved: the server now shows what the device wanted.
	desired, err := desiredSeenState(o, message.ID)
	if err != nil {
		return w, err
	}
	if desired != nil && *desired == message.IsSeen {
		if _, err := o.Exec("DELETE FROM message_seen_intents WHERE message_id = ?", message.ID); err != nil {
			return w, err
		}
	}
	inserted, err := o.Exec(`
		INSERT OR IGNORE INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id)
		VALUES (?, ?, ?, ?, ?)`, accountID, mailboxPath, uidValidity, uid, message.ID)
	if err != nil {
		return w, err
	}
	changes, err := inserted.RowsAffected()
	if err != nil {
		return w, err
	}
	w.insertedMembership = changes > 0
	if w.insertedMembership {
		if err := releaseCompletedRuleHolds(o, message.ID, accountID, mailboxPath, uidValidity, uid); err != nil {
			return w, err
		}
	}
	if uidValidity > 0 {
		// The server's copy has arrived: it replaces the local key a move without COPYUID left in this mailbox
		// (UIDVALIDITY 0, negative UID), so actions on the message can reach the server again.
		if _, err := o.Exec(`
			DELETE FROM mailbox_messages
			WHERE account_id = ? AND mailbox_path = ? AND message_id = ?
			  AND uid_validity = 0 AND uid < 0
			  AND EXISTS(
			      SELECT 1 FROM mailbox_messages
			      WHERE account_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid = ? AND message_id = ?
			  )`, accountID, mailboxPath, message.ID, accountID, mailboxPath, uidValidity, uid, message.ID); err != nil {
			return w, err
		}
	}
	if _, err := o.Exec(`
		UPDATE mailbox_messages SET internal_date = COALESCE(?, internal_date)
		WHERE account_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid = ?`,
		nullableFloat(disposition.arrival()), accountID, mailboxPath, uidValidity, uid); err != nil {
		return w, err
	}
	if err := projectSearchUpsert(o, message.ID, metadata); err != nil {
		return w, err
	}
	if arrival := disposition.arrival(); arrival != nil && strings.EqualFold(mailboxPath, "INBOX") &&
		w.insertedCanonicalMessage && w.insertedMembership {
		w.newMailCandidate = &NewMailCandidate{AccountID: accountID, MessageID: message.ID, ProviderArrivalAt: *arrival}
	}
	return w, nil
}

// releaseCompletedRuleHolds is Swift's releaseCompletedRuleHolds: a sync that stores a message in the Inbox
// (INBOX, or a folder flagged \Inbox) releases a rule's hold on it once the rule's move has completed and the copy
// is not the one that was moved. A move still queued keeps its hold.
func releaseCompletedRuleHolds(o *OpTx, messageID, accountID, mailboxPath string, uidValidity, uid int64) error {
	var inbox sql.NullBool
	if err := o.QueryRow(`
		SELECT ? = 'INBOX' COLLATE NOCASE OR EXISTS(
		    SELECT 1 FROM mailboxes
		    WHERE account_id = ? AND path = ? COLLATE NOCASE AND special_use = '\Inbox' COLLATE NOCASE
		)`, mailboxPath, accountID, mailboxPath).Scan(&inbox); err != nil {
		return err
	}
	if !inbox.Bool {
		return nil
	}
	_, err := o.Exec(`
		UPDATE mail_rule_message_actions SET released_at = ?
		WHERE message_id = ? AND action IN ('skipInbox', 'moveToJunk') AND released_at IS NULL
		  AND moved_uid IS NOT NULL
		  AND NOT (moved_uid_validity = ? AND moved_uid = ?)`, o.Seconds(), messageID, uidValidity, uid)
	return err
}

// foundationJSONArray is Swift's labelsJSON: a string array as JSONSerialization writes it ("[]" for none).
func foundationJSONArray(values []string) string {
	var out strings.Builder
	out.WriteByte('[')
	for i, value := range values {
		if i > 0 {
			out.WriteByte(',')
		}
		out.WriteString(foundationJSONString(value))
	}
	out.WriteByte(']')
	return out.String()
}

func nullableFloat(value *float64) any {
	if value == nil {
		return nil
	}
	return *value
}

// mirrorThread is one mirrored message's thread and category (decision 11, P5-h2), worked out before its rows are
// written (prepareMirrorThread) and settled after (thread).
type mirrorThread struct {
	t *threader
	// before is the stored row (nil for a new message); row the message as the rule reads it, with its committed
	// thread and header ID.
	before, row *threadRow
	// committed is the thread the message is written with: its stored one, else the header formula's.
	committed string
	// provider is the Node's Gmail thread ID ("" for none: the stored one stays).
	provider string
	// category is a new row's (an existing row keeps its own, as writeIncomingMessage's upsert does).
	category string
	subject  string
}

// prepareMirrorThread reads what the commit's thread work needs: the stored row, the committed thread and header
// ID (a new message gets the formula's, which the rule keeps for every well-formed thread), the provider thread to
// store, and the category.
func prepareMirrorThread(o *OpTx, accountID string, message MirroredMessage, providerThreadID, listUnsubscribe *string) (*mirrorThread, error) {
	if err := o.ensureThreadPass(accountID); err != nil {
		return nil, err
	}
	t := o.mirrorThreader(accountID)
	before, err := t.storedRow(message.ID)
	if err != nil {
		return nil, err
	}
	row := &threadRow{id: message.ID, account: accountID, references: message.References, subject: message.Subject,
		sender: message.From, provider: mirrorProviderThreadID(providerThreadID), participants: mirrorParticipants(message)}
	if message.RFCMessageID != nil {
		row.rfc = *message.RFCMessageID
	}
	if message.InReplyTo != nil {
		row.inReplyTo = *message.InReplyTo
	}
	if message.SentAt != nil {
		row.sent = *message.SentAt
	}
	m := &mirrorThread{t: t, before: before, row: row, provider: row.provider, subject: message.Subject}
	row.provider = threadingProviderID(row.provider)
	m.committed = row.formula(accountID)
	header := validString(m.committed)
	if before != nil {
		if before.thread.Valid {
			m.committed = before.thread.String
		}
		if row.provider == "" {
			row.provider = before.provider
		}
		if before.account == accountID {
			header = before.header
		}
	}
	row.thread, row.header = validString(m.committed), header
	headers := map[string]string{}
	if listUnsubscribe != nil {
		headers["List-Unsubscribe"] = *listUnsubscribe
	}
	m.category = string(notifyfilter.Classify(message.From, message.Subject, headers, message.Preview))
	return m, nil
}

// providerColumn is the provider_thread_id the upsert writes (NULL keeps the stored one).
func (m *mirrorThread) providerColumn() any {
	if m.provider == "" {
		return nil
	}
	return m.provider
}

// thread records the written message for its op list's rethread step (flushMirrorThreads), which gives it the
// account's rule over the stored set it joined. With deferMirrorThreads off (a test comparing), the step runs here,
// one per commit.
func (m *mirrorThread) thread(o *OpTx, message MirroredMessage) error {
	m.subject = message.Subject
	m.t.written(m.row.id, m.row.rfc, m.before == nil)
	threads := o.threads.account(m.row.account)
	if index, ok := threads.index[m.row.id]; ok {
		// Written again in the list: its first before stays (its move is from its thread before the list).
		first := threads.pending[index]
		m.before = first.before
		threads.pending[index] = m
	} else {
		threads.index[m.row.id] = len(threads.pending)
		threads.pending = append(threads.pending, m)
	}
	if !deferMirrorThreads {
		return o.flushMirrorThreads()
	}
	return nil
}

// deferMirrorThreads is whether a run of mirror commits shares one rethread step (a test turns it off to compare).
var deferMirrorThreads = true

// defersMirrorThreads reports whether an op of kind runs while the list's mirror commits wait for their rethread
// step: only another commit, which writes its message with its committed thread and records it for the same step
// (the step is a pure function of the stored set, so the order of the writes before it doesn't change the IDs).
// Every other op runs after the step: the membership, removal, hydration, bulk-hiding, read-state and cursor ops
// read or write messages' rows and thread rows, and the step must have given them the IDs they had before.
func defersMirrorThreads(kind string) bool { return kind == "CommitMirroredMessage" }

// ensureThreadPass runs a Node-backed account's existing-rows thread pass (threadNodeStoredMailInTx) once per op
// list, before the list's first commit for it: an account that stays in Node mode never runs the device's sync
// engine, so the mirror regroups its legacy header-rule rows under Gmail's threads (phase 6, decision 12). The
// first commit for an account has no waiting rethread step of its own, so the pass reads the stored set as is.
func (o *OpTx) ensureThreadPass(accountID string) error {
	if o.passed[accountID] {
		return nil
	}
	if o.passed == nil {
		o.passed = map[string]bool{}
	}
	o.passed[accountID] = true
	moved, err := threadNodeStoredMailInTx(o.Ctx, o.Tx, accountID)
	if err != nil {
		// Name the account and the pass: a failure here fails the whole op list (a mirror commit, or
		// RecordNodeMirrorPassSucceeded for every account of the Node) until it's fixed.
		return fmt.Errorf("core store: Node mirror thread pass (%s regroup) for account %s: %w", threadPassRule, accountID, err)
	}
	if len(moved) > 0 {
		o.Changed(ChangeMailbox, moved...)
	}
	return nil
}

// mirrorThreads are an op list's mirror commits waiting for their rethread step, per account in the order the
// list first wrote to each.
type mirrorThreads struct {
	o        *OpTx
	accounts []string
	byID     map[string]*mirrorAccountThreads
}

type mirrorAccountThreads struct {
	t       *threader
	pending []*mirrorThread
	index   map[string]int
}

// mirrorThreader is the list's threader for accountID: one per account until the next step, so the commits share its
// caches and its record of the messages the list inserted.
func (o *OpTx) mirrorThreader(accountID string) *threader {
	if o.threads == nil {
		o.threads = &mirrorThreads{o: o, byID: map[string]*mirrorAccountThreads{}}
	}
	return o.threads.account(accountID).t
}

func (m *mirrorThreads) account(accountID string) *mirrorAccountThreads {
	threads, ok := m.byID[accountID]
	if !ok {
		threads = &mirrorAccountThreads{t: newThreader(m.o.Ctx, m.o.Tx, accountID), index: map[string]int{}}
		m.byID[accountID] = threads
		m.accounts = append(m.accounts, accountID)
	}
	return threads
}

// flushMirrorThreads runs the waiting commits' rethread step, one per account (threading.go: it also moves every
// other message whose ID that changes, each at most once), then, in list order, writes each message's thread where
// it differs from its committed one (with its search document), caches its thread row (cacheThread: the
// participants united with the stored ones, this message's subject), and notes a move of a stored message; then
// settles the moves (vacated thread rows, reply drafts) and logs them (rethreaded with {message, from, to}, from its
// thread before the list; the moved messages under mailbox).
func (o *OpTx) flushMirrorThreads() error {
	m := o.threads
	if m == nil {
		return nil
	}
	o.threads = nil
	for _, accountID := range m.accounts {
		threads := m.byID[accountID]
		if len(threads.pending) == 0 {
			continue
		}
		t := threads.t
		written := make([]writtenRow, len(threads.pending))
		for i, p := range threads.pending {
			written[i] = writtenRow{now: p.row, before: p.before, self: true}
		}
		results, err := t.rethread(written)
		if err != nil {
			return err
		}
		for _, p := range threads.pending {
			row := p.row
			final, ok := results[row.id]
			if !ok {
				return fmt.Errorf("core store: mirrored message %s has no thread", row.id)
			}
			if final != p.committed {
				if _, err := o.Exec(`UPDATE messages SET thread_id = ? WHERE id = ?`, final, row.id); err != nil {
					return err
				}
				// The projection written with the message named its committed thread.
				if err := projectSearchRefresh(o, row.id); err != nil {
					return err
				}
			}
			if err := mergeThreadRow(o.Ctx, o.Tx, final, row.account, threading.NormalizedSubject(p.subject),
				row.participants, true); err != nil {
				return err
			}
			if p.before != nil && (!p.before.thread.Valid || p.before.thread.String != final) {
				t.moved(row.id, row.rfc, p.before.thread, final)
			}
		}
		if err := t.settle(); err != nil {
			return err
		}
		if err := t.log(nil); err != nil {
			return err
		}
		o.Changed(ChangeMailbox, t.order...)
	}
	return nil
}

// mirrorParticipants are the message's From, Reply-To, To and Cc (Swift's MailThread participants).
func mirrorParticipants(message MirroredMessage) []string {
	participants := []string{message.From}
	if message.ReplyTo != nil {
		participants = append(participants, *message.ReplyTo)
	}
	return append(append(participants, message.To...), message.Cc...)
}

// mirrorProviderThreadID is the Node's thread ID when it names a Gmail thread: the raw X-GM-THRID (decimal digits)
// of a primary logical mailbox, or its namespaced form ("gm2." + 40 lowercase hex, core/mail.ScopedProviderIdentity)
// of any other. The Node gives a generic IMAP message its own identity as its thread, which groups nothing, so it
// isn't stored. Raw IDs group mail as in Direct Gmail; namespaced IDs keep the header rule (phase 6, decision 12).
func mirrorProviderThreadID(id *string) string {
	if id == nil || *id == "" {
		return ""
	}
	value := *id
	if hex, ok := strings.CutPrefix(value, nodeGmailThreadPrefix); ok {
		if len(hex) != 40 {
			return ""
		}
		for _, r := range hex {
			if !('0' <= r && r <= '9' || 'a' <= r && r <= 'f') {
				return ""
			}
		}
		return value
	}
	if len(value) > 20 {
		return "" // X-GM-THRID is a 64-bit unsigned number
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return value
}

// threadingProviderID is the usable part of a stored provider_thread_id. A secondary logical
// mailbox's gm2. identity is kept for mirror bookkeeping, but does not override header threading.
func threadingProviderID(id string) string {
	if strings.HasPrefix(id, nodeGmailThreadPrefix) {
		return ""
	}
	return id
}

// nodeGmailThreadPrefix marks a namespaced Gmail identifier (core/mail.ScopedProviderIdentity).
const nodeGmailThreadPrefix = "gm2."

// dropNodeProviderThreads clears the namespaced Gmail thread IDs the Node mirror stored in accountID's messages when
// the account leaves its Node for Direct sync: Direct sync reads Gmail's raw X-GM-THRID, so those rows take theirs
// from the X-GM-THRID backfill, which reads only rows without one, instead of keeping an ID Direct mail never
// shares. The raw IDs of a primary logical mailbox are Gmail's own and stay.
func dropNodeProviderThreads(o *OpTx, accountID string) error {
	_, err := o.Exec(`UPDATE messages SET provider_thread_id = NULL
        WHERE account_id = ? AND provider_thread_id IS NOT NULL AND substr(provider_thread_id, 1, 4) = ?`,
		accountID, nodeGmailThreadPrefix)
	return err
}
