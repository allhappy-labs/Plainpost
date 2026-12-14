package notification

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestNotificationCollapseSeparatesMessagesWithinConversation(t *testing.T) {
	var recipient Recipient
	copy(recipient.RoutingHandle[:], bytes.Repeat([]byte{7}, len(recipient.RoutingHandle)))
	messageA := sha256.Sum256([]byte("message-a"))
	messageB := sha256.Sum256([]byte("message-b"))
	if collapseDigest(recipient, messageA, "thread-token") == collapseDigest(recipient, messageB, "thread-token") {
		t.Fatal("distinct messages in one conversation must not share a collapse group")
	}
	if collapseDigest(recipient, messageA, "thread-token") == collapseDigest(recipient, messageA, "other-thread-token") {
		t.Fatal("distinct conversations must not share a collapse group")
	}
}

// TestNotificationProducerRetriesPreparedCiphertext proves publication failure
// leaves the ordinary projection publication retryable while the second call
// reuses, rather than recreates, the frozen encrypted envelope.
func TestNotificationProducerRetriesPreparedCiphertext(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	device, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000002")
	node, _ := identity.ParseDeviceID("30000000-0000-4000-8000-000000000003")
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var route, head [32]byte
	copy(route[:], "notification-route-test-000000000")
	head = sha256.Sum256([]byte("trust head"))
	authority := &producerAuthority{set: RecipientSet{Account: account, Epoch: 2, Revision: 4, Head: head, Recipients: []Recipient{{DeviceID: device, RoutingHandle: route, AgreementPublicKey: elliptic.Marshal(elliptic.P256(), key.X, key.Y)}}}, node: node}
	outbox := &memoryOutbox{}
	relay := &recordingRelay{outcomes: []Outcome{OutcomeRetryable, OutcomeAccepted}}
	producer, err := NewProducer(ProducerDependencies{
		Recipients: authority,
		Content:    producerContent{},
		Signer:     NewP256Signer(node, mustProducerKey(t)),
		Outbox:     outbox,
		Relay:      relay,
		Clock:      func() time.Time { return time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatal(err)
	}
	projection := producerProjection(t, account)
	if err := producer.Publish(context.Background(), projection); !errors.Is(err, ErrRetryable) {
		t.Fatalf("first publish error = %v, want retryable", err)
	}
	if got := outbox.builds; got != 1 {
		t.Fatalf("batch builds = %d, want 1", got)
	}
	if got := len(relay.submissions); got != 1 {
		t.Fatalf("first relay submissions = %d, want 1", got)
	}
	first := append([]byte(nil), relay.submissions[0].Envelope...)

	if err := producer.Publish(context.Background(), projection); err != nil {
		t.Fatalf("retry publish: %v", err)
	}
	if got := outbox.builds; got != 1 {
		t.Fatalf("retry rebuilt a batch %d times", got)
	}
	if got := len(relay.submissions); got != 2 {
		t.Fatalf("retry relay submissions = %d, want 2", got)
	}
	if string(first) != string(relay.submissions[1].Envelope) || relay.submissions[0].Digest != relay.submissions[1].Digest {
		t.Fatal("retry changed the prepared ciphertext")
	}
}

func TestNotificationProducerKeepsPublicationRetryableWhenPreparedEnvelopeIsBusy(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	node, _ := identity.ParseDeviceID("30000000-0000-4000-8000-000000000003")
	authority := &producerAuthority{set: RecipientSet{Account: account, Epoch: 1, Revision: 1, Head: [32]byte{1}}, node: node}
	producer, err := NewProducer(ProducerDependencies{Recipients: authority, Content: producerContent{}, Signer: NewP256Signer(node, mustProducerKey(t)), Outbox: busyOutbox{}, Relay: &recordingRelay{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := producer.Publish(context.Background(), producerProjection(t, account)); !errors.Is(err, ErrRetryable) {
		t.Fatalf("busy prepared batch error = %v, want retryable", err)
	}
}
func TestNotificationProducerRevokesRecipientBeforeRelayIO(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	device, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000002")
	node, _ := identity.ParseDeviceID("30000000-0000-4000-8000-000000000003")
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var route, head [32]byte
	copy(route[:], "notification-route-test-000000000")
	head = sha256.Sum256([]byte("trust head"))
	initial := RecipientSet{Account: account, Epoch: 2, Revision: 4, Head: head, Recipients: []Recipient{{DeviceID: device, RoutingHandle: route, AgreementPublicKey: elliptic.Marshal(elliptic.P256(), key.X, key.Y)}}}
	authority := &producerAuthority{set: initial, replacement: RecipientSet{Account: account, Epoch: 2, Revision: 4, Head: head}, node: node}
	outbox := &memoryOutbox{}
	relay := &recordingRelay{}
	producer, err := NewProducer(ProducerDependencies{Recipients: authority, Content: producerContent{}, Signer: NewP256Signer(node, mustProducerKey(t)), Outbox: outbox, Relay: relay, Clock: func() time.Time { return time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC) }})
	if err != nil {
		t.Fatal(err)
	}
	if err := producer.Publish(context.Background(), producerProjection(t, account)); err != nil {
		t.Fatal(err)
	}
	if len(relay.submissions) != 0 || len(outbox.marks) != 1 || outbox.marks[0].Outcome != OutcomeRevoked {
		t.Fatalf("recipient revocation relay=%d marks=%d", len(relay.submissions), len(outbox.marks))
	}
}
func TestNotificationRecipientSetValidationTable(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	first, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000001")
	second, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000002")
	key := mustProducerKey(t)
	recipient := func(id identity.DeviceID, route byte) Recipient {
		return Recipient{DeviceID: id, RoutingHandle: [32]byte{route}, AgreementPublicKey: elliptic.Marshal(elliptic.P256(), key.X, key.Y)}
	}
	valid := RecipientSet{Account: account, Epoch: 1, Revision: 1, Head: [32]byte{1}, Recipients: []Recipient{recipient(first, 1), recipient(second, 2)}}
	for _, test := range []struct {
		name string
		set  RecipientSet
		ok   bool
	}{
		{"valid", valid, true},
		{"no-recipient-terminal", RecipientSet{Account: account, Epoch: 1, Revision: 1, Head: [32]byte{1}}, true},
		{"wrong-account", recipientSetCopy(valid, func(value *RecipientSet) { value.Account = identity.AccountID{} }), false},
		{"zero-epoch", recipientSetCopy(valid, func(value *RecipientSet) { value.Epoch = 0 }), false},
		{"zero-head", recipientSetCopy(valid, func(value *RecipientSet) { value.Head = [32]byte{} }), false},
		{"unsorted", recipientSetCopy(valid, func(value *RecipientSet) {
			value.Recipients[0], value.Recipients[1] = value.Recipients[1], value.Recipients[0]
		}), false},
		{"duplicate", recipientSetCopy(valid, func(value *RecipientSet) { value.Recipients[1] = value.Recipients[0] }), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := validateRecipientSet(test.set, account)
			if (err == nil) != test.ok {
				t.Fatalf("recipient set valid=%t err=%v", test.ok, err)
			}
		})
	}
}

func TestNotificationProducerPrepareProjectionSemanticsTable(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	producer := testProducer(t, account)
	base := producerProjection(t, account).Changes[0]
	for _, test := range []struct {
		name    string
		changes []mail.ProjectionChange
		want    int
	}{
		{"upsert", []mail.ProjectionChange{base}, 1},
		{"baseline", []mail.ProjectionChange{func() mail.ProjectionChange { value := base; value.BaselineSuppressed = true; return value }()}, 0},
		{"removal", []mail.ProjectionChange{func() mail.ProjectionChange {
			value := base
			value.Kind = mail.ProjectionMembershipRemoved
			return value
		}()}, 0},
		{"tombstone", []mail.ProjectionChange{func() mail.ProjectionChange { value := base; value.Kind = mail.ProjectionTombstoned; return value }()}, 0},
		{"reset", []mail.ProjectionChange{func() mail.ProjectionChange {
			value := base
			value.Kind = mail.ProjectionEpochReset
			value.MessageID, value.ThreadID = "", ""
			return value
		}()}, 0},
		{"duplicate", []mail.ProjectionChange{base, base}, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			batch, err := producer.prepare(context.Background(), PublicationKey{Account: account, Revision: 42}, mail.CommittedProjection{Account: account, Revision: 42, Changes: test.changes})
			if err != nil || len(batch.Envelopes) != test.want {
				t.Fatalf("prepared envelopes=%d err=%v", len(batch.Envelopes), err)
			}
		})
	}
}

func TestNotificationProducerAppliesPrivacyPolicyAndArrivalEligibility(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	producer := testProducer(t, account)
	producer.policy = staticPolicy{value: MailboxPolicy{Mode: PolicySenderSubject, Version: 7}}
	producer.watermarks = &memoryWatermarks{}
	projection := producerProjection(t, account)
	content := producer.content.(producerContent)
	content.arrival = time.Date(2026, 8, 20, 11, 50, 0, 0, time.UTC)
	producer.content = content

	batch, err := producer.prepare(context.Background(), PublicationKey{Account: account, Revision: 42}, projection)
	if err != nil || len(batch.Envelopes) != 1 {
		t.Fatalf("prepared envelopes=%d err=%v", len(batch.Envelopes), err)
	}
	if batch.Envelopes[0].Header.PolicyVersion != 7 {
		t.Fatalf("policy version=%d want 7", batch.Envelopes[0].Header.PolicyVersion)
	}
	if batch.Envelopes[0].Header.ReplayID == ([32]byte{}) {
		t.Fatal("replay identity is empty")
	}
}

func TestNotificationProducerSuppressesBacklogAndOldArrival(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	producer := testProducer(t, account)
	producer.watermarks = &memoryWatermarks{rows: map[identity.LogicalMailboxID]NotificationWatermark{producerProjection(t, account).Changes[0].LogicalMailbox: {Revision: 42}}}
	projection := producerProjection(t, account)
	if batch, err := producer.prepare(context.Background(), PublicationKey{Account: account, Revision: 42}, projection); err != nil || len(batch.Envelopes) != 0 {
		t.Fatalf("watermark suppression envelopes=%d err=%v", len(batch.Envelopes), err)
	}
	producer.watermarks = &memoryWatermarks{}
	content := producer.content.(producerContent)
	content.arrival = time.Date(2026, 8, 20, 11, 30, 0, 0, time.UTC)
	producer.content = content
	if batch, err := producer.prepare(context.Background(), PublicationKey{Account: account, Revision: 42}, projection); err != nil || len(batch.Envelopes) != 0 {
		t.Fatalf("old arrival envelopes=%d err=%v", len(batch.Envelopes), err)
	}
}

func TestNotificationProducerOffPolicyCreatesNoEnvelope(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	producer := testProducer(t, account)
	producer.policy = staticPolicy{value: MailboxPolicy{Mode: PolicyOff, Version: 2}}
	batch, err := producer.prepare(context.Background(), PublicationKey{Account: account, Revision: 42}, producerProjection(t, account))
	if err != nil || len(batch.Envelopes) != 0 {
		t.Fatalf("off policy envelopes=%d err=%v", len(batch.Envelopes), err)
	}
}

func TestMailboxPolicyPresentationModes(t *testing.T) {
	content := Content{Sender: "sender", Subject: "subject", Preview: "preview"}
	for _, test := range []struct {
		mode                                 PolicyMode
		wantSender, wantSubject, wantPreview string
	}{
		{PolicyRich, "sender", "subject", "preview"},
		{PolicySenderSubject, "sender", "subject", ""},
		{PolicyGeneric, "Plainpost", "New mail is available.", ""},
		{PolicyOff, "sender", "subject", "preview"},
	} {
		t.Run(string(test.mode), func(t *testing.T) {
			got := applyMailboxPolicy(content, test.mode)
			if got.Sender != test.wantSender || got.Subject != test.wantSubject || got.Preview != test.wantPreview {
				t.Fatalf("policy content=%+v", got)
			}
		})
	}
}

func TestNotificationProducerGenericPolicyProducesValidPrivacySafeEnvelope(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	producer := testProducer(t, account)
	producer.policy = staticPolicy{value: MailboxPolicy{Mode: PolicyGeneric, Version: 3}}

	batch, err := producer.prepare(context.Background(), PublicationKey{Account: account, Revision: 42}, producerProjection(t, account))
	if err != nil {
		t.Fatalf("generic policy must produce a valid envelope: %v", err)
	}
	if len(batch.Envelopes) != 1 {
		t.Fatalf("generic policy envelopes=%d, want 1", len(batch.Envelopes))
	}
}

func TestNotificationProducerAdvancesCommittedWatermarkAfterPreparation(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	producer := testProducer(t, account)
	watermarks := &memoryWatermarks{}
	producer.watermarks = watermarks
	if err := producer.Publish(context.Background(), producerProjection(t, account)); err != nil {
		t.Fatal(err)
	}
	watermarks.mu.Lock()
	defer watermarks.mu.Unlock()
	for _, value := range watermarks.rows {
		if value.Revision != 1 {
			t.Fatalf("watermark revision=%d want 1", value.Revision)
		}
		return
	}
	t.Fatal("producer did not advance mailbox watermark")
}

func TestNotificationProducerRetriesAfterWatermarkCommitFailureWithoutRebuilding(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	producer := testProducer(t, account)
	watermarks := &memoryWatermarks{failAdvance: true}
	producer.watermarks = watermarks
	if err := producer.Publish(context.Background(), producerProjection(t, account)); !errors.Is(err, ErrRetryable) {
		t.Fatalf("first watermark failure=%v, want retryable", err)
	}
	if producer.outbox.(*memoryOutbox).builds != 1 {
		t.Fatalf("prepared batches=%d want 1", producer.outbox.(*memoryOutbox).builds)
	}
	watermarks.mu.Lock()
	watermarks.failAdvance = false
	watermarks.mu.Unlock()
	if err := producer.Publish(context.Background(), producerProjection(t, account)); err != nil {
		t.Fatal(err)
	}
	if producer.outbox.(*memoryOutbox).builds != 1 {
		t.Fatalf("retry rebuilt prepared batch")
	}
}

func TestNotificationProducerTerminalOutcomeAndCancellationTable(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	for _, outcome := range []Outcome{OutcomeAccepted, OutcomeIdempotent, OutcomeExpired, OutcomeRevoked, OutcomeMalformed, OutcomeRejected} {
		t.Run(string(outcome), func(t *testing.T) {
			producer := testProducer(t, account)
			relay := &recordingRelay{outcomes: []Outcome{outcome}}
			producer.relay = relay
			if err := producer.Publish(context.Background(), producerProjection(t, account)); err != nil || len(relay.submissions) != 1 {
				t.Fatalf("terminal outcome err=%v submissions=%d", err, len(relay.submissions))
			}
		})
	}
	contextCanceled, cancel := context.WithCancel(context.Background())
	cancel()
	producer := testProducer(t, account)
	if err := producer.Publish(contextCanceled, producerProjection(t, account)); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled publish err=%v", err)
	}
}

func TestNotificationProducerClassifiesPermanentRelayErrorsAsTerminal(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	for _, testCase := range []struct {
		name string
		err  error
		want Outcome
	}{
		{name: "unauthorized", err: ErrUnauthorized, want: OutcomeRevoked},
		{name: "expired", err: ErrExpired, want: OutcomeExpired},
		{name: "malformed", err: ErrMalformed, want: OutcomeMalformed},
		{name: "conflict", err: ErrConflict, want: OutcomeRejected},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			producer := testProducer(t, account)
			outbox := producer.outbox.(*memoryOutbox)
			producer.relay = errorRelay{err: testCase.err}
			if err := producer.Publish(context.Background(), producerProjection(t, account)); err != nil {
				t.Fatalf("Publish() = %v, want terminal success", err)
			}
			if len(outbox.marks) != 1 || outbox.marks[0].Outcome != testCase.want {
				t.Fatalf("marks = %#v, want one %s terminal mark", outbox.marks, testCase.want)
			}
		})
	}
}

