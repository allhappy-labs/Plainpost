package acceptance

// The core's search v2 wire against the real Node (P6-n): core/nodeclient/wire's search codec over P6-t's live lane
// (nodeClientWorld: the Node's own client stack over Postgres, TLS with HTTP/2), answered by clientapi's SearchV2
// over the Node's index. A package outside the core may not depend on the core's SQLite store (the boundary test), so
// this drives the wire the search phase sends and reads, page by page, plus the mirror-coordinate read the on-demand
// mirror makes for a hit; core/nodeclient/search runs the phase itself over the same wire against nodetest.

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire/mailmode"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestNodeSearchWireAgainstALiveNode(t *testing.T) {
	w := newNodeClientWorld(t)
	ctx := context.Background()
	w.node.commitMessage("live-1", "a@example.test", "me@example.test", "Lighthouse alpha")
	w.node.commitMessage("live-2", "b@example.test", "me@example.test", "Lighthouse beta")
	w.node.commitMessage("live-3", "c@example.test", "me@example.test", "Harbour gamma")
	// The provider mailbox reported its UIDVALIDITY, so the messages have mirror coordinates (as a synced one has).
	pool, err := pgxpool.New(ctx, schemaURL(t, w.node.databaseURL, w.node.schema))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE node_provider_mailboxes SET observed_uid_validity=7 WHERE account_id=$1 AND logical_mailbox=$2",
		w.node.principal.AccountID.String(), w.node.mailbox.Bytes()); err != nil {
		t.Fatal(err)
	}
	pool.Close()

	search := func(after string, limit uint16) nodeclient.Response {
		t.Helper()
		body, err := wire.EncodeSearchRequestV2(wire.SearchRequest{After: after, Limit: limit,
			LogicalMailboxIDs: []identity.LogicalMailboxID{w.node.mailbox}, Query: "lighthouse"})
		if err != nil {
			t.Fatal(err)
		}
		response, err := w.session.Send(ctx, nodeclient.Request{Method: http.MethodPost, Path: wire.SearchPath, Body: body})
		if err != nil {
			t.Fatalf("POST /v1/search: %v", err)
		}
		return response
	}
	read := func(response nodeclient.Response) wire.SearchPage {
		t.Helper()
		if response.Status != http.StatusOK {
			t.Fatalf("search answered %d %s", response.Status, response.Body)
		}
		page, err := wire.DecodeSearchPageV2(response.Body)
		if err != nil {
			t.Fatalf("the Node's page doesn't read strictly: %v (%s)", err, response.Body)
		}
		return page
	}

	// A chain of one-hit pages: each hit names its account (owners), the second page ends the chain.
	first := read(search("", 1))
	if len(first.Messages) != 1 || len(first.Owners) != 1 || first.Owners[0] != w.node.mailbox || first.NextCursor == "" {
		t.Fatalf("first page %+v", first)
	}
	second := read(search(first.NextCursor, 1))
	if len(second.Messages) != 1 || second.NextCursor != "" || second.Messages[0].ID == first.Messages[0].ID {
		t.Fatalf("second page %+v", second)
	}
	for _, page := range []wire.SearchPage{first, second} {
		if !strings.HasPrefix(page.Messages[0].Subject, "Lighthouse") {
			t.Fatalf("hit %q", page.Messages[0].Subject)
		}
	}
	t.Logf("bodySearched first=%v second=%v", first.BodySearched, second.BodySearched)

	// A cursor the Node doesn't know is a stale_cursor problem (what restarts the phase's chain once).
	stale := search("not-a-cursor", 10)
	problem, err := mailmode.ReadProblemV1(stale.Body)
	if stale.Status != http.StatusConflict || err != nil || problem.Category != "stale_cursor" {
		t.Fatalf("a bad cursor answered %d %s (%v)", stale.Status, stale.Body, err)
	}

	// The on-demand mirror's read for the hits: their coordinates in the searched account.
	hits := []string{first.Messages[0].ID, second.Messages[0].ID}
	slices.Sort(hits)
	body, err := mailmode.EncodeMirrorCoordinatesRequestV1(mailmode.MirrorCoordinatesRequest{MessageIDs: hits})
	if err != nil {
		t.Fatal(err)
	}
	response, err := w.session.Send(ctx, nodeclient.Request{Method: http.MethodPost, Path: "/v1/mail/mirror/coordinates", Body: body})
	if err != nil || response.Status != http.StatusOK {
		t.Fatalf("coordinates: %v %d %s", err, response.Status, response.Body)
	}
	coordinates, err := mailmode.DecodeMirrorCoordinatesResultV1(response.Body)
	if err != nil || len(coordinates.Records) != 2 {
		t.Fatalf("coordinates %+v %v", coordinates, err)
	}
	for _, record := range coordinates.Records {
		if len(record.Memberships) != 1 || record.Memberships[0].LogicalMailboxID != w.node.mailbox || record.Memberships[0].UIDValidity != 7 {
			t.Fatalf("coordinate %+v", record)
		}
	}

	// A query past the wire's bound is refused before anything is sent.
	if _, err := wire.EncodeSearchRequestV2(wire.SearchRequest{Limit: 1, LogicalMailboxIDs: []identity.LogicalMailboxID{w.node.mailbox},
		Query: strings.Repeat("q", wire.MaxSearchQueryBytes+1)}); err == nil {
		t.Fatal("an over-long query encoded")
	}
	if !w.listener.allHTTP2() {
		t.Fatal("a request didn't use HTTP/2")
	}
}
