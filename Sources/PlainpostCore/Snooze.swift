import Foundation

/// How a reminder treats a reply. `standard` and `ifNoReply` both end on a reply;
/// `regardless` still returns at its time.
public enum ReminderMode: String, Codable, Sendable {
    case standard
    case ifNoReply = "if_no_reply"
    case regardless
}

/// The snooze_return job payload. Subject and sender are display data for the Snoozed
/// mailbox. `manual` marks Remove Reminder, which returns the conversation without a push.
public struct SnoozePayload: Codable, Equatable, Sendable {
    public let messageID: String
    public let subject: String
    public let sender: String
    public let manual: Bool
    public let mode: ReminderMode
    /// The conversation, as written when it was scheduled: it holds when the reminded message
    /// isn't in this device's store (after a relaunch, in a rebuilt mirror). Only clients read it.
    public let conversationKey: String?

    enum CodingKeys: String, CodingKey { case messageID = "message_id", subject, sender, manual, mode, conversationKey = "conversation_key" }

    public init(messageID: String, subject: String, sender: String, manual: Bool, mode: ReminderMode = .standard, conversationKey: String? = nil) {
        self.conversationKey = conversationKey
        self.messageID = messageID
        self.subject = subject
        self.sender = sender
        self.manual = manual
        self.mode = mode
    }

    /// Reads a payload the way the Sync Node runs it (`decodeReturnPayload`, pinned by
    /// `Protocol/snooze-v1/fixtures/payload-v1.json`): `message_id` is required (1–512 UTF-8 bytes,
    /// no NUL); a missing or null subject, sender or manual is empty or false; a missing, null or
    /// empty mode is standard; an unknown mode is refused.
    public init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        messageID = try container.decode(String.self, forKey: .messageID)
        guard !messageID.isEmpty, messageID.utf8.count <= Self.maximumMessageIDBytes, !messageID.contains("\u{0}") else {
            throw DecodingError.dataCorruptedError(forKey: .messageID, in: container, debugDescription: "not a Node message ID")
        }
        subject = try container.decodeIfPresent(String.self, forKey: .subject) ?? ""
        sender = try container.decodeIfPresent(String.self, forKey: .sender) ?? ""
        manual = try container.decodeIfPresent(Bool.self, forKey: .manual) ?? false
        let wireMode = try container.decodeIfPresent(String.self, forKey: .mode) ?? ""
        guard let mode = wireMode.isEmpty ? .standard : ReminderMode(rawValue: wireMode) else {
            throw DecodingError.dataCorruptedError(forKey: .mode, in: container, debugDescription: "unknown reminder mode \(wireMode)")
        }
        self.mode = mode
        conversationKey = try container.decodeIfPresent(String.self, forKey: .conversationKey)
    }

    /// The Node's bound on a message ID, in UTF-8 bytes.
    static let maximumMessageIDBytes = 512
}

/// The provider folder the Sync Node keeps snoozed mail in. The Snoozed mailbox replaces it,
/// so folder lists hide it. The Node names it `Plainpost` + the server's delimiter + `Snoozed`,
/// or puts it under INBOX (in the server's own spelling) on servers that allow folders only
/// there, and `Plainpost-Snoozed` on a server with no delimiter.
///
/// Clients aren't told the folder's path or the server's delimiter, so hiding is cautious:
/// only the `/` or `.` delimiter seen in the account's other folder paths is matched, nothing
/// when neither (or both) is seen, and `Plainpost-Snoozed` is never hidden. A user's own
/// lookalike stays visible, and so does the `Plainpost` parent.
///
/// Apply this only to Node-backed accounts where snooze isn't definitely hidden
/// (`SyncNodeFeatureGating.isDefinitelyHidden(.snooze, for:)` false). A Direct account's
/// folder of that name is the user's own.
public enum SnoozeFolder {
    /// The Node's folder on a server whose hierarchy delimiter is `delimiter`.
    public static func isSnoozeFolder(_ path: String, delimiter: Character) -> Bool {
        let leaf = "Plainpost\(delimiter)Snoozed"
        if path == leaf { return true }
        return path.count == 6 + leaf.count && path.prefix(5).uppercased() == "INBOX"
            && path.dropFirst(5).first == delimiter && path.hasSuffix(leaf)
    }

    /// The account's hierarchy delimiter, as its other folder paths show it: `/` or `.` when
    /// exactly one of them appears in a folder that isn't the snooze folder or its parent.
    public static func delimiter(seenIn paths: [String]) -> Character? {
        var seen = Set<Character>()
        for path in paths {
            for delimiter in candidates where path.contains(delimiter) {
                // The Node's own folder and its Plainpost parent prove nothing.
                if isSnoozeFolder(path, delimiter: delimiter) || isSnoozeFolder(path + "\(delimiter)Snoozed", delimiter: delimiter) {
                    continue
                }
                seen.insert(delimiter)
            }
        }
        return seen.count == 1 ? seen.first : nil
    }

    private static let candidates: [Character] = ["/", "."]
}
