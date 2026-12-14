package lifecycle

import (
	"context"
	"errors"
	"testing"
)

func TestRestoreGateAllowsReadyOnlyWhenCentralHasNoDeletionDirective(t *testing.T) {
	journal := &memoryJournal{}
	managed := &managedDataStub{}
	central := &centralStub{found: false}
	gate, err := NewRestoreGate(journal, managed, central)
	if err != nil {
		t.Fatal(err)
	}
	if err := gate.CheckBeforeReady(context.Background(), fixtureCapability()); err != nil {
		t.Fatalf("ready check: %v", err)
	}
	if managed.stopCalls != 0 || managed.purgeCalls != 0 || central.ackCalls != 0 {
		t.Fatalf("unexpected cleanup calls stop/purge/ack=%d/%d/%d", managed.stopCalls, managed.purgeCalls, central.ackCalls)
	}
}

func TestRestoreGateResumesPendingErasureAndNeverServesRestoredData(t *testing.T) {
	journal := &memoryJournal{}
	managed := &managedDataStub{purgeDigest: [32]byte{9}}
	central := &centralStub{found: true, directive: Directive{Generation: 4, Status: StatusPending}}
	gate, err := NewRestoreGate(journal, managed, central)
	if err != nil {
		t.Fatal(err)
	}
	central.failAck = true
	if err := gate.CheckBeforeReady(context.Background(), fixtureCapability()); !errors.Is(err, ErrErasurePending) {
		t.Fatalf("first check = %v, want pending", err)
	}
	if managed.stopCalls != 1 || managed.purgeCalls != 1 || central.ackCalls != 1 {
		t.Fatalf("first cleanup calls stop/purge/ack=%d/%d/%d", managed.stopCalls, managed.purgeCalls, central.ackCalls)
	}
	checkpoint, _ := journal.Load()
	if checkpoint == nil || checkpoint.Phase != PhasePurged || checkpoint.ResultDigest == [32]byte{} {
		t.Fatalf("checkpoint after ambiguous ack = %#v", checkpoint)
	}

	central.failAck = false
	if err := gate.CheckBeforeReady(context.Background(), fixtureCapability()); !errors.Is(err, ErrErased) {
		t.Fatalf("resumed check = %v, want erased", err)
	}
	if managed.stopCalls != 2 || managed.purgeCalls != 1 || central.ackCalls != 2 {
		t.Fatalf("resumed cleanup re-fence/purge/ack=%d/%d/%d", managed.stopCalls, managed.purgeCalls, central.ackCalls)
	}
	checkpoint, _ = journal.Load()
	if checkpoint == nil || checkpoint.Phase != PhaseAcknowledged {
		t.Fatalf("final checkpoint = %#v", checkpoint)
	}

	// A restored snapshot cannot make the node ready after the local receipt is
	// acknowledged, even if central is temporarily unreachable or says absent.
	central.found = false
	if err := gate.CheckBeforeReady(context.Background(), fixtureCapability()); !errors.Is(err, ErrErased) {
		t.Fatalf("restored node check = %v, want erased", err)
	}
}

func TestRestoreGateRefencesEveryNonterminalCheckpointBeforeContinuation(t *testing.T) {
	capability := fixtureCapability()
	for _, phase := range []Phase{PhaseStopped, PhasePurged} {
		t.Run(string(phase), func(t *testing.T) {
			var result [32]byte
			if phase == PhasePurged {
				result = [32]byte{9}
			}
			checkpoint := authenticateCheckpoint(capability, Checkpoint{Version: 1, TargetHandle: capability.TargetHandle, Generation: capability.Generation, Phase: phase, ResultDigest: result})
			journal := &memoryJournal{checkpoint: &checkpoint}
			managed := &managedDataStub{purgeDigest: [32]byte{4}}
			central := &centralStub{found: false}
			gate, _ := NewRestoreGate(journal, managed, central)
			if err := gate.CheckBeforeReady(context.Background(), capability); !errors.Is(err, ErrErasurePending) {
				t.Fatalf("check = %v, want pending", err)
			}
			if managed.stopCalls != 1 || managed.purgeCalls != 0 {
				t.Fatalf("restart fence/purge = %d/%d, want 1/0", managed.stopCalls, managed.purgeCalls)
			}
		})
	}
}

