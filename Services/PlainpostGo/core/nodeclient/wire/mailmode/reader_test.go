package mailmode

import (
	"bytes"
	"testing"
)

func TestReadMailAccountsResultReadsAnUnknownStateForThatAccountOnly(t *testing.T) {
	ada, grace := mailModeTestLogical(7), mailModeTestLogical(8)
	wire, err := EncodeMailAccountsResultV1(MailAccountsResult{PrimaryState: MailPrimaryAvailable, Accounts: []MailAccount{
		{Assignments: []DiscoveredMailbox{}, LogicalMailboxID: ada, Primary: true, ProviderIdentity: "ada@example.test", ProviderKind: "gmail", State: MailAccountReady},
		{Assignments: []DiscoveredMailbox{}, LogicalMailboxID: grace, ProviderIdentity: "grace@example.test", ProviderKind: "generic", State: MailAccountDegraded, Reason: ReasonProviderTimeout},
	}})
	if err != nil {
		t.Fatal(err)
	}
	newer := bytes.Replace(wire, []byte(`"reason":"provider_timeout","state":"degraded"`), []byte(`"reason":"provider_on_fire","state":"importing","stateDetail":{"progress":40}`), 1)
	if bytes.Equal(newer, wire) {
		t.Fatal("the newer wire is unchanged")
	}
	if _, err := DecodeMailAccountsResultV1(newer); err == nil {
		t.Fatal("the strict codec read a newer Node's account list")
	}
	got, err := ReadMailAccountsResultV1(newer)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Accounts) != 2 || got.Accounts[0].State != MailAccountReady || got.Accounts[0].Reason != "" ||
		got.Accounts[1].State != MailAccountUnknown || got.Accounts[1].Reason != ReasonUnknown || got.Accounts[1].LogicalMailboxID != grace {
		t.Fatalf("read %#v", got)
	}
	if _, err := EncodeMailAccountsResultV1(got); err == nil {
		t.Fatal("the encoder wrote an unknown state")
	}
	// Known members stay strict: a duplicate identity is still refused.
	duplicate := bytes.Replace(newer, []byte(`"grace@example.test"`), []byte(`"ada@example.test"`), 1)
	if _, err := ReadMailAccountsResultV1(duplicate); err == nil {
		t.Fatal("the reader accepted a duplicate identity")
	}
	// An explicit null for an omitted member is not set aside.
	null := bytes.Replace(wire, []byte(`"providerKind":"gmail","state":"ready"`), []byte(`"providerKind":"gmail","reason":null,"state":"ready"`), 1)
	if bytes.Equal(null, wire) {
		t.Fatal("the null wire is unchanged")
	}
	if _, err := ReadMailAccountsResultV1(null); err == nil {
		t.Fatalf("the reader accepted %s", null)
	}
}

func TestReadCapabilitiesSetAsideUnknownMembers(t *testing.T) {
	node, err := ReadNodeCapabilitiesV1([]byte(`{"features":["mail_deltas_wait.v1"],"kind":"node-sync.capabilities.v1","limits":{"x":[1,null]}}`))
	if err != nil || len(node.Features) != 1 || node.Features[0] != MailDeltasWaitCapability {
		t.Fatalf("node capabilities = %#v, %v", node, err)
	}
	if _, err := ReadNodeCapabilitiesV1([]byte(`{"features":["b.v1","a.v1"],"kind":"node-sync.capabilities.v1","zz":1}`)); err == nil {
		t.Fatal("unsorted features read")
	}
	if _, err := ReadNodeCapabilitiesV1([]byte(`{"kind":"node-sync.capabilities.v1","features":[]}`)); err == nil {
		t.Fatal("unsorted keys read")
	}
	mail, err := ReadMailCapabilitiesV1([]byte(`{"googleImport":true,"imapImport":false,"kind":"node-sync.mail-capabilities.v1","mirrorCoordinates":true,"multiAccount":true,"version":"1","zz":"new"}`))
	if err != nil || !mail.GoogleImport || !mail.MirrorCoordinates || mail.IMAPImport {
		t.Fatalf("mail capabilities = %#v, %v", mail, err)
	}
	if _, err := ReadMailCapabilitiesV1([]byte(`{"googleImport":true,"imapImport":false,"kind":"node-sync.mail-capabilities.v1","mirrorCoordinates":true,"multiAccount":true,"version":"2","zz":"new"}`)); err == nil {
		t.Fatal("another version read")
	}
}
