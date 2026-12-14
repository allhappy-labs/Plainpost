package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	eraseprotocol "github.com/allhappy-labs/plainpost/services/protocol/eraseauth"
	"github.com/allhappy-labs/plainpost/services/protocol/handshake"
	"github.com/allhappy-labs/plainpost/services/protocol/linkwire"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
	"github.com/google/uuid"
	"maps"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/convobjects"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust/trusttest"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/convobject"
	"github.com/allhappy-labs/plainpost/services/internal/node/eraseauth"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// TestConformance runs every conformance case against a self-hosted
// single-tenant Node, then against a hosted multi-tenant cell, with the
// same assertions on both. In multi mode every case must also leave the
// other two tenants' delta feeds and user records unchanged.
func TestConformance(t *testing.T) {
	started := time.Now()
	for _, start := range []func(*testing.T) conformanceNode{newSingleConformanceNode, newMultiConformanceNode} {
		nodeStarted := time.Now()
		node := start(t)
		t.Logf("%s node ready in %s", node.Name(), time.Since(nodeStarted).Round(time.Millisecond))
		// The whole run, too, leaves the other tenants unchanged: a leak
		// between cases (after one case's check, before the next one's
		// snapshot) shows here.
		var initial []neighbourState
		hood, isMulti := node.(conformanceNeighbourhood)
		if isMulti {
			for _, neighbour := range hood.Neighbours() {
				initial = append(initial, neighbourSnapshot(t, neighbour))
			}
		}
		for _, c := range conformanceCases {
			t.Run(node.Name()+"/"+conformanceCaseName(c), func(t *testing.T) {
				var neighbours []*conformanceDevice
				var before []neighbourState
				if hood, ok := node.(conformanceNeighbourhood); ok {
					neighbours = hood.Neighbours()
					for _, neighbour := range neighbours {
						before = append(before, neighbourSnapshot(t, neighbour))
					}
				}
				c.Run(t, node)
				for index, neighbour := range neighbours {
					assertNeighbourUnchanged(t, neighbour, before[index])
				}
			})
		}
		if isMulti {
			for index, neighbour := range hood.Neighbours() {
				assertNeighbourUnchanged(t, neighbour, initial[index])
			}
		}
		// In multi mode some requests reach the process that holds the
		// tenant and some are proxied to it over the cell listener.
		if routed, ok := node.(interface{ Routing() (int, int) }); ok {
			local, proxied := routed.Routing()
			t.Logf("%s: %d requests served by the holder, %d proxied to it", node.Name(), local, proxied)
			if local == 0 || proxied == 0 {
				t.Errorf("%s routed %d requests locally and %d by proxy; want both", node.Name(), local, proxied)
			}
		}
		if closer, ok := node.(interface{ close() }); ok {
			stopping := time.Now()
			closer.close()
			t.Logf("%s node stopped in %s", node.Name(), time.Since(stopping).Round(time.Millisecond))
		}
	}
	t.Logf("conformance suite ran in %s", time.Since(started).Round(time.Millisecond))
}

// conformanceMode is the node's tenancy.
func conformanceMode(n conformanceNode) tenant.Mode {
	if n.Name() == "multi" {
		return tenant.Multi
	}
	return tenant.Single
}

// expectProblem requires a node-sync problem answer.
func expectProblem(t *testing.T, response conformanceResponse, status int, category clientapi.NodeSyncProblem, reason clientapi.ProblemReason) {
	t.Helper()
	if response.Status != status {
		t.Fatalf("answer = %d %s; want %d %s/%s", response.Status, response.Body, status, category, reason)
	}
	problem := response.problem(t)
	if problem.Category != category || problem.Reason != reason {
		t.Fatalf("problem = %+v; want %s/%s", problem, category, reason)
	}
}

// expectGmailOAuthRefused: Gmail OAuth is off on both nodes, so the route
// refuses before reading the body, and nothing reaches the account.
func expectGmailOAuthRefused(t *testing.T, d *conformanceDevice, method, path string, body []byte) {
	t.Helper()
	before := len(d.accounts(t).Accounts)
	expectProblem(t, d.do(t, method, path, body), http.StatusForbidden, clientapi.ProblemInvalidRequest, clientapi.ReasonProviderMethodUnavailable)
	if after := len(d.accounts(t).Accounts); after != before {
		t.Fatalf("a refused Gmail OAuth route changed the accounts: %d → %d", before, after)
	}
}

func boolPointer(value bool) *bool { return &value }

// conformanceUID is the fake provider UID of the message with subject in mailbox.
func conformanceUID(t *testing.T, server *providertest.Server, mailbox, subject string) uint32 {
	t.Helper()
	for _, message := range server.Messages(mailbox) {
		if bytes.Contains(message.Raw, []byte("Subject: "+subject+"\r\n")) {
			return message.UID
		}
	}
	t.Fatalf("no %q in the provider's %s", subject, mailbox)
	return 0
}

// fakeFlags are the flags of the message with subject in mailbox.
func fakeFlags(server *providertest.Server, mailbox, subject string) ([]string, bool) {
	for _, message := range server.Messages(mailbox) {
		if bytes.Contains(message.Raw, []byte("Subject: "+subject+"\r\n")) {
			return message.Flags, true
		}
	}
	return nil, false
}

// waitFakeFlag waits until the message with subject in mailbox has flag.
func waitFakeFlag(t *testing.T, server *providertest.Server, mailbox, subject, flag string) {
	t.Helper()
	waitForTenant(t, 60*time.Second, subject+" "+flag+" at the provider", func() bool {
		flags, found := fakeFlags(server, mailbox, subject)
		return found && slices.Contains(flags, flag)
	})
}

// deliver puts a new message in the provider's Inbox and has the Node sync
// it (POST /v1/provider-sync returns once a reconcile pass that began after
// the call finished).
func (d *conformanceDevice) deliver(t *testing.T, tag, from, subject string) clientapi.Message {
	t.Helper()
	d.server.Deliver("INBOX", conformanceMessage(tag, from, d.user, subject, "Delivered "+subject+"."))
	d.providerSync(t)
	return d.message(t, subject)
}

// providerSync asks for a provider sync and retries as a device does while
// the Node answers 503 (its completion fence is bounded at 5 s, which a
// sibling folder's IDLE can outlast).
func (d *conformanceDevice) providerSync(t *testing.T) {
	t.Helper()
	request := encoded(t, clientapi.EncodeProviderSyncRequestV1, clientapi.ProviderSyncRequest{})
	var last conformanceResponse
	waitForTenant(t, 60*time.Second, d.name+" provider sync", func() bool {
		last = d.do(t, http.MethodPost, "/v1/provider-sync", request)
		if last.Status != http.StatusNoContent && last.Status != http.StatusServiceUnavailable {
			t.Fatalf("%s provider sync = %d %s", d.name, last.Status, last.Body)
		}
		return last.Status == http.StatusNoContent
	})
}

// conformanceUnique is a per-run unique tag.
func conformanceUnique(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
}

// draftBytes is an RFC 5322 draft from the device's identity to Grace;
// padding grows the body (a draft over the inline cap).
func (d *conformanceDevice) draftBytes(id, subject string, padding int) []byte {
	body := "Draft " + subject + "."
	if padding > 0 {
		body += "\r\n" + strings.Repeat(strings.Repeat("x", 76)+"\r\n", padding/78+1)
	}
	return []byte(fmt.Sprintf("Message-ID: <%s@conformance.test>\r\nFrom: %s\r\nTo: Grace <grace@example.test>\r\nSubject: %s\r\nDate: Mon, 26 Oct 2026 09:00:00 +0000\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n%s\r\n", id, d.user, subject, body))
}

// saveDraft saves a new inline draft and waits until it is filed in the
// provider's Drafts; it returns the draft's state.
func (d *conformanceDevice) saveDraft(t *testing.T, id, subject string) clientapi.DraftState {
	t.Helper()
	raw := d.draftBytes(id, subject, 0)
	if state := d.mutate(t, clientapi.OperationVariant{Kind: "save_draft", DraftID: id, ExpectedRevision: "0", RFC5322: raw, RFC5322Bytes: uint32(len(raw))}); state != "applied" {
		t.Fatalf("save_draft = %s", state)
	}
	waitFakeMessage(t, d.server, "Drafts", "<"+id+"@conformance.test>")
	return d.waitDraftState(t, id, "appended")
}

func (d *conformanceDevice) draftState(t *testing.T, id string) conformanceResponse {
	t.Helper()
	return d.do(t, http.MethodGet, "/v1/drafts/"+id, nil)
}

func (d *conformanceDevice) waitDraftState(t *testing.T, id, state string) clientapi.DraftState {
	t.Helper()
	var current clientapi.DraftState
	waitForTenant(t, 60*time.Second, "draft "+id+" "+state, func() bool {
		response := d.draftState(t, id)
		if response.Status != http.StatusOK {
			return false
		}
		current = decoded(t, clientapi.DecodeDraftStateV1, response)
		return current.State == state
	})
	return current
}

// scheduleJob schedules a job of the device's account.
func (d *conformanceDevice) scheduleJob(t *testing.T, id, kind string, due time.Time, payload any) string {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return d.mutate(t, clientapi.OperationVariant{Kind: "schedule_job", JobID: id, JobKind: kind, DueAt: due.UTC().Truncate(time.Second).Format(time.RFC3339), JobPayload: raw})
}

// jobs are the device account's jobs of kind.
func (d *conformanceDevice) jobs(t *testing.T, kind string) []clientapi.ScheduledJob {
	t.Helper()
	request := encoded(t, clientapi.EncodeScheduledJobsReadRequestV1, clientapi.ScheduledJobsReadRequest{LogicalMailboxID: d.logical, JobKind: kind})
	return decoded(t, clientapi.DecodeScheduledJobsResultV1, d.expect(t, http.StatusOK, http.MethodPost, "/v1/scheduled-jobs/read", request)).Jobs
}

func (d *conformanceDevice) job(t *testing.T, kind, id string) (clientapi.ScheduledJob, bool) {
	t.Helper()
	for _, job := range d.jobs(t, kind) {
		if job.ID == id {
			return job, true
		}
	}
	return clientapi.ScheduledJob{}, false
}

// uploadDraft sends raw as a draft upload in chunks and returns its digest.
func (d *conformanceDevice) uploadDraft(t *testing.T, raw []byte) [32]byte {
	t.Helper()
	digest := sha256.Sum256(raw)
	const chunk = 512 << 10
	for offset := 0; offset < len(raw); offset += chunk {
		end := min(offset+chunk, len(raw))
		request := encoded(t, clientapi.EncodeDraftUploadChunkV1, clientapi.DraftUploadChunk{Digest: digest, TotalBytes: uint32(len(raw)), Offset: uint32(offset), Chunk: raw[offset:end]})
		status := decoded(t, clientapi.DecodeDraftUploadStatusV1, d.expect(t, http.StatusOK, http.MethodPost, "/v1/draft-uploads/chunk", request))
		if status.ReceivedBytes != uint32(end) {
			t.Fatalf("upload received %d after chunk ending %d", status.ReceivedBytes, end)
		}
	}
	return digest
}

// saveReferencedDraft uploads raw and saves it by digest.
func (d *conformanceDevice) saveReferencedDraft(t *testing.T, id string, raw []byte) clientapi.DraftState {
	t.Helper()
	digest := d.uploadDraft(t, raw)
	if state := d.mutate(t, clientapi.OperationVariant{Kind: "save_draft", DraftID: id, ExpectedRevision: "0", RFC5322Digest: digest[:], RFC5322Bytes: uint32(len(raw))}); state != "applied" {
		t.Fatalf("referenced save_draft = %s", state)
	}
	waitFakeMessage(t, d.server, "Drafts", "<"+id+"@conformance.test>")
	return d.waitDraftState(t, id, "appended")
}

// scheduleHeldSend schedules a far-off send of a saved draft: the job holds
// the draft.
func (d *conformanceDevice) scheduleHeldSend(t *testing.T, draftID, subject string) string {
	t.Helper()
	jobID := conformanceUnique("held-send")
	if state := d.scheduleJob(t, jobID, "scheduled_send", time.Now().Add(72*time.Hour), map[string]any{"draft_id": draftID, "to": []string{"Grace"}, "subject": subject}); state != "applied" {
		t.Fatalf("schedule held send = %s", state)
	}
	return jobID
}

// calendarCall posts a node-calendar request family.
func (d *conformanceDevice) calendarCall(t *testing.T, path, wire string) conformanceResponse {
	t.Helper()
	return d.do(t, http.MethodPost, path, []byte(wire))
}

// calendarKind is a node-calendar answer's kind, requiring status.
func calendarKind(t *testing.T, response conformanceResponse, status int) string {
	t.Helper()
	if response.Status != status {
		t.Fatalf("calendar answer = %d %s; want %d", response.Status, response.Body, status)
	}
	return response.kind()
}

// pathSegment is a message ID as the legacy message route carries it.
func pathSegment(id string) string { return base64.RawURLEncoding.EncodeToString([]byte(id)) }

// attachmentOf is the seeded attachment message's attachment, from the
// account snapshot.
func (d *conformanceDevice) attachmentOf(t *testing.T) (clientapi.Message, clientapi.Attachment) {
	t.Helper()
	message := d.message(t, "Conformance attachment")
	for _, attachment := range message.Attachments {
		if attachment.Filename == "report.txt" {
			return message, attachment
		}
	}
	t.Fatalf("the attachment message lists %+v", message.Attachments)
	return clientapi.Message{}, clientapi.Attachment{}
}

