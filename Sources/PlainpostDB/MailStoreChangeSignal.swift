import Foundation

public enum MailStoreChangeScope: String, CaseIterable, Sendable {
    case mailbox
    case accounts
    case operations
    /// A running job reported progress (`SQLiteMailStore.updateJobProgress`): only the views that show it move
    /// (Settings › Advanced), throttled; `.operations`' readers (approvals, the status line's journal rows, Smart
    /// Inbox's watchers) don't hear it, as nothing they read changed.
    case jobProgress
    case all
}

/// A property-list-safe hint that another process committed local data.
/// Receivers always reload from SQLite; the notification is never data authority.
///
/// A replay of the core's change log also says what changed (`MailChangeSet`, client-runtime design §3.2 item 3):
/// in process the set rides on each of its scope signals (`changesUserInfoKey`); across processes only the seq it
/// replayed through goes (`seqUserInfoKey`), so no mail data crosses processes. A process that follows the log
/// itself (the Mac app's `MacCoreChangeFollower`) replays to that seq and posts the set in process.
public enum MailStoreChangeSignal {
    public static let notificationName = Notification.Name("com.marynavdovenko.Plainpost.storeChanged")
    public static let scopeUserInfoKey = "scope"
    /// In process only: the `MailChangeSet` the signal is part of.
    public static let changesUserInfoKey = "changes"
    /// The change-log seq a replay posted the signal for; the cross-process copy carries it instead of the set.
    public static let seqUserInfoKey = "seq"

#if DEBUG
    /// Set once at launch by the seeded-store Debug app, whose temporary store is no other
    /// process's business: its changes stay in-process, so the installed Plainpost and
    /// PlainpostService never hear of them.
    nonisolated(unsafe) public static var debugKeepsChangesInProcess = false
#endif

    public static func post(scope: MailStoreChangeScope = .all) {
        let userInfo = [scopeUserInfoKey: scope.rawValue]
        NotificationCenter.default.post(
            name: notificationName,
            object: nil,
            userInfo: userInfo
        )
#if DEBUG
        if debugKeepsChangesInProcess { return }
#endif
#if os(macOS)
        DistributedNotificationCenter.default().postNotificationName(
            notificationName,
            object: nil,
            userInfo: userInfo,
            deliverImmediately: true
        )
#endif
    }

    /// This process's observers only: what a process tells itself about a change another process
    /// already announced across processes (the Mac app's change-log follower, P4-f2).
    public static func postInProcess(scope: MailStoreChangeScope) {
        NotificationCenter.default.post(name: notificationName, object: nil, userInfo: [scopeUserInfoKey: scope.rawValue])
    }

    /// A replay's changes: one signal per scope they touched (`signalScopes`), each carrying the set in process and
    /// its seq across processes.
    public static func post(_ changes: MailChangeSet) {
        for scope in changes.signalScopes {
            NotificationCenter.default.post(name: notificationName, object: nil, userInfo: inProcessUserInfo(scope, changes))
#if DEBUG
            if debugKeepsChangesInProcess { continue }
#endif
#if os(macOS)
            var hint: [String: Any] = [scopeUserInfoKey: scope.rawValue]
            if let seq = changes.throughSeq { hint[seqUserInfoKey] = NSNumber(value: seq) }
            DistributedNotificationCenter.default().postNotificationName(
                notificationName, object: nil, userInfo: hint, deliverImmediately: true
            )
#endif
        }
    }

    /// A follower's replay of changes another process already announced: this process's observers only.
    public static func postInProcess(_ changes: MailChangeSet) {
        for scope in changes.signalScopes {
            NotificationCenter.default.post(name: notificationName, object: nil, userInfo: inProcessUserInfo(scope, changes))
        }
    }

    private static func inProcessUserInfo(_ scope: MailStoreChangeScope, _ changes: MailChangeSet) -> [String: Any] {
        var userInfo: [String: Any] = [scopeUserInfoKey: scope.rawValue, changesUserInfoKey: changes]
        if let seq = changes.throughSeq { userInfo[seqUserInfoKey] = NSNumber(value: seq) }
        return userInfo
    }

    /// The set a signal carries in process; nil for a signal without one (a store write outside the change log,
    /// or another process's).
    public static func changes(from notification: Notification) -> MailChangeSet? {
        notification.userInfo?[changesUserInfoKey] as? MailChangeSet
    }

    /// The seq a replay posted the signal for; nil for a signal no replay posted.
    public static func seq(from notification: Notification) -> Int64? {
        (notification.userInfo?[seqUserInfoKey] as? NSNumber)?.int64Value
    }

    public static func scope(from notification: Notification) -> MailStoreChangeScope {
        guard let rawValue = notification.userInfo?[scopeUserInfoKey] as? String,
              let scope = MailStoreChangeScope(rawValue: rawValue) else {
            return .all
        }
        return scope
    }
}
