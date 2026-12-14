package backup

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestFileResourceRegistryIsDurableAndExact(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	var key [32]byte
	key[0] = 4
	path := filepath.Join(parent, "state")
	if err := os.Mkdir(filepath.Join(parent, "attachments"), 0o700); err != nil {
		t.Fatal(err)
	}
	registry, err := NewFileResourceRegistry(path, key)
	if err != nil {
		t.Fatal(err)
	}
	canonicalRoot, err := filepath.EvalSymlinks(filepath.Join(parent, "attachments"))
	if err != nil {
		t.Fatal(err)
	}
	active := ActiveReferences{Database: "plainpost_sync_node", Attachments: canonicalRoot}
	generated := ActiveReferences{Database: "restore_0123456789abcdef0123456789abcdef", Attachments: "restore-0123456789abcdef0123456789abcdef"}
	if err := registry.RegisterFixed(context.Background(), active); err != nil {
		t.Fatal(err)
	}
	if err := registry.Register(context.Background(), generated); err != nil {
		t.Fatal(err)
	}
	restarted, err := NewFileResourceRegistry(path, key)
	if err != nil {
		t.Fatal(err)
	}
	resources, err := restarted.List(context.Background())
	if err != nil || len(resources) != 2 {
		t.Fatalf("resources = %#v, %v", resources, err)
	}
	if err := restarted.Remove(context.Background(), generated); err != nil {
		t.Fatal(err)
	}
	resources, err = restarted.List(context.Background())
	active.Fixed = true
	if err != nil || len(resources) != 1 || resources[0] != active {
		t.Fatalf("after removal = %#v, %v", resources, err)
	}
	if err := restarted.Remove(context.Background(), active); err == nil {
		t.Fatal("fixed registry entry removed by retirement")
	}
	if err := restarted.PurgeAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if resources, err := restarted.List(context.Background()); err != nil || len(resources) != 0 {
		t.Fatalf("terminal purge resources=%#v/%v", resources, err)
	}
	if err := os.WriteFile(path, []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.List(context.Background()); err == nil {
		t.Fatal("tampered registry accepted")
	}
}

func TestFileResourceRegistryPurgePlanJournalIsDurableAndAuthenticated(t *testing.T) {
	parent := t.TempDir()
	_ = os.Chmod(parent, 0o700)
	var key [32]byte
	key[0] = 9
	registry, err := NewFileResourceRegistry(filepath.Join(parent, "state"), key)
	if err != nil {
		t.Fatal(err)
	}
	if registry.key == registry.purgeKey {
		t.Fatal("restore registry and purge journal reused one purpose key")
	}
	journal := registry.PurgePlanJournal()
	if err := journal.Save(context.Background(), []byte(`{"version":1}`)); err != nil {
		t.Fatal(err)
	}
	if err := registry.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := NewFileResourceRegistry(filepath.Join(parent, "state"), key)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	if got, err := restarted.PurgePlanJournal().Load(context.Background()); err != nil || string(got) != `{"version":1}` {
		t.Fatalf("restarted purge plan = %q/%v", got, err)
	}
	wrong := key
	wrong[0]++
	other, err := NewFileResourceRegistry(filepath.Join(parent, "state"), wrong)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.PurgePlanJournal().Load(context.Background()); err == nil {
		t.Fatal("purge plan accepted an unauthenticated key")
	}
}

func TestFileResourceRegistryRejectsNonCanonicalFixedPath(t *testing.T) {
	parent := t.TempDir()
	_ = os.Chmod(parent, 0o700)
	root := filepath.Join(parent, "attachments")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(parent, "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	var key [32]byte
	key[0] = 4
	registry, err := NewFileResourceRegistry(filepath.Join(parent, "state"), key)
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.RegisterFixed(context.Background(), ActiveReferences{Database: "plainpost_sync_node", Attachments: alias}); err == nil {
		t.Fatal("symlinked fixed attachment path accepted")
	}
}

func TestFileResourceRegistryRejectsFixedConfigurationDrift(t *testing.T) {
	parent := t.TempDir()
	_ = os.Chmod(parent, 0o700)
	root := filepath.Join(parent, "attachments")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	canonicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	var key [32]byte
	key[0] = 9
	registry, err := NewFileResourceRegistry(filepath.Join(parent, "state"), key)
	if err != nil {
		t.Fatal(err)
	}
	fixed := ActiveReferences{Database: "plainpost_sync_node", Attachments: canonicalRoot, Fixed: true}
	if err := registry.RegisterFixed(context.Background(), fixed); err != nil {
		t.Fatal(err)
	}
	for _, drifted := range []ActiveReferences{
		{Database: "plainpost_sync_node_drifted", Attachments: canonicalRoot, Fixed: true},
		{Database: "plainpost_sync_node", Attachments: filepath.Join(parent, "other"), Fixed: true},
	} {
		if err := registry.RegisterFixed(context.Background(), drifted); err == nil {
			t.Fatalf("accepted fixed configuration drift: %#v", drifted)
		}
	}
	resources, err := registry.List(context.Background())
	if err != nil || len(resources) != 1 || resources[0] != fixed {
		t.Fatalf("drift changed registry resources=%#v err=%v", resources, err)
	}
}

func TestFileResourceRegistryRejectsLegacyActiveAliases(t *testing.T) {
	parent := t.TempDir()
	_ = os.Chmod(parent, 0o700)
	root := filepath.Join(parent, "attachments")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	var key [32]byte
	key[0] = 10
	registry, err := NewFileResourceRegistry(filepath.Join(parent, "state"), key)
	if err != nil {
		t.Fatal(err)
	}
	legacy := ActiveReferences{Database: "active", Attachments: "active"}
	tag := registry.tag([]ActiveReferences{legacy})
	record, err := json.Marshal(fileResourceRegistryRecord{Resources: []ActiveReferences{legacy}, Tag: hex.EncodeToString(tag[:])})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "state"), record, 0o600); err != nil {
		t.Fatal(err)
	}
	canonicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	fixed := ActiveReferences{Database: "plainpost_sync_node", Attachments: canonicalRoot, Fixed: true}
	if err := registry.RegisterFixed(context.Background(), fixed); err == nil {
		t.Fatal("accepted fixed registration alongside unresolved legacy aliases")
	}
	if _, err := registry.List(context.Background()); err == nil {
		t.Fatal("legacy registry entry was not rejected fail-closed")
	}
	if _, err := os.Stat(filepath.Join(parent, "state")); err != nil {
		t.Fatalf("legacy registry entry was cleared: %v", err)
	}
}

