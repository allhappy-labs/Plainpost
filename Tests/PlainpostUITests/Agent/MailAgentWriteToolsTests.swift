import ParleyCore
import PlainpostAgent
import PlainpostCore
import PlainpostProtocolTypes
@testable import PlainpostUI
import XCTest

/// The mail tools as the app builds them (agent-actions slice 6): the mailbox and label tools are the contract's, over
/// the backend's port, with the app's rows on their cards and steps. When a card is asked for is the core's policy
/// (`AskMailContractTests` against a real core; the Go policy vectors); here the fake port asks for a trash or more
/// than 25 messages.
@MainActor
final class MailAgentWriteToolsTests: XCTestCase {
    private func tool(_ name: String, _ backend: FakeMailAgentBackend, reviewsInList: Bool = false) throws -> any AgentTool {
        try XCTUnwrap(MailAgentWriteTools.make(backend: backend, reviewsInList: reviewsInList).first { $0.descriptor.name == name })
    }
    private func seed(_ backend: FakeMailAgentBackend, _ ids: [String], path: String = "INBOX") {
        for id in ids {
            backend.messages[MessageID(id)] = MessageSummary(
                id: MessageID(id), threadID: nil, from: EmailAddress("a@example.com"), subject: "S \(id)", preview: "",
                smartCategory: .personal, labels: [], isSeen: false, mailboxPath: path, isDeleted: false, body: "b")
        }
    }
    private func context(_ ids: [String], scope: AgentScope? = nil) -> AgentToolContext {
        AgentToolContext(knownIDs: Set(ids), scope: scope, runID: "run-1")
    }

    /// Runs a tool call as the executor does: the card it asks for, if any, approved with `selection`.
    private func run(_ tool: any AgentTool, _ arguments: AgentJSON, _ context: AgentToolContext,
                     selection: [String]? = nil) async throws -> (card: ParleyConfirmation?, output: AgentToolOutput) {
        switch try await tool.start(arguments, context: context) {
        case let .finished(output):
            return (nil, output)
        case let .confirm(card, resume):
            let approval: AgentApproval = selection.map { .narrowed(selected: $0, proposed: card.reviewMessageIDs ?? []) } ?? .asProposed
            guard case let .finished(output) = try await resume(approval) else { throw AgentToolError.failed("asked twice") }
            return (card, output)
        }
    }

    /// The card a call asks for, declined.
    private func card(_ tool: any AgentTool, _ arguments: AgentJSON, _ context: AgentToolContext) async throws -> ParleyConfirmation? {
        guard case let .confirm(card, _) = try await tool.start(arguments, context: context) else { return nil }
        return card
    }

    func testMakesTheContractDraftAndCalendarTools() {
        let names = MailAgentWriteTools.make(backend: FakeMailAgentBackend()).map(\.descriptor.name)
        XCTAssertEqual(names, ["mark_read", "mark_unread", "flag", "unflag", "archive", "unarchive", "move", "delete",
                               "mark_spam", "mark_not_spam", "add_label", "remove_label",
                               "create_reply_draft", "create_draft", "update_draft", "send_draft",
                               "add_calendar_event", "add_reminder"])
    }

    /// The change is one contract action, Ask Mail's, in the run; the chat offers its undo-stack entry.
    func testAChangeIsOneContractActionWithItsUndoEntry() async throws {
        let backend = FakeMailAgentBackend(); seed(backend, ["m1", "m2"])
        let (card, output) = try await run(try tool("mark_read", backend), ["message_ids": ["m1", "m2"]], context(["m1", "m2"]))
        XCTAssertNil(card)
        XCTAssertEqual(backend.contract.performed.map(\.action), [.mailMarkRead(.init(messageIDs: ["m1", "m2"]))])
        XCTAssertEqual(backend.contract.performed.first?.runID, "run-1")
        XCTAssertEqual(backend.contract.performed.first?.undoTitle, "Ask Mail: Marked read")
        XCTAssertEqual(output.summary, "Marked 2 read")
        XCTAssertEqual(output.undo?.entryID, "entry-1")
        XCTAssertEqual(backend.settledBatches, 1, "the mailbox refreshes once for the change")
    }

