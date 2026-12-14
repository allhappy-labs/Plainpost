package nodetest

import (
	"encoding/base64"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// UserRecord is one record on the Node (userrecord.Record without its time).
type UserRecord struct {
	Kind     string
	RecordID string
	Revision uint64
	Payload  []byte
	Deleted  bool
}

type recordState struct {
	mu         sync.Mutex
	records    map[string]*UserRecord // kind|recordID
	revision   uint64
	operations map[string]userRecordResultWire // scope|operationID
	// tenantRecords and tenantRevision are the tenant-scope records (user_records_cas.v1), their own sequence.
	tenantRecords  map[string]*UserRecord
	tenantRevision uint64
	searches       int
}

func (s *recordState) init() {
	s.records = map[string]*UserRecord{}
	s.tenantRecords = map[string]*UserRecord{}
	s.operations = map[string]userRecordResultWire{}
}

// scope is one scope's records and revision head: "tenant", else the member records.
func (s *recordState) scope(scope string) (map[string]*UserRecord, *uint64) {
	if scope == "tenant" {
		return s.tenantRecords, &s.tenantRevision
	}
	return s.records, &s.revision
}

// TenantRecords is every tenant-scope record, by revision.
func (n *Node) TenantRecords() []UserRecord {
	s := &n.records
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]UserRecord, 0, len(s.tenantRecords))
	for _, record := range s.tenantRecords {
		out = append(out, *record)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Revision < out[j].Revision })
	return out
}

// parseExpectedRevision reads an optional expectedRevision: a canonical decimal when present.
func parseExpectedRevision(value *string) (*uint64, bool) {
	if value == nil {
		return nil, true
	}
	parsed, err := strconv.ParseUint(*value, 10, 64)
	if err != nil || strconv.FormatUint(parsed, 10) != *value {
		return nil, false
	}
	return &parsed, true
}

func validRecordScope(scope string) bool {
	return scope == "" || scope == "member" || scope == "tenant"
}

// userrecord's kind and record ID forms (internal/node/userrecord).
var (
	recordKindPattern = regexp.MustCompile(`^[a-z][a-z0-9_]*\.v[0-9]+$`)
	recordIDPattern   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
)

// PutUserRecord writes a record as another device would (a new revision).
func (n *Node) PutUserRecord(kind, recordID string, payload []byte) uint64 {
	return n.writeRecord(kind, recordID, payload, false)
}

// DeleteUserRecord deletes a record as another device would.
func (n *Node) DeleteUserRecord(kind, recordID string) uint64 {
	return n.writeRecord(kind, recordID, nil, true)
}

// ForgetUserRecord drops a record without a tombstone (a Node that lost it: the re-pull gap).
func (n *Node) ForgetUserRecord(kind, recordID string) {
	n.records.mu.Lock()
	defer n.records.mu.Unlock()
	delete(n.records.records, kind+"|"+recordID)
}

func (n *Node) writeRecord(kind, recordID string, payload []byte, deleted bool) uint64 {
	s := &n.records
	s.mu.Lock()
	defer s.mu.Unlock()
	s.revision++
	s.records[kind+"|"+recordID] = &UserRecord{Kind: kind, RecordID: recordID, Revision: s.revision, Payload: append([]byte(nil), payload...), Deleted: deleted}
	return s.revision
}

// UserRecords is every record, by revision.
func (n *Node) UserRecords() []UserRecord {
	s := &n.records
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]UserRecord, 0, len(s.records))
	for _, record := range s.records {
		out = append(out, *record)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Revision < out[j].Revision })
	return out
}

