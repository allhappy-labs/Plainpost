// Package lifecycle owns the Sync Node's local erasure and restore gate.  It
// deliberately knows nothing about mail providers: callers supply a managed
// data purger that removes only Plainpost-owned state.
package lifecycle

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
)

var (
	ErrErasurePending = errors.New("sync node erasure pending")
	ErrErased         = errors.New("sync node has been erased")
	ErrConflict       = errors.New("sync node cleanup state conflict")
	ErrUnavailable    = errors.New("sync node cleanup authority unavailable")
)

type Capability struct {
	TargetHandle [32]byte
	Credential   [32]byte
	Generation   uint64
}

type Status string

const (
	StatusPending Status = "erasure_pending"
	StatusErased  Status = "erased"
)

type Directive struct {
	Generation uint64
	Status     Status
}

type Phase string

const (
	PhasePrepared     Phase = "prepared"
	PhaseStopped      Phase = "stopped"
	PhasePurged       Phase = "purged"
	PhaseAcknowledged Phase = "acknowledged"
)

// Checkpoint is the minimal local anti-resurrection receipt. It contains no
// account identifier, endpoint, provider identity, mail, or key material.
type Checkpoint struct {
	Version int
	// Binding fields are populated by the production operation owner. The
	// zero form remains valid for older generic gate fixtures, but production
	// attestation requires the complete binding.
	AccountID      [16]byte
	TargetHandle   [32]byte
	Generation     uint64
	Phase          Phase
	ResultDigest   [32]byte
	BackupRevision uint64
	BackupID       [16]byte
	// BackupReceiptPresent explicitly distinguishes a reservation-only
	// checkpoint from one bound to a published receipt.
	BackupReceiptPresent  bool
	BackupContainerDigest [32]byte
	BackupManifestDigest  [32]byte
	AuthenticationTag     [32]byte
}

type CheckpointBinding struct {
	AccountID             [16]byte
	TargetHandle          [32]byte
	Generation            uint64
	BackupRevision        uint64
	BackupID              [16]byte
	BackupReceiptPresent  bool
	BackupContainerDigest [32]byte
	BackupManifestDigest  [32]byte
}

type CheckpointBindingProvider interface {
	CheckpointBinding(context.Context) (CheckpointBinding, error)
}

type Journal interface {
	Load() (*Checkpoint, error)
	Save(Checkpoint) error
}

type ManagedDataStopper interface {
	// Stop must synchronously reject new client/provider work and wait for
	// already-started writers before returning. Repeated calls are idempotent.
	Stop(context.Context) error
}

type ManagedDataPurger interface {
	// Purge removes Plainpost credentials, databases, indexes, attachments,
	// operations, key copies, and managed backups. Provider mail is out of scope.
	Purge(context.Context) ([32]byte, error)
}

type ManagedData interface {
	ManagedDataStopper
	ManagedDataPurger
}

type eraseStatusReader interface {
	EraseStatus(context.Context) (EraseStatus, error)
}

// eraseAcknowledgedFinalizer is intentionally optional until startup assembly
// wires the cleanup-only recovery owner. It may run only after the outer
// checkpoint is durably acknowledged and must be retry-safe after a crash.
type eraseAcknowledgedFinalizer interface {
	FinalizeAcknowledged(context.Context) error
}

// PostPurgeManagedData is the mandatory recovery authority after local data
// has already been deleted. A stopper alone cannot prove that an operator
// obligation is clear or durably bind Central's acknowledgement.
type PostPurgeManagedData interface {
	ManagedDataStopper
	EraseStatus(context.Context) (EraseStatus, error)
	EraseAcknowledgement
}

// DeletionAuthority holds the deletion directive the restore gate checks and
// acknowledges: the Node's own record (LocalCleanupAuthority).
type DeletionAuthority interface {
	// found=false means no deletion exists for this exact registered generation.
	// Transport/authentication failures must be returned as err, never found=false.
	Check(context.Context, Capability) (directive Directive, found bool, err error)
	Acknowledge(context.Context, Capability, [32]byte) error
}

