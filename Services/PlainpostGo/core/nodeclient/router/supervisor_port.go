package router

import "context"

// The supervisor's port (reach.Router, NodeReachabilityIntentRouting): the names its passes call. Router satisfies
// it, so the reachability supervisor drives this router directly (supervisor_port_test.go pins it).

// RerouteUnstartedDirectIntents is RerouteUnstarted under the supervisor's name.
func (r *Router) RerouteUnstartedDirectIntents(ctx context.Context, account string) (int, error) {
	return r.RerouteUnstarted(ctx, account)
}

// SettleAdmittedIntents is SettleAdmitted under the supervisor's name.
func (r *Router) SettleAdmittedIntents(ctx context.Context, account string) {
	r.SettleAdmitted(ctx, account)
}
