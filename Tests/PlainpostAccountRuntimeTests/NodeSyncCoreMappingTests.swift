import Foundation
import XCTest
@testable import PlainpostAccountRuntime
import PlainpostCore
import PlainpostNodeTransport

/// `NodeSyncCoreMapping`: a Node message as the device's summary (the mutation encoder's and the router's reads). The
/// Node mail authority these tests once went through was deleted in P6-n2.
final class NodeSyncCoreMappingTests: XCTestCase {
    /// A Node message keeps the Bcc the Node projects.
    func testNodeMessagesKeepTheirBcc() throws {
        let message = NodeSyncMessage(
            attachments: [], bcc: [NodeSyncAddress(displayName: "", mailbox: "boss@example.com")], cc: [], conversationKey: "cv1_0123456789abcdef0123456789abcdef01234567", flags: [],
            from: [NodeSyncAddress(displayName: "Me", mailbox: "me@example.com")],
            htmlBody: NodeSyncBody(state: .absent, value: nil), id: "message-bcc",
            inReplyTo: [], labels: [], receivedAt: "2026-08-26T10:00:00Z", references: [],
            replyTo: [], sentAt: "2026-08-26T10:00:00Z", subject: "Plan",
            textBody: NodeSyncBody(state: .complete, value: "Body"), threadID: "thread-1",
            to: [NodeSyncAddress(displayName: "", mailbox: "maria@example.org")]
        )
        XCTAssertEqual(try NodeSyncCoreMapping.message(message).bcc, [EmailAddress("boss@example.com")])
    }

    func testACompleteNodeMessageMapsToTheDevicesSummary() throws {
        let message = NodeSyncMessage(
            attachments: [NodeSyncAttachment(
                contentDigest: nil,
                contentID: "cid-1",
                disposition: "attachment",
                filename: "invoice.pdf",
                id: "attachment-1",
                mime: "application/pdf",
                size: "12"
            )], bcc: [], cc: [], conversationKey: "cv1_0123456789abcdef0123456789abcdef01234567", flags: ["seen"],
            from: [NodeSyncAddress(displayName: "Sender", mailbox: "sender@example.com")],
            htmlBody: NodeSyncBody(state: .absent, value: nil), id: "message-1",
            inReplyTo: [], labels: ["inbox"], receivedAt: "2026-08-26T10:00:00Z", references: [],
            replyTo: [], sentAt: "2026-08-26T10:00:00Z", subject: "Hello",
            textBody: NodeSyncBody(state: .complete, value: "Body"), threadID: "thread-1",
            to: [NodeSyncAddress(displayName: "Recipient", mailbox: "recipient@example.com")]
        )
        let mapped = try NodeSyncCoreMapping.message(message)
        XCTAssertEqual(mapped.id, MessageID("message-1"))
        XCTAssertEqual(mapped.body, "Body")
        XCTAssertEqual(mapped.from, EmailAddress("sender@example.com"))
        XCTAssertEqual(mapped.labels, ["inbox"])
        XCTAssertEqual(mapped.attachments, [MailAttachment(
            id: "attachment-1",
            filename: "invoice.pdf",
            mimeType: "application/pdf",
            disposition: "attachment",
            byteCount: 12,
            contentDigest: nil
        )])
    }
}
