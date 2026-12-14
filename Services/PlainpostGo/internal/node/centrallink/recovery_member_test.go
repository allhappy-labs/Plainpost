package centrallink

import (
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestRecoveryMemberIsNotAPushRecipient(t *testing.T) {
	phone, err := identity.ParseDeviceID("70000000-0000-4000-8000-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	key, err := identity.ParseDeviceID("70000000-0000-4000-8000-000000000002")
	if err != nil {
		t.Fatal(err)
	}
	state := account.TrustStateV2{Members: []account.DeviceTrustRecordV2{
		{DeviceID: phone, Kind: account.RecordKindDevice, Platform: "ios", Role: account.RoleMember, Suite: account.SuiteP256V1},
		{DeviceID: key, Kind: account.RecordKindRecovery, Role: account.RoleMember, Suite: account.SuiteP256V1},
	}}
	members := iosMembers(state)
	if !members[phone] || members[key] || len(members) != 1 {
		t.Fatalf("iosMembers = %v", members)
	}
}