func TestNotificationProducerPreservesStagedCancellation(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	for _, stage := range []string{"prepare-before-build", "recipients", "content", "sign", "prepare-after-persist", "claim"} {
		t.Run(stage, func(t *testing.T) {
			producer := testProducer(t, account)
			base := producer.outbox.(*memoryOutbox)
			relay := &recordingRelay{}
			producer.relay = relay
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch stage {
			case "recipients":
				producer.recipients = cancelAuthority{next: producer.recipients, cancel: cancel}
			case "content":
				producer.content = cancelContent{next: producer.content, cancel: cancel}
			case "sign":
				producer.signer = cancelSigner{next: producer.signer, cancel: cancel}
			default:
				producer.outbox = cancelOutbox{next: base, stage: stage, cancel: cancel}
			}
			if err := producer.Publish(ctx, producerProjection(t, account)); !errors.Is(err, context.Canceled) {
				t.Fatalf("stage %s err=%v", stage, err)
			}
			if len(relay.submissions) != 0 || len(base.marks) != 0 || base.batch.Terminal {
				t.Fatalf("stage %s relay/mark/terminal=%d/%d/%t", stage, len(relay.submissions), len(base.marks), base.batch.Terminal)
			}
			wantBefore := 1
			wantAfter := 2
			if stage == "prepare-before-build" {
				wantBefore, wantAfter = 0, 1
			}
			if stage == "prepare-after-persist" || stage == "claim" {
				wantAfter = 1
			}
			if base.builds != wantBefore {
				t.Fatalf("stage %s builds after cancel=%d want=%d", stage, base.builds, wantBefore)
			}
			var persisted []byte
			var persistedDigest [sha256.Size]byte
			if len(base.batch.Envelopes) == 1 {
				persisted = append([]byte(nil), base.batch.Envelopes[0].Envelope...)
				persistedDigest = base.batch.Envelopes[0].Digest
			}
			producer.outbox = base
			producer.recipients = unwrapAuthority(producer.recipients)
			producer.content = unwrapContent(producer.content)
			producer.signer = unwrapSigner(producer.signer)
			if err := producer.Publish(context.Background(), producerProjection(t, account)); err != nil {
				t.Fatalf("stage %s retry=%v", stage, err)
			}
			if base.builds != wantAfter || len(relay.submissions) != 1 || len(base.marks) != 1 {
				t.Fatalf("stage %s retry builds/relay/mark=%d/%d/%d", stage, base.builds, len(relay.submissions), len(base.marks))
			}
			if persisted != nil && (string(relay.submissions[0].Envelope) != string(persisted) || relay.submissions[0].Digest != persistedDigest) {
				t.Fatalf("stage %s retry changed frozen envelope", stage)
			}
		})
	}
}

