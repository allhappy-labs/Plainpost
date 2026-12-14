package clientapi

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"net/http"
	"net/http/httptest"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/mail/vocabulary"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/search"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// primaryAssignmentReaderStub holds every account's rows but, like the
// repository, answers the legacy read with the primary account's rows only.
type primaryAssignmentReaderStub struct {
	rows    []postgres.MailboxAssignment
	primary identity.LogicalMailboxID
	account identity.AccountID
}

func (stub *primaryAssignmentReaderStub) LoadPrimaryMailboxAssignments(_ context.Context, account identity.AccountID) ([]postgres.MailboxAssignment, error) {
	stub.account = account
	var result []postgres.MailboxAssignment
	for _, row := range stub.rows {
		if row.LogicalMailboxID == stub.primary {
			result = append(result, row)
		}
	}
	if len(result) == 0 {
		return nil, provider.ErrNotFound
	}
	return result, nil
}

func TestLegacyStatusAndAssignmentsDescribePrimaryOnly(t *testing.T) {
	principal := clientPrincipal(t, "40000000-0000-4000-8000-000000000990")
	primary, secondary := clientMailbox(t, 90), clientMailbox(t, 91)
	reader := &primaryAssignmentReaderStub{primary: primary, rows: []postgres.MailboxAssignment{
		{LogicalMailboxID: primary, MailboxHandle: strings.Repeat("P", 43), DisplayName: "Inbox", Role: provider.SpecialUseInbox, ProviderIdentity: "ada@example.test", ProviderKind: provider.ProviderGmail},
		{LogicalMailboxID: secondary, MailboxHandle: strings.Repeat("S", 43), DisplayName: "Inbox", Role: provider.SpecialUseInbox, ProviderIdentity: "grace@example.test", ProviderKind: provider.ProviderGmail},
	}}
	service := &Service{status: &clientAPIStatusStub{head: 9}, assignments: reader}
	status, err := service.Status(context.Background(), principal, StatusRequest{})
	if err != nil {
		t.Fatalf("status with two accounts = %v, want primary projection", err)
	}
	if status.ProviderIdentity != "ada@example.test" || len(status.Assignments) != 1 || *status.Assignments[0].LogicalMailboxID != primary {
		t.Fatalf("status = %#v, want primary identity and assignments only", status)
	}
	assignments, err := service.ReadMailboxAssignments(context.Background(), principal)
	if err != nil || len(assignments.Assignments) != 1 || *assignments.Assignments[0].LogicalMailboxID != primary || reader.account != principal.AccountID {
		t.Fatalf("assignments = %#v, %v; want primary only", assignments, err)
	}
}

// Several identities can never make the frozen status family a conflict; the
// composing identity is omitted instead, as for any non-composing assignment.
func TestLegacyStatusNeverConflictsOnSeveralIdentities(t *testing.T) {
	principal := clientPrincipal(t, "40000000-0000-4000-8000-000000000991")
	logical := clientMailbox(t, 92)
	reader := &clientAPIMailboxAssignmentReaderStub{rows: []postgres.MailboxAssignment{
		{LogicalMailboxID: logical, MailboxHandle: strings.Repeat("G", 43), DisplayName: "Inbox", Role: provider.SpecialUseInbox, ProviderIdentity: "ada@example.test"},
		{LogicalMailboxID: logical, MailboxHandle: strings.Repeat("H", 43), DisplayName: "Sent", Role: provider.SpecialUseSent, ProviderIdentity: "grace@example.test"},
	}}
	status, err := (&Service{status: &clientAPIStatusStub{head: 9}, assignments: reader}).Status(context.Background(), principal, StatusRequest{})
	if err != nil || status.ProviderIdentity != "" || len(status.Assignments) != 2 {
		t.Fatalf("status = %#v, %v; want assignments without identity and no conflict", status, err)
	}
}

type mailAccountReaderStub struct {
	rows []postgres.MailAccountRow
	err  error
}

