//go:build darwin || linux

package attachment

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

const (
	namespaceTestTenantA = "a0000000-0000-4000-8000-00000000000a"
	namespaceTestTenantB = "b0000000-0000-4000-8000-00000000000b"
	namespaceTestBlobHex = "abacadaeafb0b1b2b3b4b5b6b7b8b9babbbcbdbebfc0c1c2c3c4c5c6c7c8c9ca"
)

func namespaceTestTenant(t *testing.T, value string) tenant.ID {
	t.Helper()
	id, err := tenant.ParseID(value)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// The installation namespace is today's frozen layout: single mode moves no
// stored object, on either backend.
func TestInstallationNamespaceKeepsFrozenLayout(t *testing.T) {
	key := testBlobKey(0xab)
	const want = "plainpost/attachments/v1/ab/" + namespaceTestBlobHex + ".blob"
	if got := InstallationNamespace.objectStorageKey(key); got != want {
		t.Fatalf("installation key = %q, want %q", got, want)
	}
	if got := attachmentObjectStorageKey(key); got != want {
		t.Fatalf("legacy key = %q, want %q", got, want)
	}
	if parsed, ok := InstallationNamespace.parseObjectStorageKey(want); !ok || parsed != key {
		t.Fatal("installation namespace did not parse its own frozen key")
	}
	if InstallationNamespace.prefix() != s3ManagedPrefix {
		t.Fatal("installation S3 prefix moved")
	}

	root := testFilesystemRoot(t)
	store, err := NewFilesystemBlobStore(root, InstallationNamespace)
	if err != nil {
		t.Fatal(err)
	}
	defer store.(io.Closer).Close()
	commitNamespaceTestObject(t, store, key, []byte("installation"))
	if _, err := os.Stat(filepath.Join(root, "plainpost", "attachments", "v1", "ab", namespaceTestBlobHex+".blob")); err != nil {
		t.Fatalf("installation object left the frozen path: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, filesystemStagingDirectory)); err != nil {
		t.Fatalf("installation staging left the configured root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "plainpost", "tenants")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("installation store created a tenant directory: %v", err)
	}

	s3Store, err := newS3BlobStore(s3BlobStoreConfig{bucket: "plainpost-test", prefix: InstallationNamespace.prefix(), stageRoot: testFilesystemRoot(t), client: newRecordingS3Client()})
	if err != nil {
		t.Fatal(err)
	}
	defer s3Store.Close()
	if got := s3Store.objectKey(key); got != want {
		t.Fatalf("installation S3 key = %q, want %q", got, want)
	}
}

// A tenant namespace parses only its own keys: never another tenant's key
// and never an installation key, and the installation namespace never parses
// a tenant key. The zero namespace and a zero tenant are refused.
func TestTenantNamespaceParsesOnlyItsOwnKeys(t *testing.T) {
	idA, idB := namespaceTestTenant(t, namespaceTestTenantA), namespaceTestTenant(t, namespaceTestTenantB)
	a, b := TenantNamespace(idA), TenantNamespace(idB)
	key := testBlobKey(0xab)
	keyA := "plainpost/tenants/" + namespaceTestTenantA + "/attachments/v1/ab/" + namespaceTestBlobHex + ".blob"
	keyB := "plainpost/tenants/" + namespaceTestTenantB + "/attachments/v1/ab/" + namespaceTestBlobHex + ".blob"
	installation := InstallationNamespace.objectStorageKey(key)
	if got := a.objectStorageKey(key); got != keyA {
		t.Fatalf("tenant A key = %q, want %q", got, keyA)
	}
	if got := b.objectStorageKey(key); got != keyB {
		t.Fatalf("tenant B key = %q, want %q", got, keyB)
	}
	if parsed, ok := a.parseObjectStorageKey(keyA); !ok || parsed != key {
		t.Fatal("tenant A did not parse its own key")
	}
	for name, value := range map[string]string{"B's key": keyB, "an installation key": installation, "the probe prefix": s3ProbePrefix + "ab/" + namespaceTestBlobHex + ".blob"} {
		if _, ok := a.parseObjectStorageKey(value); ok {
			t.Fatalf("tenant A parsed %s", name)
		}
	}
	if _, ok := InstallationNamespace.parseObjectStorageKey(keyA); ok {
		t.Fatal("the installation namespace parsed a tenant key")
	}
	if _, ok := parseAttachmentObjectStorageKey(keyA); ok {
		t.Fatal("the legacy parser parsed a tenant key")
	}

	// The S3 adapter for A parses through A's namespace.
	client := newRecordingS3Client()
	storeA, err := newS3BlobStore(s3BlobStoreConfig{bucket: "plainpost-test", prefix: a.prefix(), stageRoot: testFilesystemRoot(t), client: client})
	if err != nil {
		t.Fatal(err)
	}
	defer storeA.Close()
	if storeA.objectKey(key) != keyA {
		t.Fatal("tenant A's S3 store did not key into A's namespace")
	}
	for _, value := range []string{keyB, installation} {
		if _, ok := storeA.parseObjectKey(value); ok {
			t.Fatal("tenant A's S3 store parsed a foreign key")
		}
	}

	for name, ns := range map[string]Namespace{"zero namespace": {}, "zero tenant": TenantNamespace(tenant.ID{})} {
		if _, err := NewFilesystemBlobStore(testFilesystemRoot(t), ns); !errors.Is(err, ErrInvalid) {
			t.Fatalf("filesystem store with the %s = %v, want ErrInvalid", name, err)
		}
		if _, err := newS3BlobStore(s3BlobStoreConfig{bucket: "plainpost-test", prefix: ns.prefix(), stageRoot: testFilesystemRoot(t), client: client}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("S3 store with the %s = %v, want ErrInvalid", name, err)
		}
	}
	for _, prefix := range []string{"", "plainpost/tenants/", "plainpost/tenants/" + namespaceTestTenantA + "/attachments/v1", "plainpost/tenants/A0000000-0000-4000-8000-00000000000A/attachments/v1/", "plainpost/tenants/00000000-0000-0000-0000-000000000000/attachments/v1/", s3ProbePrefix} {
		if _, err := newS3BlobStore(s3BlobStoreConfig{bucket: "plainpost-test", prefix: prefix, stageRoot: testFilesystemRoot(t), client: client}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("S3 store accepted prefix %q: %v", prefix, err)
		}
	}
}

// One filesystem root holds the installation and two tenants, each with an
// object under the same BlobKey. Every store lists and discards only its own
// namespace, so equal blob IDs in different tenants never name one object.
func TestFilesystemNamespacesShareARootWithoutSharingObjects(t *testing.T) {
	root := testFilesystemRoot(t)
	key := testBlobKey(0xab)
	stores := map[string]BlobStore{}
	objects := map[string]StoredObject{}
	for name, ns := range map[string]Namespace{
		"installation": InstallationNamespace,
		"A":            TenantNamespace(namespaceTestTenant(t, namespaceTestTenantA)),
		"B":            TenantNamespace(namespaceTestTenant(t, namespaceTestTenantB)),
	} {
		store, err := NewFilesystemBlobStore(root, ns)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		t.Cleanup(func() { _ = store.(io.Closer).Close() })
		stores[name] = store
		objects[name] = commitNamespaceTestObject(t, store, key, []byte("ciphertext-"+name))
	}
	for _, id := range []string{namespaceTestTenantA, namespaceTestTenantB} {
		if _, err := os.Stat(filepath.Join(root, "plainpost", "tenants", id, "attachments", "v1", "ab", namespaceTestBlobHex+".blob")); err != nil {
			t.Fatalf("tenant %s object path: %v", id, err)
		}
		if _, err := os.Stat(filepath.Join(root, "plainpost", "tenants", id, filesystemStagingDirectory)); err != nil {
			t.Fatalf("tenant %s staging path: %v", id, err)
		}
	}
	// A stage left open in B must not appear in A's listing either.
	limit, _ := NewStageLimit(8)
	openStage, err := stores["B"].Begin(context.Background(), limit)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = openStage.Abort(context.Background()) }()

	entries := func(name string) []ManagedEntry {
		t.Helper()
		var result []ManagedEntry
		if err := stores[name].VisitManaged(context.Background(), func(entry ManagedEntry) error {
			result = append(result, entry)
			return nil
		}); err != nil {
			t.Fatalf("%s VisitManaged: %v", name, err)
		}
		return result
	}
	for _, name := range []string{"installation", "A"} {
		listed := entries(name)
		if len(listed) != 1 || listed[0].kind != managedObject || listed[0].obj.key != key {
			t.Fatalf("%s listed %d entries; want exactly its own object", name, len(listed))
		}
	}
	if listed := entries("B"); len(listed) != 2 {
		t.Fatalf("B listed %d entries; want its object and its open stage", len(listed))
	}
	// A deletes every object its reconcile pager yields, as an orphan
	// reconcile would; the others keep their objects.
	var page []ManagedEntry
	if _, err := stores["A"].(managedScanPager).visitManagedPage(context.Background(), nil, attachmentReconcileBatch, func(entry ManagedEntry) error {
		page = append(page, entry)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(page) != 1 {
		t.Fatalf("A's reconcile page has %d entries, want its own object", len(page))
	}
	for _, entry := range page {
		if err := stores["A"].Delete(context.Background(), entry.obj); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := stores["A"].Check(context.Background(), objects["A"]); !errors.Is(err, ErrNotFound) {
		t.Fatalf("A's object after A's discard: %v", err)
	}
	for _, name := range []string{"installation", "B"} {
		readNamespaceTestObject(t, stores[name], objects[name], []byte("ciphertext-"+name))
	}
}

// The S3 adapter keys, lists and discards inside its namespace's prefix, so
// tenants sharing one bucket never see each other's objects or uploads.
func TestS3NamespacesShareABucketWithoutSharingObjects(t *testing.T) {
	client := newRecordingS3Client()
	key := testBlobKey(0xab)
	stores := map[string]*s3BlobStore{}
	objects := map[string]StoredObject{}
	stageRoot := testFilesystemRoot(t)
	for name, ns := range map[string]Namespace{
		"installation": InstallationNamespace,
		"A":            TenantNamespace(namespaceTestTenant(t, namespaceTestTenantA)),
		"B":            TenantNamespace(namespaceTestTenant(t, namespaceTestTenantB)),
	} {
		store, err := newS3BlobStore(s3BlobStoreConfig{bucket: "plainpost-test", prefix: ns.prefix(), stageRoot: stageRoot, client: client})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		t.Cleanup(func() { _ = store.Close() })
		stores[name] = store
		objects[name] = commitNamespaceTestObject(t, store, key, []byte("ciphertext-"+name))
	}
	if len(client.objects) != 3 {
		t.Fatalf("bucket holds %d objects, want 3 distinct keys", len(client.objects))
	}
	for name, store := range stores {
		var listed []ManagedEntry
		if err := store.VisitManaged(context.Background(), func(entry ManagedEntry) error {
			listed = append(listed, entry)
			return nil
		}); err != nil {
			t.Fatalf("%s VisitManaged: %v", name, err)
		}
		objectsSeen := 0
		for _, entry := range listed {
			if entry.kind == managedObject {
				objectsSeen++
				if entry.obj != objects[name] {
					t.Fatalf("%s listed a foreign object", name)
				}
			}
		}
		if objectsSeen != 1 {
			t.Fatalf("%s listed %d objects, want its own one", name, objectsSeen)
		}
	}
	if err := stores["A"].Delete(context.Background(), objects["A"]); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"installation", "B"} {
		readNamespaceTestObject(t, stores[name], objects[name], []byte("ciphertext-"+name))
	}
}

func commitNamespaceTestObject(t *testing.T, store BlobStore, key BlobKey, body []byte) StoredObject {
	t.Helper()
	limit, err := NewStageLimit(uint64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	stage, err := store.Begin(context.Background(), limit)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stage.Write(body); err != nil {
		t.Fatal(err)
	}
	if _, err := stage.Seal(context.Background()); err != nil {
		t.Fatal(err)
	}
	object, err := stage.Commit(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return object
}

func readNamespaceTestObject(t *testing.T, store BlobStore, object StoredObject, want []byte) {
	t.Helper()
	reader, err := store.Open(context.Background(), object)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("object bytes = %q, %v; want %q", got, err, want)
	}
}

// Tenants share one bucket, and the adapter lists multipart uploads without
// a provider prefix filter. B holds more open uploads than one reconcile
// page. Tenant A (sorting before B) and tenant C (sorting after B) each hold
// one stale upload. Each one's paged multipart scan and reconcile must not
// stop at a page truncated at B's key: they see only their own upload, abort
// it, and leave every B upload alone; and A's Discard refuses B's entry.
func TestS3TenantMultipartScanIgnoresAnotherTenantsUploads(t *testing.T) {
	client := newRecordingS3Client()
	created := time.Unix(1_700_000_000, 0).UTC()
	stageRoot := testFilesystemRoot(t)
	open := func(id string) *s3BlobStore {
		t.Helper()
		store, err := newS3BlobStore(s3BlobStoreConfig{bucket: "plainpost-test", prefix: TenantNamespace(namespaceTestTenant(t, id)).prefix(), stageRoot: stageRoot, client: client})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		return store
	}
	storeA, storeB := open(namespaceTestTenantA), open(namespaceTestTenantB)
	storeC := open("c0000000-0000-4000-8000-00000000000c")
	foreignUploads := int(attachmentReconcileBatch) + 40
	client.mu.Lock()
	for index := 0; index < foreignUploads; index++ {
		client.uploads["b-upload-"+strconv.Itoa(index)] = &recordedS3Upload{key: storeB.objectKey(testBlobKey(byte(index))), created: created, parts: make(map[int32]recordedS3Part)}
	}
	client.uploads["a-upload"] = &recordedS3Upload{key: storeA.objectKey(testBlobKey(0xf0)), created: created, parts: make(map[int32]recordedS3Part)}
	client.uploads["c-upload"] = &recordedS3Upload{key: storeC.objectKey(testBlobKey(0xf1)), created: created, parts: make(map[int32]recordedS3Part)}
	client.mu.Unlock()
	remainingB := func() int {
		client.mu.Lock()
		defer client.mu.Unlock()
		count := 0
		for _, upload := range client.uploads {
			if _, ok := storeB.parseObjectKey(upload.key); ok {
				count++
			}
		}
		return count
	}

	// A's Discard refuses an entry B's store issued.
	var entryB ManagedEntry
	if err := storeB.VisitManaged(context.Background(), func(entry ManagedEntry) error {
		if entry.kind == managedMultipart && entryB.kind != managedMultipart {
			entryB = entry
		}
		return nil
	}); err != nil {
		t.Fatalf("B VisitManaged: %v", err)
	}
	if entryB.kind != managedMultipart {
		t.Fatal("B listed no multipart upload")
	}
	if err := storeA.Discard(context.Background(), entryB); !errors.Is(err, ErrInvalid) {
		t.Fatalf("A's Discard of B's upload = %v, want ErrInvalid", err)
	}
	if remainingB() != foreignUploads {
		t.Fatal("A's Discard aborted B's upload")
	}

	for name, store := range map[string]*s3BlobStore{"A": storeA, "C": storeC} {
		own := map[string]bool{"A": true}[name]
		wantBlob := testBlobKey(0xf1)
		if own {
			wantBlob = testBlobKey(0xf0)
		}
		// The whole-namespace visit and the bounded pager both see exactly
		// the store's own upload, with no ErrUnavailable.
		var visited []ManagedEntry
		if err := store.VisitManaged(context.Background(), func(entry ManagedEntry) error {
			if entry.kind == managedMultipart {
				visited = append(visited, entry)
			}
			return nil
		}); err != nil {
			t.Fatalf("%s VisitManaged: %v", name, err)
		}
		if len(visited) != 1 || visited[0].blob != wantBlob {
			t.Fatalf("%s VisitManaged listed %d uploads; want its own one", name, len(visited))
		}
		cursor, err := store.encodeManagedScanCursor(s3ManagedScanCursor{phase: s3ManagedScanMultipart})
		if err != nil {
			t.Fatal(err)
		}
		var paged []ManagedEntry
		for pages := 0; ; pages++ {
			if pages > foreignUploads+4 {
				t.Fatalf("%s multipart pager did not finish", name)
			}
			next, err := store.visitManagedPage(context.Background(), cursor, attachmentReconcileBatch, func(entry ManagedEntry) error {
				paged = append(paged, entry)
				return nil
			})
			if err != nil {
				t.Fatalf("%s multipart page: %v", name, err)
			}
			if len(next) == 0 {
				break
			}
			cursor = next
		}
		if len(paged) != 1 || paged[0].kind != managedMultipart || paged[0].blob != wantBlob {
			t.Fatalf("%s multipart pager yielded %d entries; want its own upload", name, len(paged))
		}

		// A full reconcile over the store aborts its own stale upload and
		// none of B's.
		repository, err := newAttachmentRepository(repositoryDependencies{ledger: newMemoryAttachmentLedger(100 << 20), source: &lockedPartSource{}, blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()}})
		if err != nil {
			t.Fatal(err)
		}
		for scan := 0; scan < 4; scan++ {
			if _, err := repository.reconcile(context.Background()); err != nil {
				t.Fatalf("%s reconcile: %v", name, err)
			}
		}
		client.mu.Lock()
		_, ownLeft := client.uploads[map[bool]string{true: "a-upload", false: "c-upload"}[own]]
		client.mu.Unlock()
		if ownLeft {
			t.Fatalf("%s reconcile kept its own stale upload", name)
		}
		if remainingB() != foreignUploads {
			t.Fatalf("%s reconcile aborted B's uploads", name)
		}
	}
}

// DeleteNamespace erases one tenant's whole namespace and nothing else: the
// installation namespace is refused on every backend, and so is a namespace
// other than the store's own.
func TestDeleteNamespaceRefusesInstallationNamespace(t *testing.T) {
	ctx := context.Background()
	root := testFilesystemRoot(t)
	installation, err := NewFilesystemBlobStore(root, InstallationNamespace)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = installation.(io.Closer).Close() })
	object := commitNamespaceTestObject(t, installation, testBlobKey(0xab), []byte("ciphertext-installation"))
	if err := installation.DeleteNamespace(ctx, InstallationNamespace); !errors.Is(err, ErrInvalid) {
		t.Fatalf("filesystem DeleteNamespace(installation) = %v, want ErrInvalid", err)
	}
	if err := installation.DeleteNamespace(ctx, Namespace{}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("filesystem DeleteNamespace(zero) = %v, want ErrInvalid", err)
	}
	readNamespaceTestObject(t, installation, object, []byte("ciphertext-installation"))

	a, err := NewFilesystemBlobStore(root, TenantNamespace(namespaceTestTenant(t, namespaceTestTenantA)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.(io.Closer).Close() })
	if err := a.DeleteNamespace(ctx, TenantNamespace(namespaceTestTenant(t, namespaceTestTenantB))); !errors.Is(err, ErrInvalid) {
		t.Fatalf("A's DeleteNamespace(B) = %v, want ErrInvalid", err)
	}
	if err := a.DeleteNamespace(ctx, InstallationNamespace); !errors.Is(err, ErrInvalid) {
		t.Fatalf("A's DeleteNamespace(installation) = %v, want ErrInvalid", err)
	}

	s3, err := newS3BlobStore(s3BlobStoreConfig{bucket: "plainpost-test", prefix: InstallationNamespace.prefix(), stageRoot: testFilesystemRoot(t), client: newRecordingS3Client()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s3.Close() })
	if err := s3.DeleteNamespace(ctx, InstallationNamespace); !errors.Is(err, ErrInvalid) {
		t.Fatalf("S3 DeleteNamespace(installation) = %v, want ErrInvalid", err)
	}
	if err := newMemoryBlobStore().DeleteNamespace(ctx, InstallationNamespace); !errors.Is(err, ErrInvalid) {
		t.Fatalf("memory DeleteNamespace(installation) = %v, want ErrInvalid", err)
	}
}

// A tenant's filesystem namespace is removed whole (objects, stages and its
// directories), the others are untouched, and a second delete (a resumed
// erase) succeeds.
func TestFilesystemDeleteNamespaceRemovesOnlyItsTenant(t *testing.T) {
	ctx := context.Background()
	root := testFilesystemRoot(t)
	key := testBlobKey(0xab)
	stores := map[string]BlobStore{}
	objects := map[string]StoredObject{}
	namespaces := map[string]Namespace{
		"installation": InstallationNamespace,
		"A":            TenantNamespace(namespaceTestTenant(t, namespaceTestTenantA)),
		"B":            TenantNamespace(namespaceTestTenant(t, namespaceTestTenantB)),
	}
	for name, ns := range namespaces {
		store, err := NewFilesystemBlobStore(root, ns)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		t.Cleanup(func() { _ = store.(io.Closer).Close() })
		stores[name] = store
		objects[name] = commitNamespaceTestObject(t, store, key, []byte("ciphertext-"+name))
	}
	// A also holds an open stage and a second object in another shard.
	limit, _ := NewStageLimit(8)
	if stage, err := stores["A"].Begin(ctx, limit); err != nil {
		t.Fatal(err)
	} else if _, err := stage.Write([]byte("partial")); err != nil {
		t.Fatal(err)
	}
	commitNamespaceTestObject(t, stores["A"], testBlobKey(0x01), []byte("second"))

	if err := stores["A"].DeleteNamespace(ctx, namespaces["A"]); err != nil {
		t.Fatalf("DeleteNamespace(A) = %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "plainpost", "tenants", namespaceTestTenantA)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("A's namespace directory after the delete: %v", err)
	}
	for _, name := range []string{"installation", "B"} {
		readNamespaceTestObject(t, stores[name], objects[name], []byte("ciphertext-"+name))
	}
	again, err := NewFilesystemBlobStore(root, namespaces["A"])
	if err != nil {
		t.Fatal(err)
	}
	if err := again.DeleteNamespace(ctx, namespaces["A"]); err != nil {
		t.Fatalf("second DeleteNamespace(A) = %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "plainpost", "tenants", namespaceTestTenantA)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("A's namespace directory after the second delete: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "plainpost", "tenants", namespaceTestTenantB, "attachments", "v1", "ab", namespaceTestBlobHex+".blob")); err != nil {
		t.Fatalf("B's object path: %v", err)
	}
}

// If the tenant's entry is replaced by a different directory before the
// namespace root is removed, the delete reports ErrConflict and leaves the
// replacement alone.
func TestFilesystemDeleteNamespaceConflictsOnReplacedEntry(t *testing.T) {
	ctx := context.Background()
	root := testFilesystemRoot(t)
	ns := TenantNamespace(namespaceTestTenant(t, namespaceTestTenantA))
	store, err := NewFilesystemBlobStore(root, ns)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.(io.Closer).Close() })
	tenants := filepath.Join(root, "plainpost", "tenants")
	entry := filepath.Join(tenants, namespaceTestTenantA)
	if err := os.Rename(entry, filepath.Join(tenants, "moved-aside")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(entry, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteNamespace(ctx, ns); !errors.Is(err, ErrConflict) {
		t.Fatalf("DeleteNamespace over a replaced entry = %v, want ErrConflict", err)
	}
	if info, err := os.Stat(entry); err != nil || !info.IsDir() {
		t.Fatalf("the replacement directory did not survive: %v", err)
	}
}

// The S3 adapter deletes every version and upload under the tenant's prefix
// and the tenant's local stages, and nothing of another tenant.
func TestS3DeleteNamespaceRemovesOnlyItsTenant(t *testing.T) {
	ctx := context.Background()
	client := newRecordingS3Client()
	stageRoot := testFilesystemRoot(t)
	key := testBlobKey(0xab)
	stores := map[string]*s3BlobStore{}
	objects := map[string]StoredObject{}
	namespaces := map[string]Namespace{
		"installation": InstallationNamespace,
		"A":            TenantNamespace(namespaceTestTenant(t, namespaceTestTenantA)),
		"B":            TenantNamespace(namespaceTestTenant(t, namespaceTestTenantB)),
	}
	for name, ns := range namespaces {
		store, err := newS3BlobStore(s3BlobStoreConfig{bucket: "plainpost-test", prefix: ns.prefix(), stageRoot: stageRoot, client: client})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		t.Cleanup(func() { _ = store.Close() })
		stores[name] = store
		objects[name] = commitNamespaceTestObject(t, store, key, []byte("ciphertext-"+name))
	}
	if err := stores["A"].DeleteNamespace(ctx, namespaces["A"]); err != nil {
		t.Fatalf("DeleteNamespace(A) = %v", err)
	}
	if len(client.objects) != 2 {
		t.Fatalf("bucket holds %d objects after A's delete, want 2", len(client.objects))
	}
	for _, name := range []string{"installation", "B"} {
		readNamespaceTestObject(t, stores[name], objects[name], []byte("ciphertext-"+name))
	}
	if _, err := os.Stat(filepath.Join(stageRoot, "plainpost", "tenants", namespaceTestTenantA)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("A's stage namespace after the delete: %v", err)
	}
}
