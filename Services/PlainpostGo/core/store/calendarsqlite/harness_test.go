package calendarsqlite

import (
	"context"
	"sync"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar/storetest"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// fakeMail is the Mail port over a map, as P7-e1's implementation over core-mail.sqlite answers it.
type fakeMail struct {
	mu       sync.Mutex
	messages map[string]MailMessage // account/id
	aliases  []string
}

func newFakeMail() *fakeMail { return &fakeMail{messages: map[string]MailMessage{}} }

func (m *fakeMail) add(account identity.AccountID, id, thread, from string, to []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	logical, _ := identity.NewLogicalMailboxID(make([]byte, 32))
	m.messages[account.String()+"/"+id] = MailMessage{
		Ref:      provider.ProviderMessageRef{Mailbox: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}}, RawID: "raw-" + id},
		ThreadID: thread, From: []string{from}, Recipients: to,
	}
}

func (m *fakeMail) remove(account identity.AccountID, id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.messages, account.String()+"/"+id)
}

func (m *fakeMail) Messages(_ context.Context, account identity.AccountID, ids []string) (map[string]MailMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]MailMessage{}
	for _, id := range ids {
		if msg, ok := m.messages[account.String()+"/"+id]; ok {
			out[id] = msg
		}
	}
	return out, nil
}

func (m *fakeMail) VerifiedAliases(context.Context, identity.AccountID) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.aliases...), nil
}

var (
	testAccount = mustAccount("00000000-0000-4000-8000-0000000000a1")
	otherAcct   = mustAccount("00000000-0000-4000-8000-0000000000b2")
)

func mustAccount(s string) identity.AccountID {
	a, err := identity.ParseAccountID(s)
	if err != nil {
		panic(err)
	}
	return a
}

const testEpoch = "epoch-1"

// openTestWriter opens a writer in a new directory (closed at cleanup).
func openTestWriter(t *testing.T, opts Options) (*DB, string) {
	t.Helper()
	requireSQLite(t)
	dir := t.TempDir()
	if opts.Epoch == "" {
		opts.Epoch = testEpoch
	}
	d, err := Open(context.Background(), dir, store.Writer, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d, dir
}

func harness(t *testing.T) storetest.Fixture {
	m := newFakeMail()
	d, _ := openTestWriter(t, Options{Mail: m})
	return storetest.Fixture{
		Store: d, Account: testAccount, Other: otherAcct,
		AddMessage: func(t *testing.T, id, thread, from string, to []string) { m.add(testAccount, id, thread, from, to) },
		RemoveMessage: func(t *testing.T, id string) {
			// The core erases the message from both files.
			m.remove(testAccount, id)
			if err := d.ForgetMessages(context.Background(), testAccount, []string{id}); err != nil {
				t.Fatal(err)
			}
		},
	}
}

// presenceOnlyHarness erases a message only from the mail side: the calendar file must still not answer for it.
func presenceOnlyHarness(t *testing.T) storetest.Fixture {
	m := newFakeMail()
	d, _ := openTestWriter(t, Options{Mail: m})
	return storetest.Fixture{
		Store: d, Account: testAccount, Other: otherAcct,
		AddMessage:    func(t *testing.T, id, thread, from string, to []string) { m.add(testAccount, id, thread, from, to) },
		RemoveMessage: func(t *testing.T, id string) { m.remove(testAccount, id) },
	}
}

func TestConformance(t *testing.T) { storetest.Run(t, harness) }

func TestConformanceWithoutForget(t *testing.T) { storetest.Run(t, presenceOnlyHarness) }
