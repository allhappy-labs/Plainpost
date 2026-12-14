import CryptoKit
import Foundation
import GRDB
import PlainpostCore
import PlainpostOperations
import PlainpostProtocolTypes

/// The app DB's part of deleting an account (core-account-registry design §2.5, CR-10): what the account owns here
/// (jobs, schedules, artifacts and audit entries by their ownership descriptors) and the Smart Inbox fix-ups of work
/// other accounts share (a rule run's are the core's `PurgeAccountMail`, #82). The core's `DeleteAccount` does the rest. An explicit deletion plans before the
/// core's part; `AccountJanitor` plans for an account the registry already dropped, which finds only the app DB's rows.
enum LocalAccountDeletion {
    enum ParentDisposition: Equatable, Sendable {
        case retain
        case delete
    }

    struct Plan: Equatable, Sendable {
        let accountID: AccountID
        let directDeletion: DirectDeletion
        let messageSurgeries: [MessageSurgery]
        let smartInboxSurgeries: [SmartInboxSurgery]
    }

    struct DirectDeletion: Equatable, Sendable {
        let mailboxIDs: [String]
        let threadIDs: [String]
        let draftIDs: [String]
        let sendRequestIDs: [String]
        let jobIDs: [String]
        let scheduleIDs: [String]
        let ruleIDs: [String]
        let labelIDs: [String]
        let artifactIDs: [String]
        let auditEntryIDs: [String]
    }

    struct MessageSurgery: Equatable, Sendable {
        enum Action: Equatable, Sendable {
            case deleteCanonical
            case preserveCanonical(
                accountID: AccountID,
                canonicalMailboxPath: String,
                detachFromThreadID: String?
            )
        }

        let messageID: String
        let targetMemberships: [MailboxMembership]
        let retainedMemberships: [RetainedMailboxMembership]
        let action: Action
    }

    struct MailboxMembership: Equatable, Sendable {
        let mailboxPath: String
        let uidValidity: Int
        let uid: Int
    }

    struct RetainedMailboxMembership: Equatable, Sendable {
        let accountID: AccountID
        let mailboxPath: String
        let uidValidity: Int
        let uid: Int
    }

    struct SmartInboxSurgery: Equatable, Sendable {
        struct ArtifactPreimage: Equatable, Sendable {
            let id: String
            let kind: String
            let recordID: String
            let payloadJSON: String
            let createdAt: Double
            let ownerAccountID: String?
            let ownershipKind: String
        }

        enum ResultArtifactDisposition: Equatable, Sendable {
            case none
            case rebuild(
                artifact: ArtifactPreimage,
                payload: PlainpostLocalAIArtifactPayload
            )
            case clearAndDelete(artifactID: String)
        }

        struct Progress: Equatable, Sendable {
            let total: Int
            let current: Int
            let categorized: Int
            let unchanged: Int
            let failed: Int
        }

        let jobID: String
        let parentDisposition: ParentDisposition
        let targetWorkOrdinals: [Int]
        let retainedWorkOrdinals: [Int]
        let workFingerprint: String
        let progress: Progress
        let retainedLabels: [MailLabelDefinition]
        let sourceCatalogFingerprint: String?
        let retainedCatalogFingerprint: String
        let resultArtifactDisposition: ResultArtifactDisposition
    }

    private struct SmartInboxWorkFingerprintEntry: Codable {
        let ordinal: Int
        let messageID: String
        let sourceFingerprint: String
        let state: String
        let category: String?
        let priority: String?
        let requiresAction: Bool?
        let confidence: Double?
        let errorMessage: String?
        let retryResetAttempt: Int
        let updatedAt: Double
        let labelMatchesJSON: String
        let catalogFingerprint: String
        let classifierDiscriminator: String
        let providerID: String
        let modelID: String?
        let writesEnrichedProjection: Bool
        let wasUpdated: Bool?
        let ownerAccountID: String?
        let ownershipKind: String
    }

    /// Where a table's ownership descriptors are checked: the core's from `AccountDeletionFacts.descriptorIssues`
    /// (never over the attach: a fact the core didn't send is an error), the app DB's here, in the plan's
    /// transaction.
    enum DescriptorCheck: Equatable, Sendable {
        case core
        case appDatabase
    }

    /// The tables whose rows carry an ownership descriptor, in the order deletion checks them. The core's three
    /// are drafts, send requests and rule run items.
    static let ownershipDescriptorTables: [(table: String, check: DescriptorCheck)] = [
        ("drafts", .core), ("send_requests", .core), ("durable_jobs", .appDatabase), ("operation_schedules", .appDatabase),
        ("durable_operation_artifacts", .appDatabase), ("smart_inbox_work_items", .appDatabase),
        ("mail_rule_run_items", .core), ("audit_entries", .appDatabase),
    ]

    /// A core table's descriptor issue, which the core's facts must carry.
    static func coreDescriptorIssue(
        _ table: String, in issues: [String: CoreAPIV1.DescriptorIssue]
    ) throws -> CoreAPIV1.DescriptorIssue {
        guard let issue = issues[table] else {
            throw PlainpostError.validationFailed(
                "Account deletion couldn't check ownership in \(table): the mail store didn't report it."
            )
        }
        return issue
    }

