//go:build darwin || linux

package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment/attachmenttest"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// The backend factory opens the filesystem backend inside the namespace it
// is given: a tenant namespace owns its own directory below the configured
// root, and the zero namespace is refused.
func TestOpenNodeAttachmentBackendUsesTheGivenNamespace(t *testing.T) {
	root := attachmenttest.Root(t)
	cfg := config.Config{AttachmentStorage: "filesystem", AttachmentDirectory: root}
	id, err := tenant.ParseID("a0000000-0000-4000-8000-00000000000a")
	if err != nil {
		t.Fatal(err)
	}
	backend, err := openNodeAttachmentBackend(context.Background(), cfg, attachment.TenantNamespace(id))
	if err != nil {
		t.Fatalf("open tenant backend: %v", err)
	}
	if err := backend.close.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "plainpost", "tenants", id.String(), "attachments", "v1")); err != nil {
		t.Fatalf("tenant object directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "plainpost", "attachments")); !os.IsNotExist(err) {
		t.Fatalf("tenant backend touched the installation layout: %v", err)
	}
	if _, err := openNodeAttachmentBackend(context.Background(), cfg, attachment.Namespace{}); err == nil {
		t.Fatal("the zero namespace opened a backend")
	}
	for _, storage := range []string{"filesystem", "s3"} {
		if _, err := installationAttachmentBackend(context.Background(), config.Config{AttachmentStorage: storage}); err == nil {
			t.Fatalf("installation %s backend opened without configuration", storage)
		}
	}
}
