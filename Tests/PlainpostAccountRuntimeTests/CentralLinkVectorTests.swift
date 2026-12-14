import CryptoKit
import Foundation
import XCTest
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime

/// Swift↔Go contract vectors for the Central link (Batch 7):
/// `Protocol/account-v1/fixtures/central-link-v1.json`, made by Go
/// (`linkwire.TestCentralLinkVectors`). Every wire Swift writes must be Go's bytes, and
/// every signature Go made must verify here.
final class CentralLinkVectorTests: XCTestCase {
    private static let fixture = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent().appendingPathComponent("Protocol/account-v1/fixtures/central-link-v1.json")

    private func vectors() throws -> [String: Any] {
        try XCTUnwrap(JSONSerialization.jsonObject(with: Data(contentsOf: Self.fixture)) as? [String: Any])
    }

    private func wire(_ vectors: [String: Any], _ key: String) throws -> Data { Data(try XCTUnwrap(vectors[key] as? String).utf8) }

    private func centralKey(_ vectors: [String: Any]) throws -> (id: String, publicKey: Data) {
        let object = try XCTUnwrap(vectors["centralKey"] as? [String: String])
        return (try XCTUnwrap(object["serverKeyID"]), try AccountWireCodec.decodeBase64URL(XCTUnwrap(object["publicKey"]), exactBytes: 65))
    }

    /// A manifest (already root-checked in real use) that lists the vector's Central key.
    private func manifests(_ key: (id: String, publicKey: Data), status: AccountKeyStatus = .active, purpose: AccountKeyPurpose = .trustPagination) throws -> [AccountBootstrapManifest] {
        [try AccountBootstrapManifest(rootKeyID: "root", manifestVersion: PositiveUInt64(1), notBefore: "2026-01-01T00:00:00Z", expiresAt: "2028-01-01T00:00:00Z", previousManifestDigest: nil, keys: [
            try AccountBootstrapKey(keyID: key.id, purpose: purpose, publicKey: key.publicKey, notBefore: "2026-01-01T00:00:00Z", expiresAt: "2028-01-01T00:00:00Z", status: status),
        ], rootSignature: Data(repeating: 1, count: 64))]
    }

    func testTheNodesChallengeVerifiesAndTheAppleNonceIsGos() throws {
        let vectors = try vectors()
        let data = try wire(vectors, "challengeResult")
        let result = try CentralLinkChallengeResultV1.decode(data)
        XCTAssertEqual(result.encoded, data)
        XCTAssertNil(result.centralOrigin)
        XCTAssertTrue(NodeAccountCrypto.verify(result.challenge, nodeSigningKey: result.payload.nodeSigningPublicKey, kind: CentralLinkKind.challenge))
        XCTAssertFalse(NodeAccountCrypto.verify(result.challenge, nodeSigningKey: try centralKey(vectors).publicKey, kind: CentralLinkKind.challenge))
        XCTAssertEqual(AccountWireCodec.encodeBase64URL(CentralLinkWire.appleNonce(challengePayload: result.challenge.payload)), vectors["appleNonce"] as? String)
        XCTAssertThrowsError(try CentralLinkChallengeResultV1.decode(Data((String(decoding: data, as: UTF8.self) + " ").utf8)))
    }

    func testTheLinkRequestSwiftWritesIsGos() throws {
        let vectors = try vectors()
        let challenge = try CentralLinkChallengeResultV1.decode(wire(vectors, "challengeResult"))
        let expected = try wire(vectors, "linkRequest")
        let token = try XCTUnwrap(JSONSerialization.jsonObject(with: expected) as? [String: Any])["appleIdentityToken"] as? String
        XCTAssertEqual(CentralLinkWire.linkRequest(appleIdentityToken: try XCTUnwrap(token), challenge: challenge.challenge), expected)
    }

    func testTheLinkDocumentVerifiesWithTheManifestKeyOnly() throws {
        let vectors = try vectors()
        let challenge = try CentralLinkChallengeResultV1.decode(wire(vectors, "challengeResult"))
        let result = try CentralLinkResultV1.decode(wire(vectors, "linkResult"))
        XCTAssertEqual(result.encoded, try wire(vectors, "linkResult"))
        XCTAssertTrue(result.answers(challenge.payload))
        let key = try centralKey(vectors)
        let verified = try BootstrapKeyManifestStore.verifyCentralDocument(result.link, manifests: manifests(key), now: result.link.issuedAt)
        XCTAssertEqual(verified, CentralLinkVerifiedKey(serverKeyID: key.id, publicKey: key.publicKey))
        // Revoked, not a pagination key, from the future, or another key: refused.
        XCTAssertThrowsError(try BootstrapKeyManifestStore.verifyCentralDocument(result.link, manifests: manifests(key, status: .revoked), now: result.link.issuedAt))
        XCTAssertThrowsError(try BootstrapKeyManifestStore.verifyCentralDocument(result.link, manifests: manifests(key, purpose: .bootstrapChallenge), now: result.link.issuedAt))
        XCTAssertThrowsError(try BootstrapKeyManifestStore.verifyCentralDocument(result.link, manifests: manifests(key), now: result.link.issuedAt.addingTimeInterval(-301)))
        let other = (id: key.id, publicKey: P256.Signing.PrivateKey().publicKey.x963Representation)
        XCTAssertThrowsError(try BootstrapKeyManifestStore.verifyCentralDocument(result.link, manifests: manifests(other), now: result.link.issuedAt))
        // A link for another challenge doesn't answer this one.
        let otherChallenge = CentralLinkChallengeV1(accountID: challenge.payload.accountID, expiresAt: challenge.payload.expiresAt, nodeAgreementPublicKey: challenge.payload.nodeAgreementPublicKey, nodeID: challenge.payload.nodeID, nodeSigningPublicKey: challenge.payload.nodeSigningPublicKey, nonce: Data(repeating: 7, count: 32))
        XCTAssertFalse(result.answers(otherChallenge))
    }

