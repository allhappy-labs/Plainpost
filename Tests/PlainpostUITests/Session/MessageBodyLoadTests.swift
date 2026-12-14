import XCTest
import PlainpostCore
import PlainpostProtocolTypes
@testable import PlainpostUI

/// C3 (#32, P4): a message whose open left its large body unread reads it when it shows expanded, and the whole
/// message replaces it in the shown conversation. Shared by both apps: their readers ask the session's
/// `InboxViewModelSnapshotStore` through `MessageBodyLoader`.
@MainActor
final class MessageBodyLoadTests: XCTestCase {
    private func message(_ id: String, awaitsBody: Bool) -> ThreadMessageModel {
        var message = ThreadMessageModel(
            id: id, sender: "a@x", deferredBody: .plainText("preview of \(id)"), fallbackText: "preview of \(id)",
            blockedRemoteImageURLs: []
        )
        if awaitsBody { message.unreadBodyParts = [.html] }
        return message
    }

    private func store(showing messages: [ThreadMessageModel]) -> InboxViewModelSnapshotStore {
        let thread = ThreadDetailModel(
            subject: "S", participants: [], summaryStatus: "", actionItems: [], availableActions: [], messages: messages
        )
        let model = InboxViewModel.preview().withMailboxLoadFailure(nil, selectedThread: thread)
        return InboxViewModelSnapshotStore(initialModel: model, provider: { _ in model })
    }

    func testAnExpandedMessageReadsItsBodyOnceAndReplacesItself() async {
        let store = store(showing: [message("old", awaitsBody: true), message("new", awaitsBody: false)])
        var asked: [String] = []
        store.messageBodyProvider = { message in
            asked.append(message.id)
            return message.withBodies(plain: nil, html: "<p>The whole of \(message.id)</p>")
        }

        await store.loadBody(ofMessage: "old")
        await store.loadBody(ofMessage: "old")
        await store.loadBody(ofMessage: "new")

        XCTAssertEqual(asked, ["old"], "a whole message reads nothing; a loaded one isn't read again")
        let shown = store.model.selectedThread.messages
        XCTAssertEqual(shown.map(\.id), ["old", "new"])
        XCTAssertFalse(shown[0].awaitsBody)
        XCTAssertEqual(shown[0].deferredBody, .html("<p>The whole of old</p>"))
        XCTAssertEqual(shown[0].safeBodyText, "preview of old", "the plain body it had stays")
        XCTAssertEqual(shown[1], message("new", awaitsBody: false))
    }

    func testAFailedReadLeavesTheMessageWaiting() async {
        let store = store(showing: [message("old", awaitsBody: true)])
        store.messageBodyProvider = { _ in nil }
        await store.loadBody(ofMessage: "old")
        XCTAssertTrue(store.model.selectedThread.messages[0].awaitsBody)
    }
}