func TestRestoreGateRejectsConflictingGenerationWithoutTouchingManagedData(t *testing.T) {
	capability := fixtureCapability()
	older := capability
	older.Generation = 3
	checkpoint := authenticateCheckpoint(older, Checkpoint{Version: 1, TargetHandle: capability.TargetHandle, Generation: 3, Phase: PhasePurged, ResultDigest: [32]byte{7}})
	journal := &memoryJournal{checkpoint: &checkpoint}
	managed := &managedDataStub{}
	central := &centralStub{found: true, directive: Directive{Generation: 4, Status: StatusPending}}
	gate, _ := NewRestoreGate(journal, managed, central)
	if err := gate.CheckBeforeReady(context.Background(), capability); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflicting generation = %v", err)
	}
	if managed.stopCalls != 0 || managed.purgeCalls != 0 {
		t.Fatal("conflict touched managed data")
	}
}

func TestRestoreGatePersistsInnerAcknowledgementOnlyAfterCentralAccepts(t *testing.T) {
	journal := &memoryJournal{}
	managed := &acknowledgingManagedStub{managedDataStub: managedDataStub{purgeDigest: [32]byte{6}}}
	central := &centralStub{found: true, directive: Directive{Generation: 4, Status: StatusPending}}
	gate, err := NewRestoreGate(journal, managed, central)
	if err != nil {
		t.Fatal(err)
	}
	if err := gate.CheckBeforeReady(context.Background(), fixtureCapability()); !errors.Is(err, ErrErased) {
		t.Fatalf("check = %v, want erased", err)
	}
	if central.ackCalls != 1 || managed.ackCalls != 1 {
		t.Fatalf("central/inner acknowledgement calls = %d/%d, want 1/1", central.ackCalls, managed.ackCalls)
	}
	if managed.outer != cleanupResultDigest(fixtureCapability(), managed.purgeDigest) {
		t.Fatal("inner acknowledgement did not receive exact outer result")
	}
}

func TestRestoreGateNeverAcknowledgesAnOperatorActionObligation(t *testing.T) {
	journal := &memoryJournal{}
	managed := &obligationManagedStub{managedDataStub: managedDataStub{purgeDigest: [32]byte{5}}}
	central := &centralStub{found: true, directive: Directive{Generation: 4, Status: StatusPending}}
	gate, err := NewRestoreGate(journal, managed, central)
	if err != nil {
		t.Fatal(err)
	}
	if err := gate.CheckBeforeReady(context.Background(), fixtureCapability()); !errors.Is(err, ErrErasurePending) {
		t.Fatalf("check = %v, want pending", err)
	}
	if central.ackCalls != 0 {
		t.Fatalf("central acknowledgement calls = %d, want zero", central.ackCalls)
	}
	checkpoint, _ := journal.Load()
	if checkpoint == nil || checkpoint.Phase != PhasePurged {
		t.Fatalf("checkpoint = %#v, want purged", checkpoint)
	}
}

func TestRestoreGateFinalizesOnlyAfterOuterAcknowledgementAndRetriesAfterCrash(t *testing.T) {
	journal := &memoryJournal{}
	managed := &finalizingManagedStub{managedDataStub: managedDataStub{purgeDigest: [32]byte{3}}, journal: journal}
	central := &centralStub{found: true, directive: Directive{Generation: 4, Status: StatusPending}}
	gate, err := NewRestoreGate(journal, managed, central)
	if err != nil {
		t.Fatal(err)
	}
	managed.failFinalize = true
	if err := gate.CheckBeforeReady(context.Background(), fixtureCapability()); !errors.Is(err, ErrErasurePending) {
		t.Fatalf("first check = %v, want pending", err)
	}
	if managed.finalizeCalls != 1 || managed.observedPhase != PhaseAcknowledged {
		t.Fatalf("finalizer calls/phase = %d/%q, want 1/acknowledged", managed.finalizeCalls, managed.observedPhase)
	}
	if central.ackCalls != 1 {
		t.Fatalf("central acknowledgement calls = %d, want one", central.ackCalls)
	}
	managed.failFinalize = false
	if err := gate.CheckBeforeReady(context.Background(), fixtureCapability()); !errors.Is(err, ErrErased) {
		t.Fatalf("replayed check = %v, want erased", err)
	}
	if managed.finalizeCalls != 2 || central.ackCalls != 1 {
		t.Fatalf("retry finalizer/central calls = %d/%d, want 2/1", managed.finalizeCalls, central.ackCalls)
	}
}

