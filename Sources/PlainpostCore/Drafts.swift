import PlainpostComposeHash
import Foundation

public struct Draft: Equatable, Codable, Sendable {
    private enum CodingKeys: String, CodingKey {
        case id
        case accountID
        case from
        case to
        case cc
        case bcc
        case subject
        case bodyPlain
        case bodyMarkdown
        case createdBy
        case aiGenerated
        case sourceThreadID
        case inReplyTo
        case references
        case attachments
        case serverDraftUID
        case serverDraftMailboxID
        case scheduledSendAt
        case followUpAt
        case followUpAlerts
        case recipientNames
        case repliesToAll
    }

    public let id: DraftID
    public let accountID: AccountID
    public let from: EmailAddress
    public let to: [EmailAddress]
    public let cc: [EmailAddress]
    public let bcc: [EmailAddress]
    public let subject: String
    public let bodyPlain: String
    /// Canonical Markdown authored in the rich composer. Nil preserves legacy plain-text drafts.
    public let bodyMarkdown: String?
    public let createdBy: String
    public let aiGenerated: Bool
    public let sourceThreadID: ThreadID?
    public let inReplyTo: String?
    public let references: [String]
    public let attachments: [DraftAttachment]
    public let serverDraftUID: Int?
    public let serverDraftMailboxID: String?
    /// When the Sync Node will send this draft (Send Later). The draft stays out of Drafts
    /// while it is set. Not part of `contentHash`.
    public let scheduledSendAt: Date?
    /// When to remind if the thread gets no reply. Not part of `contentHash`.
    public let followUpAt: Date?
    /// Whether that reminder pushes (Alert Me). Nil when there is no reminder.
    public let followUpAlerts: Bool?
    /// The display names written beside To/Cc addresses (`"Doe, Jane" <j@x>`), keyed by the
    /// lowercased address. `to`, `cc` and `bcc` stay bare addresses: they are the envelope
    /// (`RCPT TO`). Bcc names are kept only so a reopened draft shows them; no header carries
    /// them. Only names for this draft's own recipients are kept.
    public let recipientNames: [String: String]
    /// A reply's mode: Reply All (true) or Reply. Kept so a reply reopened from Drafts goes
    /// on in the mode it was written in (its ↩ ▾); nothing sent depends on it, so it isn't
    /// part of `contentHash`. False for anything that isn't a reply.
    public let repliesToAll: Bool

    public init(
        id: DraftID,
        accountID: AccountID,
        from: EmailAddress,
        to: [EmailAddress],
        cc: [EmailAddress],
        bcc: [EmailAddress],
        subject: String,
        bodyPlain: String,
        createdBy: String,
        aiGenerated: Bool,
        sourceThreadID: ThreadID?,
        inReplyTo: String? = nil,
        references: [String] = [],
        attachments: [DraftAttachment] = [],
        serverDraftUID: Int? = nil,
        serverDraftMailboxID: String? = nil,
        scheduledSendAt: Date? = nil,
        followUpAt: Date? = nil,
        followUpAlerts: Bool? = nil,
        recipientNames: [String: String] = [:],
        repliesToAll: Bool = false
    ) {
        self.id = id
        self.accountID = accountID
        self.from = from
        self.to = to
        self.cc = cc
        self.bcc = bcc
        self.subject = subject
        self.bodyPlain = bodyPlain
        self.bodyMarkdown = nil
        self.createdBy = createdBy
        self.aiGenerated = aiGenerated
        self.sourceThreadID = sourceThreadID
        self.inReplyTo = inReplyTo
        self.references = references
        self.attachments = attachments
        self.serverDraftUID = serverDraftUID
        self.serverDraftMailboxID = serverDraftMailboxID
        self.scheduledSendAt = scheduledSendAt
        self.followUpAt = followUpAt
        self.followUpAlerts = followUpAlerts
        self.recipientNames = Self.ownRecipientNames(recipientNames, recipients: to + cc + bcc)
        self.repliesToAll = repliesToAll
    }

