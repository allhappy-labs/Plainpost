package storerules

import (
	"math"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	ical "github.com/allhappy-labs/plainpost/services/core/calendar/ical"
)

// Unbounded span ends, as stored: a resource with them is in every window.
const (
	SpanUnboundedStart int64 = math.MinInt64
	SpanUnboundedEnd   int64 = math.MaxInt64
)

// ResourceSpan is the stored span of a resource's bytes (Unix nanoseconds, [start, end)): a window read selects
// only the resources whose span overlaps the window (G5: no full scan). A CalDAV resource's is
// ical.ResourceSpan's; a Google resource (whose exceptions and tombstones are separate resources that the
// projection consolidates with their series) and anything unreadable are unbounded, so they're always read.
func ResourceSpan(r calendar.Resource) (start, end int64) {
	if r.Kind != "caldav" || len(r.Data) == 0 {
		return SpanUnboundedStart, SpanUnboundedEnd
	}
	from, to, endless, ok := ical.ResourceSpan(r.Data)
	if !ok {
		return SpanUnboundedStart, SpanUnboundedEnd
	}
	start, end = from.UnixNano(), to.UnixNano()
	if endless || to.Year() > 2200 {
		end = SpanUnboundedEnd
	}
	if from.Year() < 1700 {
		start = SpanUnboundedStart
	}
	return start, end
}
