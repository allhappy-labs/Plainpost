package convobject_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/core/policy/convobjects"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/convobject"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/tenantkeystest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// liveStore is a migrated Node database on a fresh schema with one account and one logical
// mailbox. Skips without TEST_POSTGRES_URL; fails instead with PLAINPOST_REQUIRE_LIVE_POSTGRES=1.
func liveStore(t *testing.T) (*nodepostgres.Repository, identity.AccountID, identity.LogicalMailboxID) {
	t.Helper()
	base := os.Getenv("TEST_POSTGRES_URL")
	if base == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for live PostgreSQL tests")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("node_convobject_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
	})
	parsed, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	repository, err := nodepostgres.Open(ctx, parsed.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(repository.Close)
	repository.SetContentSealer(contentseal.New(tenantkeystest.NewEphemeral(), repository.TenantOf))
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000901")
	if err := repository.EnsureAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{7}, 32))
	if err := repository.EnsureProviderMailbox(ctx, account, logical, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	return repository, account, logical
}

// Two people of one tenant and the team, through the service and the real store: each person's
// pin is theirs alone, the team's status and a person's comment are everyone's, and a write the
// owner rule refuses never reaches the store.
func TestLiveServicePeopleAndTheTeam(t *testing.T) {
	repository, account, logical := liveStore(t)
	ctx := context.Background()
	clock := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	service := convobject.Service{Store: repository, Now: func() time.Time { clock = clock.Add(time.Minute); return clock }}
	alice := convobject.Asker{Account: account, Person: convobject.Person([16]byte{0xa1})}
	bob := convobject.Asker{Account: account, Person: convobject.Person([16]byte{0xb0})}
	team := convobject.Team(account)
	scope := identity.EncodeLogicalMailboxID(logical)
	key := "cv1_" + "5555555555555555555555555555555555555555"
	write := func(asker convobject.Asker, operation, kind, owner string, visibility convobjects.Visibility, base, payload string) (convobjects.WriteResult, error) {
		return service.Write(ctx, asker, convobjects.WriteRequest{OperationID: operation, Write: convobjects.Write{ObjectID: convobjects.SingleObjectID(scope, kind, owner, key),
			Scope: scope, ConversationKey: key, Keys: []string{key}, ObjectKind: kind, Owner: owner, Visibility: visibility, BaseRevision: base,
			Actor: []byte(`{"person":"` + asker.Person + `"}`), Payload: []byte(payload)}})
	}
	if _, err := write(alice, "a1", "pin", alice.Person, convobjects.VisibilityOwner, "0", `{}`); err != nil {
		t.Fatal(err)
	}
	if _, err := write(bob, "b1", "pin", bob.Person, convobjects.VisibilityOwner, "0", `{}`); err != nil {
		t.Fatal(err)
	}
	status, err := write(alice, "a2", "status", team, convobjects.VisibilityScope, "0", `{"state":"waiting","reopenOnReply":true}`)
	if err != nil {
		t.Fatal(err)
	}
	// Bob closes the team's status on Alice's revision.
	if _, err := write(bob, "b2", "status", team, convobjects.VisibilityScope, fmt.Sprint(status.Revision), `{"state":"done","reopenOnReply":true}`); err != nil {
		t.Fatal(err)
	}
	// Bob may not touch Alice's pin, nor write one in her name.
	if _, err := write(bob, "b3", "pin", alice.Person, convobjects.VisibilityOwner, "1", `{}`); !errors.Is(err, convobject.ErrUnauthorized) {
		t.Fatalf("bob writes alice's pin = %v", err)
	}
	for _, test := range []struct {
		asker convobject.Asker
		want  []string
	}{{alice, []string{"pin:" + alice.Person, "status:" + team}}, {bob, []string{"pin:" + bob.Person, "status:" + team}}} {
		page, err := service.Changes(ctx, test.asker, convobjects.ChangesRequest{Scope: scope, Limit: convobjects.MaxPageSize})
		if err != nil || page.Revision != 4 || page.More {
			t.Fatalf("changes = %+v, %v", page, err)
		}
		var got []string
		for _, object := range page.Objects {
			got = append(got, object.ObjectKind+":"+object.Owner)
		}
		if fmt.Sprint(got) != fmt.Sprint(test.want) {
			t.Fatalf("%s sees %v; want %v", test.asker.Person, got, test.want)
		}
		last := page.Objects[len(page.Objects)-1]
		if last.Revision != "4" || string(last.Payload) != `{"state":"done","reopenOnReply":true}` || !last.CreatedAt.Before(last.UpdatedAt) {
			t.Fatalf("the team's status = %+v", last)
		}
	}
}
