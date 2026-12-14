package calendar

import "testing"

// Invitation parsing and provider producers spell one recurrence identity in
// different forms; the index compares their canonical key.
func TestRecurrenceKeyCanonicalizesProducerForms(t *testing.T) {
	for _, tc := range []struct{ a, b, want string }{
		{"20260915", "2026-09-15", "D:20260915"},
		{"2026-09-15T10:00:00+02:00", "20260915T080000Z", "T:2026-09-15T08:00:00Z"},
		{"2026-09-15T08:00:00Z", "2026-09-15T08:00:00Z", "T:2026-09-15T08:00:00Z"},
		{"20260915T080000", "20260915T080000", "F:20260915T080000"},
		{"", "", ""},
	} {
		if RecurrenceKey(tc.a) != tc.want || RecurrenceKey(tc.b) != tc.want {
			t.Fatalf("RecurrenceKey(%q)=%q RecurrenceKey(%q)=%q, want %q", tc.a, RecurrenceKey(tc.a), tc.b, RecurrenceKey(tc.b), tc.want)
		}
	}
	if RecurrenceKey("20260915T080000") == RecurrenceKey("2026-09-15T08:00:00Z") {
		t.Fatal("a floating local time compared equal to an instant")
	}
}
