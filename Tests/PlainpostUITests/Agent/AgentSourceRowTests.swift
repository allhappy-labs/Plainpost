import Parley
import ParleyCore
import PlainpostAgent
import PlainpostCore
@testable import PlainpostUI
import SwiftUI
import XCTest

@MainActor
final class AgentSourceRowTests: XCTestCase {
    private func summary(_ id: String, in path: String) -> MessageSummary {
        MessageSummary(id: MessageID(id), threadID: ThreadID("thr_\(id)"), from: EmailAddress("anna@example.com"),
                       fromDisplayName: "Anna", subject: "Venue \(id)", preview: "", smartCategory: .personal, labels: [],
                       isSeen: false, mailboxPath: path, isDeleted: false, body: "Hello", bodyHTML: nil,
                       sentAt: Date(timeIntervalSince1970: 1_790_000_000))
    }

    private func folder(_ path: String, _ specialUse: String? = nil) -> Mailbox {
        Mailbox(id: MailboxID(path), accountID: AccountID("acct"), name: path, path: path, specialUse: specialUse)
    }

    private func backend(_ messages: [MessageSummary]) -> FakeMailAgentBackend {
        let backend = FakeMailAgentBackend()
        for message in messages { backend.messages[message.id] = message }
        backend.mailboxList = [folder("INBOX", "\\Inbox"), folder("Archive", "\\Archive"), folder("Trash", "\\Trash"), folder("Receipts")]
        return backend
    }

    /// A saved chat with one list of `ids` shown in `path`, reopened over `backend`.
    private func chat(listing ids: [String], over backend: FakeMailAgentBackend, shownIn path: String? = "INBOX") -> AgentChatModel {
        let store = AgentChatStore.temporary(for: self)
        var transcript = ParleyTranscript()
        transcript.apply(.userMessage(id: "u1", text: "What's unread?"))
        let rows = ids.map { MailMessagesBlock.Row(id: $0, sender: "Anna", subject: "Venue", date: nil, unread: true, mailboxPath: path) }
        transcript.apply(.block(MailMessagesBlock(title: "", rows: rows).parleyBlock(id: "b1")))
        transcript.apply(.textDelta(id: "a1", text: "Here they are."))
        transcript.apply(.turnFinished)
        store.save(SavedAgentChat(transcript: transcript, history: [], knownIDs: Set(ids)), key: "global")
        let model = AgentChatModel(title: "Ask Mail", makeModel: { .success(StubModel(reply: "ok")) }, store: store)
        model.attach(backend: backend)
        return model
    }

    func testShowMessagesRemembersTheFolderEachRowWasIn() async throws {
        let fake = backend([summary("m1", in: "INBOX")])
        let show = try XCTUnwrap(MailAgentReadTools.make(backend: fake).first { $0.descriptor.name == "show_messages" })
        let output = try await show.run(["message_ids": ["m1"]], context: AgentToolContext(knownIDs: ["m1"], scope: nil))
        let block = try XCTUnwrap(output.blocks.first)
        let decoded = try JSONDecoder().decode(MailMessagesBlock.self, from: block.payload)
        XCTAssertEqual(decoded.rows.first?.mailboxPath, "INBOX")
    }

    func testAMessageThatLeftItsFolderSaysWhereItWent() async {
        let fake = backend([summary("m1", in: "Archive"), summary("m2", in: "Trash"), summary("m3", in: "Receipts"),
                            summary("m4", in: "INBOX")])
        let model = chat(listing: ["m1", "m2", "m3", "m4", "m5"], over: fake)
        await model.refreshSourceRows()
        XCTAssertEqual(model.movedRows, ["m1": "Marked Done", "m2": "Moved to Trash", "m3": "Moved to Receipts",
                                         "m5": "No longer available"])
    }

    /// The chat sheet refreshes the rows each time it appears (the shared host does), so a message
    /// moved elsewhere while the chat was closed says so when it opens again.
    func testAMessageMovedWhileTheChatWasClosedSaysSoWhenItOpensAgain() async {
        let fake = backend([summary("m1", in: "INBOX")])
        let model = chat(listing: ["m1"], over: fake)
        await model.refreshSourceRows()   // the sheet appears
        XCTAssertEqual(model.movedRows, [:])
        fake.messages[MessageID("m1")] = summary("m1", in: "Archive")   // moved in the mailbox, chat closed
        XCTAssertEqual(model.movedRows, [:], "nothing changes until the sheet appears")
        await model.refreshSourceRows()   // the sheet appears again
        XCTAssertEqual(model.movedRows, ["m1": "Marked Done"])
    }

    func testARowBackInItsFolderLosesItsLabel() async {
        let fake = backend([summary("m1", in: "Archive")])
        let model = chat(listing: ["m1"], over: fake)
        await model.refreshSourceRows()
        XCTAssertEqual(model.movedRows["m1"], "Marked Done")
        fake.messages[MessageID("m1")] = summary("m1", in: "INBOX")   // the agent's Undo put it back
        await model.refreshSourceRows()
        XCTAssertNil(model.movedRows["m1"])
    }