    /// The app DB's part of deleting `accountID`, read in `database`'s transaction. The caller checked the account
    /// is live where that matters (the core's registry, CR-10): the plan itself reads no account table.
    static func makePlan(
        accountID: AccountID,
        database: Database
    ) throws -> Plan {
        // What the plan reads of the core, in one read (`AccountDeletionFacts`, P5-r4); the app DB's rows are read
        // here, in `database`'s transaction.
        let facts = try SQLiteMailStore.coreReads(attachedTo: database).accountDeletionFacts(accountID: accountID.rawValue)
        let coreIssues = Dictionary(facts.descriptorIssues.map { ($0.table, $0) }, uniquingKeysWith: { first, _ in first })

        for (table, check) in ownershipDescriptorTables {
            if check == .core {
                let issue = try coreDescriptorIssue(table, in: coreIssues)
                if issue.ambiguous {
                    throw PlainpostError.validationFailed(
                        "Account deletion is blocked by ambiguous local ownership in \(table)."
                    )
                }
                if issue.invalid {
                    throw PlainpostError.validationFailed(
                        "Account deletion is blocked by an invalid ownership descriptor in \(table)."
                    )
                }
                continue
            }
            if try Bool.fetchOne(
                database,
                sql: "SELECT EXISTS(SELECT 1 FROM \(table) WHERE ownership_kind = 'ambiguous')"
            ) == true {
                throw PlainpostError.validationFailed(
                    "Account deletion is blocked by ambiguous local ownership in \(table)."
                )
            }
            if try Bool.fetchOne(
                database,
                sql: """
                    SELECT EXISTS(
                        SELECT 1 FROM \(table)
                        WHERE NOT (
                            (ownership_kind = 'account' AND owner_account_id IS NOT NULL)
                            OR
                            (ownership_kind IN ('global', 'shared', 'ambiguous')
                             AND owner_account_id IS NULL)
                        )
                    )
                    """
            ) == true {
                throw PlainpostError.validationFailed(
                    "Account deletion is blocked by an invalid ownership descriptor in \(table)."
                )
            }
        }

        let mailboxIDs = facts.mailboxIDs
        let threadIDs = facts.threadIDs
        let draftIDs = try ownedDraftIDs(accountID: accountID, rows: facts.drafts)
        let sendRequestIDs = try ownedSendRequestIDs(
            draftIDs: Set(draftIDs),
            rows: facts.sendRequests
        )
        let jobIDs = try ownedJobIDs(accountID: accountID, database: database)
        let scheduleIDs = try ownedScheduleIDs(accountID: accountID, database: database)
        // The account's rules are the core's (P6-u3): its `PurgeAccountMail` deletes them.
        let ruleIDs = try SQLiteMailStore.coreRuleScopes(attachedTo: database)
            .filter { $0.value == accountID.rawValue }.keys.sorted()
        let labelIDs = facts.labelIDs
        let artifactIDs = try ownedIDs(
            table: "durable_operation_artifacts",
            accountID: accountID,
            database: database
        )
        let auditEntryIDs = try ownedIDs(
            table: "audit_entries",
            accountID: accountID,
            database: database
        )
        if facts.orphanMembership {
            throw PlainpostError.validationFailed(
                "A target mailbox membership references a missing canonical message."
            )
        }
        let retainedMailboxes = Dictionary(
            facts.retainedMailboxes.map { ($0.accountID, $0.mailboxes) }, uniquingKeysWith: { first, _ in first }
        )
        let targetThreadIDs = Set(threadIDs)
        let messageSurgeries = try facts.messages.map { message -> MessageSurgery in
            let messageID = message.id
            let canonicalAccountID = message.accountID
            let threadID = message.threadID
            let currentCanonicalMailboxPath = message.mailboxPath
            let memberships = message.memberships
            let targetMemberships = memberships.compactMap { membership -> MailboxMembership? in
                guard membership.accountID == accountID.rawValue else { return nil }
                return MailboxMembership(
                    mailboxPath: membership.mailboxPath,
                    uidValidity: membership.uidValidity,
                    uid: membership.uid
                )
            }
            let retainedMemberships = memberships.compactMap { membership -> RetainedMailboxMembership? in
                guard membership.accountID != accountID.rawValue else { return nil }
                return RetainedMailboxMembership(
                    accountID: AccountID(membership.accountID),
                    mailboxPath: membership.mailboxPath,
                    uidValidity: membership.uidValidity,
                    uid: membership.uid
                )
            }
            let retainedOwners = Set(retainedMemberships.map(\.accountID.rawValue))
            let action: MessageSurgery.Action
            if let retainedAccountID = retainedOwners.sorted().first {
                guard let retainedMembership = retainedMemberships.first(where: {
                    $0.accountID.rawValue == retainedAccountID
                }) else {
                    throw PlainpostError.validationFailed(
                        "A retained canonical message has inconsistent mailbox ownership."
                    )
                }
                action = .preserveCanonical(
                    accountID: AccountID(retainedAccountID),
                    canonicalMailboxPath: retainedMembership.mailboxPath,
                    detachFromThreadID: try retainedThreadDetachment(
                        threadID: threadID,
                        threadOwner: message.threadAccountID,
                        retainedAccountID: retainedAccountID,
                        targetThreadIDs: targetThreadIDs
                    )
                )
            } else if canonicalAccountID != accountID.rawValue,
                      let canonicalAccountID,
                      !canonicalAccountID.isEmpty {
                action = .preserveCanonical(
                    accountID: AccountID(canonicalAccountID),
                    canonicalMailboxPath: try retainedCanonicalMailboxPath(
                        preferredPath: currentCanonicalMailboxPath,
                        mailboxes: retainedMailboxes[canonicalAccountID] ?? []
                    ),
                    detachFromThreadID: try retainedThreadDetachment(
                        threadID: threadID,
                        threadOwner: message.threadAccountID,
                        retainedAccountID: canonicalAccountID,
                        targetThreadIDs: targetThreadIDs
                    )
                )
            } else {
                action = .deleteCanonical
            }
            return MessageSurgery(
                messageID: messageID,
                targetMemberships: targetMemberships,
                retainedMemberships: retainedMemberships,
                action: action
            )
        }
        let smartInboxSurgeries = try makeSmartInboxSurgeries(
            accountID: accountID,
            database: database
        )
        let plannedDeletedJobIDs = Set(jobIDs).union(
            smartInboxSurgeries.compactMap {
                $0.parentDisposition == .delete ? $0.jobID : nil
            }
        )
        let plannedDeletedArtifactIDs = Set(artifactIDs).union(
            smartInboxSurgeries.compactMap { surgery in
                if case .clearAndDelete(let artifactID) = surgery.resultArtifactDisposition {
                    return artifactID
                }
                return nil
            }
        )
        let clearedArtifactReferences = Dictionary(
            uniqueKeysWithValues: smartInboxSurgeries.compactMap { surgery -> (String, String)? in
                if case .clearAndDelete(let artifactID) = surgery.resultArtifactDisposition {
                    return (surgery.jobID, artifactID)
                }
                return nil
            }
        )
        try validateArtifactReferences(
            deletedJobIDs: plannedDeletedJobIDs,
            deletedArtifactIDs: plannedDeletedArtifactIDs,
            clearedArtifactReferences: clearedArtifactReferences,
            database: database
        )
        return Plan(
            accountID: accountID,
            directDeletion: DirectDeletion(
                mailboxIDs: mailboxIDs,
                threadIDs: threadIDs,
                draftIDs: draftIDs,
                sendRequestIDs: sendRequestIDs,
                jobIDs: jobIDs,
                scheduleIDs: scheduleIDs,
                ruleIDs: ruleIDs,
                labelIDs: labelIDs,
                artifactIDs: artifactIDs,
                auditEntryIDs: auditEntryIDs
            ),
            messageSurgeries: messageSurgeries,
            smartInboxSurgeries: smartInboxSurgeries
        )
    }

