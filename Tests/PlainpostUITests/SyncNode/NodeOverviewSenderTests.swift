import Foundation
import PlainpostNodeTransport
import PlainpostProtocolTypes
import XCTest
@testable import PlainpostUI

/// #76: the Sync Node page reads its chosen membership's Node through the core's `NodeOverview`; each part answers as
/// that Node did, and nothing else is answered (no other Node's data by accident).
final class NodeOverviewSenderTests: XCTestCase {
    private static let status = Data(#"{"kind":"node-sync.status-result.v1"}"#.utf8)

    private static func overview(mailAccounts: CoreAPIV1.NodeOverviewRead) -> CoreAPIV1.NodeOverviewResult {
        .init(nodeID: "n2", nodeAccountID: "member-2",
              status: .init(status: 200, body: status.base64EncodedString()),
              capabilities: .init(status: 404, body: ""),
              mailAccounts: mailAccounts)
    }

    func testEachPartAnswersAsItsNodeDid() async throws {
        let sender = await NodeOverviewSender.load(nodeID: "n2") { nodeID in
            XCTAssertEqual(nodeID, "n2")
            return Self.overview(mailAccounts: .init(failure: .nodeUnreachable))
        }
        let status = try await sender.send(method: "GET", path: "/v1/status", body: Data(), maximumResponseBytes: 1 << 20)
        XCTAssertEqual(status.statusCode, 200)
        XCTAssertEqual(status.body, Self.status)
        let capabilities = try await sender.send(method: "GET", path: "/v1/capabilities", body: Data(), maximumResponseBytes: 1 << 20)
        XCTAssertEqual(capabilities.statusCode, 404, "an answer of any status is an answer")
        do {
            _ = try await sender.send(method: "GET", path: "/v1/mail/accounts", body: Data(), maximumResponseBytes: 1 << 20)
            XCTFail("a part the core couldn't read answered")
        } catch let error as NodeSessionError {
            XCTAssertEqual(error, .nodeUnreachable)
        }
    }

    func testNothingElseIsAnswered() async {
        let sender = await NodeOverviewSender.load(nodeID: "n2") { _ in Self.overview(mailAccounts: .init(status: 200, body: "")) }
        for (method, path) in [("POST", "/v1/status"), ("GET", "/v1/mail/messages")] {
            do {
                _ = try await sender.send(method: method, path: path, body: Data(), maximumResponseBytes: 1 << 20)
                XCTFail("\(method) \(path) answered")
            } catch {}
        }
        // An overview the core refused (no client serves that Node): every read fails.
        let refused = await NodeOverviewSender.load(nodeID: "n9") { _ in throw NodeSessionError.transportFailure }
        do {
            _ = try await refused.send(method: "GET", path: "/v1/status", body: Data(), maximumResponseBytes: 1 << 20)
            XCTFail("a refused overview answered")
        } catch {}
    }
}
