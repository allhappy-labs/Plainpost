import Foundation
import PlainpostAI
import PlainpostCore
import PlainpostCoreBridge
import PlainpostTestSupport
@testable import PlainpostDB
import PlainpostOperationRuntime
import PlainpostOperations
import PlainpostSecrets
@testable import PlainpostUI
import XCTest
import ParleyCore

/// AI Off: a real provider choice. No provider is built and no AI call is made anywhere; rules
/// still sort mail; every AI entry point says AI is off or hides.
@MainActor
final class AIOffTests: XCTestCase {
    private final class MemoryPreferences: AIProviderPreferenceStore, @unchecked Sendable {
        var providerID: String?
        init(_ providerID: String?) { self.providerID = providerID }
        func selectedProviderID() -> String? { providerID }
        func saveSelectedProviderID(_ providerID: String) { self.providerID = providerID }
    }

    private actor CountingClient: PlainpostOperationClientProtocol {
        private(set) var aiCalls = 0
        func executeInboxSync(_ input: PlainpostInboxSyncInput) async throws -> PlainpostInboxSyncResult {
            throw PlainpostError.validationFailed("Not used")
        }
        func executeAI(_ input: PlainpostAIOperationInput) async throws -> PlainpostAIOperationResult {
            aiCalls += 1
            throw PlainpostError.validationFailed("Not used")
        }
        func enqueueIncrementalSmartInbox(_ input: PlainpostAIOperationInput) async throws { aiCalls += 1 }
        func approveSend(requestID: SendRequestID, approvedBy: String) async throws {}
        func denySend(requestID: SendRequestID, deniedBy: String) async throws {}
    }

    private final class CountingAssistant: ThreadAIAssistantHandling, @unchecked Sendable {
        var calls = 0
        func summarize(messageID: MessageID) async throws -> ThreadAIAssistantSummaryResult {
            calls += 1
            throw AIProviderError.unavailable
        }
        func draftReply(messageID: MessageID, tone: DraftTone, instructions: String) async throws -> Draft {
            calls += 1
            throw AIProviderError.unavailable
        }
        func answerQuestion(
            messageID: MessageID, question: String, priorTurns: [ThreadAIAssistantChatTurn]
        ) async throws -> ThreadAIAssistantAnswerResult {
            calls += 1
            throw AIProviderError.unavailable
        }
    }

    nonisolated private static let off = AIProviderSelection.offProviderID

    func testNoProviderIsBuiltWhenOff() async throws {
        // The factory refuses: no provider exists for Off.
        XCTAssertThrowsError(try LocalAIProviderResolver.resolve(LocalAIProviderSelection(providerID: Self.off))) {
            XCTAssertEqual($0 as? AIUnavailableError, .off)
        }
        XCTAssertThrowsError(try AIProviderSelection.requireEnabled(Self.off)) {
            XCTAssertEqual($0 as? AIUnavailableError, .off)
        }
        XCTAssertNoThrow(try AIProviderSelection.requireEnabled("foundation"))

        // Ask Mail: no model is built.
        let preferences = MemoryPreferences(Self.off)
        guard case .failure(.aiOff) = AgentModelFactory.make(preferences: preferences) else {
            return XCTFail("Ask Mail built a model with AI off")
        }

        // Summary and Draft Reply: the assistant is never asked.
        let assistant = CountingAssistant()
        let reader = ThreadAIAssistantViewModel(assistant: assistant, providerID: Self.off) { operation in
            PlainpostAppRuntime.aiActionAvailability(
                provider: DisabledAIProvider(), requestedProviderID: Self.off, operation: operation)
        }
        let context = EmailSummaryContext(messageID: MessageID("m1"), contentFingerprint: "f")
        await reader.loadSummary(for: context)
        _ = await reader.draftReply(tone: .neutral, instructions: "")
        XCTAssertEqual(assistant.calls, 0)
        XCTAssertEqual(reader.statusMessage, AIProviderSelection.offReason)

        // The Smart Inbox AI pass (and the labels it assigns) isn't queued.
        let client = CountingClient()
        let organizer = SmartInboxSyncCompletionOrganizer(
            client: client,
            selectedAIProviderID: { Self.off },
            aiGenerationAvailable: { PlainpostAIGenerationPolicy.allowsRuns(preferences: preferences) }
        )
        await organizer.requestIncrementalOrganization()
        let aiCalls = await client.aiCalls
        XCTAssertEqual(aiCalls, 0)

        // Writing-style learning: neither on request nor on its own.
        var enqueued = 0
        let style = WritingStyleCoordinator(dependencies: .init(
            loadStyle: { nil },
            loadState: { WritingStyleState(autoLearnDisabled: false, lastAutomaticAttemptAt: nil, nodeChecked: true, lastFailure: nil) },
            saveStyle: { _ in }, clearStyle: {}, recordAutomaticAttempt: { _ in }, recordFailure: { _ in },
            enqueue: { enqueued += 1; return "job" },
            activeJob: { nil }, job: { _ in nil }, cancelJob: { _ in },
            providerID: { Self.off }, providerName: { "Off" }, isNodeUser: { false },
            platform: .mac, now: Date.init, backgroundTask: .system, pollInterval: .milliseconds(10),
            didChangeStyle: {}
        ))
        XCTAssertTrue(style.isAIOff)
        await style.learn()
        style.considerAutomaticLearning()
        await Task.yield()
        XCTAssertEqual(enqueued, 0)
        XCTAssertEqual(WritingStyleSectionText.footer(providerName: nil, isNodeUser: false), "", "no provider reads the mail")
    }

