import PlainpostAgent
import PlainpostCore
@testable import PlainpostUI
import XCTest

@MainActor
final class AgentSourcePresentationTests: XCTestCase {
    private func seeded(_ ids: [String], in path: String = "INBOX") -> FakeMailAgentBackend {
        let backend = FakeMailAgentBackend()
        for id in ids {
            backend.messages[MessageID(id)] = MessageSummary(
                id: MessageID(id), threadID: ThreadID("thr_\(id)"), from: EmailAddress("anna@example.com"), fromDisplayName: "Anna",
                subject: "Venue \(id)", preview: "", smartCategory: .personal, labels: [], isSeen: false, mailboxPath: path,
                isDeleted: false, body: "Hello", bodyHTML: nil, sentAt: Date(timeIntervalSince1970: 1_790_000_000))
        }
        return backend
    }

    private func chat(_ backend: FakeMailAgentBackend, overChat: Bool) -> AgentChatModel {
        let model = AgentChatModel(title: "Ask Mail", makeModel: { .success(StubModel(reply: "ok")) }, store: .temporary(for: self))
        model.attach(backend: backend)
        model.presentsSourcesOverChat = overChat
        return model
    }

    func testOnTheMacARowOpensItsMessageInTheMailbox() async {
        let backend = seeded(["m1"])
        let model = chat(backend, overChat: false)
        await model.open("m1")?.value
        XCTAssertEqual(backend.opened, [MessageID("m1")])
        XCTAssertNil(model.presentedSource)
    }

    func testOnIPhoneARowOpensOverTheChat() async {
        let backend = seeded(["m1"])
        let model = chat(backend, overChat: true)
        await model.open("m1")?.value
        XCTAssertEqual(model.presentedSource, PresentedSource(messageID: "m1", mailboxPath: "INBOX"))
        XCTAssertEqual(backend.opened, [], "nothing opens in the mailbox under the chat")
        XCTAssertEqual(backend.markedOpened, [], "the reader marks it read once it shows it")
    }

    func testAGoneMessageOpensAsNoLongerAvailable() async {
        let backend = seeded([])
        let model = chat(backend, overChat: true)
        await model.open("m9")?.value
        XCTAssertEqual(model.presentedSource, PresentedSource(messageID: "m9", mailboxPath: nil))
        XCTAssertEqual(model.presentedSource?.isAvailable, false)
    }

    /// A message that lives outside the inbox opens at its own folder.
    func testAMessageInAnotherFolderOpensWithThatFolder() async {
        let backend = seeded(["m1"], in: "Receipts")
        let model = chat(backend, overChat: true)
        await model.open("m1")?.value
        XCTAssertEqual(model.presentedSource, PresentedSource(messageID: "m1", mailboxPath: "Receipts"))
    }

    /// A row tapped just before New chat, and resolved after it, presents nothing over the new chat.
    func testALateResolveAfterNewChatPresentsNothing() async throws {
        let backend = seeded(["m1"])
        let gate = SlowCallGate()
        backend.presentationGate = { await gate.wait() }
        let model = chat(backend, overChat: true)
        let opening = try XCTUnwrap(model.open("m1"))
        await gate.waitUntilEntered()
        model.newChat()
        gate.open()
        await opening.value
        XCTAssertNil(model.presentedSource)
    }

    /// Opened while the reader's sheet is still closing, the message leaves the mailbox list's
    /// bottom bar behind on iPhone, so it waits for the reader to close.
    func testShowInMailboxClosesTheReaderThenOpensTheMessageUnderTheChat() async throws {
        let backend = seeded(["m1"])
        let model = chat(backend, overChat: true)
        await model.open("m1")?.value
        let source = try XCTUnwrap(model.presentedSource)
        XCTAssertNil(model.showInMailbox(source))
        XCTAssertNil(model.presentedSource)
        XCTAssertEqual(backend.opened, [], "not while the reader is closing")
        await model.openMailboxAfterSource()?.value
        XCTAssertEqual(backend.opened, [MessageID("m1")])
        XCTAssertNil(model.openMailboxAfterSource(), "once")
    }

    func testShowInMailboxOpensAtOnceWhenNoReaderShowsOverTheChat() async {
        let backend = seeded(["m1"])
        let model = chat(backend, overChat: false)
        await model.showInMailbox(PresentedSource(messageID: "m1", mailboxPath: "INBOX"))?.value
        XCTAssertEqual(backend.opened, [MessageID("m1")])
    }

    func testANewChatDropsAWaitingShowInMailbox() async throws {
        let backend = seeded(["m1"])
        let model = chat(backend, overChat: true)
        await model.open("m1")?.value
        model.showInMailbox(try XCTUnwrap(model.presentedSource))
        model.newChat()
        XCTAssertNil(model.openMailboxAfterSource())
        XCTAssertEqual(backend.opened, [])
    }

    func testReplyFromTheReaderWaitsForItToClose() async {
        let backend = seeded(["m1"])
        let model = chat(backend, overChat: true)
        await model.open("m1")?.value
        let thread = ThreadDetailModel(subject: "Venue", participants: [], summaryStatus: "", actionItems: [], availableActions: [],
                                       messages: [ThreadMessageModel(id: "m1", sender: "anna@example.com", body: .plainText("Hi"))])
        let next = SourceCompose(request: .reply(messageID: "m1"), thread: thread)
        model.closeSource(thenCompose: next)
        XCTAssertNil(model.presentedSource)
        XCTAssertEqual(model.takeComposeAfterSource(), next)
        XCTAssertNil(model.takeComposeAfterSource(), "once")
    }

    /// The ✦ conversation chat does its own Show in Mailbox: it closes itself first.
    func testAHostCanTakeOverShowInMailbox() async throws {
        let backend = seeded(["m1"])
        let model = chat(backend, overChat: true)
        var shown: [PresentedSource] = []
        model.showSourceInMailbox = { shown.append($0) }
        await model.open("m1")?.value
        let source = try XCTUnwrap(model.presentedSource)
        XCTAssertNil(model.showInMailbox(source))
        XCTAssertEqual(shown, [source])
        XCTAssertNil(model.presentedSource)
        XCTAssertEqual(backend.opened, [], "the host decides where it opens")
    }

    func testASourceKnowsWhetherItIsInTheOpenThread() {
        let thread = ThreadDetailModel(subject: "Venue", participants: [], summaryStatus: "", actionItems: [], availableActions: [],
                                       messages: [ThreadMessageModel(id: "m1", sender: "anna@example.com", body: .plainText("Hi"))])
        XCTAssertTrue(PresentedSource(messageID: "m1", mailboxPath: "INBOX").isIn(thread))
        XCTAssertFalse(PresentedSource(messageID: "m2", mailboxPath: "INBOX").isIn(thread))
        XCTAssertFalse(PresentedSource(messageID: "m1", mailboxPath: "INBOX").isIn(nil))
    }

    func testNewChatClosesTheReader() async {
        let backend = seeded(["m1"])
        let model = chat(backend, overChat: true)
        await model.open("m1")?.value
        model.newChat()
        XCTAssertNil(model.presentedSource)
        XCTAssertNil(model.takeComposeAfterSource())
    }
}
