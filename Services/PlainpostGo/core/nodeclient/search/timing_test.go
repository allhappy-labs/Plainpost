package search

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// TestN5NodeSearchFirstPage is N5 (phase 6 plan, "Performance gates"): the Node phase's first page, a 50-hit page,
// timed per sample. held: every hit is already on the device; mirrored: none is, so each is mirrored first. Skipped
// unless PLAINPOST_NODE_TIMING=1; PLAINPOST_NODE_TIMING_SAMPLES (default 200) samples per case.
//
// Differences from the Swift baseline (NodeSearchTimingBaselineTests), both making this side heavier: the page goes
// through the real lane (custody signing with a P-256 key per request, HTTPS with HTTP/2 to nodetest's loopback Node)
// where Swift's sender answered in process; and mirrored hits go through the real on-demand mirror (coordinates and
// message reads from the Node, one page commit), where Swift's test bridge committed each hit directly.
func TestN5NodeSearchFirstPage(t *testing.T) {
	if os.Getenv("PLAINPOST_NODE_TIMING") != "1" {
		t.Skip("PLAINPOST_NODE_TIMING=1 runs N5")
	}
	samples := 200
	if value, err := strconv.Atoi(os.Getenv("PLAINPOST_NODE_TIMING_SAMPLES")); err == nil && value > 0 {
		samples = value
	}
	h := newHarness(t, false)
	s := h.search()
	accounts, err := Accounts(h.ctx, h.db, sqlite.SearchScope{})
	if err != nil {
		t.Fatal(err)
	}
	received := time.Unix(1_700_000_000, 0)
	add := func(prefix string) {
		for i := range 50 {
			received = received.Add(time.Second)
			rfc := fmt.Sprintf("<%s-%d@example.test>", prefix, i)
			logical := nodeLogical
			h.node.AddMessage(nodetest.MessageSpec{ID: fmt.Sprintf("%s-%d", prefix, i), RFCMessageID: &rfc, Logical: &logical,
				Subject: "Lighthouse " + prefix, ReceivedAt: received, Unpublished: true,
				Memberships: []nodetest.Membership{{Path: "INBOX", UIDValidity: 7, UID: uint32(received.Unix() - 1_700_000_000)}}})
		}
	}
	page := func() time.Duration {
		start := time.Now()
		result, err := s.Page(h.ctx, accounts, Request{Query: "lighthouse", Mode: sqlite.SearchConversations, Limit: 50})
		elapsed := time.Since(start)
		if err != nil || len(result.Hits) != 50 {
			t.Fatalf("page: %d hits, %v", len(result.Hits), err)
		}
		return elapsed
	}
	report := func(name string, durations []time.Duration) {
		slices.Sort(durations)
		median := durations[len(durations)/2]
		p95 := durations[min(len(durations)-1, len(durations)*95/100)]
		t.Logf("N5.%s samples=%d median=%.2fms p95=%.2fms", name, len(durations), float64(median.Microseconds())/1000, float64(p95.Microseconds())/1000)
	}

	add("held")
	page() // mirrors the 50 once; every later page holds them
	held := make([]time.Duration, 0, samples)
	for range samples {
		held = append(held, page())
	}
	report("held", held)

	mirrored := make([]time.Duration, 0, samples)
	for sample := range samples {
		add("fresh" + strconv.Itoa(sample)) // the newest 50 are the page, none on the device yet
		mirrored = append(mirrored, page())
	}
	report("mirrored", mirrored)
}