    public init(
        id: DraftID,
        accountID: AccountID,
        from: EmailAddress,
        to: [EmailAddress],
        cc: [EmailAddress],
        bcc: [EmailAddress],
        subject: String,
        bodyPlain: String,
        bodyMarkdown: String?,
        createdBy: String,
        aiGenerated: Bool,
        sourceThreadID: ThreadID?,
        inReplyTo: String? = nil,
        references: [String] = [],
        attachments: [DraftAttachment] = [],
        serverDraftUID: Int? = nil,
        serverDraftMailboxID: String? = nil,
        scheduledSendAt: Date? = nil,
        followUpAt: Date? = nil,
        followUpAlerts: Bool? = nil,
        recipientNames: [String: String] = [:],
        repliesToAll: Bool = false
    ) {
        self.id = id
        self.accountID = accountID
        self.from = from
        self.to = to
        self.cc = cc
        self.bcc = bcc
        self.subject = subject
        self.bodyPlain = bodyPlain
        self.bodyMarkdown = bodyMarkdown
        self.createdBy = createdBy
        self.aiGenerated = aiGenerated
        self.sourceThreadID = sourceThreadID
        self.inReplyTo = inReplyTo
        self.references = references
        self.attachments = attachments
        self.serverDraftUID = serverDraftUID
        self.serverDraftMailboxID = serverDraftMailboxID
        self.scheduledSendAt = scheduledSendAt
        self.followUpAt = followUpAt
        self.followUpAlerts = followUpAlerts
        self.recipientNames = Self.ownRecipientNames(recipientNames, recipients: to + cc + bcc)
        self.repliesToAll = repliesToAll
    }

