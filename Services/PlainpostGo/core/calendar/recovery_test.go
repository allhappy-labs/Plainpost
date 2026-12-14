package calendar

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Each crash boundary loses the process at a durable state, then a fresh worker
// lifetime runs repeatedly after lease expiry. Ambiguous phases are reconciled
// or left uncertain; they are never dispatched a second time.
func TestRecoveryCrashBoundariesNeverRedispatchAmbiguousEffects(t *testing.T) {
	for _, point := range []string{"before_provider", "after_provider", "before_mail", "after_mail"} {
		t.Run(point, func(t *testing.T) {
			h := responseFixture(t)
			h.submit(t, h.command)
			frozen := append([]byte(nil), h.store.op("op").Frozen.Mail.MIME...)
			h.worker.Checkpoint = func(at string) error {
				if at == point {
					return errors.New("injected process loss")
				}
				return nil
			}
			if err := h.worker.RunOnce(context.Background()); err == nil {
				t.Fatal("crash not injected")
			}
			h.drain(t, 3)
			got := h.store.op("op")
			if h.provider.writes > 1 || h.mail.calls > 1 {
				t.Fatal("replayed ambiguous phase", h.provider.writes, h.mail.calls)
			}
			if !bytes.Equal(got.Frozen.Mail.MIME, frozen) || h.mail.calls == 1 && !bytes.Equal(h.mail.messages[0].MIME, frozen) {
				t.Fatal("MIME regenerated across restart")
			}
			want := map[string][4]any{
				// Crash after the durable claim, before the provider saw a write:
				// unprovable, so it stays uncertain and mail never follows.
				"before_provider": {0, 0, StepState("uncertain"), StepState("pending")},
				// The write landed; read-back proves it, and only then is mail sent once.
				"after_provider": {1, 1, StepState("confirmed"), StepState("confirmed")},
				"before_mail":    {1, 0, StepState("confirmed"), StepState("uncertain")},
				"after_mail":     {1, 1, StepState("confirmed"), StepState("uncertain")},
			}[point]
			if h.provider.writes != want[0] || h.mail.calls != want[1] || got.Receipt.Calendar != want[2] || got.Receipt.Delivery != want[3] {
				t.Fatal(got.Receipt, h.provider.writes, h.mail.calls)
			}
		})
	}
}

func TestRecoveryProviderWriteOutcomes(t *testing.T) {
	for _, mode := range []string{"lost-ack", "precondition", "ambiguous-unproven"} {
		t.Run(mode, func(t *testing.T) {
			h := responseFixture(t)
			h.submit(t, h.command)
			switch mode {
			case "lost-ack":
				h.provider.lost = true
			case "precondition":
				h.provider.failWrite = ErrConflict
			case "ambiguous-unproven":
				h.provider.failWrite = &DeliveryError{Owner: "caldav_server", Attempted: true, Err: errors.New("reset")}
			}
			h.drain(t, 3)
			got := h.store.op("op").Receipt
			want := map[string][3]StepState{
				"lost-ack":           {"confirmed", "confirmed", ""},
				"precondition":       {"failed", "not_needed", ""},
				"ambiguous-unproven": {"uncertain", "pending", ""},
			}[mode]
			if h.provider.writes != 1 || got.Calendar != want[0] || got.Delivery != want[1] || mode != "lost-ack" && h.mail.calls != 0 {
				t.Fatal(got, h.provider.writes, h.mail.calls)
			}
		})
	}
}

