// Package userrecord holds the Node's synced records (spec 2026-10-16
// sync-node-platform §4.3): validation and identity only. A record lives in a
// scope: member (the account's own, node_user_records) or tenant (team-wide,
// node_tenant_records, one revision sequence per tenant). A write may name the
// revision it last saw; the store then writes only when that is still the
// record's revision (compare-and-set, user_records_cas.v1).
package userrecord

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	KindMailRule       = "mail_rule.v1"
	KindMailRuleApply  = "mail_rule_apply.v1"  // device → Node (rules plan)
	KindMailRuleStatus = "mail_rule_status.v1" // Node → device, Node-authored (rules plan)
	KindTemplate       = "template.v1"
	KindReminderReturn = "reminder_return.v1" // Node → device, Node-authored: a snooze came back at its time
	KindReminderSeen   = "reminder_seen.v1"   // device → devices: that conversation was opened or acted on
	KindAutoDone       = "auto_done.v1"       // device → devices: Auto Done marked that message Done, or the person kept it
	// KindNotificationFilter is an iPhone's own new-mail alert filter, device →
	// Node: one record per device, its record ID the device's ID. The Node's
	// notification producer reads it (mailfilter.RecordKind) and trusts it only
	// when the device itself wrote it.
	KindNotificationFilter = "notification_filter.v1"
	MaxPayloadBytes        = 64 << 10
	MaxPageSize            = 200
	// MaxRevision is the largest revision: revisions are BIGINT.
	MaxRevision = uint64(1<<63 - 1)
)

// The record scopes. A write or a changes request without one is ScopeMember.
const (
	ScopeMember = "member"
	ScopeTenant = "tenant"
)

// ValidScope reports a scope a request may name: empty (member), member or tenant.
func ValidScope(scope string) bool {
	return scope == "" || scope == ScopeMember || scope == ScopeTenant
}

// Tenant reports whether scope names the tenant's records.
func Tenant(scope string) bool { return scope == ScopeTenant }

var (
	ErrInvalid     = errors.New("user record request is invalid")
	ErrConflict    = errors.New("user record operation ID was used for another request")
	ErrStaleCursor = errors.New("user record cursor is ahead of this Node")
	// ErrRevisionConflict is matched by a *RevisionConflict: the write's
	// expected revision is not the record's.
	ErrRevisionConflict = errors.New("user record revision is not the expected one")
	// ErrDeparted: the writing person has no record left in the trust head
	// (a request admitted just before their departure).
	ErrDeparted = errors.New("user record writer has left the account")
)

// RevisionConflict refuses a write whose ExpectedRevision is not the record's
// revision (0 for a record the store holds none of). Current is the record as
// stored, a tombstone included, or nil when there is none. Nothing was
// written and the operation ID was not used up.
type RevisionConflict struct {
	Current *Record
}

func (c *RevisionConflict) Error() string { return ErrRevisionConflict.Error() }

func (c *RevisionConflict) Is(target error) bool { return target == ErrRevisionConflict }

var (
	kindPattern       = regexp.MustCompile(`^[a-z][a-z0-9_]*\.v[0-9]+$`)
	identifierPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
)

func ValidKind(value string) bool {
	return len(value) >= 4 && len(value) <= 64 && kindPattern.MatchString(value)
}

// nodeAuthoredKinds are the kinds only the Node may write. Device sessions are
// refused for them at the client API; Node-internal writers use the repository
// directly.
var nodeAuthoredKinds = map[string]struct{}{
	KindMailRuleStatus: {},
	KindReminderReturn: {},
}

// NodeAuthored reports whether only the Node may author records of this kind.
func NodeAuthored(kind string) bool {
	_, ok := nodeAuthoredKinds[kind]
	return ok
}

func ValidRecordID(value string) bool { return identifierPattern.MatchString(value) }

type Record struct {
	Kind      string
	RecordID  string
	Revision  uint64
	Payload   []byte // nil when Deleted
	Deleted   bool
	UpdatedAt time.Time
}

// Write is one put (Payload set) or delete (Payload nil).
type Write struct {
	OperationID string
	Kind        string
	RecordID    string
	Payload     []byte
	Device      identity.DeviceID
	// Person is the writing device's person (its trust v2 person ID, a
	// principal ID); empty for a Node-authored write or a device without one.
	// A member record's revision keeps it, so a person's departure finds the
	// records they wrote (crypto-ops hygiene design §2.6, O5 A).
	Person string
	// Scope is ScopeMember ("" reads as it) or ScopeTenant.
	Scope string
	// ExpectedRevision, when set, is the record's revision the writer last
	// saw (0: none); a store that holds another answers a *RevisionConflict.
	// Nil is last arrival wins.
	ExpectedRevision *uint64
}

func (w Write) Deleting() bool { return w.Payload == nil }

// Tenant reports whether the write is to the tenant's records.
func (w Write) Tenant() bool { return Tenant(w.Scope) }

// Expects reports whether the write may go ahead over a record at revision
// current (0: the store holds none).
func (w Write) Expects(current uint64) bool {
	return w.ExpectedRevision == nil || *w.ExpectedRevision == current
}

func (w Write) Validate() error {
	if !identifierPattern.MatchString(w.OperationID) || !ValidKind(w.Kind) || !ValidRecordID(w.RecordID) || w.Device.IsZero() ||
		!ValidScope(w.Scope) || len(w.Person) > 64 || (w.ExpectedRevision != nil && *w.ExpectedRevision > MaxRevision) {
		return ErrInvalid
	}
	if w.Deleting() {
		return nil
	}
	trimmed := bytes.TrimSpace(w.Payload)
	if len(w.Payload) > MaxPayloadBytes || len(trimmed) < 2 || trimmed[0] != '{' || !json.Valid(w.Payload) {
		return ErrInvalid
	}
	return nil
}

// Digest binds the operation ID to exactly one request. A write with neither
// a tenant scope nor an expected revision keeps the v1 digest, so a retry of
// an operation stored before user_records_cas.v1 still replays; any other is
// v2, which binds both.
func (w Write) Digest() [32]byte {
	value := []byte("Plainpost.NodeUserRecordWrite.v1\x00" + w.Kind + "\x00" + w.RecordID + "\x00")
	if w.Tenant() || w.ExpectedRevision != nil {
		expected := "-"
		if w.ExpectedRevision != nil {
			expected = strconv.FormatUint(*w.ExpectedRevision, 10)
		}
		scope := ScopeMember
		if w.Tenant() {
			scope = ScopeTenant
		}
		value = []byte("Plainpost.NodeUserRecordWrite.v2\x00" + scope + "\x00" + expected + "\x00" + w.Kind + "\x00" + w.RecordID + "\x00")
	}
	if w.Deleting() {
		value = append(value, 'D')
	} else {
		value = append(value, 'P')
		value = append(value, w.Payload...)
	}
	return sha256.Sum256(value)
}

type Page struct {
	Records  []Record
	Revision uint64 // the cursor to send next time
	More     bool
	// Generation is the database's restore generation, read in the page's transaction (issue #84): a cursor read
	// under another one is from before a restore.
	Generation uint64
}
