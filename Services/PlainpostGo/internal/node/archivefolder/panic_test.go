package archivefolder

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/safego"
)

type panicCreator struct {
	provider.ProviderSession
	calls int
}

func (p *panicCreator) CreateMailbox(context.Context, []string) (string, error) {
	p.calls++
	panic("create reply bug")
}

// A CREATE that panics is trouble worth retrying, until the account's setups panicked
// safego.DefaultStrikes times in a row: then a refusal, remembered like any other, so a
// poison account is asked at most once per refusalMemory.
func TestEnsureRefusesAnAccountWhoseSetupKeepsPanicking(t *testing.T) {
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	session := &panicCreator{}
	subject := &Ensurer{Store: &fakeStore{creatable: true}, Lane: laneFor(session), Runtime: &fakeRuntime{}, Now: func() time.Time { return now }}
	for try := 1; try < safego.DefaultStrikes; try++ {
		if err := subject.Ensure(context.Background(), testAccount, testLogical); !safego.IsPanic(err) {
			t.Fatalf("try %d: Ensure = %v, want the panic as a failure", try, err)
		}
	}
	if err := subject.Ensure(context.Background(), testAccount, testLogical); !errors.Is(err, ErrRefused) {
		t.Fatalf("Ensure = %v, want ErrRefused after %d panics", err, safego.DefaultStrikes)
	}
	if err := subject.Ensure(context.Background(), testAccount, testLogical); !errors.Is(err, ErrRefused) || session.calls != safego.DefaultStrikes {
		t.Fatalf("while refused: %v, creates %d", err, session.calls)
	}
	now = now.Add(refusalMemory)
	if err := subject.Ensure(context.Background(), testAccount, testLogical); !errors.Is(err, ErrRefused) || session.calls != safego.DefaultStrikes+1 {
		t.Fatalf("after the refusal expired: %v, creates %d", err, session.calls)
	}
}

// Begin's background setup survives a panic too.
func TestBeginSurvivesAPanickingSetup(t *testing.T) {
	before := safego.Count(safego.ArchiveFolder)
	subject := &Ensurer{Store: &fakeStore{creatable: true}, Lane: laneFor(&panicCreator{}), Runtime: &fakeRuntime{}}
	if err := subject.Begin(context.Background(), testAccount, testLogical); !errors.Is(err, ErrPending) {
		t.Fatalf("Begin = %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		subject.mu.Lock()
		running := subject.running[key{testAccount, testLogical}]
		subject.mu.Unlock()
		if !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the background setup never ended")
		}
		time.Sleep(time.Millisecond)
	}
	if safego.Count(safego.ArchiveFolder) == before {
		t.Fatal("the panic was not counted")
	}
}
