import CryptoKit
import Foundation
import GRDB
import PlainpostCore
import PlainpostOperations
import PlainpostProtocolTypes
import PlainpostSecrets

// Smart Inbox classification inputs and AI conversation/filter reads of the store (phase 5 batch P5-r6). The core
// answers the mail's half through the store's reader (`CoreReadClient+AIInputs`, decision 12); the app DB's half (the
// Smart Inbox policy, the classification cache and suppressions) stays here.

extension SQLiteMailStore {
    /// Rendering takes about 12 ms for 64 KB of HTML (Debug), and a pass reads every message's
    /// excerpt to compare fingerprints, so each is rendered once per process. NSCache is thread-safe.
    nonisolated(unsafe) private static let renderedExcerpts: NSCache<NSString, NSString> = {
        let cache = NSCache<NSString, NSString>()
        cache.countLimit = 50_000
        return cache
    }()

    /// The prompt's excerpt: the body's first 3,000 characters, or for HTML-only mail (a blank body) the text of the
    /// HTML's first 64 KB. The core sends a body's first 16,384 code points; when that cut leaves 3,000 characters or
    /// fewer (or the body is blank beside HTML), the whole body is read, so the excerpt is the one the full body gives.
    static func smartInboxExcerpt(_ input: CoreAPIV1.SmartInboxInput, client: CoreReadClient) throws -> String {
        var body = input.bodyText
        if input.bodyTextTruncated, input.excerptHTML != nil || body.count <= 3_000 {
            body = try client.messages(ids: [MessageID(input.message.id)]).first?.body ?? body
        }
        guard let html = input.excerptHTML else { return String(body.prefix(3_000)) }
        let key = "\(input.message.id)#\(html.utf8.count)" as NSString
        if let cached = renderedExcerpts.object(forKey: key) { return cached as String }
        let excerpt = String(EmailBodyRenderer.promptText(body: body, html: html, preview: "").prefix(3_000))
        renderedExcerpts.setObject(excerpt as NSString, forKey: key)
        return excerpt
    }

    static func classificationInput(
        _ input: CoreAPIV1.SmartInboxInput, client: CoreReadClient
    ) throws -> SmartInboxClassificationInput {
        SmartInboxClassificationInput(
            message: CoreReadMapping.listMessage(input.message),
            accountID: AccountID(input.accountID ?? ""),
            recipients: (input.toEmails + "\n" + input.ccEmails)
                .split(separator: "\n")
                .map { EmailAddress(String($0)) },
            bodyExcerpt: try smartInboxExcerpt(input, client: client)
        )
    }

    public func smartInboxClassificationInputs(
        scope: PlainpostSmartInboxRunScope
    ) throws -> [SmartInboxClassificationInput] {
        onSmartInboxClassificationInputRead?()
        let since = try databasePool.read { try Self.smartInboxMode(in: $0).newMailSince }
        return try smartInboxClassificationInputs(scope: scope, since: since)
    }

    /// The inputs under the Smart Inbox policy `database` reads (an app-DB transaction's own view of it).
    func smartInboxClassificationInputs(
        database: Database,
        scope: PlainpostSmartInboxRunScope
    ) throws -> [SmartInboxClassificationInput] {
        try smartInboxClassificationInputs(scope: scope, since: Self.smartInboxMode(in: database).newMailSince)
    }

    private func smartInboxClassificationInputs(
        scope: PlainpostSmartInboxRunScope, since: Date?
    ) throws -> [SmartInboxClassificationInput] {
        let client = try coreReads()
        var accountID: AccountID?
        if case .account(let scoped) = scope { accountID = scoped }
        return try client.smartInboxInputs(accountID: accountID, since: since?.timeIntervalSince1970)
            .map { try Self.classificationInput($0, client: client) }
    }

    /// One message's input, deleted or not; nil when it isn't stored.
    func smartInboxClassificationInput(messageID: String) throws -> SmartInboxClassificationInput? {
        onSmartInboxClassificationInputRead?()
        let client = try coreReads()
        return try client.smartInboxInputs(messageID: MessageID(messageID)).first
            .map { try Self.classificationInput($0, client: client) }
    }

