import CryptoKit
import Foundation
import XCTest
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime
@testable import PlainpostNodeMailMode
@testable import PlainpostNodeTransport

/// §6.3: a Node account is admitted by its verified local trust head alone,
/// with no Central session, token or lease.
final class NodeAccountAdmissionTests: XCTestCase {
    private struct Fence: AccountOperationFencing {
        func withLock<T>(accountID _: PlainpostAccountID, _ operation: () throws -> T) throws -> T { try operation() }
    }

    /// A device that set up a Node account: its credential store holds no
    /// Central session, only its identity, its trust and its membership.
    private func ownerDevice() async throws -> (credentials: AccountCredentialStore, membership: NodeAccountMembership, endpoints: SyncNodeEndpointStore, head: AccountTrustStateV2) {
        let secrets = InMemoryAccountSecretStore()
        let trustStore = AccountTrustStore(secretStore: secrets, service: "test.admission.trust", operationFence: Fence())
        let credentials = AccountCredentialStore(secretStore: secrets, service: "test.admission", secureEnclaveIdentityProvider: nil, secureEnclaveIdentityResolver: nil, secureEnclaveAgreementProvider: nil, secureEnclaveAgreementResolver: nil, trustStore: trustStore)
        let identity = try credentials.loadOrCreateDeviceIdentity()
        let accountID = try PlainpostAccountID("80000000-0000-4000-8000-000000000001")
        let deviceID = try AccountDeviceID("80000000-0000-4000-8000-000000000003")
        let nodeID = try AccountDeviceID("80000000-0000-4000-8000-000000000002")
        let nodeSigning = P256.Signing.PrivateKey()
        let origin = "https://node.example.ts.net:8443"
        let draft = try NodeAccountPresentationV1(agreementPublicKey: P256.KeyAgreement.PrivateKey().publicKey.x963Representation, canonicalOrigin: origin, capabilityID: Data(repeating: 3, count: 16), nodeDeviceID: nodeID, noiseStaticPublicKey: Data(repeating: 4, count: 32), presentationSignature: Data(repeating: 1, count: 64), purpose: "genesis", signingPublicKey: nodeSigning.publicKey.x963Representation)
        let presentation = try NodeAccountPresentationV1(agreementPublicKey: draft.agreementPublicKey, canonicalOrigin: origin, capabilityID: draft.capabilityID, nodeDeviceID: nodeID, noiseStaticPublicKey: draft.noiseStaticPublicKey, presentationSignature: AccountDeviceIdentity.normalizedLowS(try nodeSigning.signature(for: draft.transcript).rawRepresentation), purpose: "genesis", signingPublicKey: draft.signingPublicKey)
        let trust = try credentials.makeTrustCoordinator(accountID: accountID, deviceID: deviceID, platform: .macos, identity: identity)
        let genesis = try await trust.makeNodeGenesis(presentation: presentation, noOperatorAdmission: false)
        try await trust.acceptHistory([genesis])
        let membership = try NodeAccountMembership(accountID: accountID, deviceID: deviceID, platform: .macos, nodeID: nodeID, nodeSigningKeyDigest: Data(SHA256.hash(data: presentation.signingPublicKey)), trustEpoch: genesis.state.epoch, label: "Mac")
        try credentials.makeNodeAccountStore().saveMembership(membership)
        let endpoints = try SyncNodeEndpointStore(secretStore: secrets, service: "test.admission.session")
        try NodeAccountSession.save(membership: membership, endpoint: NodeEndpointURL(origin), identity: identity, store: endpoints)
        return (credentials, membership, endpoints, genesis.state)
    }

    func testAdmittedWithNoTokenWhenTheVerifiedHeadHoldsThisDevice() async throws {
        let device = try await ownerDevice()
        let identity = try XCTUnwrap(device.credentials.loadExistingDeviceIdentity())
        XCTAssertEqual(try NodeSessionAdmissionPolicy.nodeAccountAdmission(membership: device.membership, head: device.head, publicBundle: identity.publicBundle), .readWrite)

        let runtime = NodeAccountBrokerRuntime(credentials: device.credentials, endpointStore: device.endpoints, platform: .macos)
        let check = try runtime.check(XCTUnwrap(runtime.activeMembership()))
        XCTAssertEqual(check.admission, .readWrite)
        XCTAssertEqual(check.binding, "node-account/\(device.membership.accountID.rawValue)/\(device.membership.deviceID.rawValue)/\(device.membership.nodeID.rawValue)/1")
        let trusted = await runtime.trustedNode(device.membership)
        XCTAssertEqual(trusted, .node(device.membership.nodeID.rawValue))
    }

