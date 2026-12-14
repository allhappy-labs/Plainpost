package wire

import (
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The app's scheduled-job request (NodeSyncPlatformCodec.decodeAppScheduledJobOperation): only the three scheduler
// variants decode, each to its canonical variant.
func TestDecodeAppScheduledJobOperation(t *testing.T) {
	logical := identity.EncodeLogicalMailboxID(identity.LogicalMailboxID{1})
	head := `{"idempotencyKey":"k1","jobID":"job-1","kind":"plainpost.app.scheduled-job-operation.v1","logicalMailboxID":"` + logical + `",`
	for _, c := range []struct{ body, variant string }{
		{head + `"operation":"schedule_job","jobKind":"send_later","dueAt":"2027-01-01T09:00:00Z","payload":"eyJ4IjoxfQ"}`,
			`{"dueAt":"2027-01-01T09:00:00Z","jobID":"job-1","jobKind":"send_later","kind":"schedule_job","payload":"eyJ4IjoxfQ"}`},
		{head + `"operation":"update_scheduled_job","dueAt":"2027-01-02T09:00:00Z"}`,
			`{"dueAt":"2027-01-02T09:00:00Z","jobID":"job-1","kind":"update_scheduled_job"}`},
		{head + `"operation":"update_scheduled_job","jobKind":"ignored","payload":"eyJ4IjoxfQ"}`,
			`{"jobID":"job-1","kind":"update_scheduled_job","payload":"eyJ4IjoxfQ"}`},
		{head + `"operation":"cancel_scheduled_job"}`, `{"jobID":"job-1","kind":"cancel_scheduled_job"}`},
	} {
		got, err := DecodeAppScheduledJobOperation([]byte(c.body))
		if err != nil || string(got.Variant) != c.variant || got.IdempotencyKey != "k1" || got.Mailbox != logical {
			t.Fatalf("%s: %s %v", c.body, got.Variant, err)
		}
	}
	for _, body := range []string{
		`{}`,
		head + `"operation":"archive"}`,
		head + `"operation":"schedule_job","dueAt":"2027-01-01T09:00:00Z","payload":"eyJ4IjoxfQ"}`,
		head + `"operation":"schedule_job","jobKind":"send_later","dueAt":"2027-01-01 09:00","payload":"eyJ4IjoxfQ"}`,
		head + `"operation":"update_scheduled_job"}`,
		head + `"operation":"cancel_scheduled_job","extra":1}`,
		`{"idempotencyKey":"..","jobID":"job-1","kind":"plainpost.app.scheduled-job-operation.v1","logicalMailboxID":"` + logical + `","operation":"cancel_scheduled_job"}`,
	} {
		if _, err := DecodeAppScheduledJobOperation([]byte(body)); !errors.Is(err, ErrInvalidScheduledJobOperation) {
			t.Fatalf("%s: %v", body, err)
		}
	}
}

// TestScheduledJobKeyIsSwiftsDerivation pins ScheduledJobKey to BrokeredNodeSchedulingClient's fingerprint (the
// expected keys are SHA-256 of the fingerprint strings, computed independently): "<instance>|<account>|<operation>|
// <job>|…|<answered>", without the instance for a bulk_mail schedule.
func TestScheduledJobKeyIsSwiftsDerivation(t *testing.T) {
	due := time.Date(2027, 1, 15, 9, 0, 0, 900_000_000, time.UTC) // rounded down to the second
	payload := []byte(`{"x":1}`)
	for _, c := range []struct {
		name, operation, job, kind string
		due                        *time.Time
		payload                    []byte
		answered                   int
		want                       string
	}{
		{"schedule", ScheduleJob, "sn-1", "snooze_return", &due, payload, 0, "sj-540b2234d2432e8f9976e3a013e39d634c03b7480f64c37581ae87b7f7080bd5"},
		{"schedule answered once", ScheduleJob, "sn-1", "snooze_return", &due, payload, 1, "sj-218941ade7d8635a62aa7b6f49bdf8dfbf7fb94c7194af876d79072af93bf29c"},
		{"update of the payload only", UpdateScheduledJob, "sn-1", "snooze_return", nil, payload, 0, "sj-50a291bd109548906f96c54043ba6a3cd3dc83f3cd219f72d85b00b124b4070d"},
		{"cancel answered twice", CancelScheduledJob, "sn-1", "snooze_return", nil, nil, 2, "sj-fda4f9a6f441c554924afc7a7f0ec8b1c32d73248b325e0bcdfe25ca82de90c4"},
		{"bulk_mail without the instance", ScheduleJob, "bk-1", "bulk_mail", &due, payload, 0, "sj-0a851cb265346c472896ef458e77f670dde786879b4e292342f50eb3e5bdb78e"},
	} {
		if got := ScheduledJobKey("inst", "acc-0", c.operation, c.job, c.kind, c.due, c.payload, c.answered); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}
