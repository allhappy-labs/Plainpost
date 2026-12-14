package snooze

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func ensurer(folders *fakeFolders, session *fakeCreatorSession, syncs bool) (*FolderEnsurer, *fakeRuntime) {
	runtime := &fakeRuntime{}
	return &FolderEnsurer{
		Folders: folders, Lane: laneFor(session), Runtime: runtime,
		SyncsNewFolders: func(context.Context, identity.AccountID, identity.LogicalMailboxID) (bool, error) {
			return syncs, nil
		},
		Poll: time.Millisecond, Timeout: 50 * time.Millisecond,
	}, runtime
}

func TestFolderEnsurerCreatesRegistersAndWaitsForSync(t *testing.T) {
	folders := &fakeFolders{syncAfterChecks: 3}
	session := &fakeCreatorSession{name: "INBOX.Plainpost.Snoozed"}
	subject, runtime := ensurer(folders, session, true)
	path, err := subject.Ensure(context.Background(), account(), testLogical)
	if err != nil || path != "INBOX.Plainpost.Snoozed" || session.created != 1 || len(folders.registered) != 1 || runtime.reconfigured != 1 {
		t.Fatalf("Ensure = %q, %v (created=%d registered=%v reconfigured=%d)", path, err, session.created, folders.registered, runtime.reconfigured)
	}
	if path, err := subject.Ensure(context.Background(), account(), testLogical); err != nil || path != "INBOX.Plainpost.Snoozed" || session.created != 1 || runtime.reconfigured != 1 {
		t.Fatalf("second Ensure = %q, %v", path, err)
	}
}

func TestFolderEnsurerRefusesWhenTheProviderWontCreateIt(t *testing.T) {
	session := &fakeCreatorSession{err: provider.NewError(provider.TagPermission, provider.RetryNever, 0, nil)}
	folders := &fakeFolders{}
	subject, runtime := ensurer(folders, session, true)
	if _, err := subject.Ensure(context.Background(), account(), testLogical); !errors.Is(err, ErrFolderRefused) {
		t.Fatalf("err = %v", err)
	}
	if folders.saved != 0 || len(folders.registered) != 0 || runtime.reconfigured != 0 {
		t.Fatalf("a refused folder was recorded: saved=%d registered=%v reconfigured=%d", folders.saved, folders.registered, runtime.reconfigured)
	}
}

// A sync scope that takes no new folders is refused before anything touches the provider.
func TestFolderEnsurerRefusesAFolderTheProfileWontSync(t *testing.T) {
	folders := &fakeFolders{}
	session := &fakeCreatorSession{name: "Plainpost/Snoozed"}
	subject, runtime := ensurer(folders, session, false)
	if _, err := subject.Ensure(context.Background(), account(), testLogical); !errors.Is(err, ErrFolderNotSynced) || runtime.reconfigured != 0 {
		t.Fatalf("err = %v reconfigured=%d", err, runtime.reconfigured)
	}
	if session.created != 0 || folders.saved != 0 || len(folders.registered) != 0 {
		t.Fatalf("side effects before the refusal: created=%d saved=%d registered=%v", session.created, folders.saved, folders.registered)
	}
}

func TestFolderEnsurerGivesUpWhenSyncNeverArrives(t *testing.T) {
	subject, _ := ensurer(&fakeFolders{}, &fakeCreatorSession{name: "Plainpost/Snoozed"}, true)
	if _, err := subject.Ensure(context.Background(), account(), testLogical); !errors.Is(err, ErrFolderNotReady) {
		t.Fatalf("err = %v", err)
	}
}

// A known folder that hasn't synced is found again (or recreated, if it was deleted on the
// server) through the provider's find-or-create; the recorded path stays.
func TestFolderEnsurerFindsOrRecreatesAKnownFolderUntilItSyncs(t *testing.T) {
	folders := &fakeFolders{path: "Plainpost/Snoozed", found: true, syncAfterChecks: 3}
	session := &fakeCreatorSession{name: "Plainpost/Snoozed"}
	subject, runtime := ensurer(folders, session, true)
	path, err := subject.Ensure(context.Background(), account(), testLogical)
	if err != nil || path != "Plainpost/Snoozed" || session.created != 1 || folders.saved != 0 || folders.replaced != 0 || len(folders.registered) != 1 || runtime.reconfigured != 1 {
		t.Fatalf("Ensure = %q, %v (created=%d saved=%d replaced=%d registered=%v reconfigured=%d)", path, err, session.created, folders.saved, folders.replaced, folders.registered, runtime.reconfigured)
	}
}

