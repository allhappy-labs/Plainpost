import Foundation
import PlainpostAccountProtocol
import PlainpostCore
import PlainpostNodeTransport

/// A mail authority bound to one of a Sync Node's provider accounts (one logical mailbox). The runtimes read its
/// account to tell one account's authority from another's (an account switch, a notification's account, Settings'
/// Node account row). Nothing in production builds one since the Node mail route moved into the core (P6-h1, P6-n2:
/// `PlainpostNodeMailAuthority` is gone); the runtimes' authority paths keep it for their fixtures.
public protocol NodeScopedMailAuthority: PlainpostMailAuthority {
    var mailAccount: NodeMailAccount? { get }
}

public extension NodeSyncProblemReason {
    /// Why the Sync Node's mail provider failed, in the words the app uses on every device:
    /// what happened and, where there is one, what to do. Never a host name or address. Nil
    /// for a reason this app doesn't know; say what the problem's category means instead.
    var plainMessage: String? {
        let w = PlainpostNodeWording.process
        return switch self {
        case .providerDNS:
            w.isHosted ? "Plainpost Sync couldn’t find the mail server. Check the server name."
                : "Your server couldn’t find the mail server. Check the server name, or your server’s DNS."
        case .providerUnreachable: "\(w.yourNameCapitalized) couldn’t connect to the mail server. Try again in a moment."
        case .providerTimeout: "The mail server didn’t answer \(w.yourName) in time. Try again in a moment."
        case .providerTLS: "\(w.yourNameCapitalized) couldn’t make a secure connection to the mail server. Check the server name and its certificate."
        case .providerProtocol: "The mail server answered in a way \(w.yourName) can’t use."
        case .providerAuthentication: "The mail server didn’t accept \(w.yourNamePossessive) password. Sign in again."
        case .providerRateLimited: "The mail provider asked \(w.yourName) to slow down. Try again in a few minutes."
        case .providerUnavailable: "The mail server isn’t available to \(w.yourName) right now. Try again later."
        case .nodeMisconfigured: "\(w.yourNameCapitalized) isn’t set up for this yet."
        case .credentialSubjectLeft: "\(w.yourNameCapitalized) stopped syncing this account because the person who signed it in left the team. Sign in again."
        case .draftUploadQuota: "\(w.yourNameCapitalized) has too many large messages waiting. Send or delete one, then try again."
        case .draftUploadDigestMismatch: "\(w.yourNameCapitalized) didn’t receive this message intact. Try again."
        case .draftUploadChunkConflict: "\(w.yourNameCapitalized) holds a different copy of this message’s upload. Try again."
        case .providerMethodUnavailable: "This account can’t use Plainpost Sync yet."
        case .hostedPaused: "Plainpost Sync is paused."
        case .hostedSuspended: "Plainpost Sync is turned off for this account. Email support@plainpost.dev."
        // The Node holds the address as another account (another logical mailbox): a Google sign-in on the same one
        // switches to the app password in place (#50), so only a separate account is left to remove.
        case .providerSignInMismatch: "This Gmail account is already on \(w.yourName) as a separate account. Remove it there, then add it again."
        case .clientUpdateRequired: w.updateAppMessage
        // Hosted refusals with copy of their own where they're shown (P1-6); here the
        // category speaks for them.
        case .sendingLimitReached, .dataExportTooLarge, .eraseUnderway, .mailboxLimitReached: nil
        case .clientUpdateRequired: "This version of Plainpost is too old for \(w.yourName). Update Plainpost."
        case .unknown: nil
        }
    }

    /// Whether waiting and trying again is likely to help.
    var isPassing: Bool {
        switch self {
        case .providerUnreachable, .providerTimeout, .providerRateLimited, .providerUnavailable: true
        case .providerDNS, .providerTLS, .providerProtocol, .providerAuthentication, .nodeMisconfigured, .credentialSubjectLeft,
             .draftUploadQuota, .draftUploadDigestMismatch, .draftUploadChunkConflict,
             .providerMethodUnavailable, .hostedPaused, .hostedSuspended, .providerSignInMismatch,
             .sendingLimitReached, .dataExportTooLarge, .eraseUnderway, .mailboxLimitReached,
             .clientUpdateRequired, .unknown: false
        }
    }
}

