import Foundation
import ParleyCore
import PlainpostAI
import PlainpostAgent
import PlainpostCore
@testable import PlainpostUI
import XCTest
import Parley

@MainActor
final class ConversationChatTests: XCTestCase {
    func testScopeComesFromTheOpenConversation() {
        let context = planContext(selected: "m2")
        let scope = AgentChatModel.scope(for: context)
        XCTAssertEqual(scope.key, context.conversationKey)
        XCTAssertEqual(scope.messageIDs, Set(context.askMail.messageIDs.map(\.rawValue)))
        XCTAssertEqual(scope.messageIDs, ["m1", "m2"])
        XCTAssertEqual(scope.title, context.askMail.subject)
    }

    func testConversationSuggestionsLeadWithSummarize() {
        let model = AgentChatModel(title: "This conversation", makeModel: { .success(StubModel(reply: "ok")) }, store: .temporary(for: self))
        model.setScope(AgentScope(key: "k", title: "Venue", messageIDs: ["m1"]))
        XCTAssertEqual(model.suggestions.first?.id, "summarize")
        XCTAssertEqual(model.suggestions.first?.isPrimary, true)
        XCTAssertEqual(model.suggestions.map(\.id), ["summarize", "translate", "ask-want"])
        XCTAssertEqual(model.suggestions.first { $0.id == "translate" }?.title, "Translate to English")
    }

    func testTranslateUsesTheTranslationLanguageSetting() {
        let model = AgentChatModel(title: "This conversation", makeModel: { .success(StubModel(reply: "ok")) }, store: .temporary(for: self))
        model.translationLanguageName = { "German" }
        model.setScope(AgentScope(key: "k", title: "Venue", messageIDs: ["m1"]))
        XCTAssertEqual(model.suggestions.first { $0.id == "translate" }?.title, "Translate to German")
    }

    func testTheLanguageIsNamedInEnglish() {
        XCTAssertEqual(TranslationLanguageOption(id: "de", localizedName: "Deutsch").englishName, "German")
        XCTAssertEqual(TranslationLanguageOption(id: "zz-unknown", localizedName: "Zed").englishName, "Zed")
    }

    func testTheSessionNamesTheChosenTranslationLanguage() {
        let settings = TranslationLanguageSettingsViewModel(options: [
            TranslationLanguageOption(id: "en", localizedName: "English"),
            TranslationLanguageOption(id: "fr", localizedName: "français"),
        ])
        settings.selectLanguage("fr")
        let session = MailSession.make(translationSettings: settings)
        XCTAssertEqual(session.conversationChat.translationLanguageName(), "French")
    }

    func testTranslateAsksForTheCurrentLanguage() async {
        let model = AgentChatModel(title: "This conversation", makeModel: { .success(StubModel(reply: "ok")) }, store: .temporary(for: self))
        model.attach(backend: FakeMailAgentBackend())
        model.translationLanguageName = { "German" }
        model.setScope(AgentScope(key: "k", title: "Venue", messageIDs: ["m1"]))
        model.select(model.suggestions.first { $0.id == "translate" }!)
        for _ in 0..<100 where !model.transcript.items.contains(where: { if case .user = $0 { true } else { false } }) {
            try? await Task.sleep(for: .milliseconds(10))
        }
        XCTAssertTrue(model.transcript.items.contains {
            if case let .user(_, text) = $0 { text == "Translate this conversation to German." } else { false }
        })
    }

    func testTheTranslateChipTranslatesTheMailInPlaceInsteadOfAskingTheChatModel() async {
        let model = AgentChatModel(title: "This conversation", makeModel: { .success(StubModel(reply: "ok")) }, store: .temporary(for: self))
        model.attach(backend: FakeMailAgentBackend())
        model.setScope(AgentScope(key: "k", title: "Venue", messageIDs: ["m1"]))
        var started = 0
        model.translateConversation = {
            started += 1
            return true
        }

        model.select(model.suggestions.first { $0.id == "translate" }!)
        try? await Task.sleep(for: .milliseconds(50))

        XCTAssertEqual(started, 1)
        XCTAssertTrue(model.transcript.items.isEmpty, "nothing is sent to the chat model")
        XCTAssertFalse(model.transcript.isResponding)
    }

