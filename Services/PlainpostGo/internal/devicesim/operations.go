package devicesim

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// pollInterval is how often a waiting step asks again.
const pollInterval = 250 * time.Millisecond

// unavailableLimit is how long a step keeps asking a Node that answers 503.
// Past it the step returns the Node's problem: a Node stuck unavailable is a
// failure to report, not something to wait out until ctx ends.
var unavailableLimit = 60 * time.Second

// unavailableWait tracks one step's run of 503 answers.
type unavailableWait struct{ since time.Time }

// again reports whether err is a 503 worth asking again: the Node has been
// answering 503 for less than unavailableLimit. Any other answer ends the
// run, so a later 503 starts a new one.
func (w *unavailableWait) again(err error) bool {
	if !retryable(err) {
		w.since = time.Time{}
		return false
	}
	if w.since.IsZero() {
		w.since = time.Now()
	}
	return time.Since(w.since) < unavailableLimit
}

// Endpoint is one provider server.
type Endpoint struct {
	Host     string
	Port     uint16
	Security string // "implicit_tls" | "starttls"
}

// MailboxRoles are the provider's mailbox paths per role; Archive is
// optional ("" omits it).
type MailboxRoles struct {
	Inbox, Sent, Drafts, Trash, Archive string
}

// defaultRoles are the generic roles when none are given.
var defaultRoles = MailboxRoles{Inbox: "INBOX", Sent: "Sent", Drafts: "Drafts", Trash: "Trash"}

// gmailRoles are Gmail's folders.
var gmailRoles = MailboxRoles{Inbox: "INBOX", Sent: "[Gmail]/Sent Mail", Drafts: "[Gmail]/Drafts", Trash: "[Gmail]/Trash"}

func (r MailboxRoles) wire() clientapi.MailboxRolePaths {
	if r == (MailboxRoles{}) {
		r = defaultRoles
	}
	paths := clientapi.MailboxRolePaths{Inbox: r.Inbox, Sent: r.Sent, Drafts: r.Drafts, Trash: r.Trash}
	if r.Archive != "" {
		archive := r.Archive
		paths.Archive = &archive
	}
	return paths
}

// IMAPAccount is a generic IMAP/SMTP password account. The Node needs both
// endpoints; Roles defaults to INBOX/Sent/Drafts/Trash.
type IMAPAccount struct {
	IMAP, SMTP              Endpoint
	User, Password, Address string
	Roles                   MailboxRoles
}

// newLogical mints a logical mailbox ID, as the apps do.
func newLogical() (identity.LogicalMailboxID, error) {
	raw := make([]byte, 32)
	for {
		if _, err := rand.Read(raw); err != nil {
			return identity.LogicalMailboxID{}, err
		}
		if id, err := identity.NewLogicalMailboxID(raw); err == nil {
			return id, nil
		}
	}
}

// ImportIMAP imports a generic account under a new logical mailbox ID and
// waits until the account is ready.
func (d *Device) ImportIMAP(ctx context.Context, a IMAPAccount) (identity.LogicalMailboxID, error) {
	logical, err := newLogical()
	if err != nil {
		return identity.LogicalMailboxID{}, err
	}
	body, err := clientapi.EncodeIMAPProviderImportRequestV1(clientapi.IMAPProviderImportRequest{
		ExpectedProviderIdentity: a.Address, LogicalMailboxID: logical, Username: a.User, Password: a.Password,
		IMAP:  clientapi.MailEndpoint{Host: a.IMAP.Host, Port: a.IMAP.Port, Security: a.IMAP.Security},
		SMTP:  clientapi.MailEndpoint{Host: a.SMTP.Host, Port: a.SMTP.Port, Security: a.SMTP.Security},
		Roles: a.Roles.wire(),
	})
	if err != nil {
		return identity.LogicalMailboxID{}, fmt.Errorf("devicesim: import request: %w", err)
	}
	return logical, d.importAndWait(ctx, "/v1/mail/providers/imap/import", body, logical)
}

