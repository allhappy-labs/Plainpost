package notification

import (
	"context"
	"crypto/elliptic"
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	protocolnotification "github.com/allhappy-labs/plainpost/services/protocol/notification"
)

type memoryFilters struct {
	payloads map[identity.DeviceID][]byte
	err      error
	reads    int
}

func (filters *memoryFilters) NotificationFilterRecord(_ context.Context, _ identity.AccountID, device identity.DeviceID) ([]byte, bool, error) {
	filters.reads++
	if filters.err != nil {
		return nil, false, filters.err
	}
	payload, ok := filters.payloads[device]
	return payload, ok, nil
}

const silentForMe = `{"accounts":{"me@example.test":{"policy":"important","claimingCategories":["newsletter"],"pinnedImportant":[],"pinnedElsewhere":[]}}}`

// filteredProducer is testProducer with a second recipient and a newsletter to
// me@example.test as its content.
func filteredProducer(t *testing.T, filters *memoryFilters) (*Producer, identity.AccountID, identity.DeviceID, identity.DeviceID) {
	t.Helper()
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	producer := testProducer(t, account)
	authority := producer.recipients.(*producerAuthority)
	first := authority.set.Recipients[0]
	second := first
	second.DeviceID, _ = identity.ParseDeviceID("40000000-0000-4000-8000-000000000004")
	second.RoutingHandle[0] ^= 0xff
	key := mustProducerKey(t)
	second.AgreementPublicKey = elliptic.Marshal(elliptic.P256(), key.X, key.Y)
	authority.set.Recipients = []Recipient{first, second}
	content := producerContent{}.value()
	content.Hints = NewContentHints("Me@Example.test", "weekly@digest.example.test", true)
	producer.content = producerContent{fixed: &content}
	producer.filters = filters
	return producer, account, first.DeviceID, second.DeviceID
}

func recipientsOf(batch PreparedBatch) []identity.DeviceID {
	var result []identity.DeviceID
	for _, envelope := range batch.Envelopes {
		result = append(result, envelope.Recipient.DeviceID)
	}
	return result
}

func TestProducerLeavesOutARecipientWhoseFilterIsSilent(t *testing.T) {
	filters := &memoryFilters{payloads: map[identity.DeviceID][]byte{}}
	producer, account, first, second := filteredProducer(t, filters)
	filters.payloads[first] = []byte(silentForMe)
	batch, err := producer.prepare(context.Background(), PublicationKey{Account: account, Revision: 42}, producerProjection(t, account))
	if err != nil {
		t.Fatal(err)
	}
	if got := recipientsOf(batch); len(got) != 1 || got[0] != second {
		t.Fatalf("recipients = %v, want only %v", got, second)
	}
	if filters.reads != 2 {
		t.Fatalf("filter reads = %d, want one per recipient", filters.reads)
	}
}

func TestProducerFilterLeavesEveryoneOutAsATerminalBatch(t *testing.T) {
	filters := &memoryFilters{payloads: map[identity.DeviceID][]byte{}}
	producer, account, first, second := filteredProducer(t, filters)
	filters.payloads[first] = []byte(silentForMe)
	filters.payloads[second] = []byte(silentForMe)
	watermarks := &memoryWatermarks{}
	producer.watermarks = watermarks
	projection := producerProjection(t, account)
	if err := producer.Publish(context.Background(), projection); err != nil {
		t.Fatalf("Publish = %v, want a terminal empty batch", err)
	}
	stored, err := producer.outbox.Prepare(context.Background(), PublicationKey{Account: account, Revision: projection.Revision}, func() (PreparedBatch, error) {
		t.Fatal("the batch was not stored")
		return PreparedBatch{}, nil
	})
	if err != nil || !stored.Terminal || len(stored.Envelopes) != 0 {
		t.Fatalf("stored = %+v err=%v, want terminal and empty", stored, err)
	}
	mark, _ := watermarks.NotificationWatermark(context.Background(), account, projection.Changes[0].LogicalMailbox)
	if mark.Revision != projection.Revision {
		t.Fatalf("watermark = %d, want %d", mark.Revision, projection.Revision)
	}
	if relay := producer.relay.(*recordingRelay); len(relay.submissions) != 0 {
		t.Fatalf("relay got %d submissions", len(relay.submissions))
	}
}

func TestProducerAlertsWhenTheFilterCantBeRead(t *testing.T) {
	for name, filters := range map[string]*memoryFilters{
		"read error":     {err: errors.New("database down")},
		"invalid record": {payloads: map[identity.DeviceID][]byte{}},
		"no record":      {payloads: map[identity.DeviceID][]byte{}},
	} {
		producer, account, first, _ := filteredProducer(t, filters)
		if name == "invalid record" {
			filters.payloads[first] = []byte(`{"accounts":{"me@example.test":{"policy":"loud","claimingCategories":[],"pinnedImportant":[],"pinnedElsewhere":[]}}}`)
		}
		batch, err := producer.prepare(context.Background(), PublicationKey{Account: account, Revision: 42}, producerProjection(t, account))
		if err != nil || len(batch.Envelopes) != 2 {
			t.Fatalf("%s: envelopes=%d err=%v, want both recipients", name, len(batch.Envelopes), err)
		}
	}
}

// The Generic policy sends no hints, so the phone can't sort the push: the
// Node doesn't either.
func TestProducerFilterAlertsWithoutHints(t *testing.T) {
	filters := &memoryFilters{payloads: map[identity.DeviceID][]byte{}}
	producer, account, first, second := filteredProducer(t, filters)
	filters.payloads[first] = []byte(silentForMe)
	filters.payloads[second] = []byte(silentForMe)
	producer.policy = staticPolicy{value: MailboxPolicy{Mode: PolicyGeneric, Version: 1}}
	batch, err := producer.prepare(context.Background(), PublicationKey{Account: account, Revision: 42}, producerProjection(t, account))
	if err != nil || len(batch.Envelopes) != 2 {
		t.Fatalf("envelopes=%d err=%v, want both recipients", len(batch.Envelopes), err)
	}
}

// Events (reminders, send outcomes, service notices) never read the filter.
func TestProducerEventsIgnoreTheFilter(t *testing.T) {
	filters := &memoryFilters{err: errors.New("must not be read")}
	producer, _, _, _ := filteredProducer(t, filters)
	for _, kind := range []protocolnotification.Kind{protocolnotification.KindServiceNotice, protocolnotification.KindSnoozeReturned, protocolnotification.KindScheduledSendSent} {
		if facts := filterFacts(Content{Kind: kind}); facts != nil {
			t.Fatalf("%v facts = %+v", kind, facts)
		}
		if !producer.recipientFilters(identity.AccountID{}).shouldAlert(context.Background(), identity.DeviceID{}, filterFacts(Content{Kind: kind})) {
			t.Fatalf("%v was filtered", kind)
		}
	}
	if filters.reads != 0 {
		t.Fatal("an event read the filter")
	}
}
