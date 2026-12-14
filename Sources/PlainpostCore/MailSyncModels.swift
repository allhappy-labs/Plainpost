import CryptoKit
import Foundation

// What survives of the Swift IMAP engine (deleted in phase 4, P4-g): the sync result and progress
// types the apps show for the core's passes, the attachment and search metadata the Node mirror
// and the test seeding write, and the message identity the store and the Node mirror key rows by
// (message-identity-v1, the Go core's `core/mail/identity`).

public struct IMAPAccountCredentials: Equatable, Sendable {
    public let accountID: AccountID
    public let email: EmailAddress
    public let username: String
    public let authentication: MailAuthentication

    public init(accountID: AccountID, email: EmailAddress, username: String, authentication: MailAuthentication) {
        self.accountID = accountID
        self.email = email
        self.username = username
        self.authentication = authentication
    }

    public init(accountID: AccountID, email: EmailAddress, username: String, password: String) {
        self.init(accountID: accountID, email: email, username: username, authentication: .password(password))
    }
}

public enum IMAPSyncSource: String, Codable, Equatable, Sendable {
    case recentImport
    case historicalBackfill
    case incremental
}

public struct IMAPSyncResult: Equatable, Sendable {
    public let syncedMessageCount: Int
    public let newlyDiscoveredMessageCount: Int
    public let source: IMAPSyncSource

    public init(
        syncedMessageCount: Int,
        newlyDiscoveredMessageCount: Int? = nil,
        source: IMAPSyncSource = .recentImport
    ) {
        self.syncedMessageCount = syncedMessageCount
        self.newlyDiscoveredMessageCount = newlyDiscoveredMessageCount ?? syncedMessageCount
        self.source = source
    }
}

public enum IMAPSyncProgress: Equatable, Sendable {
    case connecting
    case discoveringMailboxes
    case discoveringMessages
    case downloading(completed: Int, total: Int)
    case syncingMailbox(path: String, phase: String, completed: Int, total: Int)
}

public struct IncomingMessageAttachmentMetadata: Codable, Equatable, Hashable, Sendable {
    public let filename: String
    public let mimeType: String?

    public init(filename: String, mimeType: String?) {
        self.filename = filename.trimmingCharacters(in: .whitespacesAndNewlines)
        self.mimeType = MailSearchDocumentClassifier.canonicalMIMEType(mimeType)
    }
}

public struct IncomingMessageAttachmentPayload: Equatable, Sendable {
    public static let maximumPartPathUTF8Length = 512
    public static let maximumFilenameUTF8Length = 255
    public static let maximumMIMETypeUTF8Length = 255
    public static let maximumContentIDUTF8Length = 998
    public static let maximumAttachmentCount = 256
    public static let maximumAttachmentMetadataBytes = 64 * 1_024
    public static let maximumDecodedBytesPerAttachment = 50 * 1_024 * 1_024
    public static let maximumAggregateDecodedBytes = 100 * 1_024 * 1_024

    public let partPath: String
    public let filename: String
    public let mimeType: String?
    public let byteCount: Int
    public let sha256: String
    public let data: Data
    /// The part's Content-ID without angle brackets, which `cid:` URLs in the HTML name.
    public let contentID: String?

    public init(
        partPath: String,
        filename: String,
        mimeType: String?,
        data: Data,
        contentID: String? = nil
    ) {
        self.partPath = partPath
        self.filename = Self.safeDisplayFilename(filename)
        self.mimeType = MailSearchDocumentClassifier.canonicalMIMEType(mimeType)
        self.contentID = contentID
            .map(InlineImageResolver.normalizedContentID)
            .flatMap { $0.isEmpty || $0.utf8.count > Self.maximumContentIDUTF8Length ? nil : $0 }
        byteCount = data.count
        sha256 = SHA256.hash(data: data)
            .map { String(format: "%02x", $0) }
            .joined()
        self.data = data
    }

    private static func safeDisplayFilename(_ value: String) -> String {
        let normalized = value.precomposedStringWithCanonicalMapping
        let replaced = String(normalized.unicodeScalars.map { scalar -> Character in
            if scalar == "/" || scalar == "\\" ||
                scalar.properties.generalCategory == .control {
                return "_"
            }
            return Character(String(scalar))
        })
        let trimmed = replaced.trimmingCharacters(in: .whitespacesAndNewlines)
        let fallback = trimmed.isEmpty || trimmed == "." || trimmed == ".."
            ? "Attachment"
            : trimmed
        var result = ""
        for character in fallback {
            let candidate = result + String(character)
            guard candidate.utf8.count <= 255 else { break }
            result = candidate
        }
        return result.isEmpty ? "Attachment" : result
    }
}

public struct IncomingMessageSearchMetadata: Equatable, Sendable {
    public let to: [EmailAddress]
    public let cc: [EmailAddress]
    public let bcc: [EmailAddress]
    public let attachments: [IncomingMessageAttachmentMetadata]
    public let messageIdentifiers: [String]

