package archivefolder

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type fakeStore struct {
	mu          sync.Mutex
	creatable   bool
	registerErr error
	registered  []string
	hasArchive  bool // an active mailbox already has the archive role
}

func (s *fakeStore) ArchiveFolderCreatable(context.Context, identity.AccountID, identity.LogicalMailboxID) (bool, error) {
	return s.creatable, nil
}

func (s *fakeStore) ArchiveMailboxRegistered(context.Context, identity.AccountID, identity.LogicalMailboxID) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hasArchive, nil
}

func (s *fakeStore) RegisterArchiveMailbox(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.registered = append(s.registered, path)
	if s.registerErr == nil {
		s.hasArchive = true
	}
	return s.registerErr
}

func (s *fakeStore) registrations() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.registered...)
}

type fakeSession struct {
	provider.ProviderSession
	mu       sync.Mutex
	name     string
	err      error
	segments [][]string
}

func (f *fakeSession) CreateMailbox(_ context.Context, segments []string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.segments = append(f.segments, segments)
	return f.name, f.err
}

func (f *fakeSession) creates() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.segments)
}

type fakeRuntime struct {
	mu           sync.Mutex
	reconfigured int
	err          error
}

func (f *fakeRuntime) Reconfigure(context.Context, identity.AccountID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reconfigured++
	return f.err
}

func (f *fakeRuntime) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reconfigured
}

func laneFor(session provider.ProviderSession) ingest.MailboxLane {
	return func(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, fn func(provider.ProviderSession) error) error {
		return fn(session)
	}
}

var (
	testAccount = identity.AccountID{1}
	testLogical = func() identity.LogicalMailboxID {
		logical, err := identity.NewLogicalMailboxID([]byte("01234567890123456789012345678901"))
		if err != nil {
			panic(err)
		}
		return logical
	}()
)

func TestEnsureCreatesRegistersAndReconfigures(t *testing.T) {
	store := &fakeStore{creatable: true}
	session := &fakeSession{name: "Archive"}
	runtime := &fakeRuntime{}
	subject := &Ensurer{Store: store, Lane: laneFor(session), Runtime: runtime}
	if err := subject.Ensure(context.Background(), testAccount, testLogical); err != nil {
		t.Fatalf("Ensure = %v", err)
	}
	if len(session.segments) != 1 || len(session.segments[0]) != 1 || session.segments[0][0] != "Archive" {
		t.Fatalf("CreateMailbox segments = %v", session.segments)
	}
	if len(store.registered) != 1 || store.registered[0] != "Archive" || runtime.reconfigured != 1 {
		t.Fatalf("registered %v, reconfigured %d", store.registered, runtime.reconfigured)
	}
}

// Gmail (and a sync scope that takes no new folders) is refused before the provider is asked.
func TestEnsureNeverCreatesWhereTheAccountTakesNoFolder(t *testing.T) {
	session := &fakeSession{name: "Archive"}
	runtime := &fakeRuntime{}
	subject := &Ensurer{Store: &fakeStore{creatable: false}, Lane: laneFor(session), Runtime: runtime}
	if err := subject.Ensure(context.Background(), testAccount, testLogical); !errors.Is(err, ErrRefused) {
		t.Fatalf("Ensure = %v, want ErrRefused", err)
	}
	if session.creates() != 0 || runtime.reconfigured != 0 {
		t.Fatalf("created %d, reconfigured %d", session.creates(), runtime.reconfigured)
	}
}

// A refused CREATE keeps today's outcome and is not tried again for the next message.
func TestEnsureRemembersARefusedCreate(t *testing.T) {
	now := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{creatable: true}
	session := &fakeSession{err: provider.NewError(provider.TagPermission, provider.RetryNever, 0, nil)}
	runtime := &fakeRuntime{}
	subject := &Ensurer{Store: store, Lane: laneFor(session), Runtime: runtime, Now: func() time.Time { return now }}
	for range 3 {
		if err := subject.Ensure(context.Background(), testAccount, testLogical); !errors.Is(err, ErrRefused) {
			t.Fatalf("Ensure = %v, want ErrRefused", err)
		}
	}
	if err := subject.Begin(context.Background(), testAccount, testLogical); !errors.Is(err, ErrRefused) {
		t.Fatalf("Begin = %v, want ErrRefused", err)
	}
	if session.creates() != 1 || len(store.registered) != 0 || runtime.reconfigured != 0 {
		t.Fatalf("created %d, registered %v, reconfigured %d", session.creates(), store.registered, runtime.reconfigured)
	}
	now = now.Add(refusalMemory)
	_ = subject.Ensure(context.Background(), testAccount, testLogical)
	if session.creates() != 2 {
		t.Fatalf("after the refusal expired: created %d, want 2", session.creates())
	}
}

// An archive role the repository won't give (another mailbox holds it) is a refusal.
func TestEnsureTreatsARoleConflictAsARefusal(t *testing.T) {
	store := &fakeStore{creatable: true, registerErr: mail.ErrConflict}
	runtime := &fakeRuntime{}
	subject := &Ensurer{Store: store, Lane: laneFor(&fakeSession{name: "Archive"}), Runtime: runtime}
	if err := subject.Ensure(context.Background(), testAccount, testLogical); !errors.Is(err, ErrRefused) || runtime.reconfigured != 0 {
		t.Fatalf("Ensure = %v, reconfigured %d", err, runtime.reconfigured)
	}
}