    public init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        self.init(
            id: try container.decode(DraftID.self, forKey: .id),
            accountID: try container.decode(AccountID.self, forKey: .accountID),
            from: try container.decode(EmailAddress.self, forKey: .from),
            to: try container.decode([EmailAddress].self, forKey: .to),
            cc: try container.decodeIfPresent([EmailAddress].self, forKey: .cc) ?? [],
            bcc: try container.decodeIfPresent([EmailAddress].self, forKey: .bcc) ?? [],
            subject: try container.decode(String.self, forKey: .subject),
            bodyPlain: try container.decode(String.self, forKey: .bodyPlain),
            bodyMarkdown: try container.decodeIfPresent(String.self, forKey: .bodyMarkdown),
            createdBy: try container.decode(String.self, forKey: .createdBy),
            aiGenerated: try container.decode(Bool.self, forKey: .aiGenerated),
            sourceThreadID: try container.decodeIfPresent(ThreadID.self, forKey: .sourceThreadID),
            inReplyTo: try container.decodeIfPresent(String.self, forKey: .inReplyTo),
            references: try container.decodeIfPresent([String].self, forKey: .references) ?? [],
            attachments: try container.decodeIfPresent([DraftAttachment].self, forKey: .attachments) ?? [],
            serverDraftUID: try container.decodeIfPresent(Int.self, forKey: .serverDraftUID),
            serverDraftMailboxID: try container.decodeIfPresent(String.self, forKey: .serverDraftMailboxID),
            scheduledSendAt: try container.decodeIfPresent(Date.self, forKey: .scheduledSendAt),
            followUpAt: try container.decodeIfPresent(Date.self, forKey: .followUpAt),
            followUpAlerts: try container.decodeIfPresent(Bool.self, forKey: .followUpAlerts),
            recipientNames: try container.decodeIfPresent([String: String].self, forKey: .recipientNames) ?? [:],
            repliesToAll: try container.decodeIfPresent(Bool.self, forKey: .repliesToAll) ?? false
        )
    }

    public func encode(to encoder: Encoder) throws {
        var container = encoder.container(keyedBy: CodingKeys.self)
        try container.encode(id, forKey: .id)
        try container.encode(accountID, forKey: .accountID)
        try container.encode(from, forKey: .from)
        try container.encode(to, forKey: .to)
        try container.encode(cc, forKey: .cc)
        try container.encode(bcc, forKey: .bcc)
        try container.encode(subject, forKey: .subject)
        try container.encode(bodyPlain, forKey: .bodyPlain)
        try container.encodeIfPresent(bodyMarkdown, forKey: .bodyMarkdown)
        try container.encode(createdBy, forKey: .createdBy)
        try container.encode(aiGenerated, forKey: .aiGenerated)
        try container.encodeIfPresent(sourceThreadID, forKey: .sourceThreadID)
        try container.encodeIfPresent(inReplyTo, forKey: .inReplyTo)
        if !references.isEmpty {
            try container.encode(references, forKey: .references)
        }
        try container.encode(attachments, forKey: .attachments)
        try container.encodeIfPresent(serverDraftUID, forKey: .serverDraftUID)
        try container.encodeIfPresent(serverDraftMailboxID, forKey: .serverDraftMailboxID)
        try container.encodeIfPresent(scheduledSendAt, forKey: .scheduledSendAt)
        try container.encodeIfPresent(followUpAt, forKey: .followUpAt)
        try container.encodeIfPresent(followUpAlerts, forKey: .followUpAlerts)
        // Left out when empty, so a draft without names encodes as it always did.
        if !recipientNames.isEmpty {
            try container.encode(recipientNames, forKey: .recipientNames)
        }
        // Left out for Reply, so every other draft encodes as it always did.
        if repliesToAll {
            try container.encode(true, forKey: .repliesToAll)
        }
    }

    /// The name written for `address`, if the draft has one.
    public func displayName(for address: EmailAddress) -> String? {
        recipientNames[address.rawValue.lowercased()]
    }

    /// `addresses` as the composer's fields show them: `Name <address>` where the draft has a
    /// name, else the address.
    public func displayRecipients(_ addresses: [EmailAddress]) -> [String] {
        addresses.map { MailboxHeaderFormat.displayForm(address: $0.rawValue, name: displayName(for: $0)) }
    }

    /// `names` limited to `recipients`, keyed lowercased, without blank names or a name that is
    /// just the address again.
    static func ownRecipientNames(_ names: [String: String], recipients: [EmailAddress]) -> [String: String] {
        guard !names.isEmpty else { return [:] }
        let lowered = Dictionary(names.map { ($0.key.lowercased(), $0.value) }, uniquingKeysWith: { first, _ in first })
        var kept: [String: String] = [:]
        for recipient in recipients {
            let key = recipient.rawValue.lowercased()
            guard let name = lowered[key].map(MailboxHeaderFormat.cleanedName), !name.isEmpty,
                  name.lowercased() != key else { continue }
            kept[key] = name
        }
        return kept
    }

    public var contentHash: String {
        ComposeContentHash.hash(
            from: from.rawValue,
            to: to.map(\.rawValue),
            cc: cc.map(\.rawValue),
            bcc: bcc.map(\.rawValue),
            subject: subject,
            bodyPlain: bodyPlain,
            bodyMarkdown: bodyMarkdown,
            aiGenerated: aiGenerated,
            sourceThreadID: sourceThreadID?.rawValue,
            inReplyTo: inReplyTo,
            references: references,
            attachmentContentComponents: attachments.map(\.contentHashComponent),
            recipientNames: recipientNames
        )
    }

    public func validated() throws -> Draft {
        try DraftAttachmentContract.validate(attachments)
        return self
    }

    public func applying(_ patch: DraftPatch) -> Draft {
        Draft(
            id: id,
            accountID: accountID,
            from: patch.from ?? from,
            to: patch.to ?? to,
            cc: patch.cc ?? cc,
            bcc: patch.bcc ?? bcc,
            subject: patch.subject ?? subject,
            bodyPlain: patch.bodyPlain ?? bodyPlain,
            bodyMarkdown: patch.bodyMarkdown ?? bodyMarkdown,
            createdBy: createdBy,
            aiGenerated: patch.aiGenerated ?? aiGenerated,
            sourceThreadID: sourceThreadID,
            inReplyTo: inReplyTo,
            references: references,
            attachments: patch.attachments ?? attachments,
            serverDraftUID: serverDraftUID,
            serverDraftMailboxID: serverDraftMailboxID,
            scheduledSendAt: scheduledSendAt,
            followUpAt: followUpAt,
            followUpAlerts: followUpAlerts,
            recipientNames: recipientNames,
            repliesToAll: repliesToAll
        )
    }

    public func recordingServerDraft(uid: Int?, mailboxID: String) -> Draft {
        Draft(
            id: id,
            accountID: accountID,
            from: from,
            to: to,
            cc: cc,
            bcc: bcc,
            subject: subject,
            bodyPlain: bodyPlain,
            bodyMarkdown: bodyMarkdown,
            createdBy: createdBy,
            aiGenerated: aiGenerated,
            sourceThreadID: sourceThreadID,
            inReplyTo: inReplyTo,
            references: references,
            attachments: attachments,
            serverDraftUID: uid,
            serverDraftMailboxID: mailboxID,
            scheduledSendAt: scheduledSendAt,
            followUpAt: followUpAt,
            followUpAlerts: followUpAlerts,
            recipientNames: recipientNames,
            repliesToAll: repliesToAll
        )
    }

    /// This draft with a new schedule and reminder; content and identity unchanged.
    public func scheduling(sendAt: Date?, followUpAt: Date?, followUpAlerts: Bool?) -> Draft {
        Draft(
            id: id, accountID: accountID, from: from, to: to, cc: cc, bcc: bcc, subject: subject,
            bodyPlain: bodyPlain, bodyMarkdown: bodyMarkdown, createdBy: createdBy, aiGenerated: aiGenerated,
            sourceThreadID: sourceThreadID, inReplyTo: inReplyTo, references: references, attachments: attachments,
            serverDraftUID: serverDraftUID, serverDraftMailboxID: serverDraftMailboxID,
            scheduledSendAt: sendAt, followUpAt: followUpAt, followUpAlerts: followUpAlerts,
            recipientNames: recipientNames,
            repliesToAll: repliesToAll
        )
    }
}

public struct DraftPatch: Equatable, Sendable {
    public let from: EmailAddress?
    public let to: [EmailAddress]?
    public let cc: [EmailAddress]?
    public let bcc: [EmailAddress]?
    public let subject: String?
    public let bodyPlain: String?
    public let bodyMarkdown: String?
    public let aiGenerated: Bool?
    public let attachments: [DraftAttachment]?

