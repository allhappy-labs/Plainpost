// Package storerules holds the calendar store rules both adapters apply: the Sync Node's Postgres repository
// (internal/node/postgres) and the device's core-calendar.sqlite (core/store/calendarsqlite). Validation of what a
// store admits, the operation journal's step graph, the repeated-click intent digest, the stored invitation
// encoding and the UID index's derivation from provider bytes are written once here, so the two adapters can't
// drift; core/calendar/storetest checks both against the same cases (phase 7 plan, decision 7).
package storerules

import (
	"crypto/sha256"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/google/uuid"
)

// ConnectionValid: a connection ID is a canonical, non-nil UUID of a nonzero account.
func ConnectionValid(account identity.AccountID, id calendar.ConnectionID) bool {
	parsed, err := uuid.Parse(string(id))
	return !account.IsZero() && err == nil && parsed != uuid.Nil && parsed.String() == string(id)
}

// OwnerValid: the delivery owners a connection and a receipt may name.
func OwnerValid(owner calendar.DeliveryOwner) bool {
	return owner == "google" || owner == "caldav_server" || owner == "email"
}

// StepValid: the states of a journal step.
func StepValid(state calendar.StepState) bool {
	switch state {
	case "not_needed", "pending", "in_flight", "confirmed", "failed", "uncertain":
		return true
	}
	return false
}

// SentCopyValid: the states of a delivered message's Sent copy.
func SentCopyValid(state string) bool {
	switch state {
	case "", "not_applicable", "provider_managed", "appended", "observed", "missing", "unknown":
		return true
	}
	return false
}

// StepTransition is the durable step graph. in_flight->pending is only recorded by a worker holding proof that
// dispatch never started; expired in-flight claims become uncertain in ClaimPending and can never return.
func StepTransition(from, to calendar.StepState) bool {
	if from == to {
		return true
	}
	switch from {
	case "pending":
		return to == "in_flight" || to == "failed" || to == "not_needed"
	case "in_flight":
		return to == "confirmed" || to == "failed" || to == "uncertain" || to == "pending"
	case "uncertain":
		return to == "confirmed" || to == "failed"
	}
	return false
}

// ReceiptTransition is the step graph plus one edge: an uncertain create may return to pending for another write,
// because its derived provider identity makes that write safe. An edit or a response has no such identity and never
// does.
func ReceiptTransition(op calendar.OperationRecord, prior, next calendar.Receipt) bool {
	retry := op.Command.Create != nil && prior.Calendar == "uncertain" && next.Calendar == "pending"
	return (retry || StepTransition(prior.Calendar, next.Calendar)) && StepTransition(prior.Delivery, next.Delivery)
}

// FrozenValid binds frozen payload coordinates to the admitted account, connection and owner: email owners carry
// exactly one MIME submission; provider owners carry none.
func FrozenValid(op calendar.OperationRecord) bool {
	f := op.Frozen
	coordinates := func(r calendar.Resource) bool {
		return r.Account == op.Account && r.Connection == op.Command.Connection && r.Calendar == f.Target.ID && r.ProviderID != ""
	}
	if f.TrustEpoch == 0 || f.Target.ID == "" || f.Target.Connection != op.Command.Connection || !coordinates(f.Source) || !coordinates(f.Prepared) || f.Source.ProviderID != f.Prepared.ProviderID || f.Source.Revision != f.Prepared.Revision || len(f.Prepared.Data) == 0 {
		return false
	}
	// A new event without guests on a basic CalDAV server has nothing to mail.
	if op.Receipt.Owner == "email" && (op.Command.Create == nil || op.Receipt.Delivery != "not_needed") {
		return op.Receipt.Delivery == "pending" && f.Mail.ID == op.Command.OperationID && f.Mail.MessageID != "" && f.Mail.From != "" && len(f.Mail.To) > 0 && len(f.Mail.MIME) > 0
	}
	return op.Receipt.Delivery == "not_needed" && len(f.Mail.MIME) == 0 && len(f.Mail.To) == 0
}