func TestRecoverySubmissionOutcomes(t *testing.T) {
	cases := map[string]struct {
		outcome  provider.OperationOutcome
		err      error
		delivery StepState
		sent     string
		calls    int
	}{
		"accepted-sent-missing": {outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeAccepted, SentCopy: provider.SentCopyMissing}, delivery: "confirmed", sent: "missing", calls: 1},
		"accepted-sent-unknown": {outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeAccepted, SentCopy: provider.SentCopyUnknown}, delivery: "confirmed", sent: "unknown", calls: 1},
		"delivery-uncertain":    {outcome: provider.OperationOutcome{State: provider.OutcomeDeliveryUncertain, Code: provider.CodeAcceptanceUnknown, SentCopy: provider.SentCopyUnknown}, delivery: "uncertain", sent: "unknown", calls: 1},
		"permanent-rejection":   {outcome: provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodeRecipientRejected, SentCopy: provider.SentCopyNotApplicable}, delivery: "failed", sent: "not_applicable", calls: 1},
		"non-submit-shape":      {outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}, delivery: "uncertain", sent: "unknown", calls: 1},
		"unclassified-error":    {err: errors.New("connection reset during DATA"), delivery: "uncertain", sent: "unknown", calls: 1},
		"reconcile-first-error": {err: provider.NewError(provider.TagProtocol, provider.RetryReconcileFirst, 0, nil), delivery: "uncertain", sent: "unknown", calls: 1},
		"never-retry-error":     {err: provider.NewError(provider.TagPermission, provider.RetryNever, 0, nil), delivery: "failed", sent: "not_applicable", calls: 1},
		// Classified-safe failure: the adapter proves no effect, so a later claim
		// may send once. It is the only automatic resend path.
		"retry-safe-error": {err: provider.NewError(provider.TagUnavailable, provider.RetrySafe, 0, nil), delivery: "confirmed", sent: "missing", calls: 2},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := responseFixture(t)
			h.mail.outcome, h.mail.err = tc.outcome, tc.err
			h.submit(t, h.command)
			h.drain(t, 1)
			if name == "retry-safe-error" {
				if got := h.store.op("op").Receipt; got.Delivery != "pending" || got.Code != "delivery_retry" {
					t.Fatal("classified-safe failure must return to pending", got)
				}
				h.mail.outcome, h.mail.err = provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeAccepted, SentCopy: provider.SentCopyMissing}, nil
			}
			h.drain(t, 3)
			got := h.store.op("op").Receipt
			if got.Calendar != "confirmed" || got.Delivery != tc.delivery || got.SentCopy != tc.sent || h.mail.calls != tc.calls || h.provider.writes != 1 {
				t.Fatal(got, h.mail.calls, h.provider.writes)
			}
		})
	}
}

// The final fence runs inside the provider or mail lane, after blocking work.
// A change detected there proves nothing was dispatched: the phase returns to
// pending or fails; it never becomes uncertain and never sends.
func TestRecoveryFencesImmediatelyBeforeEveryEffect(t *testing.T) {
	type want struct {
		state StepState
		code  string
	}
	for _, phase := range []string{"provider", "mail"} {
		for mode, expected := range map[string]want{
			"cancel":     {"pending", ""},
			"disconnect": {"failed", "stale_generation"},
			"invitation": {"failed", "conflict"},
			"remap":      {"pending", "remap_required"},
			"trust":      {"failed", "trust_changed"},
		} {
			t.Run(phase+"/"+mode, func(t *testing.T) {
				h := responseFixture(t)
				h.submit(t, h.command)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				change := func() {
					switch mode {
					case "cancel":
						cancel()
					case "disconnect":
						h.store.memorySyncStore.mu.Lock()
						h.store.connections[0].Generation = 2
						h.store.memorySyncStore.mu.Unlock()
					case "invitation":
						v := h.store.invitations["invite"]
						v.Revision = "invite-v2"
						h.store.setInvitation(v)
					case "remap":
						h.service.Authority = func(_ context.Context, _ identity.AccountID, _ uint64, _ Connection, mail bool) error {
							if mail {
								return ErrRemapRequired
							}
							return nil
						}
					case "trust":
						h.service.Authority = func(context.Context, identity.AccountID, uint64, Connection, bool) error { return ErrTrustChanged }
					}
				}
				if phase == "provider" {
					h.provider.beforeSend = change
				} else {
					h.mail.beforeSend = change
				}
				_ = h.worker.RunOnce(ctx)
				got := h.store.op("op").Receipt
				step := got.Calendar
				if phase == "mail" {
					step = got.Delivery
					if got.Calendar != "confirmed" || h.provider.writes != 1 {
						t.Fatal("calendar phase should have completed first", got)
					}
				} else if h.provider.writes != 0 {
					t.Fatal("provider write escaped fence", h.provider.writes)
				}
				if h.mail.calls != 0 || step != expected.state || got.Code != expected.code {
					t.Fatal("fence outcome", got, h.mail.calls)
				}
			})
		}
	}
}

func TestRecoveryRemovedMailboxRequiresRemapThenSendsOnce(t *testing.T) {
	h := responseFixture(t)
	h.submit(t, h.command)
	removed := true
	h.service.Authority = func(_ context.Context, _ identity.AccountID, _ uint64, _ Connection, mail bool) error {
		if mail && removed {
			return ErrRemapRequired
		}
		return nil
	}
	h.drain(t, 3)
	if got := h.store.op("op").Receipt; got.Calendar != "pending" || got.Code != "remap_required" || h.provider.writes != 0 || h.mail.calls != 0 {
		t.Fatal("removed sending mailbox must hold the response as remap-required", got, h.provider.writes)
	}
	// Browsing reads do not depend on the mailbox mapping.
	if _, _, err := h.store.EventResource(context.Background(), h.store.account, "event"); err != nil {
		t.Fatal(err)
	}
	removed = false
	h.drain(t, 3)
	if got := h.store.op("op").Receipt; got.Calendar != "confirmed" || got.Delivery != "confirmed" || h.provider.writes != 1 || h.mail.calls != 1 {
		t.Fatal(got, h.provider.writes, h.mail.calls)
	}
}