    /// `threadOwner` is the account of the thread's row (the core's), nil when there is none.
    private static func retainedThreadDetachment(
        threadID: String?,
        threadOwner: String?,
        retainedAccountID: String,
        targetThreadIDs: Set<String>
    ) throws -> String? {
        guard let threadID else { return nil }
        if targetThreadIDs.contains(threadID) { return threadID }
        guard let threadOwner else {
            throw PlainpostError.validationFailed(
                "A retained canonical message references a missing thread."
            )
        }
        guard threadOwner == retainedAccountID else {
            throw PlainpostError.validationFailed(
                "A retained canonical message thread conflicts with its retained owner."
            )
        }
        return nil
    }

    /// The retained account's folder for a kept message: its current one when the account has it (compared
    /// bytewise), else the first by path bytewise, then id (`mailboxes` is in that order).
    private static func retainedCanonicalMailboxPath(
        preferredPath: String,
        mailboxes: [CoreAPIV1.MailboxPathRow]
    ) throws -> String {
        guard let mailboxPath = (mailboxes.first { Array($0.path.utf8) == Array(preferredPath.utf8) } ?? mailboxes.first)?.path
        else {
            throw PlainpostError.validationFailed(
                "A retained canonical message has no valid retained mailbox."
            )
        }
        return mailboxPath
    }

    #if DEBUG
    static func executeMessageSurgery(
        plan: Plan,
        database: Database
    ) throws {
        try validatePlan(
            plan,
            mismatchMessage: "Account deletion plan no longer matches persisted message ownership.",
            database: database
        )
        try applyMessageSurgery(plan: plan, database: database)
    }
    #endif

    static func executeSmartInboxSurgery(
        plan: Plan,
        database: Database
    ) throws {
        try validatePlan(
            plan,
            mismatchMessage: "Account deletion plan no longer matches persisted Smart Inbox ownership.",
            database: database
        )
        try applySmartInboxSurgery(plan: plan, database: database)
    }

    #if DEBUG
    static func executePlannedSurgeries(
        plan: Plan,
        database: Database
    ) throws {
        try validatePlan(
            plan,
            mismatchMessage: "Account deletion plan no longer matches persisted deletion state.",
            database: database
        )
        try purgeRuleRunItems(accountID: plan.accountID, database: database) {
            try applyMessageSurgery(plan: plan, database: database)
            try applySmartInboxSurgery(plan: plan, database: database)
        }
    }
    #endif

    /// Account deletion's Swift part once the core purged the moved tables (`PurgeAccountMail`,
    /// P4-f1b): `plan` was made before the purge, so only its Swift-owned parts are revalidated.
    /// The rows that keyed on a removed message or draft go (the cascades v109 dropped), a kept
    /// message loses its Auto Drafts, and the Smart Inbox parents are fixed as planned.
    static func executeSwiftOwnedSurgeries(
        plan: Plan,
        purge: CoreAccountMailPurge,
        database: Database
    ) throws {
        let current = try makePlan(accountID: plan.accountID, database: database)
        let swiftOwned = { (p: Plan) in
            [p.directDeletion.jobIDs, p.directDeletion.scheduleIDs, p.directDeletion.ruleIDs,
             p.directDeletion.artifactIDs, p.directDeletion.auditEntryIDs]
        }
        guard swiftOwned(current) == swiftOwned(plan), current.smartInboxSurgeries == plan.smartInboxSurgeries else {
            throw PlainpostError.validationFailed("Account deletion plan no longer matches persisted deletion state.")
        }
        let removed = purge.removedMessageIDs.map(\.rawValue)
        for table in SQLiteMailStore.messageKeyedSwiftTables + ["mail_embedding_chunks"] where try database.tableExists(table) {
            for id in removed {
                try database.execute(sql: "DELETE FROM \(table) WHERE message_id = ?", arguments: [id])
            }
        }
        // Written for the deleted account, in its voice and from its conversation.
        for id in purge.preservedMessageIDs {
            try database.execute(sql: "DELETE FROM auto_drafts WHERE message_id = ?", arguments: [id.rawValue])
        }
        for id in purge.draftIDs {
            try database.execute(sql: "DELETE FROM durable_job_produced_drafts WHERE draft_id = ?", arguments: [id.rawValue])
        }
        try applySmartInboxSurgery(plan: plan, database: database)
    }

