import Foundation
import GRDB
import PlainpostCore
import PlainpostProtocolTypes
import PlainpostOperations
import PlainpostSecrets

// Audit, operation and artifact ownership reads of the store (phase 5 batch P5-r4). They run inside app-DB
// transactions and take that transaction's `Database`: the app DB's rows (accounts, jobs, rules, intents) are read on
// it, and the core's facts (messages, threads, labels, drafts, send requests, sources) through the core its
// connection attaches (`coreReads(attachedTo:)`; `MessageOwners`, `Drafts`, `SendRequests`, `MailSources`; the
// source fences are `CoreSourceFence`'s, P6-e).

extension SQLiteMailStore {
    /// The source an AI result is kept under. An operation that reads only the stored mail and
    /// keeps only local results (a translation, summary, answer, classification, a local reply
    /// draft or rewrite) runs for a Sync Node account's mirrored mail as for a Direct one's, at
    /// the generation it started under. A Smart Inbox run and an index rebuild keep the Direct
    /// source they started under.
    static func aiArtifactRequirement(_ input: PlainpostAIOperationInput) -> CoreSourceFence.Requirement {
        switch input.operation {
        case .summarizeThread, .summarizeMessage, .translateMessage, .answerThreadQuestion,
             .answerMailboxQuestion, .draftReply, .rewriteDraft, .classifyMessage:
            return .unchanged
        case .recategorizeInbox, .learnWritingStyle, .autoDraft:
            return .direct
        }
    }

    public func operationAccountID(
        forMessageID messageID: MessageID,
        explicitAccountID: AccountID?
    ) throws -> AccountID {
        try databasePool.read { database in
            let ownership = try Self.messageRelationOwnership(
                messageID: messageID.rawValue,
                explicitAccountID: explicitAccountID,
                database: database
            )
            guard ownership.kind == .account, let owner = ownership.owner else {
                throw PlainpostError.validationFailed("The message requires an explicit account context.")
            }
            return AccountID(owner)
        }
    }

    static func validateAccountDeletionJobPayload(
        kindRaw: String,
        payloadJSON: String,
        accountID: AccountID,
        database: Database
    ) throws {
        guard let kind = PlainpostOperationKind(rawValue: kindRaw) else {
            throw PlainpostError.validationFailed(
                "An account-owned durable job has an unknown kind."
            )
        }
        let explicit = OwnershipClassification.account(accountID.rawValue)
        let resolved: OwnershipClassification
        do {
            resolved = try operationOwnership(
                kind: kind,
                payloadJSON: payloadJSON,
                database: database,
                resolutionMode: .migration(explicit: explicit)
            )
        } catch let error as PlainpostError {
            throw error
        } catch {
            throw PlainpostError.validationFailed(
                "An account-owned durable job payload could not be decoded."
            )
        }
        guard resolved.kind == .account, resolved.owner == accountID.rawValue else {
            throw PlainpostError.validationFailed(
                "An account-owned durable job conflicts with its typed payload."
            )
        }
    }

    static func auditOwnership(
        action: String,
        targetType: String,
        targetID: String,
        database: Database
    ) throws -> OwnershipClassification {
        let knownGlobalTargets: Set<String> = [
            "search.maintenance.failed|mail_search",
            "node_mode.schema_unavailable|node_mode",
        ]
        if knownGlobalTargets.contains("\(action)|\(targetType)") {
            return .init(kind: .global, owner: nil)
        }
        if targetType == "account" {
            return .account(targetID)
        }
        if targetType == "mail_rule" {
            // The rules are the core's (P6-u3).
            guard let owner = try coreRuleScopes(attachedTo: database)[targetID] else {
                return .init(kind: .ambiguous, owner: nil)
            }
            return owner.map(OwnershipClassification.account)
                ?? .init(kind: .shared, owner: nil)
        }
        if targetType == "mail_label" {
            guard let label = try coreReads(attachedTo: database).messageOwners(.init(labelIDs: [targetID])).labels.first else {
                // Upserted in this transaction's core batch, not yet written by the core (P4-f1b).
                if let pending = pendingCoreLabel(targetID, database: database) {
                    return pending.scope.accountID.map { OwnershipClassification.account($0.rawValue) }
                        ?? .init(kind: .shared, owner: nil)
                }
                return .init(kind: .ambiguous, owner: nil)
            }
            return label.scopeAccountID.map(OwnershipClassification.account)
                ?? .init(kind: .shared, owner: nil)
        }
        if targetType == "message_label_assignment" {
            return try labelAssignmentOwner(targetID, database: database).map(OwnershipClassification.account)
                ?? .init(kind: .ambiguous, owner: nil)
        }
        switch targetType {
        case "message":
            return try messageRelationOwnership(
                messageID: targetID,
                explicitAccountID: nil,
                database: database
            )
        case "draft":
            return try optionalAccountOwnership(.draft, referenceID: targetID, database: database)
        case "send_request":
            return try optionalAccountOwnership(.sendRequest, referenceID: targetID, database: database)
        case "smart_inbox_reclassification":
            return try optionalJobOwnership(jobID: targetID, database: database)
                ?? .init(kind: .ambiguous, owner: nil)
        default:
            return .init(kind: .ambiguous, owner: nil)
        }
    }

