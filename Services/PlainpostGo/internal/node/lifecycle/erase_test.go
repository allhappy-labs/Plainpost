package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestEraseSagaPersistsEachCompletedPhaseAndReplaysOnlyTheInterruptedAction(t *testing.T) {
	account := identity.AccountID(uuid.MustParse("11111111-1111-1111-1111-111111111111"))
	journal := &eraseMemoryJournal{}
	deps := eraseDependenciesFixture(journal)
	saga, err := NewEraseManagedData(account, deps)
	if err != nil {
		t.Fatal(err)
	}
	if err := saga.Stop(context.Background()); err != nil {
		t.Fatalf("stop: %v", err)
	}
	digest, err := saga.Purge(context.Background())
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if digest == [32]byte{} {
		t.Fatal("purge returned zero digest")
	}
	record, err := journal.Load(context.Background())
	if err != nil || record == nil || record.Phase != ErasePhaseReceiptWritten {
		t.Fatalf("receipt record = %#v, %v", record, err)
	}
	if got, want := deps.Runtime.(*eraseRuntimeStub).calls, 1; got != want {
		t.Fatalf("runtime calls = %d, want %d", got, want)
	}
	if got, want := deps.Attachments.(*eraseAttachmentsStub).calls, 1; got != want {
		t.Fatalf("attachment calls = %d, want %d", got, want)
	}
	if got, want := deps.Repository.(*eraseRepositoryStub).calls, 1; got != want {
		t.Fatalf("repository calls = %d, want %d", got, want)
	}

	// A new coordinator sees the durable receipt, makes no destructive calls,
	// and returns the exact retry-invariant result.
	restarted, err := NewEraseManagedData(account, deps)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.Stop(context.Background()); err != nil {
		t.Fatalf("restart fence = %v", err)
	}
	replayed, err := restarted.Purge(context.Background())
	if err != nil || replayed != digest {
		t.Fatalf("restart result = %x, %v; want %x", replayed, err, digest)
	}
	if got := deps.Repository.(*eraseRepositoryStub).calls; got != 1 {
		t.Fatalf("restart repeated repository purge: %d calls", got)
	}
}

