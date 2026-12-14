import Foundation
import ParleyCore
import PlainpostAgent
import PlainpostCore
@testable import PlainpostUI
import XCTest

/// Replies "ok", keeping each turn's system prompt.
final class PromptRecordingModel: AgentModel, @unchecked Sendable {
    private(set) var prompts: [String] = []
    /// The data message after each system prompt, "" when a request had none.
    private(set) var contexts: [String] = []
    var displayName: String { "Recording" }
    func respond(messages: [AgentMessage], tools: [AgentToolDescriptor], onText: @escaping @Sendable (String) async -> Void,
                 executeTool: @escaping @Sendable (AgentToolCall) async -> String) async throws -> [AgentMessage] {
        if case let .system(text) = messages.first { prompts.append(text) }
        if messages.count > 1, case let .user(text) = messages[1], text.hasPrefix(AgentConversation.contextOpening) {
            contexts.append(text)
        } else {
            contexts.append("")
        }
        await onText("ok")
        return [.assistant(text: "ok", toolCalls: [])]
    }
}

/// The Mac's one Ask Mail chat follows the reader: the open conversation is its scope, shown
/// as the composer's chip, and with none open it covers all mail. It stays one chat.
@MainActor
final class MacChatSelectionTests: XCTestCase {
    private let venue = AgentScope(key: "venue", title: "Venue deposit", messageIDs: ["m1"])
    private let invoice = AgentScope(key: "invoice", title: "Invoice", messageIDs: ["m2"])

    private func chat(_ model: any AgentModel = GatedModel()) -> AgentChatModel {
        let chat = AgentChatModel(title: "Ask Mail", makeModel: { .success(model) }, store: .temporary(for: self))
        chat.attach(backend: FakeMailAgentBackend())
        return chat
    }

    private func waitPastWidening() async {
        try? await Task.sleep(for: AgentChatModel.widenDelay + .milliseconds(200))
    }

    /// I and the line under the subject: the Summarize suggestion on the open conversation.
    func testAskForSummarySendsTheSummarizeSuggestion() async {
        let chat = chat(PromptRecordingModel())
        chat.followSelection(venue)
        chat.askForSummary()
        for _ in 0..<400 where chat.transcript.items.isEmpty { try? await Task.sleep(for: .milliseconds(5)) }
        XCTAssertTrue(String(describing: chat.transcript.items.first as Any).contains("Summarize this conversation."))
        XCTAssertEqual(chat.scope?.key, "venue")
    }

    func testAskForSummarySendsNothingWithAIOff() async {
        let chat = AgentChatModel(title: "Ask Mail", makeModel: { .success(PromptRecordingModel()) }, aiIsOff: { true }, store: .temporary(for: self))
        chat.attach(backend: FakeMailAgentBackend())
        chat.followSelection(venue)
        chat.askForSummary()
        try? await Task.sleep(for: .milliseconds(100))
        XCTAssertTrue(chat.transcript.items.isEmpty)
    }

    /// ⌘⇧J's chat: nothing of the old one stays.
    func testNewAskChatShortcutStartsFreshChat() async {
        let chat = chat(PromptRecordingModel())
        chat.followSelection(venue)
        chat.send("Hello")
        for _ in 0..<400 where chat.transcript.items.isEmpty { try? await Task.sleep(for: .milliseconds(5)) }
        XCTAssertFalse(chat.transcript.items.isEmpty)
        let request = chat.composerFocusRequest
        chat.newChat()
        XCTAssertTrue(chat.transcript.items.isEmpty)
        XCTAssertEqual(chat.composerFocusRequest, request + 1)
        XCTAssertEqual(PlainpostAppCommand.newAskChat.isWindowScoped, true, "only the key window acts on it")
    }

    /// Clicking a source on the Mac opens it in the mailbox's centre; the chat stays as it was.
    func testClickingSourceOpensItInCentreWhileChatStays() async {
        let backend = FakeMailAgentBackend()
        let chat = AgentChatModel(title: "Ask Mail", makeModel: { .success(PromptRecordingModel()) }, store: .temporary(for: self))
        chat.attach(backend: backend)
        chat.followSelection(venue)
        chat.send("Hello")
        for _ in 0..<400 where chat.transcript.items.isEmpty { try? await Task.sleep(for: .milliseconds(5)) }
        let before = chat.transcript.items.count
        await chat.open("m7")?.value
        XCTAssertEqual(backend.opened, [MessageID("m7")])
        XCTAssertNil(chat.presentedSource, "nothing shows over the chat")
        XCTAssertEqual(chat.transcript.items.count, before)
        XCTAssertEqual(chat.scope?.key, "venue")
    }

