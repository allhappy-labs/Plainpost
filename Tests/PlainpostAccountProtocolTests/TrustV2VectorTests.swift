import Foundation
import PlainpostTestSupport
import XCTest
@testable import PlainpostAccountProtocol

/// Reads Protocol/account-v1/fixtures/trust-v2.json, the twin of Services/PlainpostGo/protocol/trust/v2_vectors_test.go.
final class TrustV2VectorTests: XCTestCase {
    func testTrustV2Vectors() throws {
        let run = try ProtocolVectors.forEachCase(family: "account-v1", file: "trust-v2.json") { vector in
            guard case let .object(input) = vector.input, case let .string(op)? = input["op"] else { throw AccountProtocolError.malformedWire }
            let actual: ProtocolJSON
            switch op {
            case "record-transcript":
                let record = try AccountTrustCodecV2.decodeRecord(try XCTUnwrap(input["record"]).data())
                actual = .object([
                    "transcript": .string(AccountTrustTranscriptV2.record(record).hexString),
                    "digest": .string(AccountTrustTranscriptV2.recordDigest(record).hexString),
                ])
            case "state-transcript":
                let state = try AccountTrustCodecV2.decodeState(try XCTUnwrap(input["state"]).data())
                actual = .object([
                    "transcript": .string(AccountTrustTranscriptV2.state(state).hexString),
                    "digest": .string(AccountTrustTranscriptV2.commitDigest(state).hexString),
                ])
            case "checkpoint-wire":
                let checkpoint = try AccountTrustCodecV2.decodeCheckpoint(try XCTUnwrap(input["checkpoint"]).data())
                actual = .object(["wire": .string(String(decoding: AccountTrustCodecV2.encodeCheckpoint(checkpoint), as: UTF8.self))])
            case "verify":
                actual = try Self.verify(input)
            case "node-append":
                // The Node-account rule lives on AccountTrustCoordinator.append, which this target can't reach: its
                // reader is NodeAccountVectorTests.testTrustV2NodeAppendCases (AccountRuntime, macOS).
                return
            default:
                throw AccountProtocolError.malformedWire
            }
            try vector.expectEqual(actual, vector.expect)
        }
        XCTAssertGreaterThan(run.ran, 0)
        XCTAssertEqual(run.skipped, 0)
    }

    private static func verify(_ input: [String: ProtocolJSON]) throws -> ProtocolJSON {
        var chain: AccountTrustChainV2
        switch input["from"] {
        case .string("genesis")?:
            chain = AccountTrustChainV2()
        case let .object(from)?:
            let checkpoint = try AccountTrustCodecV2.decodeCheckpoint(try XCTUnwrap(from["checkpoint"]).data())
            let head = try AccountTrustCodecV2.decodeState(try XCTUnwrap(from["head"]).data())
            do { chain = try AccountTrustChainV2(checkpoint: checkpoint, head: head) } catch let rejection as AccountTrustV2Rejection {
                return rejected(-1, rejection.reason)
            }
        default:
            throw AccountProtocolError.malformedWire
        }
        guard case let .array(states)? = input["states"] else { throw AccountProtocolError.malformedWire }
        var acts: [ProtocolJSON] = [], notices: [ProtocolJSON] = []
        for (index, document) in states.enumerated() {
            do {
                let verified = try chain.append(try AccountTrustCodecV2.decodeState(try Self.document(document)))
                acts.append(.string(verified.act.rawValue))
                for notice in verified.notices {
                    notices.append(.object([
                        "act": .string(notice.act.rawValue), "commitDigest": .string(AccountWireCodec.encodeBase64URL(notice.commitDigest)),
                        "deviceID": .string(notice.deviceID.rawValue), "kind": .string(notice.kind), "personID": .string(notice.personID.rawValue),
                        "platform": .string(notice.platform), "revision": .string(notice.revision.wireValue), "signerDeviceID": .string(notice.signerDeviceID.rawValue),
                    ]))
                }
            } catch let rejection as AccountTrustV2Rejection {
                return rejected(index, rejection.reason)
            }
        }
        let head = try XCTUnwrap(chain.head)
        return .object([
            "result": .string("accepted"),
            "head": .object(["commitDigest": .string(AccountWireCodec.encodeBase64URL(chain.headDigest)), "epoch": .string(head.epoch.wireValue), "revision": .string(head.revision.wireValue)]),
            "acts": .array(acts),
            "notices": .array(notices),
            "members": .array(head.members.map { .object(["authority": .string(AccountTrustAuthorityV2($0).rawValue), "deviceID": .string($0.deviceID.rawValue)]) }),
        ])
    }

    /// A state given as a JSON string is the document's exact bytes, fed to the decoder unchanged; an object is its
    /// canonical wire.
    private static func document(_ value: ProtocolJSON) throws -> Data {
        if case let .string(exact) = value { return Data(exact.utf8) }
        return try value.data()
    }

    private static func rejected(_ index: Int, _ reason: AccountTrustV2Reason) -> ProtocolJSON {
        .object(["result": .string("rejected"), "index": .integer(Int64(index)), "reason": .string(reason.rawValue)])
    }

    // MARK: The codec's own refusals (not vector cases: they are about JSON spelling, which each language reads itself)

    private func genesisDocument() throws -> Data {
        let vectors = try ProtocolVectors.load(family: "account-v1", file: "trust-v2.json")
        let vector = try XCTUnwrap(vectors.cases.first { $0.id == "state-v2-transcript-bytes" })
        guard case let .object(input) = vector.input else { throw AccountProtocolError.malformedWire }
        return try XCTUnwrap(input["state"]).data()
    }

    func testCanonicalStateRoundTrips() throws {
        let document = try genesisDocument()
        XCTAssertEqual(AccountTrustCodecV2.encodeState(try AccountTrustCodecV2.decodeState(document)), document)
    }

    func testNonCanonicalStatesAreMalformed() throws {
        let document = String(decoding: try genesisDocument(), as: UTF8.self)
        let variants = [
            document.replacingOccurrences(of: "{\"accountID\"", with: "{ \"accountID\""), // whitespace
            document.replacingOccurrences(of: "\"epoch\":\"1\",\"kind\"", with: "\"epoch\":\"1\",\"extra\":1,\"kind\""), // unknown key
            document.replacingOccurrences(of: "\"epoch\":\"1\",\"kind\"", with: "\"epoch\":\"1\",\"epoch\":\"1\",\"kind\""), // duplicate key
            document.replacingOccurrences(of: "\"revision\":\"1\",\"signature\"", with: "\"revision\":\"01\",\"signature\""), // non-canonical number
            document.replacingOccurrences(of: "\"suite\":\"p256-v1\"", with: "\"suite\":\"P256-v1\""), // suite pattern
            document.replacingOccurrences(of: "\"kind\":\"device\"", with: "\"kind\":\"Device\""), // kind pattern
        ]
        for variant in variants {
            XCTAssertNotEqual(variant, document)
            XCTAssertThrowsError(try AccountTrustCodecV2.decodeState(Data(variant.utf8))) { error in
                XCTAssertEqual((error as? AccountTrustV2Rejection)?.reason, .malformed, variant)
            }
        }
    }

    func testOversizedStateIsCapped() {
        let document = Data(repeating: 0x20, count: AccountTrustV2.maximumStateWireBytes + 1)
        XCTAssertThrowsError(try AccountTrustCodecV2.decodeState(document)) { error in
            XCTAssertEqual((error as? AccountTrustV2Rejection)?.reason, .cap)
        }
    }
}

private extension Data {
    var hexString: String { map { String(format: "%02x", $0) }.joined() }
}
