import Foundation

/// The message account setup sends itself to prove SMTP works. The core's first sync deletes it
/// on the server (decision 9; `core/mail/classify`, classifier-v1's verification cases): the Swift
/// recognizer that did went with the Swift import in P4-g.
public struct AccountVerificationMessage: Equatable, Sendable {
    public static let subject = "Plainpost account verification"
    public static let body = "Testing local SMTP credentials."
    public static let markerHeaderName = "X-Plainpost-Account-Verification"
    public static let markerHeaderValue = "v1"

    public let accountEmail: EmailAddress
    public let messageID: String

    public init(accountEmail: EmailAddress, identifier: UUID = UUID()) {
        self.accountEmail = accountEmail
        self.messageID = "<plainpost-account-verification-\(identifier.uuidString.lowercased())@local.plainpost>"
    }

    public var smtpData: String {
        [
            "From: <\(accountEmail.rawValue)>",
            "To: <\(accountEmail.rawValue)>",
            "Subject: \(Self.subject)",
            "Message-ID: \(messageID)",
            "\(Self.markerHeaderName): \(Self.markerHeaderValue)",
            "Content-Type: text/plain; charset=utf-8",
            "Content-Transfer-Encoding: 8bit",
            "",
            Self.body,
        ].joined(separator: "\r\n")
    }
}
