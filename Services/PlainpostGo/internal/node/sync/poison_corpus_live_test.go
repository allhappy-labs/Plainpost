package sync

import (
	"bytes"
	"context"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/tenantkeystest"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	stdsync "sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// corpusSession serves one baseline page, then holds steady state.
type corpusSession struct {
	scriptedSession
	page provider.SyncPage
}

func (session *corpusSession) Synchronize(ctx context.Context, request provider.SyncRequest) (provider.SyncPage, error) {
	page := session.page
	page.Mailbox = request.Mailbox
	for index := range page.Changes {
		page.Changes[index].Ref.Mailbox = request.Mailbox
	}
	return page, nil
}

func (session *corpusSession) WaitForChange(ctx context.Context, _ provider.ChangeRequest) (provider.ChangeSignal, error) {
	<-ctx.Done()
	return provider.ChangeSignal{}, ctx.Err()
}

// liveSyncRepository opens a migrated, disposable database for one test.
func liveSyncRepository(t *testing.T) *postgres.Repository {
	t.Helper()
	raw := os.Getenv("TEST_POSTGRES_URL")
	if raw == "" {
		t.Skip("TEST_POSTGRES_URL is required for live PostgreSQL tests")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("sync_poison_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	parsed.Path = "/" + name
	repository, err := postgres.Open(ctx, parsed.String())
	if err != nil {
		t.Fatal(err)
	}
	repository.SetContentSealer(contentseal.New(testContentKeys, repository.TenantOf))
	t.Cleanup(func() {
		repository.Close()
		_, _ = admin.Exec(context.Background(), "DROP DATABASE "+name+" WITH (FORCE)")
		_ = admin.Close(context.Background())
	})
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	return repository
}

func corpusMessage(subject string, edit func(*provider.NormalizedMessage)) *provider.NormalizedMessage {
	message := &provider.NormalizedMessage{
		ProviderStableID: "id-" + subject,
		ProviderThreadID: "thread-" + subject,
		From:             []provider.Address{{DisplayName: "Sender", Mailbox: "sender@example.test"}},
		To:               []provider.Address{{Mailbox: "recipient@example.test"}},
		Subject:          subject,
		ReceivedAt:       time.Date(2026, 10, 18, 2, 36, 0, 0, time.UTC),
		TextBody:         provider.BodyValue{State: provider.BodyComplete, Value: subject + " body"},
		HTMLBody:         provider.BodyValue{State: provider.BodyAbsent},
	}
	if edit != nil {
		edit(message)
	}
	return message
}

// poisonCorpus is one baseline page holding every message shape the audit
// and the battle test found able to fail a page, the mailbox, the runtime or
// a client read, next to ordinary messages, and one change the provider
// layer already skipped.
type poisonCorpus struct {
	page       provider.SyncPage
	good       []string
	poison     []string
	skippedUID string
	kept       int
}

func newPoisonCorpus() poisonCorpus {
	many := func(prefix string, count, nameBytes int) []provider.Address {
		result := make([]provider.Address, 0, count)
		for index := range count {
			result = append(result, provider.Address{DisplayName: strings.Repeat("n", nameBytes), Mailbox: prefix + strconv.Itoa(index) + "@example.test"})
		}
		return result
	}
	references := make([]string, 0, 300)
	shortReferences := make([]string, 0, 300)
	for index := range 300 {
		references = append(references, "<"+strings.Repeat("r", 900)+strconv.Itoa(index)+"@example.test>")
		shortReferences = append(shortReferences, "<ref-"+strconv.Itoa(index)+"@example.test>")
	}
	labels := make([]provider.ProviderLabel, 0, 200)
	for index := range 200 {
		labels = append(labels, provider.ProviderLabel{ID: "label-" + strconv.Itoa(index), DisplayName: strings.Repeat("l", 600)})
	}
	poison := map[string]*provider.NormalizedMessage{
		"recipients": corpusMessage("recipients", func(m *provider.NormalizedMessage) {
			m.To, m.CC, m.BCC = many("to", 200, 0), many("cc", 200, 0), many("bcc", 200, 0)
		}),
		"recipients-300": corpusMessage("recipients-300", func(m *provider.NormalizedMessage) { m.To = many("to", 300, 0) }),
		"display-name":   corpusMessage("display-name", func(m *provider.NormalizedMessage) { m.From = many("from", 1, 5000) }),
		"address-json":   corpusMessage("address-json", func(m *provider.NormalizedMessage) { m.To = many("wide", 250, 250) }),
		"long-msgid": corpusMessage("long-msgid", func(m *provider.NormalizedMessage) {
			m.RFCMessageID = "<" + strings.Repeat("m", 1200) + "@example.test>"
		}),
		"short-msgid": corpusMessage("short-msgid", func(m *provider.NormalizedMessage) { m.RFCMessageID = "<a>" }),
		"references":  corpusMessage("references", func(m *provider.NormalizedMessage) { m.References = references }),
		// The battle corpus's References header: 300 short IDs, more than
		// storage's 256 and the wire's 200.
		"references-300": corpusMessage("references-300", func(m *provider.NormalizedMessage) { m.References = shortReferences }),
		"labels":         corpusMessage("labels", func(m *provider.NormalizedMessage) { m.Labels = labels }),
		"bad-utf8": corpusMessage("bad-utf8", func(m *provider.NormalizedMessage) {
			m.Subject = "caf\xe9 \x00 menu"
			m.From[0].DisplayName = "Andr\xe9"
		}),
		"bad-sender": corpusMessage("bad-sender", func(m *provider.NormalizedMessage) { m.Sender = &provider.Address{Mailbox: "\xff@example.test"} }),
	}
	corpus := poisonCorpus{good: []string{"good-1", "good-2"}, poison: []string{"recipients", "recipients-300", "display-name", "address-json", "long-msgid", "short-msgid", "references", "references-300", "labels", "bad-utf8", "bad-sender"}}
	corpus.page = provider.SyncPage{ObservedUIDValidity: 17, NextCursor: "corpus-complete"}
	uid := 0
	add := func(message *provider.NormalizedMessage) {
		uid++
		corpus.page.Changes = append(corpus.page.Changes, provider.ProviderMessageChange{Kind: provider.ChangeUpsert, Ref: provider.ProviderMessageRef{RawID: strconv.Itoa(uid)}, Message: message})
	}
	add(corpusMessage(corpus.good[0], nil))
	for _, name := range corpus.poison {
		add(poison[name])
	}
	add(corpusMessage(corpus.good[1], nil))
	corpus.kept = uid
	uid++
	corpus.skippedUID = strconv.Itoa(uid)
	corpus.page.Changes = append(corpus.page.Changes, provider.ProviderMessageChange{Kind: provider.ChangeSkipped, Ref: provider.ProviderMessageRef{RawID: corpus.skippedUID}, SkipTag: provider.TagResourceLimit})
	return corpus
}

// syncPoisonCorpus runs one runtime over the poison corpus in a fresh INBOX
// until it is Ready and returns the account, its logical mailbox and the
// corpus. The runtime is stopped when the test ends.
func syncPoisonCorpus(t *testing.T, repository *postgres.Repository, fill byte) (identity.AccountID, identity.LogicalMailboxID, poisonCorpus) {
	t.Helper()
	ctx := context.Background()
	account, _ := identity.ParseAccountID(fmt.Sprintf("10000000-0000-4000-8000-0000000000%02x", fill))
	logical := testLogical(t, fill)
	if err := repository.EnsureAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureProviderMailbox(ctx, account, logical, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	corpus := newPoisonCorpus()
	inbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	session := &corpusSession{page: corpus.page}
	worker := Worker{Account: account, Mailbox: inbox, Owner: testSessionOwner(t, logical, session)}
	runtime, err := newRuntimeFromWorkers(repository, []Worker{worker}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	runtime.recordProviderIdentityScope(worker.Owner, rawProviderIdentities)
	runCtx, cancel := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- runtime.Run(runCtx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-runDone:
			if err != nil {
				t.Errorf("Runtime.Run() = %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("Runtime.Run() did not stop")
		}
	})
	deadline := time.Now().Add(10 * time.Second)
	for runtime.Ready(ctx) != nil {
		select {
		case err := <-runDone:
			t.Fatalf("Runtime.Run() = %v before the corpus page was committed", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("Ready() = %v, want ready after the poison corpus page", runtime.Ready(ctx))
		}
		time.Sleep(20 * time.Millisecond)
	}
	return account, logical, corpus
}

// Committed to a real database, the ordinary messages are stored whole, each
// poison one stored clamped or recorded as skipped, the cursor completes the
// baseline, and the runtime becomes Ready.
func TestLivePoisonCorpusPageCommitsAndTheRuntimeBecomesReady(t *testing.T) {
	repository := liveSyncRepository(t)
	ctx := context.Background()
	var logs syncBuffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	account, logical, corpus := syncPoisonCorpus(t, repository, 0x95)
	state, err := repository.LoadProviderSyncState(ctx, account, logical, "INBOX")
	if err != nil || state.Cursor != "corpus-complete" || !state.BaselineComplete {
		t.Fatalf("INBOX checkpoint = %#v, %v; want the corpus cursor and a complete baseline", state, err)
	}
	// The Node has read every kept message and the skipped one: a reconcile
	// counts all of them as held, so none is read again on every poll.
	stored, err := repository.LoadKnownRawIDs(ctx, account, logical, mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, 100)
	if err != nil || len(stored) != corpus.kept+1 || stored[len(stored)-1] != corpus.skippedUID {
		t.Fatalf("read members = %v, %v; want all %d kept messages and skipped UID %s", stored, err, corpus.kept, corpus.skippedUID)
	}
	// The projection's own clamps carried every poison message; the page was
	// never refused by a CHECK and degraded as a whole.
	if text := logs.String(); strings.Contains(text, "refused for its data") || !strings.Contains(text, "error_tag=resource_limit") {
		t.Fatalf("sync log = %s; want no page-level data fallback and the skip logged with its tag", text)
	}
}

// The battle test's poison mailbox synced and reported ready while every
// /v1/mail/snapshot of it answered 409: storage keeps up to 256 entries per
// list, the wire carries 200, and one message over that failed every page
// holding it. Synced through the runtime and read through the client API,
// every kept message, ordinary and poison, is served in wire-valid pages.
func TestLivePoisonCorpusSyncsAndTheClientSnapshotServesEveryMessage(t *testing.T) {
	repository := liveSyncRepository(t)
	ctx := context.Background()
	account, logical, corpus := syncPoisonCorpus(t, repository, 0x96)
	service, err := clientapi.NewService(repository, poisonCursorKeyStore{}, poisonAttachmentIssuer{})
	if err != nil {
		t.Fatal(err)
	}
	client, _ := identity.ParseDeviceID("10000000-0000-4000-8000-000000000097")
	node, _ := identity.ParseDeviceID("10000000-0000-4000-8000-000000000098")
	epoch, _ := identity.NewTrustEpoch(1)
	principal := sessionauth.Principal{AccountID: account, ClientID: client, NodeID: node, TrustEpoch: epoch}
	subjects := map[string]bool{}
	for _, limit := range []uint16{200, 3} {
		clear(subjects)
		after, pages := "", 0
		for {
			page, err := service.AccountSnapshot(ctx, principal, clientapi.AccountSnapshotRequest{After: after, Limit: limit, LogicalMailboxID: logical})
			if err != nil {
				t.Fatalf("AccountSnapshot(limit %d, page %d) = %v; want the poison mailbox readable", limit, pages, err)
			}
			if _, err := clientapi.EncodeSnapshotPageV1(page); err != nil {
				t.Fatalf("snapshot page %d is not wire-valid: %v", pages, err)
			}
			for _, message := range page.Messages {
				subjects[message.Subject] = true
			}
			pages++
			if page.NextCursor == "" {
				break
			}
			after = page.NextCursor
		}
		if len(subjects) < corpus.kept-1 {
			t.Fatalf("limit %d: snapshot served subjects %v; want all %d kept messages", limit, subjects, corpus.kept)
		}
		for _, name := range append(append([]string{}, corpus.good...), "references-300", "recipients-300") {
			if !subjects[name] {
				t.Fatalf("limit %d: snapshot served subjects %v; want %q", limit, subjects, name)
			}
		}
	}
}

type poisonCursorKeyStore struct{}

func (poisonCursorKeyStore) Get(context.Context, secrets.SecretRef) ([]byte, error) {
	return bytes.Repeat([]byte{7}, 32), nil
}
func (poisonCursorKeyStore) Put(context.Context, secrets.SecretRef, []byte) error { return nil }
func (poisonCursorKeyStore) Delete(context.Context, secrets.SecretRef) error      { return nil }
func (poisonCursorKeyStore) Rotate(context.Context, secrets.KeyVersion) error     { return nil }

type poisonAttachmentIssuer struct{}

func (poisonAttachmentIssuer) Issue(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, id mail.MessageID, descriptor mail.Attachment) (string, error) {
	return "attachment-" + strconv.Itoa(len(id)) + "-" + descriptor.PartID, nil
}
func (poisonAttachmentIssuer) Open(context.Context, identity.AccountID, string) (attachment.OpenedCapability, error) {
	return attachment.OpenedCapability{}, attachment.ErrNotFound
}

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu     stdsync.Mutex
	buffer bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

// testContentKeys is the package tests' one content key provider: every
// repository a test opens seals under it.
var testContentKeys = tenantkeystest.NewEphemeral()
