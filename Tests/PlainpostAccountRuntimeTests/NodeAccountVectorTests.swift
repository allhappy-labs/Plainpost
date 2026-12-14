import CryptoKit
import Foundation
import PlainpostTestSupport
import XCTest
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime

/// Reads Protocol/account-v1/fixtures/node-account-v2.json, the Sync Node's trust v2 documents (trust-transcript.md,
/// "Trust v2 on the Sync Node"); the Go reader is `TestVectorNodeAccountV2` (protocol/trust). Every document decodes
/// to its exact bytes, the join documents bind each other, the route bodies Swift writes are the fixture's bytes, and a
/// device's own rules (the chain and the Node-account evidence rules) accept exactly the steps the Node accepts.
final class NodeAccountVectorTests: XCTestCase {
    private struct Key: Decodable {
        let name, deviceID, kind, signingScalar, agreementScalar, signingKey, agreementKey: String
        let personID, platform, role: String?
    }

    private struct Step: Decodable {
        let name, note, now, entry, commitDigest, expect: String
        let evidence, evidenceDigest, request, act: String?
        let notices: Int
    }

    private struct Join: Decodable {
        let offer, offerTranscriptHex, secret, macKey, macKeyDigest, request, requestTranscriptHex, requestDigest, requestMAC, pending: String
    }

    private struct Fixture: Decodable {
        let kind: String
        let schemaVersion: Int
        let accountID, capabilityID, origin, noiseStaticPublicKey: String
        let keys: [Key]
        let join: Join
        let steps: [Step]
    }

    private func fixture() throws -> Fixture {
        let url = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Protocol/account-v1/fixtures/node-account-v2.json")
        let file = try JSONDecoder().decode(Fixture.self, from: Data(contentsOf: url))
        XCTAssertEqual(file.kind, "account-v1.node-account-v2-vectors")
        XCTAssertEqual(file.schemaVersion, 1)
        return file
    }

    private func b64(_ text: String) throws -> Data { try AccountWireCodec.decodeBase64URL(text) }
    private func hex(_ data: Data) -> String { data.map { String(format: "%02x", $0) }.joined() }

    /// trust-v2.json's `node-append` cases (Go: `runNodeAppendV2` on `ValidateNodeSuccessorV2`): a device applies the
    /// Node's order to one entry on its head, the link before the signer's suite. The other ops are TrustV2VectorTests'.
    func testTrustV2NodeAppendCases() throws {
        var checked = 0
        try ProtocolVectors.forEachCase(family: "account-v1", file: "trust-v2.json") { vector in
            guard case let .object(input) = vector.input, case .string("node-append")? = input["op"] else { return }
            guard case let .string(entryWire)? = input["entry"] else { throw AccountProtocolError.malformedWire }
            let head = try AccountTrustCodecV2.decodeState(try XCTUnwrap(input["head"]).data())
            let entry = try NodeTrustHistoryEntryV2.decode(Data(entryWire.utf8))
            var chain = try AccountTrustChainV2(
                checkpoint: AccountTrustCheckpointV2(accountID: head.accountID, epoch: head.epoch, revision: head.revision, commitDigest: head.commitDigest, policy: head.policy),
                head: head
            )
            let actual: ProtocolJSON
            do {
                _ = try AccountTrustCoordinator.append(entry, to: &chain)
                throw ProtocolVectorError.failed(caseID: vector.id, underlying: "node-append accepted the entry; its cases pin refusals")
            } catch is AccountTrustUpdateRequired {
                actual = .object(["result": .string("update-required")])
            } catch let rejection as AccountTrustV2Rejection {
                actual = .object(["result": .string("rejected"), "index": .integer(0), "reason": .string(rejection.reason.rawValue)])
            }
            try vector.expectEqual(actual, vector.expect)
            checked += 1
        }
        XCTAssertEqual(checked, 2)
    }

    func testKeysAreTheirScalars() throws {
        for key in try fixture().keys {
            let signing = try P256.Signing.PrivateKey(rawRepresentation: b64(key.signingScalar))
            let agreement = try P256.KeyAgreement.PrivateKey(rawRepresentation: b64(key.agreementScalar))
            XCTAssertEqual(signing.publicKey.x963Representation, try b64(key.signingKey), key.name)
            XCTAssertEqual(agreement.publicKey.x963Representation, try b64(key.agreementKey), key.name)
        }
    }

    func testJoinDocumentsAreCanonicalAndBindEachOther() throws {
        let join = try fixture().join
        let offer = try NodeJoinOfferV1.decode(Data(join.offer.utf8))
        let request = try NodeJoinRequestV2.decode(Data(join.request.utf8))
        let pending = try NodeJoinPendingV2.decode(Data(join.pending.utf8))
        XCTAssertEqual(offer.wire, Data(join.offer.utf8))
        XCTAssertEqual(request.wire, Data(join.request.utf8))
        XCTAssertEqual(pending.wire, Data(join.pending.utf8))
        let macKey = NodeAccountCrypto.macKey(secret: try b64(join.secret))
        XCTAssertEqual(macKey, try b64(join.macKey))
        XCTAssertEqual(NodeAccountTranscript.macKeyDigest(macKey), try b64(join.macKeyDigest))
        XCTAssertEqual(offer.macKeyDigest, try b64(join.macKeyDigest))
        XCTAssertEqual(hex(NodeAccountTranscript.joinOffer(offer)), join.offerTranscriptHex)
        XCTAssertEqual(hex(NodeAccountTranscript.joinRequest(request)), join.requestTranscriptHex)
        XCTAssertEqual(NodeAccountTranscript.joinRequestDigest(request), try b64(join.requestDigest))
        XCTAssertEqual(NodeAccountCrypto.requestMAC(macKey: macKey, request: request), try b64(join.requestMAC))
        XCTAssertEqual(pending.requestDigest, try b64(join.requestDigest))
        XCTAssertNoThrow(try NodeJoinEvidenceV2(offer: offer, request: request, pending: pending))
        // A request whose signature doesn't verify is refused.
        let forged = try request.signed(Data(repeating: 1, count: 64))
        XCTAssertThrowsError(try NodeJoinRequestV2.decode(forged.wire))
    }

