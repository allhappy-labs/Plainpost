import Foundation
import GRDB
import PlainpostCore
import PlainpostProtocolTypes

/// The account source fences (phase 6 plan, decision 7; P6-e). A write decided under an account's mail source
/// (Direct, a Sync Node account in Node mode or in fallback) must not land once the source moved on: a flip
/// (the supervisor's fallback, a switch, a release) bumps the source's generation, and work recorded at the old
/// one is stale. The fences read the core's `MailSources` (no attach SQL), and what they do depends on the write:
///
/// - **A write with a core or provider effect** (`RecordRuleActions`, `SaveDraft`, the label batch) is checked
///   here for the source's kind and generation, then sent to the core with that generation, which the core
///   checks again in its own transaction (`expectedSourceGeneration`, `expectedSource`): a flip between the two is
///   refused there, atomically.
/// - **An app-DB-only artifact** (`durable_operation_artifacts`, the Smart Inbox jobs, `message_translations`):
///   1. `require` before the transaction, and record the generation on the row;
///   2. after the commit, `isCurrent`; if the generation moved, delete (or, for a job, cancel) exactly the rows
///      just written, by row ID, and refuse the write;
///   3. at the point of use (a job claim, its lease, pause and resume, an artifact or cached translation read),
///      compare the recorded generation with `MailSources` and refuse a stale row.
/// - **Deletion** records the generation on `account_deletion_intents`; an open intent makes the core refuse a
///   flip (`deletionPending`), and the core's purge checks the generation.
/// - **Reads** only `require`.
///
/// Every refusal is `NodeMailModeStoreError.generationConflict`, as the attach fences threw.
public struct CoreSourceFence: Sendable {
    /// What a fenced write accepts besides an unchanged generation.
    public enum Requirement: Equatable, Sendable {
        /// A Direct account; with `allowNodeFallback`, a Sync Node account in fallback (this device syncs it) too.
        case direct(allowNodeFallback: Bool)
        /// Any source, at the same generation: local-only work (a translation of the stored body) that any source
        /// may run and a source change since must not finish.
        case unchanged
        /// A Sync Node account, in either mode.
        case nodeBacked
        /// A Direct account, or a Sync Node account this device mirrors (Node mode): changes that stay on this
        /// device and in the core, such as labels.
        case localMail

        public static let direct = Requirement.direct(allowNodeFallback: false)
    }

    /// The account's `account_mail_sources` row, nil without one.
    let sourceRow: @Sendable (AccountID) throws -> CoreAPIV1.MailSourceRow?

    public init(reads: CoreReadClient) {
        sourceRow = { try reads.mailSourceRow(accountID: $0) }
    }

    init(sourceRow: @escaping @Sendable (AccountID) throws -> CoreAPIV1.MailSourceRow?) {
        self.sourceRow = sourceRow
    }

    /// Throws `generationConflict` unless the account's source row exists, meets `requirement` and is at
    /// `generation`.
    public func require(_ requirement: Requirement, accountID: AccountID, generation: Int64) throws {
        let row = try sourceRow(accountID)
        guard Self.accepts(row, requirement: requirement, generation: generation) else {
            throw NodeMailModeStoreError.generationConflict
        }
        #if DEBUG
        Self.reached(.read, accountID: accountID)
        #endif
    }

    /// After a write's commit (step 2): whether the account's source is still at `generation`.
    public func isCurrent(accountID: AccountID, generation: Int64) throws -> Bool {
        #if DEBUG
        Self.reached(.committed, accountID: accountID)
        #endif
        return try sourceRow(accountID)?.generation == Int(generation)
    }

    /// The current generation of the account's source row, nil without one.
    public func generation(accountID: AccountID) throws -> Int64? {
        try sourceRow(accountID).map { Int64($0.generation) }
    }

    /// Whether `row` meets `requirement` at `generation`. No row meets none (an account with no source row has
    /// never been fenced: the attach fences refused it too).
    public static func accepts(_ row: CoreAPIV1.MailSourceRow?, requirement: Requirement, generation: Int64) -> Bool {
        guard let row, row.generation == Int(generation) else { return false }
        let direct = row.source == AccountMailSourceKind.direct.rawValue
        let nodeBacked = row.source == AccountMailSourceKind.nodeBacked.rawValue
        switch requirement {
        case .unchanged:
            return true
        case .direct(let allowNodeFallback):
            return direct || (allowNodeFallback && nodeBacked && row.mode == NodeBackedMode.fallback.rawValue)
        case .nodeBacked:
            return nodeBacked
        case .localMail:
            return direct || (nodeBacked && row.mode == NodeBackedMode.node.rawValue)
        }
    }

    #if DEBUG
    /// Where a fenced write is (tests interleave a source flip and its replay there).
    public enum Stage: Sendable {
        /// The fence's `MailSources` read passed (before the write's transaction or core call).
        case read
        /// The write committed; its post-commit re-check is next.
        case committed
    }

    nonisolated(unsafe) private static var hook: ((Stage, AccountID) -> Void)?
    private static let hookLock = NSLock()

    /// Runs `body` with `hook` called at each fence stage (DEBUG; one at a time per process).
    public static func withTestHook<T>(_ hook: @escaping (Stage, AccountID) -> Void, _ body: () throws -> T) rethrows -> T {
        hookLock.withLock { Self.hook = hook }
        defer { hookLock.withLock { Self.hook = nil } }
        return try body()
    }

    private static func reached(_ stage: Stage, accountID: AccountID) {
        let hook = hookLock.withLock { Self.hook }
        hook?(stage, accountID)
    }
    #endif
}

/// The account source a core write was decided under (P6-e): the core refuses the write unless the account's
/// source row is at `generation` in the write's own transaction.
public struct CoreExpectedSource: Equatable, Sendable {
    public var accountID: AccountID
    public var generation: Int64

    public init(accountID: AccountID, generation: Int64) {
        self.accountID = accountID
        self.generation = generation
    }
}

extension SQLiteMailStore {
    /// The fences over this store's core (`coreReads()`).
    public func sourceFence(_ function: String = #function) throws -> CoreSourceFence {
        CoreSourceFence(reads: try coreReads(function))
    }

    /// The fences over the core of the store `database`'s connection belongs to (`coreReads(attachedTo:)`, no attach
    /// since P6-f), for the static checks that run inside an app-DB transaction (the at-use checks: a job's claim, its lease, pause and resume; and the reads).
    static func sourceFence(_ database: Database, _ function: String = #function) throws -> CoreSourceFence {
        CoreSourceFence(reads: try coreReads(attachedTo: database, function))
    }
}