// ImportGmailAppPassword moves a Gmail account to the Node with an app
// password and waits until it is ready.
func (d *Device) ImportGmailAppPassword(ctx context.Context, address, password string) (identity.LogicalMailboxID, error) {
	logical, err := newLogical()
	if err != nil {
		return identity.LogicalMailboxID{}, err
	}
	body, err := clientapi.EncodeGmailPasswordImportRequestV1(clientapi.GmailPasswordImportRequest{ExpectedProviderIdentity: address, LogicalMailboxID: logical, Password: password, Roles: gmailRoles.wire()})
	if err != nil {
		return identity.LogicalMailboxID{}, fmt.Errorf("devicesim: import request: %w", err)
	}
	return logical, d.importAndWait(ctx, "/v1/mail/providers/gmail/password-import", body, logical)
}

func (d *Device) importAndWait(ctx context.Context, path string, body []byte, logical identity.LogicalMailboxID) error {
	response, err := d.expect(ctx, http.StatusOK, http.MethodPost, path, body)
	if err != nil {
		return err
	}
	result, err := clientapi.DecodeProviderImportResultV1(response.Body)
	if err != nil || result.LogicalMailboxID != logical {
		return fmt.Errorf("devicesim: import answer: %s", response.Body)
	}
	// authentication_required is terminal: the Node waits for new
	// credentials. degraded may recover, so it is waited out (and named if
	// ctx ends first).
	last := "not listed"
	var unavailable unavailableWait
	err = poll(ctx, func() (bool, error) {
		account, found, err := d.mailAccount(ctx, logical)
		if unavailable.again(err) {
			return false, nil
		}
		if err != nil || !found {
			return false, err
		}
		last = string(account.State)
		if account.Reason != "" {
			last += " (" + string(account.Reason) + ")"
		}
		switch account.State {
		case clientapi.MailAccountReady:
			return true, nil
		case clientapi.MailAccountAuthenticationRequired:
			return false, fmt.Errorf("devicesim: the imported account is %s", last)
		default:
			return false, nil
		}
	})
	if err != nil && ctx.Err() != nil {
		return fmt.Errorf("devicesim: the imported account is still %s: %w", last, err)
	}
	return err
}

// retryable is an answer worth asking again: the Node is briefly
// unavailable (503).
func retryable(err error) bool {
	var answer *ProblemError
	return errors.As(err, &answer) && answer.Response.Status == http.StatusServiceUnavailable
}

// poll calls check every pollInterval until it is done, fails, or ctx ends.
func poll(ctx context.Context, check func() (bool, error)) error {
	for {
		done, err := check()
		if err != nil || done {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("devicesim: %w", ctx.Err())
		case <-time.After(pollInterval):
		}
	}
}

func (d *Device) mailAccount(ctx context.Context, logical identity.LogicalMailboxID) (clientapi.MailAccount, bool, error) {
	response, err := d.expect(ctx, http.StatusOK, http.MethodGet, "/v1/mail/accounts", nil)
	if err != nil {
		return clientapi.MailAccount{}, false, err
	}
	accounts, err := clientapi.DecodeMailAccountsResultV1(response.Body)
	if err != nil {
		return clientapi.MailAccount{}, false, fmt.Errorf("devicesim: mail accounts: %w", err)
	}
	for _, account := range accounts.Accounts {
		if account.LogicalMailboxID == logical {
			return account, true, nil
		}
	}
	return clientapi.MailAccount{}, false, nil
}

// AuthorityEpoch is logical's current authority epoch, which operations on
// it carry (MutationBody).
func (d *Device) AuthorityEpoch(ctx context.Context, logical identity.LogicalMailboxID) (string, error) {
	return d.authorityEpoch(ctx, logical)
}

// authorityEpoch is logical's current authority epoch, which operations
// on it carry.
func (d *Device) authorityEpoch(ctx context.Context, logical identity.LogicalMailboxID) (string, error) {
	account, found, err := d.mailAccount(ctx, logical)
	if err != nil {
		return "", err
	}
	if !found {
		return "", errors.New("devicesim: the Node lists no such mail account")
	}
	for _, assignment := range account.Assignments {
		if assignment.AuthorityEpoch != "" {
			return assignment.AuthorityEpoch, nil
		}
	}
	return "", errors.New("devicesim: the mail account has no authority epoch")
}

var operationCount atomic.Uint64

