package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment/attachmenttest"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Two tenants share one filesystem attachment root. Both publish the same
// attachment for the same account ID under the same root key, so their blob
// IDs are equal; B also
// publishes one A does not have. B's objects are aged past the orphan grace,
// and a copy of B's B-only object is planted in A's namespace. A's managed
// reconcile deletes the planted orphan (so it ran and would delete what it
// sees) but leaves every B object, and A's purge of its account removes A's
// copy of the shared blob while B's copy still reads back.
func TestLiveReconcileNeverTouchesAnotherTenantsObjects(t *testing.T) {
	f := newTenantIsolationLive(t)
	root := attachmenttest.Root(t)
	// A tenant holds one account, and the blob ID binds the account ID. Two
	// more tenants with the same account ID give the shared attachment the
	// same blob ID in both (same root key, same part bytes).
	const sharedAccount = "c0000000-0000-4000-8000-00000000000c"
	a := f.seedTenant(t, "C-HOST.tail0000.ts.net", sharedAccount, 0xc1)
	b := f.seedTenant(t, "D-HOST.tail0000.ts.net", sharedAccount, 0xd1)
	account := a.account
	logical := logicalMailboxID(t, bytes.Repeat([]byte{0x71}, 32))
	commit := func(seeded isolationTenant, messages ...string) {
		t.Helper()
		if err := f.runtime.EnsureProviderMailbox(seeded.ctx, account, logical, "inbox", 1); err != nil {
			t.Fatal(err)
		}
		delta := testDelta(logical, 1, messages[0], "thread-"+messages[0], "raw-"+messages[0], messages[0], 0)
		for _, message := range messages[1:] {
			more := testDelta(logical, 1, message, "thread-"+message, "raw-"+message, message, 0)
			delta.Messages = append(delta.Messages, more.Messages...)
			delta.Memberships = append(delta.Memberships, more.Memberships...)
		}
		for index := range delta.Messages {
			delta.Messages[index].Attachments[0].PartID = "2"
		}
		delta.BaselineComplete = true
		if _, err := f.runtime.CommitProjectionDelta(seeded.ctx, account, delta); err != nil {
			t.Fatal(err)
		}
	}
	commit(a, "shared")
	commit(b, "shared", "only-b")

	secretStore := namespaceSecretStore{key: bytes.Repeat([]byte{0x5a}, 32)}
	open := func(seeded isolationTenant) (attachment.BlobStore, *attachment.Repository) {
		t.Helper()
		blobs, err := attachment.NewFilesystemBlobStore(root, attachment.TenantNamespace(seeded.record.ID))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = blobs.(io.Closer).Close() })
		repository, err := f.runtime.NewAttachmentRepository(seeded.ctx, secretStore, namespacePartSource{}, blobs, 100<<20)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = repository.Close() })
		if err := repository.StartMaintenance(seeded.ctx, account); err != nil {
			t.Fatal(err)
		}
		return blobs, repository
	}
	ref := func(seeded isolationTenant, message string) attachment.AttachmentRef {
		t.Helper()
		value, err := attachment.NewAttachmentRef(account, logical, mail.MessageID(message), "2")
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	read := func(repository *attachment.Repository, seeded isolationTenant, message string) {
		t.Helper()
		reader, err := repository.Open(seeded.ctx, ref(seeded, message))
		if err != nil {
			t.Fatalf("Open(%s): %v", message, err)
		}
		got, err := io.ReadAll(reader)
		_ = reader.Close()
		if err != nil || string(got) != namespacePartBody(message) {
			t.Fatalf("Open(%s) = %q, %v; want %q", message, got, err, namespacePartBody(message))
		}
	}

	storeA, repositoryA := open(a)
	_, repositoryB := open(b)
	for _, hydrate := range []struct {
		repository *attachment.Repository
		seeded     isolationTenant
		message    string
	}{{repositoryA, a, "shared"}, {repositoryB, b, "shared"}, {repositoryB, b, "only-b"}} {
		if _, err := hydrate.repository.Hydrate(hydrate.seeded.ctx, ref(hydrate.seeded, hydrate.message)); err != nil {
			t.Fatalf("Hydrate(%s): %v", hydrate.message, err)
		}
	}
	objectsDir := func(seeded isolationTenant) string {
		return filepath.Join(root, "plainpost", "tenants", seeded.record.ID.String(), "attachments", "v1")
	}
	objectsA, objectsB := namespaceObjectFiles(t, objectsDir(a)), namespaceObjectFiles(t, objectsDir(b))
	if len(objectsA) != 1 || len(objectsB) != 2 {
		t.Fatalf("objects: A=%v B=%v; want one in A and two in B", objectsA, objectsB)
	}
	if !contains(objectsB, objectsA[0]) {
		t.Fatalf("the shared attachment's blob IDs differ across tenants (A=%v B=%v); the test needs equal IDs", objectsA, objectsB)
	}
	if _, err := os.Stat(filepath.Join(root, "plainpost", "attachments")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a tenant store wrote into the installation namespace: %v", err)
	}
	var onlyB string
	for _, object := range objectsB {
		if object != objectsA[0] {
			onlyB = object
		}
	}

	// Age every B object past the grace, and plant an aged copy of B's
	// B-only object in A's namespace, where A owns no row for it.
	aged := time.Now().Add(-72 * time.Hour)
	for _, object := range objectsB {
		if err := os.Chtimes(filepath.Join(objectsDir(b), object), aged, aged); err != nil {
			t.Fatal(err)
		}
	}
	planted := filepath.Join(objectsDir(a), onlyB)
	if err := os.MkdirAll(filepath.Dir(planted), 0o700); err != nil {
		t.Fatal(err)
	}
	ciphertext, err := os.ReadFile(filepath.Join(objectsDir(b), onlyB))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(planted, ciphertext, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(planted, aged, aged); err != nil {
		t.Fatal(err)
	}

	// A fresh A repository runs a managed reconcile on start.
	if err := repositoryA.Close(); err != nil {
		t.Fatal(err)
	}
	reconciledA, err := f.runtime.NewAttachmentRepository(a.ctx, secretStore, namespacePartSource{}, storeA, 100<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reconciledA.Close() })
	if err := reconciledA.StartMaintenance(a.ctx, account); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(planted); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("A's reconcile kept the aged orphan in A's namespace: %v", err)
	}
	if got := namespaceObjectFiles(t, objectsDir(b)); !equalStrings(got, objectsB) {
		t.Fatalf("B's objects after A's reconcile = %v, want %v", got, objectsB)
	}
	read(reconciledA, a, "shared")
	read(repositoryB, b, "shared")
	read(repositoryB, b, "only-b")

	// A purges its account: A's copy of the shared blob goes, B's stays.
	if err := reconciledA.PurgeAccount(a.ctx, account); err != nil {
		t.Fatalf("PurgeAccount(A): %v", err)
	}
	if got := namespaceObjectFiles(t, objectsDir(a)); len(got) != 0 {
		t.Fatalf("A's objects after A's purge = %v, want none", got)
	}
	if got := namespaceObjectFiles(t, objectsDir(b)); !equalStrings(got, objectsB) {
		t.Fatalf("B's objects after A's purge = %v, want %v", got, objectsB)
	}
	read(repositoryB, b, "shared")
	read(repositoryB, b, "only-b")
}

