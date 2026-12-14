package attachment

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// A regression here would make client handles reversible, non-durable, or
// cross-account, instead of an opaque capability for one exact part tuple.
func TestCapabilityIssuesStableOpaqueHandleAndResolvesOnlyOwner(t *testing.T) {
	account := capabilityAccount(t, "00000000-0000-4000-8000-000000000041")
	foreign := capabilityAccount(t, "00000000-0000-4000-8000-000000000042")
	logical := capabilityMailbox(t, 41)
	digest := sha256.Sum256([]byte("abc"))
	descriptor := mail.Attachment{PartID: "1.2", Filename: "report.txt", MIME: "text/plain", Size: 3, Hydrated: true, ContentDigest: digest[:], Disposition: mail.DispositionAttachment}
	store := &capabilityStoreFake{}
	repository := &capabilityRepositoryFake{reader: &capabilityReader{Reader: bytes.NewReader([]byte("abc")), size: 3, digest: digest, complete: true}}
	service, err := newCapabilityService(store, repository, bytes.NewReader(bytes.Repeat([]byte{7}, 128)))
	if err != nil {
		t.Fatal(err)
	}

	first, err := service.Issue(context.Background(), account, logical, "message-41", descriptor)
	if err != nil {
		t.Fatalf("Issue(first) = %v", err)
	}
	second, err := service.Issue(context.Background(), account, logical, "message-41", descriptor)
	if err != nil || first != second || len(first) != 43 || strings.Contains(first, "message-41") || strings.Contains(first, "1.2") {
		t.Fatalf("Issue(reuse) = %q, %v; want one opaque raw-base64url capability", second, err)
	}
	changedSize := descriptor
	changedSize.Size = 4
	if _, err := service.Issue(context.Background(), account, logical, "message-41", changedSize); !errors.Is(err, ErrConflict) {
		t.Fatalf("Issue(changed size) = %v, want conflict instead of stale capability reuse", err)
	}
	changedMetadata := descriptor
	changedMetadata.Filename = "renamed-report.txt"
	if _, err := service.Issue(context.Background(), account, logical, "message-41", changedMetadata); !errors.Is(err, ErrConflict) {
		t.Fatalf("Issue(changed safe metadata) = %v, want conflict instead of stale capability reuse", err)
	}
	opened, err := service.Open(context.Background(), account, first)
	if err != nil || opened.Attachment.Filename != "report.txt" || opened.Reader == nil {
		t.Fatalf("Open(owner) = %#v, %v", opened, err)
	}
	if _, err := service.Open(context.Background(), foreign, first); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Open(foreign) = %v, want indistinguishable not found", err)
	}
	if _, err := service.Open(context.Background(), account, "not-a-capability"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Open(malformed) = %v, want indistinguishable not found", err)
	}
	if err := opened.Reader.Close(); err != nil || !repository.reader.closed {
		t.Fatalf("Close() = %v closed=%t", err, repository.reader.closed)
	}
}

// A current projection may gain the digest and hydrated flag after content is
// fetched. The durable owner, not a caller, authorizes that descriptor refresh
// while preserving the original opaque handle.
func TestCapabilityIssueAcceptsStoreValidatedCurrentDescriptorRefresh(t *testing.T) {
	account := capabilityAccount(t, "00000000-0000-4000-8000-000000000048")
	logical := capabilityMailbox(t, 48)
	remote := mail.Attachment{PartID: "1", Filename: "safe.txt", MIME: "text/plain", Size: 3, Disposition: mail.DispositionAttachment}
	digest := sha256.Sum256([]byte("abc"))
	hydrated := remote
	hydrated.Hydrated, hydrated.ContentDigest = true, digest[:]
	store := &capabilityRefreshingStoreFake{}
	service, err := newCapabilityService(store, &capabilityRepositoryFake{}, bytes.NewReader(bytes.Repeat([]byte{14}, 64)))
	if err != nil {
		t.Fatal(err)
	}
	first, err := service.Issue(context.Background(), account, logical, "message-48", remote)
	if err != nil {
		t.Fatalf("Issue(remote) = %v", err)
	}
	refreshed, err := service.Issue(context.Background(), account, logical, "message-48", hydrated)
	if err != nil || refreshed != first || !store.record.Attachment.Hydrated || !bytes.Equal(store.record.Attachment.ContentDigest, digest[:]) {
		t.Fatalf("Issue(hydrated current descriptor) = %q, %v; record=%#v, want same handle with refreshed descriptor", refreshed, err, store.record)
	}
}