// mutate signs variant as an operation on logical, sends it to
// /v1/mutations and replays it while the Node answers pending (until ctx
// ends) or 503 unavailable (for up to unavailableLimit); it returns the
// terminal state.
func (d *Device) mutate(ctx context.Context, logical identity.LogicalMailboxID, variant clientapi.OperationVariant) (string, error) {
	authority, err := d.authorityEpoch(ctx, logical)
	if err != nil {
		return "", err
	}
	body, err := d.MutationBody(logical, authority, variant)
	if err != nil {
		return "", err
	}
	var state string
	var unavailable unavailableWait
	err = poll(ctx, func() (bool, error) {
		response, err := d.expect(ctx, http.StatusOK, http.MethodPost, "/v1/mutations", body)
		if unavailable.again(err) {
			// Unavailable records nothing; the same operation is sent again.
			return false, nil
		}
		if err != nil {
			return false, err
		}
		result, err := clientapi.DecodeMutationResultV1(response.Body)
		if err != nil {
			return false, fmt.Errorf("devicesim: mutation answer: %w", err)
		}
		state = result.State
		return state != "pending", nil
	})
	return state, err
}

// MutationBody is a POST /v1/mutations body: variant as an operation on
// logical under authority (AuthorityEpoch), signed by the device with a
// fresh idempotency key. Sending the same body again replays it.
func (d *Device) MutationBody(logical identity.LogicalMailboxID, authority string, variant clientapi.OperationVariant) ([]byte, error) {
	membership := d.Membership()
	d.mu.Lock()
	epoch := d.state.TrustEpoch
	d.mu.Unlock()
	key := fmt.Sprintf("devicesim-%d-%d", d.now().UnixNano(), operationCount.Add(1))
	unsigned, err := clientapi.NewUnsignedOperationV2(clientapi.UnsignedOperation{Actor: activity.Human(),
		AccountID: membership.AccountID.String(), ClientID: membership.DeviceID.String(), NodeID: membership.NodeID.String(),
		TrustEpoch: strconv.FormatUint(epoch, 10), AuthorityEpoch: authority, LogicalMailboxID: logical,
		IdempotencyKey: key, IssuedAt: d.now().UTC().Truncate(time.Second).Format(time.RFC3339), Variant: variant,
	})
	if err != nil {
		return nil, fmt.Errorf("devicesim: operation: %w", err)
	}
	transcript, err := clientapi.OperationTranscriptV2(unsigned)
	if err != nil {
		return nil, fmt.Errorf("devicesim: operation: %w", err)
	}
	signature, err := lowSSignature(d.keys.signing, transcript)
	if err != nil {
		return nil, err
	}
	operation, err := clientapi.NewSignedOperationV2(unsigned, signature)
	if err != nil {
		return nil, fmt.Errorf("devicesim: operation: %w", err)
	}
	encoded, err := clientapi.EncodeOperationV2(operation)
	if err != nil {
		return nil, fmt.Errorf("devicesim: operation: %w", err)
	}
	body, err := clientapi.EncodeMutationRequestV1(clientapi.MutationRequest{CanonicalOperation: encoded})
	if err != nil {
		return nil, fmt.Errorf("devicesim: operation: %w", err)
	}
	return body, nil
}

// Draft is a plain-text draft.
type Draft struct {
	Logical       identity.LogicalMailboxID
	ID, From      string
	To            []string
	Subject, Body string
}

// draftMessageID is the Message-ID a draft carries.
func draftMessageID(id string) string { return "<" + id + "@devicesim.test>" }

func (d *Device) draftBytes(draft Draft) []byte {
	return []byte(fmt.Sprintf("Message-ID: %s\r\nFrom: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n%s\r\n",
		draftMessageID(draft.ID), draft.From, strings.Join(draft.To, ", "), draft.Subject, d.now().UTC().Format(time.RFC1123Z), draft.Body))
}

// SaveDraft saves a new draft (Message-ID <ID@devicesim.test>) and waits
// until the Node filed it ("appended"); it returns the draft's revision.
func (d *Device) SaveDraft(ctx context.Context, draft Draft) (string, error) {
	raw := d.draftBytes(draft)
	state, err := d.mutate(ctx, draft.Logical, clientapi.OperationVariant{Kind: "save_draft", DraftID: draft.ID, ExpectedRevision: "0", RFC5322: raw, RFC5322Bytes: uint32(len(raw))})
	if err != nil {
		return "", err
	}
	if state != "applied" {
		return "", fmt.Errorf("devicesim: save_draft = %s", state)
	}
	return d.waitDraftAppended(ctx, draft.ID)
}

