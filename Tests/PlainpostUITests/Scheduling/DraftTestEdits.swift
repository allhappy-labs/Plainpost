@testable import PlainpostCore

extension Draft {
    /// A copy with the given content changed, the way a composer save produces one.
    func replacingContent(subject: String? = nil, bodyMarkdown: String? = nil, attachments: [DraftAttachment]? = nil) -> Draft {
        Draft(id: id, accountID: accountID, from: from, to: to, cc: cc, bcc: bcc, subject: subject ?? self.subject,
              bodyPlain: bodyMarkdown.map(MarkdownEmailRenderer.plainText(from:)) ?? bodyPlain, bodyMarkdown: bodyMarkdown ?? self.bodyMarkdown,
              createdBy: createdBy, aiGenerated: aiGenerated,
              sourceThreadID: sourceThreadID, inReplyTo: inReplyTo, references: references,
              attachments: attachments ?? self.attachments, scheduledSendAt: scheduledSendAt,
              followUpAt: followUpAt, followUpAlerts: followUpAlerts)
    }
}