func TestNotificationProducerPreservesPostEffectCancellation(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	for _, stage := range []string{"relay-before", "relay-after", "mark-before"} {
		t.Run(stage, func(t *testing.T) {
			producer := testProducer(t, account)
			base := producer.outbox.(*memoryOutbox)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			relay := &postCancelRelay{stage: stage, cancel: cancel}
			producer.relay = relay
			if stage == "mark-before" {
				producer.outbox = postCancelOutbox{next: base, cancel: cancel}
			}
			if err := producer.Publish(ctx, producerProjection(t, account)); !errors.Is(err, context.Canceled) {
				t.Fatalf("%s err=%v", stage, err)
			}
			if base.builds != 1 || base.batch.Terminal || len(base.marks) != 0 {
				t.Fatalf("%s durable state", stage)
			}
			producer.outbox = base
			if err := producer.Publish(context.Background(), producerProjection(t, account)); err != nil {
				t.Fatalf("%s retry=%v", stage, err)
			}
			if base.builds != 1 || len(base.marks) != 1 || relay.effects != 1 || len(relay.subs) != 2 {
				t.Fatalf("%s build/mark/effect=%d/%d/%d", stage, base.builds, len(base.marks), relay.effects)
			}
			if string(relay.subs[0].Envelope) != string(relay.subs[1].Envelope) || relay.subs[0].Digest != relay.subs[1].Digest {
				t.Fatalf("%s retry changed submission", stage)
			}
		})
	}
	t.Run("mark-after-save", func(t *testing.T) {
		account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
		producer := testProducer(t, account)
		base := producer.outbox.(*memoryOutbox)
		relay := &postCancelRelay{}
		producer.relay = relay
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		producer.outbox = uncertainMarkOutbox{next: base, cancel: cancel}
		if err := producer.Publish(ctx, producerProjection(t, account)); !errors.Is(err, context.Canceled) {
			t.Fatalf("uncertain mark err=%v", err)
		}
		if !base.batch.Terminal || len(relay.subs) != 1 || relay.effects != 1 || len(base.marks) != 1 || base.marks[0].Outcome != OutcomeAccepted || base.marks[0].Digest != relay.subs[0].Digest {
			t.Fatalf("uncertain mark not persisted")
		}
		producer.outbox = base
		if err := producer.Publish(context.Background(), producerProjection(t, account)); err != nil || base.builds != 1 || len(relay.subs) != 1 || relay.effects != 1 {
			t.Fatalf("uncertain retry err=%v", err)
		}
	})
}

