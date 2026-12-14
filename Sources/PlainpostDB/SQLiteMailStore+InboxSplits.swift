import Foundation
import GRDB
import PlainpostCore
import PlainpostProtocolTypes

/// The app's optimistic changes the split tab counts follow during an Undo window.
public struct InboxSplitCountOverlay: Equatable, Sendable {
    /// Messages a pending Done, Trash, Spam or Move hides.
    public var hidden: Set<MessageID>
    /// A pending read (true) or unread (false) change.
    public var seen: [MessageID: Bool]

    public init(hidden: Set<MessageID> = [], seen: [MessageID: Bool] = [:]) {
        self.hidden = hidden
        self.seen = seen
    }
}

/// A message's split tab, and whether the Important tab lists it too.
public struct InboxSplitAssignment: Equatable, Sendable {
    public let split: InboxSplitID
    public let shownInImportant: Bool

    public init(split: InboxSplitID, shownInImportant: Bool) {
        self.split = split
        self.shownInImportant = shownInImportant
    }
}

/// Inbox splits (spec §5.7): the split definitions in the user's order and the per-sender overrides. They are the
/// core's (phase 6 plan, decision 14; P6-u3): read with `Definitions`, written with `DefinitionWrite`, which queues
/// each change for the Sync Node (`inbox_split.v1`, `sender_split.v1`); the triage requests read them in the core.
/// The app DB's `inbox_splits` and `sender_split_overrides` (v90, with the three default splits seeded) are only the
/// one-time import's source (`importDefinitionsIfNeeded`).
extension SQLiteMailStore {
    /// v90: the app DB's split tables, now only the import's source; a new device's three default splits reach the
    /// core through the import.
    package func migrateInboxSplits() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v90-inbox-splits", foreignKeyChecks: .immediate) { database in
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS inbox_splits (
                    id TEXT PRIMARY KEY,
                    payload_json TEXT NOT NULL,
                    position REAL NOT NULL,
                    updated_at REAL NOT NULL
                );
                CREATE TABLE IF NOT EXISTS sender_split_overrides (
                    address TEXT PRIMARY KEY COLLATE NOCASE,
                    record_id TEXT NOT NULL UNIQUE,
                    target_split_id TEXT NOT NULL,
                    updated_at REAL NOT NULL
                );
                """)
            let encoder = JSONEncoder()
            encoder.outputFormatting = [.sortedKeys]
            for split in InboxSplitCatalog.defaults {
                try database.execute(
                    sql: "INSERT OR IGNORE INTO inbox_splits(id, payload_json, position, updated_at) VALUES (?, ?, ?, ?)",
                    arguments: [
                        split.id.rawValue, String(decoding: try encoder.encode(split), as: UTF8.self), split.position,
                        split.updatedAt.timeIntervalSince1970,
                    ]
                )
            }
        }
        try migrator.migrate(databasePool)
    }

    // MARK: - Splits

    /// The stored splits this build reads, in order (position, then id). Important isn't stored.
    public func inboxSplits() throws -> [InboxSplit] {
        Self.inboxSplits(of: try definitions([.inboxSplits]))
    }

    /// Saves the split (`PutInboxSplit`); the change is queued for the Sync Node.
    public func saveInboxSplit(_ split: InboxSplit) throws {
        guard !split.id.isBuiltIn else { throw InboxSplitValidationError.reservedID }
        try writeDefinitions([Self.putInboxSplit(split)])
    }

    /// Removes the split. Overrides naming it stay and are ignored, so that sender's mail
    /// falls back to its category's split, or Important.
    public func deleteInboxSplit(id: InboxSplitID) throws {
        try writeDefinitions([.deleteInboxSplit(.init(splitID: id.rawValue))])
    }

    /// Moves the split to `toIndex` among the stored splits by giving it the midpoint of its
    /// new neighbours' positions; no other split is rewritten (`MoveInboxSplit`).
    public func moveInboxSplit(id: InboxSplitID, toIndex: Int, now: Date) throws {
        try writeDefinitions([.moveInboxSplit(.init(
            splitID: id.rawValue, toIndex: min(max(toIndex, 0), CoreAPIV1.moveInboxSplitToIndexMaximum),
            now: now.timeIntervalSince1970
        ))])
    }

    /// Applies the split library's choices (onboarding, Settings): `InboxSplitCatalog.splits(applying:…)`.
    public func applyInboxSplitChoices(_ choices: Set<InboxSplitID>, now: Date) throws {
        let labels = try mailLabels(effectiveFor: nil)
        let result = InboxSplitCatalog.splits(applying: choices, to: try inboxSplits(), labels: labels, now: now)
        try writeDefinitions(
            result.delete.map { .deleteInboxSplit(.init(splitID: $0.rawValue)) } + result.save.map(Self.putInboxSplit)
        )
    }

    static func putInboxSplit(_ split: InboxSplit) -> CoreAPIV1.DefinitionOp {
        .putInboxSplit(.init(split: InboxSplitMapping.toCore(split), updatedAt: split.updatedAt.timeIntervalSince1970))
    }

    // MARK: - Sender overrides

    public func senderSplitOverrides() throws -> [SenderSplitOverride] {
        Self.senderSplitOverrides(of: try definitions([.senderSplitOverrides]))
    }

    public func senderSplitOverride(address: String) throws -> SenderSplitOverride? {
        let normalized = EmailAddress.normalized(address)
        return try senderSplitOverrides().first { $0.address.caseInsensitiveCompare(normalized) == .orderedSame }
    }

    /// Pins the sender (in every account) to Important or to a split, for existing and
    /// future mail. An address the sender criterion would reject throws.
    public func setSenderSplitOverride(address: String, target: SenderSplitTarget, now: Date) throws {
        guard InboxSplit.isPlausibleAddress(EmailAddress.normalized(address)) else {
            throw InboxSplitValidationError.invalidCriterion(.sender)
        }
        // All shows every split's mail: a sender can't be pinned there.
        guard target.splitID != .all else { throw InboxSplitValidationError.reservedID }
        let override = SenderSplitOverride(address: address, target: target, updatedAt: now)
        try writeDefinitions([.setSenderSplitOverride(.init(
            address: override.address, target: target.splitID.rawValue, updatedAt: now.timeIntervalSince1970
        ))])
    }

    public func clearSenderSplitOverride(address: String) throws {
        try writeDefinitions([.clearSenderSplitOverride(.init(address: EmailAddress.normalized(address)))])
    }

    // MARK: - Membership (the core's triage requests, plan decision 8)

    /// Each message's split under the splits as they are now, whatever folder it's in.
    public func inboxSplitAssignments(messageIDs: [MessageID]) throws -> [MessageID: InboxSplitID] {
        try inboxSplitAssignmentDetails(messageIDs: messageIDs).mapValues(\.split)
    }

    /// Each message's split, and whether the Important tab lists it (`SplitAssignments`).
    public func inboxSplitAssignmentDetails(messageIDs: [MessageID]) throws -> [MessageID: InboxSplitAssignment] {
        guard !messageIDs.isEmpty else { return [:] }
        return try Self.inboxSplitAssignments(messageIDs: messageIDs, triage: coreTriageContext(), client: coreReads())
    }

    /// `SplitAssignments` with a context the caller read (inside its own transaction, say).
    static func inboxSplitAssignments(
        messageIDs: [MessageID], triage: CoreAPIV1.TriageContext, client: CoreReadClient
    ) throws -> [MessageID: InboxSplitAssignment] {
        var result: [MessageID: InboxSplitAssignment] = [:]
        let ids = messageIDs.map(\.rawValue)
        for start in stride(from: 0, to: ids.count, by: CoreAPIV1.splitAssignmentsMessageIDsMaxItems) {
            let chunk = Array(ids[start..<min(start + CoreAPIV1.splitAssignmentsMessageIDsMaxItems, ids.count)])
            guard case .splitAssignmentsResult(let answer) = try client.call(.splitAssignments(.init(
                messageIDs: chunk, triage: triage
            ))) else { throw CoreReadClient.ReadError.unexpectedResult }
            for assignment in answer.assignments {
                result[MessageID(assignment.messageID)] = InboxSplitAssignment(
                    split: InboxSplitID(assignment.splitID), shownInImportant: assignment.shownInImportant
                )
            }
        }
        return result
    }

    /// Tab titles for toasts and ⌘K, Important and All included.
    public func inboxSplitTitles() throws -> [InboxSplitID: String] {
        var titles: [InboxSplitID: String] = [.important: "Important", .all: "All"]
        for split in try inboxSplits() {
            titles[split.id] = split.title
        }
        return titles
    }

    /// Unread conversations per tab, every tab present (0 included), with
    /// `mailboxUnreadConversationCounts`' semantics: a conversation counts once, under its
    /// split (its newest Inbox message's), when any of its Inbox messages is unread.
    /// Important also counts the conversations of splits that show there, and All counts every Inbox conversation
    /// once (the sum over the splits).
    /// `overlay` is the app's optimistic changes during an Undo window: hidden messages are
    /// left out, and a read or unread change counts as made.
    public func inboxSplitUnreadConversationCounts(
        accountFilter: MailboxAccountFilter,
        query: String,
        overlay: InboxSplitCountOverlay = InboxSplitCountOverlay()
    ) throws -> [InboxSplitID: Int] {
        let request = CoreAPIV1.SplitCounts(
            accounts: CoreReadMapping.filter(accountFilter),
            query: query.isEmpty ? nil : query,
            overlay: overlay.hidden.isEmpty && overlay.seen.isEmpty ? nil : CoreAPIV1.SplitCountOverlay(
                hidden: overlay.hidden.map(\.rawValue).sorted(),
                seen: overlay.seen.sorted { $0.key.rawValue < $1.key.rawValue }
                    .map { CoreAPIV1.SeenOverlay(messageID: $0.key.rawValue, seen: $0.value) }
            ),
            triage: try coreTriageContext()
        )
        guard case .splitCountsResult(let result) = try coreReads().call(.splitCounts(request))
        else { throw CoreReadClient.ReadError.unexpectedResult }
        return Dictionary(result.counts.map { (InboxSplitID($0.splitID), $0.unread) }, uniquingKeysWith: { first, _ in first })
    }

    /// One Inbox tab's messages, newest first (`mailboxListMessages(…split:)`), returned
    /// reminders on top, newest return first. All isn't a split: callers read the plain Inbox for it. Every message lists with its conversation, under
    /// the conversation's split, so a tab's rows group into whole conversations and agree with
    /// its unread count (`MailboxPage{list: split}`).
    func inboxSplitListMessages(
        accountFilter: MailboxAccountFilter,
        limit: Int,
        query: String,
        split: InboxSplitID
    ) throws -> [MailboxListMessage] {
        try coreReads().mailboxPage(splitQuery(accountFilter: accountFilter, query: query, split: split, limit: limit))
    }

    /// How many messages `inboxSplitListMessages` would list without a limit.
    func inboxSplitMessageCount(
        accountFilter: MailboxAccountFilter,
        query: String,
        split: InboxSplitID
    ) throws -> Int {
        try coreReads().mailboxCount(splitQuery(accountFilter: accountFilter, query: query, split: split, limit: 0))
    }

    /// `MailboxQuery{list: split}` with the context read now; `unreadOnly` as `CoreReadClient.unreadOnlyMember`.
    public func splitQuery(
        accountFilter: MailboxAccountFilter, query: String, split: InboxSplitID, limit: Int, unreadOnly: Bool = false
    ) throws -> CoreAPIV1.MailboxQuery {
        CoreAPIV1.MailboxQuery(
            list: .split, accounts: CoreReadMapping.filter(accountFilter), query: query.isEmpty ? nil : query,
            limit: min(max(limit, CoreAPIV1.mailboxQueryLimitMinimum), CoreAPIV1.mailboxQueryLimitMaximum),
            splitID: split.rawValue, triage: try coreTriageContext(), unreadOnly: CoreReadClient.unreadOnlyMember(unreadOnly)
        )
    }

    /// `ValidateInboxSplit`: the split as it is saved (trimmed title, sorted categories, normalised filter values),
    /// or the `InboxSplitValidationError` that refuses it. A `query:` criterion must parse now, in the user's zone.
    public func validatedInboxSplit(_ split: InboxSplit, now: Date = Date(), timeZone: TimeZone = .current) throws -> InboxSplit {
        guard case .validateInboxSplitResult(let result) = try coreReads().call(.validateInboxSplit(.init(
            split: InboxSplitMapping.toCore(split), now: now.timeIntervalSince1970, timeZone: timeZone.identifier
        ))) else { throw CoreReadClient.ReadError.unexpectedResult }
        if let error = result.error { throw InboxSplitMapping.error(error) }
        guard let valid = result.split, let mapped = InboxSplitMapping.split(valid, updatedAt: split.updatedAt)
        else { throw CoreReadClient.ReadError.unexpectedResult }
        return mapped
    }

    /// Whether `query` parses as the search field reads it (`ParseSearchQuery`), now in the user's zone: a split's
    /// `query:` criterion that doesn't matches nothing.
    public func searchQueryParses(_ query: String, now: Date = Date(), timeZone: TimeZone = .current) throws -> Bool {
        guard case .parseSearchQueryResult(let result) = try coreReads().call(.parseSearchQuery(.init(
            query: query, now: now.timeIntervalSince1970, timeZone: timeZone.identifier
        ))) else { throw CoreReadClient.ReadError.unexpectedResult }
        return result.parsed != nil && result.error == nil
    }

    /// `NotificationFilterRecord`: the notification extension's record for these accounts' policies and the splits
    /// as they are now (each account: its policy, the categories that leave Important, the senders pinned in or out).
    public func notificationFilterRecordAccounts(
        policies: [(address: String, policy: String)]
    ) throws -> [CoreAPIV1.NotificationFilterAccount] {
        guard case .notificationFilterRecordResult(let result) = try coreReads().call(.notificationFilterRecord(.init(
            policies: policies.map { .init(address: $0.address, policy: $0.policy) }, triage: coreTriageContext()
        ))) else { throw CoreReadClient.ReadError.unexpectedResult }
        return result.accounts
    }
}

extension SQLiteMailStore {
    /// The context a triage request sends (core-api-v1 `triageContext`): Smart Inbox on or off and each account's
    /// own address from the core's registry, the clock and the user's zone. The splits, overrides and unseen reminder returns
    /// are left out: the core reads its stored ones (P6-u2, decision 14).
    public func coreTriageContext(now: Date = Date(), timeZone: TimeZone = .current) throws -> CoreAPIV1.TriageContext {
        importDefinitionsBeforeUse()
        return try databasePool.read { try Self.coreTriageContext(in: $0, now: now, timeZone: timeZone) }
    }

    /// `coreTriageContext` read on `database` (inside the caller's transaction).
    static func coreTriageContext(in database: Database, now: Date, timeZone: TimeZone) throws -> CoreAPIV1.TriageContext {
        CoreAPIV1.TriageContext(
            smartInboxEnabled: try smartInboxEnabled(in: database),
            accounts: try registryAccounts(in: database).map {
                CoreAPIV1.TriageAccount(accountID: $0.accountID, address: $0.email)
            },
            now: now.timeIntervalSince1970, timeZone: timeZone.identifier
        )
    }

    /// The context for a list's reminder chip: the core's stored unseen returns are all the chip reads.
    public func reminderChipContext() throws -> CoreAPIV1.TriageContext {
        importDefinitionsBeforeUse()
        return CoreAPIV1.TriageContext(
            smartInboxEnabled: false, accounts: [], now: Date().timeIntervalSince1970, timeZone: TimeZone.current.identifier
        )
    }
}

/// `InboxSplit` ↔ core-api-v1's `inboxSplit` (which has no `updatedAt`).
public enum InboxSplitMapping {
    public static func toCore(_ split: InboxSplit) -> CoreAPIV1.InboxSplit {
        let source: CoreAPIV1.InboxSplitSource
        switch split.source {
        case .category(let categories):
            source = .init(kind: .category, categories: categories.map(\.rawValue).sorted())
        case .label(let id):
            source = .init(kind: .label, labelID: id)
        case .filter(let criteria):
            source = .init(kind: .filter, criteria: criteria.map {
                .init(field: CoreAPIV1.InboxSplitCriterionField(rawValue: $0.field.rawValue)!, value: $0.value)
            })
        }
        return .init(
            id: split.id.rawValue, title: split.title, source: source, position: split.position,
            alsoShowInImportant: split.alsoShowInImportant
        )
    }

    /// The core's refusal as the app's error.
    public static func error(_ error: CoreAPIV1.InboxSplitError) -> InboxSplitValidationError {
        switch error.code {
        case .missingTitle: .missingTitle
        case .titleTooLong: .titleTooLong
        case .reservedID: .reservedID
        case .emptyCategories: .emptyCategories
        case .noCriteria: .noCriteria
        case .tooManyCriteria: .tooManyCriteria
        case .invalidCriterion: .invalidCriterion(error.field.flatMap { InboxSplitFilterField(rawValue: $0.rawValue) } ?? .query)
        }
    }

    /// The core's split as the app's, stamped `updatedAt`; nil for one this build can't read (a category or field it
    /// doesn't know), which the core treats as absent too.
    public static func split(_ split: CoreAPIV1.InboxSplit, updatedAt: Date) -> InboxSplit? {
        let source: InboxSplitSource
        switch split.source.kind {
        case .category:
            var categories: Set<SmartCategory> = []
            for raw in split.source.categories ?? [] {
                guard let category = SmartCategory(rawValue: raw) else { return nil }
                categories.insert(category)
            }
            source = .category(categories)
        case .label:
            source = .label(id: split.source.labelID ?? "")
        case .filter:
            var criteria: [InboxSplitFilterCriterion] = []
            for criterion in split.source.criteria ?? [] {
                guard let field = InboxSplitFilterField(rawValue: criterion.field.rawValue) else { return nil }
                criteria.append(InboxSplitFilterCriterion(field: field, value: criterion.value))
            }
            source = .filter(criteria)
        }
        return InboxSplit(
            id: InboxSplitID(split.id), title: split.title, source: source, position: split.position,
            alsoShowInImportant: split.alsoShowInImportant, updatedAt: updatedAt
        )
    }
}
