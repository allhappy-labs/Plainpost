#if DEBUG
import Foundation
import PlainpostAgent

/// The agent the iOS UI tests talk to, in DEBUG builds launched with
/// `PLAINPOST_UI_TEST_AGENT=scripted`: it searches mail for the question, lists what it found,
/// answers in one line and offers two follow-ups; a question starting "Draft" saves a draft. It needs no model and no network, so a
/// simulator test can reach the chat's message rows and chips.
struct UITestAgentModel: AgentModel {
    static let environmentKey = "PLAINPOST_UI_TEST_AGENT"
    static let followUps = ["Show more like this", "Summarize the first one"]

    static func fromEnvironment(_ environment: [String: String] = ProcessInfo.processInfo.environment) -> UITestAgentModel? {
        environment[environmentKey] == "scripted" ? UITestAgentModel() : nil
    }

    var displayName: String { "UI test agent" }
    var identity: String { "ui-test-agent" }

    func respond(messages: [AgentMessage], tools: [AgentToolDescriptor], onText: @escaping @Sendable (String) async -> Void,
                 executeTool: @escaping @Sendable (AgentToolCall) async -> String) async throws -> [AgentMessage] {
        let question = messages.reversed().compactMap { if case let .user(text) = $0 { text } else { nil } }.first ?? ""
        // "Draft …": saves a draft, so the chat shows its draft block.
        if question.lowercased().hasPrefix("draft") {
            let draft = await Self.call("create_draft", [
                "to": .string("maria@example.com"), "subject": .string("Lunch on Friday"),
                "body": .string("Hi Maria,\n\nAre you free for lunch on Friday?\n\nSam"),
            ], executeTool)
            await onText("Here's a draft.")
            return draft.messages + [.assistant(text: "Here's a draft.", toolCalls: [])]
        }
        let search = await Self.call("search_mail", ["query": .string(question), "limit": 5], executeTool)
        var added = search.messages
        let ids = ((try? AgentJSON.parse(search.result))?["results"]?.array ?? []).compactMap { $0["message_id"]?.string }
        if !ids.isEmpty {
            added += await Self.call("show_messages", ["message_ids": .array(ids.map(AgentJSON.string)), "title": "Found"],
                                     executeTool).messages
        }
        let reply = ids.isEmpty ? "Nothing matched." : "Here's what I found."
        await onText(reply)
        added.append(.assistant(text: reply, toolCalls: []))
        added += await Self.call(MailAgentFollowUps.toolName, ["prompts": .array(Self.followUps.map(AgentJSON.string))],
                                 executeTool).messages
        return added
    }

    private static func call(_ name: String, _ arguments: AgentJSON,
                             _ executeTool: @Sendable (AgentToolCall) async -> String) async -> (messages: [AgentMessage], result: String) {
        let call = AgentToolCall(id: "ui-\(name)-\(UUID().uuidString.prefix(6))", name: name, argumentsJSON: arguments.compactString)
        let result = await executeTool(call)
        return ([.assistant(text: "", toolCalls: [call]), .tool(callID: call.id, name: name, content: result)], result)
    }
}
#endif