    /// The account of a rule's label assignment, `<message>:<label>:rule:<rule>` (the ids may hold colons): the
    /// message's, when the label's and the rule's scopes allow it. Each way the target splits into a stored rule (the
    /// core's), a stored message and a stored label (the core) is tried; nil when none fits.
    private static func labelAssignmentOwner(_ targetID: String, database: Database) throws -> String? {
        let rules = try coreRuleScopes(attachedTo: database).sorted { $0.key < $1.key }
        var splits: [(message: String, label: String, ruleScope: String?)] = []
        for (ruleID, ruleScope) in rules {
            let suffix = ":rule:" + ruleID
            guard targetID.hasSuffix(suffix) else { continue }
            let prefix = targetID.dropLast(suffix.count)
            for colon in prefix.indices where prefix[colon] == ":" {
                splits.append((String(prefix[..<colon]), String(prefix[prefix.index(after: colon)...]), ruleScope))
            }
        }
        guard !splits.isEmpty else { return nil }
        let facts = try coreReads(attachedTo: database).messageOwners(.init(
            messageIDs: Array(Set(splits.map(\.message))).sorted(), labelIDs: Array(Set(splits.map(\.label))).sorted()
        ))
        let messages = Dictionary(facts.messages.map { ($0.id, $0) }, uniquingKeysWith: { first, _ in first })
        let labels = Dictionary(facts.labels.map { ($0.id, $0) }, uniquingKeysWith: { first, _ in first })
        for split in splits {
            guard let message = messages[split.message], let label = labels[split.label] else { continue }
            let account = message.accountID
            guard label.scopeAccountID == nil || label.scopeAccountID == account,
                  split.ruleScope == nil || split.ruleScope == account else { continue }
            return account
        }
        return nil
    }

    /// A record whose owning account an operation or audit entry resolves to.
    enum OwnedRecord {
        case thread, draft, sendRequest, account
    }

    /// The owner of `id`: a thread's account, a draft's or send request's owner (the core), an account's own id (the
    /// core's registry). Nil when it isn't stored or names no owner.
    static func recordOwner(_ record: OwnedRecord, id: String, database: Database) throws -> String? {
        switch record {
        case .thread:
            return try coreReads(attachedTo: database).messageOwners(.init(threadIDs: [id])).threads.first?.accountID
        case .draft:
            return try coreReads(attachedTo: database).drafts(.init(ids: [id])).first?.ownerAccountID
        case .sendRequest:
            return try coreReads(attachedTo: database).sendRequests(.init(ids: [id])).first?.ownerAccountID
        case .account:
            return try registryHasAccount(id, in: database) ? id : nil
        }
    }