    func testRowsSavedWithoutTheirFolderAreNeverMarked() async {
        let fake = backend([summary("m1", in: "Archive")])
        let model = chat(listing: ["m1"], over: fake, shownIn: nil)
        await model.refreshSourceRows()
        XCTAssertEqual(model.movedRows, [:])
    }

    /// A Sync Node's store catches up later: a move made here keeps its label meanwhile.
    func testAMoveMadeHereKeepsItsLabelWhileTheStoreCatchesUp() async {
        let fake = backend([summary("m1", in: "INBOX")])
        let model = chat(listing: ["m1"], over: fake)
        model.noteMoved("m1", label: "Marked Done")
        await model.refreshSourceRows()
        XCTAssertEqual(model.movedRows["m1"], "Marked Done")
    }

    func testAMovedRowOpensNothing() async {
        let fake = backend([summary("m1", in: "Archive")])
        let model = chat(listing: ["m1"], over: fake)
        await model.refreshSourceRows()
        XCTAssertNil(model.open("m1"))
        XCTAssertEqual(fake.opened, [])
    }

    func testTheRowsAreCheckedAgainWhenATurnEnds() async {
        let fake = backend([summary("m1", in: "INBOX")])
        let model = chat(listing: ["m1"], over: fake)
        await model.refreshSourceRows()
        fake.messages[MessageID("m1")] = summary("m1", in: "Archive")
        model.send("Archive it")
        for _ in 0..<300 where model.movedRows["m1"] == nil { try? await Task.sleep(for: .milliseconds(10)) }
        XCTAssertEqual(model.movedRows["m1"], "Marked Done")
    }

    func testNewChatForgetsTheLabels() async {
        let fake = backend([summary("m1", in: "INBOX")])
        let model = chat(listing: ["m1"], over: fake)
        model.noteMoved("m1", label: "Marked Done")
        model.newChat()
        XCTAssertEqual(model.movedRows, [:])
    }

    func testTheReadersOwnActionsSayWhereTheMessageWent() {
        let fake = backend([])
        XCTAssertEqual(MailSourceRowState.label(after: .archive, result: nil, messageID: "m1", backend: fake), "Marked Done")
        XCTAssertEqual(MailSourceRowState.label(after: .delete, result: nil, messageID: "m1", backend: fake), "Moved to Trash")
        XCTAssertEqual(MailSourceRowState.label(after: .move(to: "Receipts"), result: nil, messageID: "m1", backend: fake),
                       "Moved to Receipts")
        XCTAssertNil(MailSourceRowState.label(after: .flag, result: nil, messageID: "m1", backend: fake))
    }

    func testAMovedRowShowsItsLabel() {
        let row = MailMessagesBlock.Row(id: "m1", sender: "Anna", subject: "Venue", date: nil, unread: true, mailboxPath: "INBOX")
        let view = MailMessagesBlockView(block: MailMessagesBlock(title: "", rows: [row]), open: { _ in },
                                         moved: { $0 == "m1" ? "Marked Done" : nil })
        XCTAssertEqual(view.movedLabel(for: row), "Marked Done")
        XCTAssertNotNil(ImageRenderer(content: view.frame(width: 360)).cgImage)
    }

    /// The messages in a step's details are rows too: one that moved says where it went.
    func testRowsInAStepsDetailsAreCheckedToo() async {
        let fake = backend([summary("m1", in: "INBOX"), summary("m2", in: "Archive")])
        let model = chat(listing: ["m1"], over: fake)
        var transcript = model.transcript
        let step = MailMessagesBlock(title: "", rows: [MailMessagesBlock.Row(summary("m2", in: "INBOX"))]).parleyBlock(id: "s1")
        transcript.apply(.toolStarted(ParleyToolCall(id: "t1", name: "read_message", title: "Reading message", argumentsJSON: "{}")))
        transcript.apply(.toolFinished(id: "t1", state: .succeeded(summary: "Venue m2", detail: "")))
        transcript.apply(.toolDetail(id: "t1", block: step))
        XCTAssertEqual(AgentChatModel.sourceRows(in: transcript).map(\.id), ["m1", "m2"])
    }

    /// In a step's details, which already sit on a card, the list goes without its own.
    func testAListInAStepsDetailsHasNoCardOfItsOwn() throws {
        let row = MailMessagesBlock.Row(id: "m1", sender: "Anna", subject: "Venue", date: nil, unread: true, mailboxPath: "INBOX")
        let view = MailMessagesBlockView(block: MailMessagesBlock(title: "", rows: [row]), open: { _ in })
        let inTranscript = try XCTUnwrap(ImageRenderer(content: view.frame(width: 360)).cgImage)
        let inDetails = try XCTUnwrap(ImageRenderer(content: view.environment(\.parleyBlockPlacement, .toolDetails).frame(width: 360)).cgImage)
        XCTAssertLessThan(inDetails.height, inTranscript.height)
    }

    func testAListSavedBeforeFoldersStillDecodes() throws {
        let old = #"{"title":"","rows":[{"id":"m1","sender":"Anna","subject":"Venue","unread":true}]}"#
        let block = try JSONDecoder().decode(MailMessagesBlock.self, from: Data(old.utf8))
        XCTAssertNil(block.rows.first?.mailboxPath)
    }
}
