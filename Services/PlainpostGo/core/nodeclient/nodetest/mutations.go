package nodetest

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/allhappy-labs/plainpost/services/protocol/activity"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Operation is what the fake reads from a signed operation.
type Operation struct {
	IdempotencyKey string
	Logical        identity.LogicalMailboxID
	AuthorityEpoch uint64
	AccountID      string
	ClientID       string
	NodeID         string
	IssuedAt       string
	Signature      []byte
	// Actor is who the operation is for (node-sync.operation.v2), as signed.
	Actor activity.OperationActor
	// Kind is the variant's wire kind; DisplayKind the Swift fake's (set_unread, set_unflagged).
	Kind        string
	DisplayKind string
	Variant     json.RawMessage
	variant     operationVariantWire
}

// AcceptedMutation is one operation the Node accepted, by idempotency key.
type AcceptedMutation struct {
	CanonicalOperation []byte
	State              string
	Logical            identity.LogicalMailboxID
	Kind               string
}

// ScheduledJob is a job the Node holds (from schedule_job and friends).
type ScheduledJob struct {
	Logical identity.LogicalMailboxID
	ID      string
	Kind    string
	DueAt   string
	Payload string
	State   string
	// Outcomes are a bulk_mail job's per-message outcomes once RunBulkJobs ran it (nil before).
	Outcomes map[string]string
}

type mutationState struct {
	mu                sync.Mutex
	script            []string
	accepted          map[string]*AcceptedMutation
	order             []string
	posts             int
	logicals          []identity.LogicalMailboxID
	failAfterDispatch int
	staleEpochAnswers int
	unresolvable      map[string]bool
	draftRevisions    map[string]uint64
	remoteEdits       int
	sendRefusal       string
	jobs              []*ScheduledJob
	rejectJobs        bool
}

// RejectScheduledJobs makes the Node answer rejected to every schedule_job (a Node that won't take a snooze).
func (n *Node) RejectScheduledJobs(value bool) {
	n.mutations.mu.Lock()
	defer n.mutations.mu.Unlock()
	n.mutations.rejectJobs = value
}

func (s *mutationState) init() {
	s.accepted = map[string]*AcceptedMutation{}
	s.unresolvable = map[string]bool{}
	s.draftRevisions = map[string]uint64{}
}

// DecodeMutationBody reads a POST /v1/mutations body: the operation and its canonical bytes.
func DecodeMutationBody(body []byte) (Operation, []byte, error) { return decodeMutationBody(body) }

func decodeMutationBody(body []byte) (Operation, []byte, error) {
	var request mutationRequestWire
	if err := decodeStrict(body, &request); err != nil || request.Kind != "node-sync.mutation-request.v1" {
		return Operation{}, nil, fmt.Errorf("nodetest: not a mutation request")
	}
	canonical, err := base64.RawURLEncoding.Strict().DecodeString(request.CanonicalOperation)
	if err != nil || uint32(len(canonical)) != request.CanonicalOperationBytes {
		return Operation{}, nil, fmt.Errorf("nodetest: mutation request bytes")
	}
	operation, err := DecodeOperation(canonical)
	return operation, canonical, err
}

// DecodeOperation reads a canonical node-sync.operation.v2.
func DecodeOperation(canonical []byte) (Operation, error) {
	var envelope operationEnvelopeWire
	if err := decodeStrict(canonical, &envelope); err != nil || envelope.Kind != "node-sync.operation.v2" {
		return Operation{}, fmt.Errorf("nodetest: not an operation")
	}
	logical, err := identity.ParseLogicalMailboxID(envelope.LogicalMailboxID)
	if err != nil {
		return Operation{}, fmt.Errorf("nodetest: operation mailbox: %w", err)
	}
	signature, err := base64.RawURLEncoding.Strict().DecodeString(envelope.Signature)
	if err != nil || len(signature) != 64 {
		return Operation{}, fmt.Errorf("nodetest: operation signature")
	}
	epoch, _ := strconv.ParseUint(envelope.AuthorityEpoch, 10, 64)
	var variant operationVariantWire
	if err := json.Unmarshal(envelope.Operation, &variant); err != nil || variant.Kind == "" {
		return Operation{}, fmt.Errorf("nodetest: operation variant")
	}
	display := variant.Kind
	if variant.Kind == "set_read" && variant.Read != nil && !*variant.Read {
		display = "set_unread"
	}
	if variant.Kind == "set_flagged" && variant.Flagged != nil && !*variant.Flagged {
		display = "set_unflagged"
	}
	return Operation{IdempotencyKey: envelope.IdempotencyKey, Logical: logical, AuthorityEpoch: epoch, AccountID: envelope.AccountID,
		ClientID: envelope.ClientID, NodeID: envelope.NodeID, IssuedAt: envelope.IssuedAt, Signature: signature, Kind: variant.Kind,
		Actor:       activity.OperationActor{Origin: activity.Origin(envelope.Actor.Origin), RunID: envelope.Actor.RunID, Surface: envelope.Actor.Surface},
		DisplayKind: display, Variant: envelope.Operation, variant: variant}, nil
}