// A lane that never ran is trouble worth retrying, not a refusal.
func TestEnsurePassesAnUnavailableLaneThrough(t *testing.T) {
	subject := &Ensurer{Store: &fakeStore{creatable: true}, Runtime: &fakeRuntime{},
		Lane: func(context.Context, identity.AccountID, identity.LogicalMailboxID, func(provider.ProviderSession) error) error {
			return ingest.ErrMailboxUnavailable
		}}
	if err := subject.Ensure(context.Background(), testAccount, testLogical); !errors.Is(err, ingest.ErrMailboxUnavailable) {
		t.Fatalf("Ensure = %v", err)
	}
	if err := subject.Ensure(context.Background(), testAccount, testLogical); !errors.Is(err, ingest.ErrMailboxUnavailable) {
		t.Fatalf("second Ensure = %v (not remembered as a refusal)", err)
	}
}

// A registered folder that is still syncing is neither created nor reconfigured again.
func TestEnsureDoesNotRepeatCreateOrReconfigureOnceRegistered(t *testing.T) {
	store := &fakeStore{creatable: true}
	session := &fakeSession{name: "Archive"}
	runtime := &fakeRuntime{}
	subject := &Ensurer{Store: store, Lane: laneFor(session), Runtime: runtime}
	for range 3 {
		if err := subject.Ensure(context.Background(), testAccount, testLogical); err != nil {
			t.Fatalf("Ensure = %v", err)
		}
	}
	if session.creates() != 1 || len(store.registrations()) != 1 || runtime.count() != 1 {
		t.Fatalf("created %d, registered %v, reconfigured %d", session.creates(), store.registrations(), runtime.count())
	}

	// A folder registered earlier (another process) is only reconfigured, once.
	known := &fakeStore{creatable: true, hasArchive: true}
	knownSession, knownRuntime := &fakeSession{name: "Archive"}, &fakeRuntime{}
	subject = &Ensurer{Store: known, Lane: laneFor(knownSession), Runtime: knownRuntime}
	_ = subject.Ensure(context.Background(), testAccount, testLogical)
	_ = subject.Ensure(context.Background(), testAccount, testLogical)
	if knownSession.creates() != 0 || len(known.registrations()) != 0 || knownRuntime.count() != 1 {
		t.Fatalf("known: created %d, registered %v, reconfigured %d", knownSession.creates(), known.registrations(), knownRuntime.count())
	}
}

// A reconfiguration that keeps failing is tried maxReconfigures times, then refused.
func TestEnsureCapsFailedReconfigurations(t *testing.T) {
	store := &fakeStore{creatable: true}
	session := &fakeSession{name: "Archive"}
	runtime := &fakeRuntime{err: errors.New("runtime stopping")}
	subject := &Ensurer{Store: store, Lane: laneFor(session), Runtime: runtime}
	for attempt := range maxReconfigures {
		if err := subject.Ensure(context.Background(), testAccount, testLogical); err == nil || errors.Is(err, ErrRefused) {
			t.Fatalf("attempt %d = %v, want the reconfiguration's error", attempt, err)
		}
	}
	if err := subject.Ensure(context.Background(), testAccount, testLogical); !errors.Is(err, ErrRefused) {
		t.Fatalf("after %d failures = %v, want ErrRefused", maxReconfigures, err)
	}
	if session.creates() != 1 || runtime.count() != maxReconfigures {
		t.Fatalf("created %d, reconfigured %d", session.creates(), runtime.count())
	}
}

// Begin refuses a Gmail account (or a scope that takes no new folders) at once, with
// nothing started.
func TestBeginRefusesANonCreatableAccountAtOnce(t *testing.T) {
	session, runtime := &fakeSession{name: "Archive"}, &fakeRuntime{}
	subject := &Ensurer{Store: &fakeStore{creatable: false}, Lane: laneFor(session), Runtime: runtime}
	if err := subject.Begin(context.Background(), testAccount, testLogical); !errors.Is(err, ErrRefused) {
		t.Fatalf("Begin = %v, want ErrRefused", err)
	}
	subject.mu.Lock()
	running := len(subject.running)
	subject.mu.Unlock()
	if running != 0 || session.creates() != 0 || runtime.count() != 0 {
		t.Fatalf("running %d, created %d, reconfigured %d", running, session.creates(), runtime.count())
	}
}

// Begin answers at once and sets the folder up in the background, once; later calls
// while the folder syncs answer pending without creating or reconfiguring again.
func TestBeginSetsUpInTheBackgroundOnce(t *testing.T) {
	store := &fakeStore{creatable: true}
	session := &fakeSession{name: "INBOX.Archive"}
	runtime := &fakeRuntime{}
	subject := &Ensurer{Store: store, Lane: laneFor(session), Runtime: runtime}
	waitIdle := func() {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for {
			subject.mu.Lock()
			running := subject.running[key{testAccount, testLogical}]
			subject.mu.Unlock()
			if !running {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("the background setup never finished")
			}
			time.Sleep(time.Millisecond)
		}
	}
	if err := subject.Begin(context.Background(), testAccount, testLogical); !errors.Is(err, ErrPending) {
		t.Fatalf("Begin = %v, want ErrPending", err)
	}
	waitIdle()
	if err := subject.Begin(context.Background(), testAccount, testLogical); !errors.Is(err, ErrPending) {
		t.Fatalf("Begin while syncing = %v, want ErrPending", err)
	}
	waitIdle()
	if session.creates() != 1 || len(store.registrations()) != 1 || store.registrations()[0] != "INBOX.Archive" || runtime.count() != 1 {
		t.Fatalf("created %d, registered %v, reconfigured %d", session.creates(), store.registrations(), runtime.count())
	}
}