// When the provider now has the folder under another name, the record follows it.
func TestFolderEnsurerFollowsAFolderTheProviderNowNamesDifferently(t *testing.T) {
	folders := &fakeFolders{path: "Plainpost.Snoozed", found: true, syncAfterChecks: 3}
	subject, runtime := ensurer(folders, &fakeCreatorSession{name: "INBOX.Plainpost.Snoozed"}, true)
	path, err := subject.Ensure(context.Background(), account(), testLogical)
	if err != nil || path != "INBOX.Plainpost.Snoozed" || folders.replaced != 1 || len(folders.registered) != 1 || folders.registered[0] != "INBOX.Plainpost.Snoozed" || runtime.reconfigured != 1 {
		t.Fatalf("Ensure = %q, %v (replaced=%d registered=%v reconfigured=%d)", path, err, folders.replaced, folders.registered, runtime.reconfigured)
	}
}

// The first recorded folder wins over the one this call found.
func TestFolderEnsurerUsesTheFolderRecordedFirst(t *testing.T) {
	folders := &fakeFolders{syncAfterChecks: 3}
	subject, _ := ensurer(folders, &fakeCreatorSession{name: "Plainpost/Snoozed"}, true)
	subject.Folders = &racingFolders{fakeFolders: folders, winner: "INBOX/Plainpost/Snoozed"}
	path, err := subject.Ensure(context.Background(), account(), testLogical)
	if err != nil || path != "INBOX/Plainpost/Snoozed" || len(folders.registered) != 1 || folders.registered[0] != "INBOX/Plainpost/Snoozed" {
		t.Fatalf("Ensure = %q, %v registered=%v", path, err, folders.registered)
	}
}

// racingFolders records another worker's folder just before this save.
type racingFolders struct {
	*fakeFolders
	winner string
}

func (r *racingFolders) SaveSnoozeFolder(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, path string) (string, error) {
	if !r.found {
		r.path, r.found = r.winner, true
	}
	return r.fakeFolders.SaveSnoozeFolder(ctx, account, logical, path)
}

// The runtime is reconfigured once per folder per process: later passes only wait.
func TestFolderEnsurerReconfiguresOncePerFolder(t *testing.T) {
	folders := &fakeFolders{}
	subject, runtime := ensurer(folders, &fakeCreatorSession{name: "Plainpost/Snoozed"}, true)
	subject.Timeout = 5 * time.Millisecond
	for attempt := range 2 {
		if _, err := subject.Ensure(context.Background(), account(), testLogical); !errors.Is(err, ErrFolderNotReady) {
			t.Fatalf("attempt %d: err = %v", attempt, err)
		}
	}
	if runtime.reconfigured != 1 || len(folders.registered) != 1 || folders.saved != 1 {
		t.Fatalf("reconfigured=%d registered=%v saved=%d; want one registration", runtime.reconfigured, folders.registered, folders.saved)
	}
}

// A failed reconfigure is tried again on the next pass.
func TestFolderEnsurerRetriesAFailedReconfigure(t *testing.T) {
	subject, _ := ensurer(&fakeFolders{}, &fakeCreatorSession{name: "Plainpost/Snoozed"}, true)
	failing := &failingRuntime{failures: 1}
	subject.Runtime = failing
	subject.Timeout = 5 * time.Millisecond
	if _, err := subject.Ensure(context.Background(), account(), testLogical); err == nil || errors.Is(err, ErrFolderNotReady) {
		t.Fatalf("first pass = %v; want the reconfigure failure", err)
	}
	if _, err := subject.Ensure(context.Background(), account(), testLogical); !errors.Is(err, ErrFolderNotReady) || failing.calls != 2 {
		t.Fatalf("second pass = %v calls=%d", err, failing.calls)
	}
}

type failingRuntime struct{ failures, calls int }

func (f *failingRuntime) Reconfigure(context.Context, identity.AccountID) error {
	f.calls++
	if f.calls <= f.failures {
		return errors.New("reconfigure failed")
	}
	return nil
}

