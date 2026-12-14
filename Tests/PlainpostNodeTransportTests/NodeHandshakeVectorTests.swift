import Foundation
import PlainpostTestSupport
import XCTest
@testable import PlainpostNodeTransport

/// The Swift reader of the version handshake's vectors
/// (`Protocol/node-session-v1/fixtures/handshake-v1.json`). The Go twin is
/// `Services/PlainpostGo/protocol/handshake` (`TestVectorHandshake`).
final class NodeHandshakeVectorTests: XCTestCase {
    private struct Input: Decodable {
        let rule: String
        let platform: String?
        let version: String?
        let level: Int?
        let nodeLevel: Int?
        let clientLevel: Int?
        let hosted: Bool?
        let client: String?
        let node: String?
        /// A list for `clientHeaders`, the header's text for `admit`.
        let featureList: [String]?
        let featureText: String?

        private enum CodingKeys: String, CodingKey { case rule, platform, version, level, nodeLevel, clientLevel, hosted, client, node, features }

        init(from decoder: Decoder) throws {
            let container = try decoder.container(keyedBy: CodingKeys.self)
            rule = try container.decode(String.self, forKey: .rule)
            platform = try container.decodeIfPresent(String.self, forKey: .platform)
            version = try container.decodeIfPresent(String.self, forKey: .version)
            level = try container.decodeIfPresent(Int.self, forKey: .level)
            nodeLevel = try container.decodeIfPresent(Int.self, forKey: .nodeLevel)
            clientLevel = try container.decodeIfPresent(Int.self, forKey: .clientLevel)
            hosted = try container.decodeIfPresent(Bool.self, forKey: .hosted)
            client = try container.decodeIfPresent(String.self, forKey: .client)
            node = try container.decodeIfPresent(String.self, forKey: .node)
            featureList = try? container.decodeIfPresent([String].self, forKey: .features)
            featureText = try? container.decodeIfPresent(String.self, forKey: .features)
        }
    }

    private struct Expect: Decodable {
        let client: String?
        let features: String?
        let refused: Bool?
        let answer: String?
        let minimumProtocol: Int?
        let level: Int?
        let nodeLevel: Int?
        let standing: String?
        let failure: String?
    }

    func testVectorHandshake() throws {
        var rules: [String: Int] = [:]
        let run = try ProtocolVectors.forEachCase(family: "node-session-v1", file: "handshake-v1.json") { vector in
            let input = try vector.decodeInput(Input.self)
            let expect = try vector.decodeExpect(Expect.self)
            rules[input.rule, default: 0] += 1
            switch input.rule {
            case "clientHeaders":
                let client = NodeHandshake.Client(platform: input.platform ?? "", version: input.version ?? "",
                                                  level: input.level ?? 0, features: input.featureList ?? [])
                let written = client.clientValue.flatMap { value in client.featuresValue.map { (value, $0) } }
                try vector.expectEqual(written == nil, expect.refused ?? false, "refused")
                if let written {
                    try vector.expectEqual(written.0, expect.client ?? "?", "client")
                    try vector.expectEqual(written.1, expect.features ?? "?", "features")
                    // What a client writes, a Node reads back as the same client.
                    try vector.expectEqual(NodeHandshake.parseClient(written.0, features: written.1), .declared(client), "read back")
                }
            case "admit":
                let answer = NodeHandshake.admit(nodeLevel: input.nodeLevel ?? 0, hosted: input.hosted ?? false,
                                                 client: input.client, features: input.featureText)
                try vector.expectEqual(answer.admission.rawValue, expect.answer ?? "?", "answer")
                try vector.expectEqual(answer.minimum, expect.minimumProtocol ?? -1, "minimumProtocol")
                try vector.expectEqual(answer.client?.level ?? 0, expect.level ?? 0, "level")
            case "node":
                let level = NodeHandshake.parseNode(input.node)
                try vector.expectEqual(level, expect.nodeLevel ?? -1, "nodeLevel")
                try vector.expectEqual(NodeHandshake.judgeNode(clientLevel: input.clientLevel ?? 0, nodeLevel: level).rawValue, expect.standing ?? "?", "standing")
                if let node = input.node, level != 0 {
                    try vector.expectEqual(NodeHandshake.nodeValue(level), node, "node value")
                }
            case "decodeFailure":
                try vector.expectEqual(NodeHandshake.judgeDecodeFailure(clientLevel: input.clientLevel ?? 0, nodeLevel: input.nodeLevel ?? 0).rawValue,
                                       expect.failure ?? "?", "failure")
            default:
                XCTFail("unknown rule \(input.rule)")
            }
        }
        XCTAssertEqual(run, ProtocolVectorRun(ran: 39, skipped: 0, pendingIDs: []))
        XCTAssertEqual(rules, ["clientHeaders": 7, "admit": 22, "node": 7, "decodeFailure": 3])
    }

    /// This app names its platform, a version and the current level, and a Node at that level serves it.
    func testThisAppIsServedByANodeAtItsLevel() throws {
        let current = NodeHandshake.current
        let client = try XCTUnwrap(current.clientValue)
        let features = try XCTUnwrap(current.featuresValue)
        XCTAssertEqual(current.level, NodeHandshake.level)
        XCTAssertTrue(current.has(NodeHandshake.mutationRecorded))
        #if os(iOS)
        XCTAssertEqual(current.platform, "ios")
        #elseif os(macOS)
        XCTAssertEqual(current.platform, "macos")
        #endif
        for hosted in [true, false] {
            XCTAssertEqual(NodeHandshake.admit(nodeLevel: NodeHandshake.level, hosted: hosted, client: client, features: features).admission, .served)
        }
    }

    /// This app is older than its Node serves: the Node's client_update_required, or an answer from a Node above this
    /// app's level it could not decode. Both read as Update Plainpost, nothing else does.
    func testUpdateRequiredReadsAsAnUpdatePrompt() {
        XCTAssertTrue(NodeSyncClientError.updateRequired.isUpdateRequired)
        XCTAssertTrue(NodeSyncClientError.problem(.invalidRequest, reason: .clientUpdateRequired).isUpdateRequired)
        XCTAssertFalse(NodeSyncClientError.problem(.invalidRequest).isUpdateRequired)
        XCTAssertFalse(NodeSyncClientError.invalidResponse.isUpdateRequired)
    }
}