// UnsignedOperation is the canonical unsigned bytes of a signed operation (its signature preimage's
// payload): the envelope without its signature member.
func UnsignedOperation(canonical []byte) ([]byte, error) {
	var envelope operationEnvelopeWire
	if err := decodeStrict(canonical, &envelope); err != nil {
		return nil, err
	}
	return canonicalJSON(unsignedOperationWire{AccountID: envelope.AccountID, Actor: envelope.Actor, AuthorityEpoch: envelope.AuthorityEpoch,
		ClientID: envelope.ClientID, IdempotencyKey: envelope.IdempotencyKey, IssuedAt: envelope.IssuedAt, Kind: envelope.Kind,
		LogicalMailboxID: envelope.LogicalMailboxID, NodeID: envelope.NodeID, Operation: envelope.Operation, TrustEpoch: envelope.TrustEpoch}), nil
}

// EncodeMutationBody wraps a canonical operation in node-sync.mutation-request.v1.
func EncodeMutationBody(canonical []byte) []byte {
	return canonicalJSON(mutationRequestWire{CanonicalOperation: b64(canonical), CanonicalOperationBytes: uint32(len(canonical)),
		Kind: "node-sync.mutation-request.v1"})
}

// The lane vectors' fixed mutation operation (NodeClientVectorCaptureTests+Lane's mutationBody): the
// README's account and client, the session's Node, an archive of msg_a in mailbox A, signed with 64 × 0x42.
const (
	VectorOperationAccount = "00112233-4455-6677-8899-aabbccddeeff"
	VectorOperationClient  = "11111111-2222-3333-8444-555555555555"
	VectorNode             = "40000000-0000-4000-8000-000000000917"
	VectorOtherNode        = "40000000-0000-4000-8000-000000000999"
)

// VectorMutationBody is the lane vectors' /v1/mutations body for idempotency key key.
func VectorMutationBody(key string) []byte {
	variant := canonicalJSON(messageIDsVariantWire{Kind: "archive", MessageIDs: []string{"msg_a"}})
	operation := canonicalJSON(operationEnvelopeWire{AccountID: VectorOperationAccount, Actor: operationActorWire{Origin: "human"}, AuthorityEpoch: "1", ClientID: VectorOperationClient,
		IdempotencyKey: key, IssuedAt: "2027-01-15T08:00:00Z", Kind: "node-sync.operation.v2",
		LogicalMailboxID: identity.EncodeLogicalMailboxID(AccountA), NodeID: VectorNode, Operation: variant,
		Signature: b64(bytes.Repeat([]byte{0x42}, 64)), TrustEpoch: "1"})
	return EncodeMutationBody(operation)
}

func encodeMutationResult(key, state string) []byte {
	return canonicalJSON(mutationResultWire{IdempotencyKey: key, Kind: "node-sync.mutation-result.v1", State: state})
}

// ScriptMutationStates queues the states the next newly accepted mutations answer; applied after.
func (n *Node) ScriptMutationStates(states ...string) {
	n.mutations.mu.Lock()
	defer n.mutations.mu.Unlock()
	n.mutations.script = append(n.mutations.script, states...)
}

// MakeUnresolvable: an archive naming one of ids ends conflicted.
func (n *Node) MakeUnresolvable(ids ...string) {
	n.mutations.mu.Lock()
	defer n.mutations.mu.Unlock()
	for _, id := range ids {
		n.mutations.unresolvable[id] = true
	}
}

