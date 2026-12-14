import ParleyCore
import PlainpostAI
import PlainpostAgent
import PlainpostCore
@testable import PlainpostUI
import XCTest

@MainActor
final class AgentChatStoreTests: XCTestCase {
    private var directory: URL!
    override func setUp() { directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString) }
    override func tearDown() { try? FileManager.default.removeItem(at: directory) }

    func testSavesLoadsAndDeletes() {
        let store = AgentChatStore(directory: directory)
        var transcript = ParleyTranscript()
        transcript.apply(.userMessage(id: "u", text: "Hey"))
        transcript.apply(.turnFinished)
        let chat = SavedAgentChat(transcript: transcript, history: [.user("Hey")], knownIDs: ["m1"])
        store.save(chat, key: "global")
        XCTAssertEqual(store.load(key: "global"), chat)
        store.delete(key: "global")
        XCTAssertNil(store.load(key: "global"))
    }

    func testRestoredTranscriptExpiresUndoAndStopsRunningRows() {
        var transcript = ParleyTranscript()
        transcript.apply(.undoOffered(ParleyUndo(id: "u1", label: "Archived 2", expiresAt: .distantFuture)))
        transcript.apply(.toolStarted(ParleyToolCall(id: "t", name: "x", title: "X", argumentsJSON: "{}")))
        let restored = transcript.restoredForDisplay()
        XCTAssertTrue(restored.items.contains(.undo(ParleyUndo(id: "u1", label: "Archived 2", expiresAt: .distantFuture), state: .expired)))
        XCTAssertFalse(restored.isResponding)
        XCTAssertTrue(restored.items.contains { if case .tool(_, .cancelled) = $0 { true } else { false } })
    }

    /// A chat saved before IDs had aliases still opens, with none.
    func testAChatSavedWithoutAliasesStillLoads() throws {
        let store = AgentChatStore(directory: directory)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        let old = #"{"transcript":{"items":[],"isResponding":false},"history":[{"user":{"_0":"Hey"}}],"knownIDs":["m1"]}"#
        try Data(old.utf8).write(to: directory.appendingPathComponent("global.json"))
        let loaded = try XCTUnwrap(store.load(key: "global"))
        XCTAssertEqual(loaded.knownIDs, ["m1"])
        XCTAssertTrue(loaded.aliases.isEmpty)
    }

    /// The short IDs a chat used are saved with it, so a reopened chat's `m1` is still the same
    /// message, even where sorting the IDs would number them otherwise.
    func testAReopenedChatKeepsItsAliases() async throws {
        let later = "msg_rfc_ffff272510804ebbfc31681d0cc31aec430217fd393c5903fbc096795b1e88833"
        let earlier = "msg_rfc_0000272510804ebbfc31681d0cc31aec430217fd393c5903fbc096795b1e88833"
        let store = AgentChatStore(directory: directory)
        let script = ScriptedModel([.introduce(later), .introduce(earlier)])
        let first = AgentChatModel(title: "Ask Mail", makeModel: { .success(script) }, store: store)
        first.extraTools = { _ in [IntroducingTool()] }
        first.attach(backend: FakeMailAgentBackend())
        first.send("Find one")
        await waitUntilIdle(first)
        _ = await waitForSave(store, key: "global") { $0.knownIDs.count == 1 }
        first.send("Find another")
        let firstSave = await waitForSave(store, key: "global") { $0.knownIDs.count == 2 }
        let saved = try XCTUnwrap(firstSave)
        XCTAssertEqual(saved.aliases.alias(for: later), "m1")
        XCTAssertEqual(saved.aliases.alias(for: earlier), "m2")
        XCTAssertFalse(saved.history.contains { if case let .tool(_, _, content) = $0 { content.contains("msg_rfc_") } else { false } })

        // Reopened: the model's "m1" is still `later`.
        let reopened = AgentChatModel(title: "Ask Mail", makeModel: { .success(ScriptedModel([.introduce("m1")])) }, store: store)
        reopened.extraTools = { _ in [IntroducingTool()] }
        reopened.attach(backend: FakeMailAgentBackend())
        reopened.send("Again")
        let again = await waitForSave(store, key: "global") { $0.history.contains(.user("Again")) }
        XCTAssertEqual(again?.knownIDs, [later, earlier])
        XCTAssertEqual(again?.aliases.alias(for: later), "m1")
        XCTAssertEqual(again?.aliases.alias(for: earlier), "m2")
    }

    /// Rows an older build saved as failed("Stopped") reopen as stopped, not as failures.
    func testRestoredLegacyStoppedRowsReadAsCancelled() {
        let call = ParleyToolCall(id: "t", name: "x", title: "X", argumentsJSON: "{}")
        var transcript = ParleyTranscript()
        transcript.apply(.toolStarted(call))
        transcript.apply(.toolFinished(id: "t", state: .failed(message: "Stopped")))
        transcript.apply(.toolStarted(ParleyToolCall(id: "t2", name: "y", title: "Y", argumentsJSON: "{}")))
        transcript.apply(.toolFinished(id: "t2", state: .failed(message: "Offline")))
        transcript.apply(.turnFinished)
        let restored = transcript.restoredForDisplay()
        XCTAssertTrue(restored.items.contains(.tool(call, state: .cancelled(message: "Stopped"))))
        XCTAssertTrue(restored.items.contains { if case let .tool(c, .failed("Offline")) = $0 { c.id == "t2" } else { false } })
    }

    /// Text waiting to be shown goes in in the order it arrived.
    func testPendingTextFlushesInArrivalOrder() {
        var pending = PendingText()
        pending.add(id: "a-2", text: "Third")
        pending.add(id: "a", text: "First")
        pending.add(id: "a-2", text: " more")
        pending.add(id: "a-1", text: "Second")
        XCTAssertEqual(pending.drain().map(\.id), ["a-2", "a", "a-1"])
        XCTAssertTrue(pending.drain().isEmpty)
        pending.add(id: "b", text: "x"); pending.add(id: "b", text: "y")
        XCTAssertEqual(pending.drain().map(\.text), ["xy"])
    }

    func testReopenedChatKeepsKnownIDs() async {
        let store = AgentChatStore(directory: directory)
        store.save(SavedAgentChat(transcript: ParleyTranscript(), history: [.user("find slack")], knownIDs: ["m1"]), key: "global")
        let model = AgentChatModel(title: "Ask Mail", makeModel: { .success(StubModel(reply: "ok")) }, store: store)
        model.attach(backend: FakeMailAgentBackend())
        XCTAssertEqual(model.restoredKnownIDs, ["m1"])
    }

    func testConversationKeysAreHashedAndDistinct() {
        XCTAssertEqual(AgentChatStore.key(for: nil), "global")
        XCTAssertNotEqual(AgentChatStore.key(for: "thr_a"), AgentChatStore.key(for: "thr_b"))
        XCTAssertTrue(AgentChatStore.key(for: "thr_a").hasPrefix("conversation-"))
        XCTAssertFalse(AgentChatStore.key(for: "thr_a").contains("thr_a"))
    }

    // MARK: - The chat model

    private func waitUntilIdle(_ model: AgentChatModel) async {
        for _ in 0..<500 where model.transcript.isResponding || model.transcript.items.isEmpty {
            try? await Task.sleep(for: .milliseconds(10))
        }
        try? await Task.sleep(for: .milliseconds(80))   // the last text flush, then the save
    }

    private func waitForSave(_ store: AgentChatStore, key: String, where done: (SavedAgentChat) -> Bool) async -> SavedAgentChat? {
        for _ in 0..<300 {
            if let saved = store.load(key: key), done(saved) { return saved }
            try? await Task.sleep(for: .milliseconds(10))
        }
        return store.load(key: key)
    }

    private func userTexts(_ transcript: ParleyTranscript) -> [String] {
        transcript.items.compactMap { if case let .user(_, text) = $0 { text } else { nil } }
    }

    /// A finished turn is saved; reopening the app's chat shows it and the model sees its history.
    func testAFinishedTurnIsSavedAndReopensWithItsHistory() async {
        let store = AgentChatStore(directory: directory)
        let first = AgentChatModel(title: "Ask Mail", makeModel: { .success(StubModel(reply: "Hi")) }, store: store)
        first.attach(backend: FakeMailAgentBackend())
        first.send("Hey")
        await waitUntilIdle(first)
        let saved = await waitForSave(store, key: "global") { $0.history.count == 2 }
        XCTAssertEqual(saved?.history, [.user("Hey"), .assistant(text: "Hi", toolCalls: [])])
        XCTAssertEqual(saved.map { userTexts($0.transcript) }, ["Hey"])

        let recorder = RecordingModel()
        let reopened = AgentChatModel(title: "Ask Mail", makeModel: { .success(recorder) }, store: store)
        reopened.attach(backend: FakeMailAgentBackend())
        XCTAssertEqual(userTexts(reopened.transcript), ["Hey"])
        XCTAssertFalse(reopened.transcript.isResponding)
        reopened.send("And then?")
        for _ in 0..<300 where userTexts(reopened.transcript).count < 2 || reopened.transcript.isResponding {
            try? await Task.sleep(for: .milliseconds(10))
        }
        let seen = await recorder.state.messages
        XCTAssertEqual(Array(seen.dropFirst()), [.user("Hey"), .assistant(text: "Hi", toolCalls: []), .user("And then?")])
    }

    /// "Archive those" after reopening: the IDs the earlier turn showed still count as known.
    func testAReopenedChatCanStillActOnTheMessagesItShowed() async {
        let store = AgentChatStore(directory: directory)
        store.save(SavedAgentChat(transcript: ParleyTranscript(), history: [.user("find slack")], knownIDs: ["m5"]), key: "global")
        let backend = FakeMailAgentBackend()
        backend.messages[MessageID("m5")] = MessageSummary(
            id: MessageID("m5"), threadID: nil, from: EmailAddress("a@example.com"),
            subject: "S", preview: "", smartCategory: .personal, labels: [], isSeen: false,
            mailboxPath: "INBOX", isDeleted: false, body: "b"
        )
        let model = AgentChatModel(title: "Ask Mail", makeModel: { .success(ArchiveModel(id: "m5")) }, store: store)
        model.extraTools = { MailAgentWriteTools.make(backend: $0) }
        model.attach(backend: backend)
        model.send("Archive those")
        for _ in 0..<300 where backend.performed.isEmpty { try? await Task.sleep(for: .milliseconds(10)) }
        XCTAssertEqual(backend.performed.map(\.1), ["m5"])
    }

    func testNewChatDeletesTheSavedChat() async {
        let store = AgentChatStore(directory: directory)
        let model = AgentChatModel(title: "Ask Mail", makeModel: { .success(StubModel(reply: "ok")) }, store: store)
        model.attach(backend: FakeMailAgentBackend())
        model.send("Hey")
        await waitUntilIdle(model)
        _ = await waitForSave(store, key: "global") { !$0.history.isEmpty }
        XCTAssertNotNil(store.load(key: "global"))
        model.newChat()
        XCTAssertNil(store.load(key: "global"))
        XCTAssertTrue(model.restoredKnownIDs.isEmpty)

        let reopened = AgentChatModel(title: "Ask Mail", makeModel: { .success(StubModel(reply: "ok")) }, store: store)
        reopened.attach(backend: FakeMailAgentBackend())
        XCTAssertTrue(reopened.transcript.items.isEmpty)
    }

    /// Each conversation keeps its own chat: going back shows it, without a divider.
    func testEachConversationKeepsItsOwnChat() async {
        let store = AgentChatStore(directory: directory)
        let model = AgentChatModel(title: "T", makeModel: { .success(StubModel(reply: "ok")) }, store: store, keepsGlobalChat: false)
        model.attach(backend: FakeMailAgentBackend())
        model.follow(AgentScope(key: "a", title: "A", messageIDs: ["m1"]))
        model.send("About A")
        await waitUntilIdle(model)
        _ = await waitForSave(store, key: AgentChatStore.key(for: "a")) { !$0.history.isEmpty }

        model.follow(AgentScope(key: "b", title: "B", messageIDs: ["m2"]))
        model.newChat()
        model.send("About B")
        await waitUntilIdle(model)
        _ = await waitForSave(store, key: AgentChatStore.key(for: "b")) { !$0.history.isEmpty }

        model.follow(AgentScope(key: "a", title: "A", messageIDs: ["m1"]))
        XCTAssertEqual(userTexts(model.transcript), ["About A"])
        XCTAssertFalse(model.transcript.items.contains { if case .scopeDivider = $0 { true } else { false } })
        model.follow(AgentScope(key: "b", title: "B", messageIDs: ["m2"]))
        XCTAssertEqual(userTexts(model.transcript), ["About B"])
    }

    /// The same conversation gaining a message updates the scope in place: nothing is reloaded.
    func testASameKeyUpdateDoesntReloadTheTranscript() async {
        let store = AgentChatStore(directory: directory)
        let model = AgentChatModel(title: "T", makeModel: { .success(StubModel(reply: "ok")) }, store: store, keepsGlobalChat: false)
        model.attach(backend: FakeMailAgentBackend())
        model.follow(AgentScope(key: "a", title: "A", messageIDs: ["m1"]))
        model.send("Hi")
        await waitUntilIdle(model)
        var other = ParleyTranscript()
        other.apply(.userMessage(id: "x", text: "Elsewhere"))
        store.save(SavedAgentChat(transcript: other, history: [], knownIDs: []), key: AgentChatStore.key(for: "a"))
        let before = model.transcript
        model.follow(AgentScope(key: "a", title: "A", messageIDs: ["m1", "m2"]))
        XCTAssertEqual(model.transcript, before)
    }

    /// The conversation chat never shows Ask Mail's own chat, and never writes over it.
    func testTheConversationChatLeavesTheGlobalChatAlone() async {
        let store = AgentChatStore(directory: directory)
        var global = ParleyTranscript()
        global.apply(.userMessage(id: "g", text: "Global question"))
        global.apply(.turnFinished)
        let saved = SavedAgentChat(transcript: global, history: [.user("Global question")], knownIDs: ["m1"])
        store.save(saved, key: "global")
        let model = AgentChatModel(title: "T", makeModel: { .success(StubModel(reply: "ok")) }, store: store, keepsGlobalChat: false)
        model.attach(backend: FakeMailAgentBackend())
        XCTAssertTrue(model.transcript.items.isEmpty)
        model.follow(AgentScope(key: "a", title: "A", messageIDs: ["m1"]))
        model.setScope(nil)
        model.send("Widened")
        await waitUntilIdle(model)
        XCTAssertEqual(store.load(key: "global"), saved)
    }

    /// A turn stopped by switching conversations isn't saved into the new conversation's file.
    func testAStoppedTurnIsntSavedUnderTheNextConversation() async {
        let store = AgentChatStore(directory: directory)
        let gate = GatedModel()
        let model = AgentChatModel(title: "T", makeModel: { .success(gate) }, store: store, keepsGlobalChat: false)
        model.attach(backend: FakeMailAgentBackend())
        model.follow(AgentScope(key: "a", title: "A", messageIDs: ["m1"]))
        model.send("Slow")
        for _ in 0..<300 where userTexts(model.transcript).isEmpty { try? await Task.sleep(for: .milliseconds(10)) }
        model.follow(AgentScope(key: "b", title: "B", messageIDs: ["m2"]))
        await gate.state.release()
        await model.settled()   // the stopped turn has ended, and any save it asked for is done
        XCTAssertNil(store.load(key: AgentChatStore.key(for: "b")))
    }

    /// Switching conversations never carries items across: B's chat and file have nothing of A.
    func testSwitchingConversationsCarriesNothingAcross() async {
        let store = AgentChatStore(directory: directory)
        let model = AgentChatModel(title: "T", makeModel: { .success(StubModel(reply: "ok")) }, store: store, keepsGlobalChat: false)
        model.attach(backend: FakeMailAgentBackend())
        model.follow(AgentScope(key: "a", title: "A", messageIDs: ["m1"]))
        model.send("About A")
        await waitUntilIdle(model)
        await model.settled()
        let savedA = store.load(key: AgentChatStore.key(for: "a"))
        XCTAssertNotNil(savedA)

        model.follow(AgentScope(key: "b", title: "B", messageIDs: ["m2"]))
        XCTAssertTrue(model.transcript.items.isEmpty)
        model.send("About B")
        await waitUntilIdle(model)
        await model.settled()
        XCTAssertEqual(userTexts(model.transcript), ["About B"])
        XCTAssertFalse(model.transcript.items.contains { if case .scopeDivider = $0 { true } else { false } })
        let savedB = store.load(key: AgentChatStore.key(for: "b"))
        XCTAssertEqual(savedB.map { userTexts($0.transcript) }, ["About B"])
        XCTAssertEqual(savedB?.history.first, .user("About B"))
        XCTAssertFalse(savedB?.history.contains(.user("About A")) ?? true)
        XCTAssertEqual(store.load(key: AgentChatStore.key(for: "a")), savedA)
    }

    /// Widening the conversation chat makes a temporary all-mail chat: it keeps the
    /// conversation's context, but saves nothing, and leaves the conversation's file alone.
    func testAWidenedConversationChatIsntSavedAndKeepsItsContext() async {
        let store = AgentChatStore(directory: directory)
        let backend = FakeMailAgentBackend()
        backend.messages[MessageID("m1")] = MessageSummary(
            id: MessageID("m1"), threadID: nil, from: EmailAddress("a@example.com"),
            subject: "S", preview: "", smartCategory: .personal, labels: [], isSeen: false,
            mailboxPath: "INBOX", isDeleted: false, body: "b"
        )
        let scripted = ScriptedModel([.reply("Hello"), .archive("m1")])
        let model = AgentChatModel(title: "T", makeModel: { .success(scripted) }, store: store, keepsGlobalChat: false)
        model.extraTools = { MailAgentWriteTools.make(backend: $0) }
        model.attach(backend: backend)
        model.follow(AgentScope(key: "a", title: "A", messageIDs: ["m1"]))
        model.send("Hi")
        await waitUntilIdle(model)
        await model.settled()
        let savedA = store.load(key: AgentChatStore.key(for: "a"))
        XCTAssertNotNil(savedA)

        model.setScope(nil)
        model.send("Archive those")
        for _ in 0..<300 where backend.performed.isEmpty { try? await Task.sleep(for: .milliseconds(10)) }
        await model.settled()
        XCTAssertEqual(backend.performed.map(\.1), ["m1"], "an ID known in A still works widened")
        let seen = await scripted.state.lastMessages
        XCTAssertTrue(seen.contains(.user("Hi")), "the widened chat keeps A's history")
        XCTAssertEqual(store.load(key: AgentChatStore.key(for: "a")), savedA)
        XCTAssertNil(store.load(key: "global"))

        model.newChat()
        XCTAssertEqual(store.load(key: AgentChatStore.key(for: "a")), savedA, "New chat while widened deletes nothing")

        model.follow(AgentScope(key: "a", title: "A", messageIDs: ["m1"]))
        XCTAssertEqual(userTexts(model.transcript), ["Hi"])
    }

    /// Retry carries on from the failed turn's conversation: what earlier turns found stays
    /// known, and the retried question isn't asked twice.
    func testRetryKeepsTheConversationsHistoryAndIDs() async {
        let store = AgentChatStore(directory: directory)
        store.save(SavedAgentChat(transcript: ParleyTranscript(), history: [.user("Earlier"), .assistant(text: "Sure", toolCalls: [])],
                                  knownIDs: ["m1"]), key: "global")
        let scripted = ScriptedModel([.introduce("m7"), .fail, .reply("Second try")])
        let model = AgentChatModel(title: "Ask Mail", makeModel: { .success(scripted) }, store: store)
        model.extraTools = { _ in [IntroducingTool()] }
        model.attach(backend: FakeMailAgentBackend())
        model.send("Find it")
        await waitUntilIdle(model)
        await model.settled()
        model.send("Now this")
        for _ in 0..<300 where !model.transcript.items.contains(where: { if case .error = $0 { true } else { false } }) {
            try? await Task.sleep(for: .milliseconds(10))
        }
        await model.settled()
        guard case let .error(error)? = model.transcript.items.last else { return XCTFail("no error card") }
        XCTAssertTrue(error.actions.contains { $0.id == "retry" })
        model.handle(errorAction: ParleyAction(id: "retry", title: "Retry"))
        for _ in 0..<300 where !model.transcript.items.contains(where: { if case let .assistant(_, text, false) = $0 { text == "Second try" } else { false } }) {
            try? await Task.sleep(for: .milliseconds(10))
        }
        await model.settled()
        let saved = store.load(key: "global")
        XCTAssertEqual(saved?.knownIDs.isSuperset(of: ["m1", "m7"]), true)
        XCTAssertEqual(saved?.history.filter { $0 == .user("Now this") }.count, 1)
        XCTAssertEqual(saved?.history.first, .user("Earlier"))
        XCTAssertEqual(saved?.history.last, .assistant(text: "Second try", toolCalls: []))
    }
}

