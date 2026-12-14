import Foundation

/// A draft an active scheduled_send job holds, as the Node stores it: save_draft's exact
/// RFC 5322 bytes (attachments are MIME parts in them), the envelope-only Bcc, the
/// Markdown source the save carried (nil when an older app saved it), and the revision a
/// save must expect.
public struct NodeHeldDraft: Equatable, Sendable {
    public let draftID: DraftID
    public let revision: String
    public let rfc5322: Data
    public let bcc: [String]
    public let bodyMarkdown: String?

    public init(draftID: DraftID, revision: String, rfc5322: Data, bcc: [String], bodyMarkdown: String? = nil) {
        self.draftID = draftID
        self.revision = revision
        self.rfc5322 = rfc5322
        self.bcc = bcc
        self.bodyMarkdown = bodyMarkdown
    }

    /// The same composition at any revision.
    public func sameContent(as other: NodeHeldDraft) -> Bool {
        draftID == other.draftID && rfc5322 == other.rfc5322 && bcc == other.bcc && bodyMarkdown == other.bodyMarkdown
    }

    /// What the Node holds once `draft` is saved at `revision`: the bytes save_draft signs
    /// (the Swift encoder before P6-f; the core's `wire` encoder now) and the source a Send Later save carries.
    public static func saved(_ draft: Draft, revision: String) throws -> NodeHeldDraft {
        let rendered = try DraftRenderer(dateHeader: DraftRenderer.stableSaveDateHeader).render(draft)
        let markdown = draft.bodyMarkdown.flatMap { $0.isEmpty ? nil : $0 }
        return NodeHeldDraft(draftID: draft.id, revision: revision, rfc5322: Data("\(rendered.headers)\r\n\r\n\(rendered.body)".utf8),
                             bcc: draft.bcc.map(\.rawValue), bodyMarkdown: markdown)
    }
}

/// Reads a held draft from the account's Sync Node. Throws `NodeSchedulingError`:
/// `.rejected` when the Node no longer holds it (sent, sending or cancelled).
public protocol NodeHeldDraftReading: Sendable {
    func heldDraft(_ draftID: DraftID, accountID: AccountID) async throws -> NodeHeldDraft
}

