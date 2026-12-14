// Package convobject is the Sync Node's conversation-object channel (conversation-objects-v1; the
// conversation-state design, §3.3 and §5.2; issue #25): who may read and write which object, and
// the store the Node keeps them in (node_conversation_objects, migration 0123).
//
// The envelope, the IDs, the fold and the API documents are core/policy/convobjects'; this package
// adds what only the Node knows: the asker's principal and the scope check. A principal is a
// person (its trust v2 person ID) or the team (the tenant's account ID). The scope is one of the
// account's logical mailboxes, and every person of the tenant reaches every mailbox of its one
// account (team-foundations design §2.2), so the scope check is "the scope is a mailbox of this
// account". Inside it an owner-only object is read and written by its owner only; a
// scope-visible one is read by every person of the tenant. A person writes objects they own or
// that the team owns (scope-visible only); another person's objects are theirs.
package convobject

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/allhappy-labs/plainpost/services/core/policy/convobjects"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Capability is the GET /v1/capabilities string: the Node serves POST /v1/conversation-objects/changes
// and /write.
const Capability = "conversation_objects.v1"

var (
	// ErrInvalid: the request is malformed, or the store was asked without an account.
	ErrInvalid = errors.New("conversation object request is invalid")
	// ErrUnauthorized: the asker has no person, the scope is not a mailbox of the account, or the
	// asker may not write the object's owner.
	ErrUnauthorized = errors.New("conversation object request is not allowed")
	// ErrOperationConflict: the operation ID was used for another request by the same person.
	ErrOperationConflict = errors.New("conversation object operation ID was used for another request")
	// ErrStaleCursor: the changes cursor is ahead of the scope's head (the device last synced with
	// another database, a restore); it starts over from 0.
	ErrStaleCursor = errors.New("conversation object cursor is ahead of this Node")
	// ErrRevisionConflict is matched by a *RevisionConflict.
	ErrRevisionConflict = errors.New("conversation object revision conflict")
)

// RevisionConflict refuses a write whose base revision is not the record's, or a live
// single-valued write whose keys meet another live single of its scope, kind and owner. Current is
// that record (a tombstone included), nil when the write named a record there isn't. Nothing was
// written and the operation ID stays free.
type RevisionConflict struct {
	Current *convobjects.Object
}

func (c *RevisionConflict) Error() string { return ErrRevisionConflict.Error() }

func (c *RevisionConflict) Is(target error) bool { return target == ErrRevisionConflict }

// Refusal is a write the fold refuses (convobjects.Error: invalid_request or unauthorized and its
// reason): a changed owner, kind, visibility or anchor, a delete of a record there isn't, an
// owner-only object written by another principal.
type Refusal struct {
	Err convobjects.Error
}

func (r *Refusal) Error() string { return r.Err.Error() }

func (r *Refusal) Is(target error) bool {
	if r.Err.Category == "unauthorized" {
		return target == ErrUnauthorized
	}
	return target == ErrInvalid
}

// Person is a person's principal ID: their trust v2 person ID, a lowercase UUID.
func Person(person [16]byte) string { return uuid.UUID(person).String() }

// Team is the team's principal ID: the tenant's account ID (team-foundations design §2.1).
func Team(account identity.AccountID) string { return account.String() }

// Asker is who reads or writes: the account (the tenant's one), the person and the device.
type Asker struct {
	Account identity.AccountID
	Person  string
	Device  identity.DeviceID
}

// AskerOf is the asker of a verified request. A request without a person (no trust v2 record)
// may not read or write conversation objects.
func AskerOf(principal sessionauth.Principal) (Asker, error) {
	if principal.AccountID.IsZero() {
		return Asker{}, ErrInvalid
	}
	if principal.PersonID == [16]byte{} {
		return Asker{}, ErrUnauthorized
	}
	return Asker{Account: principal.AccountID, Person: Person(principal.PersonID), Device: principal.ClientID}, nil
}

// MayOwn says whether asker may write an object of owner with visibility: their own, or the
// team's when it is scope-visible.
func (asker Asker) MayOwn(owner string, visibility convobjects.Visibility) bool {
	return owner == asker.Person || (owner == Team(asker.Account) && visibility == convobjects.VisibilityScope)
}

// Write is one write as the store applies it: the request, who writes it and when.
type Write struct {
	OperationID string
	// Writer is the principal the fold checks an owner-only object against, and whose operation
	// IDs the retry key is in.
	Writer string
	// Device is the writing device; zero when unknown.
	Device identity.DeviceID
	At     time.Time
	Object convobjects.Write
}

// Validate checks the request as the API does, the writer and the time.
func (w Write) Validate() error {
	if (convobjects.WriteRequest{OperationID: w.OperationID, Write: w.Object}).Validate() != nil || w.Writer == "" || len(w.Writer) > convobjects.MaxPrincipalBytes || w.At.IsZero() {
		return ErrInvalid
	}
	return nil
}

// Digest binds a retry to its request: the write as it is encoded, and the operation ID.
func (w Write) Digest() [32]byte {
	encoded, _ := json.Marshal(w.Object)
	hash := sha256.New()
	hash.Write([]byte("plainpost.conversation-object-operation.v1"))
	hash.Write([]byte{0})
	hash.Write([]byte(w.OperationID))
	hash.Write([]byte{0})
	hash.Write(encoded)
	var digest [32]byte
	copy(digest[:], hash.Sum(nil))
	return digest
}

// Store keeps the account's conversation objects. *postgres.Repository implements it.
type Store interface {
	// ApplyConversationObjectWrite stores write under the next revision of its scope, or answers
	// ErrUnauthorized (the scope is not a mailbox of account), *Refusal, *RevisionConflict or
	// ErrOperationConflict. An exact retry of an operation ID answers its first result.
	ApplyConversationObjectWrite(ctx context.Context, account identity.AccountID, write Write) (convobjects.WriteResult, error)
	// ConversationObjectChanges is one scope's changes page for principal (convobjects.Store.Changes'
	// rules), or ErrUnauthorized, ErrStaleCursor.
	ConversationObjectChanges(ctx context.Context, account identity.AccountID, principal string, request convobjects.ChangesRequest) (convobjects.ChangesResult, error)
}

// Service is the client API's conversation-object service: the asker's rights, then the store.
type Service struct {
	Store Store
	// Now is the write clock; nil is time.Now.
	Now func() time.Time
}

// Write stores one write for asker.
func (s Service) Write(ctx context.Context, asker Asker, request convobjects.WriteRequest) (convobjects.WriteResult, error) {
	if s.Store == nil || asker.Account.IsZero() || asker.Person == "" {
		return convobjects.WriteResult{}, ErrInvalid
	}
	if request.Validate() != nil {
		return convobjects.WriteResult{}, ErrInvalid
	}
	if !asker.MayOwn(request.Write.Owner, request.Write.Visibility) {
		return convobjects.WriteResult{}, ErrUnauthorized
	}
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	return s.Store.ApplyConversationObjectWrite(ctx, asker.Account, Write{OperationID: request.OperationID, Writer: asker.Person, Device: asker.Device,
		At: now().UTC().Truncate(time.Second), Object: request.Write})
}

// Changes is one scope's changes page for asker.
func (s Service) Changes(ctx context.Context, asker Asker, request convobjects.ChangesRequest) (convobjects.ChangesResult, error) {
	if s.Store == nil || asker.Account.IsZero() || asker.Person == "" || request.Validate() != nil {
		return convobjects.ChangesResult{}, ErrInvalid
	}
	return s.Store.ConversationObjectChanges(ctx, asker.Account, asker.Person, request)
}
