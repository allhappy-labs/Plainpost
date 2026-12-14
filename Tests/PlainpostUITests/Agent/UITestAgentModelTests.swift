#if DEBUG
import Parley
import ParleyCore
import PlainpostAgent
import PlainpostCore
@testable import PlainpostUI
import XCTest

@MainActor
final class UITestAgentModelTests: XCTestCase {
    func testOnlyTheUITestEnvironmentGetsIt() {
        XCTAssertNil(UITestAgentModel.fromEnvironment([:]))
        XCTAssertNotNil(UITestAgentModel.fromEnvironment(["PLAINPOST_UI_TEST_AGENT": "scripted"]))
    }

    func testItListsWhatItFindsAndOffersFollowUps() async throws {
        let backend = FakeMailAgentBackend()
        let id = MessageID("msg-parcel")
        backend.messages[id] = MessageSummary(
            id: id, threadID: ThreadID("thr-parcel"), from: EmailAddress("post@example.com"), fromDisplayName: "Post",
            subject: "Parcel update", preview: "On its way", smartCategory: .personal, labels: [], isSeen: false,
            mailboxPath: "INBOX", isDeleted: false, body: "On its way", bodyHTML: nil, sentAt: Date(timeIntervalSince1970: 1_790_000_000)
        )
        backend.searchHits = [id]
        let model = AgentChatModel(title: "Ask Mail", makeModel: { .success(UITestAgentModel()) }, store: .temporary(for: self))
        model.attach(backend: backend)
        model.send("parcel")
        for _ in 0..<500 where model.transcript.isResponding || model.transcript.items.isEmpty {
            try? await Task.sleep(for: .milliseconds(10))
        }
        await model.settled()
        try? await Task.sleep(for: .milliseconds(60))
        let block = try XCTUnwrap(model.transcript.items.lazy.compactMap { if case let .block(block) = $0 { block } else { nil } }.first)
        let rows = try JSONDecoder().decode(MailMessagesBlock.self, from: block.payload).rows
        XCTAssertEqual(rows.map(\.id), ["msg-parcel"])
        XCTAssertEqual(model.suggestions.map(\.title), UITestAgentModel.followUps)
    }
}
#endif
