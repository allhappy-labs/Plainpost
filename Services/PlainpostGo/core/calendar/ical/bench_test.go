package calendarical

// P7-0a measuring harness (G1, parser half). Run with:
//
//	go test -tags 'libsqlite3 sqlite_omit_load_extension' -run x \
//	  -bench 'BenchmarkICal' -count 10 ./internal/node/calendar/ical/

import (
	"context"
	"fmt"
	"testing"
	"time"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

var benchBase = time.Date(2026, 9, 7, 0, 0, 0, 0, time.UTC)

// benchResource is one VCALENDAR: every fifth a weekly series with an
// exception and an override, the rest single zoned events over 31 days.
func benchResource(i int) []byte {
	start := benchBase.AddDate(0, 0, i%31).Add(time.Duration(8+(i/31)%10) * time.Hour)
	stamp := func(t time.Time) string { return t.Format("20060102T150405") }
	body := fmt.Sprintf("BEGIN:VEVENT\r\nDTSTAMP:20260901T080000Z\r\nUID:bench-%d\r\nSUMMARY:Event %d\r\nDTSTART;TZID=Europe/Zurich:%s\r\nDTEND;TZID=Europe/Zurich:%s\r\n", i, i, stamp(start), stamp(start.Add(45*time.Minute)))
	if i%5 == 0 {
		body += fmt.Sprintf("RRULE:FREQ=WEEKLY;COUNT=12\r\nEXDATE;TZID=Europe/Zurich:%s\r\nEND:VEVENT\r\n", stamp(start.AddDate(0, 0, 7)))
		body += fmt.Sprintf("BEGIN:VEVENT\r\nDTSTAMP:20260901T080000Z\r\nUID:bench-%d\r\nRECURRENCE-ID;TZID=Europe/Zurich:%s\r\nSUMMARY:Moved\r\nDTSTART;TZID=Europe/Zurich:%s\r\nDTEND;TZID=Europe/Zurich:%s\r\nEND:VEVENT\r\n", i, stamp(start.AddDate(0, 0, 14)), stamp(start.AddDate(0, 0, 14).Add(time.Hour)), stamp(start.AddDate(0, 0, 14).Add(2*time.Hour)))
	} else {
		body += "END:VEVENT\r\n"
	}
	return []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Plainpost//Bench//EN\r\n" + body + "END:VCALENDAR\r\n")
}

func benchResources(n int) [][]byte {
	out := make([][]byte, n)
	for i := range out {
		out[i] = benchResource(i)
	}
	return out
}

func BenchmarkICalDecode(b *testing.B) {
	raw := benchResources(2000)
	b.ReportAllocs()
	for b.Loop() {
		for _, r := range raw {
			if _, err := Decode(r); err != nil {
				b.Fatal(err)
			}
		}
	}
}

func BenchmarkICalProject(b *testing.B) {
	account, _ := identity.ParseAccountID("10000000-0000-0000-0000-000000000001")
	for _, tc := range []struct {
		name string
		n    int
		days int
	}{{"week_500", 500, 7}, {"month_2000", 2000, 31}} {
		b.Run(tc.name, func(b *testing.B) {
			docs := make([]Document, tc.n)
			for i, r := range benchResources(tc.n) {
				doc, err := Decode(r)
				if err != nil {
					b.Fatal(err)
				}
				docs[i] = doc
			}
			w := calendar.Window{Start: benchBase, End: benchBase.AddDate(0, 0, tc.days), Timezone: "Europe/Zurich"}
			ctx := context.Background()
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				total := 0
				for i, doc := range docs {
					key := calendar.EventKey{Account: account, Connection: "conn", Calendar: "cal", ProviderID: fmt.Sprintf("/cal/%d.ics", i)}
					events, err := Project(ctx, doc, key, w)
					if err != nil {
						b.Fatal(err)
					}
					total += len(events)
				}
				if total == 0 {
					b.Fatal("empty projection")
				}
			}
		})
	}
}