var conformanceCases = []conformanceCase{
	// ——— Status, capabilities, trust ———
	{Route: "/v1/status", Method: http.MethodGet, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		response := d.expect(t, http.StatusOK, http.MethodGet, "/v1/status", nil)
		status := decoded(t, clientapi.DecodeStatusResultV1, response)
		if response.kind() != "node-sync.status-result.v1" || status.State != "ready" || status.ProviderIdentity != d.user {
			t.Fatalf("status = %s", response.Body)
		}
		// Account trust: the head genesis left (the owner and the Node, one v2 state).
		if status.TrustHead == nil || status.TrustHead.Epoch != "1" || status.TrustHead.Revision != "1" {
			t.Fatalf("status trust head = %+v", status.TrustHead)
		}
		// Central link: none until a member turns it on.
		if status.CentralLink != nil {
			t.Fatalf("status reports a Central link before Turn On: %s", status.CentralLink)
		}
		roles := map[string]bool{}
		for _, assignment := range status.Assignments {
			if assignment.LogicalMailboxID != nil && *assignment.LogicalMailboxID == d.logical {
				roles[assignment.Role] = true
			}
		}
		for _, role := range []string{"inbox", "sent", "drafts", "trash", "archive"} {
			if !roles[role] {
				t.Fatalf("status assignments lack %s: %s", role, response.Body)
			}
		}
	}},
	{Route: "/v1/status", Method: http.MethodGet, Capability: clientapi.HostedCapability, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		features := decoded(t, clientapi.DecodeNodeCapabilitiesV1, d.expect(t, http.StatusOK, http.MethodGet, "/v1/capabilities", nil)).Features
		listed := slices.Contains(features, clientapi.HostedCapability)
		status := decoded(t, clientapi.DecodeStatusResultV1, d.expect(t, http.StatusOK, http.MethodGet, "/v1/status", nil))
		hosting, hosted := n.(conformanceHosting)
		// hosted.v1 is listed exactly when status carries "hosted": a hosted
		// (multi) tenant, never a self-hosted Node.
		if listed != hosted || (status.Hosted != nil) != hosted {
			t.Fatalf("hosted.v1 listed %t, status hosted %+v, on a %s node", listed, status.Hosted, n.Name())
		}
		if !hosted {
			return
		}
		if status.Hosted.State != tenant.Active {
			t.Fatalf("hosted state = %+v", status.Hosted)
		}
		// Paused: status says so and scheduling refuses before anything is
		// recorded; reads and cancel still serve. Resumed: scheduling works.
		hosting.SetLifecycle(t, "pause")
		t.Cleanup(func() { hosting.SetLifecycle(t, "resume") })
		waitForTenant(t, 30*time.Second, "status paused", func() bool {
			status := decoded(t, clientapi.DecodeStatusResultV1, d.expect(t, http.StatusOK, http.MethodGet, "/v1/status", nil))
			return status.Hosted != nil && status.Hosted.State == tenant.Paused
		})
		draft := conformanceUnique("hosted-draft")
		d.saveDraft(t, draft, "Hosted pause")
		jobID := conformanceUnique("hosted-job")
		raw, _ := json.Marshal(map[string]any{"draft_id": draft, "to": []string{"Grace"}, "subject": "Hosted pause"})
		response, _ := d.sendOperation(t, clientapi.OperationVariant{Kind: "schedule_job", JobID: jobID, JobKind: "scheduled_send", DueAt: time.Now().Add(72 * time.Hour).UTC().Truncate(time.Second).Format(time.RFC3339), JobPayload: raw})
		expectProblem(t, response, http.StatusServiceUnavailable, clientapi.ProblemUnavailable, clientapi.ReasonHostedPaused)
		if _, found := d.job(t, "scheduled_send", jobID); found {
			t.Fatal("a refused schedule_job was recorded")
		}
		hosting.SetLifecycle(t, "resume")
		waitForTenant(t, 30*time.Second, "status active", func() bool {
			status := decoded(t, clientapi.DecodeStatusResultV1, d.expect(t, http.StatusOK, http.MethodGet, "/v1/status", nil))
			return status.Hosted != nil && status.Hosted.State == tenant.Active
		})
		if state := d.scheduleJob(t, jobID, "scheduled_send", time.Now().Add(72*time.Hour), map[string]any{"draft_id": draft, "to": []string{"Grace"}, "subject": "Hosted pause"}); state != "applied" {
			t.Fatalf("schedule_job after resume = %s", state)
		}
		if state := d.mutate(t, clientapi.OperationVariant{Kind: "cancel_scheduled_job", JobID: jobID}); state != "applied" {
			t.Fatalf("cancel = %s", state)
		}
	}},
	// The version handshake on both modes: every answer names the Node's level, a request that names no client is
	// below every minimum (426), a malformed one is invalid (400), and an Apple app at the Node's level is served.
	// At level 1 every minimum is 1; the per-class N-1 window is handshake-v1's (protocol/handshake).
	{Route: "/v1/status", Method: http.MethodGet, Capability: "handshake", Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		nodeValue := handshake.NodeValue(handshake.Level)
		answered := d.expect(t, http.StatusOK, http.MethodGet, "/v1/status", nil)
		if got := answered.Header.Get(handshake.NodeHeader); got != nodeValue {
			t.Fatalf("Plainpost-Node = %q", got)
		}
		refused := d.expect(t, http.StatusUpgradeRequired, http.MethodGet, "/v1/status", nil, handshake.ClientHeader, conformanceOmitHeader)
		problem, err := clientapi.DecodeProblemV1(refused.Body)
		if err != nil || problem.Reason != clientapi.ReasonClientUpdateRequired || problem.MinimumProtocol != 1 || refused.Header.Get(handshake.NodeHeader) == "" {
			t.Fatalf("no client header = %s %v", refused.Body, err)
		}
		malformed := d.expect(t, http.StatusBadRequest, http.MethodGet, "/v1/status", nil, handshake.ClientHeader, "ios 1.0 protocol=1")
		if problem, err := clientapi.DecodeProblemV1(malformed.Body); err != nil || problem.Reason != "" {
			t.Fatalf("malformed client header = %s %v", malformed.Body, err)
		}
		// An Apple app at the Node's level is served in either mode.
		d.expect(t, http.StatusOK, http.MethodGet, "/v1/status", nil, handshake.ClientHeader, "ios/9.9 "+nodeValue)
	}},
	{Route: "/v1/capabilities", Method: http.MethodGet, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		response := d.expect(t, http.StatusOK, http.MethodGet, "/v1/capabilities", nil)
		features := decoded(t, clientapi.DecodeNodeCapabilitiesV1, response).Features
		for _, feature := range nodeFeatures(conformanceMode(n)) {
			if !slices.Contains(features, feature) {
				t.Fatalf("capabilities %v lack %s", features, feature)
			}
		}
		for _, feature := range []string{"account_trust.v1", "central_link.v1", "recovery_key.v1"} {
			if !slices.Contains(features, feature) {
				t.Fatalf("capabilities %v lack %s", features, feature)
			}
		}
		if conformanceMode(n) == tenant.Single && slices.Contains(features, clientapi.HostedCapability) {
			t.Fatalf("a self-hosted Node lists %s", clientapi.HostedCapability)
		}
	}},

	// ——— Legacy reads ———
	{Route: "/v1/snapshot", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		response := d.expect(t, http.StatusOK, http.MethodPost, "/v1/snapshot", encoded(t, clientapi.EncodeSnapshotRequestV1, clientapi.SnapshotRequest{Limit: 200}))
		page := decoded(t, clientapi.DecodeSnapshotPageV1, response)
		subjects := map[string]bool{}
		for _, message := range page.Messages {
			subjects[message.Subject] = true
		}
		// The legacy snapshot projects the primary account: the device's.
		for _, subject := range append([]string{"Conformance attachment"}, conformanceSubjects...) {
			if !subjects[subject] {
				t.Fatalf("legacy snapshot lacks %q: %v", subject, subjects)
			}
		}
	}},
	{Route: "/v1/deltas", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		head := decoded(t, clientapi.DecodeDeltaPageV1, d.expect(t, http.StatusOK, http.MethodPost, "/v1/deltas", encoded(t, clientapi.EncodeDeltaRequestV1, clientapi.DeltaRequest{Limit: 200})))
		delivered := d.deliver(t, conformanceUnique("legacy-delta"), "Ada <ada@example.test>", conformanceUnique("Legacy delta"))
		page := decoded(t, clientapi.DecodeDeltaPageV1, d.expect(t, http.StatusOK, http.MethodPost, "/v1/deltas", encoded(t, clientapi.EncodeDeltaRequestV1, clientapi.DeltaRequest{After: head.NextCursor, Limit: 200})))
		for _, change := range page.Changes {
			if change.Kind == "upsert" && change.MessageID != nil && *change.MessageID == delivered.ID {
				return
			}
		}
		t.Fatalf("legacy deltas after delivery = %+v; want an upsert of %s", page.Changes, delivered.ID)
	}},
	{Route: "/v1/search", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		want := d.message(t, "Conformance hello")
		var page clientapi.SearchPage
		waitForTenant(t, 30*time.Second, "search hit", func() bool {
			// Every mail account (an empty scope); search v2 is the only search.
			response := d.expect(t, http.StatusOK, http.MethodPost, "/v1/search", encoded(t, clientapi.EncodeSearchRequestV2, clientapi.SearchRequest{Limit: 50, Query: "hello", LogicalMailboxIDs: []identity.LogicalMailboxID{}}))
			var err error
			if page, _, err = clientapi.DecodeSearchPageV2(response.Body); err != nil {
				t.Fatalf("decode v2 page %s: %v", response.Body, err)
			}
			return slices.ContainsFunc(page.Messages, func(message clientapi.Message) bool { return message.ID == want.ID })
		})
		// Search v1 is no longer served.
		expectProblem(t, d.do(t, http.MethodPost, "/v1/search", []byte(`{"after":"","kind":"node-sync.search-request.v1","limit":1,"logicalMailboxIDs":[],"query":"hello"}`)), http.StatusBadRequest, clientapi.ProblemInvalidRequest, "")
		for _, message := range page.Messages {
			if !strings.Contains(strings.ToLower(message.Subject), "hello") && (message.TextBody.Value == nil || !strings.Contains(strings.ToLower(*message.TextBody.Value), "hello")) {
				t.Fatalf("search for hello returned %q", message.Subject)
			}
		}
	}},
	// search_settings.v1. The single node keeps the self-host default (on),
	// the multi node the hosted one (off): what a device reads and what the
	// index finds inside messages follow it.
	{Route: "/v1/search/settings", Method: http.MethodGet, Capability: clientapi.SearchSettingsCapability, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		want := conformanceMode(n) == tenant.Single
		settings := d.waitSearchSettled(t)
		state, found := searchAccountState(settings, d.logical)
		if settings.BodyIndex != want || !found || state.Override != clientapi.SearchOverrideInherit || state.BodyIndex != want {
			t.Fatalf("search settings = %+v; want body index %t inherited by the device's account", settings, want)
		}
		// The word is only in the invitation's body.
		if got := d.searchFindsInBody(t); got != want {
			t.Fatalf("body index %t, but a body-only word found the message: %t", want, got)
		}
		expectProblem(t, d.do(t, http.MethodGet, "/v1/search/settings", []byte(`{}`)), http.StatusBadRequest, clientapi.ProblemInvalidRequest, "")
	}},
	{Route: "/v1/search/settings", Method: http.MethodPut, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		var neighbours []*conformanceDevice
		var neighbourSettings []clientapi.SearchSettingsResult
		if hood, ok := n.(conformanceNeighbourhood); ok {
			neighbours = hood.Neighbours()
			for _, neighbour := range neighbours {
				neighbourSettings = append(neighbourSettings, neighbour.searchSettings(t))
			}
		}
		var neighbourScopes []map[int16]int
		scoped, hasScopes := n.(conformanceScopeCounts)
		if hasScopes {
			neighbourScopes = scoped.NeighbourScopeCounts(t)
		}
		before := d.waitSearchSettled(t)
		original, found := searchAccountState(before, d.logical)
		if !found {
			t.Fatalf("search settings %+v lack the device's account", before)
		}
		// Flip the device's account against the default.
		override := clientapi.SearchOverrideOff
		if !original.BodyIndex {
			override = clientapi.SearchOverrideOn
		}
		update := clientapi.SearchSettingsUpdateRequest{BodyIndex: before.BodyIndex, Accounts: []clientapi.SearchAccountOverride{{LogicalMailboxID: d.logical, Override: override}}}
		answered := decoded(t, clientapi.DecodeSearchSettingsV1, d.expect(t, http.StatusOK, http.MethodPut, "/v1/search/settings", encoded(t, clientapi.EncodeSearchSettingsUpdateV1, update)))
		state, _ := searchAccountState(answered, d.logical)
		if answered.BodyIndex != before.BodyIndex || state.Override != override || state.BodyIndex == original.BodyIndex || !state.Rebuilding {
			t.Fatalf("PUT %+v answered %+v; want the account flipped and rebuilding", update, answered)
		}
		flipped := d.waitSearchSettled(t)
		if state, _ := searchAccountState(flipped, d.logical); state.Override != override || state.BodyIndex == original.BodyIndex {
			t.Fatalf("after the rebuild the settings are %+v", flipped)
		}
		if got := d.searchFindsInBody(t); got == original.BodyIndex {
			t.Fatalf("body index turned %t, but a body-only word found the message: %t", !original.BodyIndex, got)
		}
		// A mail account the device's account doesn't have, an unsorted or
		// repeated list, or an unknown override is refused, and changes
		// nothing.
		unknown := encoded(t, clientapi.EncodeSearchSettingsUpdateV1, clientapi.SearchSettingsUpdateRequest{BodyIndex: !before.BodyIndex, Accounts: []clientapi.SearchAccountOverride{{LogicalMailboxID: newConformanceLogical(t), Override: clientapi.SearchOverrideOn}}})
		expectProblem(t, d.do(t, http.MethodPut, "/v1/search/settings", unknown), http.StatusBadRequest, clientapi.ProblemInvalidRequest, "")
		logical := logicalText(d.logical)
		for _, body := range []string{
			`{"accounts":[{"logicalMailboxID":"` + logical + `","override":"on"},{"logicalMailboxID":"` + logical + `","override":"off"}],"bodyIndex":true,"kind":"node-sync.search-settings-update.v1"}`,
			`{"accounts":[{"logicalMailboxID":"` + logical + `","override":"sometimes"}],"bodyIndex":true,"kind":"node-sync.search-settings-update.v1"}`,
		} {
			expectProblem(t, d.do(t, http.MethodPut, "/v1/search/settings", []byte(body)), http.StatusBadRequest, clientapi.ProblemInvalidRequest, "")
		}
		if after := d.searchSettings(t); !slices.Equal(after.Accounts, flipped.Accounts) || after.BodyIndex != flipped.BodyIndex {
			t.Fatalf("refused updates changed the settings: %+v → %+v", flipped, after)
		}
		// Back to the account's original override: the body index follows.
		restore := clientapi.SearchSettingsUpdateRequest{BodyIndex: before.BodyIndex, Accounts: []clientapi.SearchAccountOverride{{LogicalMailboxID: d.logical, Override: original.Override}}}
		d.expect(t, http.StatusOK, http.MethodPut, "/v1/search/settings", encoded(t, clientapi.EncodeSearchSettingsUpdateV1, restore))
		restored := d.waitSearchSettled(t)
		if !slices.Equal(restored.Accounts, before.Accounts) || restored.BodyIndex != before.BodyIndex {
			t.Fatalf("restored settings %+v; want %+v", restored, before)
		}
		if got := d.searchFindsInBody(t); got != original.BodyIndex {
			t.Fatalf("body index back to %t, but a body-only word found the message: %t", original.BodyIndex, got)
		}
		// Other tenants' settings never moved.
		for index, neighbour := range neighbours {
			if after := neighbour.searchSettings(t); !slices.Equal(after.Accounts, neighbourSettings[index].Accounts) || after.BodyIndex != neighbourSettings[index].BodyIndex {
				t.Fatalf("neighbour %s settings %+v → %+v", neighbour.name, neighbourSettings[index], after)
			}
		}
		// Nor did the rows they hold: the same search_scope counts.
		if hasScopes {
			after := scoped.NeighbourScopeCounts(t)
			for index := range after {
				if !maps.Equal(after[index], neighbourScopes[index]) {
					t.Fatalf("neighbour %s search_scope counts %v → %v", neighbours[index].name, neighbourScopes[index], after[index])
				}
			}
		}
	}},
	// provider_search.v1: search v2 with the device's mail account's body
	// index off (the multi node's default; the single node turns it off).
	// The word is only in the invitation's body, so only the provider finds
	// it; bodySearched follows whether the provider answered.
	{Route: "/v1/search", Method: http.MethodPost, Capability: clientapi.ProviderSearchCapability, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		watch := watchNeighbourSearches(t, n)
		restore := d.setSearchOverride(t, clientapi.SearchOverrideOff)
		defer restore()
		if d.searchFindsInBody(t) {
			t.Fatal("the headers-only index found a body-only word")
		}
		literals := len(n.Provider().SearchLiterals())
		page, bodySearched := d.searchV2(t, "invited", 50, "")
		if !bodySearched || !searchHasSubject(page, "Conformance invitation") {
			t.Fatalf("v2 search for a body word = %d messages, bodySearched %t; want the invitation from the provider, bodySearched", len(page.Messages), bodySearched)
		}
		if got := n.Provider().SearchLiterals()[literals:]; !slices.Contains(got, "invited") {
			t.Fatalf("provider search literals %q; want the query, as one literal", got)
		}
		// A query without words and a control character never reach the
		// provider.
		literals = len(n.Provider().SearchLiterals())
		if page, bodySearched := d.searchV2(t, "*", 50, ""); !bodySearched || len(page.Messages) != 0 {
			t.Fatalf("v2 search for * = %d messages, bodySearched %t", len(page.Messages), bodySearched)
		}
		expectProblem(t, d.do(t, http.MethodPost, "/v1/search", []byte(`{"after":"","kind":"node-sync.search-request.v2","limit":1,"logicalMailboxIDs":[],"query":"a\nb"}`)), http.StatusBadRequest, clientapi.ProblemInvalidRequest, "")
		if got := n.Provider().SearchLiterals()[literals:]; len(got) != 0 {
			t.Fatalf("provider asked %q for a query without words or a refused query", got)
		}
		// A query the provider layer refuses before sending anything (U+2028,
		// which the API admits): header hits still answer, bodySearched
		// false. (Taking the fake provider down here would disturb the
		// sync of later cases.)
		literals = len(n.Provider().SearchLiterals())
		page, bodySearched = d.searchV2(t, "invitation\u2028", 50, "")
		if bodySearched || !searchHasSubject(page, "Conformance invitation") {
			t.Fatalf("v2 search the provider refused = %d messages, bodySearched %t; want the subject hit, bodySearched false", len(page.Messages), bodySearched)
		}
		if got := n.Provider().SearchLiterals()[literals:]; len(got) != 0 {
			t.Fatalf("provider received %q for a refused query", got)
		}
		watch.check(t)
	}},
	// search_settings.v1 with search v2: the device's mail account's body
	// index on (the single node's default; the multi node turns it on), so
	// the index answers the body word, bodySearched is true and the provider
	// is never asked.
	{Route: "/v1/search", Method: http.MethodPost, Capability: clientapi.SearchSettingsCapability, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		watch := watchNeighbourSearches(t, n)
		restore := d.setSearchOverride(t, clientapi.SearchOverrideOn)
		defer restore()
		literals := len(n.Provider().SearchLiterals())
		page, bodySearched := d.searchV2(t, "invited", 50, "")
		if !bodySearched || !searchHasSubject(page, "Conformance invitation") {
			t.Fatalf("v2 search with the index on = %d messages, bodySearched %t", len(page.Messages), bodySearched)
		}
		// With every account on, even a query the provider would refuse is
		// fully searched: the provider isn't asked.
		if page, bodySearched := d.searchV2(t, "invitation\u2028", 50, ""); !bodySearched || !searchHasSubject(page, "Conformance invitation") {
			t.Fatalf("v2 search with the index on = %d messages, bodySearched %t", len(page.Messages), bodySearched)
		}
		// Pages of one never repeat a message.
		seen := map[string]bool{}
		cursor := ""
		for range 20 {
			page, bodySearched := d.searchV2(t, "conformance", 1, cursor)
			if !bodySearched || len(page.Messages) > 1 {
				t.Fatalf("paged v2 search = %+v, bodySearched %t", page, bodySearched)
			}
			for _, message := range page.Messages {
				if seen[message.ID] {
					t.Fatalf("paged v2 search repeats %s", message.ID)
				}
				seen[message.ID] = true
			}
			if cursor = page.NextCursor; cursor == "" {
				break
			}
		}
		if cursor != "" || len(seen) < 2 {
			t.Fatalf("paged v2 search found %d messages, cursor left %t", len(seen), cursor != "")
		}
		if got := n.Provider().SearchLiterals()[literals:]; len(got) != 0 {
			t.Fatalf("provider asked %q with the index on", got)
		}
		watch.check(t)
	}},
	{Route: "/v1/messages/{messageID}", Method: http.MethodGet, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		want := d.message(t, "Conformance hello")
		response := d.expect(t, http.StatusOK, http.MethodGet, "/v1/messages/"+pathSegment(want.ID), nil)
		result := decoded(t, clientapi.DecodeMessageResultV1, response)
		if result.Message.ID != want.ID || result.Message.TextBody.Value == nil || !strings.Contains(*result.Message.TextBody.Value, "Hello from") {
			t.Fatalf("message = %s", response.Body)
		}
		expectProblem(t, d.do(t, http.MethodGet, "/v1/messages/"+pathSegment("no-such-message"), nil), http.StatusNotFound, clientapi.ProblemConflict, "")
	}},
	{Route: "/v1/attachments/{attachmentID}", Method: http.MethodGet, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		_, attachment := d.attachmentOf(t)
		response := d.expect(t, http.StatusOK, http.MethodGet, "/v1/attachments/"+attachment.ID, nil)
		if string(response.Body) != conformanceAttachmentBytes {
			t.Fatalf("attachment bytes = %q", response.Body)
		}
	}},

	// ——— Mutations ———
	{Route: "/v1/mutations", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		read, flag, archive, move := d.message(t, "Conformance read"), d.message(t, "Conformance flag"), d.message(t, "Conformance archive"), d.message(t, "Conformance move")
		if state := d.mutate(t, clientapi.OperationVariant{Kind: "set_read", MessageIDs: []string{read.ID}, Read: boolPointer(true)}); state != "applied" {
			t.Fatalf("set_read = %s", state)
		}
		waitFakeFlag(t, d.server, "INBOX", "Conformance read", `\Seen`)
		if state := d.mutate(t, clientapi.OperationVariant{Kind: "set_flagged", MessageIDs: []string{flag.ID}, Flagged: boolPointer(true)}); state != "applied" {
			t.Fatalf("set_flagged = %s", state)
		}
		waitFakeFlag(t, d.server, "INBOX", "Conformance flag", `\Flagged`)
		if state := d.mutate(t, clientapi.OperationVariant{Kind: "archive", MessageIDs: []string{archive.ID}}); state != "applied" {
			t.Fatalf("archive = %s", state)
		}
		waitFakeMessage(t, d.server, "Archive", "Subject: Conformance archive")
		if state := d.mutate(t, clientapi.OperationVariant{Kind: "move", MessageIDs: []string{move.ID}, DestinationMailboxPath: "Junk"}); state != "applied" {
			t.Fatalf("move = %s", state)
		}
		waitFakeMessage(t, d.server, "Junk", "Subject: Conformance move")
		for _, gone := range []string{"Conformance archive", "Conformance move"} {
			if fakeHas(d.server, "INBOX", "Subject: "+gone) {
				t.Fatalf("%s is still in the provider's Inbox", gone)
			}
		}
	}},
	{Route: "/v1/drafts/{draftID}", Method: http.MethodGet, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		id := conformanceUnique("draft")
		expectProblem(t, d.draftState(t, id), http.StatusNotFound, clientapi.ProblemConflict, "")
		state := d.saveDraft(t, id, "Conformance draft")
		if state.DraftID != id || state.Revision == "" {
			t.Fatalf("draft state = %+v", state)
		}
		// Send it: the provider accepts the exact draft and the Drafts copy goes.
		if result := d.mutate(t, clientapi.OperationVariant{Kind: "send", DraftID: id, ExpectedRevision: state.Revision}); result != "applied" {
			t.Fatalf("send = %s", result)
		}
		waitForTenant(t, 60*time.Second, "the draft's submission", func() bool {
			return slices.ContainsFunc(d.server.Submissions(), func(submission providertest.Submission) bool {
				return bytes.Contains(submission.Message, []byte("<"+id+"@conformance.test>"))
			})
		})
	}},
	{Route: "/v1/mutations", Method: http.MethodPost, Capability: "sending_limits", Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		id := conformanceUnique("crowd")
		var to []string
		for index := 0; index < 101; index++ {
			to = append(to, fmt.Sprintf("<crowd%d@example.test>", index))
		}
		raw := []byte(fmt.Sprintf("Message-ID: <%s@conformance.test>\r\nFrom: %s\r\nTo: %s\r\nSubject: Conformance crowd\r\nDate: Mon, 26 Oct 2026 09:00:00 +0000\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nCrowd.\r\n", id, d.user, strings.Join(to, ", ")))
		if state := d.mutate(t, clientapi.OperationVariant{Kind: "save_draft", DraftID: id, ExpectedRevision: "0", RFC5322: raw, RFC5322Bytes: uint32(len(raw))}); state != "applied" {
			t.Fatalf("save_draft = %s", state)
		}
		waitFakeMessage(t, d.server, "Drafts", "<"+id+"@conformance.test>")
		saved := d.waitDraftState(t, id, "appended")
		response, _ := d.sendOperation(t, clientapi.OperationVariant{Kind: "send", DraftID: id, ExpectedRevision: saved.Revision})
		if conformanceMode(n) == tenant.Multi {
			expectProblem(t, response, http.StatusConflict, clientapi.ProblemConflict, clientapi.ReasonSendingLimitReached)
			if after := decoded(t, clientapi.DecodeDraftStateV1, d.draftState(t, id)); after.Revision != saved.Revision || after.State != "appended" {
				t.Fatalf("a refused send changed the draft: %+v, was %+v", after, saved)
			}
			return
		}
		// Limits are off on a single-mode Node.
		if response.Status != http.StatusOK {
			t.Fatalf("send = %d %s", response.Status, response.Body)
		}
		if state := decoded(t, clientapi.DecodeMutationResultV1, response).State; state != "applied" && state != "pending" && state != "recorded" {
			t.Fatalf("send = %s; want it accepted", state)
		}
	}},
	{Route: "/v1/mutations", Method: http.MethodPost, Capability: "scheduled_send.v1", Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		id := conformanceUnique("scheduled")
		d.saveDraft(t, id, "Conformance scheduled send")
		jobID := conformanceUnique("send-job")
		if state := d.scheduleJob(t, jobID, "scheduled_send", time.Now().Add(3*time.Second), map[string]any{"draft_id": id, "to": []string{"Grace"}, "subject": "Conformance scheduled send"}); state != "applied" {
			t.Fatalf("schedule send = %s", state)
		}
		waitForTenant(t, 60*time.Second, "the scheduled send", func() bool {
			return slices.ContainsFunc(d.server.Submissions(), func(submission providertest.Submission) bool {
				return bytes.Contains(submission.Message, []byte("<"+id+"@conformance.test>"))
			})
		})
		waitForTenant(t, 30*time.Second, "the send job done", func() bool {
			job, found := d.job(t, "scheduled_send", jobID)
			return found && job.State == "done"
		})
	}},
	{Route: "/v1/mutations", Method: http.MethodPost, Capability: "snooze.v1", Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		message := d.message(t, "Conformance snooze")
		rfcID := "<" + d.name + "-4@conformance.test>"
		jobID := conformanceUnique("snooze")
		scheduled := time.Now()
		// Due after both polls below could run to their limits (60 s + 30 s),
		// so a slow move under -race doesn't reach the due time first.
		due := scheduled.Add(120 * time.Second)
		if state := d.scheduleJob(t, jobID, "snooze_return", due, map[string]any{"message_id": message.ID, "subject": "Conformance snooze", "sender": "Ada"}); state != "applied" {
			t.Fatalf("snooze = %s", state)
		}
		// The first snooze creates the account's Snoozed folder (on the folder
		// worker's next pass, up to 30 s) and moves the conversation into it
		// once the new folder has synced; a device's provider sync request
		// brings that first sync forward.
		const folder = "Plainpost/Snoozed"
		pollFor(t, 60*time.Second, time.Second, "the snoozed message in the provider's Snoozed folder", func() bool {
			d.providerSync(t)
			return fakeHas(d.server, folder, "Subject: Conformance snooze") && !fakeHas(d.server, "INBOX", "Subject: Conformance snooze")
		})
		t.Logf("snoozed into %s after %s", folder, time.Since(scheduled).Round(time.Second))
		// Primary path, before it is due: the projection shows the folder copy
		// (generic IMAP gives a moved message a new Node ID; it is found by
		// its Message-ID) and no Inbox copy. Without CONDSTORE the Inbox's
		// removal is found on a reconcile pass, which a device's provider sync
		// asks for (the fake's IDLE reports EXISTS, never EXPUNGE).
		pollFor(t, 30*time.Second, time.Second, "the projection's Snoozed copy", func() bool {
			d.providerSync(t)
			var ids []string
			for _, current := range d.snapshot(t, d.logical) {
				if current.Subject == "Conformance snooze" {
					ids = append(ids, current.ID)
				}
			}
			if len(ids) != 1 {
				return false
			}
			mirror := encoded(t, clientapi.EncodeMirrorCoordinatesRequestV1, clientapi.MirrorCoordinatesRequest{MessageIDs: ids})
			result := decoded(t, clientapi.DecodeMirrorCoordinatesResultV1, d.expect(t, http.StatusOK, http.MethodPost, "/v1/mail/mirror/coordinates", mirror))
			return len(result.Records) == 1 && result.Records[0].RFCMessageID != nil && *result.Records[0].RFCMessageID == rfcID &&
				len(result.Records[0].Memberships) == 1 && result.Records[0].Memberships[0].MailboxPath == folder
		})
		if time.Now().After(due) {
			t.Fatalf("the projection showed the snoozed copy only after the snooze was due (%s)", time.Since(scheduled).Round(time.Second))
		}
		// Due: the return runs in three steps (mark the newest copy unread,
		// queue the moves back, finish), each a scheduler retry on the
		// generic backoff (30 s, then 60 s): it ends about 90 s after the due
		// time, the job showing the retry's user copy meanwhile. It ends with
		// the conversation unread in the Inbox and the job done.
		pollFor(t, time.Until(due)+200*time.Second, time.Second, "the snooze returned to the Inbox and its job done", func() bool {
			job, found := d.job(t, "snooze_return", jobID)
			return fakeHas(d.server, "INBOX", "Subject: Conformance snooze") && !fakeHas(d.server, folder, "Subject: Conformance snooze") && found && job.State == "done"
		})
		t.Logf("returned and done %s after it was due", time.Since(due).Round(time.Second))
		if flags, _ := fakeFlags(d.server, "INBOX", "Conformance snooze"); slices.Contains(flags, `\Seen`) {
			t.Fatalf("returned conversation is read: %v", flags)
		}
		moves := 0
		for _, command := range d.server.Commands() {
			if strings.HasPrefix(command, "UID MOVE ") && strings.HasSuffix(command, `"INBOX"`) {
				moves++
			}
		}
		if moves != 1 {
			t.Fatalf("the return moved %d times to the Inbox; want one move back", moves)
		}
	}},
	{Route: "/v1/mutations", Method: http.MethodPost, Capability: "follow_up.v1", Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		id := conformanceUnique("follow")
		state := d.saveDraft(t, id, "Conformance follow-up")
		if result := d.mutate(t, clientapi.OperationVariant{Kind: "send", DraftID: id, ExpectedRevision: state.Revision}); result != "applied" {
			t.Fatalf("send = %s", result)
		}
		followUp := conformanceUnique("fu")
		if result := d.scheduleJob(t, followUp, "follow_up", time.Now().Add(3*time.Second), map[string]any{"follow_up_id": followUp, "draft_id": id, "alerts": false, "sent": true, "due": false}); result != "applied" {
			t.Fatalf("follow_up = %s", result)
		}
		// Due with no reply: the Node parks the follow-up as a due job every
		// device lists in Follow-ups.
		waitForTenant(t, 60*time.Second, "the due follow-up", func() bool {
			for _, job := range d.jobs(t, "follow_up") {
				if strings.HasPrefix(job.ID, followUp+".due.") && job.State == "scheduled" && bytes.Contains(job.Payload, []byte(`"due":true`)) {
					return true
				}
			}
			return false
		})
	}},

	// ——— Scheduled jobs, held drafts, draft uploads ———
	{Route: "/v1/scheduled-jobs/read", Method: http.MethodPost, Capability: "scheduler.v1", Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		draft := conformanceUnique("jobs")
		d.saveDraft(t, draft, "Conformance jobs")
		jobID := d.scheduleHeldSend(t, draft, "Conformance jobs")
		job, found := d.job(t, "scheduled_send", jobID)
		if !found || job.State != "scheduled" || job.Kind != "scheduled_send" {
			t.Fatalf("scheduled job = %+v, %t", job, found)
		}
		later := time.Now().Add(96 * time.Hour).UTC().Truncate(time.Second)
		if state := d.mutate(t, clientapi.OperationVariant{Kind: "update_scheduled_job", JobID: jobID, DueAt: later.Format(time.RFC3339)}); state != "applied" {
			t.Fatalf("update = %s", state)
		}
		if job, _ := d.job(t, "scheduled_send", jobID); !job.DueAt.Equal(later) {
			t.Fatalf("updated job due %s; want %s", job.DueAt, later)
		}
		if state := d.mutate(t, clientapi.OperationVariant{Kind: "cancel_scheduled_job", JobID: jobID}); state != "applied" {
			t.Fatalf("cancel = %s", state)
		}
		if job, found := d.job(t, "scheduled_send", jobID); found && job.State != "cancelled" {
			t.Fatalf("cancelled job = %+v", job)
		}
	}},
	// A core bulk intent (#46): one bulk_mail job, due now, naming Node message IDs; the read follows each one.
	{Route: "/v1/bulk-mail-jobs/read", Method: http.MethodPost, Capability: "bulk_mail_intents.v1", Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		tag := conformanceUnique("bulk")
		subject := "Conformance bulk " + tag
		message := d.deliver(t, tag, "Ada <ada@example.test>", subject)
		scheduled := time.Now()
		jobID := conformanceUnique("bk")
		read := encoded(t, clientapi.EncodeBulkMailJobReadRequestV1, clientapi.BulkMailJobReadRequest{LogicalMailboxID: d.logical, JobID: jobID})
		expectProblem(t, d.do(t, http.MethodPost, "/v1/bulk-mail-jobs/read", read), http.StatusNotFound, clientapi.ProblemConflict, "")
		missing := "missing-" + tag
		if state := d.scheduleJob(t, jobID, "bulk_mail", time.Now(), map[string]any{"action": "mark_read", "message_ids": []string{message.ID, missing}}); state != "applied" {
			t.Fatalf("schedule bulk_mail = %s", state)
		}
		var result clientapi.BulkMailJobResult
		// Generous for -race: a run waits on the scheduler tick (5 s) and the bulk worker's background lane.
		pollFor(t, 180*time.Second, time.Second, "the bulk mail job done", func() bool {
			result = decoded(t, clientapi.DecodeBulkMailJobResultV1, d.expect(t, http.StatusOK, http.MethodPost, "/v1/bulk-mail-jobs/read", read))
			return result.State == "done"
		})
		t.Logf("bulk mail job done %s after it was scheduled", time.Since(scheduled).Round(time.Second))
		want := []clientapi.BulkMailMessageOutcome{{MessageID: message.ID, Outcome: "done"}, {MessageID: missing, Outcome: "skipped"}}
		if result.JobID != jobID || !slices.Equal(result.Messages, want) {
			t.Fatalf("bulk mail job = %+v, want %+v", result, want)
		}
		waitFakeFlag(t, d.server, "INBOX", subject, `\Seen`)
	}},
	{Route: "/v1/held-drafts/read", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		id := conformanceUnique("held")
		request := encoded(t, clientapi.EncodeHeldDraftReadRequestV1, clientapi.HeldDraftReadRequest{LogicalMailboxID: d.logical, DraftID: id})
		expectProblem(t, d.do(t, http.MethodPost, "/v1/held-drafts/read", request), http.StatusNotFound, clientapi.ProblemConflict, "")
		state := d.saveDraft(t, id, "Conformance held")
		jobID := d.scheduleHeldSend(t, id, "Conformance held")
		held := decoded(t, clientapi.DecodeHeldDraftV1, d.expect(t, http.StatusOK, http.MethodPost, "/v1/held-drafts/read", request))
		if held.DraftID != id || !bytes.Equal(held.RFC5322, d.draftBytes(id, "Conformance held", 0)) || held.Revision == "" {
			t.Fatalf("held draft = %+v (state %+v)", held, state)
		}
		d.mutate(t, clientapi.OperationVariant{Kind: "cancel_scheduled_job", JobID: jobID})
	}},
	{Route: "/v1/held-drafts/chunk", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		id := conformanceUnique("held-large")
		raw := d.draftBytes(id, "Conformance held large", 200<<10)
		d.saveReferencedDraft(t, id, raw)
		jobID := d.scheduleHeldSend(t, id, "Conformance held large")
		read := encoded(t, clientapi.EncodeHeldDraftReadRequestV1, clientapi.HeldDraftReadRequest{LogicalMailboxID: d.logical, DraftID: id})
		held := decoded(t, clientapi.DecodeHeldDraftV1, d.expect(t, http.StatusOK, http.MethodPost, "/v1/held-drafts/read", read))
		digest := sha256.Sum256(raw)
		if held.RFC5322 != nil || !bytes.Equal(held.RFC5322Digest, digest[:]) || held.RFC5322Bytes != uint32(len(raw)) {
			t.Fatalf("large held draft = %d bytes inline, digest %x, size %d", len(held.RFC5322), held.RFC5322Digest, held.RFC5322Bytes)
		}
		chunk := encoded(t, clientapi.EncodeHeldDraftChunkRequestV1, clientapi.HeldDraftChunkRequest{LogicalMailboxID: d.logical, DraftID: id, Revision: held.Revision, Offset: 0})
		result := decoded(t, clientapi.DecodeHeldDraftChunkV1, d.expect(t, http.StatusOK, http.MethodPost, "/v1/held-drafts/chunk", chunk))
		if result.Offset != 0 || !bytes.Equal(result.Chunk, raw) {
			t.Fatalf("held chunk = %d bytes at %d; want the whole %d-byte draft", len(result.Chunk), result.Offset, len(raw))
		}
		d.mutate(t, clientapi.OperationVariant{Kind: "cancel_scheduled_job", JobID: jobID})
	}},
	{Route: "/v1/draft-uploads/read", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		raw := d.draftBytes(conformanceUnique("upload-read"), "Conformance upload read", 600<<10)
		digest := sha256.Sum256(raw)
		read := encoded(t, clientapi.EncodeDraftUploadReadRequestV1, clientapi.DraftUploadReadRequest{Digest: digest, TotalBytes: uint32(len(raw))})
		if status := decoded(t, clientapi.DecodeDraftUploadStatusV1, d.expect(t, http.StatusOK, http.MethodPost, "/v1/draft-uploads/read", read)); status.ReceivedBytes != 0 {
			t.Fatalf("new upload received %d", status.ReceivedBytes)
		}
		first := encoded(t, clientapi.EncodeDraftUploadChunkV1, clientapi.DraftUploadChunk{Digest: digest, TotalBytes: uint32(len(raw)), Offset: 0, Chunk: raw[:512<<10]})
		d.expect(t, http.StatusOK, http.MethodPost, "/v1/draft-uploads/chunk", first)
		// Resumable: the Node reports the received prefix.
		if status := decoded(t, clientapi.DecodeDraftUploadStatusV1, d.expect(t, http.StatusOK, http.MethodPost, "/v1/draft-uploads/read", read)); status.ReceivedBytes != 512<<10 || status.TotalBytes != uint32(len(raw)) {
			t.Fatalf("partial upload status = %+v", status)
		}
	}},
	{Route: "/v1/draft-uploads/chunk", Method: http.MethodPost, Capability: clientapi.DraftUploadsCapability, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		id := conformanceUnique("uploaded")
		raw := d.draftBytes(id, "Conformance uploaded", 700<<10)
		state := d.saveReferencedDraft(t, id, raw)
		filed := waitFakeMessage(t, d.server, "Drafts", "<"+id+"@conformance.test>")
		if !bytes.Equal(filed.Raw, raw) || state.State != "appended" {
			t.Fatalf("filed draft is %d bytes (state %+v); want the %d uploaded bytes", len(filed.Raw), state, len(raw))
		}
	}},

	// ——— Provider setup (legacy) ———
	{Route: "/v1/providers/google", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		// The refusal comes before the body is decoded (a refused request
		// never reads a code), so any body is refused alike.
		body := []byte(`{"kind":"node-sync.google-provision-request.v1"}`)
		expectGmailOAuthRefused(t, d, http.MethodPost, "/v1/providers/google", body)
	}},
	{Route: "/v1/mailboxes/assignments", Method: http.MethodGet, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		result := decoded(t, clientapi.DecodeMailboxAssignmentsResultV1, d.expect(t, http.StatusOK, http.MethodGet, "/v1/mailboxes/assignments", nil))
		roles := map[string]string{}
		for _, assignment := range result.Assignments {
			if assignment.LogicalMailboxID == nil || *assignment.LogicalMailboxID != d.logical {
				t.Fatalf("assignment of another mailbox: %+v", assignment)
			}
			roles[assignment.Role] = assignment.DisplayName
		}
		if roles["inbox"] == "" || roles["sent"] != "Sent" || roles["drafts"] != "Drafts" || roles["trash"] != "Trash" || roles["archive"] != "Archive" {
			t.Fatalf("assignments = %v", roles)
		}
	}},
	{Route: "/v1/mailboxes/assignments", Method: http.MethodPut, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		current := decoded(t, clientapi.DecodeMailboxAssignmentsResultV1, d.expect(t, http.StatusOK, http.MethodGet, "/v1/mailboxes/assignments", nil))
		var assignments []clientapi.MailboxAssignment
		for _, assignment := range current.Assignments {
			assignments = append(assignments, clientapi.MailboxAssignment{MailboxHandle: assignment.MailboxHandle, LogicalMailboxID: *assignment.LogicalMailboxID})
		}
		body, err := clientapi.EncodeMailboxAssignmentsRequestV1(clientapi.MailboxAssignmentsRequest{Assignments: assignments})
		if err != nil {
			body = []byte(`{"assignments":[],"kind":"node-sync.mailbox-assignments-request.v1"}`)
		}
		// PUT promotes a pending Gmail OAuth credential: refused with Gmail OAuth.
		expectGmailOAuthRefused(t, d, http.MethodPut, "/v1/mailboxes/assignments", body)
	}},
	{Route: "/v1/provider-sync", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		subject := conformanceUnique("Provider sync")
		d.server.Deliver("INBOX", conformanceMessage(conformanceUnique("sync"), "Ada <ada@example.test>", d.user, subject, "Synced."))
		d.providerSync(t)
		// The wake returns after a reconcile pass that began after it: the
		// new mail is in the projection at once.
		if _, found := d.findSubject(t, d.logical, subject); !found {
			t.Fatalf("%q not in the snapshot right after provider sync", subject)
		}
	}},

	// ——— Notification policy ———
	{Route: "/v1/notifications/policy/read", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		logical := d.logical
		global := decoded(t, clientapi.DecodeNotificationPolicyResultV1, d.expect(t, http.StatusOK, http.MethodPost, "/v1/notifications/policy/read", encoded(t, clientapi.EncodeNotificationPolicyReadRequestV1, clientapi.NotificationPolicyReadRequest{})))
		scoped := decoded(t, clientapi.DecodeNotificationPolicyResultV1, d.expect(t, http.StatusOK, http.MethodPost, "/v1/notifications/policy/read", encoded(t, clientapi.EncodeNotificationPolicyReadRequestV1, clientapi.NotificationPolicyReadRequest{LogicalMailboxID: &logical})))
		if global.Mode == "" || scoped.LogicalMailboxID == nil || *scoped.LogicalMailboxID != logical || (!scoped.Override && scoped.Mode != global.Mode) {
			t.Fatalf("policy global %+v, mailbox %+v", global, scoped)
		}
	}},
	{Route: "/v1/notifications/policy", Method: http.MethodPut, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		logical := d.logical
		read := encoded(t, clientapi.EncodeNotificationPolicyReadRequestV1, clientapi.NotificationPolicyReadRequest{LogicalMailboxID: &logical})
		before := decoded(t, clientapi.DecodeNotificationPolicyResultV1, d.expect(t, http.StatusOK, http.MethodPost, "/v1/notifications/policy/read", read))
		mode := clientapi.NotificationPolicySenderSubject
		if before.Mode == mode {
			mode = clientapi.NotificationPolicyGeneric
		}
		update := encoded(t, clientapi.EncodeNotificationPolicyUpdateRequestV1, clientapi.NotificationPolicyUpdateRequest{LogicalMailboxID: &logical, Mode: mode, ExpectedVersion: before.Version, IdempotencyKey: conformanceUnique("policy")})
		updated := decoded(t, clientapi.DecodeNotificationPolicyResultV1, d.expect(t, http.StatusOK, http.MethodPut, "/v1/notifications/policy", update))
		after := decoded(t, clientapi.DecodeNotificationPolicyResultV1, d.expect(t, http.StatusOK, http.MethodPost, "/v1/notifications/policy/read", read))
		if updated.Mode != mode || after.Mode != mode || !after.Override || after.Version <= before.Version {
			t.Fatalf("policy %+v → update %+v → read %+v", before, updated, after)
		}
		// A stale expected version is a conflict.
		stale := encoded(t, clientapi.EncodeNotificationPolicyUpdateRequestV1, clientapi.NotificationPolicyUpdateRequest{LogicalMailboxID: &logical, Mode: clientapi.NotificationPolicyOff, ExpectedVersion: before.Version, IdempotencyKey: conformanceUnique("policy")})
		expectProblem(t, d.do(t, http.MethodPut, "/v1/notifications/policy", stale), http.StatusConflict, clientapi.ProblemConflict, "")
	}},

	// ——— Mail mode ———
	{Route: "/v1/mail/capabilities", Method: http.MethodGet, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		capabilities := decoded(t, clientapi.DecodeMailCapabilitiesV1, d.expect(t, http.StatusOK, http.MethodGet, "/v1/mail/capabilities", nil))
		// Gmail OAuth is off on both nodes: Google import is not offered.
		if capabilities.GoogleImport || !capabilities.IMAPImport || !capabilities.MultiAccount || !capabilities.MirrorCoordinates {
			t.Fatalf("mail capabilities = %+v", capabilities)
		}
		// The mailbox cap is off unless set: only the hosted cell sets it.
		if want := map[tenant.Mode]int{tenant.Single: 0, tenant.Multi: 2}[conformanceMode(n)]; capabilities.MailboxLimit != want {
			t.Fatalf("mailbox limit = %d, want %d", capabilities.MailboxLimit, want)
		}
	}},
	{Route: "/v1/mail/accounts", Method: http.MethodGet, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		result := d.accounts(t)
		account, found := d.mailAccount(t, d.logical)
		if !found || result.PrimaryState != clientapi.MailPrimaryAvailable || !account.Primary || account.ProviderKind != "generic" || account.ProviderIdentity != d.user || account.State != clientapi.MailAccountReady {
			t.Fatalf("accounts = %+v", result)
		}
	}},
	{Route: "/v1/mail/snapshot", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		messages := d.snapshot(t, d.logical)
		subjects := map[string]bool{}
		for _, message := range messages {
			subjects[message.Subject] = true
		}
		for _, subject := range append([]string{"Conformance attachment"}, conformanceSubjects...) {
			if !subjects[subject] {
				t.Fatalf("account snapshot lacks %q", subject)
			}
		}
		// Another logical mailbox is not this account's.
		other := encoded(t, clientapi.EncodeAccountSnapshotRequestV1, clientapi.AccountSnapshotRequest{Limit: 10, LogicalMailboxID: newConformanceLogical(t)})
		expectProblem(t, d.do(t, http.MethodPost, "/v1/mail/snapshot", other), http.StatusForbidden, clientapi.ProblemUnauthorized, "")
	}},
	{Route: "/v1/mail/mailbox-page", Method: http.MethodPost, Capability: clientapi.MailMailboxPagesCapability, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		hello := d.message(t, "Conformance hello")
		inSnapshot := map[string]clientapi.Message{}
		for _, message := range d.snapshot(t, d.logical) {
			inSnapshot[message.ID] = message
		}
		page := func(request clientapi.MailboxPageRequest) clientapi.SnapshotPage {
			t.Helper()
			return decoded(t, clientapi.DecodeSnapshotPageV1, d.expect(t, http.StatusOK, http.MethodPost, "/v1/mail/mailbox-page", encoded(t, clientapi.EncodeMailboxPageRequestV1, request)))
		}
		// The whole Inbox, two at a time: newest first, every message one the account snapshot has, Hello among them.
		var inbox []clientapi.Message
		request := clientapi.MailboxPageRequest{Limit: 2, LogicalMailboxID: d.logical, MailboxPath: "INBOX"}
		for {
			next := page(request)
			inbox = append(inbox, next.Messages...)
			if next.NextCursor == "" {
				break
			}
			request.After = next.NextCursor
		}
		sawHello := false
		for index, message := range inbox {
			if _, ok := inSnapshot[message.ID]; !ok {
				t.Fatalf("Inbox page message %s is not in the account snapshot", message.ID)
			}
			if index > 0 && (inbox[index-1].ReceivedAt < message.ReceivedAt || inbox[index-1].ReceivedAt == message.ReceivedAt && inbox[index-1].ID > message.ID) {
				t.Fatalf("Inbox pages are not newest first: %s before %s", inbox[index-1].ID, message.ID)
			}
			sawHello = sawHello || message.ID == hello.ID
		}
		if !sawHello || len(inbox) < 2 {
			t.Fatalf("Inbox pages = %d messages, Hello listed %v", len(inbox), sawHello)
		}
		// Below a device's edge: everything after the first message.
		below := page(clientapi.MailboxPageRequest{Before: &clientapi.MailboxPageBoundary{MessageID: inbox[0].ID, ReceivedAt: inbox[0].ReceivedAt}, Limit: 200, LogicalMailboxID: d.logical, MailboxPath: "INBOX"})
		if len(below.Messages) != len(inbox)-1 || below.Messages[0].ID != inbox[1].ID || below.NextCursor != "" {
			t.Fatalf("below the newest = %d messages from %v; want the other %d", len(below.Messages), below.Messages, len(inbox)-1)
		}
		// A folder the account doesn't have is empty; another account's logical mailbox is refused; a cursor is the
		// folder's and its limit's own.
		if empty := page(clientapi.MailboxPageRequest{Limit: 10, LogicalMailboxID: d.logical, MailboxPath: "Conformance/Nowhere"}); len(empty.Messages) != 0 || empty.NextCursor != "" {
			t.Fatalf("unknown folder page = %+v", empty)
		}
		expectProblem(t, d.do(t, http.MethodPost, "/v1/mail/mailbox-page", encoded(t, clientapi.EncodeMailboxPageRequestV1, clientapi.MailboxPageRequest{Limit: 2, LogicalMailboxID: newConformanceLogical(t), MailboxPath: "INBOX"})), http.StatusForbidden, clientapi.ProblemUnauthorized, "")
		first := page(clientapi.MailboxPageRequest{Limit: 1, LogicalMailboxID: d.logical, MailboxPath: "INBOX"})
		expectProblem(t, d.do(t, http.MethodPost, "/v1/mail/mailbox-page", encoded(t, clientapi.EncodeMailboxPageRequestV1, clientapi.MailboxPageRequest{After: first.NextCursor, Limit: 2, LogicalMailboxID: d.logical, MailboxPath: "INBOX"})), http.StatusConflict, clientapi.ProblemStaleCursor, "")
	}},
	{Route: "/v1/mail/view-page", Method: http.MethodPost, Capability: clientapi.MailViewPagesCapability, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		d.message(t, "Conformance hello")
		inSnapshot := map[string]clientapi.Message{}
		for _, message := range d.snapshot(t, d.logical) {
			inSnapshot[message.ID] = message
		}
		page := func(request clientapi.ViewPageRequest) clientapi.SnapshotPage {
			t.Helper()
			return decoded(t, clientapi.DecodeSnapshotPageV1, d.expect(t, http.StatusOK, http.MethodPost, "/v1/mail/view-page", encoded(t, clientapi.EncodeViewPageRequestV1, request)))
		}
		// Each view, two at a time: newest first, every message one the account snapshot has.
		for _, filter := range []clientapi.ViewFilter{{Kind: clientapi.ViewFilterFlagged}, {Kind: clientapi.ViewFilterUnseen, MailboxPath: "INBOX"}, {Kind: clientapi.ViewFilterThread, Roots: []string{"conformance-root@example.test"}}} {
			var listed []clientapi.Message
			request := clientapi.ViewPageRequest{Filter: filter, Limit: 2, LogicalMailboxID: d.logical}
			for {
				next := page(request)
				listed = append(listed, next.Messages...)
				if next.NextCursor == "" {
					break
				}
				request.After = next.NextCursor
			}
			for index, message := range listed {
				if _, ok := inSnapshot[message.ID]; !ok {
					t.Fatalf("%s view message %s is not in the account snapshot", filter.Kind, message.ID)
				}
				if index > 0 && (listed[index-1].ReceivedAt < message.ReceivedAt || listed[index-1].ReceivedAt == message.ReceivedAt && listed[index-1].ID > message.ID) {
					t.Fatalf("%s view pages are not newest first: %s before %s", filter.Kind, listed[index-1].ID, message.ID)
				}
			}
		}
		// Another account's logical mailbox is refused; a cursor is its filter's own.
		expectProblem(t, d.do(t, http.MethodPost, "/v1/mail/view-page", encoded(t, clientapi.EncodeViewPageRequestV1, clientapi.ViewPageRequest{Filter: clientapi.ViewFilter{Kind: clientapi.ViewFilterFlagged}, Limit: 2, LogicalMailboxID: newConformanceLogical(t)})), http.StatusForbidden, clientapi.ProblemUnauthorized, "")
		first := page(clientapi.ViewPageRequest{Filter: clientapi.ViewFilter{Kind: clientapi.ViewFilterUnseen, MailboxPath: "INBOX"}, Limit: 1, LogicalMailboxID: d.logical})
		if first.NextCursor != "" {
			expectProblem(t, d.do(t, http.MethodPost, "/v1/mail/view-page", encoded(t, clientapi.EncodeViewPageRequestV1, clientapi.ViewPageRequest{After: first.NextCursor, Filter: clientapi.ViewFilter{Kind: clientapi.ViewFilterFlagged}, Limit: 1, LogicalMailboxID: d.logical})), http.StatusConflict, clientapi.ProblemStaleCursor, "")
		}
	}},
	{Route: "/v1/mail/deltas", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		head := d.mailDeltaHead(t)
		delivered := d.deliver(t, conformanceUnique("mail-delta"), "Ada <ada@example.test>", conformanceUnique("Mail delta"))
		page, response := d.mailDeltasSince(t, head.NextCursor)
		if response.Status != http.StatusOK {
			t.Fatalf("mail deltas = %d %s", response.Status, response.Body)
		}
		for _, change := range page.Changes {
			if change.Kind == "upsert" && change.MessageID != nil && *change.MessageID == delivered.ID && change.LogicalMailboxID == d.logical {
				return
			}
		}
		t.Fatalf("mail deltas = %+v; want an upsert of %s", page.Changes, delivered.ID)
	}},
	{Route: "/v1/mail/deltas", Method: http.MethodPost, Capability: clientapi.MailDeltasWaitCapability, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		head := d.mailDeltaHead(t)
		request := encoded(t, clientapi.EncodeDeltaRequestV1, clientapi.DeltaRequest{After: head.NextCursor, Limit: 200, WaitMilliseconds: clientapi.MaxDeltaWaitMilliseconds})
		type answer struct {
			response conformanceResponse
			err      error
		}
		answered := make(chan answer, 1)
		sent := time.Now()
		go func() {
			response, err := d.sendErr(http.MethodPost, "/v1/mail/deltas", request, time.Minute)
			answered <- answer{response, err}
		}()
		// Held: nothing changed, so no answer comes while the cursor is at
		// the head. (A timed assertion, not a fence: an early answer fails.)
		select {
		case early := <-answered:
			t.Fatalf("the held request answered at once: %d %s, %v", early.response.Status, early.response.Body, early.err)
		case <-time.After(time.Second):
		}
		subject := conformanceUnique("Woken")
		d.server.Deliver("INBOX", conformanceMessage(conformanceUnique("woken"), "Ada <ada@example.test>", d.user, subject, "Wakes the held request."))
		result := <-answered
		if result.err != nil {
			t.Fatal(result.err)
		}
		response := result.response
		elapsed := time.Since(sent)
		if response.Status != http.StatusOK {
			t.Fatalf("held mail deltas = %d %s", response.Status, response.Body)
		}
		page := decoded(t, clientapi.DecodeMailDeltaPageV1, response)
		if len(page.Changes) == 0 || elapsed >= time.Duration(clientapi.MaxDeltaWaitMilliseconds)*time.Millisecond {
			t.Fatalf("held request answered after %s with %d changes; want an early wake", elapsed, len(page.Changes))
		}
	}},
	{Route: "/v1/mail/deltas", Method: http.MethodPost, Capability: clientapi.MailDeltasCalendarCapability, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		head := d.mailDeltaHead(t)
		// An inline invitation (Outlook's shape: the calendar is an alternative of the body, no attachment) and plain mail.
		subject := conformanceUnique("Inline invitation")
		d.server.Deliver("INBOX", []byte(strings.Replace(string(conformanceInvitationMessage(conformanceUnique("inline-invitation"), d.user)), "Subject: Conformance invitation", "Subject: "+subject, 1)))
		plain := d.deliver(t, conformanceUnique("not-invitation"), "Ada <ada@example.test>", conformanceUnique("Not an invitation"))
		invitation := d.message(t, subject)
		if len(invitation.Attachments) != 0 {
			t.Fatalf("the inline invitation lists attachments %+v", invitation.Attachments)
		}
		marks := func(calendarFlags bool) map[string]bool {
			request := encoded(t, clientapi.EncodeDeltaRequestV1, clientapi.DeltaRequest{After: head.NextCursor, Limit: 200, CalendarFlags: calendarFlags})
			page := decoded(t, clientapi.DecodeMailDeltaPageV1, d.expect(t, http.StatusOK, http.MethodPost, "/v1/mail/deltas", request))
			out := map[string]bool{}
			for _, change := range page.Changes {
				if change.Kind == "upsert" && change.MessageID != nil {
					out[*change.MessageID] = out[*change.MessageID] || change.HasCalendarPart
				}
			}
			return out
		}
		flagged := marks(true)
		if marked, listed := flagged[invitation.ID]; !listed || !marked {
			t.Fatalf("calendarFlags marks %v; want the inline invitation %s marked", flagged, invitation.ID)
		}
		if marked, listed := flagged[plain.ID]; !listed || marked {
			t.Fatalf("calendarFlags marks %v; want plain mail %s listed unmarked", flagged, plain.ID)
		}
		for id, marked := range marks(false) {
			if marked {
				t.Fatalf("a read without calendarFlags marked %s", id)
			}
		}
		// The legacy route refuses the member.
		legacy := encoded(t, clientapi.EncodeDeltaRequestV1, clientapi.DeltaRequest{Limit: 200, CalendarFlags: true})
		expectProblem(t, d.do(t, http.MethodPost, "/v1/deltas", legacy), http.StatusBadRequest, clientapi.ProblemInvalidRequest, "")
	}},
	{Route: "/v1/mail/providers/google/import", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		body := encoded(t, clientapi.EncodeGoogleTokenImportRequestV1, clientapi.GoogleTokenImportRequest{ExpectedProviderIdentity: "someone@gmail.com", LogicalMailboxID: newConformanceLogical(t), RefreshToken: "1//refresh"})
		expectGmailOAuthRefused(t, d, http.MethodPost, "/v1/mail/providers/google/import", body)
	}},
	{Route: "/v1/mail/providers/google/capabilities", Method: http.MethodGet, Run: func(t *testing.T, n conformanceNode) {
		expectGmailOAuthRefused(t, n.Device(t), http.MethodGet, "/v1/mail/providers/google/capabilities", nil)
	}},
	{Route: "/v1/mail/providers/google/authorize", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		body := encoded(t, clientapi.EncodeGoogleAuthorizeRequestV1, clientapi.GoogleAuthorizeRequest{AuthorizationCode: "code", CodeVerifier: strings.Repeat("v", 43), ExpectedProviderIdentity: "someone@gmail.com", LogicalMailboxID: newConformanceLogical(t), RedirectURI: "http://127.0.0.1:53682/oauth/mail/google"})
		expectGmailOAuthRefused(t, d, http.MethodPost, "/v1/mail/providers/google/authorize", body)
	}},
	{Route: "/v1/mail/providers/microsoft/capabilities", Method: http.MethodGet, Capability: clientapi.MicrosoftOAuthCapability, Run: func(t *testing.T, n conformanceNode) {
		// Neither conformance Node has a Microsoft client: off is an answer.
		capabilities := decoded(t, clientapi.DecodeMicrosoftProviderCapabilitiesV1, n.Device(t).expect(t, http.StatusOK, http.MethodGet, "/v1/mail/providers/microsoft/capabilities", nil))
		if capabilities.Authorize || capabilities.ClientID != "" || !slices.Equal(capabilities.Scopes, provider.MicrosoftConsentScopes()) {
			t.Fatalf("capabilities = %+v", capabilities)
		}
	}},
	{Route: "/v1/mail/providers/microsoft/authorize", Method: http.MethodPost, Capability: clientapi.MicrosoftOAuthCapability, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		body := encoded(t, clientapi.EncodeMicrosoftAuthorizeRequestV1, clientapi.MicrosoftAuthorizeRequest{AuthorizationCode: "code", CodeVerifier: strings.Repeat("v", 43), ExpectedProviderIdentity: "someone@contoso.example", LogicalMailboxID: newConformanceLogical(t), RedirectURI: "http://127.0.0.1:53682/oauth/mail/microsoft"})
		expectProblem(t, d.do(t, http.MethodPost, "/v1/mail/providers/microsoft/authorize", body), http.StatusServiceUnavailable, clientapi.ProblemUnavailable, clientapi.ReasonNodeMisconfigured)
	}},
	{Route: "/v1/mail/providers/imap/import", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		user := conformanceUnique("second") + "@example.test"
		mailboxes := providertest.DefaultMailboxes(false)
		mailboxes[0].Messages = []providertest.Message{{Raw: conformanceMessage(conformanceUnique("second"), "Ada <ada@example.test>", user, "Second account", "In the second account.")}}
		server := providertest.Start(t, providertest.Options{User: user, Password: conformanceTestPassword, Mailboxes: mailboxes})
		logical := newConformanceLogical(t)
		result := d.importIMAP(t, server, user, logical)
		if result.State != clientapi.ProviderImportCreated || result.LogicalMailboxID != logical || result.ProviderIdentity != user {
			t.Fatalf("import = %+v", result)
		}
		t.Cleanup(func() { conformanceRemove(t, d, logical, user) })
		d.waitReady(t, logical)
		d.waitSubject(t, logical, "Second account")
		if account, _ := d.mailAccount(t, logical); account.Primary {
			t.Fatal("a second account became primary")
		}
		// The same import again changes nothing.
		if again := d.importIMAP(t, server, user, logical); again.State != clientapi.ProviderImportUnchanged {
			t.Fatalf("repeated import = %+v", again)
		}
	}},
	{Route: "/v1/mail/providers/imap/import", Method: http.MethodPost, Capability: "mailbox_limit", Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		start := func(tag string) (*providertest.Server, string) {
			user := conformanceUnique(tag) + "@example.test"
			return providertest.Start(t, providertest.Options{User: user, Password: conformanceTestPassword, Mailboxes: providertest.DefaultMailboxes(false)}), user
		}
		// The seeded account and this one fill the multi cell's cap of 2.
		second, secondUser := start("capped")
		secondLogical := newConformanceLogical(t)
		if result := d.importIMAP(t, second, secondUser, secondLogical); result.State != clientapi.ProviderImportCreated {
			t.Fatalf("second import = %+v", result)
		}
		t.Cleanup(func() { conformanceRemove(t, d, secondLogical, secondUser) })
		third, thirdUser := start("over")
		thirdLogical := newConformanceLogical(t)
		if conformanceMode(n) == tenant.Multi {
			imap, smtp := third.Endpoints()
			archive := "Archive"
			request := encoded(t, clientapi.EncodeIMAPProviderImportRequestV1, clientapi.IMAPProviderImportRequest{
				ExpectedProviderIdentity: thirdUser, LogicalMailboxID: thirdLogical, Username: thirdUser, Password: conformanceTestPassword,
				IMAP:  clientapi.MailEndpoint{Host: imap.Host, Port: imap.Port, Security: string(imap.Security)},
				SMTP:  clientapi.MailEndpoint{Host: smtp.Host, Port: smtp.Port, Security: string(smtp.Security)},
				Roles: clientapi.MailboxRolePaths{Inbox: "INBOX", Sent: "Sent", Drafts: "Drafts", Trash: "Trash", Archive: &archive},
			})
			expectProblem(t, d.do(t, http.MethodPost, "/v1/mail/providers/imap/import", request), http.StatusConflict, clientapi.ProblemConflict, clientapi.ReasonMailboxLimitReached)
			if _, listed := d.mailAccount(t, thirdLogical); listed {
				t.Fatal("a refused account is listed")
			}
			// A new credential for an account already on the Node is not a new mailbox.
			if again := d.importIMAP(t, second, secondUser, secondLogical); again.State != clientapi.ProviderImportUnchanged {
				t.Fatalf("re-import at the cap = %+v", again)
			}
			return
		}
		// The cap is off on a single-mode Node.
		if result := d.importIMAP(t, third, thirdUser, thirdLogical); result.State != clientapi.ProviderImportCreated {
			t.Fatalf("third import = %+v", result)
		}
		t.Cleanup(func() { conformanceRemove(t, d, thirdLogical, thirdUser) })
	}},
	{Route: "/v1/mail/providers/gmail/password-import", Method: http.MethodPost, Capability: clientapi.GmailAppPasswordCapability, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		user := conformanceUnique("gmail") + "@gmail.com"
		password := "abcdefghijklmnop"
		mailboxes := providertest.DefaultMailboxes(true)
		mailboxes[0].Messages = []providertest.Message{{Raw: conformanceMessage(conformanceUnique("gmail"), "Ada <ada@example.test>", user, "Gmail account", "In Gmail.")}}
		server := providertest.Start(t, providertest.Options{Gmail: true, User: user, Password: password, Mailboxes: mailboxes})
		imap, smtp := server.Endpoints()
		t.Cleanup(provider.WithFixedEndpointsForTest(provider.ProviderGmail, imap, smtp))
		logical := newConformanceLogical(t)
		roles := clientapi.MailboxRolePaths{Inbox: "INBOX", Sent: "[Gmail]/Sent Mail", Drafts: "[Gmail]/Drafts", Trash: "[Gmail]/Trash"}
		wrong := encoded(t, clientapi.EncodeGmailPasswordImportRequestV1, clientapi.GmailPasswordImportRequest{ExpectedProviderIdentity: user, LogicalMailboxID: logical, Password: "zzzzzzzzzzzzzzzz", Roles: roles})
		expectProblem(t, d.do(t, http.MethodPost, "/v1/mail/providers/gmail/password-import", wrong), http.StatusForbidden, clientapi.ProblemUnauthorized, clientapi.ReasonProviderAuthentication)
		body := encoded(t, clientapi.EncodeGmailPasswordImportRequestV1, clientapi.GmailPasswordImportRequest{ExpectedProviderIdentity: user, LogicalMailboxID: logical, Password: "abcd efgh ijkl mnop", Roles: roles})
		result := decoded(t, clientapi.DecodeProviderImportResultV1, d.expect(t, http.StatusOK, http.MethodPost, "/v1/mail/providers/gmail/password-import", body))
		if result.State != clientapi.ProviderImportCreated || result.ProviderIdentity != user {
			t.Fatalf("gmail import = %+v", result)
		}
		t.Cleanup(func() { conformanceRemove(t, d, logical, user) })
		d.waitReady(t, logical)
		d.waitSubject(t, logical, "Gmail account")
		if account, _ := d.mailAccount(t, logical); account.ProviderKind != "gmail" {
			t.Fatalf("app-password account = %+v", account)
		}
	}},
	{Route: "/v1/mail/providers/remove", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		user := conformanceUnique("removed") + "@example.test"
		server := providertest.Start(t, providertest.Options{User: user, Password: conformanceTestPassword})
		logical := newConformanceLogical(t)
		d.importIMAP(t, server, user, logical)
		d.waitReady(t, logical)
		request := encoded(t, clientapi.EncodeProviderRemoveRequestV1, clientapi.ProviderRemoveRequest{ExpectedProviderIdentity: user, LogicalMailboxID: logical})
		if result := decoded(t, clientapi.DecodeProviderRemoveResultV1, d.expect(t, http.StatusOK, http.MethodPost, "/v1/mail/providers/remove", request)); result.State != "removed" {
			t.Fatalf("remove = %+v", result)
		}
		if _, found := d.mailAccount(t, logical); found {
			t.Fatal("a removed account is still listed")
		}
		if result := decoded(t, clientapi.DecodeProviderRemoveResultV1, d.expect(t, http.StatusOK, http.MethodPost, "/v1/mail/providers/remove", request)); result.State != "absent" {
			t.Fatalf("repeated remove = %+v", result)
		}
	}},
	{Route: "/v1/mail/mirror/coordinates", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		message := d.message(t, "Conformance hello")
		request := encoded(t, clientapi.EncodeMirrorCoordinatesRequestV1, clientapi.MirrorCoordinatesRequest{MessageIDs: []string{message.ID}})
		result := decoded(t, clientapi.DecodeMirrorCoordinatesResultV1, d.expect(t, http.StatusOK, http.MethodPost, "/v1/mail/mirror/coordinates", request))
		uid := conformanceUID(t, d.server, "INBOX", "Conformance hello")
		if len(result.Records) != 1 || result.Records[0].MessageID != message.ID {
			t.Fatalf("mirror coordinates = %+v", result)
		}
		for _, membership := range result.Records[0].Memberships {
			if membership.LogicalMailboxID == d.logical && membership.MailboxPath == "INBOX" && membership.UID == uid && membership.UIDValidity == d.server.UIDValidity("INBOX") {
				return
			}
		}
		t.Fatalf("mirror memberships %+v; want INBOX UID %d", result.Records[0].Memberships, uid)
	}},
	{Route: "/v1/mail/unread-counts", Method: http.MethodGet, Capability: clientapi.MailUnreadCountsCapability, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		inboxCount := func() clientapi.MailboxUnreadCount {
			counts := decoded(t, clientapi.DecodeMailUnreadCountsV1, d.expect(t, http.StatusOK, http.MethodGet, "/v1/mail/unread-counts", nil))
			var inbox clientapi.MailboxUnreadCount
			found := 0
			for _, account := range counts.Accounts {
				if account.LogicalMailboxID != d.logical {
					continue
				}
				for _, mailbox := range account.Mailboxes {
					if mailbox.Inbox {
						inbox = mailbox
						found++
					}
				}
			}
			if found != 1 || inbox.MailboxPath != "INBOX" || inbox.UnreadConversations != nil {
				t.Fatalf("unread counts = %+v; want the account's one Inbox, without its conversations", counts)
			}
			return inbox
		}
		d.providerSync(t)
		before := inboxCount()
		if before.Unread == 0 {
			t.Fatalf("Inbox unread = %+v; the seeded Inbox has unread mail", before)
		}
		// A new unread message raises the Inbox count by one. (The fake has
		// no CONDSTORE, so flag changes made at the provider reach the
		// projection only on the Node's 15-minute flag sweep: the count is
		// checked as a difference, not against the provider's flags.)
		d.deliver(t, conformanceUnique("unread"), "Ada <ada@example.test>", conformanceUnique("Unread"))
		waitForTenant(t, 30*time.Second, "the Inbox unread count up by one", func() bool {
			return inboxCount().Unread == before.Unread+1
		})
	}},
	{Route: "/v1/mail/unread-counts/conversations", Method: http.MethodGet, Capability: clientapi.MailUnreadConversationsCapability, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		inboxCount := func() clientapi.MailboxUnreadCount {
			counts := decoded(t, clientapi.DecodeMailUnreadCountsV1, d.expect(t, http.StatusOK, http.MethodGet, "/v1/mail/unread-counts/conversations", nil))
			for _, account := range counts.Accounts {
				if account.LogicalMailboxID != d.logical {
					continue
				}
				for _, mailbox := range account.Mailboxes {
					if mailbox.Inbox && mailbox.UnreadConversations != nil {
						return mailbox
					}
					if mailbox.UnreadConversations != nil {
						t.Fatalf("unread counts = %+v; only the Inbox carries its conversations", counts)
					}
				}
			}
			t.Fatalf("unread counts = %+v; want the account's Inbox with its conversations", counts)
			return clientapi.MailboxUnreadCount{}
		}
		d.providerSync(t)
		before := inboxCount()
		if *before.UnreadConversations == 0 || *before.UnreadConversations > before.Unread {
			t.Fatalf("Inbox = %+v; the seeded Inbox has unread conversations, at most its unread messages", before)
		}
		// A new unread message of its own conversation raises the Inbox's conversations by one.
		d.deliver(t, conformanceUnique("unread"), "Ada <ada@example.test>", conformanceUnique("Unread"))
		waitForTenant(t, 30*time.Second, "the Inbox unread conversations up by one", func() bool {
			return *inboxCount().UnreadConversations == *before.UnreadConversations+1
		})
	}},
	{Route: "/v1/mail/messages/{logicalMailboxID}/{messageID}", Method: http.MethodGet, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		message := d.message(t, "Conformance hello")
		response := d.expect(t, http.StatusOK, http.MethodGet, "/v1/mail/messages/"+logicalText(d.logical)+"/"+pathSegment(message.ID), nil)
		result := decoded(t, clientapi.DecodeMessageResultV1, response)
		if result.Message.ID != message.ID || result.Message.TextBody.Value == nil || !strings.Contains(*result.Message.TextBody.Value, "Hello from") {
			t.Fatalf("scoped message = %s", response.Body)
		}
		// Scoped to its logical mailbox: another one does not serve it.
		other := d.do(t, http.MethodGet, "/v1/mail/messages/"+logicalText(newConformanceLogical(t))+"/"+pathSegment(message.ID), nil)
		expectProblem(t, other, http.StatusNotFound, clientapi.ProblemConflict, "")
	}},
	{Route: "/v1/mail/attachments/{logicalMailboxID}/{attachmentID}", Method: http.MethodGet, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		_, attachment := d.attachmentOf(t)
		response := d.expect(t, http.StatusOK, http.MethodGet, "/v1/mail/attachments/"+logicalText(d.logical)+"/"+attachment.ID, nil)
		if string(response.Body) != conformanceAttachmentBytes {
			t.Fatalf("scoped attachment = %q", response.Body)
		}
		other := d.do(t, http.MethodGet, "/v1/mail/attachments/"+logicalText(newConformanceLogical(t))+"/"+attachment.ID, nil)
		expectProblem(t, other, http.StatusNotFound, clientapi.ProblemConflict, "")
	}},

	// ——— User records ———
	{Route: "/v1/user-records/changes", Method: http.MethodPost, Capability: "user_records.v1", Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		since := d.userRecordRevision(t)
		id := conformanceUnique("note")
		put := encoded(t, clientapi.EncodeUserRecordPutRequestV1, clientapi.UserRecordWriteRequest{OperationID: conformanceUnique("op"), Payload: []byte(`{"note":"conformance"}`)})
		d.expect(t, http.StatusOK, http.MethodPut, "/v1/user-records/conformance_note.v1/"+id, put)
		request := encoded(t, clientapi.EncodeUserRecordChangesRequestV1, clientapi.UserRecordChangesRequest{Since: since, Limit: 200})
		changes := decoded(t, clientapi.DecodeUserRecordChangesResultV1, d.expect(t, http.StatusOK, http.MethodPost, "/v1/user-records/changes", request))
		if changes.Revision <= since || !slices.ContainsFunc(changes.Records, func(record clientapi.UserRecord) bool {
			return record.RecordID == id && record.Kind == "conformance_note.v1" && string(record.Payload) == `{"note":"conformance"}` && record.Revision > since
		}) {
			t.Fatalf("changes since %d = %+v", since, changes)
		}
	}},
	// device_activity.v1: the device that asks was heard from today (its own signed request
	// counts), as a UTC day and never a time; a body is refused.
	{Route: "/v1/devices/activity", Method: http.MethodGet, Capability: clientapi.DeviceActivityCapability, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		before := time.Now().UTC().Format("2006-01-02")
		activity := decoded(t, clientapi.DecodeDeviceActivityV1, d.expect(t, http.StatusOK, http.MethodGet, "/v1/devices/activity", nil))
		after := time.Now().UTC().Format("2006-01-02")
		if !slices.ContainsFunc(activity.Devices, func(device clientapi.DeviceActivity) bool {
			return device.DeviceID == d.client && (device.LastSeenDay == before || device.LastSeenDay == after)
		}) {
			t.Fatalf("device activity = %+v; want %s seen %s", activity, d.client, after)
		}
		expectProblem(t, d.do(t, http.MethodGet, "/v1/devices/activity", []byte(`{}`)), http.StatusBadRequest, clientapi.ProblemInvalidRequest, "")
	}},
	// data_export.v1: the account's records, pending jobs and mail accounts in one document,
	// with no credentials and no message text.
	{Route: "/v1/account/data-export", Method: http.MethodGet, Capability: clientapi.DataExportCapability, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		id := conformanceUnique("note")
		payload := `{"note":"conformance export","z":1}`
		put := encoded(t, clientapi.EncodeUserRecordPutRequestV1, clientapi.UserRecordWriteRequest{OperationID: conformanceUnique("op"), Payload: []byte(payload)})
		d.expect(t, http.StatusOK, http.MethodPut, "/v1/user-records/conformance_note.v1/"+id, put)
		draft := conformanceUnique("export")
		state := d.saveDraft(t, draft, "Conformance export")
		if result := d.mutate(t, clientapi.OperationVariant{Kind: "send", DraftID: draft, ExpectedRevision: state.Revision}); result != "applied" {
			t.Fatalf("send = %s", result)
		}
		followUp := conformanceUnique("fu")
		if result := d.scheduleJob(t, followUp, "follow_up", time.Now().Add(72*time.Hour), map[string]any{"follow_up_id": followUp, "draft_id": draft, "alerts": false, "sent": true, "due": false}); result != "applied" {
			t.Fatalf("follow_up = %s", result)
		}
		response := d.expect(t, http.StatusOK, http.MethodGet, "/v1/account/data-export", nil)
		if response.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("Cache-Control = %q", response.Header.Get("Cache-Control"))
		}
		export := decoded(t, clientapi.DecodeDataExportV1, response)
		if !slices.ContainsFunc(export.UserRecords, func(record clientapi.ExportedUserRecord) bool {
			return record.RecordID == id && record.RecordKind == "conformance_note.v1" && string(record.Payload) == payload
		}) {
			t.Fatalf("export lacks record %s: %+v", id, export.UserRecords)
		}
		if !slices.ContainsFunc(export.PendingJobs.FollowUps, func(job clientapi.ExportedFollowUp) bool {
			return job.ID == followUp && job.LogicalMailboxID == d.logical
		}) {
			t.Fatalf("export lacks follow-up %s: %+v", followUp, export.PendingJobs.FollowUps)
		}
		if len(export.Accounts) == 0 || export.Accounts[0].Address != d.user {
			t.Fatalf("export accounts = %+v; want the device's %s first", export.Accounts, d.user)
		}
		// Not the provider password, and none of the fake provider's message text.
		for _, forbidden := range []string{conformanceTestPassword, "Hello from ", "Conformance hello"} {
			if bytes.Contains(response.Body, []byte(forbidden)) {
				t.Fatalf("the export carries %q", forbidden)
			}
		}
		if neighbourhood, ok := n.(conformanceNeighbourhood); ok {
			for _, neighbour := range neighbourhood.Neighbours() {
				if bytes.Contains(response.Body, []byte(neighbour.user)) || bytes.Contains(response.Body, []byte(base64.RawURLEncoding.EncodeToString(neighbour.logical.Bytes()))) {
					t.Fatalf("the export carries a neighbour tenant's account %s", neighbour.user)
				}
			}
		}
		expectProblem(t, d.do(t, http.MethodGet, "/v1/account/data-export", []byte(`{}`)), http.StatusBadRequest, clientapi.ProblemInvalidRequest, "")
		expectProblem(t, d.do(t, http.MethodPost, "/v1/account/data-export", nil), http.StatusMethodNotAllowed, clientapi.ProblemInvalidRequest, "")
	}},
	// erase_authorization.v1: any member device gets an authorization this Node signs; the
	// verifier pins the Node's ID and signing-key digest, as Sync Control and Central do.
	{Route: eraseauth.Path, Method: http.MethodPost, Capability: eraseauth.Capability, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		body := []byte(`{"kind":"` + eraseprotocol.RequestKind + `"}`)
		digest := linkwire.NodeSigningKeyDigest(d.nodeSigning)
		before := time.Now()
		response := d.expect(t, http.StatusOK, http.MethodPost, eraseauth.Path, body)
		if response.Header.Get("Cache-Control") != "no-store" || response.Header.Get("Content-Type") != "application/json" {
			t.Fatalf("answer headers = %v", response.Header)
		}
		got, err := eraseprotocol.Verify(response.Body, d.node, digest, time.Now())
		if err != nil {
			t.Fatalf("Verify = %v (%s)", err, response.Body)
		}
		if got.NodeID != d.node || !bytes.Equal(got.SigningKey, d.nodeSigning) || got.IssuedAt.Before(before.Truncate(time.Second)) || !got.ExpiresAt.Equal(got.IssuedAt.Add(eraseprotocol.Lifetime)) {
			t.Fatalf("authorization = %+v", got)
		}
		// Each tenant signs with its own Node identity: a neighbour's ID or key refuses it.
		if neighbourhood, ok := n.(conformanceNeighbourhood); ok {
			for _, neighbour := range neighbourhood.Neighbours() {
				if neighbour.node == d.node || bytes.Equal(neighbour.nodeSigning, d.nodeSigning) {
					t.Fatalf("neighbour %s shares this tenant's Node identity", neighbour.name)
				}
				if _, err := eraseprotocol.Verify(response.Body, neighbour.node, linkwire.NodeSigningKeyDigest(neighbour.nodeSigning), time.Now()); !errors.Is(err, eraseprotocol.ErrInvalid) {
					t.Fatalf("Verify as neighbour %s = %v; want ErrInvalid", neighbour.name, err)
				}
				if _, err := eraseprotocol.Verify(response.Body, neighbour.node, digest, time.Now()); !errors.Is(err, eraseprotocol.ErrInvalid) {
					t.Fatalf("Verify with neighbour %s's Node ID = %v; want ErrInvalid", neighbour.name, err)
				}
			}
		}
		expectProblem(t, d.do(t, http.MethodGet, eraseauth.Path, nil), http.StatusMethodNotAllowed, clientapi.ProblemInvalidRequest, "")
		expectProblem(t, d.do(t, http.MethodPost, eraseauth.Path, []byte(`{}`)), http.StatusBadRequest, clientapi.ProblemInvalidRequest, "")
		expectProblem(t, d.do(t, http.MethodPost, eraseauth.Path+"?x=1", body), http.StatusBadRequest, clientapi.ProblemInvalidRequest, "")
		// A member device the owner removes gets the session middleware's refusal.
		join := d.newJoin(t)
		if join.commit.Status != http.StatusOK {
			t.Fatalf("join = %d %s", join.commit.Status, join.commit.Body)
		}
		member := join.device
		if _, err := eraseprotocol.Verify(member.expect(t, http.StatusOK, http.MethodPost, eraseauth.Path, body).Body, d.node, digest, time.Now()); err != nil {
			t.Fatalf("the joined member's authorization = %v", err)
		}
		d.removeDevice(t, member.client)
		expectTrustProblem(t, member.do(t, http.MethodPost, eraseauth.Path, body), http.StatusForbidden, accounttrust.ProblemDeviceRemoved)
	}},
	{Route: "/v1/user-records/{kind}/{recordID}", Method: http.MethodPut, Capability: "templates.v1", Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		since := d.userRecordRevision(t)
		id := conformanceUnique("template")
		payload := []byte(`{"body":"Thanks!","kind":"template.v1","name":"Thanks"}`)
		operation := conformanceUnique("op")
		put := encoded(t, clientapi.EncodeUserRecordPutRequestV1, clientapi.UserRecordWriteRequest{OperationID: operation, Payload: payload})
		result := decoded(t, clientapi.DecodeUserRecordResultV1, d.expect(t, http.StatusOK, http.MethodPut, "/v1/user-records/template.v1/"+id, put))
		if result.Kind != "template.v1" || result.RecordID != id || result.Deleted {
			t.Fatalf("put template = %+v", result)
		}
		// The same operation again is the same result.
		if again := decoded(t, clientapi.DecodeUserRecordResultV1, d.expect(t, http.StatusOK, http.MethodPut, "/v1/user-records/template.v1/"+id, put)); again != result {
			t.Fatalf("replayed put = %+v; want %+v", again, result)
		}
		changes := decoded(t, clientapi.DecodeUserRecordChangesResultV1, d.expect(t, http.StatusOK, http.MethodPost, "/v1/user-records/changes", encoded(t, clientapi.EncodeUserRecordChangesRequestV1, clientapi.UserRecordChangesRequest{Since: since, Limit: 200})))
		if !slices.ContainsFunc(changes.Records, func(record clientapi.UserRecord) bool {
			return record.Kind == "template.v1" && record.RecordID == id && bytes.Equal(record.Payload, payload)
		}) {
			t.Fatalf("template not listed: %+v", changes)
		}
	}},
	{Route: "/v1/user-records/{kind}/{recordID}", Method: http.MethodPut, Capability: "rules.v1", Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		sender := conformanceUnique("rules") + "@example.test"
		id := conformanceUnique("rule")
		rule := fmt.Sprintf(`{"actions":["markAsRead"],"conditions":[{"field":"from","id":"c1","operator":"emailIs","value":%q}],"createdAt":"2026-10-26T09:00:00Z","id":%q,"isEnabled":true,"kind":"mail_rule.v1","labelIDs":[],"name":"Read %s","scope":{"type":"allAccounts"},"updatedAt":"2026-10-26T09:00:00Z"}`, sender, id, sender)
		put := encoded(t, clientapi.EncodeUserRecordPutRequestV1, clientapi.UserRecordWriteRequest{OperationID: conformanceUnique("op"), Payload: []byte(rule)})
		d.expect(t, http.StatusOK, http.MethodPut, "/v1/user-records/mail_rule.v1/"+id, put)
		subject := conformanceUnique("Ruled")
		d.server.Deliver("INBOX", conformanceMessage(conformanceUnique("ruled"), sender, d.user, subject, "A rule reads this."))
		d.providerSync(t)
		// The Node applied the rule to the new mail at the provider.
		waitFakeFlag(t, d.server, "INBOX", subject, `\Seen`)
		// A thread rule (Mute) names the root's Message-ID; a reply from someone new that
		// carries it only in In-Reply-To is in the thread.
		root := conformanceUnique("root") + "@conformance.test"
		id = conformanceUnique("rule")
		rule = fmt.Sprintf(`{"actions":["markAsRead"],"conditions":[{"field":"thread","id":"c1","operator":"threadIs","value":%q}],"createdAt":"2026-10-28T09:00:00Z","id":%q,"isEnabled":true,"kind":"mail_rule.v1","labelIDs":[],"name":"Muted: Plans","scope":{"type":"allAccounts"},"updatedAt":"2026-10-28T09:00:00Z"}`, root, id)
		put = encoded(t, clientapi.EncodeUserRecordPutRequestV1, clientapi.UserRecordWriteRequest{OperationID: conformanceUnique("op"), Payload: []byte(rule)})
		d.expect(t, http.StatusOK, http.MethodPut, "/v1/user-records/mail_rule.v1/"+id, put)
		subject = conformanceUnique("Re: Plans")
		reply := fmt.Sprintf("Message-ID: <%s@conformance.test>\r\nIn-Reply-To: <%s>\r\nFrom: %s\r\nTo: %s\r\nSubject: %s\r\nDate: Mon, 10 Aug 2026 12:34:56 +0000\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nA muted thread's reply.\r\n",
			conformanceUnique("reply"), root, conformanceUnique("new")+"@example.test", d.user, subject)
		d.server.Deliver("INBOX", []byte(reply))
		d.providerSync(t)
		// The Node matched the reply to the muted thread and applied the rule at the provider.
		waitFakeFlag(t, d.server, "INBOX", subject, `\Seen`)
	}},
	// user_records_cas.v1: a write that names the revision it last saw is taken only while
	// that is the record's; a stale one changes nothing and answers 409 with the record
	// the Node holds. Tenant-scope records have their own sequence.
	{Route: "/v1/user-records/{kind}/{recordID}", Method: http.MethodPut, Capability: clientapi.UserRecordsCASCapability, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		zero := uint64(0)
		for _, scope := range []string{"", "tenant"} {
			id := conformanceUnique("cas")
			path := "/v1/user-records/template.v1/" + id
			create := encoded(t, clientapi.EncodeUserRecordPutRequestV1, clientapi.UserRecordWriteRequest{OperationID: conformanceUnique("op"), Payload: []byte(`{"v":1}`), Scope: scope, ExpectedRevision: &zero})
			created := decoded(t, clientapi.DecodeUserRecordResultV1, d.expect(t, http.StatusOK, http.MethodPut, path, create))
			again := encoded(t, clientapi.EncodeUserRecordPutRequestV1, clientapi.UserRecordWriteRequest{OperationID: conformanceUnique("op"), Payload: []byte(`{"v":2}`), Scope: scope, ExpectedRevision: &zero})
			conflict := decoded(t, clientapi.DecodeUserRecordConflictV1, d.expect(t, http.StatusConflict, http.MethodPut, path, again))
			if conflict.Current == nil || conflict.Current.Revision != created.Revision || string(conflict.Current.Payload) != `{"v":1}` {
				t.Fatalf("scope %q: conflict = %+v; want revision %d", scope, conflict.Current, created.Revision)
			}
			remove := encoded(t, clientapi.EncodeUserRecordDeleteRequestV1, clientapi.UserRecordWriteRequest{OperationID: conformanceUnique("op"), Scope: scope, ExpectedRevision: &created.Revision})
			if result := decoded(t, clientapi.DecodeUserRecordResultV1, d.expect(t, http.StatusOK, http.MethodDelete, path, remove)); !result.Deleted || result.Revision <= created.Revision {
				t.Fatalf("scope %q: delete = %+v", scope, result)
			}
			changes := decoded(t, clientapi.DecodeUserRecordChangesResultV1, d.expect(t, http.StatusOK, http.MethodPost, "/v1/user-records/changes",
				encoded(t, clientapi.EncodeUserRecordChangesRequestV1, clientapi.UserRecordChangesRequest{Since: created.Revision - 1, Limit: 200, Scope: scope})))
			if !slices.ContainsFunc(changes.Records, func(record clientapi.UserRecord) bool { return record.RecordID == id && record.Deleted }) {
				t.Fatalf("scope %q: changes = %+v", scope, changes)
			}
		}
	}},
	{Route: "/v1/user-records/{kind}/{recordID}", Method: http.MethodDelete, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		id := conformanceUnique("deleted")
		put := encoded(t, clientapi.EncodeUserRecordPutRequestV1, clientapi.UserRecordWriteRequest{OperationID: conformanceUnique("op"), Payload: []byte(`{"name":"Gone"}`)})
		d.expect(t, http.StatusOK, http.MethodPut, "/v1/user-records/template.v1/"+id, put)
		since := d.userRecordRevision(t)
		remove := encoded(t, clientapi.EncodeUserRecordDeleteRequestV1, clientapi.UserRecordWriteRequest{OperationID: conformanceUnique("op")})
		result := decoded(t, clientapi.DecodeUserRecordResultV1, d.expect(t, http.StatusOK, http.MethodDelete, "/v1/user-records/template.v1/"+id, remove))
		if !result.Deleted {
			t.Fatalf("delete = %+v", result)
		}
		changes := decoded(t, clientapi.DecodeUserRecordChangesResultV1, d.expect(t, http.StatusOK, http.MethodPost, "/v1/user-records/changes", encoded(t, clientapi.EncodeUserRecordChangesRequestV1, clientapi.UserRecordChangesRequest{Since: since, Limit: 200})))
		// The Node writes its own records too (mail_rule_status.v1): look for
		// this one.
		if !slices.ContainsFunc(changes.Records, func(record clientapi.UserRecord) bool {
			return record.Kind == "template.v1" && record.RecordID == id && record.Deleted && record.Payload == nil
		}) || slices.ContainsFunc(changes.Records, func(record clientapi.UserRecord) bool { return record.RecordID == id && !record.Deleted }) {
			t.Fatalf("changes after delete = %+v", changes)
		}
	}},

	// conversation_objects.v1: a person's pin and the team's status on one conversation;
	// the changes feed returns both in revision order; a second create of the pin loses
	// the compare-and-set and gets the stored record; a scope that is no mailbox of the
	// account is refused.
	{Route: "/v1/conversation-objects/write", Method: http.MethodPost, Capability: clientapi.ConversationObjectsCapability, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		scope := identity.EncodeLogicalMailboxID(d.logical)
		key := "cv1_" + strings.Repeat("c", 40)
		person, team := convobject.Person(d.person), convobject.Team(d.account)
		pin := conformanceConversationWrite(scope, key, "pin", person, convobjects.VisibilityOwner, "0", `{}`)
		created := decoded(t, convobjects.DecodeWriteResult, d.expect(t, http.StatusOK, http.MethodPost, "/v1/conversation-objects/write", conformanceConversationRequest(t, pin)))
		lost := decoded(t, convobjects.DecodeConflict, d.expect(t, http.StatusConflict, http.MethodPost, "/v1/conversation-objects/write", conformanceConversationRequest(t, pin)))
		if lost.Current == nil || lost.Current.Revision != strconv.FormatUint(created.Revision, 10) || lost.Current.ObjectID != pin.ObjectID {
			t.Fatalf("second create = %+v; want the stored pin at %d", lost.Current, created.Revision)
		}
		status := conformanceConversationWrite(scope, key, "status", team, convobjects.VisibilityScope, "0", `{"state":"done","reopenOnReply":true}`)
		d.expect(t, http.StatusOK, http.MethodPost, "/v1/conversation-objects/write", conformanceConversationRequest(t, status))
		other := conformanceConversationWrite(identity.EncodeLogicalMailboxID(conformanceForeignMailbox(t)), key, "pin", person, convobjects.VisibilityOwner, "0", `{}`)
		expectProblem(t, d.do(t, http.MethodPost, "/v1/conversation-objects/write", conformanceConversationRequest(t, other)), http.StatusForbidden, clientapi.ProblemUnauthorized, "")
		since := created.Revision - 1
		page := decoded(t, convobjects.DecodeChangesResult, d.expect(t, http.StatusOK, http.MethodPost, "/v1/conversation-objects/changes",
			conformanceConversationChanges(t, scope, since)))
		if len(page.Objects) != 2 || page.Objects[0].ObjectID != pin.ObjectID || page.Objects[1].ObjectID != status.ObjectID || page.More {
			t.Fatalf("changes = %+v; want the pin then the status", page)
		}
	}},
	{Route: "/v1/conversation-objects/changes", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		scope := identity.EncodeLogicalMailboxID(d.logical)
		page := decoded(t, convobjects.DecodeChangesResult, d.expect(t, http.StatusOK, http.MethodPost, "/v1/conversation-objects/changes", conformanceConversationChanges(t, scope, 0)))
		// A cursor past the head is stale: the device starts over.
		expectProblem(t, d.do(t, http.MethodPost, "/v1/conversation-objects/changes", conformanceConversationChanges(t, scope, page.Revision+1)), http.StatusConflict, clientapi.ProblemStaleCursor, "")
		expectProblem(t, d.do(t, http.MethodPost, "/v1/conversation-objects/changes", []byte(`{"kind":"conversation-object-changes-request.v1","limit":0,"scope":"`+scope+`","since":"0"}`)),
			http.StatusBadRequest, clientapi.ProblemInvalidRequest, "")
	}},

	// ——— Calendar ———
	{Route: "/v1/calendar/capabilities", Method: http.MethodGet, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		response := d.expect(t, http.StatusOK, http.MethodGet, "/v1/calendar/capabilities", nil)
		var capabilities clientapi.CalendarCapabilities
		if err := json.Unmarshal(response.Body, &capabilities); err != nil || response.kind() != "node-calendar.capabilities.v1" {
			t.Fatalf("calendar capabilities %s: %v", response.Body, err)
		}
		// No Desktop-app Google client on either node: Google is not configured.
		if capabilities.Version != 1 || !slices.Contains(capabilities.Providers, "caldav") || capabilities.Google.Configured {
			t.Fatalf("calendar capabilities = %s", response.Body)
		}
	}},
	{Route: "/v1/calendar/connections/read", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		response := n.Device(t).calendarCall(t, "/v1/calendar/connections/read", `{"kind":"node-calendar.connections-request.v1"}`)
		if calendarKind(t, response, http.StatusOK) != "node-calendar.connections-result.v1" || !bytes.Contains(response.Body, []byte(`"connections":[]`)) {
			t.Fatalf("connections = %s", response.Body)
		}
	}},
	{Route: "/v1/calendar/connections/configure", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		// A CalDAV server the Node can't reach: the setup reports the failure
		// and leaves no enabled connection.
		wire := fmt.Sprintf(`{"command":{"attendeeAddress":null,"configuration":{"caldav":{"approvedRedirectOrigins":[],"endpoint":"https://calendar.invalid","password":"p","username":"u"}},"expectedGeneration":0,"kind":"caldav","operationID":%q,"sendingMailboxID":null},"kind":"node-calendar.connection-command.v1"}`, conformanceUnique("setup"))
		response := d.calendarCall(t, "/v1/calendar/connections/configure", wire)
		if calendarKind(t, response, http.StatusOK) != "node-calendar.connection-result.v1" || !bytes.Contains(response.Body, []byte(`"state":"failed"`)) || !bytes.Contains(response.Body, []byte(`"enabled":false`)) {
			t.Fatalf("configure to an unreachable server = %s", response.Body)
		}
		connections := d.calendarCall(t, "/v1/calendar/connections/read", `{"kind":"node-calendar.connections-request.v1"}`)
		if bytes.Contains(connections.Body, []byte(`"enabled":true`)) {
			t.Fatalf("connections after a failed setup = %s", connections.Body)
		}
	}},
	{Route: "/v1/calendar/connections/disconnect", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		wire := fmt.Sprintf(`{"connectionID":"4a7f52f8-0b83-4ce5-b4cc-9646a22e84ba","expectedGeneration":1,"kind":"node-calendar.disconnect-command.v1","operationID":%q}`, conformanceUnique("disconnect"))
		response := n.Device(t).calendarCall(t, "/v1/calendar/connections/disconnect", wire)
		if response.Status != http.StatusConflict || response.kind() != "node-calendar.problem.v1" {
			t.Fatalf("disconnecting an unknown connection = %d %s; want 409", response.Status, response.Body)
		}
	}},
	{Route: "/v1/calendar/window", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		response := n.Device(t).calendarCall(t, "/v1/calendar/window", `{"cursor":"","kind":"node-calendar.window-request.v1","window":{"end":"2026-10-26T00:00:00Z","start":"2026-10-25T00:00:00Z","timezone":"Europe/Zurich"}}`)
		if calendarKind(t, response, http.StatusOK) != "node-calendar.window-result.v1" || !bytes.Contains(response.Body, []byte(`"events":[]`)) {
			t.Fatalf("window = %s", response.Body)
		}
	}},
	{Route: "/v1/calendar/event", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		response := n.Device(t).calendarCall(t, "/v1/calendar/event", `{"eventID":"event-001","kind":"node-calendar.event-request.v1"}`)
		// No connection holds the event: a conflict, nothing served.
		if response.Status != http.StatusConflict || response.kind() != "node-calendar.problem.v1" {
			t.Fatalf("unknown event = %d %s", response.Status, response.Body)
		}
	}},
	{Route: "/v1/calendar/invitations", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		plain := d.message(t, "Conformance hello")
		response := d.calendarCall(t, "/v1/calendar/invitations", fmt.Sprintf(`{"kind":"node-calendar.invitation-read-request.v1","messageIDs":[%q]}`, plain.ID))
		if calendarKind(t, response, http.StatusOK) != "node-calendar.invitation-read-result.v1" || !bytes.Contains(response.Body, []byte(`"invitations":[]`)) {
			t.Fatalf("invitations of a plain message = %s", response.Body)
		}
		// The invitation mail's REQUEST is discovered from the message.
		invited := d.message(t, "Conformance invitation")
		var result struct {
			Invitations []struct {
				Method, MessageID, State, Title, UID, Organizer string
			} `json:"invitations"`
		}
		waitForTenant(t, 30*time.Second, "the invitation", func() bool {
			response = d.calendarCall(t, "/v1/calendar/invitations", fmt.Sprintf(`{"kind":"node-calendar.invitation-read-request.v1","messageIDs":[%q]}`, invited.ID))
			result.Invitations = nil
			return response.Status == http.StatusOK && json.Unmarshal(response.Body, &result) == nil && len(result.Invitations) == 1
		})
		invitation := result.Invitations[0]
		if invitation.Method != "REQUEST" || invitation.MessageID != invited.ID || invitation.Title != "Conformance planning" || !strings.HasPrefix(invitation.UID, "conformance-") {
			t.Fatalf("invitation = %s", response.Body)
		}
	}},
	{Route: "/v1/calendar/commands", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		operation := conformanceUnique("command")
		wire := fmt.Sprintf(`{"command":{"connectionID":"4a7f52f8-0b83-4ce5-b4cc-9646a22e84ba","edit":{"end":{"kind":"date_time","timezone":"Europe/Zurich","value":"2026-10-25T10:30:00"},"location":"Office","notes":"Updated","start":{"kind":"date_time","timezone":"Europe/Zurich","value":"2026-10-25T09:30:00"},"title":"Updated Planning"},"eventID":"event-001","generation":1,"invitationID":"","operationID":%q,"revision":"revision-001","scope":"occurrence"},"kind":"node-calendar.command-request.v1"}`, operation)
		response := d.calendarCall(t, "/v1/calendar/commands", wire)
		defer func() {
			receipts := d.calendarCall(t, "/v1/calendar/operations/read", fmt.Sprintf(`{"kind":"node-calendar.operation-read-request.v1","operationIDs":[%q]}`, operation))
			if !bytes.Contains(receipts.Body, []byte(`"unknownOperationIDs":[`+strconv.Quote(operation)+`]`)) {
				t.Fatalf("a refused command left a receipt: %s", receipts.Body)
			}
		}()
		// No such connection: refused before any provider call, and no
		// receipt is recorded for the operation.
		if response.Status != http.StatusConflict || response.kind() != "node-calendar.problem.v1" {
			t.Fatalf("command on an unknown connection = %d %s", response.Status, response.Body)
		}
	}},
	{Route: "/v1/calendar/operations/read", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		id := conformanceUnique("operation")
		response := n.Device(t).calendarCall(t, "/v1/calendar/operations/read", fmt.Sprintf(`{"kind":"node-calendar.operation-read-request.v1","operationIDs":[%q]}`, id))
		if calendarKind(t, response, http.StatusOK) != "node-calendar.operation-read-result.v1" || !bytes.Contains(response.Body, []byte(`"unknownOperationIDs":[`+strconv.Quote(id)+`]`)) {
			t.Fatalf("operations = %s", response.Body)
		}
	}},

	// ——— Account trust (account_trust.v1) and the join routes ———
	{Route: "/v1/trust/chain", Method: http.MethodGet, Capability: "account_trust.v1", Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		chain := d.trustChain(t)
		status := decoded(t, clientapi.DecodeStatusResultV1, d.expect(t, http.StatusOK, http.MethodGet, "/v1/status", nil))
		// The chain from genesis ends at the head status reports, one entry
		// per revision, and labels the owner.
		if uint64(len(chain.entries)) != chain.head.Revision || status.TrustHead == nil || status.TrustHead.Revision != strconv.FormatUint(chain.head.Revision, 10) ||
			status.TrustHead.CommitDigest != base64.RawURLEncoding.EncodeToString(chain.head.CommitDigest[:]) || chain.labels[d.client.String()] != "Olha's MacBook Pro" {
			t.Fatalf("chain of %d entries to %+v, labels %v; status head %+v", len(chain.entries), chain.head, chain.labels, status.TrustHead)
		}
		// A page after the genesis commit holds the rest.
		digest := chain.entries[0].CommitDigest()
		after := d.expect(t, http.StatusOK, http.MethodGet, "/v1/trust/chain?afterEpoch=1&afterRevision=1&afterCommitDigest="+base64.RawURLEncoding.EncodeToString(digest[:]), nil)
		_, fields := d.signedDocument(t, after)
		var entries []json.RawMessage
		if json.Unmarshal(fields["entries"], &entries) != nil || len(entries) != len(chain.entries)-1 {
			t.Fatalf("chain after genesis = %v", fields)
		}
		expectTrustProblem(t, d.do(t, http.MethodGet, "/v1/trust/chain?after=nowhere", nil), http.StatusBadRequest, "invalid")
	}},
	{Route: "/v1/node/descriptor", Method: http.MethodGet, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		kind, fields := d.signedDocument(t, d.expect(t, http.StatusOK, http.MethodGet, "/v1/node/descriptor", nil))
		var nodeID string
		if json.Unmarshal(fields["nodeID"], &nodeID) != nil || nodeID != d.node.String() || !bytes.Contains(fields["endpoints"], []byte(strings.TrimSuffix("https://"+d.audience, ":443"))) {
			t.Fatalf("descriptor %s = %v", kind, fields)
		}
	}},
	{Route: "/v1/trust/join-offers", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		join := d.joinDevice(t)
		var registered struct{ Kind, OfferID string }
		if join.registered.Status != http.StatusOK || json.Unmarshal(join.registered.Body, &registered) != nil || registered.Kind != "node.join-offer-registered.v1" || registered.OfferID != join.offerPath() {
			t.Fatalf("offer registration = %d %s", join.registered.Status, join.registered.Body)
		}
	}},
	{Route: "/v1/trust/join-offers/{offerID}", Method: http.MethodGet, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		join := d.joinDevice(t)
		// Open until a device asks with the code, then requested with the
		// pending device.
		if join.openState.Status != http.StatusOK || !bytes.Contains(join.openState.Body, []byte(`"state":"waiting"`)) {
			t.Fatalf("offer before the request = %d %s", join.openState.Status, join.openState.Body)
		}
		if !bytes.Contains(join.requested.Body, []byte(`"pending"`)) {
			t.Fatalf("offer after the request = %s", join.requested.Body)
		}
		expectTrustProblem(t, d.do(t, http.MethodGet, "/v1/trust/join-offers/"+uuid.NewString(), nil), http.StatusNotFound, "not-found")
	}},
	{Route: "/v1/join/requests", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		join := d.joinDevice(t)
		// Unauthenticated: a wrong MAC is refused, the right one answered with
		// the Node's signed receipt.
		expectTrustProblem(t, join.badMAC, http.StatusUnprocessableEntity, "refused")
		if kind, _ := d.signedDocument(t, join.receipt); join.receipt.Status != http.StatusOK || kind != "node.join-receipt.v2" {
			t.Fatalf("join request = %d %s", join.receipt.Status, join.receipt.Body)
		}
	}},
	{Route: "/v1/trust/commits", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		join := d.joinDevice(t)
		var result struct {
			Head struct{ Revision string } `json:"head"`
			Kind string                    `json:"kind"`
		}
		if join.commit.Status != http.StatusOK || json.Unmarshal(join.commit.Body, &result) != nil || result.Kind != "node.trust-commit-result.v1" || result.Head.Revision != strconv.FormatUint(join.before.Revision+1, 10) {
			t.Fatalf("commit = %d %s", join.commit.Status, join.commit.Body)
		}
		// The same commit again converges on the same head.
		if join.replay.Status != http.StatusOK || !bytes.Equal(join.replay.Body, join.commit.Body) {
			t.Fatalf("replayed commit = %d %s", join.replay.Status, join.replay.Body)
		}
		chain := d.trustChain(t)
		if chain.head.Revision != join.before.Revision+1 || chain.labels[join.device.client.String()] != join.label {
			t.Fatalf("chain after the admission = %+v %v", chain.head, chain.labels)
		}
		// A commit the chain already holds, sent on an old parent, converges
		// on the current head too.
		parentWire, _ := trust.EncodeTrustCheckpointWire(join.before)
		old := trusttest.CommitRequest(join.before, mustEntryWire(t, chain.entries[0]))
		_ = parentWire
		if response := d.do(t, http.MethodPost, "/v1/trust/commits", old); response.Status != http.StatusOK || !bytes.Contains(response.Body, []byte(`"revision":"`+strconv.FormatUint(chain.head.Revision, 10)+`"`)) {
			t.Fatalf("an already-held commit = %d %s", response.Status, response.Body)
		}
	}},
	{Route: "/v1/join/requests/{offerID}", Method: http.MethodGet, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		join := d.joinDevice(t)
		_, pending := d.signedDocument(t, join.pendingState)
		_, admitted := d.signedDocument(t, join.admitted)
		if string(pending["state"]) == `"admitted"` || string(admitted["state"]) != `"admitted"` {
			t.Fatalf("join status before %s, after %s", pending["state"], admitted["state"])
		}
		// The admitted device is served with its own key.
		status := decoded(t, clientapi.DecodeStatusResultV1, join.device.expect(t, http.StatusOK, http.MethodGet, "/v1/status", nil))
		if status.TrustHead == nil || status.TrustHead.Revision != strconv.FormatUint(join.before.Revision+1, 10) {
			t.Fatalf("joined device's status = %+v", status)
		}
	}},

	// ——— Recovery key (recovery_key.v1): proof-signed, no session ———
	{Route: "/v1/recovery/chain", Method: http.MethodPost, Capability: "recovery_key.v1", Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		key := d.addRecoveryKey(t)
		defer d.removeDevice(t, key.id)
		response := d.raw(t, http.MethodPost, "/v1/recovery/chain", key.chainRequest(t, key.signing, d.audience))
		if kind, fields := d.signedDocument(t, response); response.Status != http.StatusOK || kind != accounttrust.ChainPageKind || !bytes.Contains(fields["entries"], []byte(`"recovery"`)) {
			t.Fatalf("recovery chain = %d %s", response.Status, response.Body)
		}
		// A wrong proof and an unknown ID look the same.
		stranger, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		wrong := d.raw(t, http.MethodPost, "/v1/recovery/chain", key.chainRequest(t, stranger, d.audience))
		expectTrustProblem(t, wrong, http.StatusNotFound, "not-found")
		unknown := *key
		unknown.id = uuidDeviceID(t)
		other := d.raw(t, http.MethodPost, "/v1/recovery/chain", unknown.chainRequest(t, stranger, d.audience))
		if other.Status != wrong.Status || !bytes.Equal(other.Body, wrong.Body) {
			t.Fatalf("unknown ID = %d %s; wrong proof = %d %s", other.Status, other.Body, wrong.Status, wrong.Body)
		}
		// Another tenant knows nothing of this key.
		if hood, ok := n.(conformanceNeighbourhood); ok {
			for _, neighbour := range hood.Neighbours() {
				expectTrustProblem(t, neighbour.raw(t, http.MethodPost, "/v1/recovery/chain", key.chainRequest(t, key.signing, neighbour.audience)), http.StatusNotFound, "not-found")
			}
		}
	}},
	{Route: "/v1/recovery/use", Method: http.MethodPost, Capability: "recovery_key.v1", Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		key := d.addRecoveryKey(t)
		before := d.trustChain(t)
		phone := d.buildRecoveryUse(t, key, before)
		// Signed by anyone but the key: as if it did not exist, the head stays.
		forged := d.buildRecoveryUseSignedBy(t, key, before, d.key)
		expectTrustProblem(t, d.raw(t, http.MethodPost, "/v1/recovery/use", forged.body), http.StatusNotFound, "not-found")
		if chain := d.trustChain(t); chain.head != before.head {
			t.Fatalf("a forged use moved the head to %+v", chain.head)
		}
		// Sent as an ordinary commit, it is refused.
		commit, _ := json.Marshal(map[string]any{"kind": "node.trust-commit-request.v2", "parent": phone.parent, "entry": phone.entry})
		expectTrustProblem(t, d.do(t, http.MethodPost, "/v1/trust/commits", commit), http.StatusForbidden, "not-signer")

		response := d.raw(t, http.MethodPost, "/v1/recovery/use", phone.body)
		if kind, _ := d.signedDocument(t, response); response.Status != http.StatusOK || kind != "node.recovery-receipt.v1" {
			t.Fatalf("use = %d %s", response.Status, response.Body)
		}
		// The same body again answers the receipt.
		if repeat := d.raw(t, http.MethodPost, "/v1/recovery/use", phone.body); repeat.Status != http.StatusOK {
			t.Fatalf("repeat = %d %s", repeat.Status, repeat.Body)
		}
		// The new device is served with its own key, the old ones keep working,
		// and the key is gone.
		status := decoded(t, clientapi.DecodeStatusResultV1, phone.device.expect(t, http.StatusOK, http.MethodGet, "/v1/status", nil))
		if status.TrustHead == nil || status.TrustHead.Revision != strconv.FormatUint(before.head.Revision+1, 10) {
			t.Fatalf("new device's status = %+v", status)
		}
		d.expect(t, http.StatusOK, http.MethodGet, "/v1/status", nil)
		expectTrustProblem(t, d.raw(t, http.MethodPost, "/v1/recovery/chain", key.chainRequest(t, key.signing, d.audience)), http.StatusNotFound, "not-found")
		chain := d.trustChain(t)
		if chain.labels[phone.device.client.String()] != "Recovered iPhone" {
			t.Fatalf("labels = %v", chain.labels)
		}
		// Leave the account as the next case expects it.
		d.removeDevice(t, phone.device.client)
	}},

	{Route: "/v1/trust/recovery-confirm", Method: http.MethodPost, Capability: "recovery_key.v1", Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		chain := d.trustChain(t)
		parentWire, _ := trust.EncodeTrustCheckpointWire(chain.head)
		body, _ := json.Marshal(map[string]any{"kind": "node.recovery-confirm-request.v1", "head": json.RawMessage(parentWire)})
		response := d.expect(t, http.StatusOK, http.MethodPost, "/v1/trust/recovery-confirm", body)
		if !bytes.Contains(response.Body, []byte(`"node.recovery-confirm-result.v1"`)) {
			t.Fatalf("confirm = %s", response.Body)
		}
		stale := chain.head
		stale.Revision++
		staleWire, _ := trust.EncodeTrustCheckpointWire(stale)
		wrong, _ := json.Marshal(map[string]any{"kind": "node.recovery-confirm-request.v1", "head": json.RawMessage(staleWire)})
		expectTrustProblem(t, d.do(t, http.MethodPost, "/v1/trust/recovery-confirm", wrong), http.StatusConflict, "stale-parent")
		// Only a device: no session, no confirmation.
		if unsigned := d.raw(t, http.MethodPost, "/v1/trust/recovery-confirm", body); unsigned.Status == http.StatusOK {
			t.Fatalf("an unsigned confirm = %d", unsigned.Status)
		}
	}},

	// ——— Central link (central_link.v1) and push tokens ———
	{Route: "/v1/central/link-challenge", Method: http.MethodPost, Capability: "central_link.v1", Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		response := d.expect(t, http.StatusOK, http.MethodPost, "/v1/central/link-challenge", nil)
		challenge, err := linkwire.DecodeChallengeResult(response.Body)
		// No Central is configured on either node: the challenge names none.
		if err != nil || challenge.CentralOrigin != "" {
			t.Fatalf("link challenge = %s, %v", response.Body, err)
		}
	}},
	{Route: "/v1/central/link", Method: http.MethodPut, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		// Closest effect: an install needs Central's signed link, which no
		// test Central provides here; a malformed one is refused and no link
		// appears.
		response := d.do(t, http.MethodPut, "/v1/central/link", []byte(`{"kind":"node.link-install.v1"}`))
		expectLinkProblem(t, response, http.StatusBadRequest, "invalid")
		if status := decoded(t, clientapi.DecodeStatusResultV1, d.expect(t, http.StatusOK, http.MethodGet, "/v1/status", nil)); status.CentralLink != nil {
			t.Fatalf("status reports a link: %s", status.CentralLink)
		}
	}},
	{Route: "/v1/central/link", Method: http.MethodDelete, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		// Turning off a Node with no link answers its state: off.
		response := d.expect(t, http.StatusOK, http.MethodDelete, "/v1/central/link", nil)
		if !bytes.Contains(response.Body, []byte(`"state":"off"`)) {
			t.Fatalf("turn off = %s", response.Body)
		}
	}},
	{Route: "/v1/central/link/deletion-order", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		// Closest effect: there is no link to order deleted.
		expectLinkProblem(t, d.do(t, http.MethodPost, "/v1/central/link/deletion-order", nil), http.StatusNotFound, "no-link")
	}},
	{Route: "/v1/devices/self/push-token", Method: http.MethodPut, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		join := d.joinDevice(t)
		chain := d.trustChain(t)
		token := func(head trust.TrustCheckpoint) []byte {
			agreement, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			wire, err := linkwire.PushToken{AgreementPublicKey: elliptic.Marshal(elliptic.P256(), agreement.X, agreement.Y), Transport: linkwire.TransportAPNs, Token: bytes.Repeat([]byte{7}, 32), Environment: "sandbox", Topic: "com.plainpost.ios", TrustHead: head}.Encode()
			if err != nil {
				t.Fatal(err)
			}
			return wire
		}
		// The joined iPhone registers its token at the current head; with no
		// link the Node holds it, waiting to register it with Central.
		response := join.device.expect(t, http.StatusOK, http.MethodPut, "/v1/devices/self/push-token", token(chain.head))
		if state, err := linkwire.DecodePushTokenResult(response.Body); err != nil || state != linkwire.PushTokenWaiting {
			t.Fatalf("push token = %s, %v", response.Body, err)
		}
		// A Mac has no push token; an unknown head is refused.
		expectLinkProblem(t, d.do(t, http.MethodPut, "/v1/devices/self/push-token", token(chain.head)), http.StatusUnprocessableEntity, "platform")
		unknown := chain.head
		unknown.CommitDigest[0] ^= 1
		expectLinkProblem(t, join.device.do(t, http.MethodPut, "/v1/devices/self/push-token", token(unknown)), http.StatusConflict, "unknown-head")
	}},
	{Route: "/v1/devices/self/push-token", Method: http.MethodDelete, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		join := d.joinDevice(t)
		join.device.expect(t, http.StatusNoContent, http.MethodDelete, "/v1/devices/self/push-token", nil)
	}},

	// ——— Tenant admin (multi only: the admin listener does not exist in single mode) ———
	{Route: "/admin/v1/erasures", Method: http.MethodGet, Run: func(t *testing.T, n conformanceNode) {
		if conformanceMode(n) == tenant.Single {
			// A self-hosted Node has no tenant admin listener: config
			// refuses it, so the route cannot exist.
			singleNodeEnvironment(t)
			t.Setenv("PLAINPOST_NODE_TENANT_ADMIN_ADDR", "127.0.0.1:8082")
			if _, err := config.Load(); err == nil || err.Error() != "PLAINPOST_NODE_TENANT_ADMIN_ADDR requires PLAINPOST_NODE_TENANCY=multi" {
				t.Fatalf("config.Load() with a tenant admin address on a single node = %v", err)
			}
			return
		}
		admin := n.(conformanceAdmin).Admin()
		response := adminRequest(t, admin, http.MethodGet, "/admin/v1/erasures?phase=provider_drained", "")
		if response.Code != http.StatusOK {
			t.Fatalf("GET phase=provider_drained = %d %s", response.Code, response.Body)
		}
		var listed struct {
			Erasures []struct{ ID, Phase, RequestedAt string }
			Kind     string
		}
		if err := json.Unmarshal(response.Body.Bytes(), &listed); err != nil || listed.Kind != "node-admin.erasures.v1" {
			t.Fatalf("erasures = %s, %v", response.Body, err)
		}
		for _, entry := range listed.Erasures {
			if entry.Phase != "provider_drained" {
				t.Fatalf("entry %+v is not provider_drained", entry)
			}
		}
		if bogus := adminRequest(t, admin, http.MethodGet, "/admin/v1/erasures?phase=bogus", ""); bogus.Code != http.StatusBadRequest {
			t.Fatalf("GET phase=bogus = %d %s; want 400", bogus.Code, bogus.Body)
		}
	}},

	{Route: "/admin/v1/tenants/{id}/erase-schedule", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		if conformanceMode(n) == tenant.Single {
			// No tenant admin listener on a self-hosted Node (the erasures
			// case proves config refuses one), so no schedule can be set.
			return
		}
		hosting := n.(conformanceAdminTenant)
		admin, path := hosting.Admin(), "/admin/v1/tenants/"+hosting.TenantID().String()+"/erase-schedule"
		schedule := uuid.NewString()
		erasesAt := time.Now().UTC().Truncate(time.Second).Add(7 * 24 * time.Hour).Format(time.RFC3339)
		body := `{"erasesAt":"` + erasesAt + `","id":"` + schedule + `","kind":"node-admin.erase-schedule-request.v1","reason":"start_over"}`
		set := adminRequest(t, admin, http.MethodPost, path, body)
		if set.Code != http.StatusCreated || !strings.Contains(set.Body.String(), `"state":"scheduled"`) || !strings.Contains(set.Body.String(), `"erasesAt":"`+erasesAt+`"`) {
			t.Fatalf("set = %d %s", set.Code, set.Body)
		}
		if retry := adminRequest(t, admin, http.MethodPost, path, body); retry.Code != http.StatusOK || retry.Body.String() != set.Body.String() {
			t.Fatalf("retry = %d %s", retry.Code, retry.Body)
		}
		if read := adminRequest(t, admin, http.MethodGet, path, ""); read.Code != http.StatusOK || read.Body.String() != set.Body.String() {
			t.Fatalf("GET = %d %s", read.Code, read.Body)
		}
		cleared := adminRequest(t, admin, http.MethodDelete, path, "")
		if cleared.Code != http.StatusOK || !strings.Contains(cleared.Body.String(), `"state":"cancelled"`) || !strings.Contains(cleared.Body.String(), `"cancelledAt":`) {
			t.Fatalf("DELETE = %d %s", cleared.Code, cleared.Body)
		}
		if again := adminRequest(t, admin, http.MethodDelete, path, ""); again.Code != http.StatusNotFound {
			t.Fatalf("second DELETE = %d %s", again.Code, again.Body)
		}
		if revived := adminRequest(t, admin, http.MethodPost, path, body); revived.Code != http.StatusConflict || revived.Body.String() != `{"code":"erase_schedule_cancelled","kind":"node-admin.problem.v1"}` {
			t.Fatalf("set of the cleared ID = %d %s", revived.Code, revived.Body)
		}
	}},
	{Route: clientapi.EraseScheduleCancelPath, Method: http.MethodPost, Capability: clientapi.EraseScheduleCapability, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		body := []byte(`{"kind":"node-account.erase-schedule-cancel-request.v1"}`)
		features := decoded(t, clientapi.DecodeNodeCapabilitiesV1, d.expect(t, http.StatusOK, http.MethodGet, "/v1/capabilities", nil)).Features
		listed := slices.Contains(features, clientapi.EraseScheduleCapability)
		if conformanceMode(n) == tenant.Single {
			// A self-hosted Node can never hold a schedule: the capability
			// is absent and the route does not exist.
			if listed {
				t.Fatalf("a self-hosted Node lists %s", clientapi.EraseScheduleCapability)
			}
			expectProblem(t, d.do(t, http.MethodPost, clientapi.EraseScheduleCancelPath, body), http.StatusNotFound, clientapi.ProblemInvalidRequest, "")
			return
		}
		if !listed {
			t.Fatalf("capabilities %v lack %s", features, clientapi.EraseScheduleCapability)
		}
		hosting := n.(conformanceAdminTenant)
		admin, tenantPath := hosting.Admin(), "/admin/v1/tenants/"+hosting.TenantID().String()
		// The operator schedules a start-over erase over the admin listener.
		schedule := uuid.NewString()
		due := time.Now().UTC().Truncate(time.Second).Add(7 * 24 * time.Hour)
		set := adminRequest(t, admin, http.MethodPost, tenantPath+"/erase-schedule", `{"erasesAt":"`+due.Format(time.RFC3339)+`","id":"`+schedule+`","kind":"node-admin.erase-schedule-request.v1","reason":"start_over"}`)
		if set.Code != http.StatusCreated {
			t.Fatalf("set = %d %s", set.Code, set.Body)
		}
		// A member device sees it in status (within the directory TTL on
		// the process that holds the tenant), with the lifecycle unchanged.
		want := `"eraseScheduleReason":"start_over","eraseScheduledAt":"` + due.Format(time.RFC3339) + `"`
		waitForTenant(t, 30*time.Second, "status shows the erase schedule", func() bool {
			response := d.expect(t, http.StatusOK, http.MethodGet, "/v1/status", nil)
			return bytes.Contains(response.Body, []byte(want))
		})
		status := decoded(t, clientapi.DecodeStatusResultV1, d.expect(t, http.StatusOK, http.MethodGet, "/v1/status", nil))
		if status.Hosted == nil || status.Hosted.State != tenant.Active || status.Hosted.EraseSchedule == nil || !status.Hosted.EraseSchedule.At.Equal(due) || status.Hosted.ErasesAt != nil {
			t.Fatalf("status hosted = %+v", status.Hosted)
		}
		// Shape: only POST with the exact body.
		expectProblem(t, d.do(t, http.MethodGet, clientapi.EraseScheduleCancelPath, nil), http.StatusMethodNotAllowed, clientapi.ProblemInvalidRequest, "")
		expectProblem(t, d.do(t, http.MethodPost, clientapi.EraseScheduleCancelPath, []byte(`{}`)), http.StatusBadRequest, clientapi.ProblemInvalidRequest, "")
		// The device cancels it; its next status shows no schedule.
		cancelled := d.expect(t, http.StatusOK, http.MethodPost, clientapi.EraseScheduleCancelPath, body)
		if string(cancelled.Body) != `{"kind":"node-account.erase-schedule-cancel-result.v1","state":"cancelled"}` || cancelled.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("cancel = %s %v", cancelled.Body, cancelled.Header)
		}
		if after := d.expect(t, http.StatusOK, http.MethodGet, "/v1/status", nil); bytes.Contains(after.Body, []byte("eraseSchedule")) {
			t.Fatalf("status after the cancel = %s", after.Body)
		}
		// A second tap is harmless.
		if again := d.expect(t, http.StatusOK, http.MethodPost, clientapi.EraseScheduleCancelPath, body); string(again.Body) != `{"kind":"node-account.erase-schedule-cancel-result.v1","state":"none"}` {
			t.Fatalf("second cancel = %s", again.Body)
		}
		// The operator's scheduled erase is now refused and writes nothing.
		erase := adminRequest(t, admin, http.MethodPost, tenantPath+"/erase", `{"eraseScheduleID":"`+schedule+`","kind":"node-admin.erase-request.v1"}`)
		if erase.Code != http.StatusConflict || erase.Body.String() != `{"code":"erase_schedule_cancelled","kind":"node-admin.problem.v1"}` {
			t.Fatalf("scheduled erase after the cancel = %d %s", erase.Code, erase.Body)
		}
		if read := adminRequest(t, admin, http.MethodGet, tenantPath, ""); !strings.Contains(read.Body.String(), `"lifecycle":"active"`) || strings.Contains(read.Body.String(), `"erase"`) {
			t.Fatalf("tenant after the refused erase = %d %s", read.Code, read.Body)
		}
		if read := adminRequest(t, admin, http.MethodGet, tenantPath+"/erase-schedule", ""); read.Code != http.StatusOK || !strings.Contains(read.Body.String(), `"state":"cancelled"`) {
			t.Fatalf("schedule after the cancel = %d %s", read.Code, read.Body)
		}
	}},

	// ——— Installation operations (single only; multi refuses) ———
	{Route: "/v1/operations/backup", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		response := d.do(t, http.MethodPost, "/v1/operations/backup", encoded(t, clientapi.EncodeBackupRequestV1, clientapi.BackupRequest{}))
		if conformanceMode(n) == tenant.Multi {
			expectProblem(t, response, http.StatusForbidden, clientapi.ProblemInvalidRequest, clientapi.ReasonProviderMethodUnavailable)
			return
		}
		// The single node runs runNode's assembly without cfg.Production,
		// which alone assembles the backup and erase owners (and their fixed
		// /usr/bin/pg_dump): the route answers unavailable and nothing is
		// written. Closest effect: the status still reports no backup.
		expectProblem(t, response, http.StatusServiceUnavailable, clientapi.ProblemUnavailable, "")
		if status := decoded(t, clientapi.DecodeStatusResultV1, d.expect(t, http.StatusOK, http.MethodGet, "/v1/status", nil)); status.Backup == "verified" {
			t.Fatalf("status after an unavailable backup = %+v", status)
		}
	}},
	{Route: "/v1/operations/erase", Method: http.MethodPost, Run: func(t *testing.T, n conformanceNode) {
		d := n.Device(t)
		response := d.do(t, http.MethodPost, "/v1/operations/erase", encoded(t, clientapi.EncodeEraseRequestV1, clientapi.EraseRequest{Confirmation: clientapi.EraseConfirmation}))
		if conformanceMode(n) == tenant.Multi {
			expectProblem(t, response, http.StatusForbidden, clientapi.ProblemInvalidRequest, clientapi.ReasonProviderMethodUnavailable)
			// Nothing was erased: the tenant still serves its mail.
			d.message(t, "Conformance hello")
			return
		}
		// As for backup: unavailable without the production owners, and the
		// Node still serves the account's mail.
		expectProblem(t, response, http.StatusServiceUnavailable, clientapi.ProblemUnavailable, "")
		d.message(t, "Conformance hello")
	}},
}

