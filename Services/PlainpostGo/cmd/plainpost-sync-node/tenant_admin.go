package main

import (
	"context"
	"net/http"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantadmin"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantexport"
)

// tenantAdminDependencies wires the tenant admin API to the process's
// shared parts: its repository (the runtime role), its tenant directory (so
// a create is served by this process at once), its key provider, its
// keyed secret-store factory, and the tenant exporter over the repository
// and the configured attachment backend (each tenant in its own namespace).
func tenantAdminDependencies(process *nodeProcess) tenantadmin.Dependencies {
	cfg := process.cfg
	return tenantadmin.Dependencies{
		Repository:  process.repository,
		Directory:   process.directory,
		Keys:        process.keys,
		SecretStore: process.secretStores,
		Now:         time.Now,
		CellLimits:  cellLimits(cfg),
		Exporter: &tenantexport.Exporter{
			Repository: process.repository,
			Blobs: func(ctx context.Context, id tenant.ID) (attachment.BlobStore, error) {
				backend, err := openNodeAttachmentBackend(ctx, cfg, attachment.TenantNamespace(id))
				if err != nil {
					return nil, err
				}
				return closingBlobStore{BlobStore: backend.store, closer: backend.close}, nil
			},
			Keys:           archiveKeysOf(process.keys),
			MaxImportBytes: cfg.TenantImportMaxBytes,
		},
		// A created or imported tenant wakes this process's lease round,
		// which claims it if this process is under its fair share; a
		// device's first request then wants it on whichever process the
		// edge routes it to.
		Created: func(tenant.ID) {
			if process.leaser != nil {
				process.leaser.Wake()
			}
		},
	}
}

// startTenantAdmin starts the mutual-TLS tenant admin listener when
// PLAINPOST_NODE_TENANT_ADMIN_ADDR is set (multi mode only: config refuses
// it otherwise). It returns nil when the listener is off.
func startTenantAdmin(ctx context.Context, process *nodeProcess) (*http.Server, error) {
	if process.cfg.TenantAdmin.Address == "" {
		return nil, nil
	}
	return tenantadmin.ListenNotify(ctx, process.cfg.TenantAdmin, gateTenantAdmin(process, tenantadmin.NewHandler(tenantAdminDependencies(process))), func() { process.adminFailed.Store(true) })
}

// gateTenantAdmin answers 503 until the process's startup checks (prepare:
// Ready and CheckTenancy) have passed. The listener starts before them, so
// Sync Control sees "unavailable", never a write to an unchecked database.
func gateTenantAdmin(process *nodeProcess, handler http.Handler) http.Handler {
	return tenantadmin.UntilReady(process.checked.Load, handler)
}

// stopTenantAdmin drains the admin listener before the repository closes.
func stopTenantAdmin(ctx context.Context, server *http.Server) {
	if server == nil {
		return
	}
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), nodeShutdownTimeout)
	defer cancel()
	_ = server.Shutdown(shutdownCtx)
}