type uncertainMarkOutbox struct {
	next   *memoryOutbox
	cancel context.CancelFunc
}

func (o uncertainMarkOutbox) Prepare(c context.Context, k PublicationKey, b func() (PreparedBatch, error)) (StoredBatch, error) {
	return o.next.Prepare(c, k, b)
}
func (o uncertainMarkOutbox) Claim(c context.Context, k PublicationKey, l Lease, i int) (StoredBatch, error) {
	return o.next.Claim(c, k, l, i)
}
func (o uncertainMarkOutbox) Mark(c context.Context, u DeliveryUpdate) (Outcome, error) {
	o.next.mu.Lock()
	o.next.marks = append(o.next.marks, u)
	o.next.batch.Terminal = true
	o.next.mu.Unlock()
	o.cancel()
	return "", c.Err()
}

type postCancelRelay struct {
	stage   string
	cancel  context.CancelFunc
	effects int
	fired   bool
	subs    []Submission
}

func (r *postCancelRelay) Submit(ctx context.Context, s Submission) (Outcome, error) {
	r.subs = append(r.subs, s)
	if r.stage == "relay-before" && !r.fired {
		r.fired = true
		r.cancel()
		return "", ctx.Err()
	}
	if r.effects > 0 {
		return OutcomeIdempotent, nil
	}
	r.effects++
	if r.stage == "relay-after" && !r.fired {
		r.fired = true
		r.cancel()
		return "", ctx.Err()
	}
	return OutcomeAccepted, nil
}

