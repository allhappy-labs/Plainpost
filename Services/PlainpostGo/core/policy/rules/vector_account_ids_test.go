package rules

import (
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// TestVectorAccountIDsV2 reads Protocol/message-identity-v1/fixtures/account-ids-v2.json (Swift reads it in
// MailAccountIDVectorTests).
func TestVectorAccountIDsV2(t *testing.T) {
	contracttest.Run(t, "message-identity-v1", "account-ids-v2.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			Accounts []struct {
				Email string `json:"email"`
				Scope string `json:"scope"`
			} `json:"accounts"`
		}
		c.DecodeInput(t, &in)
		var expect struct {
			AccountIDs []string `json:"accountIDs"`
		}
		c.DecodeExpect(t, &expect)
		if len(expect.AccountIDs) != len(in.Accounts) {
			t.Fatalf("%d accounts, %d expected IDs", len(in.Accounts), len(expect.AccountIDs))
		}
		for i, account := range in.Accounts {
			scope, err := ParseAccountIDScope(account.Scope)
			if err != nil {
				t.Fatalf("scope %q: %v", account.Scope, err)
			}
			if got := StableAccountID(scope, account.Email); got != expect.AccountIDs[i] {
				t.Errorf("StableAccountID(%s, %q) = %s, want %s", scope, account.Email, got, expect.AccountIDs[i])
			}
		}
	})
}

func TestParseAccountIDScopeRefusesOtherValues(t *testing.T) {
	for _, value := range []string{"", "Personal", "team", "4f2c1c9e6b1d4c359f0a2b7e9d1a3c55", "{4f2c1c9e-6b1d-4c35-9f0a-2b7e9d1a3c55}"} {
		if _, err := ParseAccountIDScope(value); err == nil {
			t.Errorf("ParseAccountIDScope(%q) accepted", value)
		}
	}
}
