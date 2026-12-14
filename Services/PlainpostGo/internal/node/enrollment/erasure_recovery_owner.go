package enrollment

import (
	"context"
	"errors"

	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/nodeenrollment"
)

// ErasureRootPurger is the only post-recovery database capability this owner
// needs. It cannot inspect SQL, installation ciphertext, or master keys.
type ErasureRootPurger interface {
	PurgeSecretsAndRoot(context.Context, identity.AccountID) error
}

// ErasureRecoveryFinalizer removes the narrow encrypted recovery envelope and
// the database-held key state only after the outer cleanup acknowledgement is
// durable. It deliberately has no path or mounted-master-key capability.
type ErasureRecoveryFinalizer interface {
	FinalizeErasureRecovery(context.Context, [32]byte) error
}

// ErasureRecoveryStore is the external cleanup-only envelope owner. It is
// deliberately narrower than the installation store so the recovery saga can
// continue after the mail database is dropped.
type ErasureRecoveryStore interface {
	Load(context.Context) (secrets.ErasureRecovery, error)
	Save(context.Context, secrets.ErasureRecovery) error
	Clear(context.Context) error
}

// ErasureRecoveryOwner turns one active v3 installation into the encrypted
// cleanup-only state exactly once, or reloads that state after a crash before
// applying the account-scoped secret/root purge.
type ErasureRecoveryOwner struct {
	installation *PostgresInstallationStateStore
	purger       ErasureRootPurger
	finalizer    ErasureRecoveryFinalizer
	account      identity.AccountID
	target       [32]byte
	generation   uint64
	recoveryHash [32]byte
	external     ErasureRecoveryStore
	operation    chan struct{}
}

func NewExternalErasureRecoveryOwner(installation *PostgresInstallationStateStore, purger ErasureRootPurger, external ErasureRecoveryStore, account identity.AccountID, target [32]byte, generation uint64, recoveryHash [32]byte) (*ErasureRecoveryOwner, error) {
	owner, err := NewErasureRecoveryOwner(installation, purger, account, target, generation, recoveryHash)
	if err != nil || external == nil {
		return nil, errors.New("erase recovery dependencies are incomplete")
	}
	owner.external = external
	return owner, nil
}

func NewErasureRecoveryOwner(installation *PostgresInstallationStateStore, purger ErasureRootPurger, account identity.AccountID, target [32]byte, generation uint64, recoveryHash [32]byte) (*ErasureRecoveryOwner, error) {
	if installation == nil || purger == nil || account.IsZero() || target == [32]byte{} || generation == 0 || recoveryHash == [32]byte{} {
		return nil, errors.New("erase recovery dependencies are incomplete")
	}
	owner := &ErasureRecoveryOwner{installation: installation, purger: purger, account: account, target: target, generation: generation, recoveryHash: recoveryHash, operation: make(chan struct{}, 1)}
	if finalizer, ok := interface{}(installation.secrets).(ErasureRecoveryFinalizer); ok {
		owner.finalizer = finalizer
	}
	return owner, nil
}

// PurgeAccount satisfies lifecycle.EraseManagedData's Secrets dependency. It
// never returns a recovery credential or accepts a caller-selected revision.
func (owner *ErasureRecoveryOwner) PurgeAccount(ctx context.Context, account identity.AccountID) error {
	if owner == nil || ctx == nil || ctx.Err() != nil {
		return secrets.ErrUnavailable
	}
	if account != owner.account {
		return secrets.ErrConflict
	}
	if err := owner.acquire(ctx); err != nil {
		return err
	}
	defer owner.release()
	recovery, err := owner.loadOrTransform(ctx)
	if err != nil {
		return err
	}
	defer wipeErasureRecovery(&recovery)
	if err := owner.purger.PurgeSecretsAndRoot(ctx, account); err != nil {
		return err
	}
	return nil
}

// LoadRecovery is the typed bootstrap path used before building a resumed
// saga. Its returned credential is the caller's one deliberate in-memory copy.
func (owner *ErasureRecoveryOwner) LoadRecovery(ctx context.Context) (secrets.ErasureRecovery, error) {
	if owner == nil || ctx == nil || ctx.Err() != nil {
		return secrets.ErasureRecovery{}, secrets.ErrUnavailable
	}
	if err := owner.acquire(ctx); err != nil {
		return secrets.ErasureRecovery{}, err
	}
	defer owner.release()
	var recovery secrets.ErasureRecovery
	var err error
	if owner.external != nil {
		recovery, err = owner.external.Load(ctx)
	} else {
		recovery, err = owner.installation.secrets.LoadErasureRecovery(ctx)
	}
	if err != nil {
		return secrets.ErasureRecovery{}, err
	}
	if !owner.matchesDigest(recovery) {
		wipeErasureRecovery(&recovery)
		return secrets.ErasureRecovery{}, secrets.ErrConflict
	}
	return recovery, nil
}