    static func operationOwnership(
        kind: PlainpostOperationKind,
        payloadJSON: String,
        database: Database,
        resolutionMode: OwnershipResolutionMode = .runtime
    ) throws -> OwnershipClassification {
        let data = Data(payloadJSON.utf8)
        switch kind {
        case .aiOperation:
            let input = try JSONDecoder().decode(PlainpostAIOperationInput.self, from: data)
            switch input.operation {
            case .recategorizeInbox:
                switch input.smartInboxRunRequest.scope {
                case .account(let accountID):
                    return try payloadAccountOwnership(
                        accountID, database: database, resolutionMode: resolutionMode
                    )
                case .allAccounts:
                    return .init(kind: .shared, owner: nil)
                }
            case .answerMailboxQuestion:
                switch input.retrievalScope ?? .allMail {
                case .allMail:
                    if let accountID = input.accountID {
                        return try payloadAccountOwnership(
                            accountID, database: database, resolutionMode: resolutionMode)
                    }
                    return .init(kind: .shared, owner: nil)
                case .activeConversation:
                    guard let key = input.activeConversationKey, !key.isEmpty else {
                        throw PlainpostError.validationFailed("The active conversation owner could not be resolved.")
                    }
                    if let accountID = input.accountID {
                        _ = try payloadAccountOwnership(
                            accountID, database: database, resolutionMode: resolutionMode)
                    }
                    let owner = try requiredConversationOwnerAccountID(
                        forConversationKey: key,
                        selectedAccountID: input.accountID?.rawValue,
                        database: database)
                    if let accountID = input.accountID {
                        guard owner == accountID.rawValue else {
                            throw PlainpostError.permissionDenied("The active conversation belongs to another account.")
                        }
                    }
                    return .account(owner)
                }
            case .summarizeThread, .answerThreadQuestion:
                return try conversationOperationOwnership(
                    input: input,
                    requiredKind: nil,
                    database: database,
                    resolutionMode: resolutionMode
                )
            case .draftReply:
                return try conversationOperationOwnership(
                    input: input,
                    requiredKind: nil,
                    database: database,
                    resolutionMode: resolutionMode
                )
            case .summarizeMessage, .translateMessage, .classifyMessage:
                return try conversationOperationOwnership(
                    input: input,
                    requiredKind: .message,
                    database: database,
                    resolutionMode: resolutionMode
                )
            case .rewriteDraft:
                let draftExists = try !coreReads(attachedTo: database).drafts(.init(ids: [input.recordID])).isEmpty
                if !draftExists,
                   input.accountID == nil,
                   case .migration(let storedDescriptor?) = resolutionMode,
                   storedDescriptor.kind == .account,
                   storedDescriptor.owner != nil {
                    return storedDescriptor
                }
                return try relationalOperationOwnership(
                    .draft, referenceID: input.recordID, payloadAccountID: input.accountID,
                    database: database, resolutionMode: resolutionMode
                )
            case .learnWritingStyle:
                // One style for the user, learned from every account's sent mail.
                return .init(kind: .shared, owner: nil)
            case .autoDraft:
                // Direct and Sync Node mail alike; the message names its account when the job runs.
                return .init(kind: .shared, owner: nil)
            }
        case .approvedDelivery, .denySend:
            let input = try JSONDecoder().decode(PlainpostApprovalDecisionInput.self, from: data)
            return .account(try requiredOwnerAccountID(.sendRequest, referenceID: input.requestID.rawValue, database: database))
        }
    }

    private static func requiredConversationOwnerAccountID(
        forConversationKey key: String,
        selectedAccountID: String? = nil,
        database: Database
    ) throws -> String {
        if key.hasPrefix("message_") {
            return try requiredMessageRelationOwner(
                messageID: String(key.dropFirst("message_".count)), database: database
            )
        }
        // A thread key: its row's account and its messages'; a legacy subject group: every message's whose normalized
        // subject matches (the core's `MessageOwners`).
        let owners = try coreReads(attachedTo: database).messageOwners(.init(conversations: [.init(key: key)]))
            .conversations.first?.owners ?? []
        let matchingOwners = selectedAccountID.map { selected in
            owners.filter { $0 == selected }
        } ?? owners
        guard matchingOwners.count == 1, let owner = matchingOwners.first else {
            throw PlainpostError.validationFailed("The active conversation owner could not be resolved.")
        }
        return owner
    }

    static func requiredMessageRelationOwner(
        messageID: String,
        database: Database
    ) throws -> String {
        let ownership = try messageRelationOwnership(
            messageID: messageID,
            explicitAccountID: nil,
            database: database
        )
        guard ownership.kind == .account, let owner = ownership.owner else {
            throw PlainpostError.validationFailed("The operation owner could not be resolved.")
        }
        return owner
    }

