package accounttrust

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust/trusttest"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

// recoveryLiveWorld is an account on PostgreSQL, with a recovery key added
// through the real rule and a second device.
func recoveryLiveWorld(t *testing.T) (*localWorld, *PostgresStore, trusttest.Device) {
	t.Helper()
	database := newLiveDatabase(t)
	secretStore := database.secretStore(t, liveKeySet(3))
	var postgres *PostgresStore
	w := newLocalWorldWithStore(t, false, func(w *localWorld) LocalStore {
		store, err := NewPostgresStore(secretStore, w.accountID, w.node.NodeID)
		if err != nil {
			t.Fatal(err)
		}
		postgres = store
		return store
	})
	w.seedGenesis()
	w.join(w.a, w.b, "Mac")
	key := trusttest.NewRecoveryKey(w.a.PersonID, account.RoleAdmin)
	if _, err := w.submit(w.a, trusttest.Change{Kind: account.TransitionV2Admission, Add: []trusttest.Device{key}, Evidence: trusttest.RecoveryMemberEvidence(w.accountID, key, w.nodeDev, w.clock.Now())}); err != nil {
		t.Fatalf("add the recovery key = %v", err)
	}
	return w, postgres, key
}

func TestLiveRecoveryUseMovesTheHead(t *testing.T) {
	w, _, key := recoveryLiveWorld(t)
	ctx := context.Background()
	head, previous := w.head()
	phone := w.newPhone()
	entry := w.recoveryUsage(previous, key, phone, nil)
	receipt, err := w.authority.UseRecoveryKey(ctx, head.Checkpoint, w.wire(entry), "Olha's iPhone")
	if err != nil {
		t.Fatal(err)
	}
	after, commit := w.head()
	if receipt.Head != after.Checkpoint || after.Checkpoint != entry.Checkpoint() {
		t.Fatalf("receipt %+v, head %+v", receipt, after.Checkpoint)
	}
	if _, found := trust.MemberV2(commit.Members, key.ID); found {
		t.Fatal("the key stayed")
	}
	// The whole stored chain validates, as a device reads it.
	page, err := w.authority.Chain(ctx, nil, MaxChainPageEntries)
	if err != nil {
		t.Fatal(err)
	}
	verifier := trust.NewChainV2()
	for index, wire := range page.Entries {
		decoded, err := trust.DecodeHistoryEntryV2(wire)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := verifier.Append(decoded.State); err != nil {
			t.Fatalf("entry %d: %v", index, err)
		}
	}
	if labels, err := w.store.Labels(ctx); err != nil || labels[phone.ID] != "Olha's iPhone" {
		t.Fatalf("labels = %v, %v", labels, err)
	}
}

func TestLiveRecoveryUseRepeatAnswersTheReceipt(t *testing.T) {
	w, _, key := recoveryLiveWorld(t)
	ctx := context.Background()
	head, previous := w.head()
	entry := w.recoveryUsage(previous, key, w.newPhone(), nil)
	first, err := w.authority.UseRecoveryKey(ctx, head.Checkpoint, w.wire(entry), "Phone")
	if err != nil {
		t.Fatal(err)
	}
	second, err := w.authority.UseRecoveryKey(ctx, head.Checkpoint, w.wire(entry), "Phone")
	if err != nil || second != first {
		t.Fatalf("repeat = %+v, %v; want %+v", second, err, first)
	}
}

func TestLiveNewDeviceSessionWorksAfterUse(t *testing.T) {
	w, _, key := recoveryLiveWorld(t)
	ctx := context.Background()
	authorizer, err := NewAuthorizer(AuthorizerConfig{Store: w.store, Account: w.accountID, NodeID: w.node.NodeID, Audience: w.audience, NodeSigningPublic: w.node.SigningPublic(), NodeAgreementPublic: w.node.AgreementPublic()})
	if err != nil {
		t.Fatal(err)
	}
	head, previous := w.head()
	phone := w.newPhone()
	if _, err := w.authority.UseRecoveryKey(ctx, head.Checkpoint, w.wire(w.recoveryUsage(previous, key, phone, nil)), "Phone"); err != nil {
		t.Fatal(err)
	}
	if current, err := authorizer.CurrentMutationSigner(ctx, w.principal(phone)); err != nil || !current {
		t.Fatalf("new device = %v, %v", current, err)
	}
	if current, err := authorizer.CurrentMutationSigner(ctx, w.principal(key)); err != nil || current {
		t.Fatalf("used key = %v, %v", current, err)
	}
}

