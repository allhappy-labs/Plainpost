import Foundation
import XCTest
@testable import PlainpostNodeTransport

/// A Node message carries its List-Unsubscribe headers, always on the wire (`null` when
/// absent), and is read strictly.
final class NodeSyncListUnsubscribeTests: XCTestCase {
    private func message(_ listUnsubscribe: String?, _ post: String?) -> NodeSyncMessage {
        NodeSyncMessage(
            attachments: [], bcc: [], cc: [], conversationKey: "cv1_0123456789abcdef0123456789abcdef01234567", flags: [], from: [NodeSyncAddress(displayName: "", mailbox: "news@lists.example.test")],
            htmlBody: NodeSyncBody(state: .absent, value: nil), id: "message-1", inReplyTo: [], labels: [],
            receivedAt: "2026-10-28T10:00:00Z", references: [], replyTo: [], sentAt: nil, subject: "Weekly",
            textBody: NodeSyncBody(state: .absent, value: nil), threadID: "thread-1", to: [],
            listUnsubscribe: listUnsubscribe, listUnsubscribePost: post
        )
    }

    func testMessageResultRoundTripsTheHeaders() throws {
        let value = message("<https://lists.example.test/u?id=42>", "List-Unsubscribe=One-Click")
        let encoded = try NodeSyncCodec.encodeMessageResult(try NodeSyncMessageResult(message: value))
        XCTAssertTrue(String(decoding: encoded, as: UTF8.self).contains(
            #""listUnsubscribe":"<https://lists.example.test/u?id=42>","listUnsubscribePost":"List-Unsubscribe=One-Click","receivedAt""#
        ))
        XCTAssertEqual(try NodeSyncCodec.decodeMessageResult(encoded).message, value)
    }

    func testAbsentHeadersAreExplicitNullsAndRequired() throws {
        let encoded = try NodeSyncCodec.encodeMessageResult(try NodeSyncMessageResult(message: message(nil, nil)))
        let text = String(decoding: encoded, as: UTF8.self)
        XCTAssertTrue(text.contains(#""listUnsubscribe":null,"listUnsubscribePost":null"#))
        XCTAssertNil(try NodeSyncCodec.decodeMessageResult(encoded).message.listUnsubscribe)
        let stripped = text.replacingOccurrences(of: #""listUnsubscribe":null,"listUnsubscribePost":null,"#, with: "")
        XCTAssertThrowsError(try NodeSyncCodec.decodeMessageResult(Data(stripped.utf8)), "strict: the members are required")
    }

    func testValuesOutsideTheContractAreRefused() {
        XCTAssertThrowsError(try NodeSyncMessageResult(message: message("", nil)))
        XCTAssertThrowsError(try NodeSyncMessageResult(message: message(nil, String(repeating: "a", count: 4097))))
    }
}
