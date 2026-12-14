import Foundation
import PlainpostAI
import PlainpostCore

/// Reads OpenRouter's server-sent events for one completion: text arrives as it streams;
/// tool calls arrive in fragments keyed by index and are reassembled at the end.
struct OpenRouterStreamParser {
    enum Event: Equatable { case text(String), done }

    private struct PartialCall { var id: String?; var name = ""; var arguments = "" }
    private var calls: [Int: PartialCall] = [:]
    private var text = ""
    private var finishReason: String?

    mutating func consume(line: String) throws -> [Event] {
        guard line.hasPrefix("data:") else { return [] }   // blank lines and ": comments"
        let payload = line.dropFirst(5).trimmingCharacters(in: .whitespaces)
        if payload == "[DONE]" { return [.done] }
        guard let data = payload.data(using: .utf8),
              let object = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any] else { return [] }
        if let error = object["error"] as? [String: Any] {
            throw RemoteAIError(.openRouter, .requestFailed(status: (error["code"] as? Int) ?? 502, message: error["message"] as? String ?? ""))
        }
        guard let choice = (object["choices"] as? [[String: Any]])?.first else { return [] }
        if let reason = choice["finish_reason"] as? String { finishReason = reason }
        guard let delta = choice["delta"] as? [String: Any] else { return [] }
        var events: [Event] = []
        if let content = delta["content"] as? String, !content.isEmpty {
            text += content
            events.append(.text(content))
        }
        for fragment in delta["tool_calls"] as? [[String: Any]] ?? [] {
            let index = fragment["index"] as? Int ?? 0
            var call = calls[index] ?? PartialCall()
            if let id = fragment["id"] as? String, !id.isEmpty { call.id = id }
            if let function = fragment["function"] as? [String: Any] {
                // Some providers repeat the whole name in later fragments: the first one names it.
                if call.name.isEmpty, let name = function["name"] as? String { call.name = name }
                if let arguments = function["arguments"] as? String { call.arguments += arguments }
            }
            calls[index] = call
        }
        return events
    }

    func finish() -> (toolCalls: [AgentToolCall], finishReason: String?, text: String) {
        let toolCalls = calls.keys.sorted().compactMap { index -> AgentToolCall? in
            guard let call = calls[index], !call.name.isEmpty else { return nil }
            return AgentToolCall(id: call.id ?? "call_\(index)", name: call.name,
                                 argumentsJSON: call.arguments.isEmpty ? "{}" : call.arguments)
        }
        return (toolCalls, finishReason, text)
    }
}
