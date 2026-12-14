package duework

import "testing"

func TestWakesReachOnlyTheKindsWoken(t *testing.T) {
	wakes := NewWakes()
	var woken [kinds]int
	for i := range kinds {
		release := wakes.Signal(1 << i).Listen(func() { woken[i]++ })
		defer release()
	}
	wakes.Wake(Calendar | Events | Recorded)
	wakes.Wake(Calendar | SearchRebuild)
	for i, kind := range []Work{Jobs, Calendar, Rules, Actions, BulkActions, Events, Snoozes, Invitations, Lifecycle, Recorded, Trust, SearchRebuild, Attachments, IngestHookRetries} {
		want := map[Work]int{Calendar: 2, Events: 1, Recorded: 1, SearchRebuild: 1}[kind]
		if woken[i] != want {
			t.Errorf("kind %b woken %d times, want %d", kind, woken[i], want)
		}
	}
	if wakes.Signal(Calendar|Events) != nil || wakes.Signal(0) != nil {
		t.Fatal("Signal of a set or of nothing is a signal")
	}
	var none *Wakes
	none.Wake(All)
	if none.Signal(Jobs) != nil {
		t.Fatal("a nil Wakes has a signal")
	}
	if All != Jobs|Calendar|Rules|Actions|BulkActions|Events|Snoozes|Invitations|Lifecycle|Recorded|Trust|SearchRebuild|Attachments|IngestHookRetries {
		t.Fatalf("All = %b", All)
	}
}