func TestRecoveryStaleRevisionBeforeMailNeverSendsOlderReply(t *testing.T) {
	h := responseFixture(t)
	h.submit(t, h.command)
	// The calendar phase confirms while mail delivery is temporarily unavailable.
	mail := h.worker.Mail
	h.worker.Mail = nil
	_ = h.worker.RunOnce(context.Background())
	if got := h.store.op("op").Receipt; got.Calendar != "confirmed" || got.Delivery != "pending" {
		t.Fatal(got)
	}
	// The organizer updates the event before recovery resumes delivery.
	updated := h.provider.resources["/cal/event.ics"]
	updated.Revision, updated.Data = "organizer-update", []byte("updated")
	h.provider.resources["/cal/event.ics"] = updated
	h.worker.Mail = mail
	h.drain(t, 3)
	if got := h.store.op("op").Receipt; got.Calendar != "confirmed" || got.Delivery != "failed" || got.Code != "stale_revision" || h.mail.calls != 0 {
		t.Fatal(got, h.mail.calls)
	}
}

func TestRecoveryPoisonOperationDoesNotBlockOthers(t *testing.T) {
	h := responseFixture(t)
	h.submit(t, h.command)
	declined := Participation("declined")
	unseen := Command{OperationID: "unseen", Connection: "conn", Generation: 1, Event: "other-event", Invitation: "other", Revision: "other-v1", Scope: "occurrence", Response: &declined}
	h.store.setInvitation(Invitation{ID: "other", UID: "other-uid", Organizer: "host@example.test", AttendeeAddress: "me@example.test", Method: "REQUEST", Revision: "other-v1", State: "actionable", Payload: []byte("other payload")})
	h.submit(t, unseen)
	// The first operation's source now fails transiently on every read.
	factory := h.service.ProviderFactory
	h.service.ProviderFactory = func(ctx context.Context, c Connection) (Provider, error) {
		p, _ := factory(ctx, c)
		return failingGet{Provider: p, id: "/cal/event.ics"}, nil
	}
	h.drain(t, 1)
	if got := h.store.op("unseen").Receipt; got.Calendar != "confirmed" || got.Delivery != "confirmed" {
		t.Fatal("healthy operation blocked behind a failing one", got)
	}
	if got := h.store.op("op").Receipt; got.Calendar != "pending" || h.store.op("op").Attempts == 0 {
		t.Fatal("transient pre-dispatch failure must remain pending", got)
	}
}

type failingGet struct {
	Provider
	id string
}

func (p failingGet) Get(ctx context.Context, col Collection, id string) (Resource, error) {
	if id == p.id {
		return Resource{}, errors.New("temporary provider outage")
	}
	return p.Provider.Get(ctx, col, id)
}

func TestRecoveryCancellationPreventsNewSendsAndRunAwaits(t *testing.T) {
	h := responseFixture(t)
	h.submit(t, h.command)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := h.worker.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got := h.store.op("op"); got.Receipt.Calendar != "pending" || got.Attempts != 0 || h.provider.writes != 0 {
		t.Fatal("cancelled worker claimed or dispatched work", got.Receipt, got.Attempts)
	}
	run, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.worker.Run(run) }()
	deadline := time.After(5 * time.Second)
	for h.store.op("op").Receipt.Delivery != "confirmed" {
		select {
		case <-deadline:
			t.Fatal("worker did not process admitted work")
		case <-time.After(10 * time.Millisecond):
		}
	}
	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("worker shutdown was not bounded")
	}
	if h.provider.writes != 1 || h.mail.calls != 1 {
		t.Fatal(h.provider.writes, h.mail.calls)
	}
}

// Worker failures are logged as bounded codes without provider bodies.
func TestWorkerLogsBoundedErrorCodes(t *testing.T) {
	h := responseFixture(t)
	h.submit(t, h.command)
	var logged []string
	h.worker.ErrorLog = func(phase, code string) { logged = append(logged, phase+":"+code) }
	h.provider.getErr = errors.New("HTTP 500 <html>provider body with secret-token</html>")
	h.store.expire()
	h.worker.logRunError(h.worker.RunOnce(context.Background()))
	if len(logged) == 0 {
		t.Fatal("worker error was not logged")
	}
	for _, line := range logged {
		if strings.Contains(line, "secret-token") || strings.Contains(line, "<html>") || len(line) > 64 {
			t.Fatalf("unbounded worker log %q", line)
		}
	}
}
