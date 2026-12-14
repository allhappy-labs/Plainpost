package main

import (
	"context"
	"testing"
	"time"
)

// TestConcreteRuntimeAdoptsChangedAttachmentQuota restarts a migrated Node
// whose attachment quota row was written under a different
// PLAINPOST_NODE_ATTACHMENT_QUOTA_BYTES. Attachment startup adopts the new
// limit instead of failing with "attachment startup is unavailable".
func TestConcreteRuntimeAdoptsChangedAttachmentQuota(t *testing.T) {
	cfg, pool := preparedStartupNode(t)
	defer pool.Close()
	const account = "10000000-0000-4000-8000-000000000098"
	if _, err := pool.Exec(context.Background(), "INSERT INTO node_accounts(id) VALUES($1)", account); err != nil {
		t.Fatal("seed account")
	}
	previous := int64(cfg.AttachmentQuotaBytes) + 200<<20
	if _, err := pool.Exec(context.Background(), "INSERT INTO node_attachment_quota(account_id,limit_bytes,used_bytes,reserved_bytes) VALUES($1,$2,0,0)", account, previous); err != nil {
		t.Fatal("seed quota row from an earlier configuration")
	}
	resources, err := initializeNode(context.Background(), cfg)
	if err != nil {
		t.Fatalf("initialize node = %v", err)
	}
	defer resources.Close()
	resources.clientAPI.SetMutationAuthority(&nodeClientAssemblyAuthority{})
	ctx, cancel := context.WithCancel(context.Background())
	runtimeDone := startNodeRuntime(ctx, resources.runtime)
	defer func() {
		cancel()
		<-runtimeDone
	}()
	deadline := time.Now().Add(5 * time.Second)
	for resources.attachments.Ready(context.Background()) != nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if err := resources.attachments.Ready(context.Background()); err != nil {
		t.Fatalf("attachment readiness after a quota change = %v", err)
	}
	var limit int64
	if err := pool.QueryRow(context.Background(), "SELECT limit_bytes FROM node_attachment_quota WHERE account_id=$1", account).Scan(&limit); err != nil {
		t.Fatal("read quota row")
	}
	if limit != int64(cfg.AttachmentQuotaBytes) {
		t.Fatalf("stored quota limit = %d, want the configured %d", limit, cfg.AttachmentQuotaBytes)
	}
}