    func testMoveGoesToTheNamedFolderAndNeedsOne() async throws {
        let backend = FakeMailAgentBackend(); seed(backend, ["m1"], path: "Work")
        let move = try tool("move", backend)
        await XCTAssertThrowsErrorAsync(try await move.start(["message_ids": ["m1"]], context: self.context(["m1"]))) {
            XCTAssertEqual(($0 as? AgentToolError)?.code, "invalid_arguments")
        }
        _ = try await run(move, ["message_ids": ["m1"], "mailbox": "Travel"], context(["m1"]))
        XCTAssertEqual(backend.contract.performed.map(\.action), [.mailMove(.init(messageIDs: ["m1"], destination: "Travel"))])
        XCTAssertEqual(backend.performed.map(\.0), [.move(to: "Travel")])
    }

    func testPartialFailuresAreReported() async throws {
        let backend = FakeMailAgentBackend()
        let ids = (1...3).map { "m\($0)" }
        seed(backend, ids)
        backend.failing = ["m2"]
        let (_, output) = try await run(try tool("archive", backend), ["message_ids": .array(ids.map(AgentJSON.string))], context(ids))
        XCTAssertEqual(output.summary, "Marked 2 of 3 Done")
        XCTAssertEqual(output.content["failed"]?.array?.first?["message_id"]?.string, "m2")
        XCTAssertEqual(output.content["failed"]?.array?.first?["reason"]?.string, "Server offline")
    }

    func testUnknownOutOfScopeReadOnlyAndNoRouteAreRefused() async throws {
        let backend = FakeMailAgentBackend(); seed(backend, ["m1", "m2"])
        let archive = try tool("archive", backend)
        await XCTAssertThrowsErrorAsync(try await archive.start(["message_ids": ["m9"]], context: self.context(["m1"]))) {
            XCTAssertEqual(($0 as? AgentToolError)?.code, "unknown_id")
        }
        let scope = AgentScope(key: "k", title: "T", messageIDs: ["m1"])
        await XCTAssertThrowsErrorAsync(try await archive.start(["message_ids": ["m2"]], context: self.context(["m1", "m2"], scope: scope))) {
            XCTAssertEqual(($0 as? AgentToolError)?.code, "out_of_scope")
        }
        backend.mutationsAllowed = false
        let addLabel = try tool("add_label", backend)
        let refused: [(any AgentTool, AgentJSON)] = [(archive, ["message_ids": ["m1"]]), (addLabel, ["message_ids": ["m1"], "label_id": "l"])]
        for (tool, arguments) in refused {
            await XCTAssertThrowsErrorAsync(try await tool.start(arguments, context: self.context(["m1"]))) {
                XCTAssertEqual(($0 as? AgentToolError)?.code, "read_only")
            }
        }
        backend.mutationsAllowed = true
        backend.hasContract = false
        await XCTAssertThrowsErrorAsync(try await tool("archive", backend).start(["message_ids": ["m1"]], context: self.context(["m1"]))) {
            XCTAssertEqual(($0 as? AgentToolError)?.code, "read_only", "no core route: nothing to change mail through")
        }
        XCTAssertTrue(backend.contract.performed.isEmpty)
        XCTAssertTrue(backend.performed.isEmpty)
    }

    /// A step's details list the messages it changed, where they are now; a label's details name the label.
    func testChangesShowTheMessagesTheyChanged() async throws {
        let backend = FakeMailAgentBackend(); seed(backend, ["m1", "m2"])
        backend.failing = ["m2"]
        func rows(_ output: AgentToolOutput) throws -> [MailMessagesBlock.Row] {
            try JSONDecoder().decode(MailMessagesBlock.self, from: XCTUnwrap(output.detailBlock).payload).rows
        }
        let (_, archived) = try await run(try tool("archive", backend), ["message_ids": ["m1", "m2"]], context(["m1", "m2"]))
        XCTAssertEqual(try rows(archived).map(\.id), ["m1"])
        XCTAssertEqual(try rows(archived).map(\.mailboxPath), ["[Gmail]/All Mail"])
        XCTAssertEqual(archived.content["done"], ["m1"])

        backend.failing = []
        let (_, labelled) = try await run(try tool("add_label", backend), ["message_ids": ["m2"], "label_id": "lbl_travel"], context(["m2"]))
        XCTAssertEqual(backend.contract.performed.last?.action, .mailLabelAdd(.init(messageIDs: ["m2"], labelID: "lbl_travel")))
        XCTAssertEqual(try rows(labelled).map(\.subject), ["S m2"])
        XCTAssertEqual(labelled.detail, "label: lbl_travel")
        XCTAssertEqual(labelled.summary, "Labeled 1 message")
        XCTAssertEqual(backend.labelChanges.map(\.2), [true])

        let reply = try await tool("create_reply_draft", backend).run(["message_id": "m2", "body": "Thanks"], context: context(["m2"]))
        XCTAssertEqual(try rows(reply).map(\.id), ["m2"])
    }

