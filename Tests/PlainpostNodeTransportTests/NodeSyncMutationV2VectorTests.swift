import Foundation
@testable import PlainpostNodeTransport
import PlainpostTestSupport
import XCTest

/// node-sync-v1's mutation-v2 (team-foundations design §2.7, TF-13): the signed operation v2 and its actor, as
/// `NodeSyncCodec` reads and writes it. The Go readers are internal/node/clientapi `TestVectorMutationV2` (with the
/// Node's policy point: which principal may sign which origin) and core/nodeclient/wire `TestVectorMutationV2`.
/// The authorize cases are the Node's; here their bytes must decode.
final class NodeSyncMutationV2VectorTests: XCTestCase {
    private struct Input: Decodable {
        let op: String
        let operation: String
        let principal: String?
    }

    private struct Actor: Decodable, Equatable {
        let origin: String
        let runID: String?
        let surface: String?
    }

    private struct Expect: Decodable {
        let transcript: String?
        let actor: Actor?
        let variantKind: String?
        let mutationRequest: String?
        let error: String?
    }

    func testMutationV2Vectors() throws {
        let run = try ProtocolVectors.forEachCase(family: "node-sync-v1", file: "mutation-v2.json") { vector in
            let input = try vector.decodeInput(Input.self)
            let expect = try vector.decodeExpect(Expect.self)
            let raw = Data(input.operation.utf8)
            if input.op == "authorize" {
                _ = try NodeSyncCodec.decodeOperation(raw)
                return
            }
            guard expect.error != "invalid" else {
                try vector.expectEqual((try? NodeSyncCodec.decodeOperation(raw)) == nil, true, "refused")
                return
            }
            let operation = try NodeSyncCodec.decodeOperation(raw)
            try vector.expectEqual(try NodeSyncCodec.encodeOperation(operation), raw, "re-encoded bytes")
            let transcript = try NodeSyncCodec.operationTranscript(operation.unsigned)
            try vector.expectEqual(Self.base64URL(transcript), expect.transcript ?? "", "transcript")
            let actor = operation.unsigned.actor
            try vector.expectEqual(Actor(origin: actor.origin.rawValue, runID: actor.runID, surface: actor.surface), expect.actor, "actor")
            try vector.expectEqual(Self.variantKind(operation.unsigned.operation), expect.variantKind ?? "", "variant kind")
            if let request = expect.mutationRequest {
                let encoded = try NodeSyncCodec.encodeMutationRequest(NodeSyncMutationRequest(canonicalOperation: raw))
                try vector.expectEqual(String(decoding: encoded, as: UTF8.self), request, "mutation request")
            }
        }
        XCTAssertGreaterThan(run.ran, 0)
        XCTAssertEqual(run.skipped, 0)
    }

    func testAnActorIsCheckedWhereItIsMade() {
        XCTAssertThrowsError(try NodeSyncOperationActor(origin: .agent), "an agent names its run")
        XCTAssertThrowsError(try NodeSyncOperationActor(origin: .human, runID: "run-1"), "a person's change belongs to no run")
        XCTAssertThrowsError(try NodeSyncOperationActor(origin: .human, surface: "Agent Chat"), "a surface is a token")
        XCTAssertNoThrow(try NodeSyncOperationActor(origin: .rule, surface: "rule"))
        XCTAssertEqual(NodeSyncOperationActor.human.origin, .human)
    }

    private static func base64URL(_ data: Data) -> String {
        data.base64EncodedString().replacingOccurrences(of: "+", with: "-").replacingOccurrences(of: "/", with: "_").replacingOccurrences(of: "=", with: "")
    }

    /// The variant's wire kind, read back from its canonical JSON.
    private static func variantKind(_ variant: NodeSyncOperationVariant) -> String {
        guard let data = try? NodeSyncCodec.encodeOperationVariant(variant),
              let object = try? JSONSerialization.jsonObject(with: data) as? [String: Any] else { return "" }
        return object["kind"] as? String ?? ""
    }
}
