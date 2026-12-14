package convobjects

import (
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Status is the answer to one write.
type Status string

const (
	// StatusSaved: the write was stored with a new revision.
	StatusSaved Status = "saved"
	// StatusConflict: baseRevision isn't the current record's revision ("0" for none), or a single-valued object of
	// the same scope, kind and owner whose keys meet the write's already exists. Current is that record (nil when
	// the write named a record there isn't).
	StatusConflict Status = "conflict"
	// StatusRefused: the write is invalid (Err).
	StatusRefused Status = "refused"
)

// Result is what Apply answers.
type Result struct {
	Status   Status
	Revision string
	Current  *Object
	Err      *Error
}

type recordKey struct{ scope, objectID string }

// Store is the fold a store applies to writes: compare-and-set per record, one revision counter per scope, and the
// single-valued check across anchors (design §2.3). It is the pure model of the Node's conversation-object table;
// authorisation beyond an owner-only object's owner (the scope check) is the Node's.
type Store struct {
	records map[recordKey]Object
	heads   map[string]uint64
}

// NewStore is a store holding seed (records written before, valid and with distinct IDs per scope); each scope's
// revision counter starts at its highest revision.
func NewStore(seed []Object) (*Store, error) {
	s := &Store{records: map[recordKey]Object{}, heads: map[string]uint64{}}
	for _, o := range seed {
		if err := ValidateObject(o); err != nil {
			return nil, err
		}
		key := recordKey{o.Scope, o.ObjectID}
		if _, duplicate := s.records[key]; duplicate {
			return nil, invalid("duplicate-record")
		}
		s.records[key] = o
		revision, _ := strconv.ParseUint(o.Revision, 10, 64)
		s.heads[o.Scope] = max(s.heads[o.Scope], revision)
	}
	return s, nil
}

// Apply stores one write by principal at the given time, or says why not.
func (s *Store) Apply(principal string, at time.Time, w Write) Result {
	if !validPrincipal(principal) {
		return refused(invalid("principal"))
	}
	if err := ValidateWrite(w); err != nil {
		return refused(err)
	}
	if w.Visibility == VisibilityOwner && principal != w.Owner {
		return refused(&Error{Category: "unauthorized", Reason: "owner"})
	}
	key := recordKey{w.Scope, w.ObjectID}
	current, exists := s.records[key]
	if exists && (current.ObjectKind != w.ObjectKind || current.Owner != w.Owner || current.Visibility != w.Visibility ||
		current.ConversationKey != w.ConversationKey) {
		return refused(invalid("immutable"))
	}
	switch {
	case exists && w.BaseRevision != current.Revision:
		return conflict(&current)
	case !exists && w.BaseRevision != "0":
		return conflict(nil)
	case !exists && w.Deleted:
		return refused(invalid("delete-absent"))
	}
	if strings.HasPrefix(w.ObjectID, SinglePrefix) && !w.Deleted {
		if other := s.overlappingSingle(w); other != nil {
			return conflict(other)
		}
	}
	s.heads[w.Scope]++
	saved := Object{ObjectID: w.ObjectID, Scope: w.Scope, ConversationKey: w.ConversationKey, Keys: slices.Clone(w.Keys),
		ObjectKind: w.ObjectKind, Owner: w.Owner, Visibility: w.Visibility,
		Revision: strconv.FormatUint(s.heads[w.Scope], 10), BaseRevision: w.BaseRevision, Actor: w.Actor,
		CreatedAt: at.UTC().Truncate(time.Second), UpdatedAt: at.UTC().Truncate(time.Second), Deleted: w.Deleted}
	if exists {
		saved.CreatedAt = current.CreatedAt
	}
	if !w.Deleted {
		saved.Payload = slices.Clone(w.Payload)
	}
	s.records[key] = saved
	return Result{Status: StatusSaved, Revision: saved.Revision}
}

// overlappingSingle is the live single-valued record of the write's scope, kind and owner, other than the write's,
// whose keys meet the write's: the one with the lowest ID when there are several.
func (s *Store) overlappingSingle(w Write) *Object {
	var found *Object
	for key, o := range s.records {
		if key.scope != w.Scope || o.ObjectID == w.ObjectID || o.Deleted || !strings.HasPrefix(o.ObjectID, SinglePrefix) ||
			o.ObjectKind != w.ObjectKind || o.Owner != w.Owner || !intersects(o.Keys, w.Keys) {
			continue
		}
		if found == nil || o.ObjectID < found.ObjectID {
			match := o
			found = &match
		}
	}
	return found
}

// Records is every record the store holds, tombstones included, by scope and then object ID.
func (s *Store) Records() []Object {
	result := make([]Object, 0, len(s.records))
	for _, o := range s.records {
		result = append(result, o)
	}
	sort.Slice(result, func(a, b int) bool {
		if result[a].Scope != result[b].Scope {
			return result[a].Scope < result[b].Scope
		}
		return result[a].ObjectID < result[b].ObjectID
	})
	return result
}

// Changes is the store's changes feed for one scope (POST /v1/conversation-objects/changes): the records after
// request.Since that principal may read (Readable), tombstones included, in revision order, at most request.Limit.
// Records principal may not read are left out, but the cursor passes them. A Since ahead of the scope's head is
// stale_cursor: the reader last synced with another store and starts over from 0.
func (s *Store) Changes(principal string, request ChangesRequest) (ChangesResult, error) {
	if !validPrincipal(principal) {
		return ChangesResult{}, invalid("principal")
	}
	if err := request.Validate(); err != nil {
		return ChangesResult{}, err
	}
	head := s.heads[request.Scope]
	if request.Since > head {
		return ChangesResult{}, &Error{Category: "stale_cursor", Reason: "since"}
	}
	var after []Object
	for key, o := range s.records {
		revision, _ := strconv.ParseUint(o.Revision, 10, 64)
		if key.scope == request.Scope && revision > request.Since && Readable(o, principal) {
			after = append(after, o)
		}
	}
	sort.Slice(after, func(a, b int) bool {
		ra, _ := strconv.ParseUint(after[a].Revision, 10, 64)
		rb, _ := strconv.ParseUint(after[b].Revision, 10, 64)
		return ra < rb
	})
	result := ChangesResult{Objects: after, Revision: head}
	if len(after) > request.Limit {
		result.Objects, result.More = after[:request.Limit], true
		result.Revision, _ = strconv.ParseUint(after[request.Limit-1].Revision, 10, 64)
	}
	if result.Objects == nil {
		result.Objects = []Object{}
	}
	return result, nil
}

// View is what a reader shows for one thread: the records of scope that principal may read (scope-visible, or
// owner-only and owned by principal), live, of a known kind, whose keys meet the thread's key set. Single-valued
// records of one kind and owner that still meet there (residue from before the store's check) fold to the newest,
// the highest (updatedAt, objectID). The result is in (createdAt, objectID) order.
func View(records []Object, principal, scope string, keySet []string) []Object {
	singles := map[[2]string]Object{}
	var result []Object
	for _, o := range records {
		if o.Scope != scope || o.Deleted || !KnownKind(o.ObjectKind) || !intersects(o.Keys, keySet) || !Readable(o, principal) {
			continue
		}
		if !strings.HasPrefix(o.ObjectID, SinglePrefix) {
			result = append(result, o)
			continue
		}
		group := [2]string{o.ObjectKind, o.Owner}
		if best, ok := singles[group]; !ok || newer(o, best) {
			singles[group] = o
		}
	}
	for _, o := range singles {
		result = append(result, o)
	}
	sort.Slice(result, func(a, b int) bool {
		if !result[a].CreatedAt.Equal(result[b].CreatedAt) {
			return result[a].CreatedAt.Before(result[b].CreatedAt)
		}
		return result[a].ObjectID < result[b].ObjectID
	})
	return result
}

func newer(a, b Object) bool {
	if !a.UpdatedAt.Equal(b.UpdatedAt) {
		return a.UpdatedAt.After(b.UpdatedAt)
	}
	return a.ObjectID > b.ObjectID
}

func intersects(a, b []string) bool {
	for _, key := range a {
		if slices.Contains(b, key) {
			return true
		}
	}
	return false
}

func refused(err error) Result {
	e, ok := err.(*Error)
	if !ok {
		e = &Error{Category: "invalid_request", Reason: err.Error()}
	}
	return Result{Status: StatusRefused, Err: e}
}

func conflict(current *Object) Result { return Result{Status: StatusConflict, Current: current} }
