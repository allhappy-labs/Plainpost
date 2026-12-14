package clientapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
	"github.com/allhappy-labs/plainpost/services/protocol/handshake"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

// listingCap is the response cap every client reads a Node answer under (the core's transport.MaxResponseBytes,
// Swift's NodeTLSClient.maximumResponseBytes).
const listingCap = 1 << 20

// fakeScheduledJobReader holds stored jobs as postgres.Repository.ScheduledJobs reads them (storedJobView).
type fakeScheduledJobReader struct{ jobs []scheduler.JobView }

func (f fakeScheduledJobReader) ScheduledJobs(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, kind string) ([]scheduler.JobView, error) {
	listed := []scheduler.JobView{}
	for _, job := range f.jobs {
		if job.Kind == kind {
			listed = append(listed, job)
		}
	}
	return listed, nil
}

// storedJobView is the repository's view of a stored job: every job's size, a bulk_mail job's digest, and its payload
// only when the listing reads it (scheduler.ListsPayload). TestLiveScheduledJobsSummariseBulkPayloads pins the SQL.
func storedJobView(id, kind, state string, due time.Time, payload []byte) scheduler.JobView {
	view := scheduler.JobView{ID: id, Kind: kind, DueAt: due, State: state, PayloadBytes: len(payload)}
	if scheduler.ListsPayload(kind, len(payload)) {
		view.Payload = payload
	}
	if kind == scheduler.KindBulkMail {
		sum := sha256.Sum256(payload)
		view.PayloadDigest = sum[:]
	}
	return view
}

func scheduledJobListingService(jobs []scheduler.JobView) (*Service, sessionauth.Principal) {
	principal := clientAPIHTTPPrincipalForPolicy()
	authority := currentAuthorityLoaderStub{state: accounttrust.Head{Checkpoint: trust.TrustCheckpoint{Epoch: principal.TrustEpoch, Revision: 1}, CommitWire: []byte("verified")}}
	return &Service{scheduledJobReads: fakeScheduledJobReader{jobs: jobs}, currentAuthority: authority}, principal
}

func listingContext(features ...string) context.Context {
	return WithHandshake(context.Background(), Admitted{Client: handshake.Client{Platform: "macos", Version: "1", Level: handshake.Level, Features: features}})
}

