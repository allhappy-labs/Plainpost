import Foundation
import PlainpostAI
import PlainpostCore

/// What one model request of a turn brought back.
struct AgentWireRound {
    var text: String
    var toolCalls: [AgentToolCall]
    /// The reply stopped at its token limit.
    var truncated: Bool
}

/// One user turn's conversation in a vendor's own wire format. It only ever grows during the
/// turn: each reply is appended as the vendor sent it, then the tool results, so a vendor that
/// binds reasoning to the transcript before it (Anthropic's preserved thinking) sees the same
/// prefix on every request of the turn.
protocol AgentWireTurn {
    /// Streams one request. With `toolsEnabled` false the tools stay declared (the transcript
    /// refers to them) but the model is asked for text; `closingPrompt` is added as the
    /// newest user text.
    mutating func request(
        toolsEnabled: Bool, closingPrompt: String?,
        onText: @escaping @Sendable (String) async -> Void
    ) async throws -> AgentWireRound

    /// Adds the results of the last round's calls, all in one message where the vendor
    /// groups them.
    mutating func appendToolResults(_ results: [(call: AgentToolCall, content: String)])
}

/// The tool-calling loop every remote Ask Mail model runs: stream a reply, run its tool
/// calls, send the results back, until the model answers or the turn runs out of rounds.
enum AgentToolLoop {
    /// What the last request of a turn that ran out of rounds adds, after the tool results.
    static let answerNowPrompt = "You have used every step this turn. Answer now from what you found so far, and say what you didn't get to."

    static func run<Turn: AgentWireTurn>(
        _ turn: inout Turn,
        vendor: RemoteAIVendor,
        maxRounds: Int,
        onText: @escaping @Sendable (String) async -> Void,
        executeTool: @escaping @Sendable (AgentToolCall) async -> String
    ) async throws -> [AgentMessage] {
        var added: [AgentMessage] = []
        for _ in 0..<maxRounds {
            try Task.checkCancellation()
            let round = try await turn.request(toolsEnabled: true, closingPrompt: nil, onText: onText)
            try Task.checkCancellation()
            added.append(.assistant(text: round.text, toolCalls: round.toolCalls))
            if round.toolCalls.isEmpty {
                // Empty right after a message that gave the answer with a last call (follow-ups)
                // ends the turn as answered.
                let previous = added.dropLast().last { if case .assistant = $0 { true } else { false } }
                let answered = if case let .assistant(text, _)? = previous { !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty } else { false }
                if round.text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty, !answered {
                    throw RemoteAIError(vendor, round.truncated ? .truncatedBeforeAnswer : .emptyResponse)
                }
                return added
            }
            var results: [(call: AgentToolCall, content: String)] = []
            for call in round.toolCalls {
                try Task.checkCancellation()
                let content = await executeTool(call)
                added.append(.tool(callID: call.id, name: call.name, content: content))
                results.append((call, content))
            }
            turn.appendToolResults(results)
        }
        // Out of rounds while still calling tools: one more request with tools switched off, so
        // the turn ends in an answer from what was found instead of in silence.
        let round = try await turn.request(toolsEnabled: false, closingPrompt: answerNowPrompt, onText: onText)
        try Task.checkCancellation()
        guard !round.text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
            throw RemoteAIError(vendor, round.truncated ? .truncatedBeforeAnswer : .emptyResponse)
        }
        added.append(.assistant(text: round.text, toolCalls: []))
        return added
    }

    /// Streams `request`'s reply line by line into `consume`. A non-2xx reply, an error the
    /// vendor sends, a dropped connection and a too-long chat come out as the errors Ask Mail
    /// shows.
    static func streamLines(
        _ request: URLRequest, vendor: RemoteAIVendor, session: URLSession,
        consume: (String) async throws -> Void
    ) async throws {
        do {
            let (bytes, response) = try await session.bytes(for: request)
            let status = (response as? HTTPURLResponse)?.statusCode ?? 0
            guard (200..<300).contains(status) else {
                var data = Data()
                for try await byte in bytes { data.append(byte); if data.count > 65_536 { break } }
                throw vendor.requestError(status: status, body: data)
            }
            for try await line in bytes.lines { try await consume(line) }
            try Task.checkCancellation()
        } catch let error as RemoteAIError {
            throw error.isContextOverflow ? AgentModelError.contextTooLong : error
        } catch {
            throw vendor.transportError(error)
        }
    }

    /// The text of every system message, for vendors that take the system prompt apart from
    /// the conversation.
    static func systemPrompt(_ messages: [AgentMessage]) -> String? {
        let parts = messages.compactMap { if case let .system(text) = $0 { text } else { nil } }
        return parts.isEmpty ? nil : parts.joined(separator: "\n\n")
    }

    /// A tool call's arguments as a JSON object; anything else is an empty object.
    static func argumentsObject(_ json: String) -> [String: Any] {
        (try? JSONSerialization.jsonObject(with: Data(json.utf8))) as? [String: Any] ?? [:]
    }
}

/// The Ask Mail models for the remote vendors.
public enum RemoteAgentModel {
    /// Model requests a turn may make before it must answer. Above Ask Mail's own cap on tool
    /// calls a turn, so that cap, which tells the model to answer, is the one that stops it.
    public static let defaultMaxRounds = 60
}
