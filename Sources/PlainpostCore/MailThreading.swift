import Foundation

/// The UI's list grouping over the core's thread IDs. The core computes every thread ID (Spec A
/// phase 5: the header rule and Gmail's threads for synced mail, P5-h1a/h1b; the Node mirror's, P5-h2).
/// A list group key is not a conversation key: that is the core's `cv1_` key of one message's
/// headers (conversation-key-v1, `MessageSummary.conversationKey` in core-api-v1), which state such
/// as pins and assignments hangs on. The group key follows the thread ID, which moves with regrouping.
public enum MailThreading {
    public static func normalizedSubject(_ subject: String) -> String {
        var result = subject.trimmingCharacters(in: .whitespacesAndNewlines)
        let prefixes = #"^(?:(?:re|fw|fwd)\s*(?:\[[0-9]+\])?\s*:\s*)+"#
        result = result.replacingOccurrences(of: prefixes, with: "", options: [.regularExpression, .caseInsensitive])
        return result.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
    }

    public static func listGroupKey(for message: MessageSummary) -> String {
        listGroupKey(threadID: message.threadID?.rawValue, messageID: message.id.rawValue, subject: message.subject)
    }

    /// `listGroupKey(for:)` from a stored message's thread ID, ID and subject (the change log's
    /// rethreaded moves name a message's old and new thread IDs).
    public static func listGroupKey(threadID: String?, messageID: String, subject: String) -> String {
        guard let threadID else {
            return "message_\(messageID)"
        }
        // Builds before RFC header threading assigned one ID per IMAP UID. Keep
        // those cached conversations together until the core's existing-rows pass
        // gives them header IDs.
        if threadID.hasPrefix("thr_uid_") {
            return "legacy_subject_\(normalizedSubject(subject))"
        }
        return threadID
    }
}
