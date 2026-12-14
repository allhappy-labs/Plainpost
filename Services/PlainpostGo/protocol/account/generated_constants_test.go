package account

import (
	"slices"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/gen/accountv1"
)

// TestHandVocabularyMatchesSchema pins the typed constants of this package against account.schema.json's closed
// enums and bounds (Scripts/protocol-codegen).
func TestHandVocabularyMatchesSchema(t *testing.T) {
	for _, check := range []struct {
		name            string
		hand, generated []string
	}{
		{"key purposes", []string{string(PurposeBootstrapChallenge), string(PurposeTrustPagination), string(PurposeRecoveryAuth)}, accountv1.CentralBootstrapKeyEntryV1PurposeValues()},
		{"key statuses", []string{string(KeyActive), string(KeyRevoked)}, accountv1.CentralBootstrapKeyEntryV1StatusValues()},
	} {
		hand, generated := slices.Clone(check.hand), slices.Clone(check.generated)
		slices.Sort(hand)
		slices.Sort(generated)
		if !slices.Equal(hand, generated) {
			t.Errorf("%s: hand %v, schema %v", check.name, hand, generated)
		}
	}
}