    func testTheTranslateChipAsksTheChatModelWhenTheHostCannotTranslateInPlace() async {
        let model = AgentChatModel(title: "This conversation", makeModel: { .success(StubModel(reply: "ok")) }, store: .temporary(for: self))
        model.attach(backend: FakeMailAgentBackend())
        model.translationLanguageName = { "German" }
        model.setScope(AgentScope(key: "k", title: "Venue", messageIDs: ["m1"]))
        model.translateConversation = { false }

        model.select(model.suggestions.first { $0.id == "translate" }!)
        for _ in 0..<100 where !model.transcript.items.contains(where: { if case .user = $0 { true } else { false } }) {
            try? await Task.sleep(for: .milliseconds(10))
        }

        XCTAssertTrue(model.transcript.items.contains {
            if case let .user(_, text) = $0 { text == "Translate this conversation to German." } else { false }
        })
    }

    func testATypedTranslationRequestStillGoesToTheChatModel() async {
        let model = AgentChatModel(title: "This conversation", makeModel: { .success(StubModel(reply: "ok")) }, store: .temporary(for: self))
        model.attach(backend: FakeMailAgentBackend())
        model.setScope(AgentScope(key: "k", title: "Venue", messageIDs: ["m1"]))
        var started = 0
        model.translateConversation = {
            started += 1
            return true
        }

        model.send("Translate this to French")
        for _ in 0..<100 where !model.transcript.items.contains(where: { if case .user = $0 { true } else { false } }) {
            try? await Task.sleep(for: .milliseconds(10))
        }

        XCTAssertEqual(started, 0)
        XCTAssertTrue(model.transcript.items.contains {
            if case let .user(_, text) = $0 { text == "Translate this to French" } else { false }
        })
    }

    func testTheSessionTranslatesTheOpenConversationInPlaceInTheChosenLanguage() async {
        let settings = TranslationLanguageSettingsViewModel(options: [
            TranslationLanguageOption(id: "en", localizedName: "English"),
            TranslationLanguageOption(id: "fr", localizedName: "français"),
        ])
        settings.selectLanguage("fr")
        let handler = ChipTranslationHandler()
        let translation = ThreadTranslationViewModel(handler: handler)
        let session = MailSession.make(translationSettings: settings, threadTranslation: translation)

        XCTAssertEqual(session.conversationChat.translateConversation?(), false, "no conversation is open yet")

        let context = planContext(selected: "m2")
        handler.expect(context.messages)
        session.conversationAI.setConversation(context)
        XCTAssertEqual(session.conversationChat.translateConversation?(), true)
        for _ in 0..<200 where translation.displayMode != .translated || translation.isTranslating {
            try? await Task.sleep(for: .milliseconds(10))
        }

        XCTAssertEqual(handler.requests.map(\.messageID), ["m1", "m2"])
        XCTAssertEqual(Set(handler.requests.map(\.languageID)), ["fr"])
        XCTAssertEqual(translation.displayMode, .translated)
        XCTAssertEqual(translation.displayedBody(for: context.messages[0]).safeText, "Traduit m1")
    }

    func testRemovingTheScopeWidensInTheSameTranscript() async {
        let model = AgentChatModel(title: "This conversation", makeModel: { .success(StubModel(reply: "ok")) }, store: .temporary(for: self))
        model.attach(backend: FakeMailAgentBackend())
        model.setScope(AgentScope(key: "k", title: "Venue", messageIDs: ["m1"]))
        model.send("Hi")
        for _ in 0..<100 where model.transcript.isResponding || model.transcript.items.isEmpty {
            try? await Task.sleep(for: .milliseconds(10))
        }
        model.setScope(nil)
        XCTAssertNil(model.scope)
        XCTAssertTrue(model.transcript.items.contains { if case .scopeDivider(_, "All mail") = $0 { true } else { false } })
    }

