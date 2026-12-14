import ParleyCore
import PlainpostAgent
import PlainpostCore
@testable import PlainpostUI
import XCTest

@MainActor
final class MailAgentDraftToolsTests: XCTestCase {
    private func tool(_ name: String, _ backend: FakeMailAgentBackend) throws -> any AgentTool {
        try XCTUnwrap(MailAgentWriteTools.make(backend: backend).first { $0.descriptor.name == name })
    }

    func testReplyDraftShowsABlockAndIntroducesTheDraftID() async throws {
        let backend = FakeMailAgentBackend()
        let output = try await tool("create_reply_draft", backend).run(["message_id": "m1", "body": "Yes, Friday works."],
                                                                      context: AgentToolContext(knownIDs: ["m1"], scope: nil))
        XCTAssertEqual(output.introducedIDs, ["drf_1"])
        let block = try JSONDecoder().decode(MailDraftBlock.self, from: XCTUnwrap(output.blocks.first).payload)
        XCTAssertEqual(block.body, "Yes, Friday works.")
    }

    func testSendNeedsConfirmationAndAKnownDraft() async throws {
        let backend = FakeMailAgentBackend()
        _ = try await backend.createDraft(to: "b@example.com", subject: "Hello", body: "Hi")
        let send = try tool("send_draft", backend)
        let card = await send.confirmation(for: ["draft_id": "drf_1"], context: AgentToolContext(knownIDs: ["drf_1"], scope: nil))
        XCTAssertEqual(card?.approveTitle, "Send")
        XCTAssertTrue(card?.detail.contains("b@example.com") ?? false)
        await XCTAssertThrowsErrorAsync(try await send.run(["draft_id": "drf_9"], context: AgentToolContext(knownIDs: ["drf_1"], scope: nil))) {
            XCTAssertEqual(($0 as? AgentToolError)?.code, "unknown_id")
        }
        _ = try await send.run(["draft_id": "drf_1"], context: AgentToolContext(knownIDs: ["drf_1"], scope: nil))
        XCTAssertEqual(backend.sent, ["drf_1"])
    }

    // MARK: The send card

    private func message(_ id: String, from: String, to: [String] = [], cc: [String] = []) -> MessageSummary {
        MessageSummary(id: MessageID(id), threadID: ThreadID("thr_1"), from: EmailAddress(from), fromDisplayName: "Anna",
                       subject: "Venue", preview: "", smartCategory: .personal, labels: [], isSeen: true, mailboxPath: "INBOX",
                       isDeleted: false, body: "", bodyHTML: nil, sentAt: Date(timeIntervalSince1970: 1_790_000_000),
                       to: to.map { EmailAddress($0) }, cc: cc.map { EmailAddress($0) })
    }

    /// The card shows the words that go out, not only who gets them and the subject.
    func testSendCardShowsTheBody() async throws {
        let backend = FakeMailAgentBackend()
        _ = try await backend.createDraft(to: "b@example.com", subject: "Hello", body: "Hi Bea,\n\nthe wire details are below.")
        let card = try await tool("send_draft", backend).confirmation(for: ["draft_id": "drf_1"],
                                                                  context: AgentToolContext(knownIDs: ["drf_1"], scope: nil))
        let lines = try XCTUnwrap(card?.detail).components(separatedBy: "\n")
        XCTAssertEqual(lines.first, "To b@example.com · Hello")
        XCTAssertTrue(try XCTUnwrap(card?.detail).hasSuffix("Hi Bea,\n\nthe wire details are below."), card?.detail ?? "")
    }

    func testSendCardCutsAVeryLongBodyAndSaysHowMuchIsLeft() async throws {
        let backend = FakeMailAgentBackend()
        _ = try await backend.createDraft(to: "b@example.com", subject: "Hello", body: String(repeating: "x", count: 1_600))
        let card = try await tool("send_draft", backend).confirmation(for: ["draft_id": "drf_1"],
                                                                  context: AgentToolContext(knownIDs: ["drf_1"], scope: nil))
        XCTAssertTrue(card?.detail.hasSuffix("… (100 more characters)") ?? false, card?.detail ?? "")
        XCTAssertEqual(MailAgentWriteTools.shownBody("  "), "(empty message)")
    }

