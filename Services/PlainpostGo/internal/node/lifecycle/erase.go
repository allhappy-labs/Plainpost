package lifecycle

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"sync"
)

// ErasePhase is the durable inner erase-saga state. It is intentionally
// separate from the outer CleanupCheckpoint phases: the outer record remains
// the account-v1 anti-resurrection contract, while this one records only the
// idempotent local work needed to make its result true.
type ErasePhase string

const (
	ErasePhasePrepared          ErasePhase = "prepared"
	ErasePhaseWritersStopped    ErasePhase = "writers_stopped"
	ErasePhaseAttachmentsPurged ErasePhase = "attachments_purged"
	ErasePhaseDatabasePurged    ErasePhase = "database_purged"
	ErasePhaseSecretsPurged     ErasePhase = "secrets_purged"
	ErasePhaseBackupsPurged     ErasePhase = "backups_purged"
	ErasePhaseReceiptWritten    ErasePhase = "receipt_written"
	ErasePhaseAcknowledged      ErasePhase = "acknowledged"
)

// EraseRecord deliberately has no account ID, credential, provider, mail,
// endpoint, path, key, or error field. TargetHandle and Generation are the
// opaque account-v1 cleanup target used to reject an inner-journal transplant.
type EraseRecord struct {
	Version           uint8
	TargetHandle      [32]byte
	Generation        uint64
	Phase             ErasePhase
	RepositoryDigest  [32]byte
	ResultDigest      [32]byte
	OuterResultDigest [32]byte
	OperatorAction    bool
	AuthenticationTag [32]byte
}

// EraseJournal is a narrow authenticated persistence seam. Implementations
// must make exact saves replay-safe and reject reordered records.
type EraseJournal interface {
	Load(context.Context) (*EraseRecord, error)
	Save(context.Context, EraseRecord) error
}

// EraseReceipt is deliberately small enough to be kept as the local durable
// wipe proof. It contains only opaque digests and an external-obligation bit.
type EraseReceipt struct {
	Version                uint8
	TargetHandle           [32]byte
	Generation             uint64
	ResultDigest           [32]byte
	OperatorActionRequired bool
}

// EraseStatus is bounded operational state for the later native/CLI assembly.
// It intentionally exposes no path, account, provider, credential, or error.
type EraseStatus struct {
	Phase                  ErasePhase
	OperatorActionRequired bool
	Terminal               bool
	RecoveryRequired       bool
}

type ReceiptWriter interface {
	Write(context.Context, EraseReceipt) error
}

// EraseDependencies intentionally exposes no SQL pool, provider session, S3
// client, filesystem path, or secret/key material to the coordinator.
type EraseDependencies struct {
	// Capability is retained only in memory. Concrete journals use its
	// credential to authenticate records but never persist the credential.
	Capability Capability
	Runtime    interface {
		StopAndDrain(context.Context) error
	}
	Attachments interface {
		PurgeAccount(context.Context, identity.AccountID) error
	}
	Repository interface {
		PurgeAccount(context.Context, identity.AccountID) ([32]byte, error)
	}
	Secrets interface {
		PurgeAccount(context.Context, identity.AccountID) error
	}
	Backups interface {
		PurgeManaged(context.Context, identity.AccountID) (operatorAction bool, err error)
	}
	Receipt ReceiptWriter
	Journal EraseJournal
}

type externalCopyClearance interface {
	ExternalCopiesCleared(context.Context, identity.AccountID) (bool, error)
}

// EraseAcknowledgement is intentionally optional. RestoreGate invokes it only
// after Central has accepted the exact outer cleanup result.
type EraseAcknowledgement interface {
	AcknowledgeCleanup(context.Context, [32]byte) error
}

// EraseManagedData implements the existing ManagedData seam with a separate,
// crash-resumable account-bound journal.
type EraseManagedData struct {
	account       identity.AccountID
	capability    Capability
	deps          EraseDependencies
	operation     chan struct{}
	mu            sync.Mutex
	closed        bool
	runtimeFenced bool
}

var _ ManagedData = (*EraseManagedData)(nil)
var _ EraseAcknowledgement = (*EraseManagedData)(nil)

func NewEraseManagedData(account identity.AccountID, deps EraseDependencies) (*EraseManagedData, error) {
	if account.IsZero() || !validCapability(deps.Capability) || deps.Runtime == nil || deps.Attachments == nil || deps.Repository == nil || deps.Secrets == nil || deps.Backups == nil || deps.Receipt == nil || deps.Journal == nil {
		return nil, errors.New("sync node erase dependencies are incomplete")
	}
	capability := deps.Capability
	deps.Capability = Capability{}
	return &EraseManagedData{account: account, capability: capability, deps: deps, operation: make(chan struct{}, 1)}, nil
}

