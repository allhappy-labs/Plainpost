import PlainpostAgent
import PlainpostCore
@testable import PlainpostUI
import XCTest

@MainActor
final class SourceReaderModelTests: XCTestCase {
    private func makeReader(_ ids: [String] = ["m1"], tap id: String = "m1") async throws -> (FakeMailAgentBackend, AgentChatModel, SourceReaderModel) {
        let backend = FakeMailAgentBackend()
        for messageID in ids {
            backend.messages[MessageID(messageID)] = MessageSummary(
                id: MessageID(messageID), threadID: ThreadID("thr_\(messageID)"), from: EmailAddress("anna@example.com"),
                fromDisplayName: "Anna", subject: "Venue", preview: "", smartCategory: .personal, labels: [], isSeen: false,
                mailboxPath: "INBOX", isDeleted: false, body: "Hello", bodyHTML: nil, sentAt: Date(timeIntervalSince1970: 1_790_000_000))
        }
        backend.mailboxList = [Mailbox(id: MailboxID("Receipts"), accountID: AccountID("acct"), name: "Receipts", path: "Receipts", specialUse: nil)]
        let chat = AgentChatModel(title: "Ask Mail", makeModel: { .success(StubModel(reply: "ok")) }, store: .temporary(for: self))
        chat.attach(backend: backend)
        chat.presentsSourcesOverChat = true
        await chat.open(id)?.value
        let source = try XCTUnwrap(chat.presentedSource)
        return (backend, chat, chat.makeSourceReader(for: source))
    }

    func testLoadsTheConversationAndMarksTheMessageRead() async throws {
        let (backend, _, reader) = try await makeReader()
        XCTAssertEqual(reader.content, .loading)
        await reader.load()
        guard case let .thread(thread) = reader.content else { return XCTFail("\(reader.content)") }
        XCTAssertEqual(thread.messages.map(\.id), ["m1"])
        XCTAssertEqual(backend.markedOpened, [MessageID("m1")])
        XCTAssertFalse(reader.isUnread)
    }

    func testAGoneMessageSaysSoAndMarksNothingRead() async throws {
        let (backend, _, reader) = try await makeReader([], tap: "m9")
        XCTAssertEqual(reader.content, .unavailable)
        await reader.load()
        XCTAssertEqual(reader.content, .unavailable)
        XCTAssertEqual(backend.markedOpened, [])
    }

    func testArchiveClosesTheReaderAndTheRowSaysWhereItWent() async throws {
        let (backend, chat, reader) = try await makeReader()
        await reader.load()
        await reader.perform(.archive)
        XCTAssertEqual(backend.performed.map(\.0), [.archive])
        XCTAssertEqual(backend.performed.first?.2, "INBOX", "it acts on the copy the agent listed")
        XCTAssertEqual(backend.settledBatches, 1)
        XCTAssertNil(chat.presentedSource)
        XCTAssertEqual(chat.movedRows["m1"], "Marked Done")
    }

    func testMoveSaysTheFolderItWentTo() async throws {
        let (_, chat, reader) = try await makeReader()
        await reader.load()
        await reader.perform(.move(to: "Receipts"))
        XCTAssertEqual(chat.movedRows["m1"], "Moved to Receipts")
    }

    func testFlagAndMarkUnreadKeepTheReaderOpen() async throws {
        let (_, chat, reader) = try await makeReader()
        await reader.load()
        await reader.perform(.flag)
        XCTAssertTrue(reader.isFlagged)
        await reader.perform(.markUnread)
        XCTAssertTrue(reader.isUnread)
        XCTAssertNotNil(chat.presentedSource)
        XCTAssertEqual(chat.movedRows, [:])
    }

    func testAFailedActionSaysSoAndKeepsTheReaderOpen() async throws {
        let (backend, chat, reader) = try await makeReader()
        await reader.load()
        backend.failing = ["m1"]
        await reader.perform(.archive)
        XCTAssertEqual(reader.failure, "Couldn’t archive it. Try again.")
        XCTAssertNotNil(chat.presentedSource)
        XCTAssertEqual(chat.movedRows, [:])
        reader.clearFailure()
        XCTAssertNil(reader.failure)
    }

    func testReplyClosesTheReaderThenHandsComposeTheConversation() async throws {
        let (_, chat, reader) = try await makeReader()
        await reader.load()
        reader.compose(.reply(messageID: "m1"))
        XCTAssertNil(chat.presentedSource)
        let next = try XCTUnwrap(chat.takeComposeAfterSource())
        XCTAssertEqual(next.request, .reply(messageID: "m1"))
        XCTAssertEqual(next.thread.messages.map(\.id), ["m1"])
    }

    func testShowInMailboxLeavesForTheMailbox() async throws {
        let (backend, chat, reader) = try await makeReader()
        XCTAssertNil(reader.showInMailbox())
        XCTAssertNil(chat.presentedSource)
        await chat.openMailboxAfterSource()?.value
        XCTAssertEqual(backend.opened, [MessageID("m1")])
    }

    func testAReadOnlyMailboxOffersNoActions() async throws {
        let (backend, _, reader) = try await makeReader()
        backend.mutationsAllowed = false
        XCTAssertFalse(reader.allowsMutations)
    }

    // MARK: Slow backends