/// Turns a held draft back into a `Draft` so any device can edit it.
public enum HeldDraftDecoder {
    public static func draft(
        _ held: NodeHeldDraft, accountID: AccountID, createdBy: String, localCopy: Draft?, scheduledSendAt: Date?
    ) throws -> Draft {
        // Only this draft's own local copy says anything about it.
        let localCopy = localCopy.flatMap { $0.id == held.draftID ? $0 : nil }
        // This device wrote exactly what the Node holds: keep its copy (it also has the source
        // thread and reminder). What the bytes don't carry comes from the Node, which wins:
        // the envelope-only Bcc and the Markdown source.
        if let localCopy, let rendered = try? DraftRenderer(dateHeader: DraftRenderer.stableSaveDateHeader).render(localCopy),
           Data("\(rendered.headers)\r\n\r\n\(rendered.body)".utf8) == held.rfc5322 {
            let nodeBcc = held.bcc.map { EmailAddress($0) }
            let bcc = sameAddresses(localCopy.bcc, nodeBcc) ? localCopy.bcc : nodeBcc
            let copy = localCopy.replacing(bcc: bcc, bodyMarkdown: held.bodyMarkdown ?? localCopy.bodyMarkdown)
            return copy.scheduling(sendAt: scheduledSendAt, followUpAt: localCopy.followUpAt, followUpAlerts: localCopy.followUpAlerts)
        }
        let projection: MIMEProviderProjection
        do {
            projection = try MIMEMessageDecoder.providerProjection(from: held.rfc5322)
        } catch {
            throw PlainpostError.validationFailed("This scheduled message can't be opened here.")
        }
        guard let from = projection.from.first,
              projection.rfcMessageID == "<\(held.draftID.rawValue)@plainpost.local>" else {
            throw PlainpostError.validationFailed("This scheduled message can't be opened here.")
        }
        // The message's lines end in CRLF (DraftRenderer writes them so); the composer's in LF.
        let plain = (MIMEMessageDecoder.exactPlainText(from: held.rfc5322) ?? "").replacingOccurrences(of: "\r\n", with: "\n")
        let attachments = try IncomingMessageAttachmentDecoder.decode(from: held.rfc5322).enumerated().map { index, part in
            DraftAttachment(id: "att-\(index + 1)", filename: part.filename,
                            mimeType: part.mimeType ?? "application/octet-stream", data: part.data)
        }
        // The names the To and Cc headers carry stay names, beside bare addresses.
        let names = Dictionary((projection.to + projection.cc).filter { !$0.displayName.isEmpty }
            .map { ($0.mailbox.lowercased(), $0.displayName) }, uniquingKeysWith: { first, _ in first })
        return Draft(
            id: held.draftID, accountID: accountID, from: address(from),
            to: projection.to.map(bareAddress), cc: projection.cc.map(bareAddress), bcc: held.bcc.map { EmailAddress($0) },
            // The Node's Markdown source keeps the formatting. Only a draft an older app
            // saved has none; then the plain-text part is the body.
            subject: projection.subject, bodyPlain: plain, bodyMarkdown: held.bodyMarkdown ?? MarkdownEmailRenderer.canonicalize(plain),
            createdBy: createdBy, aiGenerated: localCopy?.aiGenerated ?? false, sourceThreadID: localCopy?.sourceThreadID,
            inReplyTo: projection.inReplyTo.first, references: projection.references, attachments: attachments,
            scheduledSendAt: scheduledSendAt, followUpAt: localCopy?.followUpAt, followUpAlerts: localCopy?.followUpAlerts,
            recipientNames: names.merging(localCopy?.recipientNames ?? [:]) { node, _ in node },
            repliesToAll: localCopy?.repliesToAll ?? false
        )
    }

    private static func bareAddress(_ value: MIMEProviderProjection.Address) -> EmailAddress {
        EmailAddress(value.mailbox)
    }

    private static func sameAddresses(_ left: [EmailAddress], _ right: [EmailAddress]) -> Bool {
        func normalised(_ values: [EmailAddress]) -> [String] {
            values.map { $0.rawValue.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() }
        }
        return normalised(left) == normalised(right)
    }

    private static func address(_ value: MIMEProviderProjection.Address) -> EmailAddress {
        guard !value.displayName.isEmpty else { return EmailAddress(value.mailbox) }
        return EmailAddress("\(displayName(value.displayName)) <\(value.mailbox)>")
    }

    /// A display name as it must be written in a header: quoted when it holds an RFC 5322
    /// special, so `Doe, Jane` stays one name.
    private static func displayName(_ name: String) -> String {
        guard name.contains(where: { "()<>[]:;@\\,.\"".contains($0) }) else { return name }
        let escaped = name.replacingOccurrences(of: "\\", with: "\\\\").replacingOccurrences(of: "\"", with: "\\\"")
        return "\"\(escaped)\""
    }
}

extension Draft {
    /// This draft with another Bcc and Markdown source; everything else unchanged.
    func replacing(bcc: [EmailAddress], bodyMarkdown: String?) -> Draft {
        Draft(
            id: id, accountID: accountID, from: from, to: to, cc: cc, bcc: bcc, subject: subject,
            bodyPlain: bodyPlain, bodyMarkdown: bodyMarkdown, createdBy: createdBy, aiGenerated: aiGenerated,
            sourceThreadID: sourceThreadID, inReplyTo: inReplyTo, references: references, attachments: attachments,
            serverDraftUID: serverDraftUID, serverDraftMailboxID: serverDraftMailboxID,
            scheduledSendAt: scheduledSendAt, followUpAt: followUpAt, followUpAlerts: followUpAlerts,
            recipientNames: recipientNames,
            repliesToAll: repliesToAll
        )
    }
}
