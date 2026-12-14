package main

import (
	"testing"
	"time"
)

func TestRecorderKeepsOnlyTheWindowAndSummarizes(t *testing.T) {
	r := newRecorder()
	r.record("open", time.Second, 200) // before the window: dropped
	r.on.Store(true)
	for i := 1; i <= 100; i++ {
		r.record("open", time.Duration(i)*time.Millisecond, 200)
	}
	r.record("open", 5*time.Millisecond, 404)
	r.record("open", 0, 0)
	got := r.report(10 * time.Second)["open"]
	if got.Count != 102 || got.Errors != 2 || got.Statuses["404"] != 1 || got.Statuses["transport"] != 1 {
		t.Fatalf("report = %+v", got)
	}
	if got.P50MS != 49 || got.P99MS != 99 || got.MaxMS != 100 || got.PerSec != 10.2 {
		t.Fatalf("quantiles = p50 %v p99 %v max %v rate %v", got.P50MS, got.P99MS, got.MaxMS, got.PerSec)
	}
}

func TestParseMixRefusesUnknownActions(t *testing.T) {
	mix, err := parseMix("open=4,unread=0.5")
	if err != nil || mix["open"] != 4 || mix["unread"] != 0.5 || len(mix) != 2 {
		t.Fatalf("parseMix = %v, %v", mix, err)
	}
	for _, bad := range []string{"open", "fly=1", "open=-1", "open=x"} {
		if _, err := parseMix(bad); err == nil {
			t.Errorf("parseMix(%q) accepted", bad)
		}
	}
}