    /// The operation runtime (the service on the Mac) refuses an AI job queued before AI was
    /// turned off: it is cancelled and no provider is resolved.
    func testOperationRuntimeCancelsAIJobsWhileOff() async throws {
        let url = SQLiteTestFiles.databaseURL("ai-off-runtime")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let resolved = LockedCounter()
        let runtime = LocalOperationRuntime(
            store: store, credentials: InMemoryCredentialVault(), allowedJobKinds: [.aiOperation],
            aiProviderResolver: { _ in resolved.increment(); return DeterministicAIProvider() }
        )
        runtime.aiTurnedOff = { true }
        let input = PlainpostAIOperationInput(
            operation: .recategorizeInbox, recordID: "", providerID: "deterministic", smartInboxRunMode: .rerunAll
        ).resolvingSmartInboxClassifierIdentity()
        let job = try store.enqueueJob(PlainpostJobRequest(
            kind: .aiOperation, payloadJSON: String(decoding: try JSONEncoder().encode(input), as: UTF8.self),
            idempotencyKey: "ai-off-\(UUID().uuidString)"))
        _ = try await runtime.processNextJob()
        XCTAssertEqual(resolved.value, 0)
        XCTAssertEqual(try store.job(id: job.id).state, .cancelled)
        XCTAssertFalse(AIUnavailableError.off.localizedDescription.isEmpty)
        XCTAssertEqual(AIUnavailableError.off.errorDescription, AIProviderSelection.offReason)
    }

    func testRulesStillClassifyWhenOff() throws {
        PlainpostCoreRuntime.startForTesting() // rules evaluate in the Go core, as in the apps
        let url = SQLiteTestFiles.databaseURL("ai-off-rules")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let account = Account(id: AccountID("acc"), displayName: "Me", email: EmailAddress("me@example.com"),
                              imapHost: "imap.example.com", smtpHost: "smtp.example.com")
        try store.cacheAccounts([account])
        try store.saveMailLabel(try MailLabelDefinition.validated(
            id: "travel", title: "Travel", description: "", isSmartInboxEnabled: false, scope: .allAccounts))
        let message = MessageSummary(id: MessageID("m1"), threadID: nil, from: EmailAddress("trips@example.com"),
                                     subject: "Your flight", preview: "Gate 4", smartCategory: .travel)
        _ = try store.commitIncomingMessage(
            message,
            metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: account.id, mailboxPath: "INBOX", uidValidity: 1, uid: 1, notificationEligible: false)
        try store.saveMailRule(try MailRule.validated(
            id: "r1", name: "Trips", scope: .account(account.id),
            conditions: [.init(field: .from, operator: .domainIs, value: "example.com")],
            actions: [], labelIDs: ["travel"]))

        let preferences = MemoryPreferences(Self.off)
        XCTAssertTrue(AIProviderSelection.isOff(preferences))
        XCTAssertFalse(PlainpostAIGenerationPolicy.allowsRuns(preferences: preferences))
        let processor = MailRuleProcessor(store: store)
        let rule = try XCTUnwrap(store.mailRule(id: "r1"))
        _ = try processor.applyExisting(rule: rule)
        XCTAssertEqual(try store.labelAssignments(for: message.id).map(\.labelID), ["travel"])
    }