// A provider view already at a later epoch (UIDVALIDITY rolled over) is registered.
func TestFolderEnsurerTreatsALaterEpochAsRegistered(t *testing.T) {
	folders := &fakeFolders{path: "Plainpost/Snoozed", found: true, registerErr: mail.ErrStaleEpoch, syncAfterChecks: 2}
	subject, runtime := ensurer(folders, &fakeCreatorSession{name: "Plainpost/Snoozed"}, true)
	if path, err := subject.Ensure(context.Background(), account(), testLogical); err != nil || path != "Plainpost/Snoozed" || runtime.reconfigured != 1 {
		t.Fatalf("Ensure = %q, %v reconfigured=%d", path, err, runtime.reconfigured)
	}
}

// Only the provider's real answers refuse. Trouble that may pass or isn't about the folder
// (a closed or replaced session, a lost connection, sign-in, TLS, a resource limit, a lane
// that never ran) is returned for the caller to retry.
func TestFolderEnsurerReportsTransientTroubleAsIs(t *testing.T) {
	for name, failure := range map[string]error{
		"closed":         provider.NewError(provider.TagClosed, provider.RetryNever, 0, nil),
		"cancelled":      provider.NewError(provider.TagUnavailable, provider.RetryNever, 0, context.Canceled),
		"unavailable":    provider.NewError(provider.TagUnavailable, provider.RetrySafe, 0, nil),
		"authentication": provider.NewError(provider.TagAuthentication, provider.RetryNever, 0, nil),
		"tls":            provider.NewError(provider.TagTLS, provider.RetryNever, 0, nil),
		"resource limit": provider.NewError(provider.TagResourceLimit, provider.RetryNever, 0, nil),
		"protocol":       provider.NewError(provider.TagProtocol, provider.RetryNever, 0, nil),
	} {
		folders := &fakeFolders{}
		subject, _ := ensurer(folders, &fakeCreatorSession{err: failure}, true)
		if _, err := subject.Ensure(context.Background(), account(), testLogical); err == nil || errors.Is(err, ErrFolderRefused) || folders.saved != 0 {
			t.Fatalf("%s: err = %v saved=%d", name, err, folders.saved)
		}
	}
	folders := &fakeFolders{}
	subject, _ := ensurer(folders, &fakeCreatorSession{}, true)
	subject.Lane = func(context.Context, identity.AccountID, identity.LogicalMailboxID, func(provider.ProviderSession) error) error {
		return ingest.ErrMailboxUnavailable
	}
	if _, err := subject.Ensure(context.Background(), account(), testLogical); !errors.Is(err, ingest.ErrMailboxUnavailable) || folders.saved != 0 {
		t.Fatalf("lane never ran: err = %v saved=%d", err, folders.saved)
	}
}

// A session that can't create folders at all, an unsupported answer and an empty name are
// refusals with the reason.
func TestFolderEnsurerRefusesASessionThatCantCreateFolders(t *testing.T) {
	subject, _ := ensurer(&fakeFolders{}, &fakeCreatorSession{}, true)
	subject.Lane = laneFor(plainSession{})
	if _, err := subject.Ensure(context.Background(), account(), testLogical); !errors.Is(err, ErrFolderRefused) {
		t.Fatalf("non-creator: err = %v", err)
	}
	unsupported, _ := ensurer(&fakeFolders{}, &fakeCreatorSession{err: provider.NewError(provider.TagUnsupported, provider.RetryNever, 0, nil)}, true)
	if _, err := unsupported.Ensure(context.Background(), account(), testLogical); !errors.Is(err, ErrFolderRefused) {
		t.Fatalf("unsupported: err = %v", err)
	}
	empty, _ := ensurer(&fakeFolders{}, &fakeCreatorSession{}, true)
	if _, err := empty.Ensure(context.Background(), account(), testLogical); !errors.Is(err, ErrFolderRefused) {
		t.Fatalf("empty name: err = %v", err)
	}
}

type plainSession struct{ provider.ProviderSession }

func TestFolderEnsurerStopsWaitingWhenTheContextEnds(t *testing.T) {
	subject, _ := ensurer(&fakeFolders{}, &fakeCreatorSession{name: "Plainpost/Snoozed"}, true)
	subject.Timeout = time.Hour
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := subject.Ensure(ctx, account(), testLogical); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
}
