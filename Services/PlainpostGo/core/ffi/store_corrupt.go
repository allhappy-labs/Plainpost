package ffi

import (
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// A damaged core-mail.sqlite (production-readiness audit STO-5). The store classifies SQLite's corruption errors as
// store.ErrCorrupt and its writer stops writing once it has seen one (core/store/sqlite/durability.go); a read's
// error names the damage only in its message. Every response leaving the core (Call, and a submit's CallResult)
// passes storeCorruptResponse: an error whose message says the file is damaged answers store_corrupt, whatever code
// the request's own mapping gave it, the writer in this process stops writing to the file, and the core logs one
// error line for it (once per core), so the host can tell damage from bugs and offer Reset Mail Storage, which holds
// the file aside and carries its user content over.

// storeMaintenance: each core's running maintenance loop, by the store it runs on.
var storeMaintenance sync.Map // *core → *sqlite.DB

// corruptLogged: the cores that logged their store's damage.
var corruptLogged sync.Map // *core → struct{}

// corruptMessage reports an error message that says the store file is damaged.
func corruptMessage(message string) bool {
	return strings.Contains(message, store.ErrCorrupt.Error()) || sqlite.CorruptMessage(message)
}

// storeCorruptResponse answers a response whose error says the store is damaged with store_corrupt (see above).
func (c *core) storeCorruptResponse(response api.ResponseEnvelope) api.ResponseEnvelope {
	if response.Ok || response.Error == nil {
		return response
	}
	if response.Error.Code != api.CoreErrorCodeStoreCorrupt && !corruptMessage(response.Error.Message) {
		return response
	}
	out := *response.Error
	out.Code = api.CoreErrorCodeStoreCorrupt
	response.Error = &out
	if c.config.DataDir != "" {
		sqlite.MarkCorrupt(c.config.DataDir)
	}
	if _, logged := corruptLogged.LoadOrStore(c, struct{}{}); !logged {
		c.log(api.LogEventLevelError, "core store: store_corrupt: core-mail.sqlite is damaged; writes stopped, Reset Mail Storage carries its user content over: "+out.Message, "")
	}
	return response
}

// The writer's maintenance pass (core/store/sqlite/maintenance.go: the carried-orphan sweep, the search index's
// daily check, repair and optimize, a bounded incremental vacuum). It starts storeMaintenanceDelay after the store
// opens, after any search repair pass, and repeats every storeMaintenanceInterval (the pass itself does nothing until
// something is due). It holds the store for one pass at a time (useStore) and ends when the core closes or the store
// is swapped (ResetStore starts a new one).
var (
	storeMaintenanceDelay    = 2 * time.Minute
	storeMaintenanceInterval = 15 * time.Minute
)

// startStoreMaintenance starts the maintenance loop on the writer's store db. The idle loop isn't counted in
// c.inflight (which means work in flight: Close, and the lifecycle's waits, wait for it to drain); each pass enters the
// core as a request does (enterWork), so Close waits for a running pass and none starts once Close began. The loop ends
// on the core's context. A loop already running on db (CarryOverHeld restarts the engine on the same file) is kept.
func (c *core) startStoreMaintenance(db *sqlite.DB) {
	if running, ok := storeMaintenance.Load(c); ok && running == db {
		return
	}
	storeMaintenance.Store(c, db)
	delay, interval := storeMaintenanceDelay, storeMaintenanceInterval // read here: tests change them between cores
	safego.Go("store maintenance", c.backgroundFault, func() {
		defer storeMaintenance.CompareAndDelete(c, db)
		timer := time.NewTimer(delay)
		defer timer.Stop()
		for {
			select {
			case <-c.ctx.Done():
				return
			case <-timer.C:
			}
			if existing, ok := searchRepairs.Load(c); ok {
				select {
				case <-c.ctx.Done():
					return
				case <-existing.(*searchRepairRun).done:
				}
			}
			if !c.enterWork() {
				return
			}
			release := c.useStore()
			if c.sync.store != db {
				release()
				c.inflight.Done()
				return
			}
			// A panic fails this pass only (FFI-1); the next one runs on schedule. Its log lines go out before it leaves
			// c.inflight, so nothing emits after Close (FFI-4).
			_ = safego.Guard("store maintenance pass", c.backgroundFault, func() error {
				defer c.inflight.Done()
				defer release()
				result, err := db.Maintain(c.ctx, time.Now())
				switch {
				case err != nil && c.ctx.Err() == nil:
					c.log(api.LogEventLevelWarning, "store maintenance: "+err.Error(), "")
				case result.SearchRebuilt:
					c.log(api.LogEventLevelWarning, "store maintenance: the search index failed its check and was rebuilt", "")
				}
				if result.PreviewsFilled > 0 {
					c.log(api.LogEventLevelInfo, "store maintenance: previewed "+strconv.Itoa(result.PreviewsFilled)+
						" HTML-only messages stored without a preview", "")
				}
				if result.OrphansDeleted > 0 || result.PagesFreed > 0 {
					c.log(api.LogEventLevelInfo, "store maintenance: deleted "+strconv.FormatInt(result.OrphansDeleted, 10)+
						" carried rows whose message never came back, freed "+strconv.FormatInt(result.PagesFreed, 10)+" pages", "")
				}
				return err
			})
			timer.Reset(interval)
		}
	})
}

// enterWork counts one unit of background work in c.inflight, as enter does for a request: false once Close began
// (stateMu orders it with Close's inflight.Wait).
func (c *core) enterWork() bool {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if c.closed {
		return false
	}
	c.inflight.Add(1)
	return true
}
