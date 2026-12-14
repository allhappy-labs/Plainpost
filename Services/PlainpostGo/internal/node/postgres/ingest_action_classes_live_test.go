package postgres

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func enqueueLiveAction(t *testing.T, repository *Repository, logical identity.LogicalMailboxID, source, sourceRef, message string) string {
	t.Helper()
	var id string
	if err := repository.Transact(context.Background(), func(tx ingest.Tx) error {
		var err error
		id, err = ingest.ActionQueue{}.Enqueue(context.Background(), tx, ingest.Action{AccountID: liveAccount.String(), MailboxID: identity.EncodeLogicalMailboxID(logical), MessageID: message, Kind: ingest.ActionMove, DestinationRole: "archive", Source: source, SourceRef: sourceRef})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

func claimedMessages(claims []ingest.ClaimedAction) string {
	ids := make([]string, 0, len(claims))
	for _, claim := range claims {
		ids = append(ids, claim.Action.MessageID)
	}
	return strings.Join(ids, ",")
}

// A bulk mail job's moves have their own worker: the foreground claim leaves them, the bulk
// claim takes only them, and the tenant erase's drain takes both.
func TestLiveClaimSplitsBulkMailMovesFromOtherActions(t *testing.T) {
	setup := func(t *testing.T) *Repository {
		repository, logical := liveRepository(t)
		if _, err := repository.pool.Exec(context.Background(), "INSERT INTO node_logical_mailboxes(account_id,id) VALUES($1,$2)", liveAccount.String(), logical.Bytes()); err != nil {
			t.Fatal(err)
		}
		// The bulk moves are older, so an unfiltered FIFO claim takes them first.
		enqueueLiveAction(t, repository, logical, ingest.BulkMailSource, "job", "bulk-1")
		enqueueLiveAction(t, repository, logical, ingest.BulkMailSource, "job", "bulk-2")
		enqueueLiveAction(t, repository, logical, "rules", "rule", "rule-1")
		return repository
	}
	ctx := context.Background()
	repository := setup(t)
	now := time.Now().UTC().Add(time.Minute)
	foreground, err := repository.ClaimIngestActions(ctx, "fg", now, 2*time.Minute, 1, ingest.ForegroundActions)
	if err != nil || claimedMessages(foreground) != "rule-1" {
		t.Fatalf("foreground claim = %s, %v; want only the rule's move", claimedMessages(foreground), err)
	}
	bulk, err := repository.ClaimIngestActions(ctx, "bulk", now, 2*time.Minute, 10, ingest.BulkMailActions)
	if err != nil || claimedMessages(bulk) != "bulk-1,bulk-2" || bulk[0].Action.Source != ingest.BulkMailSource {
		t.Fatalf("bulk claim = %s, %v; want both bulk moves", claimedMessages(bulk), err)
	}
	if again, err := repository.ClaimIngestActions(ctx, "fg", now, 2*time.Minute, 10, ingest.ForegroundActions); err != nil || len(again) != 0 {
		t.Fatalf("foreground claim again = %s, %v", claimedMessages(again), err)
	}

	all := setup(t)
	everything, err := all.ClaimIngestActions(ctx, "erase", now, 2*time.Minute, 10, ingest.AllActions)
	if err != nil || claimedMessages(everything) != "bulk-1,bulk-2,rule-1" {
		t.Fatalf("unfiltered claim = %s, %v; want every action in order", claimedMessages(everything), err)
	}
}