func (stub *mailAccountReaderStub) LoadMailAccounts(context.Context, identity.AccountID) ([]postgres.MailAccountRow, error) {
	return stub.rows, stub.err
}

// mailAccountNamesStub is a mailAccountReaderStub that also names accounts (postgres.Repository does).
type mailAccountNamesStub struct {
	mailAccountReaderStub
	names postgres.MailAccountNames
	err   error
}

func (stub *mailAccountNamesStub) LoadMailAccountNames(context.Context, identity.AccountID) (postgres.MailAccountNames, error) {
	return stub.names, stub.err
}

// The catalog names what it does not describe (SW-3): logical mailboxes the Node holds without an enabled
// configuration are unavailable, removed accounts are removed, each list is in wire order, and no logical mailbox is
// named twice. A device removes its copy of an account only for Removed; one that was simply left out read to it as
// removed.
func TestMailAccountsNamesUnavailableAndRemovedAccounts(t *testing.T) {
	principal := clientPrincipal(t, "40000000-0000-4000-8000-000000000995")
	primary, unicode := clientMailbox(t, 81), clientMailbox(t, 83)
	disabled, importing := clientMailbox(t, 90), clientMailbox(t, 87)
	gone, older := clientMailbox(t, 89), clientMailbox(t, 88)
	reader := &mailAccountNamesStub{
		mailAccountReaderStub: mailAccountReaderStub{rows: []postgres.MailAccountRow{
			{LogicalMailboxID: primary, Primary: true, ProviderIdentity: "ada@example.test", ProviderKind: provider.ProviderGmail, Assignments: liveInboxAssignments(primary, "A")},
			{LogicalMailboxID: unicode, ProviderIdentity: "jürgen@example.test", ProviderKind: provider.ProviderGeneric},
		}},
		names: postgres.MailAccountNames{
			Unconfigured: []identity.LogicalMailboxID{disabled, importing},
			// Newest first, as the repository reads them. A removed account that is described or held again is
			// not removed: the two reads are not one snapshot.
			Removed: []identity.LogicalMailboxID{gone, older, primary, disabled},
		},
	}
	service := &Service{accounts: reader, status: &clientAPIStatusStub{head: 1}}
	result, err := service.MailAccounts(context.Background(), principal)
	if err != nil {
		t.Fatalf("accounts = %v", err)
	}
	if want := []identity.LogicalMailboxID{unicode, importing, disabled}; !slices.Equal(result.Unavailable, want) {
		t.Fatalf("unavailable = %v, want %v", result.Unavailable, want)
	}
	if want := []identity.LogicalMailboxID{older, gone}; !slices.Equal(result.Removed, want) {
		t.Fatalf("removed = %v, want %v", result.Removed, want)
	}
	encoded, err := EncodeMailAccountsResultV1(result)
	if err != nil {
		t.Fatalf("encode = %v", err)
	}
	if decoded, err := DecodeMailAccountsResultV1(encoded); err != nil || !slices.Equal(decoded.Removed, result.Removed) || !slices.Equal(decoded.Unavailable, result.Unavailable) {
		t.Fatalf("decode = %#v, %v", decoded, err)
	}

	// Nothing to name: the members are left out, as on a Node before them.
	reader.names, reader.rows = postgres.MailAccountNames{}, reader.rows[:1]
	bare, err := service.MailAccounts(context.Background(), principal)
	if err != nil || bare.Removed != nil || bare.Unavailable != nil {
		t.Fatalf("bare catalog = %#v, %v", bare, err)
	}
	if encoded, err := EncodeMailAccountsResultV1(bare); err != nil || strings.Contains(string(encoded), "removed") || strings.Contains(string(encoded), "unavailable\":[") {
		t.Fatalf("bare catalog bytes = %s, %v", encoded, err)
	}

	// A names read that fails fails the catalog: a catalog that silently named nothing would again read as
	// "these accounts are not here".
	reader.err = errors.New("database unavailable")
	if _, err := service.MailAccounts(context.Background(), principal); err == nil {
		t.Fatal("a failed names read answered a catalog")
	}
}