    private static func validatePlan(
        _ plan: Plan,
        mismatchMessage: String,
        database: Database
    ) throws {
        let current = try makePlan(
            accountID: plan.accountID,
            database: database
        )
        guard current == plan else {
            throw PlainpostError.validationFailed(mismatchMessage)
        }
    }

    #if DEBUG
    private static func applyMessageSurgery(
        plan: Plan,
        database: Database
    ) throws {
        for surgery in plan.messageSurgeries {
            for membership in surgery.targetMemberships {
                try database.execute(
                    sql: """
                        DELETE FROM mailbox_messages
                        WHERE account_id = ? AND mailbox_path = ? COLLATE BINARY
                          AND uid_validity = ? AND uid = ? AND message_id = ?
                        """,
                    arguments: [
                        plan.accountID.rawValue,
                        membership.mailboxPath,
                        membership.uidValidity,
                        membership.uid,
                        surgery.messageID,
                    ]
                )
            }
        }

        for surgery in plan.messageSurgeries {
            switch surgery.action {
            case .deleteCanonical:
                try removeSearchProjection(messageID: surgery.messageID, database: database)
                try database.execute(
                    sql: "DELETE FROM mail_embedding_chunks WHERE message_id = ?",
                    arguments: [surgery.messageID]
                )
                try database.execute(
                    sql: "DELETE FROM mailbox_messages WHERE message_id = ?",
                    arguments: [surgery.messageID]
                )
                try database.execute(
                    sql: "DELETE FROM messages WHERE id = ?",
                    arguments: [surgery.messageID]
                )

            case .preserveCanonical(
                let retainedAccountID,
                let canonicalMailboxPath,
                let detachFromThreadID
            ):
                try database.execute(
                    sql: """
                        UPDATE messages
                        SET account_id = ?,
                            thread_id = CASE WHEN thread_id = ? THEN NULL ELSE thread_id END,
                            mailbox_path = ?
                        WHERE id = ?
                        """,
                    arguments: [
                        retainedAccountID.rawValue,
                        detachFromThreadID,
                        canonicalMailboxPath,
                        surgery.messageID,
                    ]
                )
                // Written for the deleted account, in its voice and from its conversation.
                try database.execute(sql: "DELETE FROM auto_drafts WHERE message_id = ?", arguments: [surgery.messageID])
                try refreshSearchProjection(
                    messageID: surgery.messageID,
                    mailboxPath: canonicalMailboxPath,
                    database: database
                )
            }
        }

        for threadID in plan.directDeletion.threadIDs {
            try database.execute(sql: "DELETE FROM threads WHERE id = ?", arguments: [threadID])
        }
        for mailboxID in plan.directDeletion.mailboxIDs {
            try database.execute(sql: "DELETE FROM mailboxes WHERE id = ?", arguments: [mailboxID])
        }
        if try database.tableExists("mail_search_state") {
            try database.execute(
                sql: "DELETE FROM mail_search_state WHERE account_id = ?",
                arguments: [plan.accountID.rawValue]
            )
        }
    }
    #endif

    private static func applySmartInboxSurgery(
        plan: Plan,
        database: Database
    ) throws {
        for surgery in plan.smartInboxSurgeries {
            for ordinal in surgery.targetWorkOrdinals {
                try database.execute(
                    sql: """
                        DELETE FROM smart_inbox_work_items
                        WHERE job_id = ? AND ordinal = ? AND owner_account_id = ?
                        """,
                    arguments: [surgery.jobID, ordinal, plan.accountID.rawValue]
                )
            }

            switch surgery.parentDisposition {
            case .retain:
                try database.execute(
                    sql: """
                        UPDATE durable_jobs
                        SET progress_current = ?, progress_total = ?
                        WHERE id = ?
                        """,
                    arguments: [surgery.progress.current, surgery.progress.total, surgery.jobID]
                )
                let labelsJSON = String(
                    decoding: try JSONEncoder().encode(surgery.retainedLabels),
                    as: UTF8.self
                )
                try database.execute(
                    sql: """
                        UPDATE smart_inbox_label_catalog_snapshots
                        SET catalog_fingerprint = ?, labels_json = ?
                        WHERE job_id = ?
                        """,
                    arguments: [
                        surgery.retainedCatalogFingerprint,
                        labelsJSON,
                        surgery.jobID,
                    ]
                )
                try applyResultArtifactDisposition(
                    surgery.resultArtifactDisposition,
                    jobID: surgery.jobID,
                    database: database
                )

            case .delete:
                try applyResultArtifactDisposition(
                    surgery.resultArtifactDisposition,
                    jobID: surgery.jobID,
                    database: database
                )
                try deleteSmartInboxJobRelations(jobID: surgery.jobID, database: database)
                try database.execute(
                    sql: "DELETE FROM durable_jobs WHERE id = ?",
                    arguments: [surgery.jobID]
                )
            }
        }
    }

