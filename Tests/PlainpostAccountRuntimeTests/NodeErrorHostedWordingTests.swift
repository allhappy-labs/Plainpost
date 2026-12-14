import Foundation
import XCTest
import PlainpostCore
@testable import PlainpostAccountRuntime
@testable import PlainpostNodeTransport

/// P1-6 Task 11c: the Node mail authority's words follow this process's wording
/// (`PlainpostNodeWording.process`): "Plainpost Sync" and no server instructions for hosted users,
/// your own server's words unchanged.
final class NodeErrorHostedWordingTests: XCTestCase {
    private static func messages() -> [String] {
        let errors: [NodeSyncClientError] = [.conflict, .invalidResponse, .notFound, .transport, .transportAfterDispatch]
            + NodeSyncProblem.allCases.map { NodeSyncClientError.problem($0) }
        var texts = errors.compactMap { error -> String? in
            switch NodeSyncCoreMapping.error(error) {
            case let PlainpostError.validationFailed(message), let PlainpostError.permissionDenied(message), let PlainpostError.notFound(message): message
            default: nil
            }
        }
        texts += NodeSyncProblemReason.allCases.compactMap(\.plainMessage)
        return texts
    }

    func testHostedWordsNeverNameASyncNode() {
        let previous = PlainpostNodeWording.process
        PlainpostNodeWording.process = .hosted
        defer { PlainpostNodeWording.process = previous }
        let texts = Self.messages()
        XCTAssertGreaterThan(texts.count, 15)
        for text in texts {
            for term in ["Sync Node", "Node", "Tailscale", "update your", "running and online", "DNS"] where text.localizedCaseInsensitiveContains(term) {
                XCTFail("hosted text says \"\(term)\": \(text)")
            }
        }
        // Still told apart: a passing failure is still worth retrying.
        XCTAssertTrue(NodeSyncCoreMapping.isUnavailable(NodeSyncCoreMapping.error(.transport)))
        XCTAssertTrue(NodeSyncCoreMapping.isUnavailable(NodeSyncCoreMapping.error(.problem(.unavailable, reason: .providerTimeout))))
    }

    func testSelfHostWordsAreUnchanged() {
        XCTAssertEqual(PlainpostNodeWording.process, .selfHost)
        XCTAssertEqual(NodeSyncCoreMapping.unreachableMessage, "Plainpost couldn’t reach your server. Check that it’s running and online, then try again.")
        XCTAssertEqual(NodeSyncCoreMapping.nodeBusyMessage, "Your own server can’t do this right now. Try again in a moment.")
        XCTAssertEqual(NodeSyncProblemReason.providerDNS.plainMessage, "Your server couldn’t find the mail server. Check the server name, or your server’s DNS.")
        XCTAssertEqual(NodeSyncProblemReason.providerAuthentication.plainMessage, "The mail server didn’t accept your own server’s password. Sign in again.")
        XCTAssertEqual(NodeSyncCoreMapping.error(.problem(.unauthorized)) as? PlainpostError,
                       .permissionDenied("Your server didn’t accept this request. In Settings ▸ Plainpost Sync, check that this device still uses your server, then try again."))
        XCTAssertEqual(NodeSyncCoreMapping.error(.problem(.invalidRequest)) as? PlainpostError,
                       .validationFailed("Your server couldn’t do this. If it keeps happening, update your server."))
    }
}
