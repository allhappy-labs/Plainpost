package rules

import "testing"

// EncodeRecord writes what Swift's MailRuleRecordV1.encode writes for the same rule, and DecodeRecord reads it back.
func TestEncodeRecordIsCanonical(t *testing.T) {
	in := `{"kind":"mail_rule.v1","id":"r1","name":"  Invoices ","isEnabled":true,"scope":{"type":"account","accountID":"acc-a"},` +
		`"conditions":[{"id":"c1","field":"from","operator":"emailIs","value":" Billing@Shop.example "},{"id":"c2","field":"thread","operator":"threadIs","value":"<root/1@x>"}],` +
		`"actions":["skipInbox","markAsRead","skipInbox"],"labelIDs":["b","a","b"],"createdAt":"2026-10-01T09:00:00Z","updatedAt":"2026-10-02T09:00:00Z","extra":1}`
	rule, err := DecodeRecord([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"actions":["markAsRead","skipInbox"],"conditions":[{"field":"from","id":"c1","operator":"emailIs","value":"billing@shop.example"},` +
		`{"field":"thread","id":"c2","operator":"threadIs","value":"root/1@x"}],"createdAt":"2026-10-01T09:00:00Z","id":"r1","isEnabled":true,` +
		`"kind":"mail_rule.v1","labelIDs":["a","b"],"name":"Invoices","scope":{"accountID":"acc-a","type":"account"},"updatedAt":"2026-10-02T09:00:00Z"}`
	got, err := EncodeRecord(rule)
	if err != nil || string(got) != want {
		t.Fatalf("\n got %s (%v)\nwant %s", got, err, want)
	}
	again, err := DecodeRecord(got)
	if err != nil {
		t.Fatal(err)
	}
	if encoded, _ := EncodeRecord(again); string(encoded) != want {
		t.Fatalf("not stable: %s", encoded)
	}
	all := Rule{Kind: RecordKind, ID: "r2", Name: "All", IsEnabled: false, Scope: Scope{Type: "allAccounts"},
		Conditions: []Condition{{ID: "c", Field: "subject", Operator: "contains", Value: "<b>&"}}, CreatedAt: "2026-10-01T09:00:00Z", UpdatedAt: "2026-10-01T09:00:00Z"}
	got, _ = EncodeRecord(all)
	if string(got) != `{"actions":[],"conditions":[{"field":"subject","id":"c","operator":"contains","value":"<b>&"}],"createdAt":"2026-10-01T09:00:00Z","id":"r2","isEnabled":false,"kind":"mail_rule.v1","labelIDs":[],"name":"All","scope":{"type":"allAccounts"},"updatedAt":"2026-10-01T09:00:00Z"}` {
		t.Fatalf("all accounts: %s", got)
	}
}