    #if DEBUG
    /// A seeding store's stand-in for `PurgeAccountMail`'s rule-run part (#82): the account's items go, and each run
    /// they were in (read before `surgeries` remove the messages, whose items cascade with them) keeps the rest in its
    /// counts, or goes with its held Node request when none is left.
    private static func purgeRuleRunItems(
        accountID: AccountID, database: Database, around surgeries: () throws -> Void
    ) throws {
        let runIDs = try String.fetchAll(
            database, sql: "SELECT DISTINCT run_id FROM mail_rule_run_items WHERE owner_account_id = ? ORDER BY run_id",
            arguments: [accountID.rawValue]
        )
        try surgeries()
        try database.execute(sql: "DELETE FROM mail_rule_run_items WHERE owner_account_id = ?", arguments: [accountID.rawValue])
        guard try database.tableExists("core_mail_rule_runs", in: "core") else { return }
        for runID in runIDs {
            let left = try Row.fetchOne(database, sql: """
                SELECT count(*) AS total, count(*) FILTER (WHERE state IN ('enqueued', 'completed')) AS enqueued
                FROM mail_rule_run_items WHERE run_id = ?
                """, arguments: [runID])
            let total: Int = left?["total"] ?? 0
            if total > 0 {
                try database.execute(
                    sql: "UPDATE core.core_mail_rule_runs SET total_items = ?, enqueued_items = MIN(enqueued_items, ?) WHERE id = ?",
                    arguments: [total, left?["enqueued"] ?? 0, runID]
                )
            } else {
                try database.execute(sql: "DELETE FROM core.core_mail_rule_runs WHERE id = ?", arguments: [runID])
                try database.execute(
                    sql: "DELETE FROM core.core_user_record_outbox WHERE kind = ? AND record_id = ?",
                    arguments: [MailRuleApplyRecordV1.kind, runID]
                )
            }
        }
    }
    #endif

    private static func applyResultArtifactDisposition(
        _ disposition: SmartInboxSurgery.ResultArtifactDisposition,
        jobID: String,
        database: Database
    ) throws {
        switch disposition {
        case .none:
            return
        case .clearAndDelete(let artifactID):
            try database.execute(
                sql: "UPDATE durable_jobs SET result_artifact_id = NULL WHERE id = ? AND result_artifact_id = ?",
                arguments: [jobID, artifactID]
            )
            try database.execute(
                sql: "DELETE FROM durable_operation_artifacts WHERE id = ?",
                arguments: [artifactID]
            )
        case .rebuild(let artifact, let payload):
            let payloadJSON = String(
                decoding: try JSONEncoder().encode(payload),
                as: UTF8.self
            )
            try database.execute(
                sql: """
                    UPDATE durable_operation_artifacts
                    SET payload_json = ?
                    WHERE id = ? AND kind = ? AND record_id = ?
                      AND payload_json = ? AND created_at = ?
                      AND owner_account_id IS ? AND ownership_kind = ?
                    """,
                arguments: [
                    payloadJSON,
                    artifact.id,
                    artifact.kind,
                    artifact.recordID,
                    artifact.payloadJSON,
                    artifact.createdAt,
                    artifact.ownerAccountID,
                    artifact.ownershipKind,
                ]
            )
            guard database.changesCount == 1 else {
                throw PlainpostError.validationFailed(
                    "A shared Smart Inbox result artifact changed after planning."
                )
            }
        }
    }

    private static func deleteSmartInboxJobRelations(
        jobID: String,
        database: Database
    ) throws {
        try database.execute(
            sql: "DELETE FROM durable_job_terminal_events WHERE job_id = ?",
            arguments: [jobID]
        )
        for table in [
            "smart_inbox_incremental_follow_up_demands",
            "smart_inbox_promoted_successors",
        ] {
            try database.execute(
                sql: "DELETE FROM \(table) WHERE predecessor_job_id = ? OR successor_job_id = ?",
                arguments: [jobID, jobID]
            )
        }
    }

    #if DEBUG
    /// The DEBUG Swift deletion's search cleanup (production deletion is the core's).
    private static func removeSearchProjection(
        messageID: String,
        database: Database
    ) throws {
        if try database.tableExists("mail_search_documents") {
            try SQLiteMailSearchProjectionWriter.remove(
                messageID: MessageID(messageID),
                database: database
            )
        }
        if try database.tableExists("message_fts") {
            try database.execute(
                sql: "DELETE FROM message_fts WHERE message_id = ?",
                arguments: [messageID]
            )
        }
        if try database.tableExists("message_search_metadata") {
            try database.execute(
                sql: "DELETE FROM message_search_metadata WHERE message_id = ?",
                arguments: [messageID]
            )
        }
    }

    private static func refreshSearchProjection(
        messageID: String,
        mailboxPath: String?,
        database: Database
    ) throws {
        if try database.tableExists("mail_search_documents") {
            try SQLiteMailSearchProjectionWriter.refresh(
                messageID: MessageID(messageID),
                database: database
            )
        }
        if let mailboxPath, try database.tableExists("message_search_metadata") {
            try database.execute(
                sql: "UPDATE message_search_metadata SET mailbox_path = ? WHERE message_id = ?",
                arguments: [mailboxPath, messageID]
            )
        }
        if try database.tableExists("message_fts"),
           try database.tableExists("message_search_metadata") {
            try database.execute(
                sql: "DELETE FROM message_fts WHERE message_id = ?",
                arguments: [messageID]
            )
            try database.execute(
                sql: """
                    INSERT INTO message_fts (
                        message_id, from_value, to_value, cc_value, bcc_value, subject,
                        body_text, attachment_filenames, message_identifiers, mailbox_path, labels
                    )
                    SELECT message_id, from_value, to_value, cc_value, bcc_value, subject,
                        body_text, attachment_filenames, message_identifiers, mailbox_path, labels
                    FROM message_search_metadata WHERE message_id = ?
                    """,
                arguments: [messageID]
            )
        }
    }
    #endif

