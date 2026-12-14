package ffi

import (
	"context"
	"math/rand/v2"
	"strconv"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/bootstrapkeys"
	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// #87 (backup-root design §6): the core keeps the account bootstrap manifest current. A writer with
// Config.centralOrigin fetches Central's response on bootstrapkeys' schedule and keeps a newer one in the store's
// carried meta; BootstrapManifestStatus reads what is held, on a reader or a writer.

// The trust and the clock, package vars so tests can pin a test root and a time before Open.
var (
	bootstrapKeysTrust = bootstrapkeys.Production
	bootstrapKeysNow   = time.Now
	bootstrapKeysPoll  = time.Hour
)

// bootstrapKeysLoops: each core's running refresh loop, by the store it runs on.
var bootstrapKeysLoops sync.Map // *core → *sqlite.DB

func init() {
	registerRead(readSpec{Kind: api.BootstrapManifestStatusKind, Has: func(r api.Request) bool { return r.BootstrapManifestStatus != nil },
		Uncancelled: always, // reads_uncancelled_test.go: one keyed meta row
		Answer: func(ctx context.Context, db *sqlite.DB, _ api.Request) (api.Result, error) {
			return bootstrapManifestStatus(ctx, db, bootstrapKeysNow())
		},
	})
}

func bootstrapManifestStatus(ctx context.Context, db *sqlite.DB, now time.Time) (api.Result, error) {
	trust, err := bootstrapKeysTrust()
	if err != nil {
		return api.Result{}, err
	}
	status, err := bootstrapkeys.ReadStatus(ctx, db, trust, now)
	if err != nil {
		return api.Result{}, err
	}
	result := &api.BootstrapManifestStatusResult{
		Source:          api.BootstrapManifestSource(status.Source),
		ManifestVersion: strconv.FormatUint(status.Version, 10),
		NotBefore:       status.NotBefore.Unix(),
		ExpiresAt:       status.ExpiresAt.Unix(),
		Valid:           status.Valid,
		NeedsUpdate:     status.NeedsUpdate,
		Response:        string(status.Response),
	}
	if status.CheckedAt != nil {
		checked := status.CheckedAt.Unix()
		result.CheckedAt = &checked
	}
	if status.LastFailure != "" {
		failure := api.BootstrapManifestFailure(status.LastFailure)
		result.LastFailure = &failure
	}
	return api.Result{BootstrapManifestStatusResult: result}, nil
}

// startBootstrapKeys starts the refresh loop on the writer's store db when the config names a Central origin. Like
// the store maintenance loop it holds the store only to read and write the record (the fetch runs outside, so a
// ResetStore never waits on Central), each such step counted as work in flight, and it ends when the core closes or
// the store is swapped (startEngine starts one on the new store).
func (c *core) startBootstrapKeys(db *sqlite.DB) {
	origin := c.config.CentralOrigin
	if origin == nil {
		return
	}
	if running, ok := bootstrapKeysLoops.Load(c); ok && running == db {
		return
	}
	trust, err := bootstrapKeysTrust()
	if err != nil {
		c.log(api.LogEventLevelError, "bootstrap keys: "+err.Error(), "")
		return
	}
	bootstrapKeysLoops.Store(c, db)
	loop := bootstrapkeys.Loop{
		Meta: db, Trust: trust, Fetch: bootstrapkeys.HTTPFetch(c.provider.http, *origin),
		Now: bootstrapKeysNow, Jitter: rand.Float64, Poll: bootstrapKeysPoll,
		Store: func(f func(context.Context) error) bool {
			if !c.enterWork() {
				return false
			}
			defer c.inflight.Done()
			release := c.useStore()
			defer release()
			if c.sync.store != db {
				return false
			}
			_ = safego.Guard("bootstrap keys", c.backgroundFault, func() error { return f(c.ctx) })
			return true
		},
		Report: func(result bootstrapkeys.CheckResult, err error) {
			switch {
			case err != nil && c.ctx.Err() == nil:
				c.log(api.LogEventLevelWarning, "bootstrap keys: "+err.Error(), "")
			case result.Failure != "":
				c.log(api.LogEventLevelWarning, "bootstrap keys: the check failed ("+string(result.Failure)+"); the held manifest v"+
					strconv.FormatUint(result.Status.Version, 10)+" stays in use", "")
			case result.Outcome != "":
				c.log(api.LogEventLevelInfo, "bootstrap keys: "+string(result.Outcome)+", manifest v"+strconv.FormatUint(result.Status.Version, 10)+
					" ("+string(result.Status.Source)+") in use", "")
			}
		},
	}
	safego.Go("bootstrap keys", c.backgroundFault, func() {
		defer bootstrapKeysLoops.CompareAndDelete(c, db)
		loop.Run(c.ctx)
	})
}
