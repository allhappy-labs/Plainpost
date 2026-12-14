package clientapi

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/core/policy/convobjects"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/convobject"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The routes over the real store: two people's devices of one account through the HTTP handler,
// the policy point and the service. Their pins stay their own, the team's assignment is shared,
// a stale write gets the stored record, and the data export (admin only) holds everything.
func TestLiveConversationObjectRoutesOverPostgres(t *testing.T) {
	rawURL := os.Getenv("TEST_POSTGRES_URL")
	if rawURL == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for live PostgreSQL tests")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, rawURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	schema := fmt.Sprintf("conversation_objects_api_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
	u, _ := url.Parse(rawURL)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	repository, err := postgres.Open(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	repository.SetContentSealer(contentseal.New(testContentKeys, repository.TenantOf))
	defer repository.Close()
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	store := &recordingConversationStore{}
	service, alice := conversationTestService(store)
	service.conversationObjects = repository
	service.dataExport = repository
	service.accounts = repository
	service.searchSettings = repository
	service.searchBodyIndexDefault = true
	if err := repository.EnsureAccount(ctx, alice.AccountID); err != nil {
		t.Fatal(err)
	}
	logical := clientMailboxBytes(7)
	if err := repository.EnsureProviderMailbox(ctx, alice.AccountID, logical, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	bob := alice
	bob.PersonID = [16]byte{0xb0}
	bob.ClientID, _ = identity.ParseDeviceID("20000000-0000-4000-8000-000000000999")

	team := convobject.Team(alice.AccountID)
	post := func(principal sessionauth.Principal, path string, body []byte) (int, []byte) {
		response := serveConversationObjects(t, service, principal, http.MethodPost, path, body)
		return response.Code, response.Body.Bytes()
	}
	for _, p := range []sessionauth.Principal{alice, bob} {
		pin := conversationTestWrite("pin", convobject.Person(p.PersonID), convobjects.VisibilityOwner, `{}`)
		if code, body := post(p, conversationObjectWritePath, writeRequestBody(t, pin)); code != http.StatusOK {
			t.Fatalf("pin = %d %s", code, body)
		}
	}
	assignment := conversationTestWrite("assignment", team, convobjects.VisibilityScope, `{"assignee":"`+convobject.Person(alice.PersonID)+`"}`)
	if code, body := post(alice, conversationObjectWritePath, writeRequestBody(t, assignment)); code != http.StatusOK {
		t.Fatalf("assignment = %d %s", code, body)
	}
	// Bob reassigns from the same base Alice created on: he lost, and gets her record.
	reassign := conversationTestWrite("assignment", team, convobjects.VisibilityScope, `{"assignee":null}`)
	code, body := post(bob, conversationObjectWritePath, writeRequestBody(t, reassign))
	conflict, err := convobjects.DecodeConflict(body)
	if code != http.StatusConflict || err != nil || conflict.Current == nil || conflict.Current.Revision != "3" || string(conflict.Current.Payload) != string(assignment.Payload) {
		t.Fatalf("stale reassign = %d %s, %v", code, body, err)
	}
	changes, _ := convobjects.ChangesRequest{Scope: identity.EncodeLogicalMailboxID(logical), Limit: convobjects.MaxPageSize}.MarshalJSON()
	for _, p := range []sessionauth.Principal{alice, bob} {
		code, body := post(p, conversationObjectChangesPath, changes)
		page, err := convobjects.DecodeChangesResult(body)
		if code != http.StatusOK || err != nil || len(page.Objects) != 2 || page.Revision != 3 {
			t.Fatalf("changes = %d %s, %v", code, body, err)
		}
		if page.Objects[0].Owner != convobject.Person(p.PersonID) || page.Objects[1].ObjectKind != "assignment" {
			t.Fatalf("%x sees %+v", p.PersonID, page.Objects)
		}
	}
	// The export is an admin's, and holds both people's pins and the assignment.
	exporter := alice
	exporter.Role = "admin"
	raw, err := service.DataExport(ctx, exporter)
	if err != nil {
		t.Fatal(err)
	}
	document, err := DecodeDataExportV1(raw)
	if err != nil || len(document.ConversationObjects) != 3 {
		t.Fatalf("export = %+v, %v", document.ConversationObjects, err)
	}
	if !bytes.Contains(raw, []byte(`"conversationObjects":[{`)) {
		t.Fatalf("export = %s", raw)
	}
	if len(store.writes) != 0 {
		t.Fatal("the recording store was reached; the routes should use the repository")
	}
}