    func testClosingCancelsPendingConfirmation() async {
        let model = AgentChatModel(title: "T", makeModel: { .success(ConfirmingModel()) }, store: .temporary(for: self))
        let backend = FakeMailAgentBackend()
        backend.messages[MessageID("m1")] = MessageSummary(
            id: MessageID("m1"), threadID: nil, from: EmailAddress("a@example.com"),
            subject: "S", preview: "", smartCategory: .personal, labels: [], isSeen: false,
            mailboxPath: "INBOX", isDeleted: false, body: "b"
        )
        model.extraTools = { MailAgentWriteTools.make(backend: $0) }
        model.attach(backend: backend)
        model.setScope(AgentScope(key: "k", title: "S", messageIDs: ["m1"]))
        model.send("Delete it")
        for _ in 0..<200 where !model.transcript.items.contains(where: { if case .confirmation(_, .pending) = $0 { true } else { false } }) {
            try? await Task.sleep(for: .milliseconds(10))
        }
        XCTAssertTrue(model.transcript.items.contains { if case .confirmation(_, .pending) = $0 { true } else { false } })
        model.stop()
        for _ in 0..<200 where !model.transcript.items.contains(where: { if case .confirmation(_, .cancelled) = $0 { true } else { false } }) {
            try? await Task.sleep(for: .milliseconds(10))
        }
        XCTAssertTrue(backend.performed.isEmpty)
        XCTAssertTrue(model.transcript.items.contains { if case .confirmation(_, .cancelled) = $0 { true } else { false } })
    }

    func testSessionGivesBothChatsTheWriteToolsAndOneBackend() {
        var made = 0
        let session = MailSession.make(makeAgentBackend: { _ in made += 1; return FakeMailAgentBackend() }, agentChatStore: .temporary(for: self))
        XCTAssertEqual(session.conversationChat.title, "Ask Mail", "no conversation followed yet")
        session.conversationChat.setScope(AgentScope(key: "k", title: "Venue", messageIDs: ["m1"]))
        XCTAssertEqual(session.conversationChat.title, "This conversation")
        session.conversationChat.setScope(nil)
        XCTAssertEqual(session.conversationChat.title, "Ask Mail", "the chip removed, the chat covers all mail")
        let writeTools = MailAgentWriteTools.make(backend: FakeMailAgentBackend()).map(\.descriptor.name)
        XCTAssertFalse(writeTools.isEmpty)
        XCTAssertEqual(session.agentChat.extraTools(FakeMailAgentBackend()).map(\.descriptor.name), writeTools)
        XCTAssertEqual(session.conversationChat.extraTools(FakeMailAgentBackend()).map(\.descriptor.name), writeTools)
        session.attachAgentChat()
        session.attachAgentChat()
        XCTAssertEqual(made, 1)
    }

    /// The conversation chat's sheet or popover sits over the mailbox, so a draft it opens goes
    /// to that host, which closes it and then opens Compose.
    func testADraftFromAPresentedConversationChatGoesThroughItsHost() async {
        let session = MailSession.make()
        var routed: [ComposeRequest] = []
        session.routeAgentDrafts(to: "screen-a") { routed.append($0) }
        let snapshot = session.composer.restorationSnapshot
        await session.openAgentDraft(snapshot)
        XCTAssertEqual(routed.count, 1)
        XCTAssertFalse(session.compose.isPresented)

        session.stopRoutingAgentDrafts(from: "screen-a")
        await session.openAgentDraft(snapshot)
        XCTAssertEqual(routed.count, 1)
    }

    /// A screen going away clears only its own route, not one a newer host set since.
    func testAnotherHostsRouteSurvivesAnOldHostLeaving() async {
        let session = MailSession.make()
        var routed: [String] = []
        session.routeAgentDrafts(to: "screen-a") { _ in routed.append("a") }
        session.routeAgentDrafts(to: "screen-b") { _ in routed.append("b") }
        session.stopRoutingAgentDrafts(from: "screen-a")
        await session.openAgentDraft(session.composer.restorationSnapshot)
        XCTAssertEqual(routed, ["b"])
    }

    func testSettingsFromAPresentedChatClosesItBeforeNavigating() {
        var steps: [String] = []
        let action = AgentChatModel.settingsAction(closeChat: { steps.append("close") }, openSettings: { steps.append("settings") })
        XCTAssertTrue(steps.isEmpty)
        action()
        XCTAssertEqual(steps, ["close", "settings"])
    }

