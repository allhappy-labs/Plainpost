import Foundation
import XCTest
import PlainpostAccountProtocol
@testable import PlainpostNodeTransport

/// `GET /v1/mail/unread-counts`: the Node's count of every provider mailbox, read
/// strictly, and its capability read from `/v1/capabilities`.
final class NodeSyncMailUnreadCountsTests: XCTestCase {
    private let url = URL(string: "https://node.example.ts.net:443")!

    func testClientReadsTheCountsOfEveryProviderAccount() async throws {
        let gmail = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 1, count: 32)))
        let purelymail = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 2, count: 32)))
        let counts = try NodeSyncMailUnreadCounts(accounts: [
            NodeSyncAccountUnreadCounts(logicalMailboxID: gmail, mailboxes: [
                NodeSyncMailboxUnreadCount(inbox: true, mailboxPath: "INBOX", unread: 321),
                NodeSyncMailboxUnreadCount(inbox: false, mailboxPath: "[Gmail]/All Mail", unread: 540),
            ]),
            NodeSyncAccountUnreadCounts(logicalMailboxID: purelymail, mailboxes: [
                NodeSyncMailboxUnreadCount(inbox: true, mailboxPath: "INBOX", unread: 134),
            ]),
        ])
        let body = try NodeSyncPlatformCodec.encodeMailUnreadCounts(counts)
        XCTAssertTrue(String(decoding: body, as: UTF8.self).contains(#"{"inbox":false,"mailboxPath":"[Gmail]/All Mail","unread":"540"}"#))
        let sender = RecordingNodeSessionSender(responses: [NodeHTTPResponse(statusCode: 200, url: url, headers: [:], body: body)])

        let read = try await NodeSyncClient(sender: sender).mailUnreadCounts()

        XCTAssertEqual(read, counts)
        let requests = await sender.requests()
        XCTAssertEqual(requests.map(\.method), ["GET"])
        XCTAssertEqual(requests.map(\.path), ["/v1/mail/unread-counts"])
        XCTAssertEqual(requests.first?.body, Data())
    }

    func testValuesOutsideTheContractAreRefused() throws {
        let logical = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 1, count: 32)))
        XCTAssertThrowsError(try NodeSyncMailboxUnreadCount(inbox: false, mailboxPath: "", unread: 1))
        XCTAssertThrowsError(try NodeSyncMailboxUnreadCount(inbox: false, mailboxPath: "INBOX", unread: -1))
        XCTAssertThrowsError(try NodeSyncAccountUnreadCounts(logicalMailboxID: logical, mailboxes: [
            NodeSyncMailboxUnreadCount(inbox: true, mailboxPath: "INBOX", unread: 1),
            NodeSyncMailboxUnreadCount(inbox: true, mailboxPath: "Other", unread: 1),
        ]), "two inboxes")
        XCTAssertThrowsError(try NodeSyncAccountUnreadCounts(logicalMailboxID: logical, mailboxes: [
            NodeSyncMailboxUnreadCount(inbox: false, mailboxPath: "b", unread: 1),
            NodeSyncMailboxUnreadCount(inbox: false, mailboxPath: "a", unread: 1),
        ]), "unsorted paths")
        let account = try NodeSyncAccountUnreadCounts(logicalMailboxID: logical, mailboxes: [])
        XCTAssertThrowsError(try NodeSyncMailUnreadCounts(accounts: [account, account]), "a repeated account")
    }

    func testCapabilityIsReadFromTheNodesFeatureList() async throws {
        let listed = try NodeSyncPlatformCodec.encodeCapabilities(NodeSyncCapabilities(features: [NodeSyncCapabilities.mailUnreadCounts, "rules.v1"]))
        let unlisted = try NodeSyncPlatformCodec.encodeCapabilities(NodeSyncCapabilities(features: ["rules.v1"]))
        let missing = NodeHTTPResponse(statusCode: 404, url: url, headers: [:], body: Data())

        let supported = try await NodeSyncClient(sender: RecordingNodeSessionSender(responses: [ok(listed)])).supportsMailUnreadCounts()
        XCTAssertTrue(supported)
        let unsupported = try await NodeSyncClient(sender: RecordingNodeSessionSender(responses: [ok(unlisted)])).supportsMailUnreadCounts()
        XCTAssertFalse(unsupported)
        let older = try await NodeSyncClient(sender: RecordingNodeSessionSender(responses: [missing])).supportsMailUnreadCounts()
        XCTAssertFalse(older, "a Node without the capability route has no unread counts")
    }

    private func ok(_ body: Data) -> NodeHTTPResponse {
        NodeHTTPResponse(statusCode: 200, url: url, headers: [:], body: body)
    }
}