    private static func conversationOperationOwnership(
        input: PlainpostAIOperationInput,
        requiredKind: PlainpostAIConversationReferenceKind?,
        database: Database,
        resolutionMode: OwnershipResolutionMode
    ) throws -> OwnershipClassification {
        if let referenceKind = input.conversationReferenceKind {
            if let requiredKind, referenceKind != requiredKind {
                throw PlainpostError.validationFailed("The AI operation conversation reference kind is invalid.")
            }
            if case .runtime = resolutionMode, input.accountID == nil {
                throw PlainpostError.validationFailed("A new AI conversation operation requires an account context.")
            }
            switch referenceKind {
            case .thread:
                return try relationalOperationOwnership(
                    .thread,
                    referenceID: input.recordID,
                    payloadAccountID: input.accountID,
                    database: database,
                    resolutionMode: resolutionMode
                )
            case .message:
                return try messageRelationOwnership(
                    messageID: input.recordID,
                    explicitAccountID: input.accountID,
                    database: database,
                    resolutionMode: resolutionMode
                )
            }
        }

        guard case .migration(let explicit) = resolutionMode else {
            throw PlainpostError.validationFailed("A new AI conversation operation requires an explicit reference kind.")
        }
        let stored = try coreReads(attachedTo: database).messageOwners(.init(messageIDs: [input.recordID], threadIDs: [input.recordID]))
        let threadExists = !stored.threads.isEmpty
        let messageExists = !stored.messages.isEmpty
        guard threadExists != messageExists else {
            if !threadExists,
               input.accountID == nil,
               let explicit,
               explicit.kind == .account,
               let owner = explicit.owner {
                return try payloadAccountOwnership(
                    AccountID(owner), database: database, resolutionMode: resolutionMode
                )
            }
            throw PlainpostError.validationFailed("A legacy AI conversation reference is ambiguous.")
        }
        if threadExists {
            return try relationalOperationOwnership(
                .thread,
                referenceID: input.recordID,
                payloadAccountID: input.accountID,
                database: database,
                resolutionMode: resolutionMode
            )
        }
        return try messageRelationOwnership(
            messageID: input.recordID,
            explicitAccountID: input.accountID,
            database: database,
            resolutionMode: resolutionMode
        )
    }

    static func messageRelationOwnership(
        messageID: String,
        explicitAccountID: AccountID?,
        database: Database,
        resolutionMode: OwnershipResolutionMode = .runtime
    ) throws -> OwnershipClassification {
        guard let message = try coreReads(attachedTo: database).messageOwner(messageID) else {
            if let explicitAccountID,
               case .migration = resolutionMode {
                return try payloadAccountOwnership(
                    explicitAccountID,
                    database: database,
                    resolutionMode: resolutionMode
                )
            }
            throw PlainpostError.validationFailed("The operation owner could not be resolved.")
        }
        // The accounts holding a copy, then the message's own and its thread's (each once, in order).
        let membershipOwners = Array(Set(message.memberships.map(\.accountID))).sorted()
        let fallbackOwners = Array(Set([message.accountID, message.threadAccountID].compactMap { $0 })).sorted()
        if let explicitAccountID {
            _ = try payloadAccountOwnership(
                explicitAccountID, database: database, resolutionMode: resolutionMode
            )
            let explicit = explicitAccountID.rawValue
            let matches = membershipOwners.isEmpty
                ? Set(fallbackOwners) == Set([explicit])
                : membershipOwners.contains(explicit)
            guard matches else {
                throw PlainpostError.validationFailed("The message does not belong to the explicit account context.")
            }
            return .account(explicit)
        }
        let candidates = membershipOwners.isEmpty ? fallbackOwners : membershipOwners
        guard !candidates.isEmpty else {
            throw PlainpostError.validationFailed("The operation owner could not be resolved.")
        }
        if Set(candidates).count > 1 { return .init(kind: .shared, owner: nil) }
        guard let owner = candidates.first,
              fallbackOwners.allSatisfy({ $0 == owner }) else {
            return .init(kind: .shared, owner: nil)
        }
        return .account(owner)
    }

    enum OwnershipResolutionMode {
        case runtime
        case migration(explicit: OwnershipClassification?)
    }

    static func payloadAccountOwnership(
        _ accountID: AccountID,
        database: Database,
        resolutionMode: OwnershipResolutionMode
    ) throws -> OwnershipClassification {
        let raw = accountID.rawValue
        if try registryHasAccount(raw, in: database) {
            return .account(raw)
        }
        if case .migration(let explicit?) = resolutionMode,
           explicit.kind == .account,
           explicit.owner == raw {
            return .account(raw)
        }
        throw PlainpostError.validationFailed("The operation account is unavailable.")
    }

