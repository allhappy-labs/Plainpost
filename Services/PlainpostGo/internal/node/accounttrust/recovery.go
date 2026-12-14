package accounttrust

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

// RecoveryCapability is the /v1/capabilities feature of a Node that serves
// POST /v1/recovery/chain and POST /v1/recovery/use.
const RecoveryCapability = "recovery_key.v1"

const (
	// maxRecoveryClockSkew bounds a chain request's issuedAt, as signed requests.
	maxRecoveryClockSkew = 5 * time.Minute
	// maxRecoveryUseAge bounds how old a use may be when it is first applied: a journalled
	// entry that never landed doesn't stay valid for as long as the head is unchanged.
	maxRecoveryUseAge = time.Hour
	// maxUnprovenRecoveryReads bounds chain reads for unproven requests, per tenant, per window.
	maxUnprovenRecoveryReads   = 30
	unprovenRecoveryReadWindow = time.Minute
)

// RecoveryChain answers a recovery key's read of the chain. proof is the key's
// signature over trust.RecoveryChainTranscript. An ID that is not one of the
// head's recovery keys, a wrong proof and a stale time all answer
// ErrNotFound, so this route says nothing about whether an account has a key.
func (authority *LocalAuthority) RecoveryChain(ctx context.Context, deviceID identity.DeviceID, issuedAt time.Time, proof []byte, after *trust.TrustCheckpoint, limit int) (ChainPage, error) {
	if held, err := authority.store.RecoveryRoutesHeld(ctx); err != nil {
		return ChainPage{}, err
	} else if held {
		return ChainPage{}, ErrNotFound
	}
	_, state, err := authority.loadServing(ctx)
	if err != nil {
		return ChainPage{}, err
	}
	now := authority.now()
	member, found := trust.MemberV2(state.Members, deviceID)
	if !found || authority.recoveryAudience == "" || trust.AuthorityV2(member) != trust.AuthorityRecovery || issuedAt.Before(now.Add(-maxRecoveryClockSkew)) || issuedAt.After(now.Add(maxRecoveryClockSkew)) || !account.VerifyProtocolSignature(account.OperationRecoveryChainVerify, account.RoleDeviceSigning, member.PublicBundle.SigningKey, trust.RecoveryChainTranscript(deviceID, authority.recoveryAudience, issuedAt), proof) {
		return ChainPage{}, ErrNotFound
	}
	return authority.Chain(ctx, after, limit)
}

// ConfirmRecoveryRoutes is a member device saying this restored Node's head is the head it holds:
// the session middleware has checked it is one. Only then do the recovery routes serve again.
func (authority *LocalAuthority) ConfirmRecoveryRoutes(ctx context.Context, head trust.TrustCheckpoint) error {
	authority.order.Lock()
	defer authority.order.Unlock()
	current, err := authority.store.Load(ctx)
	if err != nil {
		return err
	}
	if head != current.Checkpoint {
		return StaleParentError{Head: current.Checkpoint}
	}
	return authority.store.ConfirmRecoveryRoutes(ctx)
}

// RecoveryReceipt answers an applied use.
type RecoveryReceipt struct {
	DeviceID identity.DeviceID
	Head     trust.TrustCheckpoint
}