func TestEraseSagaAcknowledgesOnlyAcceptedNonzeroOuterResult(t *testing.T) {
	account := identity.AccountID(uuid.MustParse("22222222-2222-2222-2222-222222222222"))
	journal := &eraseMemoryJournal{}
	deps := eraseDependenciesFixture(journal)
	saga, err := NewEraseManagedData(account, deps)
	if err != nil {
		t.Fatal(err)
	}
	if err := saga.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := saga.Purge(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := saga.AcknowledgeCleanup(context.Background(), [32]byte{}); !errors.Is(err, ErrConflict) {
		t.Fatalf("zero acknowledgement = %v, want conflict", err)
	}
	outer := cleanupResultDigest(deps.Capability, mustEraseResult(t, journal))
	if err := saga.AcknowledgeCleanup(context.Background(), outer); err != nil {
		t.Fatalf("acknowledge: %v", err)
	}
	if err := saga.AcknowledgeCleanup(context.Background(), outer); err != nil {
		t.Fatalf("replay acknowledgement: %v", err)
	}
	if err := saga.AcknowledgeCleanup(context.Background(), [32]byte{8}); !errors.Is(err, ErrConflict) {
		t.Fatalf("different acknowledgement = %v, want conflict", err)
	}
	record, _ := journal.Load(context.Background())
	if record == nil || record.Phase != ErasePhaseAcknowledged || record.OuterResultDigest != outer {
		t.Fatalf("acknowledged record = %#v", record)
	}
}

func TestEraseSagaRequiresFreshExternalCopyClearanceBeforeCentralAck(t *testing.T) {
	account := identity.AccountID(uuid.MustParse("23232323-2323-2323-2323-232323232323"))
	journal := &eraseMemoryJournal{}
	deps := eraseDependenciesFixture(journal)
	backups := &externalAwareEraseBackups{eraseBackupsStub: *deps.Backups.(*eraseBackupsStub)}
	deps.Backups = backups
	saga, err := NewEraseManagedData(account, deps)
	if err != nil {
		t.Fatal(err)
	}
	if err := saga.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := saga.Purge(context.Background()); err != nil {
		t.Fatal(err)
	}
	oldDigest := mustEraseResult(t, journal)
	oldOuter := cleanupResultDigest(deps.Capability, oldDigest)
	if err := saga.AcknowledgeCleanup(context.Background(), oldOuter); !errors.Is(err, ErrErasurePending) {
		t.Fatalf("acknowledged uncleared obligation = %v", err)
	}
	backups.cleared = true
	if err := saga.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	newDigest, err := saga.Purge(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if newDigest == oldDigest {
		// The operator bit must be reflected in a new receipt/result digest.
		t.Fatal("external clearance did not produce a new result digest")
	}
	newOuter := cleanupResultDigest(deps.Capability, newDigest)
	if err := saga.AcknowledgeCleanup(context.Background(), newOuter); err != nil {
		t.Fatalf("acknowledge cleared obligation: %v", err)
	}
	status, err := saga.EraseStatus(context.Background())
	if err != nil || !status.Terminal || status.OperatorActionRequired {
		t.Fatalf("terminal status = %#v/%v", status, err)
	}
}

func TestEraseSagaFinalizesManagedResourcesOnlyAfterOuterAcknowledgement(t *testing.T) {
	account := identity.AccountID(uuid.MustParse("12121212-1212-1212-1212-121212121212"))
	journal := &eraseMemoryJournal{}
	deps := eraseDependenciesFixture(journal)
	backups := &finalizingEraseBackups{eraseBackupsStub: *deps.Backups.(*eraseBackupsStub)}
	deps.Backups = backups
	saga, err := NewEraseManagedData(account, deps)
	if err != nil {
		t.Fatal(err)
	}
	if err := saga.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := saga.Purge(context.Background()); err != nil {
		t.Fatal(err)
	}
	if backups.finalizeCalls != 0 {
		t.Fatal("managed resources finalized during purge")
	}
	outer := cleanupResultDigest(deps.Capability, mustEraseResult(t, journal))
	if err := saga.AcknowledgeCleanup(context.Background(), outer); err != nil {
		t.Fatal(err)
	}
	if err := saga.FinalizeAcknowledged(context.Background()); err != nil {
		t.Fatal(err)
	}
	if backups.finalizeCalls != 1 {
		t.Fatalf("managed resource finalizations = %d, want 1", backups.finalizeCalls)
	}
}

func TestEraseSagaReplaysAcknowledgementAfterItsSaveCrash(t *testing.T) {
	account := identity.AccountID(uuid.MustParse("99999999-9999-9999-9999-999999999999"))
	journal := &eraseMemoryJournal{}
	deps := eraseDependenciesFixture(journal)
	saga, err := NewEraseManagedData(account, deps)
	if err != nil || saga.Stop(context.Background()) != nil {
		t.Fatalf("setup = %v", err)
	}
	if _, err := saga.Purge(context.Background()); err != nil {
		t.Fatal(err)
	}
	outer := cleanupResultDigest(deps.Capability, mustEraseResult(t, journal))
	journal.failAt = journal.saves + 1
	if err := saga.AcknowledgeCleanup(context.Background(), outer); err == nil {
		t.Fatal("acknowledgement save failpoint succeeded")
	}
	restarted, err := NewEraseManagedData(account, deps)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.AcknowledgeCleanup(context.Background(), outer); err != nil {
		t.Fatalf("acknowledgement replay = %v", err)
	}
	record, _ := journal.Load(context.Background())
	if record == nil || record.Phase != ErasePhaseAcknowledged || record.OuterResultDigest != outer {
		t.Fatalf("acknowledgement replay record = %#v", record)
	}
}

func TestEraseSagaRestartRefencesNewRuntimeBeforePurge(t *testing.T) {
	account := identity.AccountID(uuid.MustParse("55555555-5555-5555-5555-555555555555"))
	journal := &eraseMemoryJournal{}
	first := eraseDependenciesFixture(journal)
	firstSaga, err := NewEraseManagedData(account, first)
	if err != nil {
		t.Fatal(err)
	}
	if err := firstSaga.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	second := eraseDependenciesFixture(journal)
	runtime := &eraseRuntimeStub{}
	second.Runtime = runtime
	restarted, err := NewEraseManagedData(account, second)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.Stop(context.Background()); err != nil {
		t.Fatalf("restart stop = %v", err)
	}
	if runtime.calls != 1 {
		t.Fatalf("new runtime fence calls = %d, want one", runtime.calls)
	}
	if _, err := restarted.Purge(context.Background()); err != nil {
		t.Fatalf("restart purge = %v", err)
	}
}

func TestEraseSagaDirectRestartPurgeRequiresProcessLocalFence(t *testing.T) {
	account := identity.AccountID(uuid.MustParse("bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"))
	journal := &eraseMemoryJournal{}
	firstDeps := eraseDependenciesFixture(journal)
	first, err := NewEraseManagedData(account, firstDeps)
	if err != nil || first.Stop(context.Background()) != nil {
		t.Fatalf("setup = %v", err)
	}
	deps := eraseDependenciesFixture(journal)
	restarted, err := NewEraseManagedData(account, deps)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.Purge(context.Background()); !errors.Is(err, ErrErasurePending) {
		t.Fatalf("unfenced purge = %v", err)
	}
	if deps.Attachments.(*eraseAttachmentsStub).effects != 0 {
		t.Fatal("unfenced purge invoked attachment effect")
	}
	if err := restarted.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.Purge(context.Background()); err != nil {
		t.Fatalf("fenced replay = %v", err)
	}
}

func TestEraseSagaPreservesCancellationFromActionBoundary(t *testing.T) {
	account := identity.AccountID(uuid.MustParse("66666666-6666-6666-6666-666666666666"))
	journal := &eraseMemoryJournal{}
	deps := eraseDependenciesFixture(journal)
	ctx, cancel := context.WithCancel(context.Background())
	deps.Runtime = eraseCancelRuntime{cancel: cancel}
	saga, err := NewEraseManagedData(account, deps)
	if err != nil {
		t.Fatal(err)
	}
	if err := saga.Stop(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled stop = %v", err)
	}
	if record, _ := journal.Load(context.Background()); record == nil || record.Phase != ErasePhasePrepared {
		t.Fatalf("cancelled stop advanced record = %#v", record)
	}
}

func TestEraseSagaPreservesPreCancellationAcrossEveryRestartPhase(t *testing.T) {
	account := identity.AccountID(uuid.MustParse("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"))
	for _, phase := range []ErasePhase{ErasePhasePrepared, ErasePhaseWritersStopped, ErasePhaseAttachmentsPurged, ErasePhaseDatabasePurged, ErasePhaseSecretsPurged, ErasePhaseBackupsPurged, ErasePhaseReceiptWritten, ErasePhaseAcknowledged} {
		t.Run(string(phase), func(t *testing.T) {
			journal := &eraseMemoryJournal{}
			deps := eraseDependenciesFixture(journal)
			setErasePhase(t, journal, deps.Capability, phase)
			if record, err := journal.Load(context.Background()); err != nil || record == nil || !validEraseRecord(*record, deps.Capability) {
				valid := record != nil && err == nil
				if valid {
					valid = validEraseRecord(*record, deps.Capability)
				}
				t.Fatalf("restart fixture valid=%t err=%v", valid, err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			saga, err := NewEraseManagedData(account, deps)
			if err != nil {
				t.Fatal(err)
			}
			if err := saga.Stop(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("stop cancellation = %v", err)
			}
			if _, err := saga.Purge(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("purge cancellation = %v", err)
			}
			if _, err := saga.EraseStatus(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("status cancellation = %v", err)
			}
			if err := saga.AcknowledgeCleanup(ctx, [32]byte{1}); !errors.Is(err, context.Canceled) {
				t.Fatalf("ack cancellation = %v", err)
			}
		})
	}
}

func TestEraseSagaReplaysActionWhenItsPhaseSaveCrashes(t *testing.T) {
	account := identity.AccountID(uuid.MustParse("77777777-7777-7777-7777-777777777777"))
	for _, test := range []struct {
		name  string
		calls func(EraseDependencies) int
	}{
		{"attachments", func(deps EraseDependencies) int { return deps.Attachments.(*eraseAttachmentsStub).calls }},
		{"repository", func(deps EraseDependencies) int { return deps.Repository.(*eraseRepositoryStub).calls }},
		{"secrets", func(deps EraseDependencies) int { return deps.Secrets.(*eraseSecretsStub).calls }},
		{"backups", func(deps EraseDependencies) int { return deps.Backups.(*eraseBackupsStub).calls }},
		{"receipt", func(deps EraseDependencies) int { return deps.Receipt.(*eraseReceiptStub).calls }},
	} {
		t.Run(test.name, func(t *testing.T) {
			journal := &eraseMemoryJournal{}
			deps := eraseDependenciesFixture(journal)
			saga, err := NewEraseManagedData(account, deps)
			if err != nil || saga.Stop(context.Background()) != nil {
				t.Fatalf("setup = %v", err)
			}
			// Each subcase reaches its named phase only after prior actions have
			// saved. Fail precisely that next save, then restart and require a
			// retry of the interrupted action.
			switch test.name {
			case "attachments":
				journal.failAt = journal.saves + 1
			case "repository":
				value := authenticateEraseRecord(deps.Capability, EraseRecord{Version: 1, TargetHandle: deps.Capability.TargetHandle, Generation: deps.Capability.Generation, Phase: ErasePhaseAttachmentsPurged})
				journal.record = &value
			case "secrets":
				value := authenticateEraseRecord(deps.Capability, EraseRecord{Version: 1, TargetHandle: deps.Capability.TargetHandle, Generation: deps.Capability.Generation, Phase: ErasePhaseDatabasePurged, RepositoryDigest: [32]byte{7}})
				journal.record = &value
			case "backups":
				value := authenticateEraseRecord(deps.Capability, EraseRecord{Version: 1, TargetHandle: deps.Capability.TargetHandle, Generation: deps.Capability.Generation, Phase: ErasePhaseSecretsPurged, RepositoryDigest: [32]byte{7}})
				journal.record = &value
			case "receipt":
				value := authenticateEraseRecord(deps.Capability, EraseRecord{Version: 1, TargetHandle: deps.Capability.TargetHandle, Generation: deps.Capability.Generation, Phase: ErasePhaseBackupsPurged, RepositoryDigest: [32]byte{7}, ResultDigest: eraseResultDigest(deps.Capability.TargetHandle, deps.Capability.Generation, [32]byte{7}, true), OperatorAction: true})
				journal.record = &value
			}
			journal.failAt = journal.saves + 1
			if _, err := saga.Purge(context.Background()); err == nil {
				t.Fatal("save failpoint succeeded")
			}
			restarted, err := NewEraseManagedData(account, deps)
			if err != nil {
				t.Fatal(err)
			}
			if err := restarted.Stop(context.Background()); err != nil {
				t.Fatalf("restart fence = %v", err)
			}
			if _, err := restarted.Purge(context.Background()); err != nil {
				t.Fatalf("replay = %v", err)
			}
			if got := test.calls(deps); got != 2 {
				t.Fatalf("%s calls = %d, want 2 after failed save replay", test.name, got)
			}
		})
	}
}

func TestEraseSagaActionFailpointsReplayEachBoundary(t *testing.T) {
	account := identity.AccountID(uuid.MustParse("88888888-8888-8888-8888-888888888888"))
	for _, test := range []struct {
		name   string
		phase  ErasePhase
		setup  func(*eraseMemoryJournal, EraseDependencies)
		fail   func(EraseDependencies, bool)
		counts func(EraseDependencies) (calls, effects int)
	}{
		{"attachments", ErasePhaseWritersStopped, nil, func(d EraseDependencies, after bool) {
			x := d.Attachments.(*eraseAttachmentsStub)
			x.failBefore, x.failAfter = !after, after
		}, func(d EraseDependencies) (int, int) {
			x := d.Attachments.(*eraseAttachmentsStub)
			return x.calls, x.effects
		}},
		{"repository", ErasePhaseAttachmentsPurged, nil, func(d EraseDependencies, after bool) {
			x := d.Repository.(*eraseRepositoryStub)
			x.failBefore, x.failAfter = !after, after
		}, func(d EraseDependencies) (int, int) {
			x := d.Repository.(*eraseRepositoryStub)
			return x.calls, x.effects
		}},
		{"secrets", ErasePhaseDatabasePurged, nil, func(d EraseDependencies, after bool) {
			x := d.Secrets.(*eraseSecretsStub)
			x.failBefore, x.failAfter = !after, after
		}, func(d EraseDependencies) (int, int) { x := d.Secrets.(*eraseSecretsStub); return x.calls, x.effects }},
		{"backups", ErasePhaseSecretsPurged, nil, func(d EraseDependencies, after bool) {
			x := d.Backups.(*eraseBackupsStub)
			x.failBefore, x.failAfter = !after, after
		}, func(d EraseDependencies) (int, int) { x := d.Backups.(*eraseBackupsStub); return x.calls, x.effects }},
		{"receipt", ErasePhaseBackupsPurged, nil, func(d EraseDependencies, after bool) {
			x := d.Receipt.(*eraseReceiptStub)
			x.failBefore, x.failAfter = !after, after
		}, func(d EraseDependencies) (int, int) { x := d.Receipt.(*eraseReceiptStub); return x.calls, x.effects }},
	} {
		for _, after := range []bool{false, true} {
			t.Run(test.name+map[bool]string{false: "_before", true: "_after"}[after], func(t *testing.T) {
				journal := &eraseMemoryJournal{}
				deps := eraseDependenciesFixture(journal)
				setErasePhase(t, journal, deps.Capability, test.phase)
				test.fail(deps, after)
				saga, err := NewEraseManagedData(account, deps)
				if err != nil {
					t.Fatal(err)
				}
				if err := saga.Stop(context.Background()); err != nil {
					t.Fatalf("initial restart fence = %v", err)
				}
				if _, err := saga.Purge(context.Background()); !errors.Is(err, ErrErasurePending) {
					t.Fatalf("failpoint purge = %v", err)
				}
				clearEraseActionFailpoints(deps)
				restarted, err := NewEraseManagedData(account, deps)
				if err != nil {
					t.Fatal(err)
				}
				if err := restarted.Stop(context.Background()); err != nil {
					t.Fatalf("restart fence = %v", err)
				}
				if _, err := restarted.Purge(context.Background()); err != nil {
					t.Fatalf("replay = %v", err)
				}
				calls, effects := test.counts(deps)
				if calls != 2 || effects != map[bool]int{false: 1, true: 2}[after] {
					t.Fatalf("calls/effects = %d/%d", calls, effects)
				}
			})
		}
	}
}

func TestEraseSagaPostEffectCancellationRestartsEachAction(t *testing.T) {
	account := identity.AccountID(uuid.MustParse("cccccccc-cccc-4ccc-8ccc-cccccccccccc"))
	for _, phase := range []ErasePhase{ErasePhaseWritersStopped, ErasePhaseAttachmentsPurged, ErasePhaseDatabasePurged, ErasePhaseSecretsPurged, ErasePhaseBackupsPurged} {
		t.Run(string(phase), func(t *testing.T) {
			journal := &eraseMemoryJournal{}
			deps := eraseDependenciesFixture(journal)
			setErasePhase(t, journal, deps.Capability, phase)
			ctx, cancel := context.WithCancel(context.Background())
			setErasePostEffectCancel(deps, phase, cancel)
			saga, err := NewEraseManagedData(account, deps)
			if err != nil {
				t.Fatal(err)
			}
			if err := saga.Stop(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := saga.Purge(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("post-effect cancellation = %v", err)
			}
			if record, _ := journal.Load(context.Background()); record == nil || record.Phase != phase {
				t.Fatalf("cancelled action advanced phase=%v", record)
			}
			clearEraseActionFailpoints(deps)
			restarted, err := NewEraseManagedData(account, deps)
			if err != nil {
				t.Fatal(err)
			}
			if err := restarted.Stop(context.Background()); err != nil {
				t.Fatal(err)
			}
			if _, err := restarted.Purge(context.Background()); err != nil {
				t.Fatal(err)
			}
			if effects := eraseActionEffects(deps, phase); effects != 2 {
				t.Fatalf("post-effect replay effects=%d, want 2", effects)
			}
		})
	}
}

func eraseActionEffects(deps EraseDependencies, phase ErasePhase) int {
	switch phase {
	case ErasePhaseWritersStopped:
		return deps.Attachments.(*eraseAttachmentsStub).effects
	case ErasePhaseAttachmentsPurged:
		return deps.Repository.(*eraseRepositoryStub).effects
	case ErasePhaseDatabasePurged:
		return deps.Secrets.(*eraseSecretsStub).effects
	case ErasePhaseSecretsPurged:
		return deps.Backups.(*eraseBackupsStub).effects
	case ErasePhaseBackupsPurged:
		return deps.Receipt.(*eraseReceiptStub).effects
	default:
		return 0
	}
}

func setErasePostEffectCancel(deps EraseDependencies, phase ErasePhase, cancel context.CancelFunc) {
	switch phase {
	case ErasePhaseWritersStopped:
		x := deps.Attachments.(*eraseAttachmentsStub)
		x.failAfter, x.cancel = true, cancel
	case ErasePhaseAttachmentsPurged:
		x := deps.Repository.(*eraseRepositoryStub)
		x.failAfter, x.cancel = true, cancel
	case ErasePhaseDatabasePurged:
		x := deps.Secrets.(*eraseSecretsStub)
		x.failAfter, x.cancel = true, cancel
	case ErasePhaseSecretsPurged:
		x := deps.Backups.(*eraseBackupsStub)
		x.failAfter, x.cancel = true, cancel
	case ErasePhaseBackupsPurged:
		x := deps.Receipt.(*eraseReceiptStub)
		x.failAfter, x.cancel = true, cancel
	}
}

func clearEraseActionFailpoints(deps EraseDependencies) {
	attachments := deps.Attachments.(*eraseAttachmentsStub)
	attachments.failBefore, attachments.failAfter = false, false
	repository := deps.Repository.(*eraseRepositoryStub)
	repository.failBefore, repository.failAfter = false, false
	secrets := deps.Secrets.(*eraseSecretsStub)
	secrets.failBefore, secrets.failAfter = false, false
	backups := deps.Backups.(*eraseBackupsStub)
	backups.failBefore, backups.failAfter = false, false
	receipt := deps.Receipt.(*eraseReceiptStub)
	receipt.failBefore, receipt.failAfter = false, false
}

func setErasePhase(t *testing.T, journal *eraseMemoryJournal, capability Capability, phase ErasePhase) {
	t.Helper()
	record := EraseRecord{Version: 1, TargetHandle: capability.TargetHandle, Generation: capability.Generation, Phase: phase}
	if phase == ErasePhaseDatabasePurged || phase == ErasePhaseSecretsPurged || phase == ErasePhaseBackupsPurged || phase == ErasePhaseReceiptWritten || phase == ErasePhaseAcknowledged {
		record.RepositoryDigest = [32]byte{7}
	}
	if phase == ErasePhaseBackupsPurged || phase == ErasePhaseReceiptWritten || phase == ErasePhaseAcknowledged {
		record.OperatorAction = true
		record.ResultDigest = eraseResultDigest(capability.TargetHandle, capability.Generation, record.RepositoryDigest, true)
	}
	if phase == ErasePhaseAcknowledged {
		record.OuterResultDigest = cleanupResultDigest(capability, record.ResultDigest)
	}
	record = authenticateEraseRecord(capability, record)
	journal.record = &record
}

func TestEraseSagaStatusPreservesOperatorObligationWithoutAccountIdentifier(t *testing.T) {
	account := identity.AccountID(uuid.MustParse("33333333-3333-3333-3333-333333333333"))
	journal := &eraseMemoryJournal{}
	deps := eraseDependenciesFixture(journal)
	saga, err := NewEraseManagedData(account, deps)
	if err != nil {
		t.Fatal(err)
	}
	if err := saga.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := saga.Purge(context.Background()); err != nil {
		t.Fatal(err)
	}
	status, err := saga.EraseStatus(context.Background())
	if err != nil || status.Phase != ErasePhaseReceiptWritten || !status.OperatorActionRequired || status.Terminal || !status.RecoveryRequired {
		t.Fatalf("status = %#v, %v", status, err)
	}
	encoded, err := json.Marshal(journal.record)
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) == account.String() || containsEraseAccountText(string(encoded), account.String()) {
		t.Fatal("erase journal serializes an account identifier")
	}
}

func TestEraseSagaStatusAndCloseSerializeWithActiveStop(t *testing.T) {
	account := identity.AccountID(uuid.MustParse("44444444-4444-4444-4444-444444444444"))
	journal := &eraseMemoryJournal{}
	deps := eraseDependenciesFixture(journal)
	started := make(chan struct{})
	release := make(chan struct{})
	deps.Runtime = eraseBlockingRuntime{started: started, release: release}
	saga, err := NewEraseManagedData(account, deps)
	if err != nil {
		t.Fatal(err)
	}
	stopDone := make(chan error, 1)
	go func() { stopDone <- saga.Stop(context.Background()) }()
	<-started
	if _, err := saga.EraseStatus(context.Background()); !errors.Is(err, ErrConflict) {
		t.Fatalf("status during stop = %v", err)
	}
	short, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := saga.Close(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("close during stop = %v", err)
	}
	close(release)
	if err := <-stopDone; err != nil {
		t.Fatalf("stop = %v", err)
	}
	if err := saga.Close(context.Background()); err != nil {
		t.Fatalf("close = %v", err)
	}
	if err := saga.Stop(context.Background()); !errors.Is(err, ErrConflict) {
		t.Fatalf("closed stop = %v", err)
	}
	if _, err := saga.Purge(context.Background()); !errors.Is(err, ErrConflict) {
		t.Fatalf("closed purge = %v", err)
	}
	if _, err := saga.EraseStatus(context.Background()); !errors.Is(err, ErrConflict) {
		t.Fatalf("closed status = %v", err)
	}
	if err := saga.AcknowledgeCleanup(context.Background(), [32]byte{1}); !errors.Is(err, ErrConflict) {
		t.Fatalf("closed acknowledgement = %v", err)
	}
}

func TestEraseSagaPurgeStatusCloseAndAcknowledgementContention(t *testing.T) {
	account := identity.AccountID(uuid.MustParse("dddddddd-dddd-4ddd-8ddd-dddddddddddd"))
	journal := &eraseMemoryJournal{}
	deps := eraseDependenciesFixture(journal)
	started, release := make(chan struct{}), make(chan struct{})
	deps.Attachments = eraseBlockingAttachments{started: started, release: release}
	saga, err := NewEraseManagedData(account, deps)
	if err != nil || saga.Stop(context.Background()) != nil {
		t.Fatalf("setup = %v", err)
	}
	purgeDone := make(chan error, 1)
	go func() { _, err := saga.Purge(context.Background()); purgeDone <- err }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("purge did not reach blocking attachment")
	}
	if _, err := saga.EraseStatus(context.Background()); !errors.Is(err, ErrConflict) {
		t.Fatalf("status while purge = %v", err)
	}
	if err := saga.AcknowledgeCleanup(context.Background(), [32]byte{1}); !errors.Is(err, ErrConflict) {
		t.Fatalf("ack while purge = %v", err)
	}
	short, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := saga.Close(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("close while purge = %v", err)
	}
	close(release)
	if err := <-purgeDone; err != nil {
		t.Fatalf("purge = %v", err)
	}
	if err := saga.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := saga.Purge(context.Background()); !errors.Is(err, ErrConflict) {
		t.Fatalf("post-close purge = %v", err)
	}
	if err := saga.AcknowledgeCleanup(context.Background(), [32]byte{1}); !errors.Is(err, ErrConflict) {
		t.Fatalf("post-close ack = %v", err)
	}
}

func containsEraseAccountText(value, account string) bool {
	for index := 0; index+len(account) <= len(value); index++ {
		if value[index:index+len(account)] == account {
			return true
		}
	}
	return false
}

type eraseMemoryJournal struct {
	record        *EraseRecord
	saves, failAt int
}

func (j *eraseMemoryJournal) Load(context.Context) (*EraseRecord, error) {
	if j.record == nil {
		return nil, nil
	}
	copy := *j.record
	return &copy, nil
}

func (j *eraseMemoryJournal) Save(_ context.Context, record EraseRecord) error {
	j.saves++
	if j.failAt == j.saves {
		return errors.New("erase journal failpoint")
	}
	copy := record
	j.record = &copy
	return nil
}

type eraseRuntimeStub struct{ calls int }

func (s *eraseRuntimeStub) StopAndDrain(context.Context) error { s.calls++; return nil }

type eraseBlockingRuntime struct {
	started chan<- struct{}
	release <-chan struct{}
}

type eraseBlockingAttachments struct {
	started chan<- struct{}
	release <-chan struct{}
}

func (attachments eraseBlockingAttachments) PurgeAccount(context.Context, identity.AccountID) error {
	close(attachments.started)
	<-attachments.release
	return nil
}

type eraseCancelRuntime struct{ cancel context.CancelFunc }

func (runtime eraseCancelRuntime) StopAndDrain(context.Context) error {
	runtime.cancel()
	return errors.New("runtime cancelled")
}

func (s eraseBlockingRuntime) StopAndDrain(context.Context) error {
	close(s.started)
	<-s.release
	return nil
}

type eraseAttachmentsStub struct {
	calls, effects        int
	failBefore, failAfter bool
	cancel                context.CancelFunc
}

func (s *eraseAttachmentsStub) PurgeAccount(context.Context, identity.AccountID) error {
	s.calls++
	if s.failBefore {
		return errors.New("attachment action failpoint before effect")
	}
	s.effects++
	if s.failAfter {
		if s.cancel != nil {
			s.cancel()
		}
		return errors.New("attachment action failpoint after effect")
	}
	return nil
}

type eraseRepositoryStub struct {
	calls, effects        int
	failBefore, failAfter bool
	cancel                context.CancelFunc
}

func (s *eraseRepositoryStub) PurgeAccount(context.Context, identity.AccountID) ([32]byte, error) {
	s.calls++
	if s.failBefore {
		return [32]byte{}, errors.New("repository action failpoint before effect")
	}
	s.effects++
	if s.failAfter {
		if s.cancel != nil {
			s.cancel()
		}
		return [32]byte{}, errors.New("repository action failpoint after effect")
	}
	return [32]byte{7}, nil
}

type eraseSecretsStub struct {
	calls, effects        int
	failBefore, failAfter bool
	cancel                context.CancelFunc
}

func (s *eraseSecretsStub) PurgeAccount(context.Context, identity.AccountID) error {
	s.calls++
	if s.failBefore {
		return errors.New("secrets action failpoint before effect")
	}
	s.effects++
	if s.failAfter {
		if s.cancel != nil {
			s.cancel()
		}
		return errors.New("secrets action failpoint after effect")
	}
	return nil
}

type eraseBackupsStub struct {
	calls, effects        int
	failBefore, failAfter bool
	cancel                context.CancelFunc
}

type externalAwareEraseBackups struct {
	eraseBackupsStub
	cleared bool
}

func (s *externalAwareEraseBackups) ExternalCopiesCleared(context.Context, identity.AccountID) (bool, error) {
	return s.cleared, nil
}

type finalizingEraseBackups struct {
	eraseBackupsStub
	finalizeCalls int
}

func (s *finalizingEraseBackups) FinalizeManaged(context.Context, identity.AccountID) error {
	s.finalizeCalls++
	return nil
}

func (s *eraseBackupsStub) PurgeManaged(context.Context, identity.AccountID) (bool, error) {
	s.calls++
	if s.failBefore {
		return false, errors.New("backup action failpoint before effect")
	}
	s.effects++
	if s.failAfter {
		if s.cancel != nil {
			s.cancel()
		}
		return false, errors.New("backup action failpoint after effect")
	}
	return true, nil
}

type eraseReceiptStub struct {
	calls, effects        int
	failBefore, failAfter bool
	cancel                context.CancelFunc
}

func (s *eraseReceiptStub) Write(context.Context, EraseReceipt) error {
	s.calls++
	if s.failBefore {
		return errors.New("receipt action failpoint before effect")
	}
	s.effects++
	if s.failAfter {
		if s.cancel != nil {
			s.cancel()
		}
		return errors.New("receipt action failpoint after effect")
	}
	return nil
}

func eraseDependenciesFixture(journal EraseJournal) EraseDependencies {
	return EraseDependencies{
		Capability: Capability{TargetHandle: [32]byte{3}, Credential: [32]byte{4}, Generation: 5},
		Runtime:    &eraseRuntimeStub{}, Attachments: &eraseAttachmentsStub{}, Repository: &eraseRepositoryStub{},
		Secrets: &eraseSecretsStub{}, Backups: &eraseBackupsStub{}, Receipt: &eraseReceiptStub{}, Journal: journal,
	}
}

func mustEraseResult(t *testing.T, journal EraseJournal) [32]byte {
	t.Helper()
	record, err := journal.Load(context.Background())
	if err != nil || record == nil || record.ResultDigest == [32]byte{} {
		t.Fatalf("erase result = %#v, %v", record, err)
	}
	return record.ResultDigest
}
