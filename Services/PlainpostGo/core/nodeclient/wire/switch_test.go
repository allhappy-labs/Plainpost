package wire

import (
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestScheduledJobCodecsMatchTheNodesBytes(t *testing.T) {
	var logical identity.LogicalMailboxID
	logical[0] = 1
	read, err := EncodeScheduledJobsRead(logical, SnoozeReturnJobKind)
	if err != nil || string(read) != `{"jobKind":"snooze_return","kind":"node-sync.scheduled-jobs-read-request.v1","logicalMailboxID":"`+identity.EncodeLogicalMailboxID(logical)+`"}` {
		t.Fatalf("read %s %v", read, err)
	}
	variant, err := ScheduleJobVariant("job-1", SnoozeReturnJobKind, time.Date(2027, 1, 16, 8, 0, 0, 500, time.UTC), []byte("{}"))
	if err != nil || string(variant) != `{"dueAt":"2027-01-16T08:00:00Z","jobID":"job-1","jobKind":"snooze_return","kind":"schedule_job","payload":"e30"}` {
		t.Fatalf("variant %s %v", variant, err)
	}
	cancel, _ := CancelScheduledJobVariant("job-1")
	if string(cancel) != `{"jobID":"job-1","kind":"cancel_scheduled_job"}` {
		t.Fatalf("cancel %s", cancel)
	}
	if _, err := ScheduleJobVariant("bad id", SnoozeReturnJobKind, time.Now(), []byte("{}")); !errors.Is(err, ErrInvalid) {
		t.Fatal("a job ID outside node-sync's pattern is refused")
	}
	jobs, err := DecodeScheduledJobs([]byte(`{"jobs":[{"dueAt":"2027-01-16T08:00:00Z","jobID":"job-1","jobKind":"snooze_return","payload":"e30","state":"scheduled"}],"kind":"node-sync.scheduled-jobs-result.v1"}`))
	if err != nil || len(jobs) != 1 || string(jobs[0].Payload) != "{}" || jobs[0].State != JobScheduled {
		t.Fatalf("jobs %+v %v", jobs, err)
	}
	if _, err := DecodeScheduledJobs([]byte(`{"jobs":[],"kind":"other"}`)); !errors.Is(err, ErrInvalid) {
		t.Fatal("kind checked")
	}
}

func TestMailAccountsDecode(t *testing.T) {
	var logical identity.LogicalMailboxID
	logical[0] = 2
	id := identity.EncodeLogicalMailboxID(logical)
	accounts, err := DecodeMailAccounts([]byte(`{"accounts":[{"assignments":[{"authorityEpoch":"3","displayName":"Inbox","logicalMailboxID":"` + id +
		`","mailboxHandle":"INBOX","role":"inbox"}],"logicalMailboxID":"` + id + `","primary":true,"providerIdentity":"a@example.test","providerKind":"gmail","state":"paused"}],"future":1,"kind":"node-sync.mail-accounts-result.v1","primaryState":"available"}`))
	if err != nil || len(accounts) != 1 || accounts[0].State != MailAccountUnknown || accounts[0].AuthorityEpoch() != 3 || !accounts[0].Primary {
		t.Fatalf("accounts %+v %v", accounts, err)
	}
	if _, err := DecodeMailAccounts([]byte(`{"accounts":[{"logicalMailboxID":"x"}],"kind":"node-sync.mail-accounts-result.v1"}`)); !errors.Is(err, ErrInvalid) {
		t.Fatal("logical mailbox checked")
	}
	// mailmode's reader, as Swift's codec: a provider kind outside gmail/generic refuses the whole catalog.
	if _, err := DecodeMailAccounts([]byte(`{"accounts":[{"assignments":[],"logicalMailboxID":"` + id + `","primary":true,"providerIdentity":"a@example.test","providerKind":"exchange","state":"ready"}],"kind":"node-sync.mail-accounts-result.v1","primaryState":"available"}`)); !errors.Is(err, ErrInvalid) {
		t.Fatal("provider kind checked")
	}
}
