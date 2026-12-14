import Foundation
import PlainpostAgent

/// suggest_followups: after its answer, the model offers up to three next prompts, written as
/// the user would say them. The tool changes nothing and shows no step; the chat shows the
/// prompts as chips once the turn has finished. The rules are checked here, not left to the
/// prompt.
enum MailAgentFollowUps {
    static let toolName = "suggest_followups"
    static let maxCount = 3
    static let lengthRange = 3...48

    /// At most `maxCount` prompts, each trimmed, 3 to 48 characters, on one line, phrased as the
    /// and neither a duplicate nor the user's own last message again.
    static func validated(_ prompts: [String], lastUserMessage: String?) -> [String] {
        let asked = lastUserMessage.map(normalized)
        var seen: Set<String> = []
        var kept: [String] = []
        for prompt in prompts {
            let trimmed = prompt.trimmingCharacters(in: .whitespacesAndNewlines)
            guard lengthRange.contains(trimmed.count), !trimmed.contains(where: \.isNewline) else { continue }
            let key = normalized(trimmed)
            guard !key.isEmpty, key != asked, seen.insert(key).inserted else { continue }
            kept.append(trimmed)
            if kept.count == maxCount { break }
        }
        return kept
    }

    /// Lowercased letters and digits, words one space apart, apostrophes dropped, so
    /// "What’s unread, today?" and "what's unread today" are the same prompt.
    static func normalized(_ text: String) -> String {
        var result = ""
        for scalar in text.lowercased().unicodeScalars {
            if scalar == "'" || scalar == "\u{2019}" { continue }
            result.unicodeScalars.append(CharacterSet.alphanumerics.contains(scalar) ? scalar : " ")
        }
        return result.split(separator: " ").joined(separator: " ")
    }

    /// The tool, handing each call's valid prompts to `receive`; the chat keeps the last.
    static func tool(receive: @escaping @Sendable ([String]) async -> Void) -> any AgentTool {
        SuggestFollowUps(receive: receive)
    }

    static let descriptor = AgentToolDescriptor(
        name: toolName, title: "Suggesting follow-ups", systemImage: "arrow.turn.down.right",
        description: """
        Offer the user up to three short follow-up prompts, shown as buttons under your answer. \
        Write each as the user would say it, 3 to 48 characters. Call it once, in the same message as your answer's text. It changes nothing.
        """,
        parameters: [
            "type": "object",
            "properties": [
                "prompts": ["type": "array", "items": ["type": "string"],
                            "description": "1 to 3 prompts, e.g. \"Archive these\""],
            ],
            "required": ["prompts"],
        ],
        showsStep: false
    )
}

private struct SuggestFollowUps: AgentTool {
    let receive: @Sendable ([String]) async -> Void
    var descriptor: AgentToolDescriptor { MailAgentFollowUps.descriptor }

    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        guard let list = arguments["prompts"]?.array else {
            // The last call wins, even a bad one: no chips rather than an earlier call's.
            await receive([])
            throw AgentToolError.invalidArguments("prompts must be a list of 1 to 3 short strings.")
        }
        let prompts = MailAgentFollowUps.validated(list.compactMap(\.string), lastUserMessage: nil)
        await receive(prompts)
        return AgentToolOutput(
            content: ["shown": .number(Double(prompts.count)),
                      "note": "Shown under your answer. Don't repeat them in text; end your turn."],
            summary: "\(prompts.count) shown"
        )
    }
}
