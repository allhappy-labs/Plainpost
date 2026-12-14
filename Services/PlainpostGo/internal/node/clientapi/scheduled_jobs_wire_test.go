package clientapi

import (
	"bytes"
	"testing"
)

func TestScheduledJobVariantsRoundTripAndValidate(t *testing.T) {
	for _, raw := range []string{
		`{"dueAt":"2026-10-19T09:00:00Z","jobID":"job-001","jobKind":"follow_up","kind":"schedule_job","payload":"e30"}`,
		`{"dueAt":"2026-10-19T10:00:00Z","jobID":"job-001","kind":"update_scheduled_job"}`,
		`{"jobID":"job-001","kind":"update_scheduled_job","payload":"e30"}`,
		`{"jobID":"job-001","kind":"cancel_scheduled_job"}`,
	} {
		variant, err := decodeOperationVariantV1([]byte(raw))
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		encoded, err := encodeOperationVariantV1(variant)
		if err != nil || !bytes.Equal(encoded, []byte(raw)) {
			t.Fatalf("%s re-encoded as %s, %v", raw, encoded, err)
		}
	}
	for _, raw := range []string{
		`{"jobID":"job-001","kind":"update_scheduled_job"}`,
		`{"dueAt":"","jobID":"job-001","kind":"update_scheduled_job"}`,
		`{"dueAt":"2026-10-19T09:00:00Z","jobID":"a/b","jobKind":"follow_up","kind":"schedule_job","payload":"e30"}`,
		`{"dueAt":"2026-10-19T09:00:00.5Z","jobID":"j","jobKind":"follow_up","kind":"schedule_job","payload":"e30"}`,
		`{"dueAt":"2026-10-19T09:00:00Z","jobID":"j","jobKind":"follow_up","kind":"schedule_job","payload":"W10"}`,
	} {
		if _, err := decodeOperationVariantV1([]byte(raw)); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
}

func TestScheduledJobKindsAreOneChildAndNeverProviderWork(t *testing.T) {
	for _, kind := range []string{"schedule_job", "update_scheduled_job", "cancel_scheduled_job"} {
		if count, err := mutationChildCount(OperationVariant{Kind: kind}); err != nil || count != 1 || !isScheduledJobOperation(kind) {
			t.Fatalf("%s: %d %v", kind, count, err)
		}
	}
	if isScheduledJobOperation("move") {
		t.Fatal("move is not a scheduled-job operation")
	}
}