extension AgentChatStoreTests {
    // MARK: - Tests never touch the real saved chats

    private var applicationSupport: String {
        FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask)[0].standardizedFileURL.path
    }

    func testASessionMadeWithoutAStoreSavesOutsideApplicationSupport() {
        let session = MailSession.make()
        XCTAssertFalse(session.agentChat.store.directory.standardizedFileURL.path.hasPrefix(applicationSupport),
                       session.agentChat.store.directory.path)
        XCTAssertFalse(session.conversationChat.store.directory.standardizedFileURL.path.hasPrefix(applicationSupport))
        XCTAssertFalse(AgentChatModel(title: "T").store.directory.standardizedFileURL.path.hasPrefix(applicationSupport))
    }

    func testTheDeviceStoreIsATemporaryOneWhileTesting() {
        XCTAssertFalse(AgentChatStore.default.directory.standardizedFileURL.path.hasPrefix(applicationSupport),
                       AgentChatStore.default.directory.path)
    }

    // MARK: - Removing an account forgets every saved chat

    func testRemoveAllDeletesEveryChat() {
        let store = AgentChatStore(directory: directory)
        store.save(SavedAgentChat(transcript: ParleyTranscript(), history: [.user("a")], knownIDs: []), key: "global")
        store.save(SavedAgentChat(transcript: ParleyTranscript(), history: [.user("b")], knownIDs: []), key: AgentChatStore.key(for: "k"))
        store.removeAll()
        XCTAssertNil(store.load(key: "global"))
        XCTAssertNil(store.load(key: AgentChatStore.key(for: "k")))
    }

    func testForgettingChatsClearsBothChatsAndTheirFiles() async {
        let store = AgentChatStore(directory: directory)
        var transcript = ParleyTranscript()
        transcript.apply(.userMessage(id: "u", text: "Old"))
        transcript.apply(.turnFinished)
        store.save(SavedAgentChat(transcript: transcript, history: [.user("Old")], knownIDs: ["m1"]), key: "global")
        store.save(SavedAgentChat(transcript: transcript, history: [.user("Old")], knownIDs: ["m1"]), key: AgentChatStore.key(for: "k"))
        let session = MailSession.make(makeAgentBackend: { _ in FakeMailAgentBackend() }, agentChatStore: store)
        session.attachAgentChat()
        session.conversationChat.follow(AgentScope(key: "k", title: "K", messageIDs: ["m1"]))
        XCTAssertFalse(session.agentChat.transcript.items.isEmpty)
        XCTAssertFalse(session.conversationChat.transcript.items.isEmpty)

        session.forgetAskMailChats()

        XCTAssertTrue(session.agentChat.transcript.items.isEmpty)
        XCTAssertTrue(session.conversationChat.transcript.items.isEmpty)
        XCTAssertNil(store.load(key: "global"))
        XCTAssertNil(store.load(key: AgentChatStore.key(for: "k")))
        XCTAssertTrue(session.agentChat.restoredKnownIDs.isEmpty)
    }

    func testOnlyARemovedAccountForgetsTheChats() {
        let a = Account(id: AccountID("a"), displayName: "A", email: EmailAddress("a@example.com"), imapHost: "i", smtpHost: "s")
        let b = Account(id: AccountID("b"), displayName: "B", email: EmailAddress("b@example.com"), imapHost: "i", smtpHost: "s")
        XCTAssertTrue(MailSession.removesAnAccount(from: [a, b], to: [a]))
        XCTAssertFalse(MailSession.removesAnAccount(from: [a], to: [a, b]))
        XCTAssertFalse(MailSession.removesAnAccount(from: [a], to: [a]))
    }
}

