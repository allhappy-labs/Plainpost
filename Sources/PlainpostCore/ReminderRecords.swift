import Foundation

/// A reminder that came back at its time, as the Sync Node records it. Its record ID is the job ID.
public struct ReminderReturn: Codable, Equatable, Sendable {
    public let jobID: String
    public let mailboxID: String
    public let threadID: String
    public let rfcMessageIDs: [String]
    public let subject: String
    public let sender: String
    public let returnedAt: Date

    public init(
        jobID: String, mailboxID: String, threadID: String, rfcMessageIDs: [String],
        subject: String, sender: String, returnedAt: Date
    ) {
        self.jobID = jobID
        self.mailboxID = mailboxID
        self.threadID = threadID
        self.rfcMessageIDs = rfcMessageIDs
        self.subject = subject
        self.sender = sender
        self.returnedAt = returnedAt
    }
}

/// `reminder_return.v1`, written by the Node: never for a reply wake, Remove Reminder or a failed return.
public enum ReminderReturnRecordV1 {
    public static let kind = "reminder_return.v1"

    struct Wire: Codable {
        let kind: String
        let jobID: String
        let mailboxID: String
        let threadID: String
        let rfcMessageIDs: [String]
        let subject: String
        let sender: String
        let returnedAt: String
    }

    public static func encode(_ value: ReminderReturn) throws -> Data {
        try UserRecordWire.encode(Wire(
            kind: kind, jobID: value.jobID, mailboxID: value.mailboxID, threadID: value.threadID,
            rfcMessageIDs: value.rfcMessageIDs, subject: value.subject, sender: value.sender,
            returnedAt: UserRecordWire.timestamp(value.returnedAt)
        ))
    }

    public static func decode(_ data: Data) throws -> ReminderReturn {
        let wire = try UserRecordWire.decode(Wire.self, from: data)
        guard wire.kind == kind, !wire.jobID.isEmpty, !wire.rfcMessageIDs.isEmpty else { throw UserRecordPayloadError.invalid }
        return ReminderReturn(
            jobID: wire.jobID, mailboxID: wire.mailboxID, threadID: wire.threadID, rfcMessageIDs: wire.rfcMessageIDs,
            subject: wire.subject, sender: wire.sender, returnedAt: try UserRecordWire.date(wire.returnedAt)
        )
    }
}

/// `reminder_seen.v1`, written by a device that opened or acted on the conversation. Same record ID as its return.
public enum ReminderSeenRecordV1 {
    public static let kind = "reminder_seen.v1"

    struct Wire: Codable {
        let kind: String
        let jobID: String
        let seenAt: String
    }

    public static func encode(jobID: String, seenAt: Date) throws -> Data {
        try UserRecordWire.encode(Wire(kind: kind, jobID: jobID, seenAt: UserRecordWire.timestamp(seenAt)))
    }

    public static func decode(_ data: Data) throws -> (jobID: String, seenAt: Date) {
        let wire = try UserRecordWire.decode(Wire.self, from: data)
        guard wire.kind == kind, !wire.jobID.isEmpty else { throw UserRecordPayloadError.invalid }
        return (wire.jobID, try UserRecordWire.date(wire.seenAt))
    }
}

/// A return with its message here, ready for a Mac alert.
public struct NewReminderReturn: Equatable, Sendable {
    public let value: ReminderReturn
    public let accountID: AccountID
    public let messageID: MessageID
    /// Its message's sender, for the local block rule (`value.sender` is for display).
    public let senderAddress: String

    public init(value: ReminderReturn, accountID: AccountID, messageID: MessageID, senderAddress: String) {
        self.senderAddress = senderAddress
        self.value = value
        self.accountID = accountID
        self.messageID = messageID
    }
}