type RestoreGate struct {
	journal           Journal
	stopper           ManagedDataStopper
	purger            ManagedDataPurger
	central           DeletionAuthority
	postPurgeRequired bool
	postPurgeStatus   eraseStatusReader
	postPurgeAck      EraseAcknowledgement
}

func NewRestoreGate(journal Journal, managed ManagedData, central DeletionAuthority) (*RestoreGate, error) {
	if journal == nil || managed == nil || central == nil {
		return nil, errors.New("sync node restore gate dependencies are incomplete")
	}
	return newRestoreGate(journal, managed, managed, central)
}

// NewPostPurgeRestoreGate is for the restart path after local data has already
// been purged. That phase only needs a fence and an acknowledgement finalizer;
// requiring a purge owner here would be a refused capability and could invite
// accidental second-purge behavior.
func NewPostPurgeRestoreGate(journal Journal, managed PostPurgeManagedData, central DeletionAuthority) (*RestoreGate, error) {
	if journal == nil || managed == nil || central == nil {
		return nil, errors.New("sync node post-purge restore gate dependencies are incomplete")
	}
	gate, err := newRestoreGate(journal, managed, nil, central)
	if err != nil {
		return nil, err
	}
	gate.postPurgeRequired = true
	gate.postPurgeStatus = managed
	gate.postPurgeAck = managed
	return gate, nil
}

func newRestoreGate(journal Journal, stopper ManagedDataStopper, purger ManagedDataPurger, central DeletionAuthority) (*RestoreGate, error) {
	if journal == nil || stopper == nil || central == nil {
		return nil, errors.New("sync node restore gate dependencies are incomplete")
	}
	return &RestoreGate{journal: journal, stopper: stopper, purger: purger, central: central}, nil
}