    func testEveryStepDecodesToItsBytesAndADeviceAgreesWithTheNode() throws {
        let file = try fixture()
        var chain = AccountTrustChainV2()
        for step in file.steps {
            let entry = try NodeTrustHistoryEntryV2.decode(Data(step.entry.utf8))
            XCTAssertEqual(entry.wire, Data(step.entry.utf8), step.name)
            XCTAssertEqual(entry.commitDigest, try b64(step.commitDigest), step.name)
            XCTAssertEqual(entry.evidence?.wire, step.evidence.map { Data($0.utf8) }, step.name)
            XCTAssertEqual(entry.state.transition.evidenceDigest, try step.evidenceDigest.map(b64), step.name)
            if let request = step.request {
                XCTAssertTrue(Data(request.utf8).range(of: entry.wire) != nil, step.name)
                XCTAssertEqual(try body(for: entry, chain: chain, request: request), Data(request.utf8), "\(step.name): the route body Swift writes")
            }
            var next = chain
            let accepted: Bool
            do {
                _ = try AccountTrustCoordinator.append(entry, to: &next)
                accepted = true
            } catch {
                accepted = false
            }
            XCTAssertEqual(accepted, step.expect == "accepted", "\(step.name): \(step.note)")
            if accepted { chain = next }
        }
        XCTAssertEqual(chain.head?.revision.value, 8)
    }

    /// The body Swift writes for `entry` on the route the fixture's body names.
    private func body(for entry: NodeTrustHistoryEntryV2, chain: AccountTrustChainV2, request: String) throws -> Data {
        let fields = try NodeAccountRawJSON.members(Data(request.utf8))
        switch try NodeAccountRawJSON.string(XCTUnwrap(fields["kind"])) {
        case "node.genesis-request.v2":
            return try NodeTrustWire.genesisRequest(entry: entry, label: NodeAccountRawJSON.string(XCTUnwrap(fields["label"])))
        case "node.trust-commit-request.v2":
            return NodeTrustWire.commitRequest(parent: NodeTrustCheckpointV1(try XCTUnwrap(chain.head)), entry: entry)
        case "node.recovery-use-request.v2":
            return try NodeTrustWire.recoveryUseRequest(parent: NodeTrustCheckpointV1(try XCTUnwrap(chain.head)), entry: entry, label: NodeAccountRawJSON.string(XCTUnwrap(fields["label"])))
        default:
            XCTFail("unknown route body")
            return Data()
        }
    }

    func testAdminNoticesAndActsOfTheChain() throws {
        let file = try fixture()
        var chain = AccountTrustChainV2()
        var acts: [String: AccountTrustActV2] = [:]
        var notices: [String: Int] = [:]
        for step in file.steps where step.expect == "accepted" {
            let verified = try AccountTrustCoordinator.append(try NodeTrustHistoryEntryV2.decode(Data(step.entry.utf8)), to: &chain)
            acts[step.name] = verified.act
            notices[step.name] = verified.notices.count
        }
        XCTAssertEqual(acts["genesis"], .genesis)
        XCTAssertEqual(acts["join-own-device"], .admissionOwnPerson)
        XCTAssertEqual(acts["operator-admission-new-person"], .operatorAdmission)
        XCTAssertEqual(acts["member-admits-own-device"], .admissionOwnPerson)
        XCTAssertEqual(acts["admin-removes-other-person"], .removalOtherPerson)
        XCTAssertEqual(acts["recovery-use"], .recovery)
        XCTAssertEqual(acts["operator-removal"], .operatorRemoval)
        // Q1 c: every change no admin signed reaches admins.
        XCTAssertEqual(notices["join-own-device"], 0)
        XCTAssertEqual(notices["operator-admission-new-person"], 1)
        XCTAssertEqual(notices["member-admits-own-device"], 1)
        XCTAssertEqual(notices["recovery-use"], 0, "an admin's own recovery key")
        XCTAssertEqual(notices["operator-removal"], 1)
    }

    /// A Node-account device resumes from its own checkpoint at any accepted step and reaches the same head.
    func testCheckpointResumeReachesTheSameHead() throws {
        let entries = try fixture().steps.filter { $0.expect == "accepted" }.map { try NodeTrustHistoryEntryV2.decode(Data($0.entry.utf8)) }
        var full = AccountTrustChainV2()
        for entry in entries { _ = try AccountTrustCoordinator.append(entry, to: &full) }
        for split in 1 ..< entries.count {
            var start = AccountTrustChainV2()
            for entry in entries.prefix(split) { _ = try AccountTrustCoordinator.append(entry, to: &start) }
            var resumed = try AccountTrustChainV2(checkpoint: XCTUnwrap(start.checkpoint), head: XCTUnwrap(start.head))
            for entry in entries.dropFirst(split) { _ = try AccountTrustCoordinator.append(entry, to: &resumed) }
            XCTAssertEqual(resumed.head, full.head)
        }
    }
}