    public init(
        from: EmailAddress? = nil,
        to: [EmailAddress]? = nil,
        cc: [EmailAddress]? = nil,
        bcc: [EmailAddress]? = nil,
        subject: String? = nil,
        bodyPlain: String? = nil,
        aiGenerated: Bool? = nil,
        attachments: [DraftAttachment]? = nil
    ) {
        self.from = from
        self.to = to
        self.cc = cc
        self.bcc = bcc
        self.subject = subject
        self.bodyPlain = bodyPlain
        self.bodyMarkdown = nil
        self.aiGenerated = aiGenerated
        self.attachments = attachments
    }

    public init(
        from: EmailAddress? = nil,
        to: [EmailAddress]? = nil,
        cc: [EmailAddress]? = nil,
        bcc: [EmailAddress]? = nil,
        subject: String? = nil,
        bodyPlain: String? = nil,
        bodyMarkdown: String?,
        aiGenerated: Bool? = nil,
        attachments: [DraftAttachment]? = nil
    ) {
        self.from = from
        self.to = to
        self.cc = cc
        self.bcc = bcc
        self.subject = subject
        self.bodyPlain = bodyPlain
        self.bodyMarkdown = bodyMarkdown
        self.aiGenerated = aiGenerated
        self.attachments = attachments
    }
}

public enum ReplyAddressPolicy {
    public static func recipient(replyTo: EmailAddress?, from: EmailAddress) -> EmailAddress? {
        if let replyTo, isSafe(replyTo) {
            return replyTo
        }
        return isSafe(from) ? from : nil
    }

    public static func isSafe(_ address: EmailAddress) -> Bool {
        let rawAddress = address.rawValue.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !rawAddress.contains(where: \.isWhitespace) else { return false }

        let parts = rawAddress.split(separator: "@", omittingEmptySubsequences: false)
        guard parts.count == 2, !parts[0].isEmpty, !parts[1].isEmpty else { return false }

        return true
    }

    public static func isLikelyAutomated(_ address: EmailAddress) -> Bool {
        let rawAddress = address.rawValue.trimmingCharacters(in: .whitespacesAndNewlines)
        let localPart = rawAddress.split(separator: "@", maxSplits: 1).first.map(String.init)?.lowercased()
        let deniedLocalParts = Set([
            "noreply",
            "no-reply",
            "notifications",
            "notification",
            "mailer-daemon",
        ])
        return localPart.map(deniedLocalParts.contains) ?? false
    }
}

public extension ReplyAddressPolicy {
    /// The bare, lowercased address of "Name <address>" or "address".
    static func bareAddress(_ raw: String) -> String {
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        if let open = trimmed.lastIndex(of: "<"), let close = trimmed[open...].firstIndex(of: ">") {
            return trimmed[trimmed.index(after: open)..<close].trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        }
        return trimmed.lowercased()
    }

    /// The user's own message: sent from one of `ownAddresses` (bare, lowercased), or filed
    /// in a Sent folder (an alias the account doesn't list).
    static func isOwnMessage(sender: EmailAddress, ownAddresses: Set<String>, inSentFolder: Bool) -> Bool {
        inSentFolder || ownAddresses.contains(bareAddress(sender.rawValue))
    }

    /// Who a reply to the user's own message goes to: the people they wrote to, never
    /// themselves. Reply answers the original To; Reply All the original To and Cc, with Cc
    /// kept as Cc. When the To holds only the user, the people they copied are who they wrote to
    /// (Reply and Reply All both address them in To). When nobody else is on it (a note to
    /// self) the reply goes to the original To after all. Nil when the message had no To, so
    /// the caller replies as usual.
    static func ownMessageRecipients(
        replyAll: Bool, to: [EmailAddress], cc: [EmailAddress], ownAddresses: Set<String>
    ) -> (to: [EmailAddress], cc: [EmailAddress])? {
        var seen = Set<String>()
        func others(_ addresses: [EmailAddress]) -> [EmailAddress] {
            addresses.filter { address in
                let bare = bareAddress(address.rawValue)
                return isSafe(EmailAddress(bare)) && !ownAddresses.contains(bare) && seen.insert(bare).inserted
            }
        }
        let toOthers = others(to)
        let ccOthers = others(cc)
        if toOthers.isEmpty {
            // You wrote to yourself and copied others: those are the people you wrote to, and
            // they go in To so the reply never has an empty To.
            if !ccOthers.isEmpty { return (ccOthers, []) }
            guard let yourself = to.first(where: { isSafe(EmailAddress(bareAddress($0.rawValue))) }) else { return nil }
            return ([yourself], [])
        }
        return (toOthers, replyAll ? ccOthers : [])
    }
}