// namespaceObjectFiles lists the "<shard>/<name>" object files below dir.
func namespaceObjectFiles(t *testing.T, dir string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type().IsRegular() {
			relative, err := filepath.Rel(dir, path)
			if err != nil {
				return err
			}
			files = append(files, relative)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(files)
	return files
}

func equalStrings(left, right []string) bool {
	return strings.Join(left, "\n") == strings.Join(right, "\n")
}

// namespacePartBody is the 4-byte part body of a message.
func namespacePartBody(message string) string {
	return strings.ToUpper((message + "....")[:4])
}

type namespaceSecretStore struct{ key []byte }

// Get answers the locator key with key, and the wrap root with key as its
// generation 1 (u64be(1) ‖ key).
func (store namespaceSecretStore) Get(_ context.Context, ref secrets.SecretRef) ([]byte, error) {
	if ref.Kind() == secrets.SecretKindAttachmentBlobWrapRoot {
		return append([]byte{0, 0, 0, 0, 0, 0, 0, 1}, store.key...), nil
	}
	return append([]byte(nil), store.key...), nil
}
func (namespaceSecretStore) Put(context.Context, secrets.SecretRef, []byte) error {
	return errors.New("not used")
}
func (namespaceSecretStore) Delete(context.Context, secrets.SecretRef) error  { return nil }
func (namespaceSecretStore) Rotate(context.Context, secrets.KeyVersion) error { return nil }

type namespacePartSource struct{}

func (namespacePartSource) FetchPart(_ context.Context, _ identity.LogicalMailboxID, request provider.PartRequest) (provider.FetchedPart, error) {
	message := strings.TrimPrefix(request.Ref.RawID, "raw-")
	body := []byte(namespacePartBody(message))
	return &namespaceFetchedPart{reader: bytes.NewReader(body), digest: sha256.Sum256(body), descriptor: provider.PartDescriptor{
		Path: request.Path, Filename: "attachment-" + message, MIMEType: "text/plain", Disposition: provider.DispositionNone, DeclaredSize: uint64(len(body)),
	}}, nil
}

type namespaceFetchedPart struct {
	reader     *bytes.Reader
	read       uint64
	digest     [32]byte
	descriptor provider.PartDescriptor
}

func (part *namespaceFetchedPart) Read(destination []byte) (int, error) {
	count, err := part.reader.Read(destination)
	part.read += uint64(count)
	return count, err
}
func (part *namespaceFetchedPart) Close() error                        { return nil }
func (part *namespaceFetchedPart) Descriptor() provider.PartDescriptor { return part.descriptor }
func (part *namespaceFetchedPart) BytesRead() uint64                   { return part.read }
func (part *namespaceFetchedPart) SHA256() ([sha256.Size]byte, bool) {
	return part.digest, part.read == uint64(part.reader.Size())
}
