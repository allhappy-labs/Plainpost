import Foundation
import PlainpostCore

/// What changed in the mail store, by ID (client-runtime design §3.2 item 3; slice B2): the replay of the core's
/// change log reduces its entries to one set and posts it in process with the scope signals
/// (`MailStoreChangeSignal`), so a reader can patch the rows it names instead of reloading everything.
///
/// The entries name message IDs (sync kinds, Node store ops), draft and label IDs, operation IDs (`operations`,
/// `intentChanged`), a rethread's threads and a source flip's account, and since slice B1 each entry's accounts and
/// threads (`CoreChangeEntry.accountIDs`, `threadIDs`), which land here unchanged. The core's `ChangeSetSince` makes
/// the same reduction (with each row's current state) for hosts that don't replay entries.
///
/// A scope the changes touched without naming what in it changed is in `unnamedScopes`: a reader reloads it in full,
/// as every reader does today. `.all` there (a store reset, a new store epoch, a kind this app doesn't know) means
/// reload everything.
public struct MailChangeSet: Equatable, Sendable {
    /// The last change-log seq the set covers; nil for a change no replay made.
    public var throughSeq: Int64?
    /// The scopes the changes touched, as the scope signals name them (`.all`: every scope).
    public var scopes: Set<MailStoreChangeScope>
    /// The touched scopes whose changes aren't named by ID: reload these in full.
    public var unnamedScopes: Set<MailStoreChangeScope>
    /// Messages added, changed, moved or removed.
    public var messageIDs: Set<MessageID>
    /// The messages among `messageIDs` that left the store (`removed`) or the mailbox (`softDeleted`).
    public var removedMessageIDs: Set<MessageID>
    /// Threads that changed: every entry's (a rethread's old and new thread among them).
    public var threadIDs: Set<String>
    /// Accounts that changed: every entry's, and a source flip's.
    public var accountIDs: Set<AccountID>
    public var draftIDs: Set<DraftID>
    public var labelIDs: Set<String>
    /// Intents and operations an entry names (`operations`, `intentChanged`).
    public var operationIDs: Set<String>
    /// The change kinds seen, for readers that follow one kind (new mail, user records).
    public var kinds: Set<String>
    /// When the oldest and newest change were committed (`core_changes.created`): where "a remote change committed →
    /// its row patched" starts (design §7.1 item 4).
    public var oldestCommit: Date?
    public var newestCommit: Date?

    public init(
        throughSeq: Int64? = nil,
        scopes: Set<MailStoreChangeScope> = [],
        unnamedScopes: Set<MailStoreChangeScope> = [],
        messageIDs: Set<MessageID> = [],
        removedMessageIDs: Set<MessageID> = [],
        threadIDs: Set<String> = [],
        accountIDs: Set<AccountID> = [],
        draftIDs: Set<DraftID> = [],
        labelIDs: Set<String> = [],
        operationIDs: Set<String> = [],
        kinds: Set<String> = [],
        oldestCommit: Date? = nil,
        newestCommit: Date? = nil
    ) {
        self.throughSeq = throughSeq
        self.scopes = scopes
        self.unnamedScopes = unnamedScopes
        self.messageIDs = messageIDs
        self.removedMessageIDs = removedMessageIDs
        self.threadIDs = threadIDs
        self.accountIDs = accountIDs
        self.draftIDs = draftIDs
        self.labelIDs = labelIDs
        self.operationIDs = operationIDs
        self.kinds = kinds
        self.oldestCommit = oldestCommit
        self.newestCommit = newestCommit
    }

    /// Everything may have changed: a store reset or a log on a new store epoch.
    public static func everything(throughSeq: Int64? = nil) -> MailChangeSet {
        MailChangeSet(throughSeq: throughSeq, scopes: [.all], unnamedScopes: [.all])
    }

    /// A scope signal that came without a set (a store write outside the change log, another process's hint): the
    /// scope changed, nothing in it is named.
    public static func unnamed(_ scope: MailStoreChangeScope) -> MailChangeSet {
        MailChangeSet(scopes: [scope], unnamedScopes: [scope])
    }

    /// The set a run of change-log entries makes, oldest first.
    public static func replaying(_ entries: [CoreChangeEntry]) -> MailChangeSet {
        var set = MailChangeSet()
        for entry in entries { set.record(entry) }
        return set
    }

    public var isEmpty: Bool { scopes.isEmpty && kinds.isEmpty }

    /// Whether a reader has to reload everything.
    public var reloadsEverything: Bool { unnamedScopes.contains(.all) }

    /// Whether the changes touched `scope`.
    public func touches(_ scope: MailStoreChangeScope) -> Bool {
        scopes.contains(.all) || scopes.contains(scope)
    }

    /// Whether `scope` changed without its changes being named: reload it in full.
    public func reloads(_ scope: MailStoreChangeScope) -> Bool {
        unnamedScopes.contains(.all) || unnamedScopes.contains(scope)
    }