public enum ReplyDraftKind: String, Codable, Equatable, Sendable {
    case reply
    case replyAll
    case forward
}

public struct ReplyDraftFactory: Sendable {
    public init() {}

    public func makeDraft(
        source: MessageSummary,
        account: Account,
        actor: Actor,
        id: DraftID
    ) throws -> Draft {
        try makeDraft(source: source, account: account, actor: actor, id: id, kind: .reply)
    }

    public func makeDraft(
        source: MessageSummary,
        account: Account,
        actor: Actor,
        id: DraftID,
        kind: ReplyDraftKind,
        ownAddresses: Set<String> = [],
        inSentFolder: Bool = false
    ) throws -> Draft {
        if kind == .forward {
            return Draft(
                id: id,
                accountID: account.id,
                from: account.email,
                to: [],
                cc: [],
                bcc: [],
                subject: prefixedSubject(source.subject, prefix: "Fwd:"),
                bodyPlain: quotedBody(source.body),
                bodyMarkdown: quotedBody(source.body),
                createdBy: actor.id,
                aiGenerated: false,
                sourceThreadID: source.threadID,
                inReplyTo: nil,
                references: []
            )
        }

        var to: [EmailAddress]
        var cc: [EmailAddress] = []
        let own = Set(ownAddresses.map { $0.lowercased() }).union([account.email.rawValue.lowercased()])
        if ReplyAddressPolicy.isOwnMessage(sender: source.from, ownAddresses: own, inSentFolder: inSentFolder),
           let recipients = ReplyAddressPolicy.ownMessageRecipients(
               replyAll: kind == .replyAll, to: source.to, cc: source.cc, ownAddresses: own
           ) {
            // Your own message: answer the people you wrote to.
            to = recipients.to
            cc = recipients.cc
        } else {
            guard let recipient = ReplyAddressPolicy.recipient(replyTo: source.replyTo, from: source.from) else {
                throw PlainpostError.validationFailed("This message does not have a safe reply address.")
            }
            to = [recipient]
            if kind == .replyAll {
                let localAddress = account.email.rawValue.lowercased()
                var seen = Set([localAddress])
                to = []
                if seen.insert(recipient.rawValue.lowercased()).inserted {
                    to.append(recipient)
                }
                for address in source.to where ReplyAddressPolicy.isSafe(address) {
                    if seen.insert(address.rawValue.lowercased()).inserted {
                        to.append(address)
                    }
                }
                for address in source.cc where ReplyAddressPolicy.isSafe(address) {
                    if seen.insert(address.rawValue.lowercased()).inserted {
                        cc.append(address)
                    }
                }
            }
        }

        var ancestry = source.references
        if ancestry.isEmpty,
           let parent = source.inReplyTo,
           isValidMessageIdentifier(parent) {
            ancestry.append(parent)
        }
        let references = orderedUnique(ancestry + [source.rfcMessageID].compactMap { $0 })
        return Draft(
            id: id,
            accountID: account.id,
            from: account.email,
            to: to,
            cc: cc,
            bcc: [],
            subject: prefixedSubject(source.subject, prefix: "Re:"),
            bodyPlain: "",
            bodyMarkdown: "",
            createdBy: actor.id,
            aiGenerated: false,
            sourceThreadID: source.threadID,
            inReplyTo: source.rfcMessageID,
            references: references
        )
    }

    private func prefixedSubject(_ subject: String, prefix: String) -> String {
        subject.range(of: prefix, options: [.anchored, .caseInsensitive]) == nil
            ? "\(prefix) \(subject)"
            : subject
    }

    private func quotedBody(_ body: String) -> String {
        body
            .replacingOccurrences(of: "\r\n", with: "\n")
            .replacingOccurrences(of: "\r", with: "\n")
            .components(separatedBy: "\n")
            .map { $0.isEmpty ? ">" : "> \($0)" }
            .joined(separator: "\n")
    }

    private func orderedUnique(_ values: [String]) -> [String] {
        var seen = Set<String>()
        return values.filter { seen.insert($0).inserted }
    }

    private func isValidMessageIdentifier(_ value: String) -> Bool {
        value.utf8.count <= 900
            && value.range(of: #"^<[^<>\s]+>$"#, options: .regularExpression) != nil
    }
}

public struct DraftAttachment: Equatable, Hashable, Codable, Sendable {
    public let id: String
    public let filename: String
    public let mimeType: String
    public let data: Data

    public init(id: String, filename: String, mimeType: String, data: Data) {
        self.id = id
        self.filename = filename
        self.mimeType = mimeType
        self.data = data
    }

