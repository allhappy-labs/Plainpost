package tenantadmin

import (
	"bytes"
	"context"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// An erase warning is about the account, so an account with no mailbox is warned
// too. Repeating the request records nothing more.
func TestLiveEraseWarningReachesAnAccountWithNoMailbox(t *testing.T) {
	f := newAdminLive(t)
	h := NewHandler(f.dependencies(f.keys))
	if response := serve(h, http.MethodPost, "/admin/v1/tenants", createBody(testOrigin)); response.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", response.Code, response.Body)
	}
	ctx := context.Background()
	id := f.createdTenantID(t)
	account, err := identity.ParseAccountID("11111111-1111-4111-8111-111111111111")
	if err != nil {
		t.Fatal(err)
	}
	inTenant := tenant.WithID(ctx, id)
	if err := f.runtime.Transact(inTenant, func(tx pgx.Tx) error {
		_, err := tx.Exec(inTenant, "INSERT INTO node_accounts(id) VALUES($1)", account.String())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	notices := repositoryNotices{repository: f.runtime}
	for range 2 {
		if err := notices.RecordServiceNotice(ctx, id, "erase-7d", "erase_in_7_days"); err != nil {
			t.Fatal(err)
		}
	}
	events := pgx.Identifier{f.schema, "node_notification_events"}.Sanitize()
	rows, err := f.base.Query(ctx, "SELECT logical_mailbox FROM "+events+" WHERE tenant_id=$1 AND kind='service_notice' AND account_id=$2", id.String(), account.String())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var mailboxes [][]byte
	for rows.Next() {
		var mailbox []byte
		if err := rows.Scan(&mailbox); err != nil {
			t.Fatal(err)
		}
		mailboxes = append(mailboxes, mailbox)
	}
	want := notification.AccountNoticeMailbox(account)
	if len(mailboxes) != 1 || !bytes.Equal(mailboxes[0], want[:]) {
		t.Fatalf("events addressed to %x, want one for %x", mailboxes, want)
	}
}