// conformanceRemove removes an account a case added.
func conformanceRemove(t *testing.T, d *conformanceDevice, logical identity.LogicalMailboxID, user string) {
	request := encoded(t, clientapi.EncodeProviderRemoveRequestV1, clientapi.ProviderRemoveRequest{ExpectedProviderIdentity: user, LogicalMailboxID: logical})
	if response := d.do(t, http.MethodPost, "/v1/mail/providers/remove", request); response.Status != http.StatusOK {
		t.Errorf("removing the case's account = %d %s", response.Status, response.Body)
	}
}

// expectTrustProblem requires a node.trust-problem.v1 answer.
func expectTrustProblem(t *testing.T, response conformanceResponse, status int, code string) {
	t.Helper()
	var problem struct{ Code, Kind string }
	if response.Status != status || json.Unmarshal(response.Body, &problem) != nil || problem.Kind != "node.trust-problem.v1" || problem.Code != code {
		t.Fatalf("answer = %d %s; want %d trust problem %s", response.Status, response.Body, status, code)
	}
}

// conformanceRecoveryKey is a recovery key's member identity.
type conformanceRecoveryKey struct {
	id                 identity.DeviceID
	signing, agreement *ecdsa.PrivateKey
}

func uuidDeviceID(t *testing.T) identity.DeviceID {
	t.Helper()
	id, err := identity.ParseDeviceID(uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (k *conformanceRecoveryKey) chainRequest(t *testing.T, signer *ecdsa.PrivateKey, audience string) []byte {
	t.Helper()
	issued := time.Now().UTC().Truncate(time.Second)
	body, err := json.Marshal(map[string]any{"kind": "node.recovery-chain-request.v1", "deviceID": k.id.String(), "issuedAt": issued.Format(time.RFC3339), "proof": base64.RawURLEncoding.EncodeToString(signNodeAccountTest(t, signer, trust.RecoveryChainTranscript(k.id, audience, issued)))})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// addRecoveryKey adds a recovery key for d's person with an admission d
// signs, as the apps do.
func (d *conformanceDevice) addRecoveryKey(t *testing.T) *conformanceRecoveryKey {
	t.Helper()
	signing, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	agreement, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	key := &conformanceRecoveryKey{id: uuidDeviceID(t), signing: signing, agreement: agreement}
	d.addGivenRecoveryKey(t, key)
	return key
}

// device is the key's trust v2 record holder for d's person.
func (k conformanceRecoveryKey) device(d *conformanceDevice) trusttest.Device {
	return trusttest.Device{ID: k.id, PersonID: d.person, Kind: account.RecordKindRecovery, Role: d.role, Signing: k.signing, Agreement: k.agreement}
}

// addGivenRecoveryKey adds key with an admission d signs.
func (d *conformanceDevice) addGivenRecoveryKey(t *testing.T, key *conformanceRecoveryKey) {
	t.Helper()
	chain := d.trustChain(t)
	nodeDevice := trusttest.Device{ID: d.node, Signing: &ecdsa.PrivateKey{PublicKey: ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(d.nodeSigning[1:33]), Y: new(big.Int).SetBytes(d.nodeSigning[33:])}}}
	evidence := trusttest.RecoveryMemberEvidence(d.account, key.device(d), nodeDevice, time.Now())
	next := trusttest.Next(chain.last(), d.self(), trusttest.Change{Kind: account.TransitionV2Admission, Add: []trusttest.Device{key.device(d)}, Evidence: evidence})
	d.expect(t, http.StatusOK, http.MethodPost, "/v1/trust/commits", trusttest.CommitRequest(chain.head, trusttest.Entry(next, evidence)))
}

type conformanceRecoveryUse struct {
	body          []byte
	parent, entry json.RawMessage
	device        *conformanceDevice
}

func (d *conformanceDevice) buildRecoveryUse(t *testing.T, key *conformanceRecoveryKey, chain trustChain) conformanceRecoveryUse {
	t.Helper()
	return d.buildRecoveryUseSignedBy(t, key, chain, key.signing)
}

// buildRecoveryUseSignedBy is the use a new iPhone sends, with authorizer in the
// key's place.
func (d *conformanceDevice) buildRecoveryUseSignedBy(t *testing.T, key *conformanceRecoveryKey, chain trustChain, authorizer *ecdsa.PrivateKey) conformanceRecoveryUse {
	t.Helper()
	signing, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	agreement, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	phone := trusttest.Device{ID: uuidDeviceID(t), PersonID: d.person, Kind: account.RecordKindDevice, Platform: "ios", Role: d.role, Signing: signing, Agreement: agreement}
	signer := key.device(d)
	signer.Signing = authorizer
	evidence := trusttest.RecoveryUseEvidence(d.account, key.id, phone.ID, time.Now())
	next := trusttest.Next(chain.last(), signer, trusttest.Change{Kind: account.TransitionV2Recovery, Add: []trusttest.Device{phone}, Remove: []identity.DeviceID{key.id}, Evidence: evidence})
	entryWire := trusttest.Entry(next, evidence)
	parentWire, _ := trust.EncodeTrustCheckpointWire(chain.head)
	body := trusttest.RecoveryUseRequest(chain.head, entryWire, "Recovered iPhone")
	device := &conformanceDevice{name: d.name + "-recovered", account: d.account, client: phone.ID, node: d.node, epoch: d.epoch, key: signing, audience: d.audience, host: d.host, targets: d.targets,
		platform: "ios", agreement: agreement, person: d.person, role: d.role, nodeSigning: d.nodeSigning, logical: d.logical, authorityEpoch: d.authorityEpoch, user: d.user, server: d.server}
	return conformanceRecoveryUse{body: body, parent: parentWire, entry: entryWire, device: device}
}

// removeDevice removes target with a revocation d signs, as the apps do.
func (d *conformanceDevice) removeDevice(t *testing.T, target identity.DeviceID) {
	t.Helper()
	chain := d.trustChain(t)
	if _, found := trust.MemberV2(chain.last().Members, target); !found {
		t.Fatalf("%s is not a member", target)
	}
	next := trusttest.Next(chain.last(), d.self(), trusttest.Change{Kind: account.TransitionV2Revocation, Remove: []identity.DeviceID{target}})
	d.expect(t, http.StatusOK, http.MethodPost, "/v1/trust/commits", trusttest.CommitRequest(chain.head, trusttest.Entry(next, nil)))
}

// expectLinkProblem requires a Central link problem answer.
func expectLinkProblem(t *testing.T, response conformanceResponse, status int, code string) {
	t.Helper()
	if response.Status != status || !bytes.Contains(response.Body, []byte(`"`+code+`"`)) {
		t.Fatalf("answer = %d %s; want %d link problem %s", response.Status, response.Body, status, code)
	}
}

func mustEntryWire(t *testing.T, entry trust.HistoryEntryV2) []byte {
	t.Helper()
	wire, err := trust.EncodeHistoryEntryV2(entry)
	if err != nil {
		t.Fatal(err)
	}
	return wire
}

// searchSettings is the device's GET /v1/search/settings.
func (d *conformanceDevice) searchSettings(t *testing.T) clientapi.SearchSettingsResult {
	t.Helper()
	return decoded(t, clientapi.DecodeSearchSettingsV1, d.expect(t, http.StatusOK, http.MethodGet, "/v1/search/settings", nil))
}

// waitSearchSettled waits until no mail account of the device's is being
// reindexed, and returns the settings then.
func (d *conformanceDevice) waitSearchSettled(t *testing.T) clientapi.SearchSettingsResult {
	t.Helper()
	var settings clientapi.SearchSettingsResult
	waitForTenant(t, 90*time.Second, d.name+" search rebuild", func() bool {
		settings = d.searchSettings(t)
		return !slices.ContainsFunc(settings.Accounts, func(account clientapi.SearchAccountState) bool { return account.Rebuilding })
	})
	return settings
}

func searchAccountState(settings clientapi.SearchSettingsResult, logical identity.LogicalMailboxID) (clientapi.SearchAccountState, bool) {
	for _, account := range settings.Accounts {
		if account.LogicalMailboxID == logical {
			return account, true
		}
	}
	return clientapi.SearchAccountState{}, false
}

// searchFindsInBody is whether the Node's own index of the device's seeded
// account finds "invited", a word only in the seeded invitation's body. The
// device's provider is blind for the search (every text search answers no
// messages), so with the body index on or off a hit can only come from the
// index: a headers-only index that holds body words is caught.
//
// It searches alone in its second, before and after: a search v2 chain is
// its query and the second its first page was issued in, and the provider
// gate answers a chain it already asked from its cache, so a shared second
// would let a cached (or this blind) provider answer stand for another
// search's.
func (d *conformanceDevice) searchFindsInBody(t *testing.T) bool {
	t.Helper()
	nextSecond := func() { time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second))) }
	nextSecond()
	defer nextSecond()
	d.server.SetSearchBlind(true)
	defer d.server.SetSearchBlind(false)
	page, _ := d.searchV2(t, "invited", 50, "")
	return searchHasSubject(page, "Conformance invitation")
}

