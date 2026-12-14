package attachment

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
)

// A regression here would let a scoped client read an attachment of another
// provider account of the same Plainpost account, or would reach the
// provider or blob store before refusing it.
func TestCapabilityOpenScopedRefusesAnotherLogicalMailboxBeforeHydrateOrOpen(t *testing.T) {
	account := capabilityAccount(t, "00000000-0000-4000-8000-000000000061")
	owner, other := capabilityMailbox(t, 61), capabilityMailbox(t, 62)
	digest := sha256.Sum256([]byte("abc"))
	store := &capabilityStoreFake{}
	repository := &capabilityRepositoryFake{reader: &capabilityReader{Reader: bytes.NewReader([]byte("abc")), size: 3, digest: digest, complete: true}}
	service, err := newCapabilityService(store, repository, bytes.NewReader(bytes.Repeat([]byte{61}, 128)))
	if err != nil {
		t.Fatal(err)
	}
	handle, err := service.Issue(context.Background(), account, owner, "message-61", capabilityScopedDescriptor(digest))
	if err != nil {
		t.Fatal(err)
	}

	for name, open := range map[string]func() (OpenedCapability, error){
		"other logical mailbox": func() (OpenedCapability, error) {
			return service.OpenScoped(context.Background(), account, other, handle)
		},
		"unknown handle": func() (OpenedCapability, error) {
			return service.OpenScoped(context.Background(), account, owner, capabilityScopedUnknownHandle())
		},
	} {
		if opened, err := open(); !errors.Is(err, ErrNotFound) || opened.Reader != nil {
			t.Fatalf("OpenScoped(%s) = %#v, %v; want indistinguishable not found", name, opened, err)
		}
	}
	if repository.hydrateCalls != 0 || repository.openCalls != 0 {
		t.Fatalf("refused scoped opens reached the repository: hydrate=%d open=%d", repository.hydrateCalls, repository.openCalls)
	}

	opened, err := service.OpenScoped(context.Background(), account, owner, handle)
	if err != nil || opened.Reader == nil || opened.Attachment.Filename != "report.txt" {
		t.Fatalf("OpenScoped(owner) = %#v, %v", opened, err)
	}
	data, readErr := io.ReadAll(opened.Reader)
	if readErr != nil || string(data) != "abc" || opened.Reader.Close() != nil {
		t.Fatalf("scoped reader = %q, %v", data, readErr)
	}
	if repository.hydrateCalls != 1 || repository.openCalls != 1 {
		t.Fatalf("owner scoped open repository calls: hydrate=%d open=%d", repository.hydrateCalls, repository.openCalls)
	}
	// The unscoped open is unchanged.
	if legacy, err := service.Open(context.Background(), account, handle); err != nil || legacy.Reader == nil {
		t.Fatalf("Open(unscoped) = %#v, %v", legacy, err)
	} else {
		_ = legacy.Reader.Close()
	}
}

func capabilityScopedDescriptor(digest [32]byte) mail.Attachment {
	return mail.Attachment{PartID: "1.2", Filename: "report.txt", MIME: "text/plain", Size: 3, Hydrated: true, ContentDigest: digest[:], Disposition: mail.DispositionAttachment}
}

func capabilityScopedUnknownHandle() string {
	return base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{99}, 32))
}
