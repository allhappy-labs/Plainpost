import Foundation
import XCTest
import PlainpostCore
@testable import PlainpostAccountRuntime
@testable import PlainpostNodeTransport

/// What the app says when the Sync Node fails: what happened and what to do, in the
/// product's words, the same on every device. Never the protocol's vocabulary.
final class NodeErrorWordingTests: XCTestCase {
    private static let developerWords = ["The Node ", "Node resource", "mutation", "cursor", "session", "durable", "authority", "invalid", "Mac", "iPhone"]

    func testEveryNodeFailureIsSaidPlainly() throws {
        let errors: [NodeSyncClientError] = [
            .conflict, .invalidResponse, .notFound, .transport, .transportAfterDispatch, .cancelledAfterDispatch,
        ] + NodeSyncProblem.allCases.map { NodeSyncClientError.problem($0) }
        var messages: [String: NodeSyncClientError] = [:]
        for error in errors {
            let message = try XCTUnwrap(Self.message(NodeSyncCoreMapping.error(error)), "\(error)")
            Self.assertPlain(message, "\(error)")
            messages[message] = messages[message] ?? error
        }
        XCTAssertTrue(NodeSyncCoreMapping.error(.cancelled) is CancellationError)
        // Reaching the Node, the Node being busy, and a lost answer are different things to do.
        let unreachable = Self.message(NodeSyncCoreMapping.error(.transport))
        let busy = Self.message(NodeSyncCoreMapping.error(.problem(.unavailable)))
        let dropped = Self.message(NodeSyncCoreMapping.error(.transportAfterDispatch))
        XCTAssertEqual(Set([unreachable, busy, dropped]).count, 3)
        XCTAssertNotEqual(Self.message(NodeSyncCoreMapping.error(.problem(.unknown))), Self.message(NodeSyncCoreMapping.error(.invalidResponse)))
        for error in [NodeSyncClientError.transport, .problem(.unavailable), .transportAfterDispatch, .cancelledAfterDispatch] {
            XCTAssertTrue(NodeSyncCoreMapping.isUnavailable(NodeSyncCoreMapping.error(error)), "\(error) is worth retrying")
        }
        XCTAssertFalse(NodeSyncCoreMapping.isUnavailable(NodeSyncCoreMapping.error(.problem(.invalidRequest))))
    }

    func testAProviderReasonIsSaidPlainlyInsteadOfTheCategory() throws {
        var seen = Set<String>()
        // Hosted refusals (P1-6 Task 5) have no plan copy yet: the category speaks for them,
        // as for a reason the app doesn't know.
        let wordless: Set<NodeSyncProblemReason> = [.sendingLimitReached, .dataExportTooLarge, .eraseUnderway, .mailboxLimitReached]
        for reason in wordless {
            XCTAssertNil(reason.plainMessage, "\(reason)")
            XCTAssertFalse(reason.isPassing, "\(reason)")
        }
        for reason in NodeSyncProblemReason.allCases where reason != .unknown && !wordless.contains(reason) {
            let message = try XCTUnwrap(reason.plainMessage, "\(reason)")
            Self.assertPlain(message, "\(reason)")
            XCTAssertFalse(message.contains(reason.rawValue), "never the wire word: \(message)")
            seen.insert(message)
            for category in [NodeSyncProblem.unavailable, .unauthorized, .invalidRequest, .unknown] {
                XCTAssertEqual(Self.message(NodeSyncCoreMapping.error(.problem(category, reason: reason))), message, "\(category) \(reason)")
            }
            XCTAssertEqual(NodeSyncCoreMapping.isUnavailable(NodeSyncCoreMapping.error(.problem(.unavailable, reason: reason))), reason.isPassing, "\(reason)")
        }
        // Every reason says something different, except `unknown` (no words of its own).
        XCTAssertEqual(seen.count, NodeSyncProblemReason.allCases.count - 1 - wordless.count, "each reason says something different")
        XCTAssertTrue(try XCTUnwrap(NodeSyncProblemReason.providerDNS.plainMessage).contains("find the mail server"))
        XCTAssertTrue(try XCTUnwrap(NodeSyncProblemReason.providerAuthentication.plainMessage).contains("Sign in again"))
        XCTAssertTrue(try XCTUnwrap(NodeSyncProblemReason.nodeMisconfigured.plainMessage).contains("isn’t set up"))
        // A reason only a newer app knows says what the category means.
        XCTAssertNil(NodeSyncProblemReason.unknown.plainMessage)
        for category in NodeSyncProblem.allCases {
            XCTAssertEqual(Self.message(NodeSyncCoreMapping.error(.problem(category, reason: .unknown))),
                           Self.message(NodeSyncCoreMapping.error(.problem(category))), "\(category)")
        }
        // A change that conflicts is still a conflict, whatever the reason.
        XCTAssertEqual(Self.message(NodeSyncCoreMapping.error(.problem(.staleCursor, reason: .providerTimeout))),
                       Self.message(NodeSyncCoreMapping.error(.conflict)))
    }

    func testARefusedChangeSaysWhatToDo() {
        let message = MailIntentRouterRefusal.genericMessage
        Self.assertPlain(message, "refusal")
        XCTAssertTrue(message.hasPrefix("Your server"), message)
        XCTAssertTrue(message.contains("update your server"), message)
    }

    func testHostedReasonsUseTheSpecWords() {
        XCTAssertEqual(NodeSyncProblemReason.providerMethodUnavailable.plainMessage, "This account can’t use Plainpost Sync yet.")
        XCTAssertEqual(NodeSyncProblemReason.hostedPaused.plainMessage, "Plainpost Sync is paused.")
        XCTAssertEqual(NodeSyncProblemReason.hostedSuspended.plainMessage, "Plainpost Sync is turned off for this account. Email support@plainpost.dev.")
        for reason in [NodeSyncProblemReason.providerMethodUnavailable, .hostedPaused, .hostedSuspended] {
            XCTAssertFalse(reason.isPassing, "\(reason)")
        }
    }

    private static func message(_ error: Error) -> String? {
        switch error as? PlainpostError {
        case let .validationFailed(message), let .permissionDenied(message), let .notFound(message): message
        case nil: nil
        }
    }

    private static func assertPlain(_ message: String, _ context: String, file: StaticString = #filePath, line: UInt = #line) {
        XCTAssertTrue(message.contains("server") || message.contains("Plainpost"), "\(context): \(message)", file: file, line: line)
        XCTAssertTrue(message.hasSuffix("."), "\(context): \(message)", file: file, line: line)
        for word in developerWords {
            XCTAssertFalse(message.contains(word), "\(context) says \(word): \(message)", file: file, line: line)
        }
    }
}