    /// Another conversation selected mid-turn stops the turn, so a pending confirmation can't
    /// run under the new scope.
    func testFollowingAnotherConversationStopsTheRunningTurn() async {
        let model = AgentChatModel(title: "T", makeModel: { .success(ConfirmingModel()) }, store: .temporary(for: self))
        let backend = FakeMailAgentBackend()
        backend.messages[MessageID("m1")] = MessageSummary(
            id: MessageID("m1"), threadID: nil, from: EmailAddress("a@example.com"),
            subject: "S", preview: "", smartCategory: .personal, labels: [], isSeen: false,
            mailboxPath: "INBOX", isDeleted: false, body: "b"
        )
        model.extraTools = { MailAgentWriteTools.make(backend: $0) }
        model.attach(backend: backend)
        model.follow(AgentScope(key: "k", title: "S", messageIDs: ["m1"]))
        model.send("Delete it")
        for _ in 0..<200 where !model.transcript.items.contains(where: { if case .confirmation(_, .pending) = $0 { true } else { false } }) {
            try? await Task.sleep(for: .milliseconds(10))
        }
        model.follow(AgentScope(key: "k", title: "S", messageIDs: ["m1"]))   // same conversation: keeps going
        XCTAssertTrue(model.transcript.items.contains { if case .confirmation(_, .pending) = $0 { true } else { false } })
        model.follow(AgentScope(key: "other", title: "Other", messageIDs: ["m9"]))
        await model.settled()   // the stopped turn has ended
        XCTAssertTrue(backend.performed.isEmpty)
        XCTAssertTrue(model.transcript.items.isEmpty, "the other conversation's chat shows nothing from this one")
        XCTAssertEqual(model.scope?.key, "other")
    }
    private func backendWith(_ ids: [String]) -> FakeMailAgentBackend {
        let backend = FakeMailAgentBackend()
        for id in ids {
            backend.messages[MessageID(id)] = MessageSummary(
                id: MessageID(id), threadID: nil, from: EmailAddress("a@example.com"),
                subject: "S", preview: "", smartCategory: .personal, labels: [], isSeen: false,
                mailboxPath: "INBOX", isDeleted: false, body: "b"
            )
        }
        return backend
    }

    private func pendingCard(_ model: AgentChatModel) async -> ParleyConfirmation? {
        for _ in 0..<200 {
            for item in model.transcript.items { if case let .confirmation(card, .pending) = item { return card } }
            try? await Task.sleep(for: .milliseconds(10))
        }
        return nil
    }

    /// A message arriving in the open thread keeps the turn, its pending card and its
    /// conversation; the new message is in scope for the next write.
    func testANewMessageInTheSameThreadKeepsTheTurnAndJoinsTheScope() async {
        let model = AgentChatModel(title: "T", makeModel: { .success(DeleteEachModel(ids: ["m1", "m2"])) }, store: .temporary(for: self))
        let backend = backendWith(["m1", "m2"])
        model.extraTools = { MailAgentWriteTools.make(backend: $0) }
        model.attach(backend: backend)
        model.follow(AgentScope(key: "k", title: "S", messageIDs: ["m1"]))
        model.send("Delete them")
        guard let first = await pendingCard(model) else { return XCTFail("no first card") }
        let itemsBefore = model.transcript.items.count

        model.follow(AgentScope(key: "k", title: "S", messageIDs: ["m1", "m2"]))

        XCTAssertEqual(model.scope?.messageIDs, ["m1", "m2"])
        XCTAssertEqual(model.transcript.items.count, itemsBefore, "no divider")
        XCTAssertFalse(model.transcript.items.contains { if case .scopeDivider = $0 { true } else { false } })
        XCTAssertTrue(model.transcript.items.contains { if case .confirmation(_, .pending) = $0 { true } else { false } })
        model.resolveConfirmation(first.id, approved: true)
        for _ in 0..<200 where !model.transcript.items.contains(where: { if case let .confirmation(card, .pending) = $0 { card.id != first.id } else { false } }) {
            try? await Task.sleep(for: .milliseconds(10))
        }
        guard let second = await pendingCard(model), second.id != first.id else { return XCTFail("m2's write was refused") }
        model.resolveConfirmation(second.id, approved: true)
        for _ in 0..<200 where backend.performed.count < 2 { try? await Task.sleep(for: .milliseconds(10)) }
        XCTAssertEqual(backend.performed.map(\.1), ["m1", "m2"])
    }

