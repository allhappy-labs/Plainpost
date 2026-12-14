import Foundation
import PlainpostCore

/// What Plainpost keeps about one message, as Details shows it. The store holds no raw header
/// block or authentication results, so Details shows only these fields.
struct MessageDetails: Equatable, Hashable, Identifiable {
    let id: String
    let fromName: String
    let fromAddress: String
    let replyTo: String?
    let to: [String]
    let cc: [String]
    /// Blind copies: only ever the user's own; empty for everyone else's mail.
    let bcc: [String]
    let date: String
    let subject: String
    let mailbox: String?
    let messageID: String?
    let inReplyTo: String?
    let references: [String]

    /// The reader's message, with the stored summary's subject, folder and full date when known.
    static func make(
        message: ThreadMessageModel,
        summary: MessageSummary?,
        isOwn: Bool = false,
        calendar: Calendar = .current,
        locale: Locale = .current
    ) -> MessageDetails {
        MessageDetails(
            id: message.id,
            fromName: MailSenderDisplay.name(displayName: message.senderDisplayName, address: message.sender),
            fromAddress: MailSenderDisplay.address(message.sender),
            replyTo: message.replyTo.map(MailSenderDisplay.address),
            to: message.to,
            cc: message.cc,
            // Someone else's Bcc stays private even if their server left the header on.
            bcc: isOwn ? (summary?.bcc.map(\.rawValue) ?? []) : [],
            date: summary?.sentAt.map { MailTimestampFormatter.quoteLabel(for: $0, calendar: calendar, locale: locale) }
                ?? message.dateLabel,
            subject: summary?.subject ?? "",
            mailbox: summary?.mailboxPath,
            messageID: message.rfcMessageID ?? summary?.rfcMessageID,
            inReplyTo: message.inReplyTo ?? summary?.inReplyTo,
            references: message.references.isEmpty ? (summary?.references ?? []) : message.references
        )
    }

    /// Copy Headers: the stored fields as header lines, rebuilt (Plainpost keeps no raw headers).
    var headerText: String {
        var lines = ["From: \(fromName == fromAddress ? fromAddress : "\(fromName) <\(fromAddress)>")"]
        if let replyTo { lines.append("Reply-To: \(replyTo)") }
        if !to.isEmpty { lines.append("To: \(to.joined(separator: ", "))") }
        if !cc.isEmpty { lines.append("Cc: \(cc.joined(separator: ", "))") }
        if !bcc.isEmpty { lines.append("Bcc: \(bcc.joined(separator: ", "))") }
        if !date.isEmpty { lines.append("Date: \(date)") }
        lines.append("Subject: \(subject)")
        if let messageID { lines.append("Message-ID: \(messageID)") }
        if let inReplyTo { lines.append("In-Reply-To: \(inReplyTo)") }
        if !references.isEmpty { lines.append("References: \(references.joined(separator: " "))") }
        return lines.joined(separator: "\n")
    }
}
