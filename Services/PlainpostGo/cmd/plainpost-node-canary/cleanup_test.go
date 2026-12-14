package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/devicesim"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// FindMessages matches by exact subject, as the real device does: only the
// cycle's own delivered copy and Sent copy match, never other mail.
func (f *fakeDevice) FindMessages(ctx context.Context, _ identity.LogicalMailboxID, subject string) ([]devicesim.MessageLocation, error) {
	if err := f.hang(ctx, "cleanup"); err != nil {
		return nil, err
	}
	f.cleanupSubjects = append(f.cleanupSubjects, subject)
	if f.cleanupFindErr != nil {
		return nil, f.cleanupFindErr
	}
	if len(f.drafts) == 0 || subject != f.drafts[0].Subject || f.sendJob == nil || f.sendAfter < 0 || f.w.now.Before(f.sendJob.DueAt.Add(f.sendAfter)) {
		return nil, nil
	}
	return []devicesim.MessageLocation{{MessageID: "node-msg-1", MailboxPaths: []string{"INBOX"}}, {MessageID: "node-sent-1", MailboxPaths: []string{"Sent"}}}, nil
}

func (f *fakeDevice) DeleteMessages(_ context.Context, _ identity.LogicalMailboxID, ids []string) (string, error) {
	f.deleted = append(f.deleted, ids...)
	if f.deleteState != "" {
		return f.deleteState, nil
	}
	return "applied", nil
}

func TestCycleDeletesItsOwnMessagesWhenItEnds(t *testing.T) {
	f := &fakeDevice{w: newWorld(), sendAfter: 7 * time.Second, returnAfter: 95 * time.Second}
	got := cycle(t, f)
	if got.Outcome != "ok" || got.CleanupFailed {
		t.Fatalf("result = %+v; want ok and a clean cleanup", got)
	}
	if len(f.deleted) != 2 || f.deleted[0] != "node-msg-1" || f.deleted[1] != "node-sent-1" {
		t.Fatalf("deleted %v; want the cycle's delivered and Sent copies", f.deleted)
	}
	if len(f.cleanupSubjects) != 1 || f.cleanupSubjects[0] != f.drafts[0].Subject {
		t.Fatalf("cleanup looked for %v; want only this cycle's own subject %q", f.cleanupSubjects, f.drafts[0].Subject)
	}
}

func TestCycleCleansUpAfterAFailedCheckAndDeletesNothingWhenNothingArrived(t *testing.T) {
	f := &fakeDevice{w: newWorld(), sendAfter: 5 * time.Second, returnAfter: -1}
	if got := cycle(t, f); got.Outcome != "remind_failed" || got.CleanupFailed || len(f.deleted) != 2 {
		t.Fatalf("result = %+v deleted %v; want remind_failed with the messages removed", got, f.deleted)
	}
	g := &fakeDevice{w: newWorld(), sendAfter: -1}
	if got := cycle(t, g); got.Outcome != "send_failed" || got.CleanupFailed || len(g.deleted) != 0 {
		t.Fatalf("result = %+v deleted %v; want send_failed and no delete", got, g.deleted)
	}
}

func TestCycleReportsAFailedCleanupWithoutChangingItsOutcome(t *testing.T) {
	for name, f := range map[string]*fakeDevice{
		"find fails":         {w: newWorld(), sendAfter: 7 * time.Second, returnAfter: 95 * time.Second, cleanupFindErr: errors.New("transport down")},
		"delete not applied": {w: newWorld(), sendAfter: 7 * time.Second, returnAfter: 95 * time.Second, deleteState: "rejected"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := cycle(t, f); got.Outcome != "ok" || !got.CleanupFailed {
				t.Fatalf("result = %+v; want ok with CleanupFailed", got)
			}
		})
	}
}

func TestCycleCleanupHangIsBoundedByTheStepTimeout(t *testing.T) {
	old := stepTimeout
	stepTimeout = 50 * time.Millisecond
	t.Cleanup(func() { stepTimeout = old })
	f := &fakeDevice{w: newWorld(), sendAfter: 7 * time.Second, returnAfter: 95 * time.Second, hangAt: "cleanup"}
	if got := cycle(t, f); got.Outcome != "ok" || !got.CleanupFailed {
		t.Fatalf("result = %+v; want ok with CleanupFailed", got)
	}
}