func TestCapabilityMetadataDigestBindsOnlyImmutableSafeFields(t *testing.T) {
	account := capabilityAccount(t, "00000000-0000-4000-8000-000000000052")
	logical := capabilityMailbox(t, 52)
	remote := mail.Attachment{PartID: "1", Filename: "stable.txt", MIME: "text/plain", Size: 3, Disposition: mail.DispositionAttachment}
	digest := sha256.Sum256([]byte("abc"))
	hydrated := remote
	hydrated.Hydrated, hydrated.ContentDigest = true, digest[:]
	handle := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{18}, 32))
	remoteRecord, err := NewCapabilityRecord(account, logical, "message-52", remote, handle)
	if err != nil {
		t.Fatal(err)
	}
	hydratedRecord, err := NewCapabilityRecord(account, logical, "message-52", hydrated, handle)
	if err != nil {
		t.Fatal(err)
	}
	if remoteRecord.MetadataDigest() != hydratedRecord.MetadataDigest() {
		t.Fatal("hydration/digest transition changed immutable metadata digest")
	}
	if _, present := remoteRecord.DeclaredDigest(); present {
		t.Fatal("remote descriptor unexpectedly has declared digest")
	}
	if got, present := hydratedRecord.DeclaredDigest(); !present || got != digest {
		t.Fatalf("hydrated declared digest = %x/%t, want %x/true", got, present, digest)
	}
}

// Descriptor equality intentionally excludes the opaque handle while fencing
// every tuple, immutable-safe, and evolving hydration/digest field. PostgreSQL
// and test stores must share this one exact policy.
func TestCapabilityRecordSameDescriptorFencesEveryDescriptorField(t *testing.T) {
	account := capabilityAccount(t, "00000000-0000-4000-8000-000000000053")
	logical := capabilityMailbox(t, 53)
	digest := sha256.Sum256([]byte("abc"))
	base, err := NewCapabilityRecord(account, logical, "message-53", mail.Attachment{PartID: "1", Filename: "safe.txt", MIME: "text/plain", Size: 3, Hydrated: true, ContentDigest: digest[:], Disposition: mail.DispositionAttachment, ContentID: "<safe@example.test>"}, base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{19}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	if !base.SameDescriptor(base) {
		t.Fatal("exact descriptor did not match itself")
	}
	differentHandle := base
	differentHandle.Handle = base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{20}, 32))
	if !base.SameDescriptor(differentHandle) {
		t.Fatal("opaque handle incorrectly changed descriptor equality")
	}

	otherAccount := capabilityAccount(t, "00000000-0000-4000-8000-000000000054")
	otherLogical := capabilityMailbox(t, 54)
	for _, fixture := range []struct {
		name   string
		mutate func(*CapabilityRecord)
	}{
		{name: "account", mutate: func(value *CapabilityRecord) { value.AccountID = otherAccount }},
		{name: "logical mailbox", mutate: func(value *CapabilityRecord) { value.LogicalMailboxID = otherLogical }},
		{name: "message", mutate: func(value *CapabilityRecord) { value.MessageID = "message-54" }},
		{name: "part tuple", mutate: func(value *CapabilityRecord) { value.PartID = "2" }},
		{name: "attachment part", mutate: func(value *CapabilityRecord) { value.Attachment.PartID = "2" }},
		{name: "filename", mutate: func(value *CapabilityRecord) { value.Attachment.Filename = "other.txt" }},
		{name: "mime", mutate: func(value *CapabilityRecord) { value.Attachment.MIME = "application/octet-stream" }},
		{name: "size", mutate: func(value *CapabilityRecord) { value.Attachment.Size = 4 }},
		{name: "hydrated", mutate: func(value *CapabilityRecord) { value.Attachment.Hydrated = false }},
		{name: "unverified digest", mutate: func(value *CapabilityRecord) { value.Attachment.Hydrated, value.Attachment.ContentDigest = false, nil }},
		{name: "disposition", mutate: func(value *CapabilityRecord) { value.Attachment.Disposition = mail.DispositionInline }},
		{name: "content id", mutate: func(value *CapabilityRecord) { value.Attachment.ContentID = "<other@example.test>" }},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			candidate := base
			candidate.Attachment.ContentDigest = append([]byte(nil), base.Attachment.ContentDigest...)
			fixture.mutate(&candidate)
			if base.SameDescriptor(candidate) {
				t.Fatalf("%s mismatch matched exact descriptor", fixture.name)
			}
		})
	}
}

