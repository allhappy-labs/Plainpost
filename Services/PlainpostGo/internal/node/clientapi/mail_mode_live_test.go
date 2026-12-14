package clientapi

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	ical "github.com/allhappy-labs/plainpost/services/core/calendar/ical"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// End to end over the durable projection: legacy routes (snapshot, deltas,
// empty-filter search, assignments) keep serving exactly the primary account
// and keep their pre-existing cursors, while the mail-mode routes list and
// page every account. A deployed non-ASCII identity is omitted from the list
// without failing it, and a foreign logical mailbox is 403.
func TestMailModeLiveClientRoutesProjectPrimaryAndServeEveryAccount(t *testing.T) {
	repository, account, primary := liveClientMutationRepository(t)
	ctx := context.Background()
	principal := mutationVerifierPrincipal(t)
	secondary, unicode := clientMailbox(t, 92), clientMailbox(t, 93)
	for logical, identityValue := range map[identity.LogicalMailboxID]string{primary: "ada@example.test"} {
		if err := repository.EnsureGenericProviderSession(ctx, account, logical, "DRAFTS", 1, liveMailModeGenericConfig(account, logical, identityValue)); err != nil {
			t.Fatal(err)
		}
	}
	commitLiveMailModeMessage(t, repository, account, primary, "primary-first", time.Date(2026, 9, 14, 10, 0, 0, 0, time.UTC))
	commitLiveMailModeMessage(t, repository, account, primary, "primary-second", time.Date(2026, 9, 14, 9, 0, 0, 0, time.UTC))

	key := cursorKey(94)
	secretStore := &clientProjectionSecretStore{key: key}
	service := newServiceWithSearches(postgresProjectionStore{repository: repository}, secretStore, &clientAttachmentIssuer{}, repositoryAccountSearchFactory{repository: repository, secrets: secretStore})
	service.assignments = postgresMailboxAssignmentReader{repository: repository}
	service.accounts = repository
	legacyFirst, err := service.Snapshot(ctx, principal, SnapshotRequest{Limit: 1})
	if err != nil || len(legacyFirst.Messages) != 1 || legacyFirst.NextCursor == "" {
		t.Fatalf("single-account legacy snapshot = %#v, %v", legacyFirst, err)
	}
	legacyTail, err := service.Deltas(ctx, principal, DeltaRequest{Limit: 5})
	if err != nil || legacyTail.NextCursor == "" {
		t.Fatalf("single-account legacy delta bootstrap = %#v, %v", legacyTail, err)
	}
	legacySearch, err := searchPage(service, ctx, principal, SearchRequest{Query: "mailmode", Limit: 1, LogicalMailboxIDs: []identity.LogicalMailboxID{}})
	if err != nil || len(legacySearch.Messages) != 1 || legacySearch.NextCursor == "" {
		t.Fatalf("single-account legacy search = %#v, %v", legacySearch, err)
	}
	assignmentsBefore, err := service.ReadMailboxAssignments(ctx, principal)
	if err != nil {
		t.Fatal(err)
	}

	for logical, identityValue := range map[identity.LogicalMailboxID]string{secondary: "grace@example.test", unicode: "jürgen@example.test"} {
		if err := repository.EnsureGenericProviderSession(ctx, account, logical, "DRAFTS", 1, liveMailModeGenericConfig(account, logical, identityValue)); err != nil {
			t.Fatalf("seed %q: %v", identityValue, err)
		}
		commitLiveMailModeMessage(t, repository, account, logical, "baseline-"+identityValue, time.Date(2026, 9, 14, 11, 0, 0, 0, time.UTC))
	}
	commitLiveMailModeMessage(t, repository, account, secondary, "secondary-live", time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC))

	// Legacy cursors issued before the other accounts: delta and search
	// cursors continue on the primary account.
	legacySecond, err := service.Snapshot(ctx, principal, SnapshotRequest{After: legacyFirst.NextCursor, Limit: 1})
	if ProblemCategory(err) != ProblemStaleCursor {
		// The account-wide revision advanced, so a snapshot continuation is
		// stale exactly as for any newer commit; a fresh legacy snapshot must
		// still hold only the primary account.
		t.Fatalf("legacy snapshot continuation across newer commits = %#v, %v; want stale cursor", legacySecond, err)
	}
	legacyAll, err := service.Snapshot(ctx, principal, SnapshotRequest{Limit: 10})
	if err != nil || liveMessageIDs(legacyAll.Messages) != "primary-first,primary-second" {
		t.Fatalf("legacy snapshot with three accounts = %q, %v; want the primary account only", liveMessageIDs(legacyAll.Messages), err)
	}
	tail, err := service.Deltas(ctx, principal, DeltaRequest{After: legacyTail.NextCursor, Limit: 5})
	if err != nil || len(tail.Changes) != 0 {
		t.Fatalf("legacy delta tail across other accounts = %#v, %v; want valid cursor and no foreign change", tail, err)
	}
	searchSecond, err := searchPage(service, ctx, principal, SearchRequest{After: legacySearch.NextCursor, Query: "mailmode", Limit: 1, LogicalMailboxIDs: []identity.LogicalMailboxID{}})
	if err != nil || len(searchSecond.Messages) != 1 {
		t.Fatalf("legacy search continuation = %#v, %v", searchSecond, err)
	}
	searchAll, err := searchPage(service, ctx, principal, SearchRequest{Query: "mailmode", Limit: 10, LogicalMailboxIDs: []identity.LogicalMailboxID{}})
	if err != nil || liveMessageIDs(searchAll.Messages) != liveMessageIDs(legacyAll.Messages) {
		t.Fatalf("empty-filter search = %q, %v; want exactly the primary scope %q", liveMessageIDs(searchAll.Messages), err, liveMessageIDs(legacyAll.Messages))
	}
	selected, err := searchPage(service, ctx, principal, SearchRequest{Query: "mailmode", Limit: 10, LogicalMailboxIDs: []identity.LogicalMailboxID{secondary}})
	if err != nil || liveMessageIDs(selected.Messages) != "secondary-live,baseline-grace@example.test" {
		t.Fatalf("selected secondary search = %q, %v", liveMessageIDs(selected.Messages), err)
	}
	if assignments, err := service.ReadMailboxAssignments(ctx, principal); err != nil || len(assignments.Assignments) != len(assignmentsBefore.Assignments) || *assignments.Assignments[0].LogicalMailboxID != primary {
		t.Fatalf("legacy assignments = %#v, %v; want primary only", assignments, err)
	}
	if message, err := service.Message(ctx, principal, MessageRequest{MessageID: "secondary-live"}); err != nil || message == nil {
		t.Fatalf("unscoped message read of another account = %#v, %v", message, err)
	}

	accounts, err := service.MailAccounts(ctx, principal)
	if err != nil || accounts.PrimaryState != MailPrimaryAvailable || len(accounts.Accounts) != 2 || accounts.Accounts[0].LogicalMailboxID != primary || !accounts.Accounts[0].Primary || accounts.Accounts[1].LogicalMailboxID != secondary {
		t.Fatalf("mail accounts = %#v, %v; want primary and secondary with the non-ASCII account omitted", accounts, err)
	}
	accountPage, err := service.AccountSnapshot(ctx, principal, AccountSnapshotRequest{Limit: 1, LogicalMailboxID: secondary})
	if err != nil || liveMessageIDs(accountPage.Messages) != "secondary-live" || accountPage.NextCursor == "" {
		t.Fatalf("secondary account snapshot = %#v, %v", accountPage, err)
	}
	accountNext, err := service.AccountSnapshot(ctx, principal, AccountSnapshotRequest{After: accountPage.NextCursor, Limit: 1, LogicalMailboxID: secondary})
	if err != nil || liveMessageIDs(accountNext.Messages) != "baseline-grace@example.test" {
		t.Fatalf("secondary account continuation = %#v, %v", accountNext, err)
	}
	if _, err := service.AccountSnapshot(ctx, principal, AccountSnapshotRequest{After: accountPage.NextCursor, Limit: 1, LogicalMailboxID: primary}); ProblemCategory(err) != ProblemStaleCursor {
		t.Fatalf("secondary cursor on the primary account = %v, want stale cursor", err)
	}
	if _, err := service.Snapshot(ctx, principal, SnapshotRequest{After: accountPage.NextCursor, Limit: 1}); ProblemCategory(err) != ProblemStaleCursor {
		t.Fatalf("account cursor on the legacy route = %v, want stale cursor", err)
	}
	allTail, err := service.AllAccountDeltas(ctx, principal, DeltaRequest{Limit: 5})
	if err != nil || allTail.NextCursor == "" {
		t.Fatalf("all-account delta bootstrap = %#v, %v", allTail, err)
	}
	commitLiveMailModeMessage(t, repository, account, secondary, "secondary-after-tail", time.Date(2026, 9, 14, 13, 0, 0, 0, time.UTC))
	allChanges, err := service.AllAccountDeltas(ctx, principal, DeltaRequest{After: allTail.NextCursor, Limit: 5})
	if err != nil || len(allChanges.Changes) != 1 || allChanges.Changes[0].LogicalMailboxID != secondary || len(allChanges.WaitingAccounts) != 0 {
		t.Fatalf("all-account delta = %#v, %v; want the secondary change", allChanges, err)
	}
	// A fourth account stuck before its first import is waiting; the others'
	// changes keep flowing on a fresh bootstrap.
	waitingAccount := clientMailbox(t, 94)
	if err := repository.EnsureGenericProviderSession(ctx, account, waitingAccount, "DRAFTS", 1, liveMailModeGenericConfig(account, waitingAccount, "lin@example.test")); err != nil {
		t.Fatal(err)
	}
	waitingTail, err := service.AllAccountDeltas(ctx, principal, DeltaRequest{Limit: 5})
	if err != nil || len(waitingTail.WaitingAccounts) != 1 || waitingTail.WaitingAccounts[0] != waitingAccount {
		t.Fatalf("all-account bootstrap with a waiting account = %#v, %v", waitingTail, err)
	}
	commitLiveMailModeMessage(t, repository, account, primary, "primary-while-waiting", time.Date(2026, 9, 14, 14, 0, 0, 0, time.UTC))
	flowing, err := service.AllAccountDeltas(ctx, principal, DeltaRequest{After: waitingTail.NextCursor, Limit: 5})
	if err != nil || len(flowing.Changes) != 1 || flowing.Changes[0].LogicalMailboxID != primary {
		t.Fatalf("all-account deltas while an account waits = %#v, %v", flowing, err)
	}
	if _, err := service.Deltas(ctx, principal, DeltaRequest{After: tail.NextCursor, Limit: 5}); err != nil {
		t.Fatalf("legacy primary deltas while another account waits = %v", err)
	}

	// The test verifier always presents sequence 1, so each request gets a
	// fresh sequence window.
	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		sessionauth.Middleware(clientAPIHTTPVerifier{principal: principal}, sessionauth.NewSequenceWindow())(newTestHTTPHandler(HTTPDependencies{Service: service, ClientAPIReady: clientAPIHTTPReady, MutationReady: clientAPIHTTPReady})).ServeHTTP(writer, request)
	})
	foreign := mustEncodeClientAPIHTTP(t, EncodeAccountSnapshotRequestV1, AccountSnapshotRequest{Limit: 1, LogicalMailboxID: clientMailbox(t, 99)})
	request := httptest.NewRequest(http.MethodPost, "/v1/mail/snapshot", bytes.NewReader(foreign))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	assertClientAPIProblem(t, response, http.StatusForbidden, ProblemUnauthorized)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/mail/accounts", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("GET /v1/mail/accounts = %d %s", response.Code, response.Body.String())
	}
	if decoded, err := DecodeMailAccountsResultV1(response.Body.Bytes()); err != nil || len(decoded.Accounts) != 3 || decoded.PrimaryState != MailPrimaryAvailable {
		t.Fatalf("accounts family = %#v, %v", decoded, err)
	}
}

