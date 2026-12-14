@testable import PlainpostAgent
import PlainpostAI
import PlainpostCore
import XCTest

/// Hits the real OpenRouter API with whatever key and model are in the Keychain. Off by
/// default: run with `PLAINPOST_OPENROUTER_LIVE=1 swift test --filter OpenRouterLiveTests`.
/// Never prints the key.
final class OpenRouterLiveTests: XCTestCase {
    private func liveConfiguration() throws -> RemoteAIConfiguration {
        guard ProcessInfo.processInfo.environment["PLAINPOST_OPENROUTER_LIVE"] == "1" else {
            throw XCTSkip("set PLAINPOST_OPENROUTER_LIVE=1 to run this against the real OpenRouter API")
        }
        guard let configuration = KeychainRemoteAIConfigurationStore.shared(for: .openRouter).load(), configuration.isComplete else {
            throw XCTSkip("no OpenRouter configuration readable from the test process")
        }
        return configuration
    }

    func testAGreetingGetsANonEmptyReply() async throws {
        let configuration = try liveConfiguration()
        let model = OpenRouterChatModel(configuration: configuration, checksToolSupport: false)
        let collected = LiveTextCollector()
        let added = try await model.respond(
            messages: [.user("Hey")], tools: [],
            onText: { await collected.add($0) },
            executeTool: { _ in XCTFail("no tools offered"); return "" }
        )
        let text = await collected.text
        XCTAssertFalse(text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty, "expected a non-empty reply")
        XCTAssertTrue(added.contains { if case let .assistant(replyText, _) = $0 { !replyText.isEmpty } else { false } })
    }

    func testListAccountsCallsTheToolAndMentionsTheEmail() async throws {
        let configuration = try liveConfiguration()
        let model = OpenRouterChatModel(configuration: configuration, checksToolSupport: false)
        let tool = AgentToolDescriptor(
            name: "list_accounts", title: "Listing accounts",
            description: "The user's configured mail accounts.",
            parameters: ["type": "object", "properties": [:]]
        )
        let toolWasCalled = LiveFlag()
        let added = try await model.respond(
            messages: [.user("List my accounts")], tools: [tool],
            onText: { _ in },
            executeTool: { call in
                guard call.name == "list_accounts" else { return "" }
                await toolWasCalled.set()
                return #"[{"account_id":"a1","email":"me@example.com"}]"#
            }
        )
        let wasCalled = await toolWasCalled.value
        XCTAssertTrue(wasCalled, "expected list_accounts to be called")
        let finalText = added.reversed().compactMap { message -> String? in
            if case let .assistant(text, calls) = message, calls.isEmpty { return text }
            return nil
        }.first ?? ""
        XCTAssertTrue(finalText.contains("me@example.com"), "expected the reply to mention the account's email")
    }
}

private actor LiveTextCollector {
    private(set) var text = ""
    func add(_ chunk: String) { text += chunk }
}

private actor LiveFlag {
    private(set) var value = false
    func set() { value = true }
}
