package clientapi

import (
	"context"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
)

// ProviderSyncService is an optional authenticated capability. The request
// only wakes the already-owned provider workers; it cannot select a provider,
// mailbox, or runtime generation from the client.
type ProviderSyncService interface {
	RequestProviderSync(context.Context, sessionauth.Principal, ProviderSyncRequest) error
}

func (service *Service) RequestProviderSync(ctx context.Context, principal sessionauth.Principal, _ ProviderSyncRequest) error {
	if service == nil || service.providerSync == nil || ctx == nil || principal.AccountID.IsZero() || principal.ClientID.IsZero() || principal.NodeID.IsZero() || principal.TrustEpoch == 0 {
		return serviceProblem(ProblemUnavailable)
	}
	wakeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := service.providerSync(wakeCtx, principal.AccountID); err != nil {
		return serviceProblem(ProblemUnavailable)
	}
	return nil
}

var _ ProviderSyncService = (*Service)(nil)