// IntentDigest scopes repeated-click dedupe. A response intent is the account, invitation identity and revision,
// attendee and exact response: it is independent of the connection UUID and generation, so reconnecting cannot turn
// a possibly delivered response into a second send. Organizer updates keep the account, connection generation,
// event revision and edit.
func IntentDigest(op calendar.OperationRecord) [32]byte {
	if q := op.Command; q.Response != nil {
		raw, _ := json.Marshal(struct {
			Kind, Account, Invitation, Event, Revision, Scope, Response, Attendee, InvitationRevision string
		}{"response-intent-v2", op.Account.String(), string(q.Invitation), string(q.Event), q.Revision, string(q.Scope), string(*q.Response), strings.ToLower(op.Frozen.Attendee), op.Frozen.InvitationRevision})
		return sha256.Sum256(raw)
	}
	intent := op.Command
	// Two identical new events are two intents; only their own retries are one.
	if q := op.Command; q.Create == nil {
		intent.OperationID = ""
	}
	raw, _ := json.Marshal(struct {
		Account    string
		Command    calendar.Command
		Attendee   string
		Invitation string
	}{op.Account.String(), intent, op.Frozen.Attendee, op.Frozen.InvitationRevision})
	return sha256.Sum256(raw)
}

// OperationSourceValid checks a resolved source event against its operation (nil: an older row).
func OperationSourceValid(op calendar.OperationRecord) bool {
	source := op.ResolvedEvent
	if source == nil {
		return true
	}
	return (op.Command.Edit != nil || op.Frozen != nil) && source.ID == op.Command.Event && source.Key.Account == op.Account &&
		source.Key.Connection == op.Command.Connection && source.Key.Calendar != "" && source.Key.ProviderID != "" &&
		source.Key.UID != "" && source.Revision == op.Command.Revision
}

// BeginValid is BeginOperation's admission check of a record's shape, before any stored state is read.
func BeginValid(op calendar.OperationRecord) bool {
	return OperationSourceValid(op) && calendar.ValidateCommand(op.Command) == nil && !op.Account.IsZero() && len(op.Command.OperationID) <= 128 &&
		op.Generation == op.Command.Generation && op.Receipt.OperationID == op.Command.OperationID && OwnerValid(op.Receipt.Owner) &&
		StepValid(op.Receipt.Calendar) && StepValid(op.Receipt.Delivery)
}

// AdvanceValid is AdvanceOperation's check of a transition's shape, before any stored state is read.
func AdvanceValid(account identity.AccountID, id string, prior, next calendar.Receipt) bool {
	return !account.IsZero() && id != "" && prior.OperationID == id && next.OperationID == id && prior.Owner == next.Owner &&
		OwnerValid(next.Owner) && StepValid(next.Calendar) && StepValid(next.Delivery) && SentCopyValid(next.SentCopy)
}

// Bounds of a stored operation's payloads.
const (
	MaxFrozenBytes        = 12 << 20
	MaxResolvedEventBytes = 65536
	MaxOperationIDBytes   = 128
)

// ClaimLease is a claimed operation's base lease; it doubles per attempt (ClaimLeaseFor).
const ClaimLease = 2 * time.Minute

// ClaimLeaseFor is a claim's lease (ClaimLeaseShift's exponent over ClaimLease).
func ClaimLeaseFor(reconciling bool, attempts, reconcileAttempts int64) time.Duration {
	return ClaimLease * time.Duration(int64(1)<<ClaimLeaseShift(reconciling, attempts, reconcileAttempts))
}

// ClaimLeaseShift is the exponent of a claim's lease: pending dispatch retries and reconciliation of an uncertain
// write have separate counters and bounded exponential backoff.
func ClaimLeaseShift(reconciling bool, attempts, reconcileAttempts int64) int64 {
	shift, maximum := attempts, int64(4)
	if reconciling {
		shift, maximum = reconcileAttempts, 6
	}
	if shift > maximum {
		shift = maximum
	}
	return shift
}