    func testShowInMailboxDoesNothingForAnUnavailableSource() async throws {
        let (backend, chat, reader) = try await makeReader([], tap: "m9")
        XCTAssertNil(reader.showInMailbox())
        XCTAssertEqual(backend.opened, [])
        XCTAssertNotNil(chat.presentedSource, "the reader stays; its Close button leaves")
    }

    func testADoubleTapRunsTheActionOnce() async throws {
        let (backend, _, reader) = try await makeReader()
        await reader.load()
        let gate = SlowCallGate()
        backend.performGate = { await gate.wait() }
        let first = Task { await reader.perform(.flag) }
        await gate.waitUntilEntered()
        await reader.perform(.flag)   // the second tap, while the first is still running
        gate.open()
        await first.value
        XCTAssertEqual(backend.performed.map(\.0), [.flag])
        XCTAssertEqual(backend.settledBatches, 1)
    }

    /// Mark as Unread tapped while the open is still marking the message read must stay unread.
    func testMarkUnreadTappedWhileTheOpenIsMarkingReadSticks() async throws {
        let (backend, _, reader) = try await makeReader()
        let gate = SlowCallGate()
        backend.markOpenedGate = { await gate.wait() }
        let loading = Task { await reader.load() }
        await gate.waitUntilEntered()
        guard case .thread = reader.content else { return XCTFail("the message shows while it is marked read") }
        let tap = Task { await reader.perform(.markUnread) }
        for _ in 0 ..< 20 { await Task.yield() }
        XCTAssertEqual(backend.performed.count, 0, "the action waits for the open to finish")
        gate.open()
        await loading.value
        await tap.value
        XCTAssertEqual(backend.performed.map(\.0), [.markUnread])
        XCTAssertTrue(reader.isUnread)
        XCTAssertEqual(backend.markedOpened, [MessageID("m1")])
    }

    // MARK: The compose route both chat sheets share

    private var venue: ThreadDetailModel {
        ThreadDetailModel(subject: "Venue", participants: [], summaryStatus: "", actionItems: [], availableActions: [],
                          messages: [ThreadMessageModel(id: "m1", sender: "anna@example.com", body: .plainText("Hi"))])
    }

    /// Reply from the reader opens Compose on the reader's conversation, not the mailbox's
    /// selection (here, none).
    func testReplyFromTheReaderOpensComposeOnItsConversation() async {
        let session = MailSession.make(agentChatStore: .temporary(for: self))
        await session.openSourceCompose(SourceCompose(request: .reply(messageID: "m1"), thread: venue))
        XCTAssertTrue(session.compose.isPresented)
        XCTAssertEqual(session.compose.composer.subject, "Re: Venue")
    }

    /// Send Again from the reader: the mailbox shows no conversation, so the draft comes from the
    /// reader's.
    func testSendAgainFromTheReaderOpensComposeOnItsConversation() async {
        let session = MailSession.make(agentChatStore: .temporary(for: self))
        await session.openSourceCompose(SourceCompose(request: .sendAgain(messageID: "m1"), thread: venue))
        XCTAssertTrue(session.compose.isPresented)
        XCTAssertEqual(session.compose.composer.subject, "Venue")
        XCTAssertEqual(session.compose.composer.bodyMarkdown, "Hi")
    }

    /// Quick Reply from the reader: the reader closes, then the reply opens over the chat on the
    /// reader's conversation. The mailbox under the chat isn't navigated.
    func testQuickReplyFromTheReaderClosesItThenRepliesOnItsConversation() async throws {
        let (_, chat, reader) = try await makeReader()
        await reader.load()
        guard case let .thread(thread) = reader.content else { return XCTFail("\(reader.content)") }
        let session = MailSession.make(agentChatStore: .temporary(for: self))
        let destination = session.mailbox.selectedDestination
        let selected = session.mailbox.selectedMessageID
        let host = MessageMenuHost(compose: { reader.compose($0) }, quickReplyComposes: true)
        session.performMenuAction(.quickReply(templateID: "t1"), on: thread.messages[0], shownIn: nil, host: host)

        XCTAssertNil(chat.presentedSource, "the reader closes first")
        let next = try XCTUnwrap(chat.takeComposeAfterSource())
        XCTAssertEqual(next.request, .quickReply(messageID: "m1", templateID: "t1"))
        await session.openSourceCompose(next)
        XCTAssertTrue(session.compose.isPresented)
        XCTAssertEqual(session.compose.composer.subject, "Re: Venue")
        XCTAssertEqual(session.mailbox.selectedDestination, destination)
        XCTAssertEqual(session.mailbox.selectedMessageID, selected, "nothing opened in the mailbox under the chat")
    }

    func testAReadOnlyMailboxOpensNoComposeFromTheReader() async {
        let session = MailSession.make(allowsMailboxMutations: { false }, agentChatStore: .temporary(for: self))
        await session.openSourceCompose(SourceCompose(request: .reply(messageID: "m1"), thread: venue))
        XCTAssertFalse(session.compose.isPresented)
    }
}

/// Holds a backend call open until a test lets it go.
@MainActor
final class SlowCallGate {
    private var entered = false
    private var isOpen = false
    private var waiters: [CheckedContinuation<Void, Never>] = []

    func wait() async {
        entered = true
        if isOpen { return }
        await withCheckedContinuation { waiters.append($0) }
    }

    func waitUntilEntered() async {
        while !entered { await Task.yield() }
    }

    func open() {
        isOpen = true
        for waiter in waiters { waiter.resume() }
        waiters = []
    }
}