// A regression here would send bytes whose durable declared size/digest does
// not match, or would leak the underlying reader on an early close/cancel.
func TestCapabilityOpenEnforcesDeclaredContentAndClosesEveryPath(t *testing.T) {
	account := capabilityAccount(t, "00000000-0000-4000-8000-000000000043")
	logical := capabilityMailbox(t, 43)
	digest := sha256.Sum256([]byte("abc"))
	descriptor := mail.Attachment{PartID: "1", Filename: "safe.txt", MIME: "text/plain", Size: 3, Hydrated: true, ContentDigest: digest[:], Disposition: mail.DispositionAttachment}

	t.Run("declared-size-mismatch", func(t *testing.T) {
		repository := &capabilityRepositoryFake{reader: &capabilityReader{Reader: bytes.NewReader([]byte("abcd")), size: 4, digest: sha256.Sum256([]byte("abcd")), complete: true}, hydrateInfo: newAttachmentInfo(AttachmentAvailable, 3, true)}
		service, err := newCapabilityService(&capabilityStoreFake{}, repository, bytes.NewReader(bytes.Repeat([]byte{9}, 32)))
		if err != nil {
			t.Fatal(err)
		}
		handle, err := service.Issue(context.Background(), account, logical, "message-43", descriptor)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := service.Open(context.Background(), account, handle); !errors.Is(err, ErrConflict) || !repository.reader.closed {
			t.Fatalf("Open(size mismatch) = %v closed=%t, want conflict and close", err, repository.reader.closed)
		}
	})

	t.Run("listed-size-of-an-encoded-part", func(t *testing.T) {
		// A provider declares a part's encoded size; the hydrated bytes are smaller.
		repository := &capabilityRepositoryFake{reader: &capabilityReader{Reader: bytes.NewReader([]byte("abc")), size: 3, digest: digest, complete: true}, hydrateInfo: newAttachmentInfo(AttachmentAvailable, 3, true)}
		service, err := newCapabilityService(&capabilityStoreFake{}, repository, bytes.NewReader(bytes.Repeat([]byte{11}, 32)))
		if err != nil {
			t.Fatal(err)
		}
		encoded := descriptor
		encoded.Size = 8
		handle, err := service.Issue(context.Background(), account, logical, "message-45", encoded)
		if err != nil {
			t.Fatal(err)
		}
		opened, err := service.Open(context.Background(), account, handle)
		if err != nil {
			t.Fatalf("Open(encoded listing) = %v", err)
		}
		if opened.Attachment.Size != 3 {
			t.Fatalf("Attachment.Size = %d, want the size of the bytes", opened.Attachment.Size)
		}
		if body, err := io.ReadAll(opened.Reader); err != nil || string(body) != "abc" {
			t.Fatalf("ReadAll = %q, %v", body, err)
		}
	})

	t.Run("digest-mismatch", func(t *testing.T) {
		repository := &capabilityRepositoryFake{reader: &capabilityReader{Reader: bytes.NewReader([]byte("abc")), size: 3, digest: sha256.Sum256([]byte("abc")), complete: true}}
		store := &capabilityStoreFake{}
		service, err := newCapabilityService(store, repository, bytes.NewReader(bytes.Repeat([]byte{10}, 32)))
		if err != nil {
			t.Fatal(err)
		}
		badDigest := sha256.Sum256([]byte("different"))
		bad := descriptor
		bad.ContentDigest = badDigest[:]
		handle, err := service.Issue(context.Background(), account, logical, "message-44", bad)
		if err != nil {
			t.Fatal(err)
		}
		opened, err := service.Open(context.Background(), account, handle)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadAll(opened.Reader); !errors.Is(err, ErrCorrupt) || !repository.reader.closed {
			t.Fatalf("ReadAll(digest mismatch) = %v closed=%t, want corrupt and close", err, repository.reader.closed)
		}
	})

	// Size() is only a declared bound. These cases prove the wrapper also
	// detects a short/trailing actual stream when no optional digest exists.
	t.Run("short-and-trailing-stream-without-digest", func(t *testing.T) {
		plain := descriptor
		plain.Hydrated = false
		plain.ContentDigest = nil
		for _, fixture := range []struct {
			name string
			data string
		}{
			{name: "short", data: "ab"},
			{name: "trailing", data: "abcd"},
		} {
			t.Run(fixture.name, func(t *testing.T) {
				actualDigest := sha256.Sum256([]byte(fixture.data))
				repository := &capabilityRepositoryFake{reader: &capabilityReader{Reader: bytes.NewReader([]byte(fixture.data)), size: 3, digest: actualDigest, complete: true}}
				store := &capabilityHydratingStoreFake{}
				repository.afterHydrate = func() {
					store.record.Attachment.Hydrated = true
					store.record.Attachment.ContentDigest = append([]byte(nil), actualDigest[:]...)
				}
				service, err := newCapabilityService(store, repository, bytes.NewReader(bytes.Repeat([]byte{12}, 32)))
				if err != nil {
					t.Fatal(err)
				}
				handle, err := service.Issue(context.Background(), account, logical, mail.MessageID("message-46-"+fixture.name), plain)
				if err != nil {
					t.Fatal(err)
				}
				opened, err := service.Open(context.Background(), account, handle)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := io.ReadAll(opened.Reader); !errors.Is(err, ErrCorrupt) || !repository.reader.closed {
					t.Fatalf("ReadAll(%s stream) = %v closed=%t, want corrupt and close", fixture.name, err, repository.reader.closed)
				}
			})
		}
	})

	// io.Reader is allowed to return final bytes and io.EOF together. A
	// regression here would turn a complete authenticated stream into an
	// unavailable failure merely because of that legal reader shape.
	t.Run("exact-final-bytes-with-eof", func(t *testing.T) {
		repository := &capabilityRepositoryFake{finalEOF: &capabilityReaderFinalEOF{data: []byte("abc"), digest: digest}}
		service, err := newCapabilityService(&capabilityStoreFake{}, repository, bytes.NewReader(bytes.Repeat([]byte{13}, 32)))
		if err != nil {
			t.Fatal(err)
		}
		handle, err := service.Issue(context.Background(), account, logical, "message-47", descriptor)
		if err != nil {
			t.Fatal(err)
		}
		opened, err := service.Open(context.Background(), account, handle)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(opened.Reader)
		if err != nil || string(data) != "abc" || !repository.finalEOF.closed {
			t.Fatalf("ReadAll(final n+EOF) = %q, %v closed=%t; want complete bytes and closed source", data, err, repository.finalEOF.closed)
		}
	})

	t.Run("early-close-and-cancellation", func(t *testing.T) {
		repository := &capabilityRepositoryFake{reader: &capabilityReader{Reader: bytes.NewReader([]byte("abc")), size: 3, digest: digest, complete: true}}
		service, err := newCapabilityService(&capabilityStoreFake{}, repository, bytes.NewReader(bytes.Repeat([]byte{11}, 32)))
		if err != nil {
			t.Fatal(err)
		}
		handle, err := service.Issue(context.Background(), account, logical, "message-45", descriptor)
		if err != nil {
			t.Fatal(err)
		}
		opened, err := service.Open(context.Background(), account, handle)
		if err != nil {
			t.Fatal(err)
		}
		if err := opened.Reader.Close(); err != nil || !repository.reader.closed {
			t.Fatalf("early Close() = %v closed=%t", err, repository.reader.closed)
		}

		repository.reader = &capabilityReader{Reader: bytes.NewReader([]byte("abc")), size: 3, digest: digest, complete: true}
		cancelled, cancel := context.WithCancel(context.Background())
		opened, err = service.Open(cancelled, account, handle)
		if err != nil {
			t.Fatal(err)
		}
		cancel()
		if _, err := opened.Reader.Read(make([]byte, 1)); !errors.Is(err, context.Canceled) || !repository.reader.closed {
			t.Fatalf("Read(cancelled) = %v closed=%t", err, repository.reader.closed)
		}
	})
}

