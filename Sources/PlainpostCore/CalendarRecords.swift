import CryptoKit
import Foundation

/// What the event form remembers: the personal meeting link (any service's), the default calendar, the last
/// calendar and the last meeting link kind. One per user, synced as the `calendar_preferences.v1` record `default`.
public struct CalendarPreferences: Codable, Equatable, Sendable {
    public static let recordKind = "calendar_preferences.v1"
    /// The calendar choices. The meeting link is its own record (`zoom`, its first name), so that a device saving its last
    /// calendar can't overwrite a newer link: records are last write wins.
    public static let recordID = "default"
    public static let zoomRecordID = "zoom"

    public var zoomLink: String
    /// The calendar chosen in Settings › Calendars; empty means the last used.
    public var defaultCalendarID: String
    public var lastCalendarID: String
    public var lastMeeting: CalendarMeetingChoice
    public var updatedAt: Date

    public init(zoomLink: String = "", defaultCalendarID: String = "", lastCalendarID: String = "", lastMeeting: CalendarMeetingChoice = .none, updatedAt: Date) {
        self.zoomLink = zoomLink
        self.defaultCalendarID = defaultCalendarID
        self.lastCalendarID = lastCalendarID
        self.lastMeeting = lastMeeting
        self.updatedAt = updatedAt
    }
}

/// An event made from a conversation → the email it came from, so the event can open it again.
/// Synced as `calendar_event_link.v1`; nothing about the email goes into the provider event.
public struct CalendarEventLink: Codable, Equatable, Sendable {
    public static let recordKind = "calendar_event_link.v1"
    /// Keeps any subject inside the Sync Node's payload limit.
    public static let maximumSubjectBytes = 1000
    /// As long as a header line can be. A longer Message-ID can't be cut and still find its mail.
    public static let maximumMessageIDBytes = 998

    public let eventID: String
    /// The RFC Message-ID of the conversation's newest message.
    public let messageID: String
    public let accountID: String
    public let subject: String
    public let createdAt: Date

    public init(eventID: String, messageID: String, accountID: String, subject: String, createdAt: Date) {
        self.eventID = eventID
        self.messageID = messageID
        self.accountID = accountID
        self.subject = Self.cut(subject, toUTF8Bytes: Self.maximumSubjectBytes)
        self.createdAt = createdAt
    }

    private static func cut(_ text: String, toUTF8Bytes limit: Int) -> String {
        guard text.utf8.count > limit else { return text }
        var kept = ""
        var bytes = 0
        for character in text {
            bytes += character.utf8.count
            if bytes > limit { break }
            kept.append(character)
        }
        return kept
    }

    /// "e_" + lowercase hex SHA-256 of the event ID, 64 characters in all.
    public var recordID: String {
        let digest = SHA256.hash(data: Data(eventID.utf8))
        return String(("e_" + digest.map { String(format: "%02x", $0) }.joined()).prefix(64))
    }
}

/// The `calendar_preferences.v1` payload, in the canonical form every user record kind shares.
public enum CalendarPreferencesRecordV1 {
    public static let kind = CalendarPreferences.recordKind

    struct ChoicesWire: Codable {
        let defaultCalendarID: String
        let kind: String
        let lastCalendarID: String
        let lastMeeting: CalendarMeetingChoice
        let updatedAt: String
    }

    struct ZoomWire: Codable {
        let kind: String
        let updatedAt: String
        let zoomLink: String
    }

    /// The `default` record: the calendar choices.
    public static func encode(_ preferences: CalendarPreferences) throws -> Data {
        try UserRecordWire.encode(ChoicesWire(
            defaultCalendarID: preferences.defaultCalendarID, kind: kind, lastCalendarID: preferences.lastCalendarID, lastMeeting: preferences.lastMeeting,
            updatedAt: UserRecordWire.timestamp(preferences.updatedAt)
        ))
    }

    /// Strict about the kind, the meeting kind and the timestamp. The result has no Zoom link.
    public static func decode(_ data: Data) throws -> CalendarPreferences {
        let wire = try UserRecordWire.decode(ChoicesWire.self, from: data)
        guard wire.kind == kind else { throw UserRecordPayloadError.invalid }
        return CalendarPreferences(defaultCalendarID: wire.defaultCalendarID, lastCalendarID: wire.lastCalendarID, lastMeeting: wire.lastMeeting, updatedAt: try UserRecordWire.date(wire.updatedAt))
    }

    /// The `zoom` record. The link itself is checked where it is used (`PersonalMeetingLink`).
    public static func encodeZoomLink(_ link: String, updatedAt: Date) throws -> Data {
        try UserRecordWire.encode(ZoomWire(kind: kind, updatedAt: UserRecordWire.timestamp(updatedAt), zoomLink: link))
    }

    public static func decodeZoomLink(_ data: Data) throws -> String {
        let wire = try UserRecordWire.decode(ZoomWire.self, from: data)
        guard wire.kind == kind else { throw UserRecordPayloadError.invalid }
        _ = try UserRecordWire.date(wire.updatedAt)
        return wire.zoomLink
    }

    public static func zoomLinkDate(_ data: Data) throws -> Date {
        try UserRecordWire.date(UserRecordWire.decode(ZoomWire.self, from: data).updatedAt)
    }
}

/// The `calendar_event_link.v1` payload, in the canonical form every user record kind shares.
public enum CalendarEventLinkRecordV1 {
    public static let kind = CalendarEventLink.recordKind

    struct Wire: Codable {
        let kind: String
        let eventID: String
        let messageID: String
        let accountID: String
        let subject: String
        let createdAt: String
    }

    public static func encode(_ link: CalendarEventLink) throws -> Data {
        guard link.messageID.utf8.count <= CalendarEventLink.maximumMessageIDBytes else { throw UserRecordPayloadError.invalid }
        return try UserRecordWire.encode(Wire(
            kind: kind, eventID: link.eventID, messageID: link.messageID, accountID: link.accountID,
            subject: link.subject, createdAt: UserRecordWire.timestamp(link.createdAt)
        ))
    }

    /// Strict about the kind and the timestamp; the event, message and account must be named.
    public static func decode(_ data: Data) throws -> CalendarEventLink {
        let wire = try UserRecordWire.decode(Wire.self, from: data)
        guard wire.kind == kind, !wire.eventID.isEmpty, !wire.messageID.isEmpty, !wire.accountID.isEmpty,
              wire.messageID.utf8.count <= CalendarEventLink.maximumMessageIDBytes else {
            throw UserRecordPayloadError.invalid
        }
        return CalendarEventLink(
            eventID: wire.eventID, messageID: wire.messageID, accountID: wire.accountID,
            subject: wire.subject, createdAt: try UserRecordWire.date(wire.createdAt)
        )
    }
}