// FailNextMutationAfterDispatch: the next times mutation posts are decided and recorded, and their answer
// is lost (the stream is reset).
func (n *Node) FailNextMutationAfterDispatch(times int) {
	n.mutations.mu.Lock()
	defer n.mutations.mu.Unlock()
	n.mutations.failAfterDispatch += times
}

// FailNextMutationBeforeDispatch: the next times mutation posts never leave the device.
func (n *Node) FailNextMutationBeforeDispatch(times int) {
	n.FailBeforeDispatch("/v1/mutations", times)
}

// AnswerNextMutationAsStaleEpoch: like the Node after an authority-epoch change, the next newly accepted
// mutation binds its key and ends conflicted, and the listing reports the next epoch.
func (n *Node) AnswerNextMutationAsStaleEpoch() {
	n.mutations.mu.Lock()
	defer n.mutations.mu.Unlock()
	n.mutations.staleEpochAnswers++
}

// BindKey binds key to other canonical bytes: any other bytes under it answer 409 conflict.
func (n *Node) BindKey(key, state string) {
	n.mutations.mu.Lock()
	defer n.mutations.mu.Unlock()
	n.mutations.accepted[key] = &AcceptedMutation{CanonicalOperation: []byte("other-bytes-" + key), State: state, Logical: AccountA, Kind: "other"}
	n.mutations.order = append(n.mutations.order, key)
}

// EditDraftOnAnotherDeviceAfterNextSave: right after the next applied save, the draft's revision moves
// on by one more save.
func (n *Node) EditDraftOnAnotherDeviceAfterNextSave() {
	n.mutations.mu.Lock()
	defer n.mutations.mu.Unlock()
	n.mutations.remoteEdits++
}

// HoldDraft: the Node holds draftID at revision, as another device's saves left it (its draft state reads it, and a
// save must expect it).
func (n *Node) HoldDraft(draftID string, revision uint64) {
	n.mutations.mu.Lock()
	defer n.mutations.mu.Unlock()
	n.mutations.draftRevisions[draftID] = revision
}

// SettlePendingMutations settles every accepted pending or recorded mutation to state.
func (n *Node) SettlePendingMutations(state string) {
	n.mutations.mu.Lock()
	defer n.mutations.mu.Unlock()
	for _, key := range n.mutations.order {
		if accepted := n.mutations.accepted[key]; accepted.State == "pending" || accepted.State == "recorded" {
			accepted.State = state
		}
	}
}

// SetAcceptedState sets one accepted mutation's state (what a status read of it returns).
func (n *Node) SetAcceptedState(key, state string) {
	n.mutations.mu.Lock()
	defer n.mutations.mu.Unlock()
	if accepted := n.mutations.accepted[key]; accepted != nil {
		accepted.State = state
	}
}

// RefuseSends answers every send from now 409 conflict with reason, recording nothing ("" stops).
func (n *Node) RefuseSends(reason string) {
	n.mutations.mu.Lock()
	defer n.mutations.mu.Unlock()
	n.mutations.sendRefusal = reason
}

// MutationCount is the distinct operations accepted; MutationPostCount every post that reached the
// mutation route, replays included.
func (n *Node) MutationCount() int {
	n.mutations.mu.Lock()
	defer n.mutations.mu.Unlock()
	return len(n.mutations.order)
}

func (n *Node) MutationPostCount() int {
	n.mutations.mu.Lock()
	defer n.mutations.mu.Unlock()
	return n.mutations.posts
}

// AcceptedIdempotencyKeys, AcceptedKinds and AcceptedStates are in acceptance order.
func (n *Node) AcceptedIdempotencyKeys() []string {
	n.mutations.mu.Lock()
	defer n.mutations.mu.Unlock()
	return append([]string(nil), n.mutations.order...)
}

func (n *Node) AcceptedKinds() []string {
	return n.acceptedField(func(a *AcceptedMutation) string { return a.Kind })
}

func (n *Node) AcceptedStates() []string {
	return n.acceptedField(func(a *AcceptedMutation) string { return a.State })
}