// Capabilities authorize a tuple, not an already-cached blob. A remote
// projection must hydrate through the repository before opening, and the
// availability receipt must attest exactly the descriptor's declared size.
func TestCapabilityOpenHydratesBeforeStreamingAndFencesAvailability(t *testing.T) {
	account := capabilityAccount(t, "00000000-0000-4000-8000-000000000050")
	logical := capabilityMailbox(t, 50)
	remote := mail.Attachment{PartID: "1", Filename: "remote.txt", MIME: "text/plain", Size: 3, Disposition: mail.DispositionAttachment}

	t.Run("hydrates remote before opening", func(t *testing.T) {
		digest := sha256.Sum256([]byte("abc"))
		repository := &capabilityRepositoryFake{reader: &capabilityReader{Reader: bytes.NewReader([]byte("abc")), size: 3, digest: digest, complete: true}}
		store := &capabilityHydratingStoreFake{}
		repository.afterHydrate = func() {
			store.record.Attachment.Hydrated = true
			store.record.Attachment.ContentDigest = append([]byte(nil), digest[:]...)
		}
		service, err := newCapabilityService(store, repository, bytes.NewReader(bytes.Repeat([]byte{15}, 32)))
		if err != nil {
			t.Fatal(err)
		}
		handle, err := service.Issue(context.Background(), account, logical, "message-50", remote)
		if err != nil {
			t.Fatal(err)
		}
		opened, err := service.Open(context.Background(), account, handle)
		if err != nil || !opened.Attachment.Hydrated || !bytes.Equal(opened.Attachment.ContentDigest, digest[:]) || repository.hydrateCalls != 1 || repository.openCalls != 1 {
			t.Fatalf("Open(remote) = %#v, %v; hydrate/open=%d/%d; want refreshed hydrated metadata", opened, err, repository.hydrateCalls, repository.openCalls)
		}
		if data, err := io.ReadAll(opened.Reader); err != nil || string(data) != "abc" {
			t.Fatalf("ReadAll(remote) = %q, %v", data, err)
		}
	})

	for _, fixture := range []struct {
		name string
		info AttachmentInfo
		err  error
	}{
		{name: "not available", info: newAttachmentInfo(AttachmentRemote, 3, false)},
		{name: "unverified digest", info: newAttachmentInfo(AttachmentAvailable, 3, false)},
		{name: "declared size mismatch", info: newAttachmentInfo(AttachmentAvailable, 4, true)},
		{name: "hydrate unavailable", err: ErrUnavailable},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			digest := sha256.Sum256([]byte("abc"))
			repository := &capabilityRepositoryFake{reader: &capabilityReader{Reader: bytes.NewReader([]byte("abc")), size: 3, digest: digest, complete: true}, hydrateInfo: fixture.info, hydrateErr: fixture.err}
			service, err := newCapabilityService(&capabilityStoreFake{}, repository, bytes.NewReader(bytes.Repeat([]byte{16}, 32)))
			if err != nil {
				t.Fatal(err)
			}
			handle, err := service.Issue(context.Background(), account, logical, mail.MessageID("message-50-"+fixture.name), remote)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := service.Open(context.Background(), account, handle); err == nil || repository.hydrateCalls != 1 || repository.openCalls != 0 {
				t.Fatalf("Open(%s) = %v; hydrate/open=%d/%d; want closed failure before Open", fixture.name, err, repository.hydrateCalls, repository.openCalls)
			}
		})
	}
}