// searchV2 is the device's search v2 of its seeded mail account. Every hit
// names that account as its owner.
func (d *conformanceDevice) searchV2(t *testing.T, query string, limit uint16, after string) (clientapi.SearchPage, bool) {
	t.Helper()
	request := encoded(t, clientapi.EncodeSearchRequestV2, clientapi.SearchRequest{After: after, Limit: limit, Query: query, LogicalMailboxIDs: []identity.LogicalMailboxID{d.logical}})
	response := d.expect(t, http.StatusOK, http.MethodPost, "/v1/search", request)
	page, bodySearched, err := clientapi.DecodeSearchPageV2(response.Body)
	if err != nil {
		t.Fatalf("decode v2 page %s: %v", response.Body, err)
	}
	if len(page.Owners) != len(page.Messages) || slices.ContainsFunc(page.Owners, func(owner identity.LogicalMailboxID) bool { return owner != d.logical }) {
		t.Fatalf("v2 page owners %v for %d messages; want each the searched account %v", page.Owners, len(page.Messages), d.logical)
	}
	return page, bodySearched
}

func searchHasSubject(page clientapi.SearchPage, subject string) bool {
	return slices.ContainsFunc(page.Messages, func(message clientapi.Message) bool { return message.Subject == subject })
}

// setSearchOverride sets the device's mail account's override and waits for
// its rebuild; restore puts back the original override and waits again.
func (d *conformanceDevice) setSearchOverride(t *testing.T, override string) (restore func()) {
	t.Helper()
	before := d.waitSearchSettled(t)
	original, found := searchAccountState(before, d.logical)
	if !found {
		t.Fatalf("search settings %+v lack the device's account", before)
	}
	put := func(value string) {
		update := clientapi.SearchSettingsUpdateRequest{BodyIndex: before.BodyIndex, Accounts: []clientapi.SearchAccountOverride{{LogicalMailboxID: d.logical, Override: value}}}
		d.expect(t, http.StatusOK, http.MethodPut, "/v1/search/settings", encoded(t, clientapi.EncodeSearchSettingsUpdateV1, update))
		d.waitSearchSettled(t)
	}
	put(override)
	return func() {
		put(original.Override)
		if after := d.waitSearchSettled(t); !slices.Equal(after.Accounts, before.Accounts) || after.BodyIndex != before.BodyIndex {
			t.Errorf("restored search settings %+v; want %+v", after, before)
		}
	}
}