func TestFileResourceRegistryScansAllEntriesBeforeReturning(t *testing.T) {
	parent := t.TempDir()
	_ = os.Chmod(parent, 0o700)
	root := filepath.Join(parent, "attachments")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	canonicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	var key [32]byte
	key[0] = 11
	path := filepath.Join(parent, "state")
	registry, err := NewFileResourceRegistry(path, key)
	if err != nil {
		t.Fatal(err)
	}
	fixed := ActiveReferences{Database: "plainpost_sync_node", Attachments: canonicalRoot, Fixed: true}
	conflict := ActiveReferences{Database: "plainpost_sync_node_drifted", Attachments: canonicalRoot, Fixed: true}
	tag := registry.tag([]ActiveReferences{fixed, conflict})
	record, err := json.Marshal(fileResourceRegistryRecord{Resources: []ActiveReferences{fixed, conflict}, Tag: hex.EncodeToString(tag[:])})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, record, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.List(context.Background()); err == nil {
		t.Fatal("registry returned before scanning conflicting fixed entry")
	}
	if err := registry.RegisterFixed(context.Background(), fixed); err == nil {
		t.Fatal("registry mutation ignored conflicting fixed entry")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("registry state was purged or rewritten: %v", err)
	}
}

func TestFileResourceRegistryRejectsLegacyFixedAliasBeforePurge(t *testing.T) {
	parent := t.TempDir()
	_ = os.Chmod(parent, 0o700)
	root := filepath.Join(parent, "attachments")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	canonicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	var key [32]byte
	key[0] = 12
	path := filepath.Join(parent, "state")
	registry, err := NewFileResourceRegistry(path, key)
	if err != nil {
		t.Fatal(err)
	}
	fixed := ActiveReferences{Database: "plainpost_sync_node", Attachments: canonicalRoot, Fixed: true}
	legacy := ActiveReferences{Database: "plainpost_sync_node", Attachments: "restore-0123456789abcdef0123456789abcdef"}
	tag := registry.tag([]ActiveReferences{fixed, legacy})
	record, err := json.Marshal(fileResourceRegistryRecord{Resources: []ActiveReferences{fixed, legacy}, Tag: hex.EncodeToString(tag[:])})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, record, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := registry.PurgeAll(context.Background()); err == nil {
		t.Fatal("purge accepted legacy fixed alias")
	}
}