enum NodeSyncCoreMapping {
    static func message(_ value: NodeSyncMessage) throws -> MessageSummary {
        guard let from = value.from.first else { throw PlainpostError.notFound("Node message has no sender.") }
        let body = value.textBody.value ?? ""
        let preview = body.isEmpty ? value.subject : MailPreviewNormalizer.normalized(body)
        let category = SmartCategoryClassifier().classify(CategoryInput(
            from: from.mailbox, subject: value.subject,
            headers: SmartCategoryClassifier.headers(listUnsubscribe: value.listUnsubscribe, precedence: nil, autoSubmitted: nil),
            bodyPreview: preview
        )).category
        return MessageSummary(
            id: MessageID(value.id),
            threadID: ThreadID(value.threadID),
            from: EmailAddress(from.mailbox),
            fromDisplayName: from.displayName,
            subject: value.subject,
            preview: preview,
            smartCategory: category,
            labels: value.labels,
            isSeen: value.flags.contains("seen"),
            mailboxPath: "INBOX",
            isDeleted: value.flags.contains("deleted"),
            body: body,
            bodyHTML: value.htmlBody.value,
            sentAt: parseDate(value.sentAt ?? value.receivedAt),
            rfcMessageID: value.references.first,
            inReplyTo: value.inReplyTo.first,
            references: value.references,
            replyTo: value.replyTo.first.map { EmailAddress($0.mailbox) },
            to: value.to.map { EmailAddress($0.mailbox) },
            cc: value.cc.map { EmailAddress($0.mailbox) },
            attachments: value.attachments.map(attachment)
        ).withBcc(value.bcc.map { EmailAddress($0.mailbox) })
            .withListUnsubscribe(ListUnsubscribe.parse(
                listUnsubscribe: value.listUnsubscribe, listUnsubscribePost: value.listUnsubscribePost
            ))
    }

    static func attachment(_ value: NodeSyncAttachment) -> MailAttachment {
        MailAttachment(id: value.id, filename: value.filename, mimeType: value.mime, disposition: value.disposition, byteCount: Int(value.size) ?? 0, contentDigest: value.contentDigest)
    }

    /// What a Node failure means for the user: what happened and what to do, the same on
    /// every device.
    static func error(_ error: NodeSyncClientError) -> Error {
        let w = PlainpostNodeWording.process
        switch error {
        case .cancelled: return CancellationError()
        // The Node serves only a newer app: say so, never unavailable.
        case .updateRequired, .problem(_, reason: .clientUpdateRequired?): return PlainpostError.validationFailed(w.updateAppMessage)
        case .notFound: return PlainpostError.notFound("\(w.yourNameCapitalized) doesn’t have this anymore. It may have been moved or deleted; refresh and try again.")
        // A hosted Node's sending cap refused the send before recording it.
        case .problem(_, reason: .sendingLimitReached?):
            return PlainpostError.validationFailed(SendingLimitRefusal.sendingMessage)
        case .conflict, .problem(.staleCursor, _), .problem(.conflict, _):
            return PlainpostError.validationFailed("This changed on \(w.yourName) in the meantime. Refresh and try again.")
        // The mail provider (or the Node's own setup) failed, and the Node said why: say
        // that rather than what the category alone would mean.
        case let .problem(_, reason?) where reason.plainMessage != nil:
            return PlainpostError.validationFailed(reason.plainMessage ?? nodeBusyMessage)
        case .problem(.unauthorized, _):
            return PlainpostError.permissionDenied(w.isHosted
                ? "Plainpost Sync didn’t accept this request. In Settings ▸ Plainpost Sync, check that this device is still listed, then try again."
                : "Your server didn’t accept this request. In Settings ▸ Plainpost Sync, check that this device still uses your server, then try again.")
        case .problem(.invalidRequest, _):
            return PlainpostError.validationFailed(w.isHosted
                ? "Plainpost Sync couldn’t do this. If it keeps happening, try again later."
                : "Your server couldn’t do this. If it keeps happening, update your server.")
        case .invalidResponse:
            return PlainpostError.validationFailed(w.isHosted
                ? "Plainpost Sync sent an answer Plainpost can’t read. Update Plainpost, then try again."
                : "Your server sent an answer Plainpost can’t read. Update Plainpost and your server, then try again.")
        case .problem(.unknown, _):
            return PlainpostError.validationFailed("\(w.yourNameCapitalized) couldn’t do this. Try again; if it keeps happening, update Plainpost.")
        case .problem(.unavailable, _): return PlainpostError.validationFailed(nodeBusyMessage)
        case .transport: return PlainpostError.validationFailed(unreachableMessage)
        case .transportAfterDispatch, .cancelledAfterDispatch: return PlainpostError.validationFailed(droppedMessage)
        }
    }

    /// The Node answered that something it depends on (the mail provider, its storage) is
    /// unavailable for now.
    static var nodeBusyMessage: String { "\(PlainpostNodeWording.process.yourNameCapitalized) can’t do this right now. Try again in a moment." }
    /// No answer from the Node.
    static var unreachableMessage: String {
        PlainpostNodeWording.process.isHosted
            ? "Plainpost couldn’t reach Plainpost Sync. Check your internet connection, then try again."
            : "Plainpost couldn’t reach your server. Check that it’s running and online, then try again."
    }
    /// The request left, the answer didn't come back.
    static var droppedMessage: String { "The connection to \(PlainpostNodeWording.process.yourName) dropped before it answered. Check before trying again; the change may have gone through." }

    /// The Node didn't answer, or answered that it (or the mail provider behind it) can't do
    /// it for now: worth trying again.
    static func isUnavailable(_ error: Error) -> Bool {
        guard case let .validationFailed(message) = error as? PlainpostError else { return false }
        let passing = NodeSyncProblemReason.allCases.filter(\.isPassing).compactMap(\.plainMessage)
        return ([nodeBusyMessage, unreachableMessage, droppedMessage] + passing).contains(message)
    }

    private static func parseDate(_ value: String) -> Date? {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime]
        return formatter.date(from: value)
    }
}
