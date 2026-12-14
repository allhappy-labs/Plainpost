package session

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/safego"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// panicWaitSession panics in every provider wait, as an IDLE reply hitting a parser bug would.
type panicWaitSession struct{ provider.ProviderSession }

func newPanicWaitSession() panicWaitSession { return panicWaitSession{newArbiterSession()} }

func (panicWaitSession) WaitForChange(context.Context, provider.ChangeRequest) (provider.ChangeSignal, error) {
	var signal *provider.ChangeSignal
	return *signal, nil
}

// A provider wait or check that panics returns the panic as its error and releases the
// account's lane: the next command runs (OPS-2).
func TestOwnerReleasesTheLaneAfterAPanickingWait(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{13}, 32))
	if err != nil {
		t.Fatal(err)
	}
	inbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	owner, err := New(logical, newPanicWaitSession())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Close() })
	if err := owner.ConfigureProviderViews([]provider.MailboxRef{inbox}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := owner.CheckForChange(ctx, provider.ChangeRequest{Mailbox: inbox, Cursor: "c", MaximumWait: time.Second}); !safego.IsPanic(err) {
		t.Fatalf("CheckForChange = %v, want the panic as its error", err)
	}
	if _, _, err := owner.WaitForChange(ctx, provider.ChangeRequest{Mailbox: inbox, Cursor: "c", MaximumWait: time.Second}); !safego.IsPanic(err) {
		t.Fatalf("WaitForChange = %v, want the panic as its error", err)
	}
	ran := false
	if err := owner.WithMutation(ctx, func(provider.ProviderSession) error { ran = true; return nil }); err != nil || !ran {
		t.Fatalf("a command after the panics: err=%v ran=%v, want the lane free", err, ran)
	}
}