// waitDraftAppended waits until draft id is filed and returns its revision.
// The draft moves local → append_pending → appended (reconciling on the way
// when the provider is slow); any other state means it will not be filed.
// Only a 503 is asked again, for up to unavailableLimit.
func (d *Device) waitDraftAppended(ctx context.Context, id string) (string, error) {
	var revision string
	last := "unread"
	var unavailable unavailableWait
	err := poll(ctx, func() (bool, error) {
		response, err := d.expect(ctx, http.StatusOK, http.MethodGet, "/v1/drafts/"+id, nil)
		if unavailable.again(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		current, err := clientapi.DecodeDraftStateV1(response.Body)
		if err != nil {
			return false, fmt.Errorf("devicesim: draft state: %w", err)
		}
		revision, last = current.Revision, current.State
		switch current.State {
		case "appended":
			return true, nil
		case "local", "append_pending", "reconciling":
			return false, nil
		default:
			return false, fmt.Errorf("devicesim: the draft is %s, not appended", current.State)
		}
	})
	if err != nil && ctx.Err() != nil {
		return "", fmt.Errorf("devicesim: the draft is still %s: %w", last, err)
	}
	return revision, err
}

// Job is a scheduled job.
type Job struct {
	Logical  identity.LogicalMailboxID
	ID, Kind string
	DueAt    time.Time
	Payload  json.RawMessage
}

// ScheduleJob schedules job; it returns the operation's terminal state
// ("applied", "rejected", …).
func (d *Device) ScheduleJob(ctx context.Context, job Job) (string, error) {
	return d.mutate(ctx, job.Logical, clientapi.OperationVariant{Kind: "schedule_job", JobID: job.ID, JobKind: job.Kind, DueAt: job.DueAt.UTC().Truncate(time.Second).Format(time.RFC3339), JobPayload: job.Payload})
}

// JobState is one scheduled job as the Node reports it.
type JobState struct {
	ID, Kind, State string
	DueAt           time.Time
	LateBySeconds   *int64
}

// Jobs are logical's jobs of kind.
func (d *Device) Jobs(ctx context.Context, logical identity.LogicalMailboxID, kind string) ([]JobState, error) {
	body, err := clientapi.EncodeScheduledJobsReadRequestV1(clientapi.ScheduledJobsReadRequest{LogicalMailboxID: logical, JobKind: kind})
	if err != nil {
		return nil, fmt.Errorf("devicesim: jobs request: %w", err)
	}
	response, err := d.expect(ctx, http.StatusOK, http.MethodPost, "/v1/scheduled-jobs/read", body)
	if err != nil {
		return nil, err
	}
	result, err := clientapi.DecodeScheduledJobsResultV1(response.Body)
	if err != nil {
		return nil, fmt.Errorf("devicesim: jobs answer: %w", err)
	}
	jobs := make([]JobState, 0, len(result.Jobs))
	for _, job := range result.Jobs {
		jobs = append(jobs, JobState{ID: job.ID, Kind: job.Kind, State: job.State, DueAt: job.DueAt, LateBySeconds: job.LateBySeconds})
	}
	return jobs, nil
}

// MessageLocation is a message's Node ID and the provider mailboxes that
// hold it.
type MessageLocation struct {
	MessageID    string
	MailboxPaths []string
}

// FindMessage looks for a message with subject in logical's snapshot and,
// when found, reads its mailbox memberships. A sent message's Sent copy and
// its delivered copy share a subject: on the first page with a match, the copy
// held in INBOX wins, else the first one found.
func (d *Device) FindMessage(ctx context.Context, logical identity.LogicalMailboxID, subject string) (MessageLocation, bool, error) {
	after := ""
	var first MessageLocation
	found := false
	for {
		body, err := clientapi.EncodeAccountSnapshotRequestV1(clientapi.AccountSnapshotRequest{After: after, Limit: 200, LogicalMailboxID: logical})
		if err != nil {
			return MessageLocation{}, false, fmt.Errorf("devicesim: snapshot request: %w", err)
		}
		response, err := d.expect(ctx, http.StatusOK, http.MethodPost, "/v1/mail/snapshot", body)
		if err != nil {
			return MessageLocation{}, false, err
		}
		page, err := clientapi.DecodeSnapshotPageV1(response.Body)
		if err != nil {
			return MessageLocation{}, false, fmt.Errorf("devicesim: snapshot answer: %w", err)
		}
		for _, message := range page.Messages {
			if message.Subject != subject {
				continue
			}
			location, err := d.mailboxPaths(ctx, message.ID)
			if err != nil {
				return MessageLocation{}, false, err
			}
			if slices.Contains(location.MailboxPaths, "INBOX") {
				return location, true, nil
			}
			if !found {
				first, found = location, true
			}
		}
		// Snapshot pages are newest first: a match on this page is as recent
		// as it gets, so the scan stops here rather than reading the history.
		if found || page.NextCursor == "" {
			return first, found, nil
		}
		after = page.NextCursor
	}
}

// FindMessages is FindMessage for every message whose subject is exactly
// subject (a sent message's Sent copy and its delivered copy are two). Like
// FindMessage it reads only up to the first page with a match.
func (d *Device) FindMessages(ctx context.Context, logical identity.LogicalMailboxID, subject string) ([]MessageLocation, error) {
	after := ""
	var matches []MessageLocation
	for {
		body, err := clientapi.EncodeAccountSnapshotRequestV1(clientapi.AccountSnapshotRequest{After: after, Limit: 200, LogicalMailboxID: logical})
		if err != nil {
			return nil, fmt.Errorf("devicesim: snapshot request: %w", err)
		}
		response, err := d.expect(ctx, http.StatusOK, http.MethodPost, "/v1/mail/snapshot", body)
		if err != nil {
			return nil, err
		}
		page, err := clientapi.DecodeSnapshotPageV1(response.Body)
		if err != nil {
			return nil, fmt.Errorf("devicesim: snapshot answer: %w", err)
		}
		for _, message := range page.Messages {
			if message.Subject != subject {
				continue
			}
			location, err := d.mailboxPaths(ctx, message.ID)
			if err != nil {
				return nil, err
			}
			matches = append(matches, location)
		}
		if len(matches) > 0 || page.NextCursor == "" {
			return matches, nil
		}
		after = page.NextCursor
	}
}

// DeleteMessages deletes the messages with the given Node IDs (the provider
// moves them to its Trash) and returns the operation's terminal state.
func (d *Device) DeleteMessages(ctx context.Context, logical identity.LogicalMailboxID, ids []string) (string, error) {
	return d.mutate(ctx, logical, clientapi.OperationVariant{Kind: "delete", MessageIDs: ids})
}

func (d *Device) mailboxPaths(ctx context.Context, messageID string) (MessageLocation, error) {
	body, err := clientapi.EncodeMirrorCoordinatesRequestV1(clientapi.MirrorCoordinatesRequest{MessageIDs: []string{messageID}})
	if err != nil {
		return MessageLocation{}, fmt.Errorf("devicesim: coordinates request: %w", err)
	}
	response, err := d.expect(ctx, http.StatusOK, http.MethodPost, "/v1/mail/mirror/coordinates", body)
	if err != nil {
		return MessageLocation{}, err
	}
	result, err := clientapi.DecodeMirrorCoordinatesResultV1(response.Body)
	if err != nil {
		return MessageLocation{}, fmt.Errorf("devicesim: coordinates answer: %w", err)
	}
	location := MessageLocation{MessageID: messageID, MailboxPaths: []string{}}
	for _, record := range result.Records {
		if record.MessageID != messageID {
			continue
		}
		for _, membership := range record.Memberships {
			location.MailboxPaths = append(location.MailboxPaths, membership.MailboxPath)
		}
	}
	return location, nil
}

// ProviderSync asks the Node to sync the account's provider mail now and
// returns once a pass that began after the call finished. The wake is
// account-wide (the route takes no mailbox), so logical is unused. A 503
// (the completion fence ran out) is asked again, for up to unavailableLimit.
func (d *Device) ProviderSync(ctx context.Context, _ identity.LogicalMailboxID) error {
	body, err := clientapi.EncodeProviderSyncRequestV1(clientapi.ProviderSyncRequest{})
	if err != nil {
		return err
	}
	var unavailable unavailableWait
	return poll(ctx, func() (bool, error) {
		_, err := d.expect(ctx, http.StatusNoContent, http.MethodPost, "/v1/provider-sync", body)
		if unavailable.again(err) {
			return false, nil
		}
		return err == nil, err
	})
}