// Hydration changes projection digest metadata after the first resolve. The
// opaque capability remains usable across that normal remote-to-hydrated
// transition without a mandatory intervening reissue.
func TestCapabilityOpenRetriesAcrossHydrationDescriptorTransition(t *testing.T) {
	account := capabilityAccount(t, "00000000-0000-4000-8000-000000000051")
	logical := capabilityMailbox(t, 51)
	remote := mail.Attachment{PartID: "1", Filename: "retry.txt", MIME: "text/plain", Size: 3, Disposition: mail.DispositionAttachment}
	digest := sha256.Sum256([]byte("abc"))
	hydrated := remote
	hydrated.Hydrated, hydrated.ContentDigest = true, digest[:]
	store := &capabilityHydratingStoreFake{}
	repository := &capabilityRepositoryFake{reader: &capabilityReader{Reader: bytes.NewReader([]byte("abc")), size: 3, digest: digest, complete: true}}
	repository.afterHydrate = func() { store.record.Attachment = copyCapabilityAttachment(hydrated) }
	service, err := newCapabilityService(store, repository, bytes.NewReader(bytes.Repeat([]byte{17}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	handle, err := service.Issue(context.Background(), account, logical, "message-51", remote)
	if err != nil {
		t.Fatal(err)
	}
	first, err := service.Open(context.Background(), account, handle)
	if err != nil || !first.Attachment.Hydrated || !bytes.Equal(first.Attachment.ContentDigest, digest[:]) {
		t.Fatalf("first Open() = %#v, %v; want the refreshed hydrated descriptor", first, err)
	}
	if err := first.Reader.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := service.Open(context.Background(), account, handle)
	if err != nil || !second.Attachment.Hydrated || !bytes.Equal(second.Attachment.ContentDigest, digest[:]) || repository.openCalls != 2 {
		t.Fatalf("retry Open() = %#v, %v; opens=%d; want same usable handle with current hydrated descriptor", second, err, repository.openCalls)
	}
	if err := second.Reader.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestCapabilityOpenRejectsPostHydrateDescriptorMutation(t *testing.T) {
	account := capabilityAccount(t, "00000000-0000-4000-8000-000000000062")
	logical := capabilityMailbox(t, 62)
	remote := mail.Attachment{PartID: "2.2", Filename: "inline.png", MIME: "image/png", Size: 3, Disposition: mail.DispositionInline}
	digest := sha256.Sum256([]byte("abc"))
	otherAccount := capabilityAccount(t, "00000000-0000-4000-8000-000000000063")
	otherLogical := capabilityMailbox(t, 63)
	for _, fixture := range []struct {
		name   string
		mutate func(*CapabilityRecord)
	}{
		{name: "account", mutate: func(value *CapabilityRecord) { value.AccountID = otherAccount }},
		{name: "logical mailbox", mutate: func(value *CapabilityRecord) { value.LogicalMailboxID = otherLogical }},
		{name: "message", mutate: func(value *CapabilityRecord) { value.MessageID = "message-63" }},
		{name: "part", mutate: func(value *CapabilityRecord) { value.PartID, value.Attachment.PartID = "2.3", "2.3" }},
		{name: "handle", mutate: func(value *CapabilityRecord) {
			value.Handle = base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{64}, 32))
		}},
		{name: "metadata", mutate: func(value *CapabilityRecord) { value.Attachment.Filename = "other.png" }},
		{name: "unverified digest", mutate: func(value *CapabilityRecord) { value.Attachment.Hydrated, value.Attachment.ContentDigest = false, nil }},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			store := &capabilityRefreshMutationStoreFake{mutate: fixture.mutate}
			repository := &capabilityRepositoryFake{reader: &capabilityReader{Reader: bytes.NewReader([]byte("abc")), size: 3, digest: digest, complete: true}}
			service, err := newCapabilityService(store, repository, bytes.NewReader(bytes.Repeat([]byte{22}, 32)))
			if err != nil {
				t.Fatal(err)
			}
			handle, err := service.Issue(context.Background(), account, logical, "message-62", remote)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := service.Open(context.Background(), account, handle); !errors.Is(err, ErrConflict) || repository.openCalls != 0 {
				t.Fatalf("Open(%s) = %v opens=%d; want post-hydrate conflict before reader open", fixture.name, err, repository.openCalls)
			}
		})
	}
}

