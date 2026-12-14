import Foundation
import PlainpostCore

/// The Auto Draft prompt and its answer: 2–3 alternative replies in the user's voice, built on the
/// same conversation, style and profile as Draft Reply.
public enum AutoDraftPrompt {
    public static let schema = AIStructuredSchema.object(name: "AutoDraft", description: "Alternative replies to one email.", properties: [
        .init(name: "replies", schema: .array(.object(name: "Reply", description: nil, properties: [
            .init(name: "label", schema: .string(description: "What this reply does, at most 4 words, such as \"Say yes\".", choices: nil), isOptional: false),
            .init(name: "body", schema: .string(description: "The whole reply, ready to send.", choices: nil), isOptional: false),
        ]), description: "2 or 3 replies that answer differently.", maxCount: 3), isOptional: false),
    ])

    public static func prompt(
        conversation: [MessageSummary], answering: MessageID, style: String?, profile: WriterProfile?,
        maxContextTokens: Int, timeZone: TimeZone
    ) -> String {
        ReplyPromptBuilder.prompt(
            tone: .neutral, instructions: "", writingStyle: style, profile: profile,
            conversation: conversation, answering: answering,
            maxContextTokens: maxContextTokens, timeZone: timeZone,
            answer: .other(
                "Write 2 or 3 alternative replies that answer differently, such as saying yes or saying no. "
                    + "Give each a label of at most 4 words, and put the whole reply in its body, without a subject line or commentary."
            )
        )
    }

    private struct Payload: Decodable {
        var replies: [AutoDraftReply]
    }

    /// Structure only: the JSON decodes, 2–3 replies, nothing empty. The text stays as written.
    public static func decode(_ json: Data) throws -> [AutoDraftReply] {
        guard let payload = try? JSONDecoder().decode(Payload.self, from: json),
              (2...3).contains(payload.replies.count),
              payload.replies.allSatisfy({ !isBlank($0.label) && !isBlank($0.body) }) else {
            throw PlainpostError.validationFailed("The AI's reply wasn't usable.")
        }
        return payload.replies
    }

    private static func isBlank(_ text: String) -> Bool {
        text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
    }
}
