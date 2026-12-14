import Foundation
import XCTest
@testable import PlainpostAccountRuntime
import PlainpostCore
import PlainpostNodeTransport

/// The Mac's Sync Node authority classifies what it maps, like every other sync path.
final class SmartCategoryClassifierNodeCoreMappingTests: XCTestCase {
    private func message(from: String, listUnsubscribe: String?, body: String = "Body") -> NodeSyncMessage {
        NodeSyncMessage(
            attachments: [], bcc: [], cc: [], conversationKey: "cv1_0123456789abcdef0123456789abcdef01234567", flags: [],
            from: [NodeSyncAddress(displayName: "", mailbox: from)],
            htmlBody: NodeSyncBody(state: .absent, value: nil), id: "m-1",
            inReplyTo: [], labels: [], receivedAt: "2026-10-29T10:00:00Z", references: [],
            replyTo: [], sentAt: "2026-10-29T10:00:00Z", subject: "Hello",
            textBody: NodeSyncBody(state: .complete, value: body), threadID: "thread-1",
            to: [NodeSyncAddress(displayName: "", mailbox: "me@example.com")],
            listUnsubscribe: listUnsubscribe, listUnsubscribePost: nil
        )
    }

    func testNodeCoreMappingRunsClassifier() throws {
        XCTAssertEqual(try NodeSyncCoreMapping.message(message(from: "anna.smith@example.org", listUnsubscribe: nil)).smartCategory, .personal)
        XCTAssertEqual(try NodeSyncCoreMapping.message(message(from: "anna.smith@example.org", listUnsubscribe: "<mailto:u@x.org>")).smartCategory, .newsletter)
        XCTAssertEqual(try NodeSyncCoreMapping.message(message(from: "no-reply@example.org", listUnsubscribe: nil)).smartCategory, .notification)
    }

    func testNodeCoreMappingNormalizesThePreview() throws {
        let mapped = try NodeSyncCoreMapping.message(message(
            from: "anna.smith@example.org", listUnsubscribe: nil, body: "View online\nSee https://x.org/a?utm_source=n  you"
        ))
        XCTAssertEqual(mapped.preview, "See you")
    }
}