    // MARK: - Cards name what they change

    /// The rows a card without the mail list shows, decoded from its block.
    private func cardRows(_ card: ParleyConfirmation?) -> [MailMessagesBlock.Row] {
        guard let block = card?.detailBlock, block.kind == MailMessagesBlock.kind,
              let list = try? JSONDecoder().decode(MailMessagesBlock.self, from: block.payload) else { return [] }
        return list.rows
    }

    /// The core's trash card lists the messages as rows to open and tick, and says where deleted mail goes.
    func testDeleteCardListsEveryMessageAsRows() async throws {
        let backend = FakeMailAgentBackend(); seed(backend, ["m1", "m2", "m3", "m4", "m5"])
        backend.messages[MessageID("m1")] = MessageSummary(
            id: MessageID("m1"), threadID: nil, from: EmailAddress("ana@example.com"), fromDisplayName: "Ana", subject: "Venue deposit",
            preview: "", smartCategory: .personal, labels: [], isSeen: false, mailboxPath: "INBOX", isDeleted: false, body: "b")
        let ids = ["m1", "m2", "m3", "m4", "m5"]
        let card = try await card(try tool("delete", backend), ["message_ids": .array(ids.map(AgentJSON.string))], context(ids))
        let rows = cardRows(card)
        XCTAssertEqual(rows.map(\.id), ids)
        XCTAssertEqual(rows.first?.sender, "Ana")
        XCTAssertEqual(rows.first?.subject, "Venue deposit")
        XCTAssertEqual(card?.title, "Delete 5 messages?")
        XCTAssertEqual(card?.isDestructive, true)
        XCTAssertEqual(card?.approveTitle, "Delete")
        XCTAssertEqual(card?.detail, "You can find them in Trash.")
        XCTAssertEqual(card?.reviewMessageIDs, ids)
        XCTAssertEqual(card?.countedTitle, ParleyCountedTitle(one: "Delete 1 message?", other: "Delete %d messages?"))
    }

    /// A move the core found lands in Trash reads as a delete.
    func testAMoveToTrashReadsAsADelete() async throws {
        let backend = FakeMailAgentBackend(); seed(backend, ["m1"])
        backend.contract.asks = { _ in "trash" }
        let move = try tool("move", backend)
        guard case let .confirm(card, _) = try await move.start(["message_ids": ["m1"], "mailbox": "Bin"], context: context(["m1"])) else {
            return XCTFail("no card")
        }
        XCTAssertEqual(card.title, "Delete 1 message?")
        XCTAssertTrue(card.isDestructive)
    }

    /// A card approved with fewer messages changes only those, and the model hears which were left out.
    func testABulkCardRunsOnTheTickedMessages() async throws {
        let backend = FakeMailAgentBackend()
        let ids = (1...30).map { "m\($0)" }
        seed(backend, ids)
        let all = AgentJSON.array(ids.map(AgentJSON.string))
        let (card, output) = try await run(try tool("archive", backend), ["message_ids": all], context(ids), selection: ["m2", "m1"])
        XCTAssertEqual(cardRows(card).map(\.id), ids, "every message is listed, none summed up")
        XCTAssertEqual(card?.title, "Mark 30 messages Done?")
        XCTAssertEqual(card?.detail, "")
        XCTAssertEqual(backend.contract.approvals.first?.selection, ["m2", "m1"])
        XCTAssertEqual(backend.performed.map(\.1), ["m2", "m1"])
        XCTAssertEqual(output.summary, "Marked 2 Done")
    }

    /// When the chat read other people's mail, the card says why it asks.
    func testATaintedCardSaysWhyItAsks() async throws {
        let backend = FakeMailAgentBackend(); seed(backend, ["m1", "m2"])
        backend.contract.asks = { _ in "tainted_bulk" }
        let card = try await card(try tool("flag", backend), ["message_ids": ["m1", "m2"]], context(["m1", "m2"]))
        XCTAssertEqual(card?.title, "Flag 2 messages?")
        XCTAssertTrue(card?.detail.contains("read mail from other people") ?? false, card?.detail ?? "")
    }

    // MARK: - Review in the mail list (Mac)