func TestRestoreGateReplaysAfterOuterPurgedSaveFailure(t *testing.T) {
	journal := &memoryJournal{failAt: 3}
	managed := &managedDataStub{purgeDigest: [32]byte{9}}
	central := &centralStub{found: true, directive: Directive{Generation: 4, Status: StatusPending}}
	gate, _ := NewRestoreGate(journal, managed, central)
	if err := gate.CheckBeforeReady(context.Background(), fixtureCapability()); !errors.Is(err, ErrErasurePending) {
		t.Fatalf("failed outer save = %v", err)
	}
	if checkpoint, _ := journal.Load(); checkpoint == nil || checkpoint.Phase != PhaseStopped {
		t.Fatalf("checkpoint phase after failed save")
	}
	restarted, _ := NewRestoreGate(journal, managed, central)
	if err := restarted.CheckBeforeReady(context.Background(), fixtureCapability()); !errors.Is(err, ErrErased) {
		t.Fatalf("restart = %v", err)
	}
	if managed.stopCalls != 2 || managed.purgeCalls != 2 {
		t.Fatalf("restart stop/purge=%d/%d", managed.stopCalls, managed.purgeCalls)
	}
}

func fixtureCapability() Capability {
	return Capability{TargetHandle: [32]byte{1}, Credential: [32]byte{2}, Generation: 4}
}

type memoryJournal struct {
	checkpoint    *Checkpoint
	failSave      bool
	saves, failAt int
}

func (journal *memoryJournal) Load() (*Checkpoint, error) {
	if journal.checkpoint == nil {
		return nil, nil
	}
	copy := *journal.checkpoint
	return &copy, nil
}
func (journal *memoryJournal) Save(checkpoint Checkpoint) error {
	journal.saves++
	if journal.failSave || journal.failAt == journal.saves {
		journal.failSave = false
		return errors.New("outer checkpoint failpoint")
	}
	journal.checkpoint = &checkpoint
	return nil
}

type managedDataStub struct {
	stopCalls, purgeCalls int
	purgeDigest           [32]byte
}

type acknowledgingManagedStub struct {
	managedDataStub
	ackCalls int
	outer    [32]byte
}

type obligationManagedStub struct{ managedDataStub }

type finalizingManagedStub struct {
	managedDataStub
	journal       *memoryJournal
	finalizeCalls int
	observedPhase Phase
	failFinalize  bool
}

func (*obligationManagedStub) EraseStatus(context.Context) (EraseStatus, error) {
	return EraseStatus{Phase: ErasePhaseReceiptWritten, OperatorActionRequired: true, RecoveryRequired: true}, nil
}

func (stub *acknowledgingManagedStub) AcknowledgeCleanup(_ context.Context, outer [32]byte) error {
	stub.ackCalls++
	stub.outer = outer
	return nil
}

func (stub *finalizingManagedStub) FinalizeAcknowledged(context.Context) error {
	stub.finalizeCalls++
	if checkpoint, _ := stub.journal.Load(); checkpoint != nil {
		stub.observedPhase = checkpoint.Phase
	}
	if stub.failFinalize {
		return errors.New("finalizer interrupted")
	}
	return nil
}

func (managed *managedDataStub) Stop(context.Context) error { managed.stopCalls++; return nil }
func (managed *managedDataStub) Purge(context.Context) ([32]byte, error) {
	managed.purgeCalls++
	if managed.purgeDigest == [32]byte{} {
		managed.purgeDigest = [32]byte{8}
	}
	return managed.purgeDigest, nil
}

type centralStub struct {
	found     bool
	directive Directive
	failAck   bool
	ackCalls  int
}

func (central *centralStub) Check(context.Context, Capability) (Directive, bool, error) {
	return central.directive, central.found, nil
}
func (central *centralStub) Acknowledge(context.Context, Capability, [32]byte) error {
	central.ackCalls++
	if central.failAck {
		return errors.New("ambiguous network response")
	}
	return nil
}
