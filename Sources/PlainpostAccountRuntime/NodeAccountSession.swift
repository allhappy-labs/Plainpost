import CryptoKit
import Foundation
import PlainpostAccountProtocol
import PlainpostNodeTransport

extension SyncNodeEndpointReference {
    /// The reference of a Node-account session: the endpoint sealed to this
    /// device's own agreement key, bound to the account, Node and epoch.
    public static func nodeAccount(accountID: PlainpostAccountID, nodeID: AccountDeviceID, trustEpoch: AccountTrustEpoch, endpoint: NodeEndpointURL, identity: AccountDeviceIdentity) throws -> SyncNodeEndpointReference {
        let aad = Data("Plainpost.NodeAccountEndpointReference.v1\u{0}\(accountID.rawValue)\u{0}\(nodeID.rawValue)\u{0}\(trustEpoch.wireValue)".utf8)
        let shared = try identity.sharedSecret(with: identity.publicBundle.agreementKey)
        let key = shared.hkdfDerivedSymmetricKey(using: SHA256.self, salt: Data(SHA256.hash(data: aad)), sharedInfo: Data("Plainpost.NodeAccountEndpointReference.v1".utf8), outputByteCount: 32)
        let sealed: Data
        do {
            guard let combined = try AES.GCM.seal(Data(endpoint.url.absoluteString.utf8), using: key, authenticating: aad).combined else { throw AccountRuntimeError.cryptographicFailure }
            sealed = combined
        } catch let error as AccountRuntimeError { throw error }
        catch { throw AccountRuntimeError.cryptographicFailure }
        return try SyncNodeEndpointReference(accountID: accountID, nodeID: nodeID, trustEpoch: trustEpoch, endpointCiphertext: sealed)
    }
}

/// Starts and restores the Node session of a Node-account device: a
/// `.joined` session with no Central documents, its own request stream from
/// sequence 1, and the endpoint sealed on this device.
public enum NodeAccountSession {
    /// Saves the session for `membership` and its endpoint. A session that
    /// already exists for the same Node keeps its sequence.
    @discardableResult
    public static func save(membership: NodeAccountMembership, endpoint: NodeEndpointURL, identity: AccountDeviceIdentity, store: SyncNodeEndpointStore) throws -> SyncNodeEndpointReference {
        let reference: SyncNodeEndpointReference
        if let existing = try? store.loadReference(accountID: membership.accountID, nodeID: membership.nodeID, trustEpoch: membership.trustEpoch) {
            guard membership.accepts(existing.session) else { throw AccountRuntimeError.corruptSecret }
            reference = existing.reference
        } else {
            reference = try .nodeAccount(accountID: membership.accountID, nodeID: membership.nodeID, trustEpoch: membership.trustEpoch, endpoint: endpoint, identity: identity)
            try store.save(reference: reference, session: .joined(), clientID: membership.deviceID)
        }
        try store.saveEndpoint(endpoint.url, for: reference, identity: identity)
        return reference
    }

    /// The device's transport to its Node, from Keychain state alone: no
    /// Central, no discovery.
    public static func restore(membership: NodeAccountMembership, identity: AccountDeviceIdentity, store: SyncNodeEndpointStore, client: NodeTLSClient = NodeTLSClient(), responseObserver: NodeSessionTransport.ResponseObserver? = nil) throws -> NodeSessionTransport {
        guard !membership.removed else { throw AccountRuntimeError.secretUnavailable }
        let persisted = try store.loadReference(accountID: membership.accountID, nodeID: membership.nodeID, trustEpoch: membership.trustEpoch)
        guard membership.accepts(persisted.session) else { throw AccountRuntimeError.corruptSecret }
        let endpoint = try NodeEndpointURL(store.loadEndpoint(for: persisted.reference, identity: identity).absoluteString)
        return try NodeSessionTransport(reference: persisted.reference, clientID: membership.deviceID, endpoint: endpoint, store: store, identity: identity, client: client, responseObserver: responseObserver)
    }

    /// Ends the session: the stored reference and endpoint go. The caller
    /// also drops the Node-backed mail data (`SyncNodeAccountRelease`).
    public static func remove(membership: NodeAccountMembership, store: SyncNodeEndpointStore) throws {
        guard let persisted = try? store.loadReference(accountID: membership.accountID, nodeID: membership.nodeID, trustEpoch: membership.trustEpoch) else { return }
        try store.remove(for: persisted.reference)
    }
}
