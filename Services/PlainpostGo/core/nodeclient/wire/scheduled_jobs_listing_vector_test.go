package wire

import (
	"encoding/base64"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The core's reader of Protocol/scheduled-mail-v1/fixtures/listing-v1.json's "read" cases (#46): a scheduled-jobs
// listing's bulk_mail summaries (payloadBytes, payloadDigest) and payloads through DecodeScheduledJobs. The "list"
// cases are the Node's answer (internal/node/clientapi's TestVectorScheduledJobListing).
func TestVectorScheduledJobListingRead(t *testing.T) {
	read := 0
	contracttest.Run(t, "scheduled-mail-v1", "listing-v1.json", func(t *testing.T, c contracttest.Case) {
		var in map[string]any
		c.DecodeInput(t, &in)
		if in["op"] != "read" {
			return
		}
		read++
		raw, _ := in["json"].(string)
		var want struct {
			Valid bool `json:"valid"`
			Jobs  []struct {
				JobID         string `json:"jobID"`
				PayloadBytes  int    `json:"payloadBytes"`
				PayloadDigest string `json:"payloadDigest"`
			} `json:"jobs"`
		}
		c.DecodeExpect(t, &want)
		jobs, err := DecodeScheduledJobs([]byte(raw))
		if (err == nil) != want.Valid {
			t.Fatalf("[%s] decode err = %v, want valid %v", c.ID, err, want.Valid)
		}
		if err != nil {
			return
		}
		if len(jobs) != len(want.Jobs) {
			t.Fatalf("[%s] jobs = %d, want %d", c.ID, len(jobs), len(want.Jobs))
		}
		for index, job := range jobs {
			expected := want.Jobs[index]
			digest := ""
			if job.PayloadDigest != nil {
				digest = base64.RawURLEncoding.EncodeToString(job.PayloadDigest)
			}
			if job.ID != expected.JobID || job.PayloadBytes != expected.PayloadBytes || digest != expected.PayloadDigest || (digest != "") == (job.Payload != nil) {
				t.Fatalf("[%s] job %d = %+v, want %+v", c.ID, index, job, expected)
			}
		}
	})
	if read == 0 {
		t.Fatal("no read case ran")
	}
}
