import Foundation
import os

/// A kind of mail-action failure a person can do something about. Each has its own copy, the
/// same on both apps (and across the Mac's XPC as a `MailActionRefusal`).
public enum MailActionFailureKind: String, Sendable, CaseIterable {
    /// The list the action came from was read before the account's source moved on
    /// (`NodeMailModeStoreError.generationConflict`): it reloads, then the action can be retried.
    case listOutOfDate
    /// The account no longer syncs the way the list showed (`mirrorScopeChanged`): it reloads.
    case accountSourceChanged
    /// This device has no network connection.
    case offline
    /// The Sync Node (self-hosted or Plainpost Sync) couldn't be reached.
    case nodeUnreachable
    /// The Sync Node was reached and couldn't make the change.
    case nodeFailed
    /// The mail server (IMAP, Gmail, Microsoft) couldn't be reached.
    case serverUnreachable
    /// The mail server answered with a failure.
    case serverFailed
    /// Something on the way took too long to answer.
    case timedOut
    /// The account's password or sign-in isn't available.
    case signInNeeded
    /// The request left and may have been applied (the connection broke after it was sent, or
    /// the answer was lost): the list reloads to show what happened, never "couldn't reach".
    case mayHaveGoneThrough
    /// This device's own mail storage couldn't be used for the change (the core's
    /// `store_unavailable`): nothing reached a server.
    case storageUnavailable
    /// The core's answer would have been larger than it hands the app at once (core-api-v1
    /// `reply_too_large`): asking for fewer messages works, retrying the same doesn't.
    case tooLargeToLoad

    /// What the person reads.
    public var message: String {
        switch self {
        case .listOutOfDate:
            "This list was out of date, so it's reloading. Try again once it has."
        case .accountSourceChanged:
            "This account changed how it syncs since the list loaded, so it's reloading. Try again once it has."
        case .offline:
            "You're offline. Connect to the internet, then try again."
        case .nodeUnreachable:
            "Plainpost couldn't reach \(PlainpostNodeWording.process.theName). Try again in a moment."
        case .nodeFailed:
            "\(PlainpostNodeWording.process.theNameCapitalized) couldn't make the change. Try again in a moment."
        case .serverUnreachable:
            "Plainpost couldn't reach your mail server. Try again in a moment."
        case .serverFailed:
            "Your mail server didn't accept the change. Try again in a moment."
        case .timedOut:
            "The change took too long to go through. Try again in a moment."
        case .signInNeeded:
            "Plainpost can't sign in to this account. Check its password or sign-in in Settings, then try again."
        case .mayHaveGoneThrough:
            "The change may have gone through. The list is reloading to show what happened."
        case .storageUnavailable:
            "Plainpost couldn't use its mail storage on this device. Try again in a moment."
        case .tooLargeToLoad:
            "This is too large for Plainpost to load at once."
        }
    }

    /// The list the action came from is reloaded: retrying against it would fail the same way,
    /// or it shows whether a change that may have gone through did.
    public var reloadsList: Bool {
        switch self {
        case .listOutOfDate, .accountSourceChanged, .mayHaveGoneThrough: true
        default: false
        }
    }

    /// The refusal that carries this kind across the Mac's XPC.
    public var refusal: MailActionRefusal {
        switch self {
        case .listOutOfDate: .listOutOfDate
        case .accountSourceChanged: .accountSourceChanged
        case .offline: .offline
        case .nodeUnreachable: .nodeUnreachable
        case .nodeFailed: .nodeFailed
        case .serverUnreachable: .serverUnreachable
        case .serverFailed: .serverFailed
        case .timedOut: .timedOut
        case .signInNeeded: .signInNeeded
        case .mayHaveGoneThrough: .mayHaveGoneThrough
        case .storageUnavailable: .storageUnavailable
        case .tooLargeToLoad: .tooLargeToLoad
        }
    }
}

public extension MailActionRefusal {
    /// The failure kind this refusal carries across XPC; nil for a refusal of its own
    /// (no Trash, a copy no longer in that mailbox…).
    var failureKind: MailActionFailureKind? {
        MailActionFailureKind.allCases.first { $0.refusal == self }
    }
}

/// A failure of a known kind whose underlying error was already logged where it happened: what
/// the Mac service sends across XPC (as its `MailActionRefusal`'s code, never as text).
public struct MailActionKnownFailure: MailActionFailureDescribing, Equatable, Sendable {
    public let kind: MailActionFailureKind

    public init(_ kind: MailActionFailureKind) { self.kind = kind }

    public var mailActionFailureKind: MailActionFailureKind? { kind }
    public var mailActionDiagnosticCode: String { kind.rawValue }
}