func TestLiveOtherDevicesKeepWorkingAndGetANotice(t *testing.T) {
	w, postgres, key := recoveryLiveWorld(t)
	ctx := context.Background()
	var notices []RecoveryNotice
	postgres.SetRecoveryNotifier(func(_ context.Context, tx pgx.Tx, notice RecoveryNotice) error {
		if tx == nil {
			t.Fatal("no transaction")
		}
		notices = append(notices, notice)
		return nil
	})
	authorizer, err := NewAuthorizer(AuthorizerConfig{Store: w.store, Account: w.accountID, NodeID: w.node.NodeID, Audience: w.audience, NodeSigningPublic: w.node.SigningPublic(), NodeAgreementPublic: w.node.AgreementPublic()})
	if err != nil {
		t.Fatal(err)
	}
	head, previous := w.head()
	if _, err := w.authority.UseRecoveryKey(ctx, head.Checkpoint, w.wire(w.recoveryUsage(previous, key, w.newPhone(), nil)), "Phone"); err != nil {
		t.Fatal(err)
	}
	if len(notices) != 1 || notices[0].Platform != "ios" {
		t.Fatalf("notices = %+v", notices)
	}
	for _, member := range []trusttest.Device{w.a, w.b} {
		if current, err := authorizer.CurrentMutationSigner(ctx, w.principal(member)); err != nil || !current {
			t.Fatalf("%v = %v, %v", member.ID, current, err)
		}
	}
}

// The notice is in the commit's transaction: if it can't be written, nothing is.
func TestLiveAFailedNoticeLeavesTheHead(t *testing.T) {
	w, postgres, key := recoveryLiveWorld(t)
	ctx := context.Background()
	postgres.SetRecoveryNotifier(func(context.Context, pgx.Tx, RecoveryNotice) error { return errors.New("no") })
	head, previous := w.head()
	if _, err := w.authority.UseRecoveryKey(ctx, head.Checkpoint, w.wire(w.recoveryUsage(previous, key, w.newPhone(), nil)), "Phone"); err == nil {
		t.Fatal("the use went through without its notice")
	}
	after, commit := w.head()
	if after.Checkpoint != head.Checkpoint {
		t.Fatal("the head moved")
	}
	if _, found := trust.MemberV2(commit.Members, key.ID); !found {
		t.Fatal("the key is gone")
	}
}

// A restore's activation raises the generation; a member's confirmation clears it.
func TestLiveRestoreHoldsRecoveryUntilConfirmed(t *testing.T) {
	database := newLiveDatabase(t)
	secretStore := database.secretStore(t, liveKeySet(3))
	var postgres *PostgresStore
	w := newLocalWorldWithStore(t, false, func(w *localWorld) LocalStore {
		store, err := NewPostgresStore(secretStore, w.accountID, w.node.NodeID)
		if err != nil {
			t.Fatal(err)
		}
		postgres = store
		return store
	})
	w.seedGenesis()
	ctx := context.Background()
	if held, err := postgres.RecoveryRoutesHeld(ctx); err != nil || held {
		t.Fatalf("never restored: held = %v, %v", held, err)
	}
	if _, err := database.pool.Exec(ctx, "UPDATE node_restore_generation SET generation = generation + 1"); err != nil {
		t.Fatal(err)
	}
	if held, err := postgres.RecoveryRoutesHeld(ctx); err != nil || !held {
		t.Fatalf("restored: held = %v, %v", held, err)
	}
	head, _ := w.head()
	if err := w.authority.ConfirmRecoveryRoutes(ctx, head.Checkpoint); err != nil {
		t.Fatal(err)
	}
	if held, err := postgres.RecoveryRoutesHeld(ctx); err != nil || held {
		t.Fatalf("confirmed: held = %v, %v", held, err)
	}
}