// storedInvitation is an invitation's stored form: its internal (json:"-") fields kept beside the wire value.
type storedInvitation struct {
	ReviewReason string
	Value        calendar.Invitation
	Attendees    []string
	Trusted      bool
	Payload      []byte
}

// EncodeInvitation is an invitation's stored bytes.
func EncodeInvitation(v calendar.Invitation) []byte {
	b, _ := json.Marshal(storedInvitation{ReviewReason: v.ReviewReason, Value: v, Attendees: v.Attendees, Trusted: v.Trusted, Payload: v.Payload})
	return b
}

// DecodeInvitation reads EncodeInvitation's bytes. Answers are memoized by the bytes (G5: an invitation read decoded
// every stored row, its payload in base64, on every read); each caller gets its own copy of the slices.
func DecodeInvitation(b []byte) (calendar.Invitation, error) {
	if v, err, ok := decodedInvitations.get(b); ok {
		return v, err
	}
	v, err := decodeInvitation(b)
	decodedInvitations.put(b, v, err)
	return v, err
}

func decodeInvitation(b []byte) (calendar.Invitation, error) {
	var s storedInvitation
	err := json.Unmarshal(b, &s)
	s.Value.ReviewReason = s.ReviewReason
	s.Value.Attendees = s.Attendees
	s.Value.Trusted = s.Trusted
	s.Value.Payload = s.Payload
	return s.Value, err
}

// InvitationWorkState applies a reconciliation job's state to a stored invitation's public state: uncertain or
// review work leaves an actionable invitation unresolved.
func InvitationWorkState(v calendar.Invitation, workState string) calendar.Invitation {
	if (workState == "uncertain" || workState == "review") && v.State != "superseded" && v.State != "informational" {
		v.State = "unresolved"
	}
	return v
}

// ResponseInvitationCopies folds every present copy of one invitation ID (ordered by message ID) into the
// invitation a response acts on: every copy of one semantic revision must agree before it is actionable.
// ok is false for none; conflict for more than 256.
func ResponseInvitationCopies(copies []calendar.Invitation) (out calendar.Invitation, ok bool, err error) {
	for i, v := range copies {
		if i > 0 && (v.State != out.State || v.AttendeeAddress != out.AttendeeAddress || v.Organizer != out.Organizer) {
			v.State = "unresolved"
		}
		if i == 0 || v.State != "actionable" {
			out = v
		}
	}
	if len(copies) == 0 {
		return calendar.Invitation{}, false, nil
	}
	if len(copies) > 256 {
		return calendar.Invitation{}, false, calendar.ErrConflict
	}
	return out, true, nil
}

// decodedInvitations is DecodeInvitation's memo: at most maxDecodedInvitations answers or maxDecodedInvitationBytes of
// stored bytes; past either it starts over.
var decodedInvitations invitationMemo

const (
	maxDecodedInvitations     = 4096
	maxDecodedInvitationBytes = 16 << 20
)

type invitationMemo struct {
	mu      sync.Mutex
	entries map[string]invitationMemoEntry
	bytes   int
}

type invitationMemoEntry struct {
	value calendar.Invitation
	err   error
}

func (m *invitationMemo) get(b []byte) (calendar.Invitation, error, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[string(b)]
	return copyInvitation(e.value), e.err, ok
}

func (m *invitationMemo) put(b []byte, v calendar.Invitation, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(b) > maxDecodedInvitationBytes {
		return
	}
	if m.entries == nil || len(m.entries) >= maxDecodedInvitations || m.bytes+len(b) > maxDecodedInvitationBytes {
		m.entries, m.bytes = map[string]invitationMemoEntry{}, 0
	}
	if _, ok := m.entries[string(b)]; !ok {
		m.bytes += len(b)
	}
	m.entries[string(b)] = invitationMemoEntry{copyInvitation(v), err}
}

func copyInvitation(v calendar.Invitation) calendar.Invitation {
	v.Attendees = slices.Clone(v.Attendees)
	v.Payload = slices.Clone(v.Payload)
	return v
}
