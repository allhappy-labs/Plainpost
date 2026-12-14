package postgres

import (
	"context"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// tenantDirectoryChannel is the channel 0095's triggers notify on every
// committed change of a directory record: the tenant ID, and for a
// node_tenants row a space and its origin (the old and the new one).
const tenantDirectoryChannel = "plainpost_tenant_directory"

// Follow retry pacing: a lost listen connection is re-opened after
// tenantDirectoryFollowRetry, doubling to tenantDirectoryFollowRetryMax.
// While following, a connection quiet for tenantDirectoryFollowCheck is
// pinged.
const (
	tenantDirectoryFollowRetry    = time.Second
	tenantDirectoryFollowRetryMax = 30 * time.Second
	tenantDirectoryFollowCheck    = time.Minute
)

// FollowTenantDirectory keeps directory's cache in step with every process's
// directory writes until ctx ends: it LISTENs for 0095's notices on a
// connection of its own and drops each changed tenant's entries (and its
// old and new hosts) as a notice arrives, so while it follows, a hit is
// cached for followTTL instead of the directory's short TTL. Notices are
// sent on commit by the database, whichever process or tool wrote the row.
//
// Whenever it starts or stops following (a lost connection) it drops every
// entry: a notice may have been missed while not listening. A lookup that
// raced a notice is not cached. The caller starts it only once the schema
// carries 0095 (Ready passed); before that, and whenever the connection is
// lost, the directory keeps its short TTL.
func (r *Repository) FollowTenantDirectory(ctx context.Context, directory *TenantDirectory, followTTL time.Duration) {
	if r == nil || r.raw == nil || directory == nil || followTTL <= 0 {
		return
	}
	r.followNotices(ctx, tenantDirectoryChannel, func() { directory.startFollowing(followTTL) }, directory.stopFollowing, directory.notice)
}

// followNotices LISTENs on channel on a connection of its own until ctx
// ends, re-opening a lost one after tenantDirectoryFollowRetry (doubling to
// tenantDirectoryFollowRetryMax). start runs once LISTEN took effect, notice
// for each payload, and stop when the connection is lost.
func (r *Repository) followNotices(ctx context.Context, channel string, start, stop func(), notice func(string)) {
	retry := tenantDirectoryFollowRetry
	for ctx.Err() == nil {
		if r.followNoticesOnce(ctx, channel, start, stop, notice) {
			retry = tenantDirectoryFollowRetry
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(retry):
		}
		retry = min(2*retry, tenantDirectoryFollowRetryMax)
	}
}

// followNoticesOnce follows on one connection until it fails; true when it
// followed at all.
func (r *Repository) followNoticesOnce(ctx context.Context, channel string, start, stop func(), notice func(string)) bool {
	pooled, err := r.raw.Acquire(ctx)
	if err != nil {
		return false
	}
	// The listening connection leaves the pool for good: it is never handed
	// to another caller with LISTEN state, and it does not hold a pool slot.
	conn := pooled.Hijack()
	defer conn.Close(context.WithoutCancel(ctx))
	if _, err := conn.Exec(ctx, "LISTEN "+channel); err != nil {
		return false
	}
	start()
	defer stop()
	for {
		waitCtx, cancel := context.WithTimeout(ctx, tenantDirectoryFollowCheck)
		notification, err := conn.WaitForNotification(waitCtx)
		quiet := err != nil && ctx.Err() == nil && waitCtx.Err() != nil
		cancel()
		if err == nil {
			notice(notification.Payload)
			continue
		}
		if !quiet {
			return true
		}
		// No notice for a while: prove the connection still answers, so a
		// silently lost one (a half-open TCP connection) is not trusted.
		pingCtx, cancel := context.WithTimeout(ctx, tenantDirectoryFollowCheck/4)
		err = conn.Ping(pingCtx)
		cancel()
		if err != nil {
			return true
		}
	}
}

// startFollowing drops every entry (a change may have been missed before
// LISTEN took effect) and caches later hits for followTTL.
func (d *TenantDirectory) startFollowing(followTTL time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.forgetAllLocked()
	d.following, d.followTTL = true, followTTL
}

// stopFollowing drops every entry, which may have been cached for the
// follow TTL, and goes back to the short TTL.
func (d *TenantDirectory) stopFollowing() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.forgetAllLocked()
	d.following = false
}

func (d *TenantDirectory) forgetAllLocked() {
	d.generation++
	clear(d.byHost)
	clear(d.byID)
	d.misses = 0
}

// notice applies one 0095 payload: "<tenant ID>" or "<tenant ID> <origin>".
// A payload it cannot read drops every entry.
func (d *TenantDirectory) notice(payload string) {
	text, origin, hasOrigin := strings.Cut(payload, " ")
	id, err := tenant.ParseID(text)
	d.mu.Lock()
	defer d.mu.Unlock()
	if err != nil {
		d.forgetAllLocked()
		return
	}
	d.forgetLocked(id)
	if hasOrigin && origin != "" {
		d.forgetHostLocked(origin)
	}
}