func listScheduledJobs(t *testing.T, ctx context.Context, jobs []scheduler.JobView, kind string) []byte {
	t.Helper()
	service, principal := scheduledJobListingService(jobs)
	result, err := service.ReadScheduledJobs(ctx, principal, ScheduledJobsReadRequest{LogicalMailboxID: identity.LogicalMailboxID(bytes.Repeat([]byte{9}, 32)), JobKind: kind})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := EncodeScheduledJobsResultV1(result)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

type listingVectorInput struct {
	Op       string   `json:"op"`
	Features []string `json:"features"`
	JobKind  string   `json:"jobKind"`
	Jobs     []struct {
		JobID            string `json:"jobID"`
		JobKind          string `json:"jobKind"`
		DueAt            string `json:"dueAt"`
		State            string `json:"state"`
		PayloadText      string `json:"payloadText"`
		PayloadFillBytes int    `json:"payloadFillBytes"`
	} `json:"jobs"`
	JSON string `json:"json"`
}

type listingVectorExpect struct {
	JSON  *string `json:"json"`
	Valid *bool   `json:"valid"`
	Jobs  []struct {
		JobID         string `json:"jobID"`
		PayloadBytes  int    `json:"payloadBytes"`
		PayloadDigest string `json:"payloadDigest"`
	} `json:"jobs"`
}

// The Node's reader of Protocol/scheduled-mail-v1/fixtures/listing-v1.json (#46): "list" cases through
// Service.ReadScheduledJobs and its encoder for a client naming the case's features, "read" cases through the
// strict codec. The core's reader is core/nodeclient/wire's TestVectorScheduledJobListingRead.
func TestVectorScheduledJobListing(t *testing.T) {
	contracttest.Run(t, "scheduled-mail-v1", "listing-v1.json", func(t *testing.T, c contracttest.Case) {
		var in listingVectorInput
		c.DecodeInput(t, &in)
		var want listingVectorExpect
		c.DecodeExpect(t, &want)
		switch in.Op {
		case "list":
			jobs := make([]scheduler.JobView, 0, len(in.Jobs))
			for _, job := range in.Jobs {
				due, err := time.Parse(time.RFC3339, job.DueAt)
				if err != nil {
					t.Fatal(err)
				}
				payload := []byte(job.PayloadText)
				if job.PayloadFillBytes > 0 {
					payload = bytes.Repeat([]byte("x"), job.PayloadFillBytes)
				}
				jobs = append(jobs, storedJobView(job.JobID, job.JobKind, job.State, due, payload))
			}
			got := listScheduledJobs(t, listingContext(in.Features...), jobs, in.JobKind)
			if want.JSON == nil || string(got) != *want.JSON {
				t.Fatalf("[%s] listing = %.400s\nwant %.400s", c.ID, got, deref(want.JSON))
			}
		case "read":
			decoded, err := DecodeScheduledJobsResultV1([]byte(in.JSON))
			if want.Valid == nil || (err == nil) != *want.Valid {
				t.Fatalf("[%s] decode err = %v, want valid %v", c.ID, err, want.Valid)
			}
			if err != nil {
				return
			}
			if len(decoded.Jobs) != len(want.Jobs) {
				t.Fatalf("[%s] jobs = %d, want %d", c.ID, len(decoded.Jobs), len(want.Jobs))
			}
			for index, job := range decoded.Jobs {
				expected := want.Jobs[index]
				size, digest := len(job.Payload), ""
				if job.PayloadDigest != nil {
					size, digest = job.PayloadBytes, base64.RawURLEncoding.EncodeToString(job.PayloadDigest)
				}
				if job.ID != expected.JobID || size != expected.PayloadBytes || digest != expected.PayloadDigest || (digest != "") == (job.Payload != nil) {
					t.Fatalf("[%s] job %d = %+v, want %+v", c.ID, index, job, expected)
				}
			}
			if raw, err := EncodeScheduledJobsResultV1(decoded); err != nil || string(raw) != in.JSON {
				t.Fatalf("[%s] re-encoded %s, %v", c.ID, raw, err)
			}
		default:
			t.Fatalf("[%s] op %q", c.ID, in.Op)
		}
	})
}

func deref(value *string) string {
	if value == nil {
		return "<nil>"
	}
	return *value
}

// olderScheduledJobsReader is a client's reader before #46 (Swift's NodeSyncPlatformCodec.decodeScheduledJobs): every
// job has a payload, no other member, and the bytes are canonical.
func olderScheduledJobsReader(raw []byte) (int, error) {
	var w struct {
		Jobs []struct {
			DueAt         string  `json:"dueAt"`
			JobID         string  `json:"jobID"`
			JobKind       string  `json:"jobKind"`
			LastError     *string `json:"lastError,omitempty"`
			LateBySeconds *string `json:"lateBySeconds,omitempty"`
			Payload       string  `json:"payload"`
			State         string  `json:"state"`
		} `json:"jobs"`
		Kind string `json:"kind"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&w); err != nil {
		return 0, err
	}
	again, err := canonicalJSON(w)
	if err != nil || !bytes.Equal(again, raw) || w.Kind != scheduledJobsResultKind {
		return 0, fmt.Errorf("not canonical")
	}
	for _, job := range w.Jobs {
		if _, err := base64.RawURLEncoding.Strict().DecodeString(job.Payload); err != nil || len(job.Payload) < 3 {
			return 0, fmt.Errorf("job %s: payload %q", job.JobID, job.Payload)
		}
	}
	return len(w.Jobs), nil
}

// #46: ten finished core bulk intents of 163840 bytes and fifty sweeps, beside fifty Send Laters, list within the
// 1 MiB cap for every client. One that reads summaries gets each bulk job's size and digest and no payload; an older
// one keeps its shape (its reader still parses the answer) and isn't listed the intents; Send Later is unchanged.
func TestScheduledJobsListingStaysWithinTheResponseCap(t *testing.T) {
	base := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	var jobs []scheduler.JobView
	intents := map[string][]byte{}
	for index := range 10 {
		ids := make([]string, 0, 4096)
		for len(strings.Join(ids, `","`)) < scheduler.MaxBulkPayloadBytes-200 {
			ids = append(ids, fmt.Sprintf("message-%02d-%06d-%s", index, len(ids), strings.Repeat("n", 24)))
		}
		payload := []byte(`{"action":"archive","message_ids":["` + strings.Join(ids, `","`) + `"]}`)
		payload = append(payload[:len(payload)-1], []byte(`,"pad":"`+strings.Repeat("p", scheduler.MaxBulkPayloadBytes-len(payload)-9)+`"}`)...)
		if len(payload) != scheduler.MaxBulkPayloadBytes {
			t.Fatalf("intent payload %d bytes", len(payload))
		}
		id := fmt.Sprintf("bk-intent-%02d", index)
		intents[id] = payload
		jobs = append(jobs, storedJobView(id, scheduler.KindBulkMail, "done", base.Add(time.Duration(index)*time.Minute), payload))
	}
	for index := range 50 {
		sweep := []byte(`{"action":"archive","sweep":{"cutoff":"2026-11-01T00:00:00Z","keep_starred":true,"keep_unread":true}}`)
		jobs = append(jobs, storedJobView(fmt.Sprintf("bk-sweep-%02d", index), scheduler.KindBulkMail, "done", base.Add(time.Hour+time.Duration(index)*time.Minute), sweep))
		send := []byte(fmt.Sprintf(`{"draft_id":"draft-%02d","subject":"%s"}`, index, strings.Repeat("s", 2000)))
		jobs = append(jobs, storedJobView(fmt.Sprintf("send-%02d", index), scheduler.KindScheduledSend, "scheduled", base.Add(48*time.Hour+time.Duration(index)*time.Minute), send))
	}

	summarised := listScheduledJobs(t, listingContext(handshake.BulkMailListingSummary, handshake.MutationRecorded), jobs, scheduler.KindBulkMail)
	if len(summarised) > listingCap {
		t.Fatalf("summarised bulk listing is %d bytes", len(summarised))
	}
	read, err := DecodeScheduledJobsResultV1(summarised)
	if err != nil || len(read.Jobs) != 60 {
		t.Fatalf("summarised listing = %d jobs, %v", len(read.Jobs), err)
	}
	for _, job := range read.Jobs {
		if job.Payload != nil || job.PayloadDigest == nil {
			t.Fatalf("job %s listed a payload", job.ID)
		}
		if payload, ok := intents[job.ID]; ok {
			sum := sha256.Sum256(payload)
			if job.PayloadBytes != len(payload) || !bytes.Equal(job.PayloadDigest, sum[:]) {
				t.Fatalf("intent %s summary = %d %x", job.ID, job.PayloadBytes, job.PayloadDigest)
			}
		}
	}

	for _, older := range []context.Context{listingContext(handshake.MutationRecorded), context.Background()} {
		raw := listScheduledJobs(t, older, jobs, scheduler.KindBulkMail)
		if len(raw) > listingCap {
			t.Fatalf("older client's bulk listing is %d bytes", len(raw))
		}
		count, err := olderScheduledJobsReader(raw)
		if err != nil || count != 50 {
			t.Fatalf("older reader = %d jobs, %v", count, err)
		}
		if bytes.Contains(raw, []byte("bk-intent-")) {
			t.Fatal("an older client was listed a core bulk intent")
		}
	}

	for _, ctx := range []context.Context{listingContext(handshake.BulkMailListingSummary), context.Background()} {
		raw := listScheduledJobs(t, ctx, jobs, scheduler.KindScheduledSend)
		if count, err := olderScheduledJobsReader(raw); err != nil || count != 50 || len(raw) > listingCap {
			t.Fatalf("Send Later listing = %d jobs, %d bytes, %v", count, len(raw), err)
		}
	}
}

// A bulk_mail job a store lists with its payload and no digest (a store before #46's summary) is still summarised.
func TestListedScheduledJobDigestsAPayloadTheStoreDidNotSummarise(t *testing.T) {
	payload := []byte(`{"action":"archive","sweep":{"cutoff":"2026-11-01T00:00:00Z","keep_starred":false,"keep_unread":false}}`)
	listed, ok := listedScheduledJob(scheduler.JobView{ID: "bk-1", Kind: scheduler.KindBulkMail, Payload: payload, State: "done"}, true)
	sum := sha256.Sum256(payload)
	if !ok || listed.Payload != nil || listed.PayloadBytes != len(payload) || !bytes.Equal(listed.PayloadDigest, sum[:]) {
		t.Fatalf("listed = %+v, %t", listed, ok)
	}
	if _, ok := listedScheduledJob(scheduler.JobView{ID: "bk-2", Kind: scheduler.KindBulkMail, PayloadBytes: 20000, State: "done"}, false); ok {
		t.Fatal("an older client was listed a bulk job without its payload")
	}
}