    public init(
        to: [EmailAddress],
        cc: [EmailAddress],
        bcc: [EmailAddress],
        attachments: [IncomingMessageAttachmentMetadata],
        messageIdentifiers: [String]
    ) {
        self.to = to
        self.cc = cc
        self.bcc = bcc
        self.attachments = attachments
        self.messageIdentifiers = messageIdentifiers
    }
}

public struct IncomingMessageCommitResult: Equatable, Sendable {
    public let messageID: MessageID
    public let insertedMembership: Bool
    public let insertedCanonicalMessage: Bool

    public init(messageID: MessageID, insertedMembership: Bool, insertedCanonicalMessage: Bool = true) {
        self.messageID = messageID
        self.insertedMembership = insertedMembership
        self.insertedCanonicalMessage = insertedCanonicalMessage
    }
}

/// Message and mailbox IDs, as the Go core makes them (message-identity-v1).
public enum MailMessageIdentity {
    /// A message without a Message-ID: its first mailbox copy. With `listedPaths` (the account's whole LIST), the
    /// path's part is its component among them (`mailboxComponents`), so two colliding folders' messages stay apart.
    public static func localMessageID(
        accountID: AccountID, mailboxPath: String, uidValidity: Int, uid: Int, listedPaths: [String]? = nil
    ) -> String {
        let component = listedPaths.map { mailboxComponent(mailboxPath, listed: $0) } ?? stableID(mailboxPath)
        return "msg_\(stableID(accountID.rawValue))_\(component)_\(uidValidity)_\(uid)"
    }

    public static func canonicalMessageID(accountID: AccountID, rfcMessageID: String) -> String {
        let normalized = rfcMessageID.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        let digest = SHA256.hash(data: Data("\(accountID.rawValue)\u{1f}\(normalized)".utf8))
        return "msg_rfc_\(digest.map { String(format: "%02x", $0) }.joined())"
    }

    private static func stableID(_ value: String) -> String {
        String(value.lowercased().map { $0.isLetter || $0.isNumber ? $0 : "_" })
    }

    /// A server's LIST as the account's cached mailboxes, with the IDs a sync gives them: `mbx_<account>_<component>`,
    /// the component among the whole listing (`mailboxComponents`), so colliding folders keep two rows.
    public static func accountMailboxes(_ listed: [Mailbox], accountID: AccountID) -> [Mailbox] {
        let components = mailboxComponents(listed.map(\.path))
        return listed.map { mailbox in
            Mailbox(
                id: MailboxID("mbx_\(accountID.rawValue)_\(components[Array(mailbox.path.utf8)] ?? stableID(mailbox.path))"),
                accountID: accountID,
                name: mailbox.name,
                path: mailbox.path,
                specialUse: mailbox.specialUse,
                isSelectable: mailbox.isSelectable
            )
        }
    }

    /// `mailboxPath`'s component among `listed` plus itself (`mailboxComponents`).
    public static func mailboxComponent(_ mailboxPath: String, listed: [String]) -> String {
        let key = Array(mailboxPath.utf8)
        return mailboxComponents(listed + [mailboxPath])[key] ?? stableID(mailboxPath)
    }

    /// Each distinct path's ID component, keyed by its exact UTF-8 bytes (Swift's `==` would merge NFC and NFD
    /// spellings, which the Go core and SQLite keep apart). A path whose stableID no other path shares gets its
    /// stableID, so nobody without a collision sees an ID change. Among paths sharing a stableID (PRV-5: the
    /// derivation folds case and every non-alphanumeric character) the bytewise lowest keeps it, and every other one
    /// gets "-" and the first 12 hex digits of the SHA-256 of its exact path. stableID never writes "-", and the
    /// listing's order doesn't matter. The Go twin is core/mail/identity's MailboxComponents.
    public static func mailboxComponents(_ paths: [String]) -> [[UInt8]: String] {
        var stableByPath: [[UInt8]: [UInt8]] = [:]
        var lowest: [[UInt8]: [UInt8]] = [:]
        for path in paths {
            let key = Array(path.utf8)
            if stableByPath[key] != nil { continue }
            let stable = Array(stableID(path).utf8)
            stableByPath[key] = stable
            if let current = lowest[stable], !key.lexicographicallyPrecedes(current) { continue }
            lowest[stable] = key
        }
        var components: [[UInt8]: String] = [:]
        for (key, stable) in stableByPath {
            let plain = String(decoding: stable, as: UTF8.self)
            if lowest[stable] == key {
                components[key] = plain
            } else {
                let digest = SHA256.hash(data: Data(key))
                components[key] = plain + "-" + digest.prefix(6).map { String(format: "%02x", $0) }.joined()
            }
        }
        return components
    }
}
