package account

// ProtocolOperation names a cryptographic operation whose key role is fixed by
// the account-v1 protocol. The wire operation, not caller input, selects it.
type ProtocolOperation string

const (
	OperationManifestVerify          ProtocolOperation = "manifest.verify"
	OperationTrustRecordVerify       ProtocolOperation = "trust.record.verify"
	OperationTrustStateVerify        ProtocolOperation = "trust.state.verify"
	OperationPackageSignatureVerify  ProtocolOperation = "package.signature.verify"
	OperationMetadataSignatureVerify ProtocolOperation = "metadata.signature.verify"
	OperationNodeSyncMutationVerify  ProtocolOperation = "node-sync.mutation.verify"
	// Node-account operations. The Sync Node signs with the signing key of
	// its own trust record, so its documents use the device signing role.
	OperationNodeJoinOfferVerify    ProtocolOperation = "node-join.offer.verify"
	OperationNodeJoinRequestVerify  ProtocolOperation = "node-join.request.verify"
	OperationNodeJoinStatusVerify   ProtocolOperation = "node-join.status.verify"
	OperationNodeDocumentVerify     ProtocolOperation = "node.document.verify"
	OperationNodePresentationVerify ProtocolOperation = "node.presentation.verify"
	// OperationRecoveryMemberVerify is a recovery key signing its own
	// admission evidence.
	OperationRecoveryMemberVerify ProtocolOperation = "recovery.member.verify"
	// OperationRecoveryUseVerify is a recovery key authorizing its own use.
	OperationRecoveryUseVerify ProtocolOperation = "recovery.use.verify"
	// OperationRecoveryChainVerify is a recovery key's proof on a chain read.
	OperationRecoveryChainVerify ProtocolOperation = "recovery.chain.verify"
	// OperationCentralDocumentVerify is a Central-signed Central link
	// document (the link, its entitlements), signed by the same
	// trust-pagination key.
	OperationCentralDocumentVerify ProtocolOperation = "central.document.verify"
	// OperationCentralLinkRequestVerify is a Sync Node's proof on a request
	// it sends Central under its Central link, signed with the Node's own
	// signing key (the device signing role of its trust record).
	OperationCentralLinkRequestVerify ProtocolOperation = "central-link.request.verify"
)

// ProtocolKeyRole is a nominal authority. Equal P-256 key shapes are never
// enough to make signing, agreement, root, or online-server roles fungible.
type ProtocolKeyRole string

const (
	RoleRoot            ProtocolKeyRole = "root"
	RolePagination      ProtocolKeyRole = "pagination"
	RoleDeviceSigning   ProtocolKeyRole = "deviceSigning"
	RoleMetadataSigning ProtocolKeyRole = "metadataSigning"
)

// ProtocolRoleAllows is the shared discriminator for both signature and key
// agreement paths. Unknown operations and roles fail closed.
func ProtocolRoleAllows(operation ProtocolOperation, attempted ProtocolKeyRole) bool {
	required, found := requiredProtocolRole(operation)
	return found && attempted == required
}

// VerifyProtocolSignature verifies both nominal authority and P-256 signature.
func VerifyProtocolSignature(operation ProtocolOperation, attempted ProtocolKeyRole, publicKey, transcriptBytes, signature []byte) bool {
	if !ProtocolRoleAllows(operation, attempted) {
		return false
	}
	return VerifyP256Signature(publicKey, transcriptBytes, signature)
}

func requiredProtocolRole(operation ProtocolOperation) (ProtocolKeyRole, bool) {
	switch operation {
	case OperationManifestVerify:
		return RoleRoot, true
	case OperationCentralDocumentVerify:
		return RolePagination, true
	case OperationTrustRecordVerify, OperationTrustStateVerify, OperationPackageSignatureVerify:
		return RoleDeviceSigning, true
	case OperationMetadataSignatureVerify:
		return RoleMetadataSigning, true
	case OperationNodeSyncMutationVerify, OperationCentralLinkRequestVerify:
		return RoleDeviceSigning, true
	case OperationNodeJoinOfferVerify, OperationNodeJoinRequestVerify, OperationNodeJoinStatusVerify, OperationNodeDocumentVerify, OperationNodePresentationVerify, OperationRecoveryMemberVerify, OperationRecoveryUseVerify, OperationRecoveryChainVerify:
		return RoleDeviceSigning, true
	default:
		return "", false
	}
}