    private static func relationalOperationOwnership(
        _ record: OwnedRecord,
        referenceID: String,
        payloadAccountID: AccountID?,
        database: Database,
        resolutionMode: OwnershipResolutionMode
    ) throws -> OwnershipClassification {
        if let owner = try recordOwner(record, id: referenceID, database: database) {
            if let payloadAccountID, payloadAccountID.rawValue != owner {
                throw PlainpostError.validationFailed("The operation account context conflicts with its referenced record.")
            }
            return try payloadAccountOwnership(
                AccountID(owner), database: database, resolutionMode: resolutionMode
            )
        }
        if let payloadAccountID,
           case .migration = resolutionMode {
            return try payloadAccountOwnership(
                payloadAccountID,
                database: database,
                resolutionMode: resolutionMode
            )
        }
        throw PlainpostError.validationFailed("The operation owner could not be resolved.")
    }

    private static func requiredOwnerAccountID(
        _ record: OwnedRecord,
        referenceID: String,
        database: Database
    ) throws -> String {
        guard let owner = try recordOwner(record, id: referenceID, database: database) else {
            throw PlainpostError.validationFailed("The operation owner could not be resolved.")
        }
        return owner
    }

    private static func optionalAccountOwnership(
        _ record: OwnedRecord,
        referenceID: String,
        database: Database
    ) throws -> OwnershipClassification {
        try recordOwner(record, id: referenceID, database: database).map(OwnershipClassification.account)
            ?? .init(kind: .ambiguous, owner: nil)
    }

    private static func optionalJobOwnership(
        jobID: String,
        database: Database
    ) throws -> OwnershipClassification? {
        guard let row = try Row.fetchOne(
            database,
            sql: "SELECT owner_account_id, ownership_kind FROM durable_jobs WHERE id = ?",
            arguments: [jobID]
        ) else { return nil }
        guard let kind = PersistedOwnershipKind(rawValue: row["ownership_kind"] as String) else {
            throw PlainpostError.validationFailed("The job ownership descriptor is invalid.")
        }
        let owner: String? = row["owner_account_id"]
        guard (kind == .account && owner != nil) || (kind != .account && owner == nil) else {
            throw PlainpostError.validationFailed("The job ownership descriptor is invalid.")
        }
        return OwnershipClassification(kind: kind, owner: owner)
    }

    static func requiredJobOwnership(
        jobID: String,
        database: Database
    ) throws -> OwnershipClassification {
        guard let ownership = try optionalJobOwnership(jobID: jobID, database: database) else {
            throw PlainpostError.validationFailed("The artifact job is unavailable.")
        }
        return ownership
    }

    static func canonicalMailboxFlagMembership(
        messageID: MessageID,
        accountID: AccountID,
        database: Database
    ) throws -> MailboxMessageMembership {
        // The account's copy in the message's own folder (folder names compared as SQLite's NOCASE does: ASCII only).
        let message = try coreReads(attachedTo: database).messageOwner(messageID.rawValue)
        let rows = (message?.memberships ?? []).filter { membership in
            guard let message else { return false }
            return membership.accountID == accountID.rawValue
                && asciiCaseInsensitiveEqual(membership.mailboxPath, message.mailboxPath)
                && (message.accountID == nil || message.accountID == membership.accountID)
        }
        guard rows.count == 1, let row = rows.first else {
            throw PlainpostError.validationFailed(
                "The canonical mailbox flag membership is unavailable or ambiguous."
            )
        }
        return MailboxMessageMembership(
            accountID: AccountID(row.accountID),
            mailboxPath: row.mailboxPath,
            uidValidity: row.uidValidity,
            uid: row.uid,
            messageID: messageID
        )
    }

    /// `a = b COLLATE NOCASE`: equal once ASCII letters are folded.
    static func asciiCaseInsensitiveEqual(_ a: String, _ b: String) -> Bool {
        func folded(_ value: String) -> [UInt8] { value.utf8.map { (65...90).contains($0) ? $0 + 32 : $0 } }
        return folded(a) == folded(b)
    }

    static func artifactRecordOwnership(
        kind: String,
        recordID: String,
        database: Database
    ) throws -> OwnershipClassification? {
        if kind == "inbox-sync" {
            let ownership = try optionalAccountOwnership(.account, referenceID: recordID, database: database)
            return ownership.kind == .account ? ownership : nil
        }
        guard let operation = PlainpostAIOperationKind(rawValue: kind) else { return nil }
        switch operation {
        case .summarizeThread, .answerThreadQuestion, .draftReply:
            return try? OwnershipClassification.account(requiredConversationOwnerAccountID(
                forConversationKey: recordID,
                database: database
            ))
        case .summarizeMessage, .translateMessage, .classifyMessage:
            return try? OwnershipClassification.account(requiredMessageRelationOwner(
                messageID: recordID, database: database
            ))
        case .rewriteDraft:
            let ownership = try optionalAccountOwnership(.draft, referenceID: recordID, database: database)
            return ownership.kind == .account ? ownership : nil
        case .answerMailboxQuestion:
            let ownership = try optionalAccountOwnership(.account, referenceID: recordID, database: database)
            return ownership.kind == .account ? ownership : nil
        case .recategorizeInbox, .learnWritingStyle, .autoDraft:
            return nil
        }
    }