    func testNotAdmittedWithoutMembershipInTheHeadOrOnceRemoved() async throws {
        let device = try await ownerDevice()
        let identity = try XCTUnwrap(device.credentials.loadExistingDeviceIdentity())
        // Another key under this device's ID.
        XCTAssertThrowsError(try NodeSessionAdmissionPolicy.nodeAccountAdmission(membership: device.membership, head: device.head, publicBundle: AccountDeviceIdentity.generate().publicBundle)) {
            XCTAssertEqual($0 as? NodeSessionBrokerError, .notAdmitted)
        }
        // A Node record that doesn't match the pinned key.
        let other = try NodeAccountMembership(accountID: device.membership.accountID, deviceID: device.membership.deviceID, platform: .macos, nodeID: device.membership.nodeID, nodeSigningKeyDigest: Data(repeating: 9, count: 32), trustEpoch: device.membership.trustEpoch, label: "Mac")
        XCTAssertThrowsError(try NodeSessionAdmissionPolicy.nodeAccountAdmission(membership: other, head: device.head, publicBundle: identity.publicBundle)) {
            XCTAssertEqual($0 as? NodeSessionBrokerError, .noEnrolledNode)
        }
        // Removed by the verified chain: not admitted, and the Node is gone for this device.
        try device.credentials.makeNodeAccountStore().markRemoved(accountID: device.membership.accountID, deviceID: device.membership.deviceID)
        let runtime = NodeAccountBrokerRuntime(credentials: device.credentials, endpointStore: device.endpoints, platform: .macos)
        let removed = try XCTUnwrap(runtime.activeMembership())
        XCTAssertTrue(removed.removed)
        XCTAssertThrowsError(try runtime.check(removed)) { XCTAssertEqual($0 as? NodeSessionBrokerError, .notAdmitted) }
        let trusted = await runtime.trustedNode(removed)
        XCTAssertEqual(trusted, NodeSessionTrustedNode.none)
    }

    /// A membership item that can't be read fails closed for that device: never the Central path instead.
    func testAnUnreadableMembershipFailsClosed() throws {
        let secrets = FailingMembershipStore()
        let credentials = AccountCredentialStore(secretStore: secrets, service: "test.admission.unreadable", secureEnclaveIdentityProvider: nil, secureEnclaveIdentityResolver: nil, secureEnclaveAgreementProvider: nil, secureEnclaveAgreementResolver: nil, trustStore: AccountTrustStore(secretStore: secrets, service: "test.admission.unreadable.trust", operationFence: Fence()))
        let endpoints = try SyncNodeEndpointStore(secretStore: secrets, service: "test.admission.unreadable.session")
        let runtime = NodeAccountBrokerRuntime(credentials: credentials, endpointStore: endpoints, platform: .macos)
        XCTAssertEqual(runtime.readActiveMembership(), .unreadable)
        XCTAssertNil(runtime.activeMembership())
        // With no item at all, the device is Direct.
        secrets.failing = false
        XCTAssertEqual(runtime.readActiveMembership(), NodeAccountBrokerRuntime.MembershipRead.none)
    }

    /// The identity or trust head that can't be read now is "try again" (`unavailable`, the core's host_failed),
    /// never "no session" (`noActiveSession`), which the hosts show as a Node to reconnect.
    func testAnIdentityThatDoesntReadIsUnavailableNotNoSession() throws {
        let secrets = FailingMembershipStore()
        secrets.failingAccount = "identity.signing.v1"
        let credentials = AccountCredentialStore(secretStore: secrets, service: "test.admission.identity", secureEnclaveIdentityProvider: nil, secureEnclaveIdentityResolver: nil, secureEnclaveAgreementProvider: nil, secureEnclaveAgreementResolver: nil, trustStore: AccountTrustStore(secretStore: secrets, service: "test.admission.identity.trust", operationFence: Fence()))
        let endpoints = try SyncNodeEndpointStore(secretStore: secrets, service: "test.admission.identity.session")
        let runtime = NodeAccountBrokerRuntime(credentials: credentials, endpointStore: endpoints, platform: .macos)
        let membership = try NodeAccountMembership(
            accountID: PlainpostAccountID("6f0c1a2b-3c4d-4e5f-8a9b-0c1d2e3f4a5b"), deviceID: AccountDeviceID("7a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"),
            platform: .macos, nodeID: AccountDeviceID("8b2c3d4e-5f6a-4b7c-9d8e-0f1a2b3c4d5e"), nodeSigningKeyDigest: Data(repeating: 7, count: 32),
            trustEpoch: AccountTrustEpoch(wire: "1"), label: "Mac")
        XCTAssertThrowsError(try runtime.check(membership)) { XCTAssertEqual($0 as? NodeSessionBrokerError, .unavailable) }
        secrets.failing = false
        XCTAssertThrowsError(try runtime.check(membership)) { XCTAssertEqual($0 as? NodeSessionBrokerError, .noActiveSession, "no identity at all is no session") }
    }
}

/// In-memory secrets whose Node-account membership read fails.
private final class FailingMembershipStore: AccountSecretStoring, @unchecked Sendable {
    private let backing = InMemoryAccountSecretStore()
    var failing = true
    var failingAccount = "memberships.v2"
    struct Unreadable: Error {}
    func load(_ key: AccountSecretKey) throws -> AccountSecretRecord? {
        if failing, key.account == failingAccount { throw Unreadable() }
        return try backing.load(key)
    }
    func replace(_ value: Data, key: AccountSecretKey, attributes: AccountSecretAttributes) throws { try backing.replace(value, key: key, attributes: attributes) }
    func compareAndSwap(expected: Data?, replacement: Data, key: AccountSecretKey, attributes: AccountSecretAttributes) throws -> Bool { try backing.compareAndSwap(expected: expected, replacement: replacement, key: key, attributes: attributes) }
    func delete(_ key: AccountSecretKey) throws { try backing.delete(key) }
}