// neighbourSearchWatch is, in multi mode, what each neighbour tenant had
// before a search case: its settings and how many provider text searches
// its fake provider has seen.
type neighbourSearchWatch struct {
	neighbours []*conformanceDevice
	settings   []clientapi.SearchSettingsResult
	literals   []int
}

func watchNeighbourSearches(t *testing.T, n conformanceNode) neighbourSearchWatch {
	t.Helper()
	var watch neighbourSearchWatch
	if hood, ok := n.(conformanceNeighbourhood); ok {
		watch.neighbours = hood.Neighbours()
	}
	for _, neighbour := range watch.neighbours {
		watch.settings = append(watch.settings, neighbour.searchSettings(t))
		watch.literals = append(watch.literals, len(neighbour.server.SearchLiterals()))
	}
	return watch
}

// check requires that no neighbour's provider was asked to search and no
// neighbour's settings moved.
func (watch neighbourSearchWatch) check(t *testing.T) {
	t.Helper()
	for index, neighbour := range watch.neighbours {
		if got := neighbour.server.SearchLiterals()[watch.literals[index]:]; len(got) != 0 {
			t.Fatalf("neighbour %s provider searched %q", neighbour.name, got)
		}
		if after := neighbour.searchSettings(t); !slices.Equal(after.Accounts, watch.settings[index].Accounts) || after.BodyIndex != watch.settings[index].BodyIndex {
			t.Fatalf("neighbour %s settings %+v → %+v", neighbour.name, watch.settings[index], after)
		}
	}
}