type postCancelOutbox struct {
	next   Outbox
	cancel context.CancelFunc
}

func (o postCancelOutbox) Prepare(c context.Context, k PublicationKey, b func() (PreparedBatch, error)) (StoredBatch, error) {
	return o.next.Prepare(c, k, b)
}
func (o postCancelOutbox) Claim(c context.Context, k PublicationKey, l Lease, i int) (StoredBatch, error) {
	return o.next.Claim(c, k, l, i)
}
func (o postCancelOutbox) Mark(c context.Context, u DeliveryUpdate) (Outcome, error) {
	o.cancel()
	return "", c.Err()
}

type cancelOutbox struct {
	next   Outbox
	stage  string
	cancel context.CancelFunc
}

func (o cancelOutbox) Prepare(ctx context.Context, k PublicationKey, b func() (PreparedBatch, error)) (StoredBatch, error) {
	if o.stage == "prepare-before-build" {
		o.cancel()
		return StoredBatch{}, ctx.Err()
	}
	v, e := o.next.Prepare(ctx, k, b)
	if o.stage == "prepare-after-persist" {
		o.cancel()
		return v, ctx.Err()
	}
	return v, e
}
func (o cancelOutbox) Claim(ctx context.Context, k PublicationKey, l Lease, i int) (StoredBatch, error) {
	if o.stage == "claim" {
		o.cancel()
		return StoredBatch{}, ctx.Err()
	}
	return o.next.Claim(ctx, k, l, i)
}
func (o cancelOutbox) Mark(ctx context.Context, u DeliveryUpdate) (Outcome, error) {
	return o.next.Mark(ctx, u)
}

type cancelAuthority struct {
	next   RecipientAuthority
	cancel context.CancelFunc
}

func (a cancelAuthority) Current(ctx context.Context, id identity.AccountID) (RecipientSet, error) {
	a.cancel()
	return RecipientSet{}, ctx.Err()
}

type cancelContent struct {
	next   ContentSource
	cancel context.CancelFunc
}

func (c cancelContent) NotificationContent(ctx context.Context, a identity.AccountID, ch mail.ProjectionChange) (Content, bool, error) {
	c.cancel()
	return Content{}, false, ctx.Err()
}

type cancelSigner struct {
	next   NodeSigner
	cancel context.CancelFunc
}

func (s cancelSigner) NodeID() identity.DeviceID { return s.next.NodeID() }
func (s cancelSigner) SignDigest(ctx context.Context, d [sha256.Size]byte) ([64]byte, error) {
	s.cancel()
	return [64]byte{}, ctx.Err()
}
func unwrapAuthority(v RecipientAuthority) RecipientAuthority {
	if x, ok := v.(cancelAuthority); ok {
		return x.next
	}
	return v
}
func unwrapContent(v ContentSource) ContentSource {
	if x, ok := v.(cancelContent); ok {
		return x.next
	}
	return v
}
func unwrapSigner(v NodeSigner) NodeSigner {
	if x, ok := v.(cancelSigner); ok {
		return x.next
	}
	return v
}