    /// The thread reloading (no context for a moment) doesn't stop the reply.
    func testANilContextDuringATurnDoesntStopIt() async {
        let model = AgentChatModel(title: "T", makeModel: { .success(ConfirmingModel()) }, store: .temporary(for: self))
        let backend = backendWith(["m1"])
        model.extraTools = { MailAgentWriteTools.make(backend: $0) }
        model.attach(backend: backend)
        model.follow(AgentScope(key: "k", title: "S", messageIDs: ["m1"]))
        model.send("Delete it")
        guard let card = await pendingCard(model) else { return XCTFail("no card") }
        model.follow(nil)
        XCTAssertTrue(model.transcript.items.contains { if case .confirmation(_, .pending) = $0 { true } else { false } })
        model.resolveConfirmation(card.id, approved: true)
        for _ in 0..<200 where backend.performed.isEmpty { try? await Task.sleep(for: .milliseconds(10)) }
        XCTAssertEqual(backend.performed.map(\.1), ["m1"])
    }

    /// The selected message leaves (archived by the chat itself) and selection moves to a
    /// sibling: k, nothing, k. The turn, its card and its history all stay.
    func testABriefGapInTheSameConversationChangesNothing() async {
        let model = AgentChatModel(title: "T", makeModel: { .success(ConfirmingModel()) }, store: .temporary(for: self))
        let backend = backendWith(["m1"])
        model.extraTools = { MailAgentWriteTools.make(backend: $0) }
        model.attach(backend: backend)
        let scope = AgentScope(key: "k", title: "S", messageIDs: ["m1"])
        model.follow(scope)
        model.send("Delete it")
        guard let card = await pendingCard(model) else { return XCTFail("no card") }
        let itemsBefore = model.transcript.items

        model.follow(nil)
        XCTAssertEqual(model.scope, scope, "a missing context changes nothing")
        model.follow(scope)

        XCTAssertEqual(model.transcript.items, itemsBefore, "no divider, nothing cancelled")
        model.resolveConfirmation(card.id, approved: true)
        for _ in 0..<200 where backend.performed.isEmpty { try? await Task.sleep(for: .milliseconds(10)) }
        XCTAssertEqual(backend.performed.map(\.1), ["m1"])
        for _ in 0..<200 where model.transcript.isResponding { try? await Task.sleep(for: .milliseconds(10)) }
        model.send("And again")
        for _ in 0..<200 where !model.transcript.items.contains(where: { if case let .user(_, text) = $0 { text == "And again" } else { false } }) {
            try? await Task.sleep(for: .milliseconds(10))
        }
        XCTAssertFalse(model.transcript.items.contains { if case .scopeDivider = $0 { true } else { false } })
    }

    /// Stop lands after Approve but before the new messages reach the conversation: the
    /// stopped turn's write doesn't run.
    func testStoppingWhileAnApprovalWaitsForTheScopeRunsNothing() async {
        let model = AgentChatModel(title: "T", makeModel: { .success(ConfirmingModel()) }, store: .temporary(for: self))
        let backend = backendWith(["m1", "m2"])
        model.extraTools = { MailAgentWriteTools.make(backend: $0) }
        model.attach(backend: backend)
        model.follow(AgentScope(key: "k", title: "S", messageIDs: ["m1"]))
        model.send("Delete it")
        guard let card = await pendingCard(model) else { return XCTFail("no card") }

        model.follow(AgentScope(key: "k", title: "S", messageIDs: ["m1", "m2"]))
        model.resolveConfirmation(card.id, approved: true)
        model.stop()

        for _ in 0..<200 where model.transcript.isResponding { try? await Task.sleep(for: .milliseconds(10)) }
        try? await Task.sleep(for: .milliseconds(50))
        XCTAssertTrue(backend.performed.isEmpty)
    }