/// An error that names, without any mail content, what kind of failure it is and a code for the log.
/// Error types from modules the shared mapping can't import (the core bridge, the store) conform.
public protocol MailActionFailureDescribing: Error {
    /// The kind, when it is one the person can act on.
    var mailActionFailureKind: MailActionFailureKind? { get }
    /// A content-free code: the case and any numeric or enumerated detail. Never an address,
    /// subject, server message, key or token.
    var mailActionDiagnosticCode: String { get }
}

/// The one mapping from an error behind a failed mail action (archive, delete, read, flag, move,
/// batch) to what both apps show, and its log line. "Mail action failed" is left only for an
/// error nothing here knows, and that error is logged.
public enum MailActionFailure {
    public static let genericMessage = "Mail action failed"

    static let logger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "mail-action")

    /// What the person reads: a `PlainpostError`'s own message, a known kind's copy, else the generic line.
    public static func message(for error: Error) -> String {
        if let mailError = error as? PlainpostError {
            switch mailError {
            case .permissionDenied(let message), .validationFailed(let message), .notFound(let message):
                return message
            }
        }
        return kind(of: error)?.message ?? genericMessage
    }

    /// `message(for:)`, logging the error first (type and code public, nothing else).
    public static func message(for error: Error, action: String) -> String {
        log(error, action: action)
        return message(for: error)
    }

    /// The kind of a known failure; nil for any other.
    public static func kind(of error: Error) -> MailActionFailureKind? {
        if let described = error as? any MailActionFailureDescribing { return described.mailActionFailureKind }
        if let urlError = error as? URLError { return kind(urlCode: urlError.code.rawValue) }
        let nsError = error as NSError
        if nsError.domain == NSURLErrorDomain { return kind(urlCode: nsError.code) }
        if nsError.domain == NSPOSIXErrorDomain, let code = POSIXErrorCode(rawValue: Int32(nsError.code)) {
            switch code {
            case .ENETDOWN, .ENETUNREACH: return .offline
            case .ECONNREFUSED, .ECONNRESET, .EHOSTUNREACH, .EHOSTDOWN, .ECONNABORTED, .EPIPE: return .serverUnreachable
            case .ETIMEDOUT: return .timedOut
            default: return nil
            }
        }
        return nil
    }

    private static func kind(urlCode: Int) -> MailActionFailureKind? {
        switch URLError.Code(rawValue: urlCode) {
        case .notConnectedToInternet, .networkConnectionLost, .dataNotAllowed, .internationalRoamingOff:
            return .offline
        case .timedOut:
            return .timedOut
        case .cannotFindHost, .cannotConnectToHost, .dnsLookupFailed, .secureConnectionFailed,
             .serverCertificateUntrusted, .serverCertificateHasBadDate, .serverCertificateNotYetValid,
             .serverCertificateHasUnknownRoot, .cannotLoadFromNetwork:
            return .serverUnreachable
        case .badServerResponse, .zeroByteResource, .cannotParseResponse:
            return .serverFailed
        default:
            return nil
        }
    }

    /// A content-free description of `error` for the log: its type and code. An unknown error's
    /// `NSError` domain and code are content-free too; its message never goes in.
    public static func diagnostic(_ error: Error) -> String {
        if let described = error as? any MailActionFailureDescribing {
            return "\(type(of: error)).\(described.mailActionDiagnosticCode)"
        }
        if let mailError = error as? PlainpostError {
            switch mailError {
            case .permissionDenied: return "PlainpostError.permissionDenied"
            case .validationFailed: return "PlainpostError.validationFailed"
            case .notFound: return "PlainpostError.notFound"
            }
        }
        let nsError = error as NSError
        return "\(type(of: error)) domain=\(nsError.domain) code=\(nsError.code)"
    }

    /// Logs the error behind a failed mail action. `action` is a fixed label ("archive", "batch-archive").
    public static func log(_ error: Error, action: String) {
        let diagnostic = diagnostic(error)
        let kind = kind(of: error)?.rawValue ?? "unknown"
        logger.error("Mail action \(action, privacy: .public) failed: \(diagnostic, privacy: .public) kind=\(kind, privacy: .public)")
    }

    /// The Mac service's side: logs `error` (where its type is still known), and turns a known
    /// kind into a `MailActionKnownFailure`, which the XPC error mapper sends as its refusal's
    /// code, so the Mac app gets the kind (and the iPhone's copy). Anything else goes on as
    /// itself (a damaged store, a send that may have gone out, a refusal), for the mapper to name.
    public static func forTransport(_ error: Error, action: String) -> Error {
        log(error, action: action)
        if error is PlainpostError { return error }
        guard let kind = kind(of: error) else { return error }
        return MailActionKnownFailure(kind)
    }
}