func liveMailModeGenericConfig(account identity.AccountID, logical identity.LogicalMailboxID, providerIdentity string) provider.SessionConfig {
	return provider.SessionConfig{
		Account: account, Logical: logical, Provider: provider.ProviderGeneric,
		IMAPUsername: "login", SMTPUsername: "login",
		Generic: &provider.GenericProfile{
			Authentication:   provider.AuthenticationAppPassword,
			IMAP:             provider.Endpoint{Host: "imap.example.test", Port: 993, Security: provider.TransportImplicitTLS},
			SMTP:             provider.Endpoint{Host: "smtp.example.test", Port: 587, Security: provider.TransportSTARTTLS},
			SentPolicy:       provider.SentDisabled,
			ProviderIdentity: providerIdentity,
		},
	}
}

// commitLiveMailModeMessage commits one baseline-complete page with a unique
// generic message identity and the shared search word "mailmode".
func commitLiveMailModeMessage(t *testing.T, repository *postgres.Repository, account identity.AccountID, logical identity.LogicalMailboxID, id string, receivedAt time.Time) {
	t.Helper()
	ctx := context.Background()
	checkpoint, err := repository.LoadMailboxCheckpoint(ctx, account, logical, "DRAFTS")
	if err != nil {
		t.Fatal(err)
	}
	delta := liveClientProjectionDelta(logical, id, "thread-"+id, "raw-"+id, "mailmode "+id, checkpoint.Revision)
	delta.ExpectedCursor, delta.Cursor = checkpoint.Cursor, checkpoint.Cursor+"+"+id
	delta.BaselineComplete = true
	delta.Messages[0].ReceivedAt = receivedAt
	if _, err := repository.CommitProjectionDelta(ctx, account, delta); err != nil {
		t.Fatal(err)
	}
}