/// Records the messages it was asked with, then answers.
actor RecordedMessages {
    private(set) var messages: [AgentMessage] = []
    func record(_ messages: [AgentMessage]) { self.messages = messages }
}

struct RecordingModel: AgentModel {
    let state = RecordedMessages()
    var displayName: String { "Recording" }
    func respond(messages: [AgentMessage], tools: [AgentToolDescriptor], onText: @escaping @Sendable (String) async -> Void,
                 executeTool: @escaping @Sendable (AgentToolCall) async -> String) async throws -> [AgentMessage] {
        await state.record(messages)
        await onText("ok")
        return [.assistant(text: "ok", toolCalls: [])]
    }
}

enum ScriptedStep: Sendable {
    case reply(String)
    case archive(String)
    case introduce(String)
    case fail
}

actor ScriptState {
    private var steps: [ScriptedStep]
    private(set) var lastMessages: [AgentMessage] = []
    init(_ steps: [ScriptedStep]) { self.steps = steps }
    func next(_ messages: [AgentMessage]) -> ScriptedStep {
        lastMessages = messages
        return steps.isEmpty ? .reply("ok") : steps.removeFirst()
    }
}

/// Plays one step per turn, across every conversation the chat makes.
struct ScriptedModel: AgentModel {
    let state: ScriptState
    init(_ steps: [ScriptedStep]) { state = ScriptState(steps) }
    var displayName: String { "Scripted" }
    func respond(messages: [AgentMessage], tools: [AgentToolDescriptor], onText: @escaping @Sendable (String) async -> Void,
                 executeTool: @escaping @Sendable (AgentToolCall) async -> String) async throws -> [AgentMessage] {
        let call: AgentToolCall
        switch await state.next(messages) {
        case let .reply(text):
            await onText(text)
            return [.assistant(text: text, toolCalls: [])]
        case .fail:
            throw AIProviderError.guardrailViolation
        case let .archive(id):
            call = AgentToolCall(id: "c-archive", name: "archive", argumentsJSON: #"{"message_ids":[""# + id + #""]}"#)
        case let .introduce(id):
            call = AgentToolCall(id: "c-introduce", name: "introduce", argumentsJSON: #"{"id":""# + id + #""}"#)
        }
        let result = await executeTool(call)
        await onText("Done.")
        return [.assistant(text: "", toolCalls: [call]), .tool(callID: call.id, name: call.name, content: result),
                .assistant(text: "Done.", toolCalls: [])]
    }
}

/// Shows the model one message ID, as a search would.
struct IntroducingTool: AgentTool {
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: "introduce", title: "Finding", description: "Finds a message.",
                            parameters: ["type": "object", "properties": ["id": ["type": "string"]]])
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        let id = arguments.object?["id"]?.string ?? ""
        return AgentToolOutput(content: ["id": .string(id)], summary: "Found", introducedIDs: [id])
    }
}

/// Archives one message, then answers.
struct ArchiveModel: AgentModel {
    let id: String
    var displayName: String { "Archive" }
    func respond(messages: [AgentMessage], tools: [AgentToolDescriptor], onText: @escaping @Sendable (String) async -> Void,
                 executeTool: @escaping @Sendable (AgentToolCall) async -> String) async throws -> [AgentMessage] {
        let call = AgentToolCall(id: "c1", name: "archive", argumentsJSON: #"{"message_ids":[""# + id + #""]}"#)
        let result = await executeTool(call)
        await onText("Archived.")
        return [.assistant(text: "", toolCalls: [call]), .tool(callID: "c1", name: "archive", content: result), .assistant(text: "Archived.", toolCalls: [])]
    }
}

extension AgentChatStore {
    /// A store in a fresh temporary folder, removed when `testCase` ends, so no test reads or
    /// writes the real saved chats.
    static func temporary(for testCase: XCTestCase) -> AgentChatStore {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("AskMailChats-\(UUID().uuidString)")
        testCase.addTeardownBlock { try? FileManager.default.removeItem(at: directory) }
        return AgentChatStore(directory: directory)
    }
}
