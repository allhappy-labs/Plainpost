package sync

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
)

func TestRuntimeAttachmentPartSourceUsesCurrentSessionOwner(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000041")
	logical := testLogical(t, 41)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 7}}
	want := errors.New("fetch through session owner")
	session := &partSourceSession{err: want}
	runtime, err := newRuntime(&memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Logical: logical}}, []Worker{{
		Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session),
	}}, nil, Options{})
	if err != nil {
		t.Fatal("construct attachment part-source runtime")
	}
	runtime.mu.Lock()
	runtime.running = true
	runtime.runCtx = context.Background()
	runtime.mu.Unlock()

	request := provider.PartRequest{Ref: provider.ProviderMessageRef{Mailbox: mailbox, RawID: "123"}, Path: "2.1"}
	if _, err := runtime.AttachmentPartSource().FetchPart(context.Background(), logical, request); !errors.Is(err, want) {
		t.Fatal("attachment part source did not retain the owner fetch error")
	}
	if got := session.requests(); len(got) != 1 || got[0] != request {
		t.Fatal("attachment part source did not forward the exact committed request")
	}
}

func TestRuntimeAttachmentPartSourceRejectsStaleProviderMailbox(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000042")
	logical := testLogical(t, 42)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 7}}
	session := &partSourceSession{}
	runtime, err := newRuntime(&memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Logical: logical}}, []Worker{{
		Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session),
	}}, nil, Options{})
	if err != nil {
		t.Fatal("construct stale-mailbox attachment part-source runtime")
	}
	runtime.mu.Lock()
	runtime.running = true
	runtime.runCtx = context.Background()
	runtime.mu.Unlock()

	stale := provider.PartRequest{Ref: provider.ProviderMessageRef{Mailbox: provider.MailboxRef{
		Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 6},
	}, RawID: "123"}, Path: "2.1"}
	if _, err := runtime.AttachmentPartSource().FetchPart(context.Background(), logical, stale); !errors.Is(err, provider.ErrInvalid) {
		t.Fatal("attachment part source accepted a stale provider mailbox")
	}
	if got := session.requests(); len(got) != 0 {
		t.Fatal("stale attachment request reached the session owner")
	}
}

type partSourceSession struct {
	scriptedSession

	mu       sync.Mutex
	seen     []provider.PartRequest
	err      error
	returned provider.FetchedPart
}

func (session *partSourceSession) FetchPart(_ context.Context, request provider.PartRequest) (provider.FetchedPart, error) {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.seen = append(session.seen, request)
	return session.returned, session.err
}

func (session *partSourceSession) requests() []provider.PartRequest {
	session.mu.Lock()
	defer session.mu.Unlock()
	return append([]provider.PartRequest(nil), session.seen...)
}

var _ provider.ProviderSession = (*partSourceSession)(nil)