    /// Under review the card carries the IDs for the mail list and no rows of its own, and its button says what it
    /// does, as the list's banner does.
    func testReviewCardsNameTheirActionAndShowNoRows() async throws {
        let backend = FakeMailAgentBackend(); seed(backend, ["m1", "m2"])
        backend.contract.asks = { _ in "bulk_change" }
        let two: AgentJSON = ["message_ids": ["m1", "m2"], "label_id": "l", "mailbox": "Work"]
        var titles: [String: String] = [:]
        for name in ["mark_read", "mark_unread", "flag", "unflag", "archive", "move", "delete", "add_label", "remove_label"] {
            let card = try await card(try tool(name, backend, reviewsInList: true), two, context(["m1", "m2"]))
            XCTAssertEqual(card?.reviewMessageIDs, ["m1", "m2"], name)
            XCTAssertNil(card?.detailBlock, "the mail list shows them")
            titles[name] = card?.approveTitle
        }
        XCTAssertEqual(titles, ["mark_read": "Mark as read", "mark_unread": "Mark as unread", "flag": "Flag", "unflag": "Remove flags",
                                "archive": "Mark Done", "move": "Move", "delete": "Delete", "add_label": "Add label",
                                "remove_label": "Remove label"])
    }

    /// The same email named twice is one email: it is sent once and counted once.
    func testRepeatedIDsCountOnce() async throws {
        let backend = FakeMailAgentBackend(); seed(backend, ["m1", "m2"])
        backend.contract.asks = { _ in "bulk_change" }
        let card = try await card(try tool("archive", backend, reviewsInList: true), ["message_ids": ["m1", "m1", "m2"]], context(["m1", "m2"]))
        XCTAssertEqual(card?.title, "Mark 2 messages Done?")
        XCTAssertEqual(card?.reviewMessageIDs, ["m1", "m2"])
        XCTAssertEqual(backend.contract.performed.first?.action, .mailArchive(.init(messageIDs: ["m1", "m2"])))
    }

    /// A review card's title can be counted again as messages are ticked.
    func testReviewCardsCountTheirTitle() async throws {
        let backend = FakeMailAgentBackend(); seed(backend, ["m1", "m2"])
        backend.contract.asks = { _ in "bulk_change" }
        let delete = try await card(try tool("delete", backend, reviewsInList: true), ["message_ids": ["m1", "m2"]], context(["m1", "m2"]))
        XCTAssertEqual(delete?.countedTitle, ParleyCountedTitle(one: "Delete 1 message?", other: "Delete %d messages?"))
        let label = try await card(try tool("add_label", backend, reviewsInList: true), ["message_ids": ["m1", "m2"], "label_id": "l"],
                                   context(["m1", "m2"]))
        XCTAssertEqual(label?.countedTitle, ParleyCountedTitle(one: "Label 1 message?", other: "Label %d messages?"))
    }

    /// One rule for every request that covers many messages, on every platform: go through all
    /// of them before answering, judging by sender and subject.
    func testPromptAsksToGoThroughEveryMessage() {
        for reviewsInList in [false, true] {
            let prompt = MailAgentPrompt.system(accounts: [], scope: nil, now: Date(), timeZone: .gmt, reviewsInList: reviewsInList)
            XCTAssertTrue(prompt.contains("go through all of them"))
            XCTAssertTrue(prompt.contains("every message that fits, not a sample"))
            XCTAssertTrue(prompt.contains("End every answer with one suggest_followups call, made in the same message"))
            XCTAssertFalse(prompt.contains("call the change tool on them straight away"))
        }
        let mac = MailAgentPrompt.system(accounts: [], scope: nil, now: Date(), timeZone: .gmt, reviewsInList: true)
        XCTAssertTrue(mac.contains("show in the user's mail list"))
    }

    func testPromptAsksNotToListMessagesBeingChanged() {
        let reviewing = MailAgentPrompt.system(accounts: [], scope: nil, now: Date(), timeZone: .gmt, reviewsInList: true)
        XCTAssertTrue(reviewing.contains("shows them in the mail list"))
        let onCard = MailAgentPrompt.system(accounts: [], scope: nil, now: Date(), timeZone: .gmt)
        XCTAssertFalse(onCard.contains("shows them in the mail list"))
        XCTAssertTrue(onCard.contains("its card lists the messages"))
        XCTAssertFalse(reviewing.contains("its card lists the messages"))
    }

}

@MainActor
func XCTAssertThrowsErrorAsync<T>(_ expression: @autoclosure () async throws -> T,
                                  _ check: (Error) -> Void = { _ in }, file: StaticString = #filePath, line: UInt = #line) async {
    do { _ = try await expression(); XCTFail("expected an error", file: file, line: line) } catch { check(error) }
}