func TestNotificationProducerConcurrentPublishBuildsOneFrozenBatch(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	producer := testProducer(t, account)
	outbox := &memoryOutbox{}
	producer.outbox = outbox
	start := make(chan struct{})
	errs := make(chan error, 2)
	for range 2 {
		go func() { <-start; errs <- producer.Publish(context.Background(), producerProjection(t, account)) }()
	}
	close(start)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent publish err=%v", err)
		}
	}
	if outbox.builds != 1 {
		t.Fatalf("frozen batch builds=%d", outbox.builds)
	}
}

// TestNotificationProducerFreezesEmptyEligibility proves a committed
// publication with no active iOS recipients is a durable terminal decision.
// A later trust change must not rebuild or retrospectively notify it.
func TestNotificationProducerFreezesEmptyEligibility(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	producer := testProducer(t, account)
	authority := producer.recipients.(*producerAuthority)
	authority.set.Recipients = nil
	outbox := &memoryOutbox{}
	producer.outbox = outbox
	projection := producerProjection(t, account)
	if err := producer.Publish(context.Background(), projection); err != nil {
		t.Fatalf("empty-recipient publication: %v", err)
	}
	if !outbox.batch.Terminal || outbox.builds != 1 {
		t.Fatalf("empty result terminal/builds=%t/%d", outbox.batch.Terminal, outbox.builds)
	}
	// Change the live authority after the terminal durable row exists. Prepare
	// must return the frozen row without observing/rebuilding it.
	authority.mu.Lock()
	authority.set = testProducerRecipientSet(t, account)
	authority.mu.Unlock()
	if err := producer.Publish(context.Background(), projection); err != nil || outbox.builds != 1 {
		t.Fatalf("terminal replay err=%v builds=%d", err, outbox.builds)
	}
}

func TestNotificationProducerRejectsCorruptCurrentAuthorityWithoutMark(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	producer := testProducer(t, account)
	authority := producer.recipients.(*producerAuthority)
	authority.replacement = authority.set
	authority.replacement.Epoch = 0
	outbox := &memoryOutbox{}
	producer.outbox = outbox
	relay := &recordingRelay{}
	producer.relay = relay
	if err := producer.Publish(context.Background(), producerProjection(t, account)); !errors.Is(err, ErrConflict) {
		t.Fatalf("corrupt authority error=%v", err)
	}
	if len(outbox.marks) != 0 || len(relay.submissions) != 0 {
		t.Fatalf("corrupt authority marked/submitted=%d/%d", len(outbox.marks), len(relay.submissions))
	}
}

func TestNotificationProducerRedactsSignerAndRandomFailures(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	for _, setup := range []func(*Producer){
		func(producer *Producer) { producer.signer = canarySigner{node: producer.signer.NodeID()} },
		func(producer *Producer) { producer.random = canaryReader{} },
	} {
		producer := testProducer(t, account)
		setup(producer)
		err := producer.Publish(context.Background(), producerProjection(t, account))
		if !errors.Is(err, ErrRetryable) || strings.Contains(fmt.Sprint(err), "TOKEN-CANARY") {
			t.Fatalf("opaque producer adapter failure=%v", err)
		}
	}
}

func TestCanonicalRecipientSetDigestRejectsZeroAccount(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	set := testProducerRecipientSet(t, account)
	set.Account = identity.AccountID{}
	if _, err := CanonicalRecipientSetDigest(set); !errors.Is(err, ErrConflict) {
		t.Fatalf("zero-account digest error=%v", err)
	}
}

func testProducer(t *testing.T, account identity.AccountID) *Producer {
	t.Helper()
	device, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000002")
	node, _ := identity.ParseDeviceID("30000000-0000-4000-8000-000000000003")
	key := mustProducerKey(t)
	var route, head [32]byte
	copy(route[:], "notification-route-test-000000000")
	head = sha256.Sum256([]byte("trust head"))
	authority := &producerAuthority{set: RecipientSet{Account: account, Epoch: 1, Revision: 1, Head: head, Recipients: []Recipient{{DeviceID: device, RoutingHandle: route, AgreementPublicKey: elliptic.Marshal(elliptic.P256(), key.X, key.Y)}}}, node: node}
	producer, err := NewProducer(ProducerDependencies{Recipients: authority, Content: producerContent{}, Signer: NewP256Signer(node, mustProducerKey(t)), Outbox: &memoryOutbox{}, Relay: &recordingRelay{}, Clock: func() time.Time { return time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC) }})
	if err != nil {
		t.Fatal(err)
	}
	return producer
}

func testProducerRecipientSet(t *testing.T, account identity.AccountID) RecipientSet {
	t.Helper()
	producer := testProducer(t, account)
	authority := producer.recipients.(*producerAuthority)
	authority.mu.Lock()
	defer authority.mu.Unlock()
	return authority.set
}

func recipientSetCopy(value RecipientSet, mutate func(*RecipientSet)) RecipientSet {
	value.Recipients = append([]Recipient(nil), value.Recipients...)
	mutate(&value)
	return value
}

type producerAuthority struct {
	mu          sync.Mutex
	set         RecipientSet
	replacement RecipientSet
	calls       int
	node        identity.DeviceID
}

func (authority *producerAuthority) Current(context.Context, identity.AccountID) (RecipientSet, error) {
	authority.mu.Lock()
	defer authority.mu.Unlock()
	authority.calls++
	if authority.calls > 1 && authority.replacement.Account != (identity.AccountID{}) {
		return authority.replacement, nil
	}
	return authority.set, nil
}

