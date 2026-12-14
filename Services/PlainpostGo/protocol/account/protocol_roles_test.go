package account

import "testing"

// A Node Sync mutation is a client-signed command, not a pagination proof.
// This guards role confusion between same-shaped P-256 keys.
func TestNodeSyncMutationVerificationHasFixedDeviceSigningRole(t *testing.T) {
	if !ProtocolRoleAllows(OperationNodeSyncMutationVerify, RoleDeviceSigning) || ProtocolRoleAllows(OperationNodeSyncMutationVerify, RolePagination) || ProtocolRoleAllows(OperationNodeSyncMutationVerify, RoleRoot) {
		t.Fatal("node sync mutation verification role is not fixed to device signing")
	}
}
