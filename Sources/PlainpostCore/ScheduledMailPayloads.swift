import Foundation

/// The scheduled_send job payload. `to` and `subject` are display data for the Scheduled
/// mailbox on every device; the Node sends the draft it holds, not these.
public struct ScheduledSendPayload: Codable, Equatable, Sendable {
    public let draftID: String
    public let to: [String]
    public let subject: String
    /// An ordinary Send handed to the Sync Node for its 5-second Undo window (so it goes out
    /// even if the app closes), not a Send Later. The Node leaves out its on-time "sent" push.
    /// Written only when true, so a Send Later payload's bytes are unchanged.
    public let undoSend: Bool
    /// The content this device saved: the SHA-256 of its save's RFC 5322 bytes (base64url,
    /// unpadded). The Node sends only that content, never another device's later save ("It
    /// was changed on another device"); its own revision moves don't count. Written only
    /// when known.
    public let draftDigest: String?
    /// The Node revision this device's save leaves the draft at once filed (expected + 2):
    /// lets the Node wait for a save still on its way instead of calling it a change.
    public let draftRevision: String?

    enum CodingKeys: String, CodingKey {
        case draftID = "draft_id", to, subject, undoSend = "undo_send", draftDigest = "draft_digest", draftRevision = "draft_revision"
    }

    public init(draftID: String, to: [String], subject: String, undoSend: Bool = false, pin: NodeDraftPin? = nil) {
        self.draftID = draftID
        self.to = to
        self.subject = subject
        self.undoSend = undoSend
        self.draftDigest = pin?.digest
        self.draftRevision = pin?.revision
    }

    /// To and Cc, never Bcc.
    public init(draft: Draft, undoSend: Bool = false, pin: NodeDraftPin? = nil) {
        self.init(draftID: draft.id.rawValue, to: (draft.to + draft.cc).map(\.rawValue), subject: draft.subject,
                  undoSend: undoSend, pin: pin)
    }

    public init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        draftID = try container.decode(String.self, forKey: .draftID)
        // Display data only: the Node takes a payload without it (scheduled-mail-v1), so the
        // Scheduled mailbox lists such a job too, as having no recipients and no subject.
        to = try container.decodeIfPresent([String].self, forKey: .to) ?? []
        subject = try container.decodeIfPresent(String.self, forKey: .subject) ?? ""
        undoSend = try container.decodeIfPresent(Bool.self, forKey: .undoSend) ?? false
        draftDigest = try container.decodeIfPresent(String.self, forKey: .draftDigest)
        draftRevision = try container.decodeIfPresent(String.self, forKey: .draftRevision)
    }

    public func encode(to encoder: Encoder) throws {
        var container = encoder.container(keyedBy: CodingKeys.self)
        try container.encode(draftID, forKey: .draftID)
        try container.encode(to, forKey: .to)
        try container.encode(subject, forKey: .subject)
        if undoSend { try container.encode(true, forKey: .undoSend) }
        try container.encodeIfPresent(draftDigest, forKey: .draftDigest)
        try container.encodeIfPresent(draftRevision, forKey: .draftRevision)
    }
}

/// What a scheduled send pins after this device's save to the Sync Node: the content saved
/// (`digest`, SHA-256 of the RFC 5322 bytes, base64url unpadded) and the revision the save
/// leaves the draft at once filed (`revision`, expected + 2).
public struct NodeDraftPin: Codable, Equatable, Sendable {
    public let revision: String
    public let digest: String

    public init(revision: String, digest: String) {
        self.revision = revision
        self.digest = digest
    }
}

/// The follow_up job payload. `sent` is true when the message already went out. `due` is
/// set by the Node on the parked job that lists a due follow-up in Follow-ups; clients send
/// false (Remind Again clears it).
public struct FollowUpPayload: Codable, Equatable, Sendable {
    public let followUpID: String
    public let draftID: String
    public let alerts: Bool
    public let sent: Bool
    public let to: [String]
    public let subject: String
    public let due: Bool
    /// The address the message goes from, for a follow-up this device watches (a Direct account's, CR-12): the
    /// core tells a reply from the sender's own later mail by it. Never in the Node's payload (not encoded).
    public var from: String? = nil

    enum CodingKeys: String, CodingKey {
        case followUpID = "follow_up_id", draftID = "draft_id", alerts, sent, to, subject, due
    }

    public init(followUpID: String, draftID: String, alerts: Bool, sent: Bool, to: [String], subject: String, due: Bool = false,
                from: String? = nil) {
        self.followUpID = followUpID
        self.draftID = draftID
        self.alerts = alerts
        self.sent = sent
        self.to = to
        self.subject = subject
        self.due = due
        self.from = from
    }

    public init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        followUpID = try container.decode(String.self, forKey: .followUpID)
        draftID = try container.decode(String.self, forKey: .draftID)
        // The Node reads a missing alerts or sent as false (scheduled-mail-v1); so does the app.
        alerts = try container.decodeIfPresent(Bool.self, forKey: .alerts) ?? false
        sent = try container.decodeIfPresent(Bool.self, forKey: .sent) ?? false
        to = try container.decodeIfPresent([String].self, forKey: .to) ?? []
        subject = try container.decodeIfPresent(String.self, forKey: .subject) ?? ""
        due = try container.decodeIfPresent(Bool.self, forKey: .due) ?? false
    }
}

public enum ScheduledMailPayloadCodec {
    /// The most a scheduled job's payload may be: the Node refuses a larger one
    /// (`NodeSyncValidation.scheduledJobPayload`).
    public static let maximumPayloadBytes = 16_384
    /// A `bulk_mail` payload's own cap (#46, `bulk_mail_intents.v1`): a core bulk intent names up to 5000 Node
    /// messages. The Node checks each kind's cap (`scheduler.MaxPayloadBytesFor`).
    public static let maximumBulkMailPayloadBytes = 163_840

    /// `kind`'s payload cap: `maximumBulkMailPayloadBytes` for `bulk_mail`, `maximumPayloadBytes` for every other kind.
    public static func maximumPayloadBytes(for kind: NodeScheduledJobKind) -> Int {
        kind == .bulkMail ? maximumBulkMailPayloadBytes : maximumPayloadBytes
    }

    /// Sorted keys, so the same payload always signs to the same bytes.
    public static func encode<T: Encodable>(_ value: T) throws -> Data {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys, .withoutEscapingSlashes]
        return try encoder.encode(value)
    }

    public static func decode<T: Decodable>(_ type: T.Type, from data: Data) -> T? {
        try? JSONDecoder().decode(type, from: data)
    }
}

public enum ScheduledMailRecipients {
    /// "Ada Lovelace", "Ada, grace@x.test", "a@x.test, b@x.test and 2 more".
    public static func label(_ to: [String]) -> String {
        guard !to.isEmpty else { return "No recipients" }
        let names = to.map(name)
        if names.count <= 2 { return names.joined(separator: ", ") }
        return "\(names[0]), \(names[1]) and \(names.count - 2) more"
    }

    private static func name(_ raw: String) -> String {
        let trimmed = raw.trimmingCharacters(in: .whitespaces)
        guard let open = trimmed.firstIndex(of: "<") else { return trimmed }
        let display = trimmed[..<open].trimmingCharacters(in: CharacterSet(charactersIn: " \""))
        if !display.isEmpty { return display }
        return String(trimmed[trimmed.index(after: open)...].prefix { $0 != ">" })
    }
}
