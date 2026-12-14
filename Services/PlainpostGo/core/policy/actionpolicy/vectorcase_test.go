package actionpolicy

import (
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// CaseExpect is what DebugMailActionVector answers the Swift reader: it must give every fixture's own expect, case for
// case, as the Go readers above check them.
func TestCaseExpectMatchesEveryFixture(t *testing.T) {
	for _, file := range []string{"validate", "policy", "undo", "taint"} {
		result := contracttest.Run(t, family, file+".json", func(t *testing.T, c contracttest.Case) {
			got, err := CaseExpect(file, c.Input)
			if err != nil {
				t.Fatalf("CaseExpect: %v", err)
			}
			if !jsonEqual(t, got, c.Expect) {
				t.Fatalf("expect %s\nwant %s", got, c.Expect)
			}
		})
		if result.Ran == 0 {
			t.Fatalf("no %s case ran", file)
		}
	}
	if _, err := CaseExpect("snooze", []byte(`{}`)); err == nil {
		t.Fatal("an unknown fixture was answered")
	}
}