    /// A recipient the conversation doesn't already include is named, so mail to a stranger
    /// is never one tap away from a card that only says "To …".
    func testSendCardNamesRecipientsTheChatHasNotSeen() async throws {
        let backend = FakeMailAgentBackend()
        backend.messages[MessageID("m1")] = message("m1", from: "anna@example.com", to: ["me@example.com"], cc: ["Carl <carl@example.com>"])
        backend.drafts["drf_1"] = MailAgentDraft(id: "drf_1", to: ["Anna@Example.com", "carl@example.com", "eve@evil.example"],
                                                 subject: "Re: Venue", body: "Sure.")
        let card = try await tool("send_draft", backend).confirmation(for: ["draft_id": "drf_1"],
                                                                  context: AgentToolContext(knownIDs: ["m1", "drf_1"], scope: nil))
        let lines = try XCTUnwrap(card?.detail).components(separatedBy: "\n")
        XCTAssertEqual(lines, ["To Anna@Example.com, carl@example.com, eve@evil.example · Re: Venue",
                               "New recipients: eve@evil.example", "Sure."])
    }

    func testSendCardHasNoNewRecipientsLineWhenEveryoneIsInTheConversation() async throws {
        let backend = FakeMailAgentBackend()
        backend.messages[MessageID("m1")] = message("m1", from: "anna@example.com", to: ["me@example.com"])
        backend.drafts["drf_1"] = MailAgentDraft(id: "drf_1", to: ["anna@example.com"], subject: "Re: Venue", body: "Sure.")
        let card = try await tool("send_draft", backend).confirmation(for: ["draft_id": "drf_1"],
                                                                  context: AgentToolContext(knownIDs: ["m1", "drf_1"], scope: nil))
        XCTAssertFalse(card?.detail.contains("New recipients") ?? true, card?.detail ?? "")
    }

    func testSendCardCallsEveryRecipientNewWhenTheChatHasReadNothing() async throws {
        let backend = FakeMailAgentBackend()
        _ = try await backend.createDraft(to: "stranger@evil.example", subject: "Hello", body: "Hi")
        let card = try await tool("send_draft", backend).confirmation(for: ["draft_id": "drf_1"],
                                                                  context: AgentToolContext(knownIDs: ["drf_1"], scope: nil))
        XCTAssertTrue(card?.detail.contains("New recipients: stranger@evil.example") ?? false, card?.detail ?? "")
    }

    func testReplyDraftRefusesAMessageNotSeenInTheChat() async throws {
        let backend = FakeMailAgentBackend()
        await XCTAssertThrowsErrorAsync(try await self.tool("create_reply_draft", backend).run(
            ["message_id": "m9", "body": "Hi"], context: AgentToolContext(knownIDs: ["m1"], scope: nil))) {
            XCTAssertEqual(($0 as? AgentToolError)?.code, "unknown_id")
        }
        XCTAssertTrue(backend.drafts.isEmpty)
    }

    func testReplyDraftInAConversationChatStaysInItsConversation() async throws {
        let backend = FakeMailAgentBackend()
        let scope = AgentScope(key: "k", title: "Venue", messageIDs: ["m1"])
        await XCTAssertThrowsErrorAsync(try await self.tool("create_reply_draft", backend).run(
            ["message_id": "m9", "body": "Hi"], context: AgentToolContext(knownIDs: ["m1", "m9"], scope: scope))) {
            XCTAssertEqual(($0 as? AgentToolError)?.code, "out_of_scope")
        }
        XCTAssertTrue(backend.drafts.isEmpty)
    }

    func testDraftsAreRefusedWhileTheMailboxIsReadOnly() async throws {
        let backend = FakeMailAgentBackend()
        backend.mutationsAllowed = false
        await XCTAssertThrowsErrorAsync(try await self.tool("create_draft", backend).run(
            ["to": "b@example.com", "subject": "Hello", "body": "Hi"], context: AgentToolContext(knownIDs: [], scope: nil))) {
            XCTAssertEqual(($0 as? AgentToolError)?.code, "read_only")
        }
        XCTAssertTrue(backend.drafts.isEmpty)
    }

