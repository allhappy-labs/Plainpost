package enrollment

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"

	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/nodeenrollment"
)

// PostgresInstallationStateStore is the narrow installation owner used by
// EnrollmentService. It never exposes SQL, a SecretRef, or a transaction.
type PostgresInstallationStateStore struct {
	secrets *secrets.PostgresSecretStore
}

func NewPostgresInstallationStateStore(store *secrets.PostgresSecretStore) (*PostgresInstallationStateStore, error) {
	if store == nil {
		return nil, secrets.ErrUnavailable
	}
	return &PostgresInstallationStateStore{secrets: store}, nil
}

var _ InstallationStateStore = (*PostgresInstallationStateStore)(nil)

func (store *PostgresInstallationStateStore) Load(ctx context.Context) (InstallationState, error) {
	record, err := store.secrets.LoadInstallation(ctx)
	return decodeInstallationRecord(record, err)
}

func (store *PostgresInstallationStateStore) LoadOrInitialize(ctx context.Context) (InstallationState, error) {
	identity, err := GenerateIdentity(rand.Reader)
	if err != nil {
		return InstallationState{}, secrets.ErrUnavailable
	}
	initial, err := encodeInstallationState(InstallationState{Revision: 1, Identity: identity})
	if err != nil {
		return InstallationState{}, secrets.ErrCorrupt
	}
	defer wipe(initial)
	record, err := store.secrets.LoadOrInitializeInstallation(ctx, initial)
	return decodeInstallationRecord(record, err)
}

func (store *PostgresInstallationStateStore) BindBootstrap(ctx context.Context, revision uint64, binding BootstrapState) (InstallationState, error) {
	current, err := store.load(ctx)
	if err != nil {
		return InstallationState{}, err
	}
	next, changed, err := bindBootstrapInstallationState(current, revision, binding)
	if err != nil || !changed {
		return next, err
	}
	wire, err := encodeInstallationState(next)
	if err != nil {
		return InstallationState{}, secrets.ErrCorrupt
	}
	defer wipe(wire)
	record, err := store.secrets.CompareAndSwapInstallation(ctx, revision, wire)
	if errors.Is(err, secrets.ErrConflict) {
		return InstallationState{}, ErrConflict
	}
	return decodeInstallationRecord(record, err)
}

func bindBootstrapInstallationState(current InstallationState, revision uint64, binding BootstrapState) (InstallationState, bool, error) {
	if !validState(current) || current.Revision != revision || current.Active != nil || binding.Consumed || !validBootstrapState(binding, current.Identity) {
		return InstallationState{}, false, ErrConflict
	}
	if current.Bootstrap != nil {
		if *current.Bootstrap == binding {
			return cloneInstallationState(current), false, nil
		}
		return InstallationState{}, false, ErrConflict
	}
	next := cloneInstallationState(current)
	next.Revision++
	next.Bootstrap = cloneBootstrap(&binding)
	return next, true, nil
}

func (store *PostgresInstallationStateStore) load(ctx context.Context) (InstallationState, error) {
	return store.Load(ctx)
}

// ReplaceActiveWithErasureRecovery derives recovery authority only from the
// exact canonical active state. It never accepts caller-provided account or
// cleanup fields, and binds the secrets transform to the same canonical bytes.
func (store *PostgresInstallationStateStore) ReplaceActiveWithErasureRecovery(ctx context.Context, revision uint64) (secrets.ErasureRecovery, error) {
	state, err := store.load(ctx)
	if err != nil || state.Revision != revision || state.Active == nil {
		return secrets.ErasureRecovery{}, ErrConflict
	}
	defer wipeRecoveryInstallationState(&state)
	capability, err := nodeenrollment.DecodeCleanupCapability(state.Active.CleanupCapabilityWire)
	if err != nil || capability.AccountID != state.Active.AccountID || capability.NodeDeviceID != state.Active.NodeID || capability.TargetHandle == [32]byte{} || capability.CleanupCredential == [32]byte{} || capability.DeletionGeneration == 0 {
		return secrets.ErasureRecovery{}, ErrConflict
	}
	canonical, err := encodeInstallationState(state)
	if err != nil {
		return secrets.ErasureRecovery{}, secrets.ErrCorrupt
	}
	defer wipe(canonical)
	recovery := secrets.ErasureRecovery{AccountID: capability.AccountID, TargetHandle: capability.TargetHandle, Credential: capability.CleanupCredential, Generation: capability.DeletionGeneration}
	defer func() {
		capability = nodeenrollment.CleanupCapabilityV1{}
	}()
	if err := store.secrets.ReplaceInstallationDigestBoundErasureRecovery(ctx, revision, sha256.Sum256(canonical), recovery); err != nil {
		return secrets.ErasureRecovery{}, err
	}
	return recovery, nil
}

func wipeRecoveryInstallationState(state *InstallationState) {
	if state == nil || state.Active == nil {
		return
	}
	active := state.Active
	for _, wire := range [][]byte{active.TrustCommitWire, active.EvidenceWire, active.CleanupCapabilityWire} {
		wipe(wire)
	}
	*active = ActiveState{}
	state.Identity = Identity{}
	state.Active = nil
	if state.Bootstrap != nil {
		*state.Bootstrap = BootstrapState{}
		state.Bootstrap = nil
	}
}

func decodeInstallationRecord(record secrets.InstallationRecord, err error) (InstallationState, error) {
	if err != nil {
		return InstallationState{}, err
	}
	defer wipe(record.Plaintext)
	state, decodeErr := decodeInstallationState(record.Revision, record.Plaintext)
	if errors.Is(decodeErr, ErrPreCleanupInstallation) {
		return InstallationState{}, ErrPreCleanupInstallation
	}
	if decodeErr != nil {
		return InstallationState{}, secrets.ErrCorrupt
	}
	return cloneInstallationState(state), nil
}

func cloneInstallationState(value InstallationState) InstallationState {
	result := value
	result.Active = cloneActive(value.Active)
	result.Bootstrap = cloneBootstrap(value.Bootstrap)
	return result
}

func cloneActive(value *ActiveState) *ActiveState {
	if value == nil {
		return nil
	}
	result := *value
	result.TrustCommitWire = append([]byte(nil), value.TrustCommitWire...)
	result.EvidenceWire = append([]byte(nil), value.EvidenceWire...)
	result.CleanupCapabilityWire = append([]byte(nil), value.CleanupCapabilityWire...)
	return &result
}