    func testTheOpenConversationIsTheScopeAndNoneIsAllMail() async {
        let chat = chat()
        chat.followSelection(venue)
        XCTAssertEqual(chat.scope?.key, "venue")
        chat.followSelection(invoice)
        XCTAssertEqual(chat.scope?.key, "invoice")
        chat.followSelection(nil)
        await waitPastWidening()
        XCTAssertNil(chat.scope)
    }

    /// No conversation for a moment (the thread reloading) doesn't widen the chat.
    func testAMomentWithNoConversationKeepsTheScope() async {
        let chat = chat()
        chat.followSelection(venue)
        chat.followSelection(nil)
        chat.followSelection(venue)
        await waitPastWidening()
        XCTAssertEqual(chat.scope?.key, "venue")
    }

    /// A removed chip stays removed while its conversation is open, even as it updates; the
    /// next conversation is the scope again.
    func testARemovedScopeStaysRemovedWhileItsConversationIsOpen() {
        let chat = chat()
        chat.followSelection(venue)
        chat.removeScope()
        XCTAssertNil(chat.scope)
        chat.followSelection(AgentScope(key: "venue", title: "Venue deposit", messageIDs: ["m1", "m3"]))
        XCTAssertNil(chat.scope)
        chat.followSelection(invoice)
        XCTAssertEqual(chat.scope?.key, "invoice")
    }

    /// Another conversation selected mid-reply (the agent may have archived the open one)
    /// lets the reply finish under its own scope, then follows.
    func testASelectionDuringAReplyWaitsForIt() async {
        let gated = GatedModel()
        let chat = chat(gated)
        chat.followSelection(venue)
        chat.send("Archive this")
        for _ in 0..<200 where !chat.transcript.isResponding { try? await Task.sleep(for: .milliseconds(10)) }
        chat.followSelection(invoice)
        XCTAssertEqual(chat.scope?.key, "venue", "the running reply keeps its scope")
        XCTAssertTrue(chat.transcript.isResponding, "and isn't stopped")
        await gated.state.release()
        await chat.settled()
        for _ in 0..<200 where chat.scope?.key != "invoice" { try? await Task.sleep(for: .milliseconds(10)) }
        XCTAssertEqual(chat.scope?.key, "invoice")
    }

    /// Another conversation is new context for the same chat: what was said stays, and the
    /// model hears about the new conversation from its next turn.
    func testOpeningAnotherConversationKeepsTheChat() async {
        let recording = PromptRecordingModel()
        let chat = chat(recording)
        chat.followSelection(venue)
        chat.send("What is this about?")
        await chat.settled()
        for _ in 0..<200 where chat.transcript.isResponding { try? await Task.sleep(for: .milliseconds(10)) }
        let before = chat.transcript.items
        XCTAssertFalse(before.isEmpty)

        chat.followSelection(invoice)
        XCTAssertEqual(chat.scope?.key, "invoice")
        XCTAssertEqual(chat.transcript.items, before, "the chat isn't cleared or replaced")
        chat.followSelection(nil)
        await waitPastWidening()
        XCTAssertNil(chat.scope)
        XCTAssertEqual(chat.transcript.items, before, "nor when no conversation is open")

        chat.followSelection(invoice)
        chat.send("And this one?")
        await chat.settled()
        XCTAssertEqual(recording.contexts.count, 2)
        XCTAssertTrue(recording.contexts[0].contains("\"Venue deposit\""))
        XCTAssertTrue(recording.contexts[1].contains("\"Invoice\""), recording.contexts[1])
        XCTAssertFalse(recording.contexts[1].contains("\"Venue deposit\""))
        XCTAssertFalse(recording.prompts.contains { $0.contains("Venue deposit") || $0.contains("Invoice") }, "subjects are data, not prompt")
    }

    /// Removing the chip keeps the chat too.
    func testRemovingTheChipKeepsTheChat() async {
        let chat = chat(PromptRecordingModel())
        chat.followSelection(venue)
        chat.send("Hi")
        await chat.settled()
        for _ in 0..<200 where chat.transcript.isResponding { try? await Task.sleep(for: .milliseconds(10)) }
        let before = chat.transcript.items
        chat.removeScope()
        XCTAssertNil(chat.scope)
        XCTAssertEqual(chat.transcript.items, before)
    }
}