// serveUserRecords is /v1/user-records/: "changes" (POST), or "<kind>/<recordID>" (PUT, DELETE).
func (n *Node) serveUserRecords(writer http.ResponseWriter, request *http.Request, body []byte) {
	rest := strings.TrimPrefix(request.URL.Path, "/v1/user-records/")
	if rest == "changes" {
		if !requireMethod(writer, request, http.MethodPost) {
			return
		}
		n.serveUserRecordChanges(writer, body)
		return
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || len(parts[0]) < 4 || len(parts[0]) > 64 || !recordKindPattern.MatchString(parts[0]) || !recordIDPattern.MatchString(parts[1]) {
		writeStatus(writer, http.StatusNotFound, map[string]string{"Content-Type": "application/problem+json"}, encodeProblem(ProblemInvalidRequest, ""))
		return
	}
	if request.Method != http.MethodPut && request.Method != http.MethodDelete {
		requireMethod(writer, request, http.MethodPut)
		return
	}
	kind, recordID := parts[0], parts[1]
	var operationID, scope string
	var payload []byte
	var expectedText *string
	deleted := request.Method == http.MethodDelete
	if deleted {
		var w userRecordDeleteRequestWire
		if !readJSON(writer, body, &w) {
			return
		}
		if w.Kind != "node-sync.user-record-delete-request.v1" || w.OperationID == "" {
			writeProblem(writer, ProblemInvalidRequest, "")
			return
		}
		operationID, scope, expectedText = w.OperationID, w.Scope, w.ExpectedRevision
	} else {
		var w userRecordPutRequestWire
		if !readJSON(writer, body, &w) {
			return
		}
		decoded, err := base64.RawURLEncoding.Strict().DecodeString(w.Payload)
		if w.Kind != "node-sync.user-record-put-request.v1" || w.OperationID == "" || err != nil {
			writeProblem(writer, ProblemInvalidRequest, "")
			return
		}
		operationID, payload, scope, expectedText = w.OperationID, decoded, w.Scope, w.ExpectedRevision
	}
	expected, ok := parseExpectedRevision(expectedText)
	if !ok || !validRecordScope(scope) {
		writeProblem(writer, ProblemInvalidRequest, "")
		return
	}
	if scope == "member" {
		scope = ""
	}
	s := &n.records
	s.mu.Lock()
	records, head := s.scope(scope)
	result, replay := s.operations[scope+"|"+operationID]
	if !replay && expected != nil {
		current, revision := records[kind+"|"+recordID], uint64(0)
		if current != nil {
			revision = current.Revision
		}
		if revision != *expected {
			conflict := userRecordConflictWire{Kind: "node-sync.user-record-conflict.v1"}
			if current != nil {
				item := userRecordWire{Deleted: current.Deleted, RecordID: current.RecordID, RecordKind: current.Kind, Revision: strconv.FormatUint(current.Revision, 10)}
				if !current.Deleted {
					item.Payload = ptr(b64(current.Payload))
				}
				conflict.UserRecord = &item
			}
			s.mu.Unlock()
			writeStatus(writer, http.StatusConflict, map[string]string{"Content-Type": "application/json"}, canonicalJSON(conflict))
			return
		}
	}
	if !replay {
		*head++
		records[kind+"|"+recordID] = &UserRecord{Kind: kind, RecordID: recordID, Revision: *head, Payload: payload, Deleted: deleted}
		result = userRecordResultWire{Deleted: deleted, Kind: "node-sync.user-record-result.v1", RecordID: recordID, RecordKind: kind,
			Revision: strconv.FormatUint(*head, 10)}
		s.operations[scope+"|"+operationID] = result
	}
	s.mu.Unlock()
	writeJSON(writer, canonicalJSON(result))
}

func (n *Node) serveUserRecordChanges(writer http.ResponseWriter, body []byte) {
	var w userRecordChangesRequestWire
	if !readJSON(writer, body, &w) {
		return
	}
	since, err := strconv.ParseUint(w.Since, 10, 64)
	if err != nil || w.Kind != "node-sync.user-record-changes-request.v1" || w.Limit == 0 || w.Limit > 200 || !validRecordScope(w.Scope) {
		writeProblem(writer, ProblemInvalidRequest, "")
		return
	}
	s := &n.records
	s.mu.Lock()
	scoped, revisionHead := s.scope(w.Scope)
	var newer []*UserRecord
	for _, record := range scoped {
		if record.Revision > since {
			newer = append(newer, record)
		}
	}
	head := *revisionHead
	s.mu.Unlock()
	sort.Slice(newer, func(i, j int) bool { return newer[i].Revision < newer[j].Revision })
	more := len(newer) > int(w.Limit)
	if more {
		newer = newer[:w.Limit]
	}
	revision := head
	if more {
		revision = newer[len(newer)-1].Revision
	}
	records := make([]userRecordWire, 0, len(newer))
	for _, record := range newer {
		item := userRecordWire{Deleted: record.Deleted, RecordID: record.RecordID, RecordKind: record.Kind, Revision: strconv.FormatUint(record.Revision, 10)}
		if !record.Deleted {
			item.Payload = ptr(b64(record.Payload))
		}
		records = append(records, item)
	}
	writeJSON(writer, canonicalJSON(userRecordChangesResultWire{Kind: "node-sync.user-record-changes-result.v1", More: more, Records: records,
		Revision: strconv.FormatUint(revision, 10)}))
}

// Searches is the number of search requests answered.
func (n *Node) Searches() int {
	n.records.mu.Lock()
	defer n.records.mu.Unlock()
	return n.records.searches
}

// serveSearch is node-sync.search-request.v2 over the stored messages: a case-insensitive substring of
// the subject or text body, in the named mailboxes (all listed ones when none), newest first; the cursor
// is the offset. The Node's ranking and provider search are out of scope.
func (n *Node) serveSearch(writer http.ResponseWriter, request *http.Request, body []byte) {
	if !requireMethod(writer, request, http.MethodPost) {
		return
	}
	var w searchRequestWire
	if !readJSON(writer, body, &w) {
		return
	}
	offset := 0
	if w.After != "" {
		parsed, err := strconv.Atoi(w.After)
		if err != nil || parsed < 0 {
			writeProblem(writer, ProblemStaleCursor, "")
			return
		}
		offset = parsed
	}
	if w.Kind != "node-sync.search-request.v2" || w.Limit == 0 || w.Limit > 200 || strings.TrimSpace(w.Query) == "" {
		writeProblem(writer, ProblemInvalidRequest, "")
		return
	}
	scope := map[identity.LogicalMailboxID]bool{}
	for _, raw := range w.LogicalMailboxIDs {
		logical, err := identity.ParseLogicalMailboxID(raw)
		if err != nil {
			writeProblem(writer, ProblemInvalidRequest, "")
			return
		}
		scope[logical] = true
	}
	n.records.mu.Lock()
	n.records.searches++
	n.records.mu.Unlock()
	query := strings.ToLower(w.Query)
	s := &n.mail
	s.mu.Lock()
	if len(scope) == 0 {
		for _, logical := range s.listed {
			scope[logical] = true
		}
	}
	var hits []*storedMessage
	for _, stored := range s.messages {
		if !scope[stored.logical] || len(stored.memberships) == 0 {
			continue
		}
		text := ""
		if stored.message.TextBody.Value != nil {
			text = *stored.message.TextBody.Value
		}
		if strings.Contains(strings.ToLower(stored.message.Subject), query) || strings.Contains(strings.ToLower(text), query) {
			hits = append(hits, stored)
		}
	}
	revision := strconv.Itoa(s.sequence + 1)
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].message.ReceivedAt != hits[j].message.ReceivedAt {
			return hits[i].message.ReceivedAt > hits[j].message.ReceivedAt
		}
		return hits[i].message.ID < hits[j].message.ID
	})
	page := hits[min(offset, len(hits)):]
	next := ""
	if len(page) > int(w.Limit) {
		page = page[:w.Limit]
		next = strconv.Itoa(offset + int(w.Limit))
	}
	messages, owners := make([]Message, 0, len(page)), make([]string, 0, len(page))
	for _, stored := range page {
		messages = append(messages, stored.message)
		owners = append(owners, identity.EncodeLogicalMailboxID(stored.logical))
	}
	s.mu.Unlock()
	writeJSON(writer, canonicalJSON(searchPageV2Wire{BodySearched: true, Kind: "node-sync.search-page.v2", Messages: messages, NextCursor: next,
		Owners: owners, Revision: revision}))
}
