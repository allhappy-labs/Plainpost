import Foundation

// The mail server errors and move results that outlived the Swift IMAP client (deleted in P4-g):
// failure policies, refusal copy and the Node fallback still name them.

public enum IMAPClientError: Error, Equatable, Sendable {
    case authenticationFailed
    case connectionLimit
    case throttled
    case connectionFailed
    case tlsFailed
    case timedOut
    case resourceLimit
    case protocolError(String)
    /// The mail server could not be reached, or it dropped or stalled the
    /// connection, before any command that could change mail was sent:
    /// while connecting (and STARTTLS), reading the greeting, or signing in
    /// (LOGIN or AUTHENTICATE and their CAPABILITY exchanges). Nothing
    /// changed on the server. A failure after sign-in stays
    /// `connectionFailed` or `timedOut`: a command may have acted.
    case unreachableBeforeCommand
}

public struct IMAPAppendResult: Equatable, Sendable {
    public let mailbox: String
    public let uid: Int?

    public init(mailbox: String, uid: Int?) {
        self.mailbox = mailbox
        self.uid = uid
    }
}

/// Where a move put the message. `uidValidity` and `uid` come from the
/// server's `COPYUID` response code (UIDPLUS) and are nil without one.
public struct IMAPMoveResult: Equatable, Sendable {
    public let mailbox: String
    public let uidValidity: Int?
    public let uid: Int?

    public init(mailbox: String, uidValidity: Int?, uid: Int?) {
        self.mailbox = mailbox
        self.uidValidity = uidValidity
        self.uid = uid
    }
}
