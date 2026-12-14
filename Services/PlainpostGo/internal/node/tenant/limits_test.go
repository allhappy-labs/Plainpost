package tenant

import "testing"

func TestLimitsCapNeverLiftsTheCell(t *testing.T) {
	for _, tc := range []struct{ own, cell, want int }{
		{0, 10, 10}, // no document: the cell's
		{3, 10, 3},  // lowered
		{30, 10, 10},
		{3, 0, 3}, // the cell sets none: the tenant's is its only cap
		{0, 0, 0},
		{-1, 10, 10},
	} {
		if got := Cap(tc.own, tc.cell); got != tc.want {
			t.Fatalf("Cap(%d, %d) = %d, want %d", tc.own, tc.cell, got, tc.want)
		}
	}
	cell := Limits{Mailboxes: 10, ScheduledSendsPerDay: 500, RecipientsPerMessage: 100}
	if got := (Limits{Mailboxes: 2, DailyDownloadMB: 300}).Over(cell); got != (Limits{Mailboxes: 2, ScheduledSendsPerDay: 500, RecipientsPerMessage: 100, DailyDownloadMB: 300}) {
		t.Fatalf("Over = %+v", got)
	}
}

func TestLimitsBoundsAndCeiling(t *testing.T) {
	for _, valid := range []Limits{{}, {Mailboxes: 1}, {Mailboxes: MaxLimitMailboxes, ScheduledSendsPerDay: MaxLimitScheduledSendsPerDay, RecipientsPerMessage: MaxLimitRecipientsPerMessage, DailyDownloadMB: MaxLimitDailyDownloadMB}, {DailyDownloadMB: MinLimitDailyDownloadMB}} {
		if !valid.Valid() {
			t.Fatalf("%+v is not valid", valid)
		}
	}
	for _, invalid := range []Limits{{Mailboxes: -1}, {Mailboxes: MaxLimitMailboxes + 1}, {ScheduledSendsPerDay: MaxLimitScheduledSendsPerDay + 1}, {RecipientsPerMessage: MaxLimitRecipientsPerMessage + 1}, {DailyDownloadMB: MinLimitDailyDownloadMB - 1}, {DailyDownloadMB: MaxLimitDailyDownloadMB + 1}} {
		if invalid.Valid() {
			t.Fatalf("%+v is valid", invalid)
		}
	}
	ceiling := Limits{Mailboxes: 10}
	if (Limits{Mailboxes: 10, RecipientsPerMessage: 256}).Above(ceiling) {
		t.Fatal("a field at the ceiling, or one the cell leaves uncapped, is above it")
	}
	if !(Limits{Mailboxes: 11}).Above(ceiling) {
		t.Fatal("a field over the ceiling is not above it")
	}
}