// CheckBeforeReady is required after configuration/backup restore and before
// any client or provider listener becomes ready.
func (gate *RestoreGate) CheckBeforeReady(ctx context.Context, capability Capability) error {
	if ctx == nil {
		return ErrConflict
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !validCapability(capability) {
		return ErrConflict
	}
	checkpoint, err := gate.journal.Load()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrUnavailable
	}
	fenced := false
	if checkpoint != nil {
		if !verifyCheckpoint(capability, *checkpoint) {
			return ErrConflict
		}
		if checkpoint.Phase == PhaseAcknowledged {
			if finalizer, ok := gate.stopper.(eraseAcknowledgedFinalizer); ok {
				if err := finalizer.FinalizeAcknowledged(ctx); err != nil {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					return ErrErasurePending
				}
			}
			return ErrErased
		}
		// Checkpoints survive process lifetime; the runtime fence does not. Do
		// this before Central/provider-facing continuation even if the durable
		// phase is already stopped or purged.
		if err := gate.stopper.Stop(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return ErrErasurePending
		}
		fenced = true
	}

	directive, found, err := gate.central.Check(ctx, capability)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrUnavailable
	}
	if !found {
		if checkpoint != nil {
			return ErrErasurePending
		}
		return nil
	}
	if directive.Generation != capability.Generation || (directive.Status != StatusPending && directive.Status != StatusErased) {
		return ErrConflict
	}
	if checkpoint == nil {
		value := authenticateCheckpoint(capability, Checkpoint{Version: 1, TargetHandle: capability.TargetHandle, Generation: capability.Generation, Phase: PhasePrepared})
		if err := gate.journal.Save(value); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return ErrUnavailable
		}
		checkpoint = &value
	}
	if checkpoint.Phase == PhasePrepared {
		if !fenced {
			if err := gate.stopper.Stop(ctx); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return ErrErasurePending
			}
		}
		value := authenticateCheckpoint(capability, Checkpoint{Version: 1, TargetHandle: capability.TargetHandle, Generation: capability.Generation, Phase: PhaseStopped})
		if err := gate.journal.Save(value); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return ErrErasurePending
		}
		checkpoint = &value
	}
	purgedNow := false
	if checkpoint.Phase == PhaseStopped {
		purgedNow = true
		if gate.purger == nil {
			return ErrErasurePending
		}
		purgeDigest, err := gate.purger.Purge(ctx)
		if err != nil || purgeDigest == [32]byte{} {
			return ErrErasurePending
		}
		result := cleanupResultDigest(capability, purgeDigest)
		value := Checkpoint{Version: 1, TargetHandle: capability.TargetHandle, Generation: capability.Generation, Phase: PhasePurged, ResultDigest: result}
		if provider, ok := gate.purger.(CheckpointBindingProvider); ok {
			binding, bindingErr := provider.CheckpointBinding(ctx)
			receiptPresent := binding.BackupContainerDigest != [32]byte{} || binding.BackupManifestDigest != [32]byte{}
			if bindingErr != nil || binding.AccountID == [16]byte{} || binding.TargetHandle != capability.TargetHandle || binding.Generation != capability.Generation || binding.BackupRevision == 0 || binding.BackupID == [16]byte{} || binding.BackupReceiptPresent != receiptPresent || (receiptPresent && (binding.BackupContainerDigest == [32]byte{} || binding.BackupManifestDigest == [32]byte{})) {
				return ErrErasurePending
			}
			value.AccountID, value.BackupRevision, value.BackupID, value.BackupReceiptPresent = binding.AccountID, binding.BackupRevision, binding.BackupID, receiptPresent
			value.BackupContainerDigest, value.BackupManifestDigest = binding.BackupContainerDigest, binding.BackupManifestDigest
		}
		value = authenticateCheckpoint(capability, value)
		if err := gate.journal.Save(value); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return ErrErasurePending
		}
		checkpoint = &value
	}
	if current, ok := gate.stopper.(currentCleanupResult); ok && checkpoint.Phase == PhasePurged && !purgedNow {
		// The inner result can change after the purge: an operator attests
		// that an external backup copy is gone and the saga rewrites its
		// receipt. Rebind the outer result to it before acknowledging, or the
		// erase could never finish after the attestation.
		purgeDigest, err := current.CurrentResult(ctx)
		if err != nil || purgeDigest == [32]byte{} {
			return ErrErasurePending
		}
		if result := cleanupResultDigest(capability, purgeDigest); result != checkpoint.ResultDigest {
			value := *checkpoint
			value.ResultDigest = result
			value = authenticateCheckpoint(capability, value)
			if err := gate.journal.Save(value); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return ErrErasurePending
			}
			checkpoint = &value
		}
	}
	if checkpoint.Phase != PhasePurged || checkpoint.ResultDigest == [32]byte{} {
		return ErrConflict
	}
	if gate.postPurgeRequired && (gate.postPurgeStatus == nil || gate.postPurgeAck == nil) {
		return ErrErasurePending
	}
	// Central's v1 cleanup contract has no operator-obligation result. Do not
	// convert a durable partial physical erase into the ordinary erased state.
	statusReader := gate.postPurgeStatus
	if statusReader == nil {
		statusReader, _ = gate.stopper.(eraseStatusReader)
	}
	if statusReader != nil {
		value, err := statusReader.EraseStatus(ctx)
		if err != nil || value.OperatorActionRequired {
			return ErrErasurePending
		}
	}
	if directive.Status == StatusPending {
		if err := gate.central.Acknowledge(ctx, capability, checkpoint.ResultDigest); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return ErrErasurePending
		}
	}
	// The inner saga records acknowledgement only after Central accepted the
	// exact outer digest (or reported this target already erased above). This
	// optional seam preserves the accepted ManagedData contract for existing
	// pre-Task-4 owners while preventing a durable inner terminal state from
	// racing ahead of Central.
	acknowledged := gate.postPurgeAck
	if acknowledged == nil {
		acknowledged, _ = gate.stopper.(EraseAcknowledgement)
	}
	if acknowledged != nil {
		if err := acknowledged.AcknowledgeCleanup(ctx, checkpoint.ResultDigest); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return ErrErasurePending
		}
	}
	value := Checkpoint{Version: 1, AccountID: checkpoint.AccountID, TargetHandle: capability.TargetHandle, Generation: capability.Generation, Phase: PhaseAcknowledged, ResultDigest: checkpoint.ResultDigest, BackupRevision: checkpoint.BackupRevision, BackupID: checkpoint.BackupID, BackupReceiptPresent: checkpoint.BackupReceiptPresent, BackupContainerDigest: checkpoint.BackupContainerDigest, BackupManifestDigest: checkpoint.BackupManifestDigest}
	value = authenticateCheckpoint(capability, value)
	if err := gate.journal.Save(value); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrErasurePending
	}
	// The outer durable acknowledgement is the sole authority for deleting the
	// recovery envelope/key-state. A crash here replays this finalizer from the
	// acknowledged branch above without another Central acknowledgement.
	if finalizer, ok := gate.stopper.(eraseAcknowledgedFinalizer); ok {
		if err := finalizer.FinalizeAcknowledged(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return ErrErasurePending
		}
	}
	return ErrErased
}