    public func hasEligibleIncrementalSmartInboxWork(
        for input: PlainpostAIOperationInput
    ) throws -> Bool {
        let durableInput = try resolvedSmartInboxInput(input)
        let classifierDiscriminator = durableInput.resolvedSmartInboxClassifierIdentity.discriminator
        let classificationInputs = try smartInboxClassificationInputs(
            scope: durableInput.smartInboxRunRequest.scope
        )
        let catalogFingerprint = try smartInboxLabelCatalogSnapshot().fingerprint
        return try !eligibleIncrementalSmartInboxInputs(
            classificationInputs,
            classifierDiscriminator: classifierDiscriminator,
            catalogFingerprint: catalogFingerprint
        ).isEmpty
    }

    package func eligibleIncrementalSmartInboxInputs(
        _ classificationInputs: [SmartInboxClassificationInput],
        classifierDiscriminator: String,
        catalogFingerprint: String
    ) throws -> [SmartInboxClassificationInput] {
        try databasePool.read { database in
            try eligibleIncrementalSmartInboxInputs(
                database: database,
                classificationInputs: classificationInputs,
                classifierDiscriminator: classifierDiscriminator,
                catalogFingerprint: catalogFingerprint
            )
        }
    }

    func eligibleIncrementalSmartInboxInputs(
        database: Database,
        classificationInputs: [SmartInboxClassificationInput],
        classifierDiscriminator: String,
        catalogFingerprint: String
    ) throws -> [SmartInboxClassificationInput] {
        let cache = Dictionary(uniqueKeysWithValues: try Row.fetchAll(
            database,
            sql: "SELECT message_id, source_fingerprint FROM smart_inbox_classification_cache"
        ).map { row in
            (MessageID(row["message_id"]), row["source_fingerprint"] as String)
        })
        let suppressions = Dictionary(uniqueKeysWithValues: try Row.fetchAll(
            database,
            sql: """
                SELECT message_id, source_fingerprint, catalog_fingerprint,
                    classifier_discriminator
                FROM smart_inbox_failure_suppressions
                """
        ).map { row in
            (
                MessageID(row["message_id"]),
                (
                    sourceFingerprint: row["source_fingerprint"] as String,
                    catalogFingerprint: row["catalog_fingerprint"] as String,
                    classifierDiscriminator: row["classifier_discriminator"] as String
                )
            )
        })
        return classificationInputs.filter { classificationInput in
            let messageID = classificationInput.message.id
            let sourceFingerprint = SmartInboxClassificationFingerprint.message(
                classificationInput,
                classifierDiscriminator: classifierDiscriminator
            )
            guard cache[messageID] != sourceFingerprint else { return false }
            guard let suppression = suppressions[messageID] else { return true }
            return suppression.sourceFingerprint != sourceFingerprint
                || suppression.catalogFingerprint != catalogFingerprint
                || suppression.classifierDiscriminator != classifierDiscriminator
        }
    }

    public func aiConversationReference(
        messageID: MessageID?,
        threadID: ThreadID?,
        accountID: AccountID
    ) throws -> PlainpostAIConversationReference {
        try databasePool.read { database in
            _ = try Self.payloadAccountOwnership(
                accountID,
                database: database,
                resolutionMode: .runtime
            )
            if let messageID {
                _ = try Self.messageRelationOwnership(
                    messageID: messageID.rawValue,
                    explicitAccountID: accountID,
                    database: database
                )
            }
        }

        if let messageID {
            let stored = try coreReads().conversationReference(messageID: messageID, threadID: nil)
            let storedThreadID = stored.threadID
            if let threadID, threadID.rawValue != storedThreadID {
                let isCanonicalUnthreadedIdentity = storedThreadID == nil
                    && MailSearchStableIdentity.isMessageBackedThreadIdentity(
                        threadID.rawValue,
                        accountID: accountID,
                        messageID: messageID
                    )
                guard isCanonicalUnthreadedIdentity else {
                    throw PlainpostError.validationFailed(
                        "The requested thread does not match the message conversation."
                    )
                }
            }
            if let storedThreadID, stored.threadFound {
                guard stored.threadAccountID == accountID.rawValue else {
                    throw PlainpostError.validationFailed(
                        "The message thread does not belong to the explicit account context."
                    )
                }
                return PlainpostAIConversationReference(recordID: storedThreadID, kind: .thread)
            }
            return PlainpostAIConversationReference(recordID: messageID.rawValue, kind: .message)
        }

        guard let threadID else {
            throw PlainpostError.validationFailed("An AI conversation reference is required.")
        }
        let thread = try coreReads().conversationReference(messageID: nil, threadID: threadID)
        guard thread.threadFound, thread.threadAccountID == accountID.rawValue else {
            throw PlainpostError.validationFailed(
                "The thread does not belong to the explicit account context."
            )
        }
        return PlainpostAIConversationReference(recordID: threadID.rawValue, kind: .thread)
    }