// A deployed Node may hold an identity the ASCII-only wire family cannot
// carry (generic profiles accept lower-case non-ASCII addresses). That one
// account is omitted; the rest of the list is still served.
func TestMailAccountsOmitsUnrepresentableAccountsAndMapsPerAccountState(t *testing.T) {
	principal := clientPrincipal(t, "40000000-0000-4000-8000-000000000992")
	primary, blocked, unicode, degraded := clientMailbox(t, 81), clientMailbox(t, 82), clientMailbox(t, 83), clientMailbox(t, 84)
	reader := &mailAccountReaderStub{rows: []postgres.MailAccountRow{
		{LogicalMailboxID: primary, Primary: true, ProviderIdentity: "ada@example.test", ProviderKind: provider.ProviderGmail, Assignments: liveInboxAssignments(primary, "A")},
		{LogicalMailboxID: blocked, ProviderIdentity: "grace@example.test", ProviderKind: provider.ProviderGmail, BlockedErrorTag: vocabulary.ErrorAuthentication, Assignments: liveInboxAssignments(blocked, "B")},
		{LogicalMailboxID: unicode, ProviderIdentity: "jürgen@example.test", ProviderKind: provider.ProviderGeneric, Assignments: liveInboxAssignments(unicode, "C")},
		{LogicalMailboxID: degraded, ProviderIdentity: "lin@example.test", ProviderKind: provider.ProviderGeneric, BlockedErrorTag: vocabulary.ErrorTLS},
	}}
	service := &Service{accounts: reader, status: &clientAPIStatusStub{head: 1}}
	result, err := service.MailAccounts(context.Background(), principal)
	if err != nil {
		t.Fatalf("accounts = %v", err)
	}
	if _, err := EncodeMailAccountsResultV1(result); err != nil {
		t.Fatalf("encode accounts = %v", err)
	}
	if len(result.Accounts) != 3 || result.PrimaryState != MailPrimaryAvailable {
		t.Fatalf("accounts = %#v, want the non-ASCII account omitted and the primary available", result)
	}
	// Not described, but named: a device that holds it keeps it (SW-3).
	if len(result.Unavailable) != 1 || result.Unavailable[0] != unicode || len(result.Removed) != 0 {
		t.Fatalf("unavailable = %v, removed = %v; want the non-ASCII account named as unavailable", result.Unavailable, result.Removed)
	}
	want := []struct {
		logical identity.LogicalMailboxID
		state   MailAccountState
		primary bool
	}{{primary, MailAccountReady, true}, {blocked, MailAccountAuthenticationRequired, false}, {degraded, MailAccountDegraded, false}}
	for index, expected := range want {
		account := result.Accounts[index]
		if account.LogicalMailboxID != expected.logical || account.State != expected.state || account.Primary != expected.primary {
			t.Fatalf("account %d = %#v, want %#v", index, account, expected)
		}
	}
	if len(result.Accounts[2].Assignments) != 0 || result.Accounts[2].Assignments == nil {
		t.Fatalf("account without assignments = %#v, want empty list", result.Accounts[2].Assignments)
	}

	service.status = &clientAPIStatusStub{head: 1, strictErr: errors.New("provider runtime not ready")}
	notReady, err := service.MailAccounts(context.Background(), principal)
	if err != nil || notReady.Accounts[0].State != MailAccountDegraded || notReady.Accounts[1].State != MailAccountAuthenticationRequired {
		t.Fatalf("not-ready accounts = %#v, %v; want degraded except authentication-required", notReady.Accounts, err)
	}
	if _, err := (&Service{accounts: reader}).MailAccounts(context.Background(), sessionauth.Principal{}); ProblemCategory(err) != ProblemUnauthorized {
		t.Fatalf("invalid principal = %v", err)
	}
	empty, err := (&Service{accounts: &mailAccountReaderStub{}}).MailAccounts(context.Background(), principal)
	if err != nil || empty.Accounts == nil || len(empty.Accounts) != 0 || empty.PrimaryState != MailPrimaryNone {
		t.Fatalf("no accounts = %#v, %v", empty, err)
	}
}

