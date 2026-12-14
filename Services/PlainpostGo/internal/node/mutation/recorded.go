package mutation

import (
	"context"
	"errors"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// A recorded mutation is one whose first child receipt is durable: Apply verified its
// signature, recorded the exact canonical bytes, and (for a draft save) wrote the draft
// row, but did not finish: it was not yet its mailbox's head, the Node restarted, or its
// run ended before the provider. From that point the Node itself drives it to its end
// (RunRecorded, from the client API's recorded-mutation driver), so a device that sees
// "recorded" may rely on it without replaying. Before it, nothing is promised.

// RecordedPreflighter is the verifier's half of a recorded run: it recreates the signed
// parent from canonical bytes exactly as Preflight does, without the signature check.
// RunRecorded uses it only for bytes whose receipt proves Preflight already accepted them.
type RecordedPreflighter interface {
	PreflightRecorded(context.Context, sessionauth.Principal, []byte) (VerifiedParent, error)
}

// RecordedSignerChecker is the verifier's other half of a recorded run: whether the device
// that signed it is still a member of the account's current trust head (at the trust epoch
// it signed under). A revocation keeps the epoch, so the principal's shape alone can't
// tell. ok false is definitive; an error is not (the head couldn't be read).
type RecordedSignerChecker interface {
	CurrentRecordedSigner(context.Context, sessionauth.Principal) (bool, error)
}

// RecordedSignerResolver is the verifier's third half: the recorded signer's principal
// as the current trust head has it (its person), which the receipt does not keep, so a
// recorded run's activity names the same person a live request would.
type RecordedSignerResolver interface {
	RecordedSigner(context.Context, sessionauth.Principal) (sessionauth.Principal, bool, error)
}

// revokedSignerOutcome ends a recorded mutation whose device was revoked before the Node
// ran it: refused, nothing sent.
var revokedSignerOutcome = provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodePermissionDenied, SentCopy: provider.SentCopyNotApplicable}

// unfinishedLister lists an account's recorded, unfinished child receipts (the
// repository's; test journals may lack it).
type unfinishedLister interface {
	UnfinishedOperations(context.Context, identity.AccountID, int) ([]mail.OperationJournal, error)
}

// RecordedMutation is one recorded, unfinished signed mutation: its exact bytes and the
// device that signed them, at the trust epoch it signed under.
type RecordedMutation struct {
	Canonical        []byte
	SignerDeviceID   identity.DeviceID
	SignerTrustEpoch identity.TrustEpoch
}

// recordedListLimit bounds one driver pass; a later pass sees the rest.
const recordedListLimit = 256

// UnfinishedRecorded lists the account's recorded mutations that have not finished and
// never reached the provider, oldest first, one per signed parent. A receipt that started
// at the provider is the runtime recovery's (reconciliation), never re-driven here; one
// without a signer (an observed outcome) is not a device's mutation.
func (service *Service) UnfinishedRecorded(ctx context.Context) ([]RecordedMutation, error) {
	if service == nil || ctx == nil {
		return nil, ErrInvalidRequest
	}
	lister, ok := service.store.(unfinishedLister)
	if !ok {
		return nil, nil
	}
	entries, err := lister.UnfinishedOperations(ctx, service.account, recordedListLimit)
	if err != nil {
		return nil, mapJournalError(err)
	}
	seen := make(map[[32]byte]bool, len(entries))
	result := make([]RecordedMutation, 0, len(entries))
	for _, entry := range entries {
		if entry.SignerDeviceID.IsZero() || entry.ProviderStartedAt != nil || len(entry.Canonical) == 0 || seen[entry.Digest] {
			continue
		}
		seen[entry.Digest] = true
		result = append(result, RecordedMutation{Canonical: append([]byte(nil), entry.Canonical...), SignerDeviceID: entry.SignerDeviceID, SignerTrustEpoch: entry.SignerTrustEpoch})
	}
	return result, nil
}

// Recorded reports whether canonical's first child receipt is durable for principal (the
// signer): from then on the Node drives it to its end. Errors other than "not recorded"
// propagate.
func (service *Service) Recorded(ctx context.Context, principal sessionauth.Principal, canonical []byte) (bool, error) {
	parent, err := service.recordedParent(ctx, principal, canonical)
	if err != nil {
		return false, err
	}
	_, found, err := service.recordedFirstChild(ctx, principal, canonical, parent)
	return found, err
}