    fileprivate var contentHashComponent: String {
        ComposeContentHash.attachmentComponent(
            id: id,
            filename: filename,
            mimeType: mimeType,
            data: data
        )
    }
}

public enum DraftAttachmentContract {
    public static let maximumCount = 10
    public static let maximumBytesPerAttachment = 2 * 1_024 * 1_024
    public static let maximumAggregateBytes = 8 * 1_024 * 1_024
    public static let maximumIDUTF8Length = 128
    public static let maximumFilenameUTF8Length = 255
    public static let maximumMIMETypeUTF8Length = 127
    private static let forbiddenFilenameBytes: Set<UInt8> = [0, 10, 13, 47, 92]

    public static func validate(_ attachments: [DraftAttachment]) throws {
        guard attachments.count <= maximumCount,
              Set(attachments.map(\.id)).count == attachments.count else {
            throw PlainpostError.validationFailed("The attachment list is invalid.")
        }

        var aggregateBytes = 0
        for attachment in attachments {
            guard !attachment.id.isEmpty,
                  attachment.id.utf8.count <= maximumIDUTF8Length,
                  !attachment.filename.isEmpty,
                  attachment.filename.utf8.count <= maximumFilenameUTF8Length,
                  attachment.filename != ".",
                  attachment.filename != "..",
                  attachment.filename.utf8.allSatisfy({ !forbiddenFilenameBytes.contains($0) }),
                  !attachment.mimeType.isEmpty,
                  attachment.mimeType.utf8.count <= maximumMIMETypeUTF8Length,
                  isValidMIMEType(attachment.mimeType),
                  attachment.data.count <= maximumBytesPerAttachment else {
                throw PlainpostError.validationFailed("An attachment is invalid.")
            }

            aggregateBytes += attachment.data.count
            guard aggregateBytes <= maximumAggregateBytes else {
                throw PlainpostError.validationFailed("Attachments exceed the draft size limit.")
            }
        }
    }

    private static func isValidMIMEType(_ value: String) -> Bool {
        let parts = value.utf8.split(separator: 47, omittingEmptySubsequences: false)
        let allowedPunctuation: Set<UInt8> = [33, 35, 36, 38, 94, 95, 46, 43, 45]
        let isAllowed: (UInt8) -> Bool = { byte in
            (48...57).contains(byte)
                || (65...90).contains(byte)
                || (97...122).contains(byte)
                || allowedPunctuation.contains(byte)
        }
        return parts.count == 2
            && parts.allSatisfy { !$0.isEmpty && $0.allSatisfy(isAllowed) }
    }
}

public struct RenderedMessage: Equatable, Sendable {
    public let headers: String
    public let body: String
    public let envelopeRecipients: [EmailAddress]

    public init(headers: String, body: String, envelopeRecipients: [EmailAddress]) {
        self.headers = headers
        self.body = body
        self.envelopeRecipients = envelopeRecipients
    }
}

public struct DraftRenderer: Sendable {
    /// The fixed Date header that Sync Node draft saves have always carried.
    /// The weekday is wrong for that date; it stays byte-for-byte as it was.
    public static let stableSaveDateHeader = "Thu, 08 Jul 2026 20:00:00 +0000"

    private let dateHeader: @Sendable () -> String

    public init(now: @escaping @Sendable () -> Date = Date.init) {
        self.dateHeader = { Self.dateHeaderValue(now()) }
    }

    public init(dateHeader: String) {
        self.dateHeader = { dateHeader }
    }