    /// Only the key names a conversation: the same key with more messages isn't a new scope.
    func testSetScopeWithTheSameKeyUpdatesInPlace() async {
        let model = AgentChatModel(title: "T", makeModel: { .success(StubModel(reply: "ok")) }, store: .temporary(for: self))
        model.attach(backend: FakeMailAgentBackend())
        model.setScope(AgentScope(key: "k", title: "Venue", messageIDs: ["m1"]))
        model.send("Hi")
        for _ in 0..<100 where model.transcript.isResponding || model.transcript.items.isEmpty {
            try? await Task.sleep(for: .milliseconds(10))
        }
        model.setScope(AgentScope(key: "k", title: "Venue (2)", messageIDs: ["m1", "m2"]))
        XCTAssertEqual(model.scope?.title, "Venue (2)")
        XCTAssertFalse(model.transcript.items.contains { if case .scopeDivider = $0 { true } else { false } })
        // Another conversation is its own chat: nothing carries across, and no divider.
        model.setScope(AgentScope(key: "other", title: "Other", messageIDs: ["m9"]))
        XCTAssertTrue(model.transcript.items.isEmpty)
    }

}

/// Calls delete on m1 once, then answers.
struct ConfirmingModel: AgentModel {
    var displayName: String { "Confirming" }
    func respond(messages: [AgentMessage], tools: [AgentToolDescriptor], onText: @escaping @Sendable (String) async -> Void,
                 executeTool: @escaping @Sendable (AgentToolCall) async -> String) async throws -> [AgentMessage] {
        let call = AgentToolCall(id: "c1", name: "delete", argumentsJSON: #"{"message_ids":["m1"]}"#)
        let result = await executeTool(call)
        await onText("Okay.")
        return [.assistant(text: "", toolCalls: [call]), .tool(callID: "c1", name: "delete", content: result), .assistant(text: "Okay.", toolCalls: [])]
    }
}

/// Deletes each of `ids` in turn, one call at a time, then answers.
struct DeleteEachModel: AgentModel {
    let ids: [String]
    var displayName: String { "DeleteEach" }
    func respond(messages: [AgentMessage], tools: [AgentToolDescriptor], onText: @escaping @Sendable (String) async -> Void,
                 executeTool: @escaping @Sendable (AgentToolCall) async -> String) async throws -> [AgentMessage] {
        var added: [AgentMessage] = []
        for (index, id) in ids.enumerated() {
            let call = AgentToolCall(id: "c\(index)", name: "delete", argumentsJSON: #"{"message_ids":[""# + id + #""]}"#)
            let result = await executeTool(call)
            added += [.assistant(text: "", toolCalls: [call]), .tool(callID: call.id, name: "delete", content: result)]
        }
        await onText("Done.")
        return added + [.assistant(text: "Done.", toolCalls: [])]
    }
}

/// Translates every message to "Traduit <id>" and records what it was asked for.
private final class ChipTranslationHandler: ThreadTranslationHandling, @unchecked Sendable {
    let providerID = "provider"
    let modelID = "model"
    private let lock = NSLock()
    private var recorded: [(messageID: String, languageID: String)] = []
    private var fingerprints: [String: String] = [:]

    var requests: [(messageID: String, languageID: String)] { lock.withLock { recorded } }

    func cachedTranslation(messageID _: MessageID, targetLanguageID _: String) throws -> MessageTranslationResult? { nil }

    func translate(
        messageID: MessageID, targetLanguageID: String, targetLanguageName _: String
    ) async throws -> MessageTranslationResult {
        lock.withLock { recorded.append((messageID.rawValue, targetLanguageID)) }
        return MessageTranslationResult(
            messageID: messageID,
            renderedBody: RenderedEmailBody(kind: .plainText, safeText: "Traduit \(messageID.rawValue)", blockedRemoteImageURLs: []),
            sourceFingerprint: lock.withLock { fingerprints[messageID.rawValue] ?? "" },
            providerID: providerID, modelID: modelID, targetLanguageID: targetLanguageID, wasCached: false
        )
    }

    func expect(_ messages: [ThreadMessageModel]) {
        lock.withLock {
            for message in messages { fingerprints[message.id] = message.translationSourceFingerprint }
        }
    }
}