// RunRecorded continues a recorded mutation exactly as an exact replay would (Apply)
// but without re-verifying its signature, which only the device's live session can do:
// its first child receipt, recorded after Apply verified those bytes for that signer, is
// the proof. Bytes with no such receipt are refused (ErrUnauthorized), so this never
// admits a mutation of its own. The signer must still be a member of the current trust
// head: a device revoked since never has its mutation run; its unfinished receipt ends
// with nothing sent (refuseRecorded).
func (service *Service) RunRecorded(ctx context.Context, principal sessionauth.Principal, canonical []byte) (provider.OperationOutcome, error) {
	if service != nil && ctx != nil {
		if resolver, ok := service.verifier.(RecordedSignerResolver); ok {
			// A signer no longer current keeps its receipt's principal; CurrentRecordedSigner
			// below refuses its run.
			if resolved, current, err := resolver.RecordedSigner(ctx, principal); err == nil && current && resolved.ClientID == principal.ClientID && resolved.TrustEpoch == principal.TrustEpoch {
				principal = resolved
			}
		}
	}
	parent, err := service.recordedParent(ctx, principal, canonical)
	if err != nil {
		return provider.OperationOutcome{}, err
	}
	if _, found, err := service.recordedFirstChild(ctx, principal, canonical, parent); err != nil {
		return provider.OperationOutcome{}, err
	} else if !found {
		return provider.OperationOutcome{}, ErrUnauthorized
	}
	checker, ok := service.verifier.(RecordedSignerChecker)
	if !ok {
		return provider.OperationOutcome{}, ErrUnauthorized
	}
	current, err := checker.CurrentRecordedSigner(ctx, principal)
	if err != nil {
		if ctx.Err() != nil {
			return provider.OperationOutcome{}, ctx.Err()
		}
		return provider.OperationOutcome{}, ErrProviderUnavailable
	}
	lane := service.lanes[parent.LogicalMailbox]
	lane.mu.Lock()
	defer lane.mu.Unlock()
	record := service.withActivity(ctx, canonical, parent)
	if !current {
		return record(service.refuseRecorded(ctx, canonical, parent))
	}
	return record(service.applyParent(ctx, principal, canonical, parent))
}

// refuseRecorded ends a revoked signer's recorded mutation without running it: its first
// unfinished child receipt that never reached the provider is rejected (a prepared draft
// is put back in the same transaction) and the parent ends as refused. Children already
// terminal keep their outcome; one that reached the provider stays recovery's.
func (service *Service) refuseRecorded(ctx context.Context, canonical []byte, parent VerifiedParent) (provider.OperationOutcome, error) {
	digest := mail.Digest(canonical)
	for ordinal := 0; ordinal < parent.ChildCount; ordinal++ {
		stored, err := service.store.Read(ctx, service.account, deterministicChildOperationID(service.account, parent.IdempotencyKey, ordinal))
		if errors.Is(err, mail.ErrNotFound) {
			break // never recorded: never ran
		}
		if err != nil {
			return provider.OperationOutcome{}, mapJournalError(err)
		}
		if stored.Digest != digest {
			return provider.OperationOutcome{}, ErrConflict
		}
		if stored.State.Terminal() {
			outcome, err := storedOutcome(stored)
			if err != nil {
				return provider.OperationOutcome{}, ErrConflict
			}
			if outcome.State != provider.OutcomeApplied {
				return service.completeParent(ctx, parent.IdempotencyKey, outcome)
			}
			continue
		}
		if stored.State == mail.OperationReconciling || stored.ProviderStartedAt != nil {
			return provider.OperationOutcome{}, ErrReconciliationRequired
		}
		if _, err := service.rejectUnstartedOperation(ctx, stored); err != nil {
			return provider.OperationOutcome{}, err
		}
		break
	}
	return service.completeParent(ctx, parent.IdempotencyKey, revokedSignerOutcome)
}

func (service *Service) recordedParent(ctx context.Context, principal sessionauth.Principal, canonical []byte) (VerifiedParent, error) {
	if service == nil || ctx == nil || len(canonical) == 0 || len(canonical) > maximumCanonicalBytes {
		return VerifiedParent{}, ErrInvalidRequest
	}
	if !service.acceptsPrincipal(principal) {
		return VerifiedParent{}, ErrUnauthorized
	}
	preflighter, ok := service.verifier.(RecordedPreflighter)
	if !ok {
		return VerifiedParent{}, ErrUnauthorized
	}
	parent, err := preflighter.PreflightRecorded(ctx, principal, append([]byte(nil), canonical...))
	if err != nil {
		if ctx.Err() != nil {
			return VerifiedParent{}, ctx.Err()
		}
		return VerifiedParent{}, ErrUnauthorized
	}
	if parent.LogicalMailbox == (identity.LogicalMailboxID{}) || parent.AuthorityEpoch == 0 || parent.IdempotencyKey == "" || parent.ChildCount < 1 || parent.ChildCount > 200 {
		return VerifiedParent{}, ErrUnauthorized
	}
	if _, exists := service.lanes[parent.LogicalMailbox]; !exists {
		return VerifiedParent{}, ErrUnauthorized
	}
	return parent, nil
}

// recordedFirstChild is the first child's receipt when it holds exactly these bytes for
// this signer.
func (service *Service) recordedFirstChild(ctx context.Context, principal sessionauth.Principal, canonical []byte, parent VerifiedParent) (mail.OperationJournal, bool, error) {
	stored, err := service.store.Read(ctx, service.account, deterministicChildOperationID(service.account, parent.IdempotencyKey, 0))
	if errors.Is(err, mail.ErrNotFound) {
		return mail.OperationJournal{}, false, nil
	}
	if err != nil {
		return mail.OperationJournal{}, false, mapJournalError(err)
	}
	if stored.Digest != mail.Digest(canonical) || stored.SignerDeviceID != principal.ClientID || stored.SignerTrustEpoch != principal.TrustEpoch || stored.LogicalMailbox != parent.LogicalMailbox {
		return mail.OperationJournal{}, false, nil
	}
	return stored, true, nil
}
