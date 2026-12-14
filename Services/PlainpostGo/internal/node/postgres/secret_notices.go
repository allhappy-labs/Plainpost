package postgres

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
)

// secretStateChannel is the channel 0100's triggers notify on every
// committed change of a tenant's secret key state and every update or
// delete of one of its secrets: the tenant ID, or "*" for a TRUNCATE.
const secretStateChannel = "plainpost_secret_state"

// FollowSecretNotices keeps every secret store this repository opened in
// step with every process's secret-state writes until ctx ends (see
// secrets.StateNotices): it LISTENs for 0100's notices on a connection of
// its own. While it follows, a store keeps its validated key state and its
// write-once envelopes between reads; whenever it starts or stops following
// every store drops what it kept. The caller starts it only once the schema
// carries 0100 (Ready passed).
func (r *Repository) FollowSecretNotices(ctx context.Context) {
	if r == nil || r.raw == nil || r.secretNotices == nil {
		return
	}
	notices := r.secretNotices
	r.followNotices(ctx, secretStateChannel, notices.StartFollowing, notices.StopFollowing, notices.Notice)
}

// SecretNotices is the notices every secret store of this repository
// follows (tests).
func (r *Repository) SecretNotices() *secrets.StateNotices { return r.secretNotices }