// Stop durably records prepared before it asks the runtime to reject new work.
// A post-action crash therefore replays only StopAndDrain, which is required to
// be idempotent by this seam.
func (s *EraseManagedData) Stop(ctx context.Context) error {
	if ctx == nil {
		return ErrConflict
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !s.acquire(ctx) {
		return ErrConflict
	}
	defer s.release()
	record, err := s.loadOrPrepare(ctx)
	if err != nil {
		return preserveEraseContext(ctx, err)
	}
	// A journal phase is durable, but a runtime fence is process-local. Every
	// new saga instance must re-establish reject/drain before it can rely on a
	// prior writers_stopped record and allow Purge to proceed.
	if err := s.deps.Runtime.StopAndDrain(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrErasurePending
	}
	s.runtimeFenced = true
	if record.Phase != ErasePhasePrepared {
		return nil
	}
	record.Phase = ErasePhaseWritersStopped
	return preserveEraseContext(ctx, s.save(ctx, record))
}

// Purge starts only once Stop made writers_stopped durable. Each action is
// followed by its completion phase, so restart from any phase can safely replay
// only the action whose completion was not durably saved.
func (s *EraseManagedData) Purge(ctx context.Context) ([32]byte, error) {
	if ctx == nil {
		return [32]byte{}, ErrConflict
	}
	if err := ctx.Err(); err != nil {
		return [32]byte{}, err
	}
	if !s.acquire(ctx) {
		return [32]byte{}, ErrConflict
	}
	defer s.release()
	if !s.runtimeFenced {
		return [32]byte{}, ErrErasurePending
	}
	record, err := s.loadOrPrepare(ctx)
	if err != nil {
		return [32]byte{}, preserveEraseContext(ctx, err)
	}
	if record.Phase == ErasePhasePrepared {
		return [32]byte{}, ErrErasurePending
	}
	if record.Phase == ErasePhaseWritersStopped {
		if err := s.deps.Attachments.PurgeAccount(ctx, s.account); err != nil {
			return [32]byte{}, preserveEraseContext(ctx, ErrErasurePending)
		}
		record.Phase = ErasePhaseAttachmentsPurged
		if err := s.save(ctx, record); err != nil {
			return [32]byte{}, preserveEraseContext(ctx, err)
		}
	}
	if record.Phase == ErasePhaseAttachmentsPurged {
		digest, err := s.deps.Repository.PurgeAccount(ctx, s.account)
		if err != nil || digest == [32]byte{} {
			return [32]byte{}, preserveEraseContext(ctx, ErrErasurePending)
		}
		record.RepositoryDigest = digest
		record.Phase = ErasePhaseDatabasePurged
		if err := s.save(ctx, record); err != nil {
			return [32]byte{}, preserveEraseContext(ctx, err)
		}
	}
	if record.Phase == ErasePhaseDatabasePurged {
		if record.RepositoryDigest == [32]byte{} {
			return [32]byte{}, ErrConflict
		}
		if secretErr := s.deps.Secrets.PurgeAccount(ctx, s.account); secretErr != nil {
			return [32]byte{}, preserveEraseContext(ctx, ErrErasurePending)
		}
		record.Phase = ErasePhaseSecretsPurged
		if err := s.save(ctx, record); err != nil {
			return [32]byte{}, preserveEraseContext(ctx, err)
		}
	}
	if record.Phase == ErasePhaseSecretsPurged {
		operatorAction, err := s.deps.Backups.PurgeManaged(ctx, s.account)
		if err != nil {
			return [32]byte{}, preserveEraseContext(ctx, ErrErasurePending)
		}
		record.OperatorAction = operatorAction
		record.ResultDigest = eraseResultDigest(record.TargetHandle, record.Generation, record.RepositoryDigest, operatorAction)
		record.Phase = ErasePhaseBackupsPurged
		if err := s.save(ctx, record); err != nil {
			return [32]byte{}, preserveEraseContext(ctx, err)
		}
	}
	if record.Phase == ErasePhaseBackupsPurged {
		if record.RepositoryDigest == [32]byte{} || record.ResultDigest == [32]byte{} {
			return [32]byte{}, ErrConflict
		}
		receipt := EraseReceipt{Version: 1, TargetHandle: record.TargetHandle, Generation: record.Generation, ResultDigest: record.ResultDigest, OperatorActionRequired: record.OperatorAction}
		if err := s.deps.Receipt.Write(ctx, receipt); err != nil {
			return [32]byte{}, preserveEraseContext(ctx, ErrErasurePending)
		}
		record.Phase = ErasePhaseReceiptWritten
		if err := s.save(ctx, record); err != nil {
			return [32]byte{}, preserveEraseContext(ctx, err)
		}
	}
	if record.Phase != ErasePhaseReceiptWritten && record.Phase != ErasePhaseAcknowledged || record.ResultDigest == [32]byte{} {
		return [32]byte{}, ErrConflict
	}
	// Recheck immediately before returning the terminal local result. External
	// copies may have appeared after the backup purge's earlier observation.
	if err := s.recheckExternalObligation(ctx, &record); err != nil {
		return [32]byte{}, preserveEraseContext(ctx, err)
	}
	return record.ResultDigest, nil
}

// CurrentResult is the saga's local result as it stands now, after
// rechecking the external-copy obligation (which may rewrite the receipt).
// It is available once the receipt is written.
func (s *EraseManagedData) CurrentResult(ctx context.Context) ([32]byte, error) {
	if ctx == nil || ctx.Err() != nil || !s.acquire(ctx) {
		return [32]byte{}, ErrConflict
	}
	defer s.release()
	record, err := s.load(ctx)
	if err != nil {
		return [32]byte{}, preserveEraseContext(ctx, err)
	}
	if record.Phase != ErasePhaseReceiptWritten && record.Phase != ErasePhaseAcknowledged {
		return [32]byte{}, ErrErasurePending
	}
	if record.Phase == ErasePhaseReceiptWritten {
		if err := s.recheckExternalObligation(ctx, &record); err != nil {
			return [32]byte{}, preserveEraseContext(ctx, err)
		}
	}
	return record.ResultDigest, nil
}

// AcknowledgeCleanup is called only after Central accepted the outer result.
// It binds one nonzero outer digest durably; attempts to substitute a different
// acknowledgement remain fail-closed even after restart.
func (s *EraseManagedData) AcknowledgeCleanup(ctx context.Context, outer [32]byte) error {
	if ctx == nil {
		return ErrConflict
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if outer == [32]byte{} || !s.acquire(ctx) {
		return ErrConflict
	}
	defer s.release()
	record, err := s.load(ctx)
	if err != nil {
		return preserveEraseContext(ctx, err)
	}
	if record.Phase != ErasePhaseReceiptWritten && record.Phase != ErasePhaseAcknowledged {
		return ErrErasurePending
	}
	// The obligation check is unconditional. A previously clean observation is
	// not a durable authorization to acknowledge if external state changed.
	if err := s.recheckExternalObligation(ctx, &record); err != nil {
		return preserveEraseContext(ctx, err)
	}
	if record.OperatorAction {
		if _, checkerAvailable := s.deps.Backups.(externalCopyClearance); checkerAvailable {
			// Purge must first rewrite the local receipt without the operator
			// obligation. Do not let Central acknowledge the old, weaker result.
			return ErrErasurePending
		}
	}
	if want := cleanupResultDigest(s.capability, record.ResultDigest); outer != want {
		return ErrConflict
	}
	if record.OuterResultDigest != [32]byte{} && record.OuterResultDigest != outer {
		return ErrConflict
	}
	if record.Phase == ErasePhaseAcknowledged {
		return nil
	}
	record.OuterResultDigest = outer
	record.Phase = ErasePhaseAcknowledged
	return preserveEraseContext(ctx, s.save(ctx, record))
}

func (s *EraseManagedData) recheckExternalObligation(ctx context.Context, record *EraseRecord) error {
	if s == nil || record == nil {
		return ErrConflict
	}
	checker, ok := s.deps.Backups.(externalCopyClearance)
	if !ok {
		return nil
	}
	cleared, err := checker.ExternalCopiesCleared(ctx, s.account)
	if err != nil {
		return ErrErasurePending
	}
	wantOperator := !cleared
	if record.OperatorAction == wantOperator {
		return nil
	}
	record.OperatorAction = wantOperator
	record.ResultDigest = eraseResultDigest(record.TargetHandle, record.Generation, record.RepositoryDigest, wantOperator)
	if record.Phase == ErasePhaseReceiptWritten || record.Phase == ErasePhaseAcknowledged {
		receipt := EraseReceipt{Version: 1, TargetHandle: record.TargetHandle, Generation: record.Generation, ResultDigest: record.ResultDigest, OperatorActionRequired: wantOperator}
		if err := s.deps.Receipt.Write(ctx, receipt); err != nil {
			return ErrErasurePending
		}
	}
	return s.save(ctx, *record)
}

// FinalizeAcknowledged forwards the post-acknowledgement recovery-envelope
// cleanup to the narrow Secrets owner. It is optional for older test owners,
// but production supplies ErasureRecoveryOwner so a crash after the outer
// checkpoint remains retry-safe and cannot resurrect credentials.
func (s *EraseManagedData) FinalizeAcknowledged(ctx context.Context) error {
	if s == nil || ctx == nil || ctx.Err() != nil {
		return ErrUnavailable
	}
	if !s.acquire(ctx) {
		return ErrConflict
	}
	defer s.release()
	record, err := s.load(ctx)
	if err != nil {
		return preserveEraseContext(ctx, err)
	}
	if record.Phase != ErasePhaseAcknowledged {
		return ErrErasurePending
	}
	managedFinalized := false
	if finalizer, ok := s.deps.Backups.(interface {
		FinalizeManaged(context.Context, identity.AccountID) error
	}); ok {
		if err := finalizer.FinalizeManaged(ctx, s.account); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return ErrErasurePending
		}
		managedFinalized = true
	}
	finalizer, ok := s.deps.Secrets.(interface {
		FinalizeAcknowledged(context.Context) error
	})
	if !ok {
		if managedFinalized {
			return nil
		}
		return ErrUnavailable
	}
	return finalizer.FinalizeAcknowledged(ctx)
}

func (s *EraseManagedData) acquire(ctx context.Context) bool {
	if s == nil || ctx == nil || ctx.Err() != nil {
		return false
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return false
	}
	select {
	case s.operation <- struct{}{}:
		s.mu.Lock()
		closed = s.closed
		s.mu.Unlock()
		if closed {
			s.release()
			return false
		}
		return true
	default:
		return false
	}
}

func (s *EraseManagedData) release() { <-s.operation }

// Close serializes with every lifecycle action then wipes its sole retained
// cleanup credential. A closed saga is permanently fail-closed.
func (s *EraseManagedData) Close(ctx context.Context) error {
	if s == nil || ctx == nil {
		return ErrConflict
	}
	select {
	case s.operation <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer s.release()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	for index := range s.capability.Credential {
		s.capability.Credential[index] = 0
	}
	s.capability.TargetHandle = [32]byte{}
	s.capability.Generation = 0
	s.account = identity.AccountID{}
	s.runtimeFenced = false
	s.closed = true
	return nil
}

func (s *EraseManagedData) loadOrPrepare(ctx context.Context) (EraseRecord, error) {
	record, err := s.load(ctx)
	if err == nil {
		return record, nil
	}
	if !errors.Is(err, errEraseMissing) {
		return EraseRecord{}, err
	}
	record = EraseRecord{Version: 1, TargetHandle: s.capability.TargetHandle, Generation: s.capability.Generation, Phase: ErasePhasePrepared}
	if err := s.save(ctx, record); err != nil {
		return EraseRecord{}, err
	}
	return record, nil
}

var errEraseMissing = errors.New("erase journal is empty")

func (s *EraseManagedData) load(ctx context.Context) (EraseRecord, error) {
	if ctx == nil || ctx.Err() != nil || s == nil {
		return EraseRecord{}, ErrConflict
	}
	record, err := s.deps.Journal.Load(ctx)
	if err != nil {
		return EraseRecord{}, ErrUnavailable
	}
	if record == nil {
		return EraseRecord{}, errEraseMissing
	}
	if !validEraseRecord(*record, s.capability) || !verifyEraseRecord(s.capability, *record) {
		return EraseRecord{}, ErrConflict
	}
	return *record, nil
}

func (s *EraseManagedData) save(ctx context.Context, record EraseRecord) error {
	record = authenticateEraseRecord(s.capability, record)
	if ctx == nil || ctx.Err() != nil || !validEraseRecord(record, s.capability) {
		return ErrConflict
	}
	if err := s.deps.Journal.Save(ctx, record); err != nil {
		return ErrUnavailable
	}
	return nil
}

func validEraseRecord(record EraseRecord, capability Capability) bool {
	if record.Version != 1 || record.TargetHandle != capability.TargetHandle || record.Generation != capability.Generation || record.Generation == 0 || record.AuthenticationTag == [32]byte{} {
		return false
	}
	if !validErasePhase(record.Phase) {
		return false
	}
	if record.Phase == ErasePhasePrepared || record.Phase == ErasePhaseWritersStopped || record.Phase == ErasePhaseAttachmentsPurged {
		return record.RepositoryDigest == [32]byte{} && record.ResultDigest == [32]byte{} && record.OuterResultDigest == [32]byte{} && !record.OperatorAction
	}
	if record.RepositoryDigest == [32]byte{} {
		return false
	}
	if record.Phase == ErasePhaseDatabasePurged || record.Phase == ErasePhaseSecretsPurged {
		return record.ResultDigest == [32]byte{} && record.OuterResultDigest == [32]byte{} && !record.OperatorAction
	}
	if record.ResultDigest == [32]byte{} {
		return false
	}
	if record.ResultDigest != eraseResultDigest(record.TargetHandle, record.Generation, record.RepositoryDigest, record.OperatorAction) {
		return false
	}
	if record.Phase == ErasePhaseAcknowledged {
		return record.OuterResultDigest == cleanupResultDigest(capability, record.ResultDigest)
	}
	return record.OuterResultDigest == [32]byte{}
}

func authenticateEraseRecord(capability Capability, record EraseRecord) EraseRecord {
	mac := hmac.New(sha256.New, capability.Credential[:])
	_, _ = mac.Write(eraseRecordPayload(record))
	copy(record.AuthenticationTag[:], mac.Sum(nil))
	return record
}

func verifyEraseRecord(capability Capability, record EraseRecord) bool {
	expected := authenticateEraseRecord(capability, EraseRecord{
		Version: record.Version, TargetHandle: record.TargetHandle, Generation: record.Generation,
		Phase: record.Phase, RepositoryDigest: record.RepositoryDigest, ResultDigest: record.ResultDigest,
		OuterResultDigest: record.OuterResultDigest, OperatorAction: record.OperatorAction,
	})
	return hmac.Equal(expected.AuthenticationTag[:], record.AuthenticationTag[:])
}

func eraseRecordPayload(record EraseRecord) []byte {
	payload := append([]byte("Plainpost.SyncNodeEraseJournal.v1\x00"), record.Version)
	payload = append(payload, record.TargetHandle[:]...)
	payload = append(payload, byte(record.Generation>>56), byte(record.Generation>>48), byte(record.Generation>>40), byte(record.Generation>>32), byte(record.Generation>>24), byte(record.Generation>>16), byte(record.Generation>>8), byte(record.Generation))
	payload = append(payload, byte(len(record.Phase)))
	payload = append(payload, record.Phase...)
	payload = append(payload, record.RepositoryDigest[:]...)
	payload = append(payload, record.ResultDigest[:]...)
	payload = append(payload, record.OuterResultDigest[:]...)
	if record.OperatorAction {
		return append(payload, 1)
	}
	return append(payload, 0)
}

func validErasePhase(phase ErasePhase) bool {
	switch phase {
	case ErasePhasePrepared, ErasePhaseWritersStopped, ErasePhaseAttachmentsPurged, ErasePhaseDatabasePurged, ErasePhaseSecretsPurged, ErasePhaseBackupsPurged, ErasePhaseReceiptWritten, ErasePhaseAcknowledged:
		return true
	default:
		return false
	}
}

func eraseResultDigest(target [32]byte, generation uint64, repository [32]byte, operatorAction bool) [32]byte {
	hash := sha256.New()
	_, _ = hash.Write([]byte("Plainpost.SyncNodeEraseResult.v1\x00"))
	_, _ = hash.Write(target[:])
	_, _ = hash.Write([]byte{byte(generation >> 56), byte(generation >> 48), byte(generation >> 40), byte(generation >> 32), byte(generation >> 24), byte(generation >> 16), byte(generation >> 8), byte(generation)})
	_, _ = hash.Write(repository[:])
	if operatorAction {
		_, _ = hash.Write([]byte{1})
	} else {
		_, _ = hash.Write([]byte{0})
	}
	var result [32]byte
	copy(result[:], hash.Sum(nil))
	return result
}

func preserveEraseContext(ctx context.Context, fallback error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return fallback
}

func (s *EraseManagedData) EraseStatus(ctx context.Context) (EraseStatus, error) {
	if ctx == nil {
		return EraseStatus{RecoveryRequired: true}, ErrConflict
	}
	if err := ctx.Err(); err != nil {
		return EraseStatus{RecoveryRequired: true}, err
	}
	if !s.acquire(ctx) {
		return EraseStatus{RecoveryRequired: true}, ErrConflict
	}
	defer s.release()
	record, err := s.load(ctx)
	if errors.Is(err, errEraseMissing) {
		return EraseStatus{}, nil
	}
	if err != nil {
		return EraseStatus{RecoveryRequired: true}, err
	}
	return EraseStatus{
		Phase: record.Phase, OperatorActionRequired: record.OperatorAction,
		Terminal:         record.Phase == ErasePhaseAcknowledged && !record.OperatorAction,
		RecoveryRequired: record.Phase != ErasePhaseAcknowledged,
	}, nil
}