    public func render(_ draft: Draft) throws -> RenderedMessage {
        _ = try draft.validated()
        let recipientCount = draft.to.count + draft.cc.count + draft.bcc.count
        guard recipientCount > 0, recipientCount <= 256 else {
            throw PlainpostError.validationFailed("Draft must have between 1 and 256 recipients.")
        }
        try validateHeaderValue(draft.from.rawValue)
        try validateHeaderValue(draft.subject)
        try (draft.to + draft.cc + draft.bcc).forEach { try validateHeaderValue($0.rawValue) }
        // PRV-9: the draft ID goes into the Message-ID and the quoted boundaries, the Date header as it is.
        try Self.validateDraftID(draft.id.rawValue)
        let date = dateHeader()
        try Self.validateDateHeader(date)

        let sender = MailboxHeaderFormat.parts(of: draft.from.rawValue)
        var headerLines = [
            "From: \(MailboxHeaderFormat.headerMailbox(address: sender.address, name: sender.name))"
        ]
        headerLines.append(contentsOf: MailboxHeaderFormat.addressListLines(name: "To", mailboxes(draft.to, of: draft)))
        headerLines += [
            "Subject: \(encodedHeaderText(draft.subject, nameLength: "Subject: ".utf8.count))",
            "Date: \(date)",
            "Message-ID: <\(draft.id.rawValue)@plainpost.local>",
            "MIME-Version: 1.0"
        ]

        if !draft.cc.isEmpty {
            headerLines.append(contentsOf: MailboxHeaderFormat.addressListLines(name: "Cc", mailboxes(draft.cc, of: draft)))
        }

        if let inReplyTo = draft.inReplyTo {
            try validateMessageIdentifier(inReplyTo)
            headerLines.append("In-Reply-To: \(inReplyTo)")
        }
        if !draft.references.isEmpty {
            let references = orderedUnique(draft.references)
            try references.forEach(validateMessageIdentifier)
            headerLines.append(contentsOf: foldedHeaderLines(name: "References", values: references))
        }

        let body: String
        if let markdown = draft.bodyMarkdown {
            let plainText = draft.bodyPlain
            let html = MarkdownEmailRenderer.html(from: markdown)
            if draft.attachments.isEmpty {
                let boundary = "plainpost-alternative-\(draft.id.rawValue)"
                headerLines.append("Content-Type: multipart/alternative; boundary=\"\(boundary)\"")
                body = alternativeBody(plainText: plainText, html: html, boundary: boundary)
            } else {
                let boundary = "plainpost-mixed-\(draft.id.rawValue)"
                headerLines.append("Content-Type: multipart/mixed; boundary=\"\(boundary)\"")
                body = multipartBody(for: draft, plainText: plainText, html: html, boundary: boundary)
            }
        } else if draft.attachments.isEmpty {
            let text = OutgoingMIMEEncoding.textPart(draft.bodyPlain)
            headerLines.append("Content-Type: text/plain; charset=utf-8")
            headerLines.append("Content-Transfer-Encoding: \(text.transferEncoding)")
            body = text.body
        } else {
            let boundary = "plainpost-mixed-\(draft.id.rawValue)"
            headerLines.append("Content-Type: multipart/mixed; boundary=\"\(boundary)\"")
            body = multipartBody(for: draft, boundary: boundary)
        }

        return RenderedMessage(
            headers: headerLines.joined(separator: "\r\n"),
            body: body,
            // The envelope is bare addresses only, whatever names the headers carry.
            envelopeRecipients: (draft.to + draft.cc + draft.bcc).map { EmailAddress(MailboxHeaderFormat.parts(of: $0.rawValue).address) }
        )
    }

    /// `addresses` with the names the header writes: the draft's own, else one an older
    /// draft kept in the recipient itself (`Name <address>`).
    private func mailboxes(_ addresses: [EmailAddress], of draft: Draft) -> [(address: String, name: String?)] {
        addresses.map { recipient in
            let parts = MailboxHeaderFormat.parts(of: recipient.rawValue)
            return (parts.address, draft.displayName(for: recipient) ?? draft.displayName(for: EmailAddress(parts.address)) ?? parts.name)
        }
    }

    private func alternativeBody(plainText: String, html: String, boundary: String) -> String {
        (["--\(boundary)"] + textPart(plainText, contentType: "text/plain")
            + ["--\(boundary)"] + textPart(html, contentType: "text/html")
            + ["--\(boundary)--"]).joined(separator: "\r\n")
    }

    /// A text part's header lines, the blank line and its encoded content.
    private func textPart(_ text: String, contentType: String) -> [String] {
        let encoded = OutgoingMIMEEncoding.textPart(text)
        return [
            "Content-Type: \(contentType); charset=utf-8",
            "Content-Transfer-Encoding: \(encoded.transferEncoding)",
            "",
            encoded.body
        ]
    }

    private func multipartBody(
        for draft: Draft,
        plainText: String? = nil,
        html: String? = nil,
        boundary: String
    ) -> String {
        if let plainText, let html {
            // Neither boundary is a prefix of the other (RFC 2046 5.1.1): a reader that takes
            // `--plainpost-x` to start `--plainpost-x-alternative` lost the whole body.
            let alternativeBoundary = "plainpost-alternative-\(draft.id.rawValue)"
            var parts: [String] = [
                "--\(boundary)",
                "Content-Type: multipart/alternative; boundary=\"\(alternativeBoundary)\"",
                "",
                alternativeBody(plainText: plainText, html: html, boundary: alternativeBoundary)
            ]
            appendAttachments(draft.attachments, to: &parts, boundary: boundary)
            parts.append("--\(boundary)--")
            return parts.joined(separator: "\r\n")
        }
        var parts: [String] = ["--\(boundary)"] + textPart(draft.bodyPlain, contentType: "text/plain")

        appendAttachments(draft.attachments, to: &parts, boundary: boundary)
        parts.append("--\(boundary)--")
        return parts.joined(separator: "\r\n")
    }

    private func appendAttachments(_ attachments: [DraftAttachment], to parts: inout [String], boundary: String) {
        for attachment in attachments {
            let headers = OutgoingMIMEEncoding.attachmentHeaders(mimeType: attachment.mimeType, filename: attachment.filename)
            parts.append("--\(boundary)")
            parts.append(contentsOf: headers.contentType)
            parts.append("Content-Transfer-Encoding: base64")
            parts.append(contentsOf: headers.disposition)
            parts.append("")
            parts.append(OutgoingMIMEEncoding.base64Lines(attachment.data))
        }

    }