type capabilityStoreFake struct{ records map[string]CapabilityRecord }

func (store *capabilityStoreFake) IssueCapability(_ context.Context, candidate CapabilityRecord) (CapabilityRecord, error) {
	if store.records == nil {
		store.records = make(map[string]CapabilityRecord)
	}
	key := candidate.AccountID.String() + "/" + string(candidate.LogicalMailboxID.Bytes()) + "/" + string(candidate.MessageID) + "/" + candidate.PartID
	if existing, ok := store.records[key]; ok {
		if !existing.SameDescriptor(candidate) {
			return CapabilityRecord{}, ErrConflict
		}
		return existing, nil
	}
	store.records[key] = candidate
	return candidate, nil
}

func (store *capabilityStoreFake) ResolveCapability(_ context.Context, account identity.AccountID, handle string) (CapabilityRecord, error) {
	for _, candidate := range store.records {
		if candidate.AccountID == account && candidate.Handle == handle {
			return candidate, nil
		}
	}
	return CapabilityRecord{}, ErrNotFound
}

// This narrow fake models the PostgreSQL owner's already-validated current
// projection refresh. The generic fake above intentionally continues to fail
// stale/mismatched descriptors closed.
type capabilityRefreshingStoreFake struct{ record CapabilityRecord }

func (store *capabilityRefreshingStoreFake) IssueCapability(_ context.Context, candidate CapabilityRecord) (CapabilityRecord, error) {
	if store.record.Handle == "" {
		store.record = candidate
		return candidate, nil
	}
	if store.record.AccountID != candidate.AccountID || store.record.LogicalMailboxID != candidate.LogicalMailboxID || store.record.MessageID != candidate.MessageID || store.record.PartID != candidate.PartID {
		return CapabilityRecord{}, ErrConflict
	}
	candidate.Handle = store.record.Handle
	store.record = candidate
	return candidate, nil
}