    private static func ownedIDs(
        table: String,
        accountID: AccountID,
        database: Database
    ) throws -> [String] {
        try String.fetchAll(
            database,
            sql: """
                SELECT id FROM \(table)
                WHERE ownership_kind = 'account' AND owner_account_id = ?
                ORDER BY id
                """,
            arguments: [accountID.rawValue]
        )
    }

    private static func ownedJobIDs(
        accountID: AccountID,
        database: Database
    ) throws -> [String] {
        try Row.fetchAll(
            database,
            sql: """
                SELECT id, kind, payload_json FROM durable_jobs
                WHERE ownership_kind = 'account' AND owner_account_id = ?
                ORDER BY id
                """,
            arguments: [accountID.rawValue]
        ).map { row in
            let id: String = row["id"]
            try SQLiteMailStore.validateAccountDeletionJobPayload(
                kindRaw: row["kind"],
                payloadJSON: row["payload_json"],
                accountID: accountID,
                database: database
            )
            return id
        }
    }

    private static func ownedDraftIDs(
        accountID: AccountID,
        rows: [CoreAPIV1.DraftRow]
    ) throws -> [String] {
        try rows.map { row in
            do {
                guard try JSONDecoder().decode(Draft.self, from: Data(row.payloadJSON.utf8)).accountID == accountID else {
                    throw PlainpostError.validationFailed("A draft owner does not match its payload.")
                }
            } catch let error as PlainpostError {
                throw error
            } catch {
                throw PlainpostError.validationFailed("An account-owned draft could not be decoded.")
            }
            return row.id
        }
    }

    private static func ownedSendRequestIDs(
        draftIDs: Set<String>,
        rows: [CoreAPIV1.DraftRow]
    ) throws -> [String] {
        try rows.map { row in
            do {
                let request = try JSONDecoder().decode(SendRequest.self, from: Data(row.payloadJSON.utf8))
                guard draftIDs.contains(request.draftID.rawValue) else {
                    throw PlainpostError.validationFailed(
                        "An account-owned send request references a differently owned draft."
                    )
                }
            } catch let error as PlainpostError {
                throw error
            } catch {
                throw PlainpostError.validationFailed(
                    "An account-owned send request could not be decoded."
                )
            }
            return row.id
        }
    }

    private static func ownedScheduleIDs(
        accountID: AccountID,
        database: Database
    ) throws -> [String] {
        try Row.fetchAll(
            database,
            sql: """
                SELECT id, kind, payload_json FROM operation_schedules
                WHERE ownership_kind = 'account' AND owner_account_id = ?
                ORDER BY id
                """,
            arguments: [accountID.rawValue]
        ).map { row in
            let id: String = row["id"]
            let kindRaw: String = row["kind"]
            let payload: String = row["payload_json"]
            guard let kind = PlainpostOperationKind(rawValue: kindRaw) else {
                throw PlainpostError.validationFailed("An account-owned schedule has an unknown kind.")
            }
            guard kind == .aiOperation else {
                throw PlainpostError.validationFailed(
                    "An account-owned schedule has an unsupported ownership kind."
                )
            }
            do {
                let input = try JSONDecoder().decode(PlainpostAIOperationInput.self, from: Data(payload.utf8))
                guard input.smartInboxRunRequest.scope == .account(accountID) || input.accountID == accountID else {
                    throw PlainpostError.validationFailed(
                        "A schedule owner does not match its payload."
                    )
                }
            } catch let error as PlainpostError {
                throw error
            } catch {
                throw PlainpostError.validationFailed(
                    "An account-owned durable-operation input could not be decoded."
                )
            }
            return id
        }
    }

    private static func validateArtifactReferences(
        deletedJobIDs: Set<String>,
        deletedArtifactIDs: Set<String>,
        clearedArtifactReferences: [String: String],
        database: Database
    ) throws {
        if try Bool.fetchOne(
            database,
            sql: """
                SELECT EXISTS(
                    SELECT 1 FROM durable_jobs
                    WHERE result_artifact_id IS NOT NULL
                    GROUP BY result_artifact_id
                    HAVING COUNT(*) > 1
                )
                """
        ) == true {
            throw PlainpostError.validationFailed(
                "A durable result artifact is linked by multiple jobs."
            )
        }
        let references = try Row.fetchAll(
            database,
            sql: """
                SELECT jobs.id AS job_id, jobs.result_artifact_id,
                       jobs.owner_account_id AS job_owner,
                       jobs.ownership_kind AS job_ownership_kind,
                       artifacts.id AS artifact_exists,
                       artifacts.owner_account_id AS artifact_owner,
                       artifacts.ownership_kind AS artifact_ownership_kind
                FROM durable_jobs jobs
                LEFT JOIN durable_operation_artifacts artifacts
                  ON artifacts.id = jobs.result_artifact_id
                WHERE jobs.result_artifact_id IS NOT NULL
                ORDER BY jobs.id
                """
        )
        for reference in references {
            let jobID: String = reference["job_id"]
            let artifactID: String = reference["result_artifact_id"]
            let artifactExists: String? = reference["artifact_exists"]
            guard artifactExists != nil else {
                throw PlainpostError.validationFailed(
                    "A durable job references a missing result artifact."
                )
            }
            let jobOwner: String? = reference["job_owner"]
            let jobOwnershipKind: String = reference["job_ownership_kind"]
            let artifactOwner: String? = reference["artifact_owner"]
            let artifactOwnershipKind: String = reference["artifact_ownership_kind"]
            if !deletedJobIDs.contains(jobID),
               deletedArtifactIDs.contains(artifactID),
               clearedArtifactReferences[jobID] != artifactID {
                throw PlainpostError.validationFailed(
                    "A retained durable job references an account-owned artifact planned for deletion."
                )
            }
            if deletedJobIDs.contains(jobID), !deletedArtifactIDs.contains(artifactID) {
                throw PlainpostError.validationFailed(
                    "An account-owned durable job references a retained result artifact."
                )
            }
            guard jobOwner == artifactOwner,
                  jobOwnershipKind == artifactOwnershipKind else {
                throw PlainpostError.validationFailed(
                    "A durable job result artifact conflicts with its persisted ownership."
                )
            }
        }
    }