// FinalizeAcknowledged is safe to retry after a crash: it has no effect once
// the exact recovery envelope has been removed. RestoreGate invokes it only
// after durably recording its outer acknowledged checkpoint.
func (owner *ErasureRecoveryOwner) FinalizeAcknowledged(ctx context.Context) error {
	if owner == nil || ctx == nil || ctx.Err() != nil {
		return secrets.ErrUnavailable
	}
	if err := owner.acquire(ctx); err != nil {
		return err
	}
	defer owner.release()
	if owner.external != nil {
		return owner.external.Clear(ctx)
	}
	if owner.finalizer == nil {
		return secrets.ErrUnavailable
	}
	return owner.finalizer.FinalizeErasureRecovery(ctx, owner.recoveryHash)
}

func (owner *ErasureRecoveryOwner) loadOrTransform(ctx context.Context) (secrets.ErasureRecovery, error) {
	var recovery secrets.ErasureRecovery
	var err error
	if owner.external != nil {
		recovery, err = owner.external.Load(ctx)
	} else {
		recovery, err = owner.installation.secrets.LoadErasureRecovery(ctx)
	}
	if err == nil {
		if !owner.matchesDigest(recovery) {
			wipeErasureRecovery(&recovery)
			return secrets.ErasureRecovery{}, secrets.ErrConflict
		}
		return recovery, nil
	}
	if owner.external != nil && !errors.Is(err, secrets.ErrNotFound) {
		return secrets.ErasureRecovery{}, err
	}
	// A decoder error is not permission to rewrite. Only a separately decoded,
	// canonical active installation establishes that this is pre-transform.
	state, loadErr := owner.installation.Load(ctx)
	if loadErr != nil || state.Active == nil {
		return secrets.ErasureRecovery{}, secrets.ErrCorrupt
	}
	defer wipeRecoveryInstallationState(&state)
	capability, capabilityErr := nodeenrollment.DecodeCleanupCapability(state.Active.CleanupCapabilityWire)
	if capabilityErr != nil || capability.AccountID != owner.account || capability.TargetHandle != owner.target || capability.DeletionGeneration != owner.generation || capability.CleanupCredential == [32]byte{} {
		capability = nodeenrollment.CleanupCapabilityV1{}
		return secrets.ErasureRecovery{}, secrets.ErrConflict
	}
	credential := capability.CleanupCredential
	capability = nodeenrollment.CleanupCapabilityV1{}
	recovery = secrets.ErasureRecovery{AccountID: owner.account, TargetHandle: owner.target, Credential: credential, Generation: owner.generation}
	for i := range credential {
		credential[i] = 0
	}
	if owner.external != nil {
		if err := owner.external.Save(ctx, recovery); err != nil {
			return secrets.ErasureRecovery{}, err
		}
	} else {
		var transformErr error
		recovery, transformErr = owner.installation.ReplaceActiveWithErasureRecovery(ctx, state.Revision)
		if transformErr != nil {
			return secrets.ErasureRecovery{}, transformErr
		}
	}
	if !owner.matchesDigest(recovery) {
		wipeErasureRecovery(&recovery)
		return secrets.ErasureRecovery{}, secrets.ErrConflict
	}
	return recovery, nil
}

func (owner *ErasureRecoveryOwner) matches(recovery secrets.ErasureRecovery) bool {
	return recovery.AccountID == owner.account && recovery.TargetHandle == owner.target && recovery.Generation == owner.generation && recovery.Credential != [32]byte{}
}

func (owner *ErasureRecoveryOwner) matchesDigest(recovery secrets.ErasureRecovery) bool {
	if !owner.matches(recovery) {
		return false
	}
	digest, err := secrets.ErasureRecoveryDigest(recovery)
	return err == nil && digest == owner.recoveryHash
}

func wipeErasureRecovery(value *secrets.ErasureRecovery) {
	if value != nil {
		*value = secrets.ErasureRecovery{}
	}
}

func (owner *ErasureRecoveryOwner) acquire(ctx context.Context) error {
	if ctx == nil {
		return secrets.ErrUnavailable
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case owner.operation <- struct{}{}:
		return nil
	default:
		return secrets.ErrConflict
	}
}

func (owner *ErasureRecoveryOwner) release() { <-owner.operation }
