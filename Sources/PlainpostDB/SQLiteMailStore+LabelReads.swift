import CryptoKit
import Foundation
import GRDB
import PlainpostCore
import PlainpostOperations
import PlainpostProtocolTypes
import PlainpostSecrets

// Label, rule-bookkeeping and Smart Inbox label-catalog reads of the store. The core's tables (labels, assignments,
// exclusions, rule holds and run items) are read through the core (P5-r3: `coreReads()`, the Labels … RuleCandidates
// requests); the app DB's (rules, rule runs, the catalog snapshots) stay GRDB reads, joined with the core's rows here.

extension SQLiteMailStore {
    public func smartInboxLabelCatalogSnapshot() throws -> MailLabelCatalogSnapshot {
        let labels = try mailLabels(effectiveFor: nil).sorted { $0.id < $1.id }
        let fingerprint = try Self.smartInboxCatalogFingerprint(labels)
        return MailLabelCatalogSnapshot(
            labels: labels,
            fingerprint: fingerprint,
            createdAt: Date()
        )
    }

    static func smartInboxCatalogFingerprint(
        _ labels: [MailLabelDefinition]
    ) throws -> String {
        let entries = labels.map {
            SmartInboxCatalogFingerprintEntry(
                id: $0.id,
                scope: $0.scope.accountID.map { "account:\($0.rawValue)" } ?? "allAccounts",
                title: $0.title,
                description: $0.description,
                isSmartInboxEnabled: $0.isSmartInboxEnabled
            )
        }
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys]
        let canonicalData = try encoder.encode(entries)
        let fingerprint = SHA256.hash(data: canonicalData)
            .map { String(format: "%02x", $0) }
            .joined()
        return fingerprint
    }

    public func smartInboxLabelCatalogSnapshot(jobID: String) throws -> MailLabelCatalogSnapshot? {
        try databasePool.read { database in
            guard let row = try Row.fetchOne(
                database,
                sql: """
                    SELECT catalog_fingerprint, labels_json, created_at
                    FROM smart_inbox_label_catalog_snapshots
                    WHERE job_id = ?
                    """,
                arguments: [jobID]
            ) else {
                return nil
            }
            let labelsJSON: String = row["labels_json"]
            return MailLabelCatalogSnapshot(
                labels: try JSONDecoder().decode(
                    [MailLabelDefinition].self,
                    from: Data(labelsJSON.utf8)
                ),
                fingerprint: row["catalog_fingerprint"],
                createdAt: Date(timeIntervalSince1970: row["created_at"])
            )
        }
    }

    public func hasMailRuleAction(
        _ action: MailRuleAction,
        messageID: MessageID
    ) throws -> Bool {
        try coreReads().ruleActions([messageID]).contains { $0.action == action.rawValue }
    }

    /// The rule actions recorded on each of `messageIDs` (released or not), read a request at most per 5000.
    public func mailRuleActions(_ messageIDs: [MessageID]) throws -> [MessageID: Set<MailRuleAction>] {
        guard !messageIDs.isEmpty else { return [:] }
        let reads = try coreReads()
        var actions: [MessageID: Set<MailRuleAction>] = [:]
        let unique = Array(Set(messageIDs))
        for start in stride(from: 0, to: unique.count, by: CoreAPIV1.ruleActionsMessageIDsMaxItems) {
            let chunk = Array(unique[start..<min(start + CoreAPIV1.ruleActionsMessageIDsMaxItems, unique.count)])
            for row in try reads.ruleActions(chunk) {
                guard let action = MailRuleAction(rawValue: row.action) else { continue }
                actions[MessageID(row.messageID), default: []].insert(action)
            }
        }
        return actions
    }

    /// Whether a rule's `skipInbox` or `moveToJunk` is still holding the message out of the Inbox
    /// (the row exists and has not been released).
    public func hasActiveMailRuleHold(_ action: MailRuleAction, messageID: MessageID) throws -> Bool {
        try coreReads().ruleActions([messageID]).contains { $0.action == action.rawValue && !$0.released }
    }

    /// Where each account's mail rules run for `pass`, as the core decides it (`MailRuleRoutes`, CR-9).
    public func mailRuleRoutes(_ accountIDs: [AccountID], pass: MailRulePass) throws -> [AccountID: MailRuleRoute] {
        guard !accountIDs.isEmpty else { return [:] }
        return try coreReads().mailRuleRoutes(accountIDs, pass: pass)
    }

    /// Where the rules of a scope of `accountIDs` run for `pass`, as the core answers it (`MailRuleRoutes`'
    /// `location`, #82).
    public func mailRuleLocation(_ accountIDs: [AccountID], pass: MailRulePass) throws -> MailRuleLocation {
        try coreReads().mailRuleLocation(accountIDs, pass: pass)
    }

    /// What `rule` would do to existing mail now (`PreviewRuleOnExisting`, CR-9): the core evaluates it and routes
    /// each account. `nodeAccounts` counts the Sync Node accounts whose Node runs rules (Block's existing mail).
    public func previewMailRuleOnExisting(_ rule: MailRule, nodeAccounts: Bool) throws -> MailRuleExistingPreview {
        try coreReads().previewRuleOnExisting(Self.mailRuleRecord(rule), nodeAccounts: nodeAccounts)
    }

    public func mailRuleCandidateMessages(accountID: AccountID?) throws -> [MailRuleCandidateMessage] {
        try coreReads().ruleCandidates(accountID: accountID)
    }

    /// An existing-mail run's counts and messages, as the core keeps them (`MailRuleRunStatus`, #82).
    public func mailRuleRun(id: String) throws -> MailRuleRun {
        Self.mailRuleRun(try coreReads().mailRuleRunStatus(runID: id))
    }

    public func mailLabels(effectiveFor accountID: AccountID?) throws -> [MailLabelDefinition] {
        try coreReads().labels(effectiveFor: accountID).map(CoreReadMapping.label)
    }

    public func mailLabel(id: String) throws -> MailLabelDefinition? {
        try coreReads().labels(ids: [id]).first.map(CoreReadMapping.label)
    }

    /// The stored label row (with its synced flag), or nil.
    func storedMailLabel(id: String) throws -> CoreAPIV1.LabelRecord? {
        try coreReads().labels(ids: [id]).first
    }

    public func previewMailLabelDeletion(id: String) throws -> MailLabelDeletionPreview {
        do {
            let usage = try coreReads().labelUsage(labelID: id)
            guard usage.found else { throw MailLabelValidationError.unknownLabel }
            // The rules are the core's (P6-u3): those naming the label.
            let affectedRuleCount = try coreMailRules().rules.filter { $0.labelIDs.contains(id) }.count
            return MailLabelDeletionPreview(
                labelID: id,
                scope: usage.scopeAccountID.map { .account(AccountID($0)) } ?? .allAccounts,
                affectedMessageCount: usage.messages,
                affectedRuleCount: affectedRuleCount
            )
        } catch let error as MailLabelValidationError {
            throw error
        } catch {
            throw databaseError(error)
        }
    }

    public func previewMailLabelReclassification(
        id: String
    ) async throws -> MailLabelReclassificationPreview {
        do {
            let reads = try coreReads()
            onSmartInboxReclassificationPreviewCountRead?()
            // A count over the scope's mail: a submit, cancelled with the task.
            let usage = try await reads.labelUsageWithScope(labelID: id)
            guard usage.found else { throw MailLabelValidationError.unknownLabel }
            return MailLabelReclassificationPreview(
                labelID: id,
                scope: usage.scopeAccountID.map { .account(AccountID($0)) } ?? .allAccounts,
                affectedMessageCount: usage.scopeMessages ?? 0
            )
        } catch let error as MailLabelValidationError {
            throw error
        } catch is CancellationError {
            throw CancellationError()
        } catch {
            throw databaseError(error)
        }
    }

    public func labelAssignments(for messageID: MessageID) throws -> [MailLabelAssignment] {
        do {
            return try coreReads().labelRows(messageIDs: [messageID]).assignments.map(CoreReadMapping.assignment)
        } catch let error as PlainpostError {
            throw error
        } catch {
            throw databaseError(error)
        }
    }

    public func labelExclusions(for messageID: MessageID) throws -> [MailLabelExclusion] {
        do {
            return try coreReads().labelRows(messageIDs: [messageID]).exclusions.map(CoreReadMapping.exclusion)
        } catch {
            throw databaseError(error)
        }
    }

    public func messageLabelActionSnapshot(
        for messageID: MessageID
    ) async throws -> MessageLabelActionSnapshot {
        do {
            let reads = try coreReads()
            let rows = try await reads.labelRowsSubmitted(messageIDs: [messageID])
            guard let owner = rows.accounts.first else { throw PlainpostError.notFound("Message not found.") }
            guard let accountIDValue = owner.accountID else {
                return MessageLabelActionSnapshot(accountID: nil, labels: [], assignments: [], exclusions: [], ruleNames: [:])
            }
            let accountID = AccountID(accountIDValue)
            let labels = try await reads.labelsSubmitted(effectiveFor: accountID, titleOrder: true).map(CoreReadMapping.label)
            let assignments = try rows.assignments.map(CoreReadMapping.assignment)
            // The rules are the core's (P6-u3): the names of those that own an assignment.
            let ruleIDs = Set(assignments.compactMap { assignment -> String? in
                if case .rule(let ruleID) = assignment.source { return ruleID }
                return nil
            })
            let ruleNames: [String: String] = ruleIDs.isEmpty ? [:] : Dictionary(
                try coreMailRules().rules.filter { ruleIDs.contains($0.id) }.map { ($0.id, $0.name) },
                uniquingKeysWith: { first, _ in first }
            )
            return MessageLabelActionSnapshot(
                accountID: accountID,
                labels: labels,
                assignments: assignments,
                exclusions: rows.exclusions.map(CoreReadMapping.exclusion),
                ruleNames: ruleNames
            )
        } catch is CancellationError {
            throw CancellationError()
        } catch let error as PlainpostError {
            throw error
        } catch {
            throw databaseError(error)
        }
    }

    /// `database` is the caller's app-DB transaction; the row is the core's (its committed state).
    func labelAssignmentExists(
        database _: Database,
        labelID: String,
        messageID: String,
        sourceKind: String,
        sourceID: String
    ) throws -> Bool {
        try coreReads().labelRows(messageIDs: [MessageID(messageID)], labelID: labelID).assignments.contains {
            $0.sourceKind == sourceKind && $0.sourceID == sourceID
        }
    }

    func labelExclusionExists(
        database _: Database,
        labelID: String,
        messageID: String
    ) throws -> Bool {
        try !coreReads().labelRows(messageIDs: [MessageID(messageID)], labelID: labelID).exclusions.isEmpty
    }

    /// The label, when it exists and its scope covers the message's account (`MailLabelValidationError` otherwise).
    @discardableResult
    func accessibleMailLabel(
        database _: Database,
        labelID: String,
        messageID: String
    ) throws -> MailLabelDefinition {
        let reads = try coreReads()
        guard let owner = try reads.labelRows(messageIDs: [MessageID(messageID)]).accounts.first else {
            throw PlainpostError.notFound("Message not found.")
        }
        guard let label = try reads.labels(ids: [labelID]).first else {
            throw MailLabelValidationError.unknownLabel
        }
        guard label.scopeAccountID == nil || label.scopeAccountID == owner.accountID else {
            throw MailLabelValidationError.outOfScopeLabel
        }
        return CoreReadMapping.label(label)
    }

    /// The messages that carry a label, sorted (the core's assignments).
    func labelMessageIDs(labelID: String) throws -> [String] {
        Array(Set(try coreReads().labelRows(labelID: labelID).assignments.map(\.messageID))).sorted()
    }

    /// `excluding`: labels a queued core op deletes (they are still in the core until the write commits).
    func validateEffectiveTitleUniqueness(
        database _: Database,
        label: MailLabelDefinition,
        excluding: Set<String> = []
    ) throws {
        let duplicate = try coreReads().labels(effectiveFor: label.scope.accountID).contains {
            $0.id != label.id && $0.normalizedTitle == label.normalizedTitle && !excluding.contains($0.id)
        }
        guard !duplicate else {
            throw MailLabelValidationError.duplicateEffectiveTitle
        }
    }

    func validateEffectiveSmartInboxLimit(
        database _: Database,
        replacing label: MailLabelDefinition,
        excluding: Set<String> = []
    ) throws {
        guard label.isSmartInboxEnabled else { return }
        let others = try coreReads().labels().filter {
            $0.id != label.id && !excluding.contains($0.id) && $0.smartInboxEnabled
        }
        let enabledGlobalCount = others.filter { $0.scopeAccountID == nil }.count
        var enabledByAccount: [String: Int] = [:]
        for other in others {
            if let accountID = other.scopeAccountID { enabledByAccount[accountID, default: 0] += 1 }
        }

        if let accountID = label.scope.accountID {
            guard enabledGlobalCount + enabledByAccount[accountID.rawValue, default: 0] + 1 <= 24 else {
                throw MailLabelValidationError.effectiveSmartInboxLimitExceeded(
                    scope: .account(accountID)
                )
            }
            return
        }

        let replacingGlobalCount = enabledGlobalCount + 1
        guard replacingGlobalCount <= 24 else {
            throw MailLabelValidationError.effectiveSmartInboxLimitExceeded(
                scope: .allAccounts
            )
        }
        for (accountID, enabledCount) in enabledByAccount.sorted(by: { $0.key < $1.key }) {
            guard replacingGlobalCount + enabledCount <= 24 else {
                throw MailLabelValidationError.effectiveSmartInboxLimitExceeded(
                    scope: .account(AccountID(accountID))
                )
            }
        }
    }
}