    /// Ask Mail's filter as the core reads it. `.any` lists leave out Trash and Junk (`MailMailboxFilter.isTrashOrJunk`),
    /// judged here with each account's own folders: the mailboxes the copies are in, and for legacy messages without a
    /// copy, their own path under their effective account (none: no folders).
    private func knowledgeSelection(
        _ filter: MailKnowledgeFilter, accountID: AccountID?, client: CoreReadClient
    ) throws -> CoreAPIV1.KnowledgeSelection {
        let wire = CoreReadMapping.knowledgeFilter(filter)
        guard filter.mailbox == .any else { return .init(filter: wire) }
        let inUse = try client.knowledgeMailboxes(accountID: accountID)
        let folders = try client.mailboxes(
            accounts: accountID.map { .accounts([$0]) } ?? .all, limit: CoreAPIV1.mailboxesLimitMaximum
        )
        let foldersByAccount = Dictionary(grouping: folders) { $0.accountID.rawValue }
        func isTrashOrJunk(_ path: String, account: String?) -> Bool {
            let accountFolders = account.flatMap { foldersByAccount[$0] } ?? []
            let specialUse = accountFolders.first { $0.path == path }?.specialUse
            return MailMailboxFilter.isTrashOrJunk(path, specialUse: specialUse, accountMailboxes: accountFolders)
        }
        return .init(
            filter: wire,
            excludedMailboxes: inUse.inUse.filter { isTrashOrJunk($0.path, account: $0.accountID) },
            excludedLegacyMailboxes: inUse.legacy.filter { isTrashOrJunk($0.path, account: $0.accountID) }
        )
    }

    public func filteredMailCategoryCounts(
        _ filter: MailKnowledgeFilter, accountID: AccountID?
    ) throws -> [SmartCategory: Int] {
        let client = try coreReads()
        let counts = try client.knowledgeCounts(knowledgeSelection(filter, accountID: accountID, client: client), accountID: accountID)
        return counts.categories.reduce(into: [:]) { counts, row in
            counts[SmartCategory(rawValue: row.category) ?? .unknown, default: 0] += row.count
        }
    }

    public func conversationMessages(conversationKey: String, accountID: AccountID?) throws -> [MessageSummary] {
        try coreReads().messages(
            .init(kind: .conversation, accountID: accountID?.rawValue, conversationKey: conversationKey), order: .sentAt
        )
        .map { $0.withoutColumns(bcc: true) }
        .filter { MailThreading.listGroupKey(for: $0) == conversationKey }
    }

    public func filteredMailMessages(
        _ filter: MailKnowledgeFilter, accountID: AccountID?, limit: Int, bodies: Bool
    ) throws -> MailFilterResult {
        let client = try coreReads()
        let selection = try knowledgeSelection(filter, accountID: accountID, client: client)
        let total = try client.knowledgeCounts(selection, accountID: accountID).total
        let limit = max(0, min(limit, 1_000))
        let messages = limit == 0 ? [] : try client.messages(
            .init(kind: .knowledge, accountID: accountID?.rawValue, knowledge: selection), order: .newestFirst, limit: limit,
            bodies: bodies
        )
        return MailFilterResult(
            totalCount: total, messages: messages.map { $0.withoutColumns(bcc: true, listUnsubscribe: true) }
        )
    }

    public func accountMessageIDs(accountID: AccountID) throws -> Set<MessageID> {
        Set(try coreReads().messages(.init(kind: .owned, accountID: accountID.rawValue), order: .id, bodies: false).map(\.id))
    }
}