    private static func makeSmartInboxSurgeries(
        accountID: AccountID,
        database: Database
    ) throws -> [SmartInboxSurgery] {
        let jobIDs = try String.fetchAll(
            database,
            sql: """
                SELECT DISTINCT job_id FROM smart_inbox_work_items
                WHERE owner_account_id = ?
                ORDER BY job_id
                """,
            arguments: [accountID.rawValue]
        )
        return try jobIDs.compactMap { jobID in
            guard let job = try Row.fetchOne(
                database,
                sql: """
                    SELECT owner_account_id, ownership_kind, result_artifact_id
                    FROM durable_jobs WHERE id = ?
                    """,
                arguments: [jobID]
            ) else {
                throw PlainpostError.validationFailed(
                    "A Smart Inbox work item references a missing durable job."
                )
            }
            let jobOwner: String? = job["owner_account_id"]
            let jobKind: String = job["ownership_kind"]
            let resultArtifactID: String? = job["result_artifact_id"]
            let work = try Row.fetchAll(
                database,
                sql: """
                    SELECT ordinal, message_id, source_fingerprint, state, category,
                        priority, requires_action, confidence, error_message,
                        retry_reset_attempt, updated_at, label_matches_json,
                        catalog_fingerprint, classifier_discriminator, provider_id,
                        model_id, writes_enriched_projection, was_updated,
                        owner_account_id, ownership_kind
                    FROM smart_inbox_work_items
                    WHERE job_id = ?
                    ORDER BY ordinal
                    """,
                arguments: [jobID]
            )
            let workFingerprint = try smartInboxWorkFingerprint(work)
            let validatedStates: [Int: (state: PlainpostSmartInboxWorkState, wasUpdated: Bool?)] = try Dictionary(
                uniqueKeysWithValues: work.map { row -> (Int, (PlainpostSmartInboxWorkState, Bool?)) in
                    let ordinal: Int = row["ordinal"]
                    let rawState: String = row["state"]
                    let wasUpdated: Bool? = row["was_updated"]
                    guard let state = PlainpostSmartInboxWorkState(rawValue: rawState),
                          (state == .applied) == (wasUpdated != nil) else {
                        throw PlainpostError.validationFailed(
                            "A shared Smart Inbox work item has invalid persisted state."
                        )
                    }
                    return (ordinal, (state, wasUpdated))
                }
            )
            let target = work.filter { ($0["owner_account_id"] as String?) == accountID.rawValue }
            let retained = work.filter { ($0["owner_account_id"] as String?) != accountID.rawValue }
            if jobKind == "account", jobOwner == accountID.rawValue {
                guard retained.isEmpty else {
                    throw PlainpostError.validationFailed(
                        "An account-owned Smart Inbox job contains retained work."
                    )
                }
                return SmartInboxSurgery(
                    jobID: jobID,
                    parentDisposition: .delete,
                    targetWorkOrdinals: target.map { $0["ordinal"] },
                    retainedWorkOrdinals: [],
                    workFingerprint: workFingerprint,
                    progress: .init(total: 0, current: 0, categorized: 0, unchanged: 0, failed: 0),
                    retainedLabels: [],
                    sourceCatalogFingerprint: nil,
                    retainedCatalogFingerprint: "",
                    resultArtifactDisposition: resultArtifactID.map {
                        .clearAndDelete(artifactID: $0)
                    } ?? .none
                )
            }
            guard jobKind == "shared", jobOwner == nil else {
                throw PlainpostError.validationFailed(
                    "Smart Inbox work ownership conflicts with its durable job."
                )
            }
            guard !retained.isEmpty else {
                return SmartInboxSurgery(
                    jobID: jobID,
                    parentDisposition: .delete,
                    targetWorkOrdinals: target.map { $0["ordinal"] },
                    retainedWorkOrdinals: [],
                    workFingerprint: workFingerprint,
                    progress: .init(total: 0, current: 0, categorized: 0, unchanged: 0, failed: 0),
                    retainedLabels: [],
                    sourceCatalogFingerprint: nil,
                    retainedCatalogFingerprint: "",
                    resultArtifactDisposition: resultArtifactID.map {
                        .clearAndDelete(artifactID: $0)
                    } ?? .none
                )
            }

            guard let catalog = try Row.fetchOne(
                database,
                sql: "SELECT catalog_fingerprint, labels_json FROM smart_inbox_label_catalog_snapshots WHERE job_id = ?",
                arguments: [jobID]
            ) else {
                throw PlainpostError.validationFailed(
                    "A shared Smart Inbox job is missing its label catalog."
                )
            }
            let sourceCatalogFingerprint: String = catalog["catalog_fingerprint"]
            let labelsJSON: String = catalog["labels_json"]
            let labels: [MailLabelDefinition]
            do {
                labels = try JSONDecoder().decode(
                    [MailLabelDefinition].self,
                    from: Data(labelsJSON.utf8)
                )
            } catch {
                throw PlainpostError.validationFailed(
                    "A shared Smart Inbox label catalog could not be decoded."
                )
            }
            let states = try retained.map { row -> (state: PlainpostSmartInboxWorkState, wasUpdated: Bool?) in
                let ordinal: Int = row["ordinal"]
                guard let state = validatedStates[ordinal] else {
                    throw PlainpostError.validationFailed(
                        "A shared Smart Inbox work item could not be planned deterministically."
                    )
                }
                return state
            }
            let retainedLabels = labels
                .filter { $0.scope.accountID != accountID }
                .sorted { $0.id < $1.id }
            let progress = SmartInboxSurgery.Progress(
                total: retained.count,
                current: states.filter { $0.state != .pending }.count,
                categorized: states.filter { $0.state == .applied && $0.wasUpdated == true }.count,
                unchanged: states.filter { $0.state == .applied && $0.wasUpdated == false }.count,
                failed: states.filter { $0.state == .failed }.count
            )
            let terminalStates: Set<PlainpostSmartInboxWorkState> = [.applied, .failed, .skipped]
            let resultDisposition: SmartInboxSurgery.ResultArtifactDisposition = try resultArtifactID.map {
                let artifactID = $0
                if states.allSatisfy({ terminalStates.contains($0.state) }) {
                    let artifact = try validateSmartInboxAggregateArtifact(
                        artifactID: artifactID,
                        database: database
                    )
                    return .rebuild(
                        artifact: artifact.preimage,
                        payload: rebuiltSmartInboxArtifactPayload(
                            artifact.payload,
                            progress: progress
                        )
                    )
                }
                return .clearAndDelete(artifactID: artifactID)
            } ?? .none
            return SmartInboxSurgery(
                jobID: jobID,
                parentDisposition: .retain,
                targetWorkOrdinals: target.map { $0["ordinal"] },
                retainedWorkOrdinals: retained.map { $0["ordinal"] },
                workFingerprint: workFingerprint,
                progress: progress,
                retainedLabels: retainedLabels,
                sourceCatalogFingerprint: sourceCatalogFingerprint,
                retainedCatalogFingerprint: try SQLiteMailStore.smartInboxCatalogFingerprint(
                    retainedLabels
                ),
                resultArtifactDisposition: resultDisposition
            )
        }
    }

