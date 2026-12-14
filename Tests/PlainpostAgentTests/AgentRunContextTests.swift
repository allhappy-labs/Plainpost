import Foundation
import PlainpostAI
@testable import PlainpostAgent
import PlainpostCore
import XCTest

/// Keeps what `ModelCallContext.current` held while each turn's model request ran.
private actor ContextProbe {
    private(set) var contexts: [ModelCallContext] = []
    func add(_ context: ModelCallContext) { contexts.append(context) }
}

private struct ProbeModel: AgentModel {
    let probe: ContextProbe
    var displayName: String { "Probe" }

    func respond(messages: [AgentMessage], tools: [AgentToolDescriptor],
                 onText: @escaping @Sendable (String) async -> Void,
                 executeTool: @escaping @Sendable (AgentToolCall) async -> String) async throws -> [AgentMessage] {
        await probe.add(ModelCallContext.current)
        await onText("Done")
        return [.assistant(text: "Done", toolCalls: [])]
    }
}

/// Each Ask Mail turn is one agent run: the model requests it makes record its run ID and account.
final class AgentRunContextTests: XCTestCase {
    private let account = AccountID("acct-1")

    private func send(_ conversation: AgentConversation) async {
        await conversation.send("Find invoices", emit: { _ in }, confirm: { _ in true })
    }

    func testEachTurnRunsUnderItsOwnRunIDAndTheChatsAccount() async {
        let probe = ContextProbe()
        let conversation = AgentConversation(model: ProbeModel(probe: probe), tools: [], systemPrompt: "S", scope: nil,
                                             accountScope: { _ in AccountID("acct-1") })

        await send(conversation)
        await send(conversation)

        let contexts = await probe.contexts
        XCTAssertEqual(contexts.count, 2)
        XCTAssertEqual(contexts.map(\.accountID), [account, account])
        let runs = contexts.compactMap(\.runID)
        XCTAssertEqual(runs.count, 2)
        XCTAssertEqual(Set(runs).count, 2, "a new run per turn")
        XCTAssertTrue(runs.allSatisfy { $0.hasPrefix("run-") })
    }

    func testTheAccountFollowsTheScopeAtTheTimeOfTheTurn() async {
        let probe = ContextProbe()
        let scope = AgentScope(key: "k", title: "T", messageIDs: ["m1"])
        let conversation = AgentConversation(model: ProbeModel(probe: probe), tools: [], systemPrompt: "S", scope: nil,
                                             accountScope: { $0 == nil ? nil : AccountID("acct-1") })

        await send(conversation)
        await conversation.updateScope(scope)
        await send(conversation)

        let contexts = await probe.contexts
        XCTAssertEqual(contexts.map(\.accountID), [nil, account])
    }

    func testWithoutAnAccountScopeOnlyTheRunIsKnown() async {
        let probe = ContextProbe()
        let conversation = AgentConversation(model: ProbeModel(probe: probe), tools: [], systemPrompt: "S", scope: nil)

        await send(conversation)

        let contexts = await probe.contexts
        XCTAssertNil(contexts.first?.accountID)
        XCTAssertNotNil(contexts.first?.runID)
    }

    func testTheContextEndsWithTheTurn() async {
        let conversation = AgentConversation(model: ProbeModel(probe: ContextProbe()), tools: [], systemPrompt: "S", scope: nil)

        await send(conversation)

        XCTAssertNil(ModelCallContext.current.runID)
    }
}