func (store *capabilityRefreshingStoreFake) ResolveCapability(_ context.Context, account identity.AccountID, handle string) (CapabilityRecord, error) {
	if store.record.AccountID == account && store.record.Handle == handle {
		return store.record, nil
	}
	return CapabilityRecord{}, ErrNotFound
}

type capabilityHydratingStoreFake struct{ record CapabilityRecord }

func (store *capabilityHydratingStoreFake) IssueCapability(_ context.Context, candidate CapabilityRecord) (CapabilityRecord, error) {
	if store.record.Handle == "" {
		store.record = candidate
	}
	return store.record, nil
}

func (store *capabilityHydratingStoreFake) ResolveCapability(_ context.Context, account identity.AccountID, handle string) (CapabilityRecord, error) {
	if store.record.AccountID == account && store.record.Handle == handle {
		return store.record, nil
	}
	return CapabilityRecord{}, ErrNotFound
}

type capabilityRefreshMutationStoreFake struct {
	record   CapabilityRecord
	mutate   func(*CapabilityRecord)
	resolves int
}

func (store *capabilityRefreshMutationStoreFake) IssueCapability(_ context.Context, candidate CapabilityRecord) (CapabilityRecord, error) {
	store.record = candidate
	return candidate, nil
}

func (store *capabilityRefreshMutationStoreFake) ResolveCapability(_ context.Context, account identity.AccountID, handle string) (CapabilityRecord, error) {
	if store.record.AccountID != account || store.record.Handle != handle {
		return CapabilityRecord{}, ErrNotFound
	}
	store.resolves++
	result := store.record
	if store.resolves == 2 {
		result.Attachment.Hydrated = true
		result.Attachment.ContentDigest = bytes.Repeat([]byte{23}, sha256.Size)
		store.mutate(&result)
	}
	return result, nil
}