    private static func smartInboxWorkFingerprint(_ rows: [Row]) throws -> String {
        let entries = rows.map { row in
            SmartInboxWorkFingerprintEntry(
                ordinal: row["ordinal"],
                messageID: row["message_id"],
                sourceFingerprint: row["source_fingerprint"],
                state: row["state"],
                category: row["category"],
                priority: row["priority"],
                requiresAction: row["requires_action"],
                confidence: row["confidence"],
                errorMessage: row["error_message"],
                retryResetAttempt: row["retry_reset_attempt"],
                updatedAt: row["updated_at"],
                labelMatchesJSON: row["label_matches_json"],
                catalogFingerprint: row["catalog_fingerprint"],
                classifierDiscriminator: row["classifier_discriminator"],
                providerID: row["provider_id"],
                modelID: row["model_id"],
                writesEnrichedProjection: row["writes_enriched_projection"],
                wasUpdated: row["was_updated"],
                ownerAccountID: row["owner_account_id"],
                ownershipKind: row["ownership_kind"]
            )
        }
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys]
        return SHA256.hash(data: try encoder.encode(entries))
            .map { String(format: "%02x", $0) }
            .joined()
    }

    private static func rebuiltSmartInboxArtifactPayload(
        _ payload: PlainpostLocalAIArtifactPayload,
        progress: SmartInboxSurgery.Progress
    ) -> PlainpostLocalAIArtifactPayload {
        PlainpostLocalAIArtifactPayload(
            text: payload.text,
            items: payload.items,
            modelID: payload.modelID,
            localOnly: payload.localOnly,
            resultRecordID: payload.resultRecordID,
            category: payload.category,
            confidence: payload.confidence,
            indexedMessageCount: payload.indexedMessageCount,
            categorizedMessageCount: progress.categorized,
            unchangedMessageCount: progress.unchanged,
            failedMessageCount: progress.failed,
            sources: payload.sources,
            insufficientEvidence: payload.insufficientEvidence,
            retrievalMode: payload.retrievalMode,
            translatedBodyKind: payload.translatedBodyKind,
            translatedBody: payload.translatedBody,
            sourceFingerprint: payload.sourceFingerprint
        )
    }

    private static func validateSmartInboxAggregateArtifact(
        artifactID: String,
        database: Database
    ) throws -> (
        preimage: SmartInboxSurgery.ArtifactPreimage,
        payload: PlainpostLocalAIArtifactPayload
    ) {
        guard let row = try Row.fetchOne(
            database,
            sql: """
                SELECT id, kind, record_id, payload_json, created_at,
                    owner_account_id, ownership_kind
                FROM durable_operation_artifacts WHERE id = ?
                """,
            arguments: [artifactID]
        ) else {
            throw PlainpostError.validationFailed(
                "A shared Smart Inbox job references a missing result artifact."
            )
        }
        let id: String = row["id"]
        let kind: String = row["kind"]
        let recordID: String = row["record_id"]
        let payload: String = row["payload_json"]
        let createdAt: Double = row["created_at"]
        let ownerAccountID: String? = row["owner_account_id"]
        let ownershipKind: String = row["ownership_kind"]
        guard kind == PlainpostAIOperationKind.recategorizeInbox.rawValue,
              let decoded = try? JSONDecoder().decode(
                  PlainpostLocalAIArtifactPayload.self,
                  from: Data(payload.utf8)
              ) else {
            throw PlainpostError.validationFailed(
                "A shared Smart Inbox result artifact could not be rebuilt safely."
            )
        }
        return (
            SmartInboxSurgery.ArtifactPreimage(
                id: id,
                kind: kind,
                recordID: recordID,
                payloadJSON: payload,
                createdAt: createdAt,
                ownerAccountID: ownerAccountID,
                ownershipKind: ownershipKind
            ),
            decoded
        )
    }

}
