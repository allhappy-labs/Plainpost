package postgres

import (
	"context"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar/storetest"
	"github.com/allhappy-labs/plainpost/services/core/mail"
)

// TestCalendarLiveStoreConformance runs the calendar store conformance suite (core/calendar/storetest) on a live
// Postgres; the device's core-calendar.sqlite runs the same cases (phase 7 plan, decision 7). The PG18 matrix's
// "calendar store live owner" stage (TestCalendarLive) runs it.
func TestCalendarLiveStoreConformance(t *testing.T) {
	storetest.Run(t, func(t *testing.T) storetest.Fixture {
		r, logical := liveRepository(t)
		ctx := context.Background()
		// A second account: the schema's single-account index is the self-host default.
		if _, err := r.pool.Exec(ctx, "DROP INDEX node_account_singleton"); err != nil {
			t.Fatal(err)
		}
		other := mustAccountID("20000000-0000-4000-8000-000000000002")
		if _, err := r.pool.Exec(ctx, "INSERT INTO node_accounts(id) VALUES($1)", other.String()); err != nil {
			t.Fatal(err)
		}
		if err := r.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
			t.Fatal(err)
		}
		var revision uint64
		return storetest.Fixture{
			Store: r, Account: liveAccount, Other: other,
			AddMessage: func(t *testing.T, id, thread, from string, to []string) {
				t.Helper()
				delta := testDelta(logical, 1, id, thread, "raw-"+id, "body-"+id, revision)
				delta.Messages[0].Attachments = nil
				delta.Messages[0].From = []mail.Address{{Mailbox: from}}
				for _, address := range to {
					delta.Messages[0].To = append(delta.Messages[0].To, mail.Address{Mailbox: address})
				}
				if _, err := r.CommitProjectionDelta(ctx, liveAccount, delta); err != nil {
					t.Fatal(err)
				}
				revision++
			},
			RemoveMessage: func(t *testing.T, id string) {
				t.Helper()
				// Erased: tombstoned and in no active mailbox (the Node's reads check both).
				if _, err := r.pool.Exec(ctx, "INSERT INTO node_tombstones(account_id,message_id,purge_at,provider_confirmed,retained_until) VALUES($1,$2,now()+interval '1 hour',false,now()+interval '2 hours')", liveAccount.String(), id); err != nil {
					t.Fatal(err)
				}
				if _, err := r.pool.Exec(ctx, "DELETE FROM node_memberships WHERE account_id=$1 AND message_id=$2", liveAccount.String(), id); err != nil {
					t.Fatal(err)
				}
			},
		}
	})
}