func (n *Node) acceptedField(field func(*AcceptedMutation) string) []string {
	n.mutations.mu.Lock()
	defer n.mutations.mu.Unlock()
	out := make([]string, 0, len(n.mutations.order))
	for _, key := range n.mutations.order {
		out = append(out, field(n.mutations.accepted[key]))
	}
	return out
}

// Accepted is one accepted mutation by key.
func (n *Node) Accepted(key string) (AcceptedMutation, bool) {
	n.mutations.mu.Lock()
	defer n.mutations.mu.Unlock()
	accepted := n.mutations.accepted[key]
	if accepted == nil {
		return AcceptedMutation{}, false
	}
	return *accepted, true
}

// LastMutationLogical is the mailbox of the last mutation post.
func (n *Node) LastMutationLogical() (identity.LogicalMailboxID, bool) {
	n.mutations.mu.Lock()
	defer n.mutations.mu.Unlock()
	if len(n.mutations.logicals) == 0 {
		return identity.LogicalMailboxID{}, false
	}
	return n.mutations.logicals[len(n.mutations.logicals)-1], true
}

// ScheduledJobs is every job the Node holds, in scheduling order.
func (n *Node) ScheduledJobs() []ScheduledJob {
	n.mutations.mu.Lock()
	defer n.mutations.mu.Unlock()
	out := make([]ScheduledJob, len(n.mutations.jobs))
	for index, job := range n.mutations.jobs {
		out[index] = *job
	}
	return out
}

// serveMutation is the Node's mutation route: the key and digest are bound before anything else is
// decided (other bytes under a bound key are 409), then the decision.
func (n *Node) serveMutation(writer http.ResponseWriter, request *http.Request, body []byte) {
	if !requireMethod(writer, request, http.MethodPost) {
		return
	}
	operation, canonical, err := decodeMutationBody(body)
	if err != nil {
		writeProblem(writer, ProblemInvalidRequest, "")
		return
	}
	s := &n.mutations
	s.mu.Lock()
	if operation.Kind == "send" && s.sendRefusal != "" {
		reason := s.sendRefusal
		s.mu.Unlock()
		writeProblem(writer, ProblemConflict, reason)
		return
	}
	s.posts++
	s.logicals = append(s.logicals, operation.Logical)
	var state string
	if stored := s.accepted[operation.IdempotencyKey]; stored != nil {
		if !bytes.Equal(stored.CanonicalOperation, canonical) {
			s.mu.Unlock()
			writeProblem(writer, ProblemConflict, "")
			return
		}
		state = stored.State
	} else {
		state = n.decideLocked(operation)
		s.accepted[operation.IdempotencyKey] = &AcceptedMutation{CanonicalOperation: canonical, State: state, Logical: operation.Logical, Kind: operation.DisplayKind}
		s.order = append(s.order, operation.IdempotencyKey)
		if state == "applied" {
			n.applyLocked(operation)
		}
	}
	failAfter := s.failAfterDispatch > 0
	if failAfter {
		s.failAfterDispatch--
	}
	s.mu.Unlock()
	if failAfter {
		panic(http.ErrAbortHandler)
	}
	writeJSON(writer, encodeMutationResult(operation.IdempotencyKey, state))
}

func (n *Node) decideLocked(operation Operation) string {
	s := &n.mutations
	n.mail.mu.Lock()
	current := n.mail.listingEpochs[operation.Logical]
	if current == 0 {
		current = 1
	}
	if s.staleEpochAnswers > 0 {
		s.staleEpochAnswers--
		n.mail.listingEpochs[operation.Logical] = max(current, operation.AuthorityEpoch) + 1
		n.mail.mu.Unlock()
		return "conflicted"
	}
	n.mail.mu.Unlock()
	if operation.AuthorityEpoch < current {
		return "conflicted"
	}
	if operation.Kind == "archive" {
		for _, id := range operation.variant.MessageIDs {
			if s.unresolvable[id] {
				return "conflicted"
			}
		}
	}
	if (operation.Kind == "save_draft" || operation.Kind == "send") && operation.variant.ExpectedRevision != "" {
		if expected, err := strconv.ParseUint(operation.variant.ExpectedRevision, 10, 64); err == nil && expected != s.draftRevisions[operation.variant.DraftID] {
			return "conflicted"
		}
	}
	if operation.Kind == "save_draft" && operation.variant.RFC5322Digest != nil {
		if _, ok := n.referencedUpload(operation.variant.RFC5322Digest, operation.variant.RFC5322Bytes); !ok {
			return "conflicted"
		}
	}
	if operation.Kind == "schedule_job" && s.rejectJobs {
		return "rejected"
	}
	// As the Node's store: a job ID is taken for good (INSERT … ON CONFLICT DO NOTHING), and only a scheduled job
	// in the mailbox can be updated or cancelled; anything else is rejected.
	switch operation.Kind {
	case "schedule_job":
		for _, job := range s.jobs {
			if job.ID == operation.variant.JobID {
				return "rejected"
			}
		}
	case "update_scheduled_job", "cancel_scheduled_job":
		changeable := false
		for _, job := range s.jobs {
			if job.Logical == operation.Logical && job.ID == operation.variant.JobID && job.State == "scheduled" {
				changeable = true
			}
		}
		if !changeable {
			return "rejected"
		}
	}
	if len(s.script) > 0 {
		state := s.script[0]
		s.script = s.script[1:]
		return state
	}
	return "applied"
}