// UseRecoveryKey orders one use of a recovery key: a v2 recovery state the
// key signs itself, with its use evidence. Only the seed's holder can make
// it; anything without the head's recovery key's signature is ErrNotFound.
// The same entry again answers its receipt, since a device whose answer was
// lost holds no more words to rebuild it with. The use goes through apply
// like every trust change, so whatever holds the head holds this too.
func (authority *LocalAuthority) UseRecoveryKey(ctx context.Context, parent trust.TrustCheckpoint, entryWire []byte, label string) (RecoveryReceipt, error) {
	entry, err := trust.DecodeHistoryEntryV2(entryWire)
	if err != nil || entry.State.Transition.Kind != account.TransitionV2Recovery || entry.EvidenceKind() != trust.EvidenceRecoveryUseV2 || !trust.ValidNodeDeviceLabel(label) {
		return RecoveryReceipt{}, ErrInvalid
	}
	evidence, err := trust.DecodeRecoveryUseEvidenceV2(entry.Evidence)
	if err != nil {
		return RecoveryReceipt{}, ErrInvalid
	}
	// The key proves itself first, on the head alone: an unauthenticated request takes no
	// mutex and reads no chain until it has.
	head, previous, err := authority.loadServing(ctx)
	if err != nil {
		return RecoveryReceipt{}, err
	}
	if !trust.RecoveryUseSignerV2(previous, entry.State) {
		// It may be a repeat, whose key has already left the head. That needs the chain, so
		// unproven reads spend a budget; past it the answer leaves a real device's journal alone.
		if !authority.spendUnprovenRecoveryRead() {
			return RecoveryReceipt{}, ErrUnavailable
		}
		return authority.repeatedRecoveryUse(ctx, entry, evidence)
	}
	authority.order.Lock()
	defer authority.order.Unlock()
	if head, previous, err = authority.loadServing(ctx); err != nil {
		return RecoveryReceipt{}, err
	}
	if !trust.RecoveryUseSignerV2(previous, entry.State) {
		// Another request applied it, or moved the head, while this one waited.
		return authority.repeatedRecoveryUse(ctx, entry, evidence)
	}
	if parent != head.Checkpoint {
		return RecoveryReceipt{}, StaleParentError{Head: head.Checkpoint}
	}
	// A restored Node's head may hold a key since used or replaced.
	if held, err := authority.store.RecoveryRoutesHeld(ctx); err != nil {
		return RecoveryReceipt{}, err
	} else if held {
		return RecoveryReceipt{}, ErrNotFound
	}
	// Only a new apply is judged by its age: a repeat of one that landed still answers.
	now := authority.now()
	if evidence.IssuedAt.Before(now.Add(-maxRecoveryUseAge)) || evidence.IssuedAt.After(now.Add(maxRecoveryClockSkew)) {
		return RecoveryReceipt{}, ErrRefused
	}
	added, _ := trust.MemberV2(entry.State.Members, evidence.NewDeviceID)
	checkpoint := entry.Checkpoint()
	effects := JoinEffects{Label: label, LabelDevice: evidence.NewDeviceID, RecoveryNotice: &RecoveryNotice{
		EventID: "recovery-key-used:" + hex.EncodeToString(checkpoint.CommitDigest[:16]), Platform: added.Platform, At: now,
	}}
	written, err := authority.apply(ctx, head, trust.NodeValidationV2{Head: previous, RecoveryUse: true}, entry, effects)
	if err != nil {
		return RecoveryReceipt{}, err
	}
	return RecoveryReceipt{DeviceID: evidence.NewDeviceID, Head: written.Checkpoint}, nil
}

// repeatedRecoveryUse answers an entry the chain already holds, byte for byte; anything else is
// the same not-found as an unknown key.
func (authority *LocalAuthority) repeatedRecoveryUse(ctx context.Context, entry trust.HistoryEntryV2, evidence trust.RecoveryUseEvidenceV2) (RecoveryReceipt, error) {
	stored, err := authority.store.Commits(ctx)
	if err != nil {
		return RecoveryReceipt{}, ErrUnavailable
	}
	checkpoint := entry.Checkpoint()
	canonical, err := trust.EncodeHistoryEntryV2(entry)
	if err != nil {
		return RecoveryReceipt{}, ErrNotFound
	}
	for _, commit := range stored {
		if commit.Checkpoint == checkpoint && bytes.Equal(commit.EntryWire, canonical) {
			head, err := authority.store.Load(ctx)
			if err != nil {
				return RecoveryReceipt{}, err
			}
			return RecoveryReceipt{DeviceID: evidence.NewDeviceID, Head: head.Checkpoint}, nil
		}
	}
	return RecoveryReceipt{}, ErrNotFound
}

// spendUnprovenRecoveryRead spends one of this tenant's chain reads for requests no key has
// proved. An authority serves one account, so this is per tenant.
func (authority *LocalAuthority) spendUnprovenRecoveryRead() bool {
	now := authority.now()
	authority.mu.Lock()
	defer authority.mu.Unlock()
	if now.Sub(authority.unprovenReadsSince) >= unprovenRecoveryReadWindow {
		authority.unprovenReadsSince, authority.unprovenReads = now, 0
	}
	if authority.unprovenReads >= maxUnprovenRecoveryReads {
		return false
	}
	authority.unprovenReads++
	return true
}

// SignRecoveryReceipt signs a use's receipt.
func (authority *LocalAuthority) SignRecoveryReceipt(receipt RecoveryReceipt) (SignedDocument, error) {
	return authority.sign("node.recovery-receipt.v1", struct {
		AccountID string         `json:"accountID"`
		DeviceID  string         `json:"deviceID"`
		Epoch     string         `json:"epoch"`
		NodeID    string         `json:"nodeID"`
		TrustHead checkpointWire `json:"trustHead"`
	}{authority.account.String(), receipt.DeviceID.String(), encodeCheckpoint(receipt.Head).Epoch, authority.keys.NodeID.String(), encodeCheckpoint(receipt.Head)})
}

// RecoveryNotice tells the account's other devices, in the commit's own
// transaction, that a recovery key was used.
type RecoveryNotice struct {
	EventID string
	// Platform is the new device's platform. Its label is the finder's choice, so a push never says it.
	Platform string
	At       time.Time
}

func decodeProof(value string) ([]byte, error) {
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil || len(decoded) != 64 {
		return nil, ErrInvalid
	}
	return decoded, nil
}
