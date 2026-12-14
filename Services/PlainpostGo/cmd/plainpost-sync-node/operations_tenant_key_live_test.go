package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/openbaotest"
	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// SEC-5 end to end, single mode over live PostgreSQL and a fake Transit: a
// running Node's secrets (the installation state) and content (a user
// record) are sealed under data key v1; `tenant-key rotate` makes v2, reseals
// both and retires v1; the running Node's key watch sees the rotation and
// asks for the restart (exit 75); a fresh process holding only v2 opens
// everything. A second rotation stopped after its first step is resumed.
func TestLiveTenantKeyRotateResealsSecretsAndContent(t *testing.T) {
	startup, _ := preparedStartupNode(t)
	cfg := emptyStartupDatabase(t, startup)
	ctx := context.Background()
	repository := openSingleModeTestRepository(t, cfg)
	transit := openbaotest.NewTransit(t)
	openBao := openBaoTestConfig(t, cfg, transit)
	var clockMu sync.Mutex
	offset := time.Duration(0)
	now := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return time.Now().Add(offset)
	}
	keys := openBaoTestProvider(t, repository, openBao, now)
	repository.SetContentSealer(contentseal.New(keys, repository.TenantOf))
	installation, err := repository.InstallationTenant(ctx)
	if err != nil {
		t.Fatal(err)
	}
	id := installation.ID
	tenantCtx := tenant.WithID(ctx, id)
	if err := keys.Create(ctx, id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { openedKeyVersions.Delete(id) })

	// The running Node: its secret store (installation state) and a sealed row.
	source, err := longLivedMasterKeySource(tenantCtx, keys, id)
	if err != nil {
		t.Fatal(err)
	}
	store, err := repository.NewSecretStore(tenantCtx, source, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	installationState, err := enrollment.NewPostgresInstallationStateStore(store)
	if err != nil {
		t.Fatal(err)
	}
	state, err := installationState.LoadOrInitialize(tenantCtx)
	if err != nil {
		t.Fatal(err)
	}
	store.Close()
	account := identity.AccountID{0x51}
	if err := repository.EnsureAccount(tenantCtx, account); err != nil {
		t.Fatal(err)
	}
	device, err := identity.ParseDeviceID("20000000-0000-4000-8000-000000000802")
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte(`{"template":"sealed under v1"}`)
	if _, err := repository.ApplyUserRecordWrite(tenantCtx, account, userrecord.Write{OperationID: "op-rotate", Kind: userrecord.KindTemplate, RecordID: "template-1", Payload: payload, Device: device}); err != nil {
		t.Fatal(err)
	}
	if pending, err := repository.PendingContentSeal(tenantCtx, 2); err != nil || pending == 0 {
		t.Fatalf("content pending under v2 before the rotation = %d, %v; want the v1 row", pending, err)
	}
	reported := make(chan error, 1)
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	go watchInstallationKey(watchCtx, keys, id, 10*time.Millisecond, func(err error) { reported <- err })

	// The operator's process: its own repository and provider.
	operator := openOperatorRepository(t, cfg)
	operatorKeys := openBaoTestProvider(t, operator, openBao, nil)
	operator.SetContentSealer(contentseal.New(operatorKeys, operator.TenantOf))
	previousPropagation := tenantKeyRotationPropagation
	tenantKeyRotationPropagation = 0
	t.Cleanup(func() { tenantKeyRotationPropagation = previousPropagation })
	var out bytes.Buffer
	if err := rotateTenantDataKey(ctx, operatorKeys, operator, id, &out, sleepWithContext); err != nil {
		t.Fatalf("rotateTenantDataKey = %v\n%s", err, out.String())
	}
	for _, want := range []string{"rotated to version 2", "secrets resealed", "content resealed", "previous data key retired"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output %q lacks %q", out.String(), want)
		}
	}
	if strings.Contains(out.String(), id.String()) {
		t.Fatal("the output names the tenant")
	}
	row, found, err := operator.TenantKey(tenantCtx)
	if err != nil || !found || row.KeyVersion() != 2 || row.Previous != nil || row.RotatedAt == nil {
		t.Fatalf("row after the rotation = %+v, %t, %v", row, found, err)
	}

	// The running Node loads the new key at its next check and restarts.
	select {
	case err := <-reported:
		t.Fatalf("watch reported %v before its recheck was due", err)
	case <-time.After(100 * time.Millisecond):
	}
	clockMu.Lock()
	offset = tenantkeys.DestroyedRecheck
	clockMu.Unlock()
	select {
	case err := <-reported:
		if !errors.Is(err, errTenantKeyRotated) || nodeExitCode(err) != keyProviderExitCode || !requiresProcessRestart(err) {
			t.Fatalf("watch reported %v, want the rotation (exit 75)", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the running Node did not see the rotation")
	}

	// A fresh process holds v2 alone and opens every secret and row.
	fresh := openBaoTestProvider(t, operator, openBao, nil)
	key, err := fresh.DataKey(tenantCtx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, has := key.Previous(); key.Version() != 2 || has {
		t.Fatalf("fresh key = v%d, previous %t; want v2 alone", key.Version(), has)
	}
	freshStore, err := operator.NewSecretStore(tenantCtx, tenantkeys.MasterKeySource(key), secrets.StoreOptions{})
	if err != nil {
		t.Fatalf("secret store under v2 alone = %v (a secret left under v1?)", err)
	}
	reopened, err := enrollment.NewPostgresInstallationStateStore(freshStore)
	if err != nil {
		t.Fatal(err)
	}
	again, err := reopened.LoadOrInitialize(tenantCtx)
	freshStore.Close()
	if err != nil || again.Identity.NodeID != state.Identity.NodeID {
		t.Fatalf("installation state under v2 = %v, %v", again.Identity.NodeID, err)
	}
	reader := openOperatorRepository(t, cfg)
	reader.SetContentSealer(contentseal.New(fresh, reader.TenantOf))
	records, err := reader.UserRecordsOfKind(tenantCtx, account, userrecord.KindTemplate)
	if err != nil || len(records) != 1 || !bytes.Equal(records[0].Payload, payload) {
		t.Fatalf("user record under v2 = %+v, %v", records, err)
	}
	if pending, err := reader.PendingContentSeal(tenantCtx, 2); err != nil || pending != 0 {
		t.Fatalf("content pending under v2 = %d, %v", pending, err)
	}

	// A rotation stopped after its first step is resumed, not rotated again.
	started, err := operatorKeys.(tenantDataKeyRotator).RotateTenantKey(ctx, id)
	if err != nil || !started.Started || started.Version != 3 {
		t.Fatalf("third key = %+v, %v", started, err)
	}
	out.Reset()
	if err := rotateTenantDataKey(ctx, operatorKeys, operator, id, &out, sleepWithContext); err != nil {
		t.Fatalf("resumed rotation = %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "resuming the rotation to data key version 3") || !strings.Contains(out.String(), "version 3") {
		t.Fatalf("resumed output = %q", out.String())
	}
	if row, _, _ := operator.TenantKey(tenantCtx); row.KeyVersion() != 3 || row.Previous != nil {
		t.Fatalf("row after the resumed rotation = %+v", row)
	}
}

// openOperatorRepository opens another repository on cfg's database, as an
// operations command's own process does.
func openOperatorRepository(t *testing.T, cfg config.Config) *nodepostgres.Repository {
	t.Helper()
	value, err := os.ReadFile(cfg.DatabaseURLFile)
	if err != nil {
		t.Fatal(err)
	}
	repository, err := nodepostgres.Open(context.Background(), strings.TrimSpace(string(value)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(repository.Close)
	return repository
}
