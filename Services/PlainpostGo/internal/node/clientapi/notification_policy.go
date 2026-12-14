package clientapi

import (
	"context"
	"errors"

	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// NotificationPolicyService is the narrow authenticated policy capability.
// The account is always derived from Principal; logical mailbox is the only
// caller-selectable identity and is opaque by construction.
type NotificationPolicyService interface {
	ReadNotificationPolicy(context.Context, sessionauth.Principal, NotificationPolicyReadRequest) (NotificationPolicyResult, error)
	UpdateNotificationPolicy(context.Context, sessionauth.Principal, NotificationPolicyUpdateRequest) (NotificationPolicyResult, error)
}

func (service *Service) ReadNotificationPolicy(ctx context.Context, principal sessionauth.Principal, request NotificationPolicyReadRequest) (NotificationPolicyResult, error) {
	if err := validatePrincipal(principal); err != nil || service == nil || service.policyStore == nil || service.currentAuthority == nil {
		return NotificationPolicyResult{}, serviceProblem(ProblemUnavailable)
	}
	if err := service.requireCurrentPolicyAuthority(ctx, principal); err != nil {
		return NotificationPolicyResult{}, err
	}
	state, err := service.policyStore.NotificationPolicyState(ctx, principal.AccountID, request.LogicalMailboxID)
	if err != nil {
		return NotificationPolicyResult{}, mapNotificationPolicyError(err)
	}
	return notificationPolicyResult(request.LogicalMailboxID, state), nil
}

func (service *Service) UpdateNotificationPolicy(ctx context.Context, principal sessionauth.Principal, request NotificationPolicyUpdateRequest) (NotificationPolicyResult, error) {
	if err := validatePrincipal(principal); err != nil || service == nil || service.policyStore == nil || service.currentAuthority == nil {
		return NotificationPolicyResult{}, serviceProblem(ProblemUnavailable)
	}
	if err := service.requireCurrentPolicyAuthority(ctx, principal); err != nil {
		return NotificationPolicyResult{}, err
	}
	if request.Clear && request.LogicalMailboxID == nil {
		return NotificationPolicyResult{}, serviceProblem(ProblemInvalidRequest)
	}
	update := notification.PolicyUpdate{Mailbox: request.LogicalMailboxID, Mode: notification.PolicyMode(request.Mode), Clear: request.Clear, Expected: uint16(request.ExpectedVersion), IdempotencyKey: request.IdempotencyKey, Device: principal.ClientID, Epoch: principal.TrustEpoch.Uint64()}
	state, err := service.policyStore.ApplyNotificationPolicy(ctx, principal.AccountID, update)
	if err != nil {
		return NotificationPolicyResult{}, mapNotificationPolicyError(err)
	}
	return notificationPolicyResult(request.LogicalMailboxID, state), nil
}

func (service *Service) requireCurrentPolicyAuthority(ctx context.Context, principal sessionauth.Principal) error {
	authority, err := service.currentAuthority.Load(ctx)
	if err != nil {
		return serviceProblem(ProblemUnavailable)
	}
	if authority.Checkpoint.Epoch.Uint64() != principal.TrustEpoch.Uint64() || authority.Checkpoint.Revision == 0 || len(authority.CommitWire) == 0 {
		return serviceProblem(ProblemConflict)
	}
	return nil
}

func notificationPolicyResult(mailbox *identity.LogicalMailboxID, state notification.PolicyState) NotificationPolicyResult {
	return NotificationPolicyResult{LogicalMailboxID: mailbox, Mode: NotificationPolicyMode(state.Mode), Version: uint64(state.Version), ScopeVersion: uint64(state.ScopeVersion), Override: state.Override}
}

func mapNotificationPolicyError(err error) error {
	if errors.Is(err, notification.ErrConflict) {
		return serviceProblem(ProblemConflict)
	}
	return serviceProblem(ProblemUnavailable)
}

var _ NotificationPolicyService = (*Service)(nil)