    func testTheNodeWiresSwiftWritesAreGos() throws {
        let vectors = try vectors()
        let result = try CentralLinkResultV1.decode(wire(vectors, "linkResult"))
        let key = try centralKey(vectors)
        // The vectors are made under Central's one origin, the one the apps are built with.
        XCTAssertEqual(vectors["origin"] as? String, "https://api.plainpost.dev")
        XCTAssertEqual(CentralLinkWire.linkInstall(result: result, origin: try XCTUnwrap(vectors["origin"] as? String), centralKeyID: key.id, centralPublicKey: key.publicKey), try wire(vectors, "linkInstall"))

        let pushWire = try wire(vectors, "pushToken")
        let push = try XCTUnwrap(JSONSerialization.jsonObject(with: pushWire) as? [String: Any])
        let head = try NodeTrustCheckpointV1.decode(JSONSerialization.data(withJSONObject: XCTUnwrap(push["trustHead"]), options: [.sortedKeys]))
        XCTAssertEqual(push["transport"] as? String, CentralLinkTransport.apns.rawValue)
        XCTAssertEqual(CentralLinkWire.pushToken(
            agreementPublicKey: try AccountWireCodec.decodeBase64URL(XCTUnwrap(push["agreementPublicKey"] as? String)),
            route: try CentralLinkPushRoute.apns(
                token: try AccountWireCodec.decodeBase64URL(XCTUnwrap(push["token"] as? String)),
                topic: try XCTUnwrap(push["topic"] as? String), environment: try XCTUnwrap(push["environment"] as? String)
            ),
            trustHead: head
        ), pushWire)
        XCTAssertEqual(try CentralLinkWire.decodePushTokenResult(wire(vectors, "pushTokenResult")), .registered)

        let state = try CentralLinkStateV1.decode(wire(vectors, "linkState"))
        XCTAssertEqual(state.state, .on)
        XCTAssertEqual(state.features, [CentralLinkCapability.push])
        XCTAssertEqual(state.encoded(), try wire(vectors, "linkState"))
        let status = try CentralLinkStateV1.decodeStatusObject(wire(vectors, "statusCentralLink"))
        XCTAssertEqual(status, state)
        XCTAssertThrowsError(try CentralLinkStateV1.decodeStatusObject(wire(vectors, "linkState")))

        let order = try CentralLinkDeletionOrderResultV1.decode(wire(vectors, "deletionOrderResult"))
        let challenge = try CentralLinkChallengeResultV1.decode(wire(vectors, "challengeResult"))
        XCTAssertTrue(NodeAccountCrypto.verify(order.order, nodeSigningKey: challenge.payload.nodeSigningPublicKey, kind: CentralLinkKind.deletionOrder))
        XCTAssertEqual(CentralLinkWire.linkDeleteRequest(order: order.order), try wire(vectors, "linkDeleteRequest"))
    }

    func testEntitlementsVerifyAndDecode() throws {
        let vectors = try vectors()
        let document = try CentralDocumentV1.decode(wire(vectors, "entitlements"), kind: CentralLinkKind.entitlements)
        XCTAssertNoThrow(try BootstrapKeyManifestStore.verifyCentralDocument(document, manifests: manifests(centralKey(vectors)), now: document.issuedAt))
        let entitlements = try CentralLinkEntitlementsV1.decode(document.payload)
        XCTAssertEqual(entitlements.features, [CentralLinkCapability.push])
        XCTAssertThrowsError(try CentralDocumentV1.decode(wire(vectors, "entitlements"), kind: CentralLinkKind.linkDocument))
    }

    /// Review S1: the link state is read tolerantly. A state this app doesn't know reads as
    /// stopped, a `reason` (or any other member a newer Node adds) is accepted, a kind that
    /// doesn't belong still fails.
    func testTheLinkStateReadsAStoppedOrUnknownStateAndExtraMembers() throws {
        let stopped = try CentralLinkStateV1.decodeStatusObject(Data(#"{"features":[],"reason":"credential-refused","state":"stopped"}"#.utf8))
        XCTAssertEqual(stopped.state, .stopped)
        XCTAssertEqual(stopped.reason, "credential-refused")
        let unknown = try CentralLinkStateV1.decodeStatusObject(Data(#"{"features":["push"],"since":"x","state":"paused"}"#.utf8))
        XCTAssertEqual(unknown.state, .stopped)
        XCTAssertEqual(unknown.features, ["push"])
        let routed = try CentralLinkStateV1.decode(Data(#"{"features":[],"kind":"node.central-link-state.v1","state":"stopped"}"#.utf8))
        XCTAssertEqual(routed.state, .stopped)
        XCTAssertThrowsError(try CentralLinkStateV1.decodeStatusObject(Data(#"{"features":[],"kind":"node.central-link-state.v1","state":"on"}"#.utf8)))
        XCTAssertThrowsError(try CentralLinkStateV1.decodeStatusObject(Data(#"{"features":[]}"#.utf8)))
        // Status keeps reading when the member is one this app can't use.
        XCTAssertEqual(CentralLinkStateV1.State.reading("on"), .on)
        XCTAssertEqual(CentralLinkStateV1.State.reading("turning-off"), .turningOff)
    }
}
