package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
)

// A reconnect advances the generation only on completion, and settles work
// admitted under the replaced generation so its receipts resolve.
func TestCalendarLiveReconnectSettlesOldGenerationWork(t *testing.T) {
	r, s := calendarLiveDeliveryStore(t)
	ctx := context.Background()
	pending := calendarLiveResponse(liveAccount, "old-pending", "accepted")
	if _, err := s.BeginOperation(ctx, pending); err != nil {
		t.Fatal(err)
	}
	started := calendarLiveResponse(liveAccount, "old-started", "declined")
	started.Command.Invitation = "invite-2"
	body, _ := jsonCommand(started.Command)
	started.RequestBody, started.Digest = body, sha256.Sum256(body)
	if _, err := s.BeginOperation(ctx, started); err != nil {
		t.Fatal(err)
	}
	inFlight := started.Receipt
	inFlight.Calendar = "in_flight"
	if err := s.AdvanceOperation(ctx, liveAccount, "old-started", started.Receipt, inFlight); err != nil {
		t.Fatal(err)
	}
	record := calendar.SetupRecord{Account: liveAccount, OperationID: "reconnect", Connection: calendarConnection, ExpectedGeneration: 1, Generation: 2, TrustEpoch: 1, Digest: sha256.Sum256([]byte("reconnect")), State: "pending"}
	next := calendarLiveConnection(liveAccount)
	next.Generation = 2
	if _, err := r.BeginCalendarSetup(ctx, record, next); err != nil {
		t.Fatal(err)
	}
	rows, _ := r.Connections(ctx, liveAccount)
	if len(rows) != 1 || rows[0].Generation != 1 || !rows[0].Enabled {
		t.Fatalf("admitted reconnect changed the working connection: %+v", rows)
	}
	if err := r.AdvanceCalendarSetup(ctx, record, "pending", "in_flight"); err != nil {
		t.Fatal(err)
	}
	record.State = "in_flight"
	if err := r.CompleteCalendarSetup(ctx, record, next, []calendar.Collection{{ID: "cal-2", Connection: calendarConnection, ProviderID: "/cal/", Writable: true}}); err != nil {
		t.Fatal(err)
	}
	rows, _ = r.Connections(ctx, liveAccount)
	if len(rows) != 1 || rows[0].Generation != 2 || !rows[0].Enabled {
		t.Fatalf("completed reconnect = %+v", rows)
	}
	got, err := s.Operation(ctx, liveAccount, "old-pending")
	if err != nil || got.Receipt.Calendar != "failed" || got.Receipt.Delivery != "not_needed" || got.Receipt.Code != "stale_generation" {
		t.Fatalf("pending old-generation work = %+v, %v", got.Receipt, err)
	}
	got, err = s.Operation(ctx, liveAccount, "old-started")
	if err != nil || got.Receipt.Calendar != "uncertain" || got.Receipt.Delivery != "failed" || got.Receipt.Code != "stale_generation" {
		t.Fatalf("in-flight old-generation work = %+v, %v", got.Receipt, err)
	}
}

func jsonCommand(q calendar.Command) ([]byte, error) { return json.Marshal(q) }