    /// The scope signals the set stands for, in the order the replay has always posted them: `.all` alone, else
    /// each scope once.
    public var signalScopes: [MailStoreChangeScope] {
        scopes.contains(.all) ? [.all] : scopes.sorted { $0.rawValue < $1.rawValue }
    }

    public mutating func formUnion(_ other: MailChangeSet) {
        if let seq = other.throughSeq { throughSeq = max(throughSeq ?? seq, seq) }
        scopes.formUnion(other.scopes)
        unnamedScopes.formUnion(other.unnamedScopes)
        messageIDs.formUnion(other.messageIDs)
        removedMessageIDs.formUnion(other.removedMessageIDs)
        threadIDs.formUnion(other.threadIDs)
        accountIDs.formUnion(other.accountIDs)
        draftIDs.formUnion(other.draftIDs)
        labelIDs.formUnion(other.labelIDs)
        operationIDs.formUnion(other.operationIDs)
        kinds.formUnion(other.kinds)
        if let date = other.oldestCommit { oldestCommit = min(oldestCommit ?? date, date) }
        if let date = other.newestCommit { newestCommit = max(newestCommit ?? date, date) }
    }

    public func union(_ other: MailChangeSet) -> MailChangeSet {
        var set = self
        set.formUnion(other)
        return set
    }

    /// One entry's IDs, under the scope the replay signals for its kind (`CoreChangeReplayer.scope(of:)`).
    public mutating func record(_ entry: CoreChangeEntry) {
        kinds.insert(entry.kind)
        throughSeq = max(throughSeq ?? entry.seq, entry.seq)
        oldestCommit = min(oldestCommit ?? entry.created, entry.created)
        newestCommit = max(newestCommit ?? entry.created, entry.created)
        threadIDs.formUnion(entry.threadIDs)
        accountIDs.formUnion(entry.accountIDs.map { AccountID($0) })
        switch entry.kind {
        case CoreChangeKind.userRecordsChanged:
            // Its IDs are record kinds, and it reloads nothing (`userRecordsChangedNotification`).
            return
        case CoreChangeKind.mailboxChanged, CoreChangeKind.threadsGainedMessage, CoreChangeKind.newMail,
             CoreChangeKind.newMailSuppressed, CoreChangeKind.mirroredNewMail, MailStoreChangeScope.mailbox.rawValue:
            if names(.mailbox, entry.ids) { messageIDs.formUnion(entry.ids.map { MessageID($0) }) }
        case CoreChangeKind.removed, CoreChangeKind.softDeleted:
            if names(.mailbox, entry.ids) {
                let messages = entry.ids.map { MessageID($0) }
                messageIDs.formUnion(messages)
                removedMessageIDs.formUnion(messages)
            }
        case CoreChangeKind.rethreaded:
            if names(.mailbox, entry.ids) { messageIDs.formUnion(entry.ids.map { MessageID($0) }) }
            if let move = entry.move {
                if let from = move.from { threadIDs.insert(from) }
                threadIDs.insert(move.to)
            }
        case CoreChangeKind.draftSaved, CoreChangeKind.draftDeleted:
            if names(.mailbox, entry.ids) { draftIDs.formUnion(entry.ids.map { DraftID($0) }) }
        case CoreChangeKind.labelDeleted:
            if names(.mailbox, entry.ids) { labelIDs.formUnion(entry.ids) }
        case CoreChangeKind.sourceChanged:
            scopes.insert(.accounts)
            if let source = entry.source { accountIDs.insert(source.account) } else { unnamedScopes.insert(.accounts) }
        case MailStoreChangeScope.accounts.rawValue:
            if names(.accounts, entry.ids) { accountIDs.formUnion(entry.ids.map { AccountID($0) }) }
        case MailStoreChangeScope.operations.rawValue, CoreChangeKind.intentChanged:
            if names(.operations, entry.ids) { operationIDs.formUnion(entry.ids) }
        case CoreChangeKind.approvalChanged:
            // The approval queues follow the operations scope; its IDs are approvals, not operations.
            scopes.insert(.operations)
        default:
            // A kind this app doesn't know (a newer core's, or `all`): reload everything, as the scope signal
            // always has.
            let scope = CoreChangeReplayer.scope(of: entry.kind)
            scopes.insert(scope)
            unnamedScopes.insert(scope)
        }
    }

    /// Marks `scope` changed. False when `ids` is empty (an entry the core logged without IDs, or one over B1's
    /// bound, `overflow`): the scope is then unnamed, to reload in full.
    private mutating func names(_ scope: MailStoreChangeScope, _ ids: [String]) -> Bool {
        scopes.insert(scope)
        guard !ids.isEmpty else {
            unnamedScopes.insert(scope)
            return false
        }
        return true
    }
}