type capabilityRepositoryFake struct {
	reader       *capabilityReader
	finalEOF     *capabilityReaderFinalEOF
	hydrateInfo  AttachmentInfo
	hydrateErr   error
	hydrateCalls int
	openCalls    int
	afterHydrate func()
}

func (repository *capabilityRepositoryFake) Hydrate(_ context.Context, _ AttachmentRef) (AttachmentInfo, error) {
	repository.hydrateCalls++
	if repository.hydrateErr != nil {
		return AttachmentInfo{}, repository.hydrateErr
	}
	if repository.hydrateInfo.State() != "" {
		if repository.afterHydrate != nil {
			repository.afterHydrate()
		}
		return repository.hydrateInfo, nil
	}
	if repository.finalEOF != nil {
		if repository.afterHydrate != nil {
			repository.afterHydrate()
		}
		return newAttachmentInfo(AttachmentAvailable, repository.finalEOF.Size(), true), nil
	}
	if repository.reader != nil {
		if repository.afterHydrate != nil {
			repository.afterHydrate()
		}
		return newAttachmentInfo(AttachmentAvailable, repository.reader.Size(), true), nil
	}
	return newAttachmentInfo(AttachmentAvailable, 0, true), nil
}
func (repository *capabilityRepositoryFake) Open(context.Context, AttachmentRef) (AttachmentReader, error) {
	repository.openCalls++
	if repository.finalEOF != nil {
		return repository.finalEOF, nil
	}
	return repository.reader, nil
}

type capabilityReader struct {
	io.Reader
	size     uint64
	digest   [32]byte
	complete bool
	closed   bool
}

func (reader *capabilityReader) Close() error             { reader.closed = true; return nil }
func (reader *capabilityReader) Size() uint64             { return reader.size }
func (reader *capabilityReader) SHA256() ([32]byte, bool) { return reader.digest, reader.complete }

type capabilityReaderFinalEOF struct {
	data   []byte
	digest [32]byte
	sent   bool
	closed bool
}

func (reader *capabilityReaderFinalEOF) Read(destination []byte) (int, error) {
	if reader.sent {
		return 0, io.EOF
	}
	reader.sent = true
	return copy(destination, reader.data), io.EOF
}
func (reader *capabilityReaderFinalEOF) Close() error             { reader.closed = true; return nil }
func (*capabilityReaderFinalEOF) Size() uint64                    { return 3 }
func (reader *capabilityReaderFinalEOF) SHA256() ([32]byte, bool) { return reader.digest, true }

func capabilityAccount(t *testing.T, value string) identity.AccountID {
	t.Helper()
	account, err := identity.ParseAccountID(value)
	if err != nil {
		t.Fatal(err)
	}
	return account
}

func capabilityMailbox(t *testing.T, fill byte) identity.LogicalMailboxID {
	t.Helper()
	raw := bytes.Repeat([]byte{fill}, 32)
	mailbox, err := identity.NewLogicalMailboxID(raw)
	if err != nil {
		t.Fatal(err)
	}
	return mailbox
}

var _ CapabilityStore = (*capabilityStoreFake)(nil)
var _ CapabilityStore = (*capabilityRefreshingStoreFake)(nil)
var _ CapabilityStore = (*capabilityHydratingStoreFake)(nil)
var _ AttachmentRepository = (*capabilityRepositoryFake)(nil)