// singleNodeEnvironment is the least environment under which config.Load
// accepts a self-hosted development Node.
func singleNodeEnvironment(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	masterKey, databaseURL := filepath.Join(dir, "master.key"), filepath.Join(dir, "database-url")
	if err := os.WriteFile(masterKey, []byte("0123456789abcdefghijklmnopqrstuv"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(databaseURL, []byte("postgres://user:pw@db/plainpost?sslmode=require"), 0o600); err != nil {
		t.Fatal(err)
	}
	cert, key := filepath.Join(dir, "client.crt"), filepath.Join(dir, "client.key")
	for _, path := range []string{cert, key} {
		if err := os.WriteFile(path, []byte("placeholder"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, value := range map[string]string{
		"PLAINPOST_NODE_ENV": "development", "PLAINPOST_NODE_DATA_DIR": dataDir,
		"PLAINPOST_NODE_MASTER_KEY_FILE": masterKey, "PLAINPOST_NODE_MASTER_KEY_VERSION": "1",
		"PLAINPOST_NODE_DATABASE_URL_FILE": databaseURL, "PLAINPOST_NODE_ATTACHMENT_STORAGE": "filesystem",
		"PLAINPOST_NODE_ATTACHMENT_DIR": filepath.Join(dataDir, "attachments"), "PLAINPOST_NODE_ATTACHMENT_QUOTA_BYTES": "104857600",
		"PLAINPOST_NODE_CLIENT_ADDR": "127.0.0.1:8080", "PLAINPOST_NODE_ADMIN_ADDR": "127.0.0.1:8081",
		"PLAINPOST_NODE_METRICS_ADDR": "127.0.0.1:9090", "PLAINPOST_NODE_METRICS_PRIVATE_NETWORK": "disabled",
		"PLAINPOST_NODE_CLIENT_TLS_CERT_FILE": cert, "PLAINPOST_NODE_CLIENT_TLS_KEY_FILE": key,
		"PLAINPOST_NODE_ENROLLMENT_ENDPOINT": "https://node.tailnet.ts.net:8443", "PLAINPOST_NODE_DEBUG": "disabled",
	} {
		t.Setenv(name, value)
	}
}

func conformanceConversationWrite(scope, key, kind, owner string, visibility convobjects.Visibility, base, payload string) convobjects.Write {
	id := convobjects.SingleObjectID(scope, kind, owner, key)
	return convobjects.Write{ObjectID: id, Scope: scope, ConversationKey: key, Keys: []string{key}, ObjectKind: kind, Owner: owner, Visibility: visibility,
		BaseRevision: base, Actor: json.RawMessage(`{"surface":"conformance"}`), Payload: []byte(payload)}
}

func conformanceConversationRequest(t *testing.T, write convobjects.Write) []byte {
	t.Helper()
	raw, err := convobjects.WriteRequest{OperationID: conformanceUnique("op"), Write: write}.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func conformanceConversationChanges(t *testing.T, scope string, since uint64) []byte {
	t.Helper()
	raw, err := convobjects.ChangesRequest{Scope: scope, Since: since, Limit: convobjects.MaxPageSize}.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// conformanceForeignMailbox is a logical mailbox no conformance account holds.
func conformanceForeignMailbox(t *testing.T) identity.LogicalMailboxID {
	t.Helper()
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0xfe}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return logical
}