type producerContent struct {
	arrival time.Time
	// fixed, when set, replaces the default content.
	fixed *Content
}

func (content producerContent) value() Content {
	if content.fixed != nil {
		return *content.fixed
	}
	return Content{MailboxToken: "mailbox", ThreadToken: "thread", MessageToken: "message-token", Sender: "A Sender", Subject: "A subject", Preview: "A preview", Badge: 1}
}

func (content producerContent) NotificationContent(context.Context, identity.AccountID, mail.ProjectionChange) (Content, bool, error) {
	return content.value(), true, nil
}

func (content producerContent) NotificationContentEvidence(context.Context, identity.AccountID, mail.ProjectionChange) (ContentEvidence, bool, error) {
	return ContentEvidence{Content: content.value(), ProviderArrival: content.arrival}, true, nil
}

type staticPolicy struct{ value MailboxPolicy }

func (policy staticPolicy) NotificationPolicy(context.Context, identity.AccountID, identity.LogicalMailboxID) (MailboxPolicy, error) {
	return policy.value, nil
}

type memoryWatermarks struct {
	mu          sync.Mutex
	rows        map[identity.LogicalMailboxID]NotificationWatermark
	failAdvance bool
}

func (watermarks *memoryWatermarks) NotificationWatermark(_ context.Context, _ identity.AccountID, mailbox identity.LogicalMailboxID) (NotificationWatermark, error) {
	watermarks.mu.Lock()
	defer watermarks.mu.Unlock()
	if watermarks.rows == nil {
		return NotificationWatermark{}, nil
	}
	return watermarks.rows[mailbox], nil
}

func (watermarks *memoryWatermarks) AdvanceNotificationWatermark(_ context.Context, _ identity.AccountID, mailbox identity.LogicalMailboxID, revision uint64) error {
	watermarks.mu.Lock()
	defer watermarks.mu.Unlock()
	if watermarks.failAdvance {
		return errors.New("watermark unavailable")
	}
	if watermarks.rows == nil {
		watermarks.rows = make(map[identity.LogicalMailboxID]NotificationWatermark)
	}
	if revision > watermarks.rows[mailbox].Revision {
		watermarks.rows[mailbox] = NotificationWatermark{Revision: revision}
	}
	return nil
}

type canarySigner struct{ node identity.DeviceID }

func (signer canarySigner) NodeID() identity.DeviceID { return signer.node }
func (canarySigner) SignDigest(context.Context, [sha256.Size]byte) ([64]byte, error) {
	return [64]byte{}, errors.New("TOKEN-CANARY")
}

type canaryReader struct{}

func (canaryReader) Read([]byte) (int, error) { return 0, errors.New("TOKEN-CANARY") }

type memoryOutbox struct {
	mu     sync.Mutex
	batch  StoredBatch
	builds int
	marks  []DeliveryUpdate
}

type busyOutbox struct{}

func (busyOutbox) Prepare(_ context.Context, key PublicationKey, _ func() (PreparedBatch, error)) (StoredBatch, error) {
	return StoredBatch{Key: key, Terminal: false}, nil
}
func (busyOutbox) Claim(_ context.Context, key PublicationKey, _ Lease, _ int) (StoredBatch, error) {
	return StoredBatch{Key: key}, nil
}
func (busyOutbox) Mark(context.Context, DeliveryUpdate) (Outcome, error) { return OutcomeAccepted, nil }

func (outbox *memoryOutbox) Prepare(ctx context.Context, key PublicationKey, build func() (PreparedBatch, error)) (StoredBatch, error) {
	outbox.mu.Lock()
	defer outbox.mu.Unlock()
	if len(outbox.batch.Envelopes) != 0 || outbox.batch.Terminal {
		return outbox.batch, nil
	}
	outbox.builds++
	prepared, err := build()
	if err != nil {
		return StoredBatch{}, err
	}
	outbox.batch = StoredBatch{Key: key, Envelopes: append([]StoredEnvelope(nil), prepared.Envelopes...), Terminal: len(prepared.Envelopes) == 0}
	return outbox.batch, nil
}

func (outbox *memoryOutbox) Claim(_ context.Context, _ PublicationKey, lease Lease, _ int) (StoredBatch, error) {
	outbox.mu.Lock()
	defer outbox.mu.Unlock()
	result := cloneStoredBatch(outbox.batch)
	for index := range result.Envelopes {
		result.Envelopes[index].Lease = lease
	}
	return result, nil
}

func (outbox *memoryOutbox) Mark(_ context.Context, update DeliveryUpdate) (Outcome, error) {
	outbox.mu.Lock()
	defer outbox.mu.Unlock()
	outbox.marks = append(outbox.marks, update)
	return update.Outcome, nil
}

type recordingRelay struct {
	mu          sync.Mutex
	outcomes    []Outcome
	submissions []Submission
}

type errorRelay struct{ err error }

func (relay errorRelay) Submit(context.Context, Submission) (Outcome, error) {
	return "", relay.err
}

