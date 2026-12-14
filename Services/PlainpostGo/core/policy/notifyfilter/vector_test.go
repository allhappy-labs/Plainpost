package notifyfilter

import (
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// TestVectorSmartInboxCategory reads Protocol/smart-inbox-rules-v1/fixtures/category-v1.json, the local category rules
// captured from Swift's SmartCategoryClassifier (Tests/PlainpostCoreTests/SmartInboxRulesVectorTests.swift): Classify is
// its twin, so a disagreement here is a bug on one side.
func TestVectorSmartInboxCategory(t *testing.T) {
	type input struct {
		From        string            `json:"from"`
		Subject     string            `json:"subject"`
		Headers     map[string]string `json:"headers"`
		BodyPreview string            `json:"bodyPreview"`
	}
	type expect struct {
		Category Category `json:"category"`
	}
	result := contracttest.Run(t, "smart-inbox-rules-v1", "category-v1.json", func(t *testing.T, c contracttest.Case) {
		var in input
		var want expect
		c.DecodeInput(t, &in)
		c.DecodeExpect(t, &want)
		if got := Classify(in.From, in.Subject, in.Headers, in.BodyPreview); got != want.Category {
			t.Errorf("[%s] Classify(%q, %q, %v, %q) = %q, want %q", c.ID, in.From, in.Subject, in.Headers, in.BodyPreview, got, want.Category)
		}
	})
	if result.Ran == 0 {
		t.Fatal("no category-v1 cases ran")
	}
}
