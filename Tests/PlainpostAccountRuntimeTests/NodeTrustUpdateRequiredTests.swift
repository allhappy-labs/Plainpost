import Foundation
import XCTest
@testable import PlainpostAccountRuntime
@testable import PlainpostNodeMailMode
@testable import PlainpostNodeTransport
import PlainpostServiceIPC

/// Every route of a Sync Node answers the version handshake (issue #22): a trust, join, recovery or Server Setup
/// request from an app below the Node's minimum gets HTTP 426 `client_update_required`. The trust clients read that
/// as "update Plainpost", never as an answer that failed a check, which a reconnect takes for another Node's.
final class NodeTrustUpdateRequiredTests: XCTestCase {
    private func response(_ status: Int, _ body: Data) -> NodeHTTPResponse {
        NodeHTTPResponse(statusCode: status, url: URL(string: "https://node.example/v1/trust/chain")!, headers: [:], body: body)
    }

    func testTheHandshakesRefusalIsAnUpdateNotAnUntrustedAnswer() throws {
        let refusal = try NodeSyncCodec.encodeProblem(.init(category: .invalidRequest, reason: .clientUpdateRequired, minimumProtocol: 2))
        XCTAssertTrue(NodeTrustClient.saysUpdatePlainpost(response(426, refusal)))
        XCTAssertThrowsError(try NodeTrustClient.problem(response(426, refusal))) {
            XCTAssertEqual($0 as? NodeTrustClientError, .appUpdateRequired)
        }
    }

    /// The page shows it as its own cause, with the words a refused action shows.
    func testThePageSaysUpdatePlainpost() {
        XCTAssertEqual(NodeAccountTrustActions.failure(for: NodeTrustClientError.appUpdateRequired), .appUpdateRequired)
        XCTAssertEqual(NodeAccountTrustActions.failure(for: NodeTrustClientError.untrustedResponse), .untrusted)
    }

    func testOnlyThatRefusalReadsAsAnUpdate() throws {
        let refusal = try NodeSyncCodec.encodeProblem(.init(category: .invalidRequest, reason: .clientUpdateRequired, minimumProtocol: 2))
        let other = try NodeSyncCodec.encodeProblem(.init(category: .invalidRequest))
        // The status and the reason both have to say it: a 426 with other words, and those words on another status,
        // are answers this client cannot use.
        for answer in [response(426, other), response(426, Data("not json".utf8)), response(400, refusal), response(403, refusal)] {
            XCTAssertFalse(NodeTrustClient.saysUpdatePlainpost(answer), "\(answer.statusCode)")
            XCTAssertThrowsError(try NodeTrustClient.problem(answer)) {
                XCTAssertEqual($0 as? NodeTrustClientError, .untrustedResponse, "\(answer.statusCode)")
            }
        }
        // A trust problem is still read as one.
        XCTAssertThrowsError(try NodeTrustClient.problem(response(503, Data()))) {
            XCTAssertEqual($0 as? NodeTrustClientError, .unavailable)
        }
    }
}
