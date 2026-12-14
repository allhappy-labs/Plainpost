package searchquery

import (
	"testing"
	"time"
)

// Search all mail drops in:/mailbox: tokens by their UTF-16 spans, so text before them that isn't ASCII (an emoji is
// two code units) keeps its place.
func TestSearchAllMailDropsFolderTokensAfterWideText(t *testing.T) {
	in := RefinementInput{Query: "😀 café in:inbox  mailbox:\"Big Box\" ünï", HasResults: true, Now: time.Unix(1_794_304_800, 0),
		Loc: time.UTC}
	chips := Refinements(in)
	if len(chips) == 0 || chips[0].Kind != RefineSearchAllMail || chips[0].Target == nil {
		t.Fatalf("chips = %+v", chips)
	}
	if got, want := chips[0].Target.Query, "😀 café ünï"; got != want {
		t.Fatalf("query = %q, want %q", got, want)
	}
}

func TestRefinementsNoneWithoutResults(t *testing.T) {
	if chips := Refinements(RefinementInput{Query: "x", Now: time.Now(), Loc: time.UTC}); chips != nil {
		t.Fatalf("chips = %+v", chips)
	}
}