func liveMessageIDs(messages []Message) string {
	var buffer bytes.Buffer
	for index, message := range messages {
		if index > 0 {
			buffer.WriteByte(',')
		}
		buffer.WriteString(message.ID)
	}
	return buffer.String()
}

// A waiting account's first import completing makes the all-account cursor
// stale for every account. With the cursor at R, the primary commits
// R+1..R+5 and the secondary completes at R+6: snapshotting only the account
// that completed (the former contract) loses the primary's five changes,
// while the documented recovery (fresh bootstrap, then snapshot every listed
// non-waiting account, then continue) delivers every change exactly as
// committed. Leftover reservations never count as waiting accounts.
func TestMailModeLiveWaitingAccountCompletionRecoveryDeliversEveryReadyChange(t *testing.T) {
	repository, account, primary := liveClientMutationRepository(t)
	ctx := context.Background()
	principal := mutationVerifierPrincipal(t)
	secondary := clientMailbox(t, 92)
	if err := repository.EnsureGenericProviderSession(ctx, account, primary, "DRAFTS", 1, liveMailModeGenericConfig(account, primary, "ada@example.test")); err != nil {
		t.Fatal(err)
	}
	commitLiveMailModeMessage(t, repository, account, primary, "primary-before", time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC))
	if err := repository.EnsureGenericProviderSession(ctx, account, secondary, "DRAFTS", 1, liveMailModeGenericConfig(account, secondary, "grace@example.test")); err != nil {
		t.Fatal(err)
	}
	// 201 reservations left behind (a provider mailbox row, no configuration)
	// would exceed the 200 waiting-account bound if they counted.
	for index := 0; index < 201; index++ {
		raw := make([]byte, 32)
		raw[0], raw[1], raw[31] = 0xfe, byte(index), 1
		reservation, err := identity.NewLogicalMailboxID(raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := repository.EnsureProviderMailbox(ctx, account, reservation, "DRAFTS", 1); err != nil {
			t.Fatal(err)
		}
	}

	service := newServiceWithSearches(postgresProjectionStore{repository: repository}, &clientProjectionSecretStore{key: cursorKey(95)}, &clientAttachmentIssuer{}, nil)
	service.accounts = repository
	known := map[string]identity.LogicalMailboxID{}
	snapshotAccount := func(logical identity.LogicalMailboxID) {
		t.Helper()
		after := ""
		for {
			page, err := service.AccountSnapshot(ctx, principal, AccountSnapshotRequest{After: after, Limit: 2, LogicalMailboxID: logical})
			if err != nil {
				t.Fatalf("snapshot %x = %v", logical[:1], err)
			}
			for _, message := range page.Messages {
				known[message.ID] = logical
			}
			if page.NextCursor == "" {
				return
			}
			after = page.NextCursor
		}
	}
	applyDeltas := func(cursor string) string {
		t.Helper()
		for {
			page, err := service.AllAccountDeltas(ctx, principal, DeltaRequest{After: cursor, Limit: 3})
			if err != nil {
				t.Fatalf("deltas = %v", err)
			}
			for _, change := range page.Changes {
				if change.Kind == "upsert" && change.MessageID != nil {
					known[*change.MessageID] = change.LogicalMailboxID
				}
			}
			if page.NextCursor == cursor || len(page.Changes) == 0 {
				return page.NextCursor
			}
			cursor = page.NextCursor
		}
	}

	// Client state at revision R: tail cursor plus a snapshot of the ready
	// primary account. The reservations are not waiting accounts.
	tail, err := service.AllAccountDeltas(ctx, principal, DeltaRequest{Limit: 3})
	if err != nil || len(tail.WaitingAccounts) != 1 || tail.WaitingAccounts[0] != secondary {
		t.Fatalf("bootstrap at R = %#v, %v; want only the configured secondary waiting", tail.WaitingAccounts, err)
	}
	snapshotAccount(primary)

	primaryChanges := []string{"primary-r1", "primary-r2", "primary-r3", "primary-r4", "primary-r5"}
	for index, id := range primaryChanges {
		commitLiveMailModeMessage(t, repository, account, primary, id, time.Date(2026, 9, 16, 10, index, 0, 0, time.UTC))
	}
	commitLiveMailModeMessage(t, repository, account, secondary, "secondary-baseline", time.Date(2026, 9, 16, 11, 0, 0, 0, time.UTC))

	if _, err := service.AllAccountDeltas(ctx, principal, DeltaRequest{After: tail.NextCursor, Limit: 3}); ProblemCategory(err) != ProblemStaleCursor {
		t.Fatalf("cursor at R after the secondary completed = %v, want stale cursor", err)
	}

	// The former recovery: snapshot only the account that completed, then a
	// fresh bootstrap. The primary's R+1..R+5 never arrive.
	formerKnown := map[string]identity.LogicalMailboxID{}
	for id, logical := range known {
		formerKnown[id] = logical
	}
	saved := known
	known = formerKnown
	snapshotAccount(secondary)
	formerFresh, err := service.AllAccountDeltas(ctx, principal, DeltaRequest{Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	applyDeltas(formerFresh.NextCursor)
	lost := 0
	for _, id := range primaryChanges {
		if _, ok := known[id]; !ok {
			lost++
		}
	}
	if lost != len(primaryChanges) {
		t.Fatalf("former recovery lost %d of %d primary changes; the scenario no longer reproduces the loss", lost, len(primaryChanges))
	}
	known = saved

	// The documented recovery.
	fresh, err := service.AllAccountDeltas(ctx, principal, DeltaRequest{Limit: 3})
	if err != nil || len(fresh.WaitingAccounts) != 0 {
		t.Fatalf("fresh bootstrap = %#v, %v", fresh, err)
	}
	commitLiveMailModeMessage(t, repository, account, primary, "primary-between-bootstrap-and-snapshot", time.Date(2026, 9, 16, 12, 0, 0, 0, time.UTC))
	accounts, err := service.MailAccounts(ctx, principal)
	if err != nil {
		t.Fatal(err)
	}
	waiting := map[identity.LogicalMailboxID]bool{}
	for _, logical := range fresh.WaitingAccounts {
		waiting[logical] = true
	}
	snapshotted := 0
	for _, listed := range accounts.Accounts {
		if !waiting[listed.LogicalMailboxID] {
			snapshotAccount(listed.LogicalMailboxID)
			snapshotted++
		}
	}
	if snapshotted != 2 {
		t.Fatalf("snapshotted %d accounts, want both ready accounts", snapshotted)
	}
	commitLiveMailModeMessage(t, repository, account, primary, "primary-after-snapshot", time.Date(2026, 9, 16, 13, 0, 0, 0, time.UTC))
	applyDeltas(fresh.NextCursor)

	want := map[string]identity.LogicalMailboxID{"primary-before": primary, "secondary-baseline": secondary, "primary-between-bootstrap-and-snapshot": primary, "primary-after-snapshot": primary}
	for _, id := range primaryChanges {
		want[id] = primary
	}
	for id, logical := range want {
		if known[id] != logical {
			t.Fatalf("documented recovery is missing %q (have %d messages)", id, len(known))
		}
	}
	if len(known) != len(want) {
		t.Fatalf("documented recovery knows %d messages, want exactly %d", len(known), len(want))
	}
}

// Removing the provider account a calendar connection sends through always
// succeeds: the importer's removal erases the credentials and clears the
// connection's sending mailbox, and an already admitted invitation response
// pauses as remap-required instead of failing or stranding the account.
func TestMailModeLiveRemovingCalendarSenderReportsRemapRequired(t *testing.T) {
	f := newCalendarLiveFixture(t, "me@example.test", responseICS, 14)
	ctx := context.Background()
	store, err := f.repo.NewSecretStore(ctx, calendarLiveAPIKeySource{}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	sender := clientMailbox(t, 95)
	record := provider.ProviderImportRecord{
		Account: f.account, Logical: sender, ProviderIdentity: "me@example.test", ProviderKind: provider.ProviderGmail, Digest: [32]byte{95},
		Session: provider.SessionConfig{Account: f.account, Logical: sender, Provider: provider.ProviderGmail, IMAPUsername: "me@example.test", SMTPUsername: "me@example.test", GoogleOAuthClient: provider.GoogleOAuthClientDesktop},
		Catalog: provider.MailboxCatalog{Mailboxes: []provider.ProviderMailboxDescriptor{
			{ID: "INBOX", DisplayName: "INBOX", Selectable: true, SpecialUse: provider.SpecialUseInbox},
			{ID: "[Gmail]/Sent Mail", DisplayName: "Sent Mail", Selectable: true, SpecialUse: provider.SpecialUseSent},
			{ID: "[Gmail]/Drafts", DisplayName: "Drafts", Selectable: true, SpecialUse: provider.SpecialUseDrafts},
			{ID: "[Gmail]/Trash", DisplayName: "Trash", Selectable: true, SpecialUse: provider.SpecialUseTrash},
		}},
	}
	if err := f.repo.ReserveProviderImport(ctx, f.account, sender); err != nil {
		t.Fatal(err)
	}
	credential, err := secrets.NewMailboxSecretRef(f.account, sender, secrets.SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, credential, []byte(`{"synthetic":"credential"}`)); err != nil {
		t.Fatal(err)
	}
	if state, _, err := f.repo.CommitProviderImport(ctx, record); err != nil || state != provider.ImportStateCreated {
		t.Fatalf("import state=%q err=%v", state, err)
	}
	// The connection now sends through the imported account.
	connection := f.conn
	connection.Generation, connection.SendingMailbox = 2, sender
	if err := f.repo.PutConnection(ctx, connection, 1); err != nil {
		t.Fatal(err)
	}

	delta := mail.ProviderDelta{LogicalMailbox: f.conn.SendingMailbox, Provider: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, Revision: 1, Cursor: "c", Messages: []mail.Message{{ID: "remap-message", ThreadID: "remap-thread", From: []mail.Address{{Mailbox: "host@example.test"}}, To: []mail.Address{{Mailbox: "me@example.test"}}, ReceivedAt: time.Now()}}, Memberships: []mail.Membership{{LogicalMailbox: f.conn.SendingMailbox, Provider: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, RawID: "1", MessageID: "remap-message"}}}
	if _, err := f.repo.CommitProjectionDelta(ctx, f.account, delta); err != nil {
		t.Fatal(err)
	}
	invitations, err := ical.ParseInvitations(f.source.Data)
	if err != nil {
		t.Fatal(err)
	}
	invitation := invitations[0]
	invitation.ID, invitation.Event, invitation.MessageID, invitation.Method, invitation.State, invitation.AttendeeAddress = "remap-invite", "remap-identity", "remap-message", "REQUEST", "actionable", connection.AttendeeAddress
	if err := f.repo.UpsertInvitations(ctx, f.account, invitation.MessageID, []calendar.Invitation{invitation}); err != nil {
		t.Fatal(err)
	}
	principal := clientAPIHTTPPrincipalForPolicy()
	principal.AccountID = f.account
	status := calendar.Participation("accepted")
	command := calendar.Command{OperationID: "remap-response", Connection: connection.ID, Generation: connection.Generation, Event: invitation.Event, Invitation: invitation.ID, Revision: invitation.Revision, Scope: "occurrence", Response: &status}
	admitted, err := f.service.SubmitCalendar(ctx, principal, CalendarCommandRequest{Command: command})
	if err != nil || admitted.Receipt.Calendar != "pending" || admitted.Receipt.Delivery != "pending" {
		t.Fatal(admitted, err)
	}

	reconfigurer := &liveRemovalReconfigurer{}
	opener, err := provider.NewOpener(provider.GoogleOAuthRuntimeConfig{})
	if err != nil {
		t.Fatal(err)
	}
	importer, err := provider.NewProviderImport(provider.ProviderImportDependencies{Opener: opener, Secrets: secrets.CorePort(store), Repository: f.repo, Reconfigurer: reconfigurer, Digest: provider.NewProviderImportDigest(secrets.CorePort(store))})
	if err != nil {
		t.Fatal(err)
	}
	removed, err := importer.Remove(ctx, f.account, sender, "me@example.test")
	if err != nil || !removed || reconfigurer.calls != 1 {
		t.Fatalf("Remove() = %v, %v; reconfigure calls=%d", removed, err, reconfigurer.calls)
	}
	if _, err := store.Get(ctx, credential); !errors.Is(err, secrets.ErrNotFound) {
		t.Fatalf("credential after removal err=%v, want not found", err)
	}
	connections, err := f.repo.Connections(ctx, f.account)
	if err != nil || len(connections) != 1 || connections[0].SendingMailbox != (identity.LogicalMailboxID{}) || connections[0].Generation != connection.Generation || !connections[0].Enabled {
		t.Fatalf("connections after removal = %+v, %v; want the same enabled generation without a sending mailbox", connections, err)
	}

	if err := f.worker(&calendarLiveMail{}, time.Now()).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	polled, err := f.service.CalendarReceipts(ctx, principal, CalendarOperationReadRequest{OperationIDs: []string{command.OperationID}})
	if err != nil || len(polled.Receipts) != 1 {
		t.Fatal(polled, err)
	}
	if got := polled.Receipts[0]; got.Calendar != "pending" || got.Delivery != "pending" || got.Code != "remap_required" || f.provider.writes != 0 {
		t.Fatalf("receipt after removing the sender = %+v (provider writes %d); want pending remap_required", got, f.provider.writes)
	}
}

type liveRemovalReconfigurer struct{ calls int }

func (reconfigurer *liveRemovalReconfigurer) Reconfigure(context.Context, identity.AccountID) error {
	reconfigurer.calls++
	return nil
}

// Over HTTP and the durable projection: a message's coordinates list every
// active mailbox membership, and after a UIDVALIDITY change retires a mailbox
// epoch that mailbox is omitted (a message left without coordinates is
// omitted too) until the successor epoch's baseline records new UIDs.
func TestMailModeLiveMirrorCoordinatesRouteOmitsEpochResetMailbox(t *testing.T) {
	repository, account, logical := liveClientMutationRepository(t)
	ctx := context.Background()
	principal := mutationVerifierPrincipal(t)
	if err := repository.EnsureProviderMailbox(ctx, account, logical, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	commit := func(mailbox, messageID, rawID string, uidValidity uint32) {
		t.Helper()
		checkpoint, err := repository.LoadMailboxCheckpoint(ctx, account, logical, mailbox)
		if err != nil {
			t.Fatal(err)
		}
		delta := liveClientProjectionDelta(logical, messageID, "thread-"+messageID, rawID, "coordinates "+messageID, checkpoint.Revision)
		delta.Provider, delta.Memberships[0].Provider = checkpoint.Provider, checkpoint.Provider
		delta.ExpectedCursor, delta.Cursor = checkpoint.Cursor, checkpoint.Cursor+"+"+rawID
		delta.BaselineComplete, delta.ObservedUIDValidity = true, uidValidity
		delta.Messages[0].RFCMessageID = "<" + messageID + "@example.test>"
		delta.Memberships[0].Flags = []mail.MessageFlag{mail.FlagSeen}
		if _, err := repository.CommitProjectionDelta(ctx, account, delta); err != nil {
			t.Fatal(err)
		}
	}
	commit("DRAFTS", "coordinates-both", "5", 17)
	commit("INBOX", "coordinates-both", "11", 23)
	commit("DRAFTS", "coordinates-drafts-only", "6", 17)

	service := &Service{coordinates: repository}
	body := mustEncodeClientAPIHTTP(t, EncodeMirrorCoordinatesRequestV1, MirrorCoordinatesRequest{MessageIDs: []string{"coordinates-both", "coordinates-drafts-only", "coordinates-unknown"}})
	read := func() MirrorCoordinatesResult {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, "/v1/mail/mirror/coordinates", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		// The test verifier signs every request with sequence 1, so each read
		// gets its own sequence window.
		sessionauth.Middleware(clientAPIHTTPVerifier{principal: principal}, sessionauth.NewSequenceWindow())(newTestHTTPHandler(HTTPDependencies{Service: service, ClientAPIReady: clientAPIHTTPReady, MutationReady: clientAPIHTTPReady})).ServeHTTP(response, request)
		result, err := DecodeMirrorCoordinatesResultV1(response.Body.Bytes())
		if response.Code != http.StatusOK || err != nil {
			t.Fatalf("coordinates = %d %s (%v)", response.Code, response.Body.String(), err)
		}
		return result
	}
	before := read()
	if len(before.Records) != 2 || before.Records[0].MessageID != "coordinates-both" || len(before.Records[0].Memberships) != 2 || before.Records[1].MessageID != "coordinates-drafts-only" {
		t.Fatalf("coordinates before UIDVALIDITY change = %#v", before)
	}
	drafts, inbox := before.Records[0].Memberships[0], before.Records[0].Memberships[1]
	if drafts.MailboxPath != "DRAFTS" || drafts.UIDValidity != 17 || drafts.UID != 5 || inbox.MailboxPath != "INBOX" || inbox.UIDValidity != 23 || inbox.UID != 11 || inbox.LogicalMailboxID != logical || len(inbox.Flags) != 1 || inbox.Flags[0] != "seen" {
		t.Fatalf("memberships before UIDVALIDITY change = %#v", before.Records[0].Memberships)
	}
	if rfc := before.Records[1].RFCMessageID; rfc == nil || *rfc != "<coordinates-drafts-only@example.test>" {
		t.Fatalf("RFC Message-ID = %v", rfc)
	}

	checkpoint, err := repository.LoadMailboxCheckpoint(ctx, account, logical, "DRAFTS")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ResetMailboxCheckpoint(ctx, account, checkpoint, 18); err != nil {
		t.Fatal(err)
	}
	after := read()
	if len(after.Records) != 1 || after.Records[0].MessageID != "coordinates-both" || len(after.Records[0].Memberships) != 1 || after.Records[0].Memberships[0].MailboxPath != "INBOX" {
		t.Fatalf("coordinates after DRAFTS UIDVALIDITY change = %#v; want the retired DRAFTS epoch omitted", after)
	}
}