func (n *Node) applyLocked(operation Operation) {
	s := &n.mutations
	v := operation.variant
	switch operation.Kind {
	case "save_draft":
		if key, ok := n.referencedUpload(v.RFC5322Digest, v.RFC5322Bytes); ok {
			n.takeReferenced(v.DraftID, key)
		}
		s.draftRevisions[v.DraftID] += 2
		if s.remoteEdits > 0 {
			s.remoteEdits--
			s.draftRevisions[v.DraftID] += 2
		}
	case "schedule_job":
		job := &ScheduledJob{Logical: operation.Logical, ID: v.JobID, Kind: v.JobKind, State: "scheduled"}
		if v.DueAt != nil {
			job.DueAt = *v.DueAt
		}
		if v.Payload != nil {
			job.Payload = *v.Payload
		}
		s.jobs = append(s.jobs, job)
	case "update_scheduled_job", "cancel_scheduled_job":
		for _, job := range s.jobs {
			if job.Logical != operation.Logical || job.ID != v.JobID || job.State != "scheduled" {
				continue
			}
			if operation.Kind == "cancel_scheduled_job" {
				job.State = "cancelled"
				continue
			}
			if v.DueAt != nil {
				job.DueAt = *v.DueAt
			}
			if v.Payload != nil {
				job.Payload = *v.Payload
			}
		}
	}
}

// DraftRevision is a draft's revision on the Node (0 when it has none).
func (n *Node) DraftRevision(draftID string) uint64 {
	n.mutations.mu.Lock()
	defer n.mutations.mu.Unlock()
	return n.mutations.draftRevisions[draftID]
}

func (n *Node) serveDraftState(writer http.ResponseWriter, request *http.Request) {
	if !requireMethod(writer, request, http.MethodGet) {
		return
	}
	draftID := strings.TrimPrefix(request.URL.Path, "/v1/drafts/")
	n.mutations.mu.Lock()
	revision, ok := n.mutations.draftRevisions[draftID]
	n.mutations.mu.Unlock()
	if !ok {
		writeStatus(writer, http.StatusNotFound, nil, nil)
		return
	}
	writeJSON(writer, canonicalJSON(draftStateWire{DraftID: draftID, Kind: "node-sync.draft-state.v1", Revision: strconv.FormatUint(revision, 10), State: "appended"}))
}

// serveScheduledJobs is /v1/scheduled-jobs/read: the snooze-return and send-later jobs of one mailbox and
// kind (the Node has no /v1/snooze route: snoozes are schedule_job mutations and this read).
func (n *Node) serveScheduledJobs(writer http.ResponseWriter, request *http.Request, body []byte) {
	if !requireMethod(writer, request, http.MethodPost) {
		return
	}
	var w scheduledJobsReadRequestWire
	if !readJSON(writer, body, &w) {
		return
	}
	logical, err := identity.ParseLogicalMailboxID(w.LogicalMailboxID)
	if err != nil || w.Kind != "node-sync.scheduled-jobs-read-request.v1" || w.JobKind == "" {
		writeProblem(writer, ProblemInvalidRequest, "")
		return
	}
	n.mutations.mu.Lock()
	jobs := []scheduledJobWire{}
	for _, job := range n.mutations.jobs {
		if job.Logical == logical && job.Kind == w.JobKind {
			jobs = append(jobs, scheduledJobWire{DueAt: job.DueAt, JobID: job.ID, JobKind: job.Kind, Payload: job.Payload, State: job.State})
		}
	}
	n.mutations.mu.Unlock()
	sort.SliceStable(jobs, func(i, j int) bool { return jobs[i].DueAt < jobs[j].DueAt })
	writeJSON(writer, canonicalJSON(scheduledJobsResultWire{Jobs: jobs, Kind: "node-sync.scheduled-jobs-result.v1"}))
}

