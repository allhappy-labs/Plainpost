import Parley
import ParleyCore
import PlainpostAI
import PlainpostAgent
import PlainpostCore
@testable import PlainpostUI
import XCTest

/// Answers `reply`, then calls suggest_followups once per list, in order.
struct FollowUpModel: AgentModel {
    let reply: String
    let calls: [[String]]
    init(reply: String = "Here they are.", _ calls: [String]...) { self.reply = reply; self.calls = calls }
    var displayName: String { "Follow-ups" }
    func respond(messages: [AgentMessage], tools: [AgentToolDescriptor], onText: @escaping @Sendable (String) async -> Void,
                 executeTool: @escaping @Sendable (AgentToolCall) async -> String) async throws -> [AgentMessage] {
        await onText(reply)
        var added: [AgentMessage] = [.assistant(text: reply, toolCalls: [])]
        for (index, prompts) in calls.enumerated() {
            let call = AgentToolCall(id: "f\(index)", name: "suggest_followups",
                                     argumentsJSON: AgentJSON.object(["prompts": .array(prompts.map(AgentJSON.string))]).compactString)
            added += [.assistant(text: "", toolCalls: [call]), .tool(callID: call.id, name: call.name, content: await executeTool(call))]
        }
        return added
    }
}

@MainActor
final class AgentChatFollowUpTests: XCTestCase {
    /// Waits for a turn to start and finish, its save, and the last coalesced text.
    private func idle(_ model: AgentChatModel) async {
        for _ in 0..<500 where model.transcript.isResponding || model.transcript.items.isEmpty {
            try? await Task.sleep(for: .milliseconds(10))
        }
        await model.settled()
        try? await Task.sleep(for: .milliseconds(60))
    }

    private func chat(_ makeModel: @escaping @MainActor () -> Result<any AgentModel, AgentSetupProblem>,
                      store: AgentChatStore? = nil) -> AgentChatModel {
        let model = AgentChatModel(title: "Ask Mail", makeModel: makeModel, store: store ?? .temporary(for: self))
        model.attach(backend: FakeMailAgentBackend())
        return model
    }

    func testFollowUpsShowUnderTheAnswer() async {
        let model = chat { .success(FollowUpModel(["Archive these", "Summarize the first"])) }
        model.send("What's unread?")
        await idle(model)
        XCTAssertEqual(model.suggestions.map(\.title), ["Archive these", "Summarize the first"])
        XCTAssertEqual(model.suggestions.map(\.id), ["followup:0", "followup:1"])
        XCTAssertFalse(model.transcript.items.contains { if case .tool = $0 { true } else { false } },
                       "suggest_followups shows no step row")
    }

    func testTheLastCallInATurnWins() async {
        let model = chat { .success(FollowUpModel(["Reply to Anna"], ["Archive these"])) }
        model.send("What's unread?")
        await idle(model)
        XCTAssertEqual(model.suggestions.map(\.title), ["Archive these"])
    }

    /// The chat hands the user's own question to the validator, so a prompt that only repeats it is dropped.
    func testAPromptThatRepeatsTheQuestionIsDropped() async {
        let model = chat { .success(FollowUpModel(["What's unread", "Archive these"])) }
        model.send("What's unread?")
        await idle(model)
        XCTAssertEqual(model.suggestions.map(\.title), ["Archive these"])
    }

    func testNoChipsWhileTheNextAnswerIsComing() async {
        let gate = GatedModel()
        var current: Result<any AgentModel, AgentSetupProblem> = .success(FollowUpModel(["Archive these"]))
        let model = chat { current }
        model.send("What's unread?")
        await idle(model)
        XCTAssertEqual(model.suggestions.map(\.title), ["Archive these"])
        current = .success(gate)
        model.send("Archive these")
        XCTAssertEqual(model.suggestions, [], "gone as soon as the next question is sent")
        for _ in 0..<300 where !model.transcript.isResponding { try? await Task.sleep(for: .milliseconds(10)) }
        XCTAssertEqual(model.suggestions, [])
        await gate.state.release()
        await idle(model)
    }