    private static func dateHeaderValue(_ date: Date) -> String {
        let formatter = DateFormatter()
        formatter.locale = Locale(identifier: "en_US_POSIX")
        formatter.timeZone = TimeZone(identifier: "UTC")
        formatter.dateFormat = "EEE, dd MMM yyyy HH:mm:ss Z"
        return formatter.string(from: date)
    }

    /// Non-ASCII header text goes out as RFC 2047 encoded words, so a server
    /// without SMTPUTF8 (Purelymail) still accepts it. Words are folded onto
    /// lines of at most 78 characters, and a character never splits across words.
    private func encodedHeaderText(_ value: String, nameLength: Int) -> String {
        guard value.unicodeScalars.contains(where: { $0.value > 0x7F }) else { return value }
        // `=?UTF-8?B?` and `?=` take 12 characters; base64 turns 3 bytes into 4.
        // A continuation line starts with a space; 45 bytes keep a word within 75.
        let firstWordBytes = max(3, (78 - nameLength - 12) / 4 * 3)
        let wordBytes = 45
        var words: [String] = []
        var chunk = Data()
        for character in value {
            let bytes = Data(String(character).utf8)
            let limit = words.isEmpty ? firstWordBytes : wordBytes
            if !chunk.isEmpty, chunk.count + bytes.count > limit {
                words.append("=?UTF-8?B?\(chunk.base64EncodedString())?=")
                chunk = Data()
            }
            chunk.append(bytes)
        }
        if !chunk.isEmpty {
            words.append("=?UTF-8?B?\(chunk.base64EncodedString())?=")
        }
        return words.joined(separator: "\r\n ")
    }

    private func validateHeaderValue(_ value: String) throws {
        if value.unicodeScalars.contains(where: { $0.value == 13 || $0.value == 10 }) {
            throw PlainpostError.validationFailed("Header values cannot contain CR or LF.")
        }
    }

    private func orderedUnique(_ values: [String]) -> [String] {
        var seen = Set<String>()
        return values.filter { seen.insert($0).inserted }
    }

    /// The ID grammar the apps generate (drf_<uuid>, drf_ai_<message or thread ID>, drf_browser_…): 1 to 512 UTF-8
    /// bytes of ASCII letters, digits, ".", "_" and "-", and non-ASCII characters other than controls and separators
    /// (a local message ID keeps the letters of its folder's name). The Go twin is core/mail/compose's validateDraftID.
    static func validateDraftID(_ id: String) throws {
        let length = id.utf8.count
        let valid = length > 0 && length <= 512 && id.unicodeScalars.allSatisfy { scalar in
            if scalar.isASCII {
                switch scalar.value {
                case 0x30...0x39, 0x41...0x5A, 0x61...0x7A, 0x2E, 0x5F, 0x2D: return true
                default: return false
                }
            }
            switch scalar.properties.generalCategory {
            case .control, .spaceSeparator, .lineSeparator, .paragraphSeparator: return false
            default: return true
            }
        }
        guard valid else { throw PlainpostError.validationFailed("Draft ID is not valid.") }
    }

    /// The RFC 5322 date-time the apps write ("Day, DD Mon YYYY HH:MM:SS +ZZZZ"), nothing else. The Go twin is
    /// core/mail/compose's validateDateHeader.
    static func validateDateHeader(_ value: String) throws {
        let pattern = #"\A(Mon|Tue|Wed|Thu|Fri|Sat|Sun), [0-9]{2} (Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) [0-9]{4} [0-9]{2}:[0-9]{2}:[0-9]{2} [+-][0-9]{4}\z"#
        guard value.range(of: pattern, options: .regularExpression) != nil else {
            throw PlainpostError.validationFailed("Date header is not valid.")
        }
    }

    private func validateMessageIdentifier(_ value: String) throws {
        try validateHeaderValue(value)
        guard value.utf8.count <= 900,
              value.range(of: #"^<[^<>\s]+>$"#, options: .regularExpression) != nil else {
            throw PlainpostError.validationFailed("Reply message identifiers are invalid.")
        }
    }

    private func foldedHeaderLines(name: String, values: [String], preferredLimit: Int = 78) -> [String] {
        let prefix = "\(name):"
        var lines: [String] = []
        var current = prefix
        for value in values {
            let candidate = "\(current) \(value)"
            if current != prefix, candidate.utf8.count > preferredLimit {
                lines.append(current)
                current = " \(value)"
            } else {
                current = candidate
            }
        }
        if current != prefix {
            lines.append(current)
        }
        return lines
    }
}
