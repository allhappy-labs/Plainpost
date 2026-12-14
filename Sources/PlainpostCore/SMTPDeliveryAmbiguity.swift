import Foundation

public enum PostSMTPPersistenceError: Error, Equatable, LocalizedError, Sendable {
    case localPersistenceFailed

    public var errorDescription: String? {
        "SMTP accepted the message, but its local Sent copy could not be persisted. Review delivery before retrying."
    }
}

/// The one rule for whether a failed delivery may already have reached the
/// provider. Ambiguous (the send is `deliveryUncertain`, never `failed`, so
/// it is never asked for and sent again):
/// - `.deliveryUncertain`: the content was sent and the final reply was lost;
/// - `.unexpectedResponse`: an unexpected final reply after the content;
/// - `.connectionFailed`: the SMTP clients never report it before the
///   content (that is `.unreachableBeforeData`), so a caller that does is
///   treated conservatively;
/// - `PostSMTPPersistenceError`: SMTP accepted, a local write failed.
/// Everything before the content is on the wire (`.refusedBeforeData`,
/// `.unreachableBeforeData`, TLS, authentication, SMTPUTF8, a rejected
/// recipient) and every non-SMTP error, OAuth included, is definite.
public enum SMTPDeliveryAmbiguity {
    public static func isAmbiguous(_ error: Error) -> Bool {
        if error is PostSMTPPersistenceError {
            return true
        }
        guard let smtpError = error as? SMTPClientError else { return false }
        switch smtpError {
        case .connectionFailed, .deliveryUncertain, .unexpectedResponse:
            return true
        case .tlsFailed, .authenticationFailed, .resourceLimit, .smtpUTF8Unavailable, .recipientRejected, .refusedBeforeData,
             .unreachableBeforeData:
            return false
        }
    }
}