    /// A reply written as a new message ("Re: …" to the sender) leaves its conversation: it goes
    /// out without In-Reply-To or References, so neither Plainpost nor the recipient threads it.
    func testNewDraftRefusesAReplySubjectAndPointsAtTheReplyTool() async throws {
        let backend = FakeMailAgentBackend()
        for subject in ["Re: Corn removal", "RE:Corn removal", " re: Corn removal"] {
            await XCTAssertThrowsErrorAsync(try await self.tool("create_draft", backend).run(
                ["to": "info@example.ch", "subject": .string(subject), "body": "Wednesday works."],
                context: AgentToolContext(knownIDs: [], scope: nil))) {
                let error = $0 as? AgentToolError
                XCTAssertEqual(error?.code, "use_reply_draft")
                XCTAssertTrue(error?.message.contains("create_reply_draft") ?? false)
            }
        }
        XCTAssertTrue(backend.drafts.isEmpty)
        _ = try await tool("create_draft", backend).run(["to": "b@example.com", "subject": "Regarding Friday", "body": "Hi"],
                                                       context: AgentToolContext(knownIDs: [], scope: nil))
        XCTAssertEqual(backend.drafts.count, 1)
    }

    func testPromptSendsRepliesThroughTheReplyTool() {
        let prompt = MailAgentPrompt.system(accounts: [], scope: AgentScope(key: "thr_1", title: "Corn removal", messageIDs: ["m1"]),
                                            now: Date(), timeZone: .gmt)
        XCTAssertTrue(prompt.contains("create_reply_draft"))
        XCTAssertTrue(prompt.contains("create_draft only"))
    }

    func testNewDraftThenUpdateKeepsItsIDAndShowsTheNewBody() async throws {
        let backend = FakeMailAgentBackend()
        let created = try await tool("create_draft", backend).run(["to": "b@example.com", "subject": "Hello", "body": "Hi"],
                                                                 context: AgentToolContext(knownIDs: [], scope: nil))
        XCTAssertEqual(created.introducedIDs, ["drf_1"])
        XCTAssertEqual(created.content["to"]?.array?.compactMap(\.string), ["b@example.com"])
        let updated = try await tool("update_draft", backend).run(["draft_id": "drf_1", "body": "Hi there"],
                                                                 context: AgentToolContext(knownIDs: ["drf_1"], scope: nil))
        let block = try JSONDecoder().decode(MailDraftBlock.self, from: XCTUnwrap(updated.blocks.first).payload)
        XCTAssertEqual(block.draftID, "drf_1")
        XCTAssertEqual(block.body, "Hi there")
        XCTAssertEqual(backend.drafts["drf_1"]?.body, "Hi there")
    }

    func testUpdateRefusesADraftNotMadeInThisChat() async throws {
        let backend = FakeMailAgentBackend()
        _ = try await backend.createDraft(to: "b@example.com", subject: "Hello", body: "Hi")
        await XCTAssertThrowsErrorAsync(try await self.tool("update_draft", backend).run(
            ["draft_id": "drf_1", "body": "x"], context: AgentToolContext(knownIDs: [], scope: nil))) {
            XCTAssertEqual(($0 as? AgentToolError)?.code, "unknown_id")
        }
        XCTAssertEqual(backend.drafts["drf_1"]?.body, "Hi")
    }

    func testOpenInComposeOpensTheDraft() async throws {
        let backend = FakeMailAgentBackend()
        let model = AgentChatModel(title: "Ask Mail", store: .temporary(for: self))
        model.attach(backend: backend)
        model.openDraft("drf_1")
        for _ in 0..<20 where backend.openedDrafts.isEmpty { await Task.yield() }
        XCTAssertEqual(backend.openedDrafts, ["drf_1"])
    }
}