func (relay *recordingRelay) Submit(_ context.Context, submission Submission) (Outcome, error) {
	relay.mu.Lock()
	defer relay.mu.Unlock()
	relay.submissions = append(relay.submissions, submission)
	if len(relay.outcomes) == 0 {
		return OutcomeAccepted, nil
	}
	outcome := relay.outcomes[0]
	relay.outcomes = relay.outcomes[1:]
	return outcome, nil
}

func cloneStoredBatch(batch StoredBatch) StoredBatch {
	copy := batch
	copy.Envelopes = make([]StoredEnvelope, len(batch.Envelopes))
	for index, envelope := range batch.Envelopes {
		copy.Envelopes[index] = envelope
		copy.Envelopes[index].Recipient = cloneRecipient(envelope.Recipient)
		copy.Envelopes[index].Envelope = append([]byte(nil), envelope.Envelope...)
	}
	return copy
}

func mustProducerKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func producerProjection(t *testing.T, account identity.AccountID) mail.CommittedProjection {
	t.Helper()
	logical, err := identity.NewLogicalMailboxID(bytes32(1))
	if err != nil {
		t.Fatal(err)
	}
	return mail.CommittedProjection{Account: account, Revision: 1, Changes: []mail.ProjectionChange{{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, Kind: mail.ProjectionUpsert, MessageID: "message-1", ThreadID: "thread-1"}}}
}

func bytes32(fill byte) []byte {
	result := make([]byte, 32)
	for index := range result {
		result[index] = fill
	}
	return result
}

// producerTestHarness composes the producer fakes with a recipient key the
// test can open envelopes with.
type producerTestHarness struct {
	producer     *Producer
	account      identity.AccountID
	mailbox      identity.LogicalMailboxID
	now          time.Time
	outbox       *keyRecordingOutbox
	relay        *recordingRelay
	recipientKey *ecdsa.PrivateKey
	nodeKey      *ecdsa.PrivateKey
}

type keyRecordingOutbox struct {
	memoryOutbox
	keys []PublicationKey
}

func (outbox *keyRecordingOutbox) Prepare(ctx context.Context, key PublicationKey, build func() (PreparedBatch, error)) (StoredBatch, error) {
	outbox.keys = append(outbox.keys, key)
	return outbox.memoryOutbox.Prepare(ctx, key, build)
}

func (harness *producerTestHarness) prepared(key PublicationKey) bool {
	for _, candidate := range harness.outbox.keys {
		if candidate == key {
			return true
		}
	}
	return false
}

func newProducerTestHarness(t *testing.T) *producerTestHarness {
	t.Helper()
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	device, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000002")
	node, _ := identity.ParseDeviceID("30000000-0000-4000-8000-000000000003")
	recipientKey, nodeKey := mustProducerKey(t), mustProducerKey(t)
	var route [32]byte
	copy(route[:], "notification-route-test-000000000")
	authority := &producerAuthority{set: RecipientSet{Account: account, Epoch: 1, Revision: 1, Head: sha256.Sum256([]byte("trust head")), Recipients: []Recipient{{DeviceID: device, RoutingHandle: route, AgreementPublicKey: elliptic.Marshal(elliptic.P256(), recipientKey.X, recipientKey.Y)}}}, node: node}
	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	harness := &producerTestHarness{account: account, now: now, outbox: &keyRecordingOutbox{}, relay: &recordingRelay{}, recipientKey: recipientKey, nodeKey: nodeKey}
	harness.mailbox, _ = identity.NewLogicalMailboxID(bytes.Repeat([]byte{9}, 32))
	producer, err := NewProducer(ProducerDependencies{Recipients: authority, Content: producerContent{}, Signer: NewP256Signer(node, nodeKey), Outbox: harness.outbox, Relay: harness.relay, Clock: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	harness.producer = producer
	return harness
}

func (harness *producerTestHarness) openFirstSubmission(t *testing.T) OpenedEnvelope {
	t.Helper()
	if len(harness.relay.submissions) == 0 {
		t.Fatal("nothing was relayed")
	}
	opened, err := OpenEnvelope(harness.relay.submissions[0].Envelope, harness.recipientKey, harness.nodeKey.PublicKey, harness.now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	return opened
}

// NS-3: a page with more new mail than one publication pushes (a digest, the mail of a short outage) pushes the
// first maxMessagesPerPublication and is done. Failing the publication for its size was retried on the same revision
// for good: no later revision went out, so the account's pushes stopped.
func TestNotificationProducerPushesUpToTheBoundAndFinishesThePublication(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	producer := testProducer(t, account)
	outbox := &memoryOutbox{}
	producer.outbox = outbox
	projection := producerProjection(t, account)
	first := projection.Changes[0]
	projection.Changes = nil
	for index := 0; index < maxMessagesPerPublication+1; index++ {
		change := first
		change.MessageID = mail.MessageID(fmt.Sprintf("message-%d", index))
		change.ThreadID = mail.ThreadID(fmt.Sprintf("thread-%d", index))
		projection.Changes = append(projection.Changes, change)
	}
	if err := producer.Publish(context.Background(), projection); err != nil {
		t.Fatalf("a publication over the message bound = %v, want it published", err)
	}
	if got := len(outbox.batch.Envelopes); got != maxMessagesPerPublication {
		t.Fatalf("envelopes = %d, want %d (one recipient, the bound's messages)", got, maxMessagesPerPublication)
	}
}