    #if os(macOS)
    func testAskPanelShowsOffState() async throws {
        var openedSettings = 0
        let model = AgentChatModel(title: "Ask Mail", aiIsOff: { true })
        model.openSettings = { openedSettings += 1 }
        let host = AcceptanceHost(AgentChatView(model: model, close: {}), size: NSSize(width: 380, height: 640))
        defer { host.close() }
        let found = await host.waitFor(seconds: 4) { elements in
            ["ask-mail.off", "ask-mail.turnOnAI"].allSatisfy { id in elements.contains { HostedAX.identifier($0) == id } }
        }
        XCTAssertTrue(found, host.axDump().joined(separator: "\n"))
        XCTAssertTrue(host.allTexts().contains(AIProviderSelection.offTitle), host.axDump().joined(separator: "\n"))
        XCTAssertFalse(host.allTexts().contains("Private"), "no privacy lock while AI is off")
        try await host.press(identifier: "ask-mail.turnOnAI")
        XCTAssertEqual(openedSettings, 1)

        // A question typed some other way still sends nothing: the factory refuses.
        XCTAssertEqual(AgentChatModel.setupError(.aiOff).title, AIProviderSelection.offTitle)
    }
    #endif

    func testWriteWithAICommandsHiddenWhenOff() {
        // ⌘J and the writing menu, and Draft Reply with AI in menus, follow the compose status.
        let status = PlainpostAppRuntime.composeAIStatus(provider: DisabledAIProvider(), requestedProviderID: Self.off)
        XCTAssertEqual(status, .hidden)
        let draft = PlainpostAppRuntime.aiActionAvailability(
            provider: DisabledAIProvider(), requestedProviderID: Self.off, operation: .draftReply)
        XCTAssertFalse(draft.isAvailable)
        var context = MessageActionContext()
        context.allowsMutations = true
        context.aiReplyAvailable = draft.isAvailable
        XCTAssertFalse(MessageMenuModel.entries(for: context).contains { $0.id == "draft-reply-ai" })
        context.aiReplyAvailable = true
        XCTAssertTrue(MessageMenuModel.entries(for: context).contains { $0.id == "draft-reply-ai" })
    }

    func testOffIsChoosableAndPersists() {
        let preferences = MemoryPreferences("foundation")
        let settings = AIProviderSettingsViewModel.production(preferenceStore: preferences, remoteStores: [:])
        let off = try? XCTUnwrap(settings.choosableRows.first { $0.id == Self.off })
        XCTAssertEqual(off?.choiceTitle, "Off")
        XCTAssertEqual(settings.choosableRows.map(\.id), ["foundation", "anthropic", "openai", "openrouter", Self.off])
        settings.selectProvider(Self.off)
        XCTAssertEqual(preferences.providerID, Self.off)
        XCTAssertTrue(AIProviderSelection.isOff(preferences))

        let relaunched = AIProviderSettingsViewModel.production(preferenceStore: preferences, remoteStores: [:])
        XCTAssertEqual(relaunched.selectedProviderID, Self.off)
        XCTAssertEqual(AIProviderSelection.resolvedProviderID(Self.off), Self.off)
    }
}

private final class LockedCounter: @unchecked Sendable {
    private let lock = NSLock()
    private var count = 0
    func increment() { lock.withLock { count += 1 } }
    var value: Int { lock.withLock { count } }
}