// RunBulkJobs runs every scheduled bulk_mail job as the Node's handler and its action worker would: each payload
// message ends done, unless failed lists it (the provider refused it) or skipped does (the mailbox doesn't hold it);
// the job ends failed when a message failed, done otherwise. It returns how many jobs ran.
func (n *Node) RunBulkJobs(failed, skipped map[string]bool) int {
	n.mutations.mu.Lock()
	defer n.mutations.mu.Unlock()
	ran := 0
	for _, job := range n.mutations.jobs {
		if job.Kind != "bulk_mail" || job.State != "scheduled" {
			continue
		}
		raw, err := base64.RawURLEncoding.DecodeString(job.Payload)
		var payload struct {
			MessageIDs []string `json:"message_ids"`
		}
		if err != nil || json.Unmarshal(raw, &payload) != nil {
			job.State = "failed"
			continue
		}
		job.Outcomes = map[string]string{}
		job.State = "done"
		for _, id := range payload.MessageIDs {
			switch {
			case failed[id]:
				job.Outcomes[id] = "failed"
				job.State = "failed"
			case skipped[id]:
				job.Outcomes[id] = "skipped"
			default:
				job.Outcomes[id] = "done"
			}
		}
		ran++
	}
	return ran
}

type bulkMailJobReadWire struct {
	JobID            string `json:"jobID"`
	Kind             string `json:"kind"`
	LogicalMailboxID string `json:"logicalMailboxID"`
}

type bulkMailOutcomeWire struct {
	MessageID string `json:"messageID"`
	Outcome   string `json:"outcome"`
}

type bulkMailJobResultWire struct {
	JobID    string                `json:"jobID"`
	Kind     string                `json:"kind"`
	Messages []bulkMailOutcomeWire `json:"messages"`
	State    string                `json:"state"`
}

// serveBulkMailJob is /v1/bulk-mail-jobs/read (#46): one bulk_mail job of the mailbox and its messages' outcomes, in
// the payload's order, once it ran; 404 for a job the mailbox doesn't hold.
func (n *Node) serveBulkMailJob(writer http.ResponseWriter, request *http.Request, body []byte) {
	if !requireMethod(writer, request, http.MethodPost) {
		return
	}
	var w bulkMailJobReadWire
	if !readJSON(writer, body, &w) {
		return
	}
	logical, err := identity.ParseLogicalMailboxID(w.LogicalMailboxID)
	if err != nil || w.Kind != "node-sync.bulk-mail-job-read-request.v1" || w.JobID == "" {
		writeProblem(writer, ProblemInvalidRequest, "")
		return
	}
	n.mutations.mu.Lock()
	defer n.mutations.mu.Unlock()
	for _, job := range n.mutations.jobs {
		if job.Logical != logical || job.ID != w.JobID || job.Kind != "bulk_mail" {
			continue
		}
		messages := []bulkMailOutcomeWire{}
		if job.Outcomes != nil {
			raw, _ := base64.RawURLEncoding.DecodeString(job.Payload)
			var payload struct {
				MessageIDs []string `json:"message_ids"`
			}
			_ = json.Unmarshal(raw, &payload)
			for _, id := range payload.MessageIDs {
				messages = append(messages, bulkMailOutcomeWire{MessageID: id, Outcome: job.Outcomes[id]})
			}
		}
		writeJSON(writer, canonicalJSON(bulkMailJobResultWire{JobID: job.ID, Kind: "node-sync.bulk-mail-job-result.v1", Messages: messages, State: job.State}))
		return
	}
	writeStatus(writer, http.StatusNotFound, nil, nil)
}