    static func validateResultArtifactOwnership(
        database: Database,
        jobID: String,
        resultArtifactID: String?
    ) throws {
        guard let resultArtifactID else { return }
        guard let row = try Row.fetchOne(
            database,
            sql: """
                SELECT j.owner_account_id job_owner, j.ownership_kind job_kind,
                       a.owner_account_id artifact_owner, a.ownership_kind artifact_kind
                FROM durable_jobs j
                JOIN durable_operation_artifacts a ON a.id = ?
                WHERE j.id = ?
                """,
            arguments: [resultArtifactID, jobID]
        ) else {
            throw PlainpostError.validationFailed("The result artifact is unavailable.")
        }
        let jobOwner: String? = row["job_owner"]
        let artifactOwner: String? = row["artifact_owner"]
        let jobKind: String = row["job_kind"]
        let artifactKind: String = row["artifact_kind"]
        guard jobOwner == artifactOwner, jobKind == artifactKind else {
            throw PlainpostError.validationFailed("The result artifact ownership conflicts with its job.")
        }
    }

    enum PersistedOwnershipKind: String {
        case account, global, shared, ambiguous
    }

    struct OwnershipClassification {
        let kind: PersistedOwnershipKind
        let owner: String?

        static func account(_ owner: String?) -> Self {
            guard let owner else { return .init(kind: .ambiguous, owner: nil) }
            return .init(kind: .account, owner: owner)
        }
    }

    static func validateStoredOwnership(
        table: String,
        identity: String,
        storedOwner: String?,
        storedKindRaw: String,
        derived: OwnershipClassification?
    ) throws -> OwnershipClassification {
        guard let storedKind = PersistedOwnershipKind(rawValue: storedKindRaw) else {
            throw PlainpostError.validationFailed("\(table) \(identity) has an invalid ownership kind.")
        }
        if let storedOwner {
            guard storedKind == .account || storedKind == .ambiguous else {
                throw PlainpostError.validationFailed("\(table) \(identity) conflicts with its explicit owner.")
            }
            if let derived {
                guard derived.kind == .account, derived.owner == storedOwner else {
                    throw PlainpostError.validationFailed("\(table) \(identity) conflicts with its explicit owner.")
                }
            }
            return .account(storedOwner)
        }
        guard storedKind != .account else {
            throw PlainpostError.validationFailed("\(table) \(identity) has an account descriptor without an owner.")
        }
        if let derived { return derived }
        if storedKind == .global || storedKind == .shared {
            return OwnershipClassification(kind: storedKind, owner: nil)
        }
        return OwnershipClassification(kind: .ambiguous, owner: nil)
    }

    static func validateStoredArtifactOwnership(
        identity: String,
        storedOwner: String?,
        storedKindRaw: String,
        authoritative: OwnershipClassification?
    ) throws -> OwnershipClassification {
        guard let storedKind = PersistedOwnershipKind(rawValue: storedKindRaw) else {
            throw PlainpostError.validationFailed(
                "durable_operation_artifacts \(identity) has an invalid ownership kind."
            )
        }
        let normalizedStoredKind: PersistedOwnershipKind = storedOwner != nil && storedKind == .ambiguous
            ? .account
            : storedKind
        let stored = OwnershipClassification(kind: normalizedStoredKind, owner: storedOwner)
        let isValidStoredDescriptor = (normalizedStoredKind == .account && storedOwner != nil)
            || (normalizedStoredKind != .account && storedOwner == nil)
        guard isValidStoredDescriptor else {
            throw PlainpostError.validationFailed(
                "durable_operation_artifacts \(identity) has an invalid ownership descriptor."
            )
        }
        guard let authoritative else { return stored }
        if normalizedStoredKind == .ambiguous { return authoritative }
        guard stored.kind == authoritative.kind, stored.owner == authoritative.owner else {
            throw PlainpostError.validationFailed(
                "durable_operation_artifacts \(identity) conflicts with its authoritative owner."
            )
        }
        return stored
    }
}
