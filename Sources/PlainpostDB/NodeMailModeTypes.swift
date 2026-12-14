import Foundation
import PlainpostCore

// The Node mail mode value types the hosts still use after the Swift Node client left (P6-f): the core's reads
// (`CoreReadClient+Node`) and the host writes (`NodeHostMailWriting`) answer them.

extension NodeMailModeStoreError: MailActionFailureDescribing {
    /// A list read at an older source generation, or a mirror whose account moved on: both
    /// reload before a retry can work.
    public var mailActionFailureKind: MailActionFailureKind? {
        switch self {
        case .generationConflict: .listOutOfDate
        case .mirrorScopeChanged: .accountSourceChanged
        default: nil
        }
    }

    public var mailActionDiagnosticCode: String { "\(self)" }
}

public enum NodeMailModeStoreError: Error, Equatable, Sendable {
    /// The guarded Node-mode schema could not be migrated; every account is Direct.
    case schemaUnavailable
    /// The stored source moved on since the caller read it.
    case generationConflict
    /// A stable key resolved to a message whose RFC Message-ID differs.
    case messageIdentityMismatch
    /// No journaled mail intent has this operation ID.
    case mailIntentNotFound
    /// A mail intent's operation ID or targets are malformed, or a stored row
    /// cannot be decoded.
    case invalidMailIntent
    /// The account is not Node-backed for the mirror's Node and logical
    /// mailbox any more (it flipped to Direct, was rebound or was removed),
    /// so the mirror must not write into it.
    case mirrorScopeChanged
    /// A mirrored message, membership or hydration payload is malformed or
    /// out of bounds, or a stored mirror row cannot be decoded.
    case invalidMirrorPayload
    case directSendUnresolved
    case nodeSendUnresolved
    case operationUnresolved
    /// Another account already has this id or address.
    case accountExists
}

/// One message a Node bulk mail job took out of the lists, with its conversation (the toast
/// counts conversations).
public struct NodeBulkHiddenRow: Equatable, Sendable {
    public let messageID: MessageID
    public let conversationKey: String

    public init(messageID: MessageID, conversationKey: String) {
        self.messageID = messageID; self.conversationKey = conversationKey
    }
}

/// A `bulk_mail` job the device handed (or is handing) to the Node, and the rows it hides
/// until the job is settled (spec 2026-11-03 Node bulk mail jobs). `scheduled` is false until
/// the Node answered the schedule; such a job is scheduled again, with the same job ID.
public struct NodeBulkHiddenJob: Equatable, Sendable {
    public let jobID: String
    public let accountID: AccountID
    /// The mailbox the rows were taken from: a row the Node didn't move is still there.
    public let mailboxPath: String
    public let payload: Data
    /// The schedule's due time, kept so a retry is the same operation (same idempotency key).
    public let dueAt: Date
    public let createdAt: Date
    public let scheduled: Bool
    public let rows: [NodeBulkHiddenRow]

    public init(
        jobID: String, accountID: AccountID, mailboxPath: String, payload: Data, dueAt: Date, createdAt: Date? = nil,
        scheduled: Bool, rows: [NodeBulkHiddenRow]
    ) {
        self.jobID = jobID; self.accountID = accountID; self.mailboxPath = mailboxPath
        self.payload = payload; self.dueAt = dueAt; self.createdAt = createdAt ?? dueAt; self.scheduled = scheduled; self.rows = rows
    }
}

public enum NodeSendIntentError: Error, Equatable, Sendable {
    case missingReservation
    case operationMismatch
    case terminalReservation
    case missingCanonicalOperation
}
