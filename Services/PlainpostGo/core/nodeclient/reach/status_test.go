package reach

import (
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Decision 6: node_client_status is written on published transitions, not per probe, plus a heartbeat once a row's
// last write is sqlite.NodeClientStatusRefresh (60 s) old, so a reader can tell a stopped supervisor (P6-q). Probes
// tick every 10 s here.

func (h *harness) storedStatus() []sqlite.NodeClientStatusRow {
	h.t.Helper()
	rows, err := h.db.NodeClientStatus(h.ctx)
	if err != nil {
		h.t.Fatal(err)
	}
	return rows
}

func wantWrites(t *testing.T, h *harness, want int64, why string) {
	t.Helper()
	if got := h.store.statusWrites.Load(); got != want {
		t.Fatalf("%s: %d status writes, want %d", why, got, want)
	}
}

func TestStatusRowsAreWrittenOnTransitionsAndHeartbeats(t *testing.T) {
	h := newHarness(t, harnessOptions{})
	started := h.clock.Now()
	h.start()
	wantWrites(t, h, 1, "the first cycle")
	if rows := joined(h.statusRows()); rows != "917:connected:1" {
		t.Fatal(rows)
	}
	h.advance(50 * s)
	wantWrites(t, h, 1, "healthy probes within the refresh")
	h.advance(10 * s)
	wantWrites(t, h, 2, "the heartbeat at 60 s")
	if row := h.storedStatus()[0]; !row.Since.Equal(started) || !row.LastProbeAt.Equal(started.Add(60*s)) {
		t.Fatalf("heartbeat row %+v", row)
	}
	h.advance(60 * s)
	wantWrites(t, h, 3, "the heartbeat at 120 s")
	h.node.SetHealthy(false)
	h.advance(50 * s)
	wantWrites(t, h, 3, "unhealthy probes before the window")
	h.advance(10 * s)
	wantWrites(t, h, 4, "the fallback")
	row := h.storedStatus()[0]
	if row.State != sqlite.NodeClientConnectedDirectly || !row.Since.Equal(started.Add(180*s)) || row.LastProbe != sqlite.NodeProbeUnhealthy ||
		!row.LastProbeAt.Equal(row.Since) {
		t.Fatalf("fallback row %+v", row)
	}
	h.advance(50 * s)
	wantWrites(t, h, 4, "fallback ticks")
	h.advance(70 * s)
	wantWrites(t, h, 6, "two fallback heartbeats")
	if got := h.storedStatus()[0]; !got.Since.Equal(row.Since) || got.State != sqlite.NodeClientConnectedDirectly {
		t.Fatalf("a heartbeat moved since or the state: %+v", got)
	}
	h.node.SetHealthy(true)
	h.advance(40 * s)
	wantWrites(t, h, 7, "the return")
	if rows := joined(h.statusRows()); rows != "917:connected:1" {
		t.Fatal(rows)
	}
	h.failStatus("unauthorized", 1)
	h.advance(10 * s)
	wantWrites(t, h, 8, "reconnect required")
	h.advance(10 * s)
	wantWrites(t, h, 9, "connected again")
}

func TestARestartDoesNotRewriteAnUnchangedStatus(t *testing.T) {
	h := newHarness(t, harnessOptions{start: true})
	wantWrites(t, h, 1, "the first cycle")
	since := h.storedStatus()[0].Since
	h.advance(20 * s)
	h.restart(Production)
	h.advance(30 * s)
	wantWrites(t, h, 1, "a restart in the same state")
	h.advance(10 * s)
	wantWrites(t, h, 2, "the heartbeat 60 s after the stored write, across the restart")
	if got := h.storedStatus()[0].Since; !got.Equal(since) {
		t.Fatalf("since moved: %v → %v", since, got)
	}
}

func TestAFailedStatusWriteIsRetriedOnTheNextTick(t *testing.T) {
	h := newHarness(t, harnessOptions{})
	h.store.failStatus.Store(true)
	h.start()
	if rows := h.statusRows(); len(rows) != 0 {
		t.Fatal(rows)
	}
	h.store.failStatus.Store(false)
	h.advance(10 * s)
	if rows := joined(h.statusRows()); rows != "917:connected:1" {
		t.Fatal(rows)
	}
	wantWrites(t, h, 1, "the retry")
}

func TestAnAccountCountChangeKeepsSinceAndNoNodeDeletesTheRows(t *testing.T) {
	h := newHarness(t, harnessOptions{modes: []Mode{ModeNode, ""}, start: true})
	since := h.storedStatus()[0].Since
	h.advance(20 * s)
	h.persist(1, ModeNode, sessionNode)
	h.advance(10 * s)
	wantWrites(t, h, 2, "a second account on the Node")
	row := h.storedStatus()[0]
	if row.NodeBackedAccountCount != 2 || !row.Since.Equal(since) || row.State != sqlite.NodeClientConnected {
		t.Fatalf("row %+v (since %v)", row, since)
	}
	// Both accounts go back to Direct: noNode, no rows.
	for index := range h.accountIDs {
		source := h.source(index)
		if err := h.applySource(sqlite.AccountMailSource{AccountID: source.AccountID, Kind: "direct", Generation: source.Generation + 1},
			source.Generation, sqlite.MailModeFacts{}); err != nil {
			t.Fatal(err)
		}
	}
	h.advance(10 * s)
	wantStatus(t, h, StatusNoNode)
	if rows := h.statusRows(); len(rows) != 0 {
		t.Fatal(rows)
	}
	h.advance(30 * s)
	wantWrites(t, h, 3, "noNode once")
}