// currentCleanupResult is optional: a managed owner whose purge result can
// change after the purge (EraseManagedData) reports the current one.
type currentCleanupResult interface {
	CurrentResult(context.Context) ([32]byte, error)
}

func validCapability(value Capability) bool {
	return value.TargetHandle != [32]byte{} && value.Credential != [32]byte{} && value.Generation > 0
}

func authenticateCheckpoint(capability Capability, value Checkpoint) Checkpoint {
	mac := hmac.New(sha256.New, capability.Credential[:])
	_, _ = mac.Write(checkpointPayload(value))
	copy(value.AuthenticationTag[:], mac.Sum(nil))
	return value
}

func verifyCheckpoint(capability Capability, value Checkpoint) bool {
	if value.Version != 1 || value.TargetHandle != capability.TargetHandle || value.Generation != capability.Generation || !validPhase(value.Phase) {
		return false
	}
	if (value.Phase == PhasePurged || value.Phase == PhaseAcknowledged) != (value.ResultDigest != [32]byte{}) {
		return false
	}
	if value.BackupReceiptPresent != (value.BackupContainerDigest != [32]byte{} && value.BackupManifestDigest != [32]byte{}) {
		return false
	}
	expected := authenticateCheckpoint(capability, Checkpoint{Version: value.Version, AccountID: value.AccountID, TargetHandle: value.TargetHandle, Generation: value.Generation, Phase: value.Phase, ResultDigest: value.ResultDigest, BackupRevision: value.BackupRevision, BackupID: value.BackupID, BackupReceiptPresent: value.BackupReceiptPresent, BackupContainerDigest: value.BackupContainerDigest, BackupManifestDigest: value.BackupManifestDigest})
	return hmac.Equal(expected.AuthenticationTag[:], value.AuthenticationTag[:])
}

func validPhase(value Phase) bool {
	return value == PhasePrepared || value == PhaseStopped || value == PhasePurged || value == PhaseAcknowledged
}

func checkpointPayload(value Checkpoint) []byte {
	result := append([]byte("Plainpost.SyncNodeCleanupCheckpoint.v1"), byte(value.Version))
	result = append(result, value.TargetHandle[:]...)
	var generation [8]byte
	binary.BigEndian.PutUint64(generation[:], value.Generation)
	result = append(result, generation[:]...)
	result = append(result, byte(len(value.Phase)))
	result = append(result, []byte(value.Phase)...)
	result = append(result, value.ResultDigest[:]...)
	result = append(result, value.AccountID[:]...)
	var revision [8]byte
	binary.BigEndian.PutUint64(revision[:], value.BackupRevision)
	result = append(result, revision[:]...)
	result = append(result, value.BackupID[:]...)
	if value.BackupReceiptPresent {
		result = append(result, 1)
	} else {
		result = append(result, 0)
	}
	result = append(result, value.BackupContainerDigest[:]...)
	result = append(result, value.BackupManifestDigest[:]...)
	return result
}

func cleanupResultDigest(capability Capability, purgeDigest [32]byte) [32]byte {
	value := sha256.New()
	_, _ = value.Write([]byte("Plainpost.SyncNodeCleanupResult.v1"))
	_, _ = value.Write(capability.TargetHandle[:])
	var generation [8]byte
	binary.BigEndian.PutUint64(generation[:], capability.Generation)
	_, _ = value.Write(generation[:])
	_, _ = value.Write(purgeDigest[:])
	var result [32]byte
	copy(result[:], value.Sum(nil))
	return result
}