// An unrepresentable primary account is omitted with PrimaryState
// unavailable while its secondaries stay listed: a non-ASCII identity, a
// generic profile without a composing identity, or an assignment that does
// not map all produce a served, encodable list.
func TestMailAccountsOmitsUnrepresentablePrimaryAsUnavailable(t *testing.T) {
	principal := clientPrincipal(t, "40000000-0000-4000-8000-000000000994")
	primary, secondary := clientMailbox(t, 85), clientMailbox(t, 86)
	secondaryRow := postgres.MailAccountRow{LogicalMailboxID: secondary, ProviderIdentity: "grace@example.test", ProviderKind: provider.ProviderGmail, Assignments: liveInboxAssignments(secondary, "S")}
	unmappable := liveInboxAssignments(primary, "P")
	unmappable[0].Role = "mailing-list"
	for name, row := range map[string]postgres.MailAccountRow{
		"non-ASCII identity":    {LogicalMailboxID: primary, Primary: true, ProviderIdentity: "ädä@example.test", ProviderKind: provider.ProviderGeneric},
		"no composing identity": {LogicalMailboxID: primary, Primary: true, ProviderKind: provider.ProviderGeneric},
		"unmappable assignment": {LogicalMailboxID: primary, Primary: true, ProviderIdentity: "ada@example.test", ProviderKind: provider.ProviderGmail, Assignments: unmappable},
	} {
		t.Run(name, func(t *testing.T) {
			service := &Service{accounts: &mailAccountReaderStub{rows: []postgres.MailAccountRow{row, secondaryRow}}, status: &clientAPIStatusStub{head: 1}}
			result, err := service.MailAccounts(context.Background(), principal)
			if err != nil || result.PrimaryState != MailPrimaryUnavailable || len(result.Accounts) != 1 || result.Accounts[0].LogicalMailboxID != secondary || result.Accounts[0].Primary {
				t.Fatalf("accounts = %#v, %v; want the secondary listed with an unavailable primary", result, err)
			}
			if len(result.Unavailable) != 1 || result.Unavailable[0] != primary {
				t.Fatalf("unavailable = %v, want the primary named", result.Unavailable)
			}
			if _, err := EncodeMailAccountsResultV1(result); err != nil {
				t.Fatalf("encode = %v", err)
			}
			handler := sessionauth.Middleware(clientAPIHTTPVerifier{principal: principal}, sessionauth.NewSequenceWindow())(newTestHTTPHandler(HTTPDependencies{Service: service, ClientAPIReady: clientAPIHTTPReady, MutationReady: clientAPIHTTPReady}))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/mail/accounts", nil))
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"primaryState":"unavailable"`) {
				t.Fatalf("GET /v1/mail/accounts = %d %s", response.Code, response.Body.String())
			}
		})
	}
	// Configured accounts without any primary are a real integrity failure.
	orphan := secondaryRow
	if _, err := (&Service{accounts: &mailAccountReaderStub{rows: []postgres.MailAccountRow{orphan}}}).MailAccounts(context.Background(), principal); ProblemCategory(err) != ProblemConflict {
		t.Fatalf("accounts without a primary = %v, want conflict", err)
	}
}

func liveInboxAssignments(logical identity.LogicalMailboxID, handle string) []postgres.MailboxAssignment {
	return []postgres.MailboxAssignment{{LogicalMailboxID: logical, MailboxHandle: strings.Repeat(handle, 43), DisplayName: "Inbox", Role: provider.SpecialUseInbox}}
}

// Legacy list routes pass the primary logical mailbox as their only scope;
// the new routes pass one requested account or every account.
func TestLegacyListRoutesPassPrimaryScopeAndNewRoutesPassAccountScope(t *testing.T) {
	principal := clientPrincipal(t, "40000000-0000-4000-8000-000000000993")
	primary, other := clientMailbox(t, 85), clientMailbox(t, 86)
	now := time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC)
	store := &clientProjectionStoreFake{
		primary: primary, primaryFound: true,
		snapshot:   projectionSnapshotPage{Head: 4, Scope: []projectionScope{{LogicalMailbox: primary, ProviderMailboxID: "inbox", ProviderEpoch: 1}}, Messages: []projectionMessage{clientProjectionMessage("m1", now, primary)}},
		deltaPages: []projectionDeltaPage{{Head: 4, Earliest: 1}},
	}
	searches := &clientContentSearch{account: principal.AccountID, page: search.Page{MaxScopeRevision: 4}}
	service := newContentService(store, &clientProjectionSecretStore{key: cursorKey(93)}, &clientAttachmentIssuer{}, searches)
	if _, err := service.Snapshot(context.Background(), principal, SnapshotRequest{Limit: 5}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Deltas(context.Background(), principal, DeltaRequest{Limit: 5}); err != nil {
		t.Fatal(err)
	}
	if _, err := searchPage(service, context.Background(), principal, SearchRequest{Query: "invoice", Limit: 5, LogicalMailboxIDs: []identity.LogicalMailboxID{}}); err != nil {
		t.Fatal(err)
	}
	if got := store.snapshotRequests[0].LogicalMailboxes; len(got) != 1 || got[0] != primary {
		t.Fatalf("legacy snapshot scope = %v", got)
	}
	if got := store.deltaRequests[0].LogicalMailboxes; len(got) != 1 || got[0] != primary {
		t.Fatalf("legacy delta scope = %v", got)
	}
	if got := searches.requests[0].Scope; got.Kind != search.ScopePrimary || len(got.Mailboxes) != 1 || got.Mailboxes[0] != primary {
		t.Fatalf("legacy empty-filter search scope = %#v", got)
	}
	if _, err := searchPage(service, context.Background(), principal, SearchRequest{Query: "invoice", Limit: 5, LogicalMailboxIDs: []identity.LogicalMailboxID{other}}); err != nil {
		t.Fatal(err)
	}
	if got := searches.requests[1].Scope; got.Kind != search.ScopeSelected || got.Mailboxes[0] != other {
		t.Fatalf("explicit search scope = %#v", got)
	}

	legacyCursor := mustLegacySnapshotCursor(t, service, principal)
	if _, err := service.AccountSnapshot(context.Background(), principal, AccountSnapshotRequest{Limit: 1, LogicalMailboxID: primary}); err != nil {
		t.Fatal(err)
	}
	if got := store.snapshotRequests[len(store.snapshotRequests)-1].LogicalMailboxes; len(got) != 1 || got[0] != primary {
		t.Fatalf("account snapshot scope = %v", got)
	}
	if _, err := service.AccountSnapshot(context.Background(), principal, AccountSnapshotRequest{After: legacyCursor, Limit: 1, LogicalMailboxID: primary}); ProblemCategory(err) != ProblemStaleCursor {
		t.Fatalf("legacy cursor on account route = %v, want stale cursor", err)
	}
	store.deltaPages = append(store.deltaPages, projectionDeltaPage{Head: 4, Earliest: 1, WaitingAccounts: []identity.LogicalMailboxID{other}})
	allPage, err := service.AllAccountDeltas(context.Background(), principal, DeltaRequest{Limit: 5})
	if err != nil || len(allPage.WaitingAccounts) != 1 || allPage.WaitingAccounts[0] != other {
		t.Fatalf("all-account deltas = %#v, %v; want the waiting account reported", allPage, err)
	}
	if got := store.deltaRequests[len(store.deltaRequests)-1]; len(got.LogicalMailboxes) != 0 || !got.ExcludeWaitingAccounts {
		t.Fatalf("all-account delta request = %#v, want every account excluding waiting ones", got)
	}
	if got := store.deltaRequests[0]; got.ExcludeWaitingAccounts {
		t.Fatal("legacy deltas excluded waiting accounts instead of staying strict")
	}
	store.snapshotErr = mail.ErrNotFound
	if _, err := service.AccountSnapshot(context.Background(), principal, AccountSnapshotRequest{Limit: 1, LogicalMailboxID: other}); ProblemCategory(err) != ProblemUnauthorized {
		t.Fatalf("foreign logical mailbox = %v, want unauthorized", err)
	}
	store.snapshotErr = nil
	store.primaryErr = mail.ErrConflict
	if _, err := service.Snapshot(context.Background(), principal, SnapshotRequest{Limit: 5}); ProblemCategory(err) != ProblemConflict {
		t.Fatalf("legacy snapshot without a resolvable primary = %v, want conflict", err)
	}
}

func mustLegacySnapshotCursor(t *testing.T, service *Service, principal sessionauth.Principal) string {
	t.Helper()
	page, err := service.Snapshot(context.Background(), principal, SnapshotRequest{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if page.NextCursor != "" {
		return page.NextCursor
	}
	// A single-message page has no continuation; build the legacy cursor the
	// route would issue for it.
	key := liveClientCursorKey(t, cursorKey(93))
	cursor, err := encodeSnapshotCursor(key, snapshotCursor{accountHash: projectionDigest(key, "account", []byte(principal.AccountID.String())), scopeHash: projectionScopeDigest(key, []projectionScope{{LogicalMailbox: clientMailbox(t, 85), ProviderMailboxID: "inbox", ProviderEpoch: 1}}, 0), head: 4, limit: 1, receivedAt: time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC), messageID: "m1"})
	if err != nil {
		t.Fatal(err)
	}
	return cursor
}

type servingReadinessStub struct{ err error }

func (stub servingReadinessStub) Ready(context.Context) error { return stub.err }

// The battle test changed one account's password and saw every other account
// reported degraded: the accounts list asked the runtime-wide coherence check,
// which one blocked mailbox fails. With the Node serving, each account's state
// is its own: authentication_required for the blocked one, ready for the rest.
// Only the Node not serving degrades every account.
func TestMailAccountsOneBlockedAccountNeverDegradesAnother(t *testing.T) {
	principal := clientPrincipal(t, "40000000-0000-4000-8000-000000000993")
	plain, rotate := clientMailbox(t, 85), clientMailbox(t, 86)
	reader := &mailAccountReaderStub{rows: []postgres.MailAccountRow{
		{LogicalMailboxID: plain, Primary: true, ProviderIdentity: "plain@example.test", ProviderKind: provider.ProviderGeneric},
		{LogicalMailboxID: rotate, ProviderIdentity: "rotate@example.test", ProviderKind: provider.ProviderGeneric, BlockedErrorTag: vocabulary.ErrorAuthentication},
	}}
	// Provider coherence fails because of rotate@'s block; the Node serves.
	service := &Service{accounts: reader, status: &clientAPIStatusStub{head: 1, strictErr: errors.New("sync runtime worker is not coherent")}, serving: servingReadinessStub{}}
	result, err := service.MailAccounts(context.Background(), principal)
	if err != nil || len(result.Accounts) != 2 {
		t.Fatalf("accounts = %#v, %v", result, err)
	}
	if got := result.Accounts[0]; got.State != MailAccountReady || got.Reason != "" {
		t.Fatalf("plain@ = %s %q, want ready beside another account's changed password", got.State, got.Reason)
	}
	if got := result.Accounts[1]; got.State != MailAccountAuthenticationRequired || got.Reason != ReasonProviderAuthentication {
		t.Fatalf("rotate@ = %s %q, want authentication_required because of its credential", got.State, got.Reason)
	}
	service.serving = servingReadinessStub{err: errors.New("sync runtime is not running")}
	down, err := service.MailAccounts(context.Background(), principal)
	if err != nil || down.Accounts[0].State != MailAccountDegraded || down.Accounts[1].State != MailAccountAuthenticationRequired {
		t.Fatalf("accounts with the runtime down = %#v, %v; want degraded except authentication-required", down.Accounts, err)
	}
}

// An unreachable server reported ready for minutes. One failed attempt of a
// retried-soon kind is a blip and stays ready; two in a row (about two
// minutes when the server is unreachable) degrade the account with a reason;
// a failure that is not retried soon degrades it at once; the next success
// resets the count and the account is ready again.
func TestMailAccountDegradesAfterRepeatedProviderFailures(t *testing.T) {
	logical := clientMailbox(t, 87)
	base := postgres.MailAccountRow{LogicalMailboxID: logical, Primary: true, ProviderIdentity: "plain@example.test", ProviderKind: provider.ProviderGeneric}
	for _, test := range []struct {
		name     string
		failures uint32
		tag      vocabulary.ErrorTag
		state    MailAccountState
		reason   ProblemReason
	}{
		{"healthy", 0, "", MailAccountReady, ""},
		{"one unreachable attempt", 1, vocabulary.ErrorUnavailable, MailAccountReady, ""},
		{"two unreachable attempts", 2, vocabulary.ErrorUnavailable, MailAccountDegraded, ReasonProviderUnreachable},
		{"rate limited", 3, vocabulary.ErrorRateLimited, MailAccountDegraded, ReasonProviderRateLimited},
		{"protocol failure", 1, vocabulary.ErrorProtocol, MailAccountDegraded, ReasonProviderProtocol},
		{"tls failure", 1, vocabulary.ErrorTLS, MailAccountDegraded, ReasonProviderTLS},
		{"untagged failures", 2, "", MailAccountDegraded, ""},
	} {
		row := base
		row.FailureCount, row.FailingErrorTag = test.failures, test.tag
		account, ok := mapMailAccount(row, true)
		if !ok || account.State != test.state || account.Reason != test.reason {
			t.Errorf("%s: account = %s %q (%t), want %s %q", test.name, account.State, account.Reason, ok, test.state, test.reason)
		}
		if _, err := EncodeMailAccountsResultV1(MailAccountsResult{Accounts: []MailAccount{account}, PrimaryState: MailPrimaryAvailable}); err != nil {
			t.Errorf("%s: encode = %v", test.name, err)
		}
	}
}

// A mailbox whose credential's subject left the team reads
// authentication_required with reason credential_subject_left, over the
// authentication block the mark also set (team-foundations design §2.6).
func TestMailAccountReportsCredentialSubjectLeft(t *testing.T) {
	row := postgres.MailAccountRow{LogicalMailboxID: clientMailbox(t, 88), Primary: true, ProviderIdentity: "support@contoso.example", ProviderKind: provider.ProviderGeneric,
		BlockedErrorTag: vocabulary.ErrorAuthentication, CredentialSubjectLeft: true}
	account, ok := mapMailAccount(row, true)
	if !ok || account.State != MailAccountAuthenticationRequired || account.Reason != ReasonCredentialSubjectLeft {
		t.Fatalf("account = %s %q (%t)", account.State, account.Reason, ok)
	}
	encoded, err := EncodeMailAccountsResultV1(MailAccountsResult{Accounts: []MailAccount{account}, PrimaryState: MailPrimaryAvailable})
	if err != nil || !strings.Contains(string(encoded), `"reason":"credential_subject_left"`) {
		t.Fatalf("encode = %s, %v", encoded, err)
	}
}
