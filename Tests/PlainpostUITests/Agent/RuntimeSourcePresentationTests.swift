import PlainpostAgent
import PlainpostCore
import PlainpostDB
import PlainpostTestSupport
@testable import PlainpostUI
import XCTest

@MainActor
final class RuntimeSourcePresentationTests: XCTestCase {
    func testASourceOpensWhereItIsNowAndAGoneOneDoesNot() async throws {
        let fixture = try await RuntimeAgentFixture.make(testCase: self)
        defer { fixture.cleanup() }
        let backend = RuntimeMailAgentBackend(runtime: fixture.runtime, session: fixture.session)
        let id = PlainpostFixtures.aliceMessage.id
        let target = await backend.presentationTarget(for: id)
        XCTAssertEqual(target, PresentedSource(messageID: id.rawValue, mailboxPath: "INBOX"))
        let gone = await backend.presentationTarget(for: MessageID("msg_missing"))
        XCTAssertNil(gone)
        await fixture.runtime.shutdown()
    }

    func testTheReaderGetsTheMessagesConversation() async throws {
        let fixture = try await RuntimeAgentFixture.make(testCase: self)
        defer { fixture.cleanup() }
        let backend = RuntimeMailAgentBackend(runtime: fixture.runtime, session: fixture.session)
        let id = PlainpostFixtures.aliceMessage.id
        let thread = await backend.sourceThread(for: id)
        XCTAssertEqual(thread?.messages.map(\.id), [id.rawValue])
        XCTAssertEqual(thread?.subject, "Availability")
        let none = await backend.sourceThread(for: MessageID("msg_missing"))
        XCTAssertNil(none)
        await fixture.runtime.shutdown()
    }

    func testOpeningASourceMarksItRead() async throws {
        let fixture = try await RuntimeAgentFixture.make(testCase: self)
        defer { fixture.cleanup() }
        let backend = RuntimeMailAgentBackend(runtime: fixture.runtime, session: fixture.session)
        let id = PlainpostFixtures.aliceMessage.id
        XCTAssertEqual(try fixture.runtime.store.messageSummary(id: id)?.isSeen, false)
        await backend.markOpened(id)
        XCTAssertEqual(try fixture.runtime.store.messageSummary(id: id)?.isSeen, true)
        await fixture.runtime.shutdown()
    }

    func testAThreadIsBuiltFromItsMessagesOldestFirst() {
        func message(_ id: String, at seconds: TimeInterval, subject: String) -> MessageSummary {
            MessageSummary(id: MessageID(id), threadID: ThreadID("thr"), from: EmailAddress("anna@example.com"), fromDisplayName: "Anna",
                           subject: subject, preview: "", smartCategory: .personal, labels: [], isSeen: true, mailboxPath: "INBOX",
                           isDeleted: false, body: "Hi", bodyHTML: nil, sentAt: Date(timeIntervalSince1970: seconds))
        }
        let detail = PlainpostAppRuntime.threadDetail(from: [message("b", at: 2_000, subject: "Re: Plan"), message("a", at: 1_000, subject: "Plan")])
        XCTAssertEqual(detail.messages.map(\.id), ["a", "b"])
        XCTAssertEqual(detail.subject, "Plan")
        // The reader's badge is the conversation's category ("People", not an account-like
        // "Personal"), never a placeholder.
        XCTAssertEqual(detail.categoryLabel, "People")
        XCTAssertEqual(PlainpostAppRuntime.threadDetail(from: []).categoryLabel, "")
    }

    /// A Sync Node's conversation (and the Ask Mail reader's) leaves its drafts out as the core's does: a draft
    /// filed in Drafts isn't sent mail. One opened on its own still shows.
    func testAThreadBuiltFromItsMessagesLeavesItsDraftsOut() {
        func message(_ id: String, at seconds: TimeInterval, in path: String) -> MessageSummary {
            MessageSummary(id: MessageID(id), threadID: ThreadID("thr"), from: EmailAddress("anna@example.com"), fromDisplayName: "Anna",
                           subject: "Plan", preview: "", smartCategory: .personal, labels: [], isSeen: true, mailboxPath: path,
                           isDeleted: false, body: "Hi", bodyHTML: nil, sentAt: Date(timeIntervalSince1970: seconds))
        }
        let detail = PlainpostAppRuntime.threadDetail(from: [
            message("a", at: 1_000, in: "INBOX"), message("d", at: 2_000, in: "[Gmail]/Drafts"), message("e", at: 3_000, in: "Drafts"),
        ])
        XCTAssertEqual(detail.messages.map(\.id), ["a"])
        XCTAssertEqual(PlainpostAppRuntime.threadDetail(from: [message("d", at: 2_000, in: "Drafts")]).messages.map(\.id), ["d"])
    }

    /// One rule for the reader's badge: the selected message's category, else the newest
    /// message's; no badge for an unknown category.
    func testTheReaderBadgeIsTheSelectedElseNewestCategory() {
        func message(_ id: String, at seconds: TimeInterval, _ category: SmartCategory) -> MessageSummary {
            MessageSummary(id: MessageID(id), threadID: ThreadID("thr"), from: EmailAddress("anna@example.com"), fromDisplayName: "Anna",
                           subject: "Plan", preview: "", smartCategory: category, labels: [], isSeen: true, mailboxPath: "INBOX",
                           isDeleted: false, body: "Hi", bodyHTML: nil, sentAt: Date(timeIntervalSince1970: seconds))
        }
        let older = message("a", at: 1_000, .newsletter), newer = message("b", at: 2_000, .receipt)
        XCTAssertEqual(ThreadDetailModel.categoryLabel(selected: older, messages: [older, newer]), "Newsletters")
        XCTAssertEqual(ThreadDetailModel.categoryLabel(selected: nil, messages: [newer, older]), "Receipts")
        XCTAssertEqual(PlainpostAppRuntime.threadDetail(from: [newer, older]).categoryLabel, "Receipts")
        let unknown = message("c", at: 3_000, .unknown)
        XCTAssertEqual(ThreadDetailModel.categoryLabel(selected: unknown, messages: [older, unknown]), "")
        XCTAssertEqual(ThreadDetailModel.categoryLabel(selected: nil, messages: []), "")
    }
}
