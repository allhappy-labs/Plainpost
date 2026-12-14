package accounttrust

import (
	"bytes"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

// HeadMembers is a trusted head's members by device ID, once checked.
type HeadMembers map[identity.DeviceID]account.DeviceTrustRecordV2

// VerifyHeadMembers checks a trusted head before any member of it is used:
// the state decodes (the v2 decoder's shape checks), its signature verifies
// with its signer's key, and it lists this Node with its local keys. ok is
// false when any check fails. The head's signer may have left the state it
// signed (a recovery key, a device that removed itself), so the signer's key
// is the one the state's own transition names only when it is still listed;
// otherwise the head was verified when it was written, and the sealed store
// keeps it intact.
func VerifyHeadMembers(commitWire []byte, accountID identity.AccountID, nodeID identity.DeviceID, nodeSigning, nodeAgreement []byte) (HeadMembers, account.TrustStateV2, bool) {
	state, err := trust.DecodeTrustStateV2(commitWire)
	if err != nil || state.AccountID != accountID {
		return nil, account.TrustStateV2{}, false
	}
	if signer, found := trust.MemberV2(state.Members, state.SignerDeviceID); found {
		if signer.Suite != account.SuiteP256V1 || !account.VerifyProtocolSignature(account.OperationTrustStateVerify, account.RoleDeviceSigning, signer.PublicBundle.SigningKey, account.TrustStateV2Transcript(state), state.Signature) {
			return nil, account.TrustStateV2{}, false
		}
	}
	node, found := trust.NodeRecordV2(state.Members)
	if !found || node.DeviceID != nodeID || !bytes.Equal(node.PublicBundle.SigningKey, nodeSigning) || !bytes.Equal(node.PublicBundle.AgreementKey, nodeAgreement) {
		return nil, account.TrustStateV2{}, false
	}
	members := make(HeadMembers, len(state.Members))
	for _, member := range state.Members {
		members[member.DeviceID] = member
	}
	return members, state, true
}

// Authenticates reports whether record may sign requests to the Node: a
// device whose role and key suite this Node knows (trust.AuthorityV2 admin or
// member). A record of another kind, role or suite is kept and has no
// authority here.
func Authenticates(record account.DeviceTrustRecordV2) bool {
	authority := trust.AuthorityV2(record)
	return authority == trust.AuthorityAdmin || authority == trust.AuthorityMember
}