    func testAnAnswerWithoutFollowUpsClearsTheOldOnes() async {
        var current: Result<any AgentModel, AgentSetupProblem> = .success(FollowUpModel(["Archive these"]))
        let model = chat { current }
        model.send("What's unread?")
        await idle(model)
        current = .success(StubModel(reply: "Done."))
        model.send("Thanks")
        await idle(model)
        XCTAssertEqual(model.suggestions, [])
    }

    func testInvalidPromptsShowNoChips() async {
        let model = chat { .success(FollowUpModel(["ok", "What’s unread", "Two\nlines"])) }
        model.send("What's unread?")
        await idle(model)
        XCTAssertEqual(model.suggestions, [])
    }

    func testAFailedTurnShowsNoChips() async {
        var current: Result<any AgentModel, AgentSetupProblem> = .success(FollowUpModel(["Archive these"]))
        let model = chat { current }
        model.send("What's unread?")
        await idle(model)
        current = .success(FailingModel())
        model.send("Archive these")
        for _ in 0..<300 where !model.transcript.items.contains(where: { if case .error = $0 { true } else { false } }) {
            try? await Task.sleep(for: .milliseconds(10))
        }
        await model.settled()
        XCTAssertEqual(model.suggestions, [])
    }

    /// A follow-up is a pre-typed message: "Translate to English" under an answer is sent as
    /// text, even in a conversation chat whose own Translate starter translates in place.
    func testAFollowUpSendsItsTextAsWritten() async throws {
        var translatedInPlace = false
        let model = AgentChatModel(title: "This conversation", makeModel: { .success(FollowUpModel(["Translate to English"])) },
                                   store: .temporary(for: self), keepsGlobalChat: false)
        model.translateConversation = { translatedInPlace = true; return true }
        model.attach(backend: FakeMailAgentBackend())
        model.setScope(AgentScope(key: "thr_1", title: "Venue deposit", messageIDs: ["m1"]))
        model.send("Summarize this conversation.")
        await idle(model)
        let chip = try XCTUnwrap(model.suggestions.first)
        XCTAssertEqual(chip.id, "followup:0")
        model.select(chip)
        await idle(model)
        XCTAssertFalse(translatedInPlace)
        let questions = model.transcript.items.compactMap { if case let .user(_, text) = $0 { text } else { nil } }
        XCTAssertEqual(questions.last, "Translate to English")
    }

    func testNewChatClearsTheFollowUps() async {
        let model = chat { .success(FollowUpModel(["Archive these"])) }
        model.send("What's unread?")
        await idle(model)
        model.newChat()
        XCTAssertEqual(model.followUps, [])
        XCTAssertEqual(model.suggestions.map(\.id), ["unread", "reply", "week"], "the starters again")
    }

    func testFollowUpsComeBackWithTheReopenedChat() async {
        let store = AgentChatStore.temporary(for: self)
        let first = chat({ .success(FollowUpModel(["Archive these", "Reply to Anna"])) }, store: store)
        first.send("What's unread?")
        await idle(first)
        for _ in 0..<300 where store.load(key: "global")?.followUps.isEmpty ?? true {
            try? await Task.sleep(for: .milliseconds(10))
        }
        XCTAssertEqual(store.load(key: "global")?.followUps, ["Archive these", "Reply to Anna"])
        let reopened = chat({ .success(StubModel(reply: "ok")) }, store: store)
        XCTAssertEqual(reopened.suggestions.map(\.title), ["Archive these", "Reply to Anna"])
    }

    func testAChatSavedBeforeFollowUpsStillOpens() throws {
        let store = AgentChatStore.temporary(for: self)
        try FileManager.default.createDirectory(at: store.directory, withIntermediateDirectories: true)
        let old = #"{"transcript":{"items":[],"isResponding":false},"history":[],"knownIDs":["m1"]}"#
        try Data(old.utf8).write(to: store.directory.appendingPathComponent("global.json"))
        let loaded = try XCTUnwrap(store.load(key: "global"))
        XCTAssertEqual(loaded.followUps, [])
    }
}
