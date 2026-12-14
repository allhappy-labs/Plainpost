import Foundation
import PlainpostProtocolTypes

/// The Mac service's word to the app about its writer core's events (P4-f2): `MailboxChanged{seq}`,
/// `StoreReset` and `NewMail`, forwarded after the service handled them (its replay ran the Swift
/// follow-ups and queued the new-mail alerts first). A property-list-safe hint, like
/// `MailStoreChangeSignal`: the app reads the change log through its reader core
/// (`CoreChangeReplayer` as a follower) and never takes data from the notification. `jobsChanged` is posted on
/// the iPhone too, in process (`defaultCenter`), by its writer core's engine (`IOSCoreMailEngine`). `jobDue` and
/// `mailIntentEnded` carry data: a Direct reminder's end (`JobDue`, P6-d1s), which the app's local notification
/// follows (`LocalReminderNotifier`) and which no store read can tell afterwards (whether it alerts, and why it
/// ended), and a store-first change's end (`MailIntentEnded`, #48), which "Waiting to sync" follows without a read.
public enum CoreChangeSignal {
    /// A Direct reminder (`directSnooze`/`directRemind`) ended: the core's `JobDue`, property-list safe.
    public struct JobDue: Equatable, Sendable {
        public let jobID: String
        public let accountID: String
        /// The core's `CoreJobDueEnd` raw value: `due`, `reply`, `cancel`, `handedOff`, `returnedNow`, or a newer one.
        public let end: String
        /// Whether the return alerts (false for a quiet end, or one a block rule silences).
        public let notify: Bool
        public let messageID: String
        public let subject: String
        public let sender: String

        public init(jobID: String, accountID: String, end: String, notify: Bool, messageID: String, subject: String, sender: String) {
            self.jobID = jobID
            self.accountID = accountID
            self.end = end
            self.notify = notify
            self.messageID = messageID
            self.subject = subject
            self.sender = sender
        }

        static let keys = ["jobID", "accountID", "end", "messageID", "subject", "sender"]
    }

    /// A router pass ended a store-first change outside its request (`MailIntentEnded`; client-runtime A4): its
    /// undo window or back-off ended, or a restart's verification read settled it. Property-list safe; it carries
    /// what "Waiting to sync" needs (`QueuedMailChanges`), so no journal read follows it.
    public struct IntentEnded: Equatable, Sendable {
        public let accountID: String
        public let operationID: String
        /// The journal row's `MailIntentState` raw value (`confirmed`, `failed`, `unconfirmed`, …).
        public let state: String
        /// The dispatch's `MailIntentDispatchOutcome` raw value (`confirmed`, `failed`, `withdrawn`, `cancelled`, …).
        public let outcome: String
        /// The notice to show for a `failed` outcome, if the core gave one.
        public let failure: String?

        public init(accountID: String, operationID: String, state: String, outcome: String, failure: String? = nil) {
            self.accountID = accountID
            self.operationID = operationID
            self.state = state
            self.outcome = outcome
            self.failure = failure
        }

        /// The core's event, as the app hears it.
        public init(_ ended: CoreAPIV1.MailIntentEnded) {
            self.init(accountID: ended.accountID, operationID: ended.dispatch.operationID, state: ended.dispatch.state.rawValue,
                      outcome: ended.dispatch.outcome.rawValue, failure: ended.dispatch.failure)
        }

        /// Whether the core gave up on the change with an error to show (not a withdrawal or a cancel).
        public var failed: Bool { outcome == CoreAPIV1.MailIntentDispatchOutcome.failed.rawValue }

        static let keys = ["accountID", "operationID", "state", "outcome"]
    }

    /// A Send & Done ended in the core (`SendAndDoneEnded`): the Mac window holding the conversation Done commits it
    /// (with the Done's undo entry) or brings it back. Property-list safe.
    public struct SendAndDoneEnd: Equatable, Sendable {
        public let id: String
        public let accountID: String
        public let messageID: String
        /// The core's `SendAndDoneOutcome` raw value: `done`, `notSent`, `cancelled`, `expired`, `failed`.
        public let outcome: String
        public let undoEntryID: String?

        public init(id: String, accountID: String, messageID: String, outcome: String, undoEntryID: String? = nil) {
            self.id = id
            self.accountID = accountID
            self.messageID = messageID
            self.outcome = outcome
            self.undoEntryID = undoEntryID
        }

        public init(_ ended: CoreAPIV1.SendAndDoneEnded) {
            self.init(id: ended.id, accountID: ended.accountID, messageID: ended.messageID, outcome: ended.outcome.rawValue,
                      undoEntryID: ended.undoEntryID)
        }

        /// Whether the conversation was marked Done.
        public var isDone: Bool { outcome == CoreAPIV1.SendAndDoneOutcome.done.rawValue }

        static let keys = ["id", "accountID", "messageID", "outcome"]
    }

    public enum Event: Equatable, Sendable {
        /// The change log grew to `seq` (0: a change the log doesn't name, such as a Node store op's).
        case mailboxChanged(seq: Int64)
        /// The writer started the core's file over: reattach it and replay from 0.
        case storeReset
        /// New Inbox mail was committed (its alerts are queued by the time this arrives, or by the next
        /// `mailboxChanged`).
        case newMail
        /// A local job reported late or failed (`JobLate`, `JobFailed`; P6-j2): Undo Send re-reads its jobs.
        case jobsChanged
        /// A Direct reminder ended (`JobDue`; P6-d1s).
        case jobDue(JobDue)
        /// The calendar changed (`CalendarChanged`; P7-u1): its views read `scope` of the account again. A hint, as
        /// the others: the data stays in the core.
        case calendarChanged(accountID: String, scope: String, operationIDs: [String])
        /// The Node client's supervisor reported a changed status (`NodeClientState`; client-runtime B4a): the
        /// mailbox's status line reads the persisted `NodeClientStatus` again. A hint: the status stays in the core.
        case nodeStatusChanged
        /// A Node mirror pass committed or removed mail (`NodeMirrorCommitted`; CR-8): the feature gate asks the core
        /// again, since a Node's changed feature list (read on the pass) emits no event of its own.
        case nodeMirrorCommitted
        /// An account's sync moved (`SyncState`; client-runtime B4b): the activity list reads the syncs and their
        /// health again. A hint: the progress stays in the core.
        case syncStateChanged(accountID: String)
        /// A store-first change ended outside its request (`MailIntentEnded`; client-runtime A4): "Waiting to sync"
        /// drops it. Each one is posted, never coalesced: every change's end matters.
        case mailIntentEnded(IntentEnded)
        /// A Send & Done ended (`SendAndDoneEnded`; parity-core design, section 1).
        case sendAndDoneEnded(SendAndDoneEnd)
        /// The Reminders lists may have changed for these accounts (none: any) (`RemindersChanged`; parity-core
        /// design, section 3): the shared refresher reads them again.
        case remindersChanged(accountIDs: [String])
    }

    public static let notificationName = Notification.Name("com.marynavdovenko.Plainpost.coreChanged")
    static let eventKey = "event"
    static let seqKey = "seq"

    public static func userInfo(for event: Event) -> [String: Any] {
        switch event {
        case .mailboxChanged(let seq): [eventKey: "mailboxChanged", seqKey: NSNumber(value: seq)]
        case .storeReset: [eventKey: "storeReset"]
        case .newMail: [eventKey: "newMail"]
        case .jobsChanged: [eventKey: "jobsChanged"]
        case .jobDue(let due):
            [eventKey: "jobDue", "jobID": due.jobID, "accountID": due.accountID, "end": due.end,
             "notify": NSNumber(value: due.notify), "messageID": due.messageID, "subject": due.subject, "sender": due.sender]
        case .calendarChanged(let accountID, let scope, let operationIDs):
            [eventKey: "calendarChanged", "accountID": accountID, "scope": scope, "operationIDs": operationIDs]
        case .nodeStatusChanged: [eventKey: "nodeStatusChanged"]
        case .nodeMirrorCommitted: [eventKey: "nodeMirrorCommitted"]
        case .syncStateChanged(let accountID): [eventKey: "syncStateChanged", "accountID": accountID]
        case .mailIntentEnded(let ended):
            [eventKey: "mailIntentEnded", "accountID": ended.accountID, "operationID": ended.operationID,
             "state": ended.state, "outcome": ended.outcome].merging(ended.failure.map { ["failure": $0] } ?? [:]) { $1 }
        case .sendAndDoneEnded(let ended):
            [eventKey: "sendAndDoneEnded", "id": ended.id, "accountID": ended.accountID, "messageID": ended.messageID,
             "outcome": ended.outcome].merging(ended.undoEntryID.map { ["undoEntryID": $0] } ?? [:]) { $1 }
        case .remindersChanged(let accountIDs): [eventKey: "remindersChanged", "accountIDs": accountIDs]
        }
    }

    public static func event(from notification: Notification) -> Event? {
        switch notification.userInfo?[eventKey] as? String {
        case "mailboxChanged":
            return .mailboxChanged(seq: (notification.userInfo?[seqKey] as? NSNumber)?.int64Value ?? 0)
        case "storeReset": return .storeReset
        case "newMail": return .newMail
        case "jobsChanged": return .jobsChanged
        case "nodeStatusChanged": return .nodeStatusChanged
        case "nodeMirrorCommitted": return .nodeMirrorCommitted
        case "syncStateChanged":
            guard let accountID = notification.userInfo?["accountID"] as? String else { return nil }
            return .syncStateChanged(accountID: accountID)
        case "calendarChanged":
            let info = notification.userInfo ?? [:]
            guard let accountID = info["accountID"] as? String, let scope = info["scope"] as? String else { return nil }
            return .calendarChanged(accountID: accountID, scope: scope, operationIDs: info["operationIDs"] as? [String] ?? [])
        case "mailIntentEnded":
            let info = notification.userInfo ?? [:]
            let values = IntentEnded.keys.compactMap { info[$0] as? String }
            guard values.count == IntentEnded.keys.count else { return nil }
            return .mailIntentEnded(IntentEnded(accountID: values[0], operationID: values[1], state: values[2], outcome: values[3],
                                                failure: info["failure"] as? String))
        case "sendAndDoneEnded":
            let info = notification.userInfo ?? [:]
            let values = SendAndDoneEnd.keys.compactMap { info[$0] as? String }
            guard values.count == SendAndDoneEnd.keys.count else { return nil }
            return .sendAndDoneEnded(SendAndDoneEnd(id: values[0], accountID: values[1], messageID: values[2], outcome: values[3],
                                                    undoEntryID: info["undoEntryID"] as? String))
        case "remindersChanged":
            return .remindersChanged(accountIDs: notification.userInfo?["accountIDs"] as? [String] ?? [])
        case "jobDue":
            let info = notification.userInfo ?? [:]
            let values = JobDue.keys.map { info[$0] as? String }
            guard let notify = info["notify"] as? NSNumber, !values.contains(nil) else { return nil }
            let v = values.map { $0 ?? "" }
            return .jobDue(JobDue(jobID: v[0], accountID: v[1], end: v[2], notify: notify.boolValue, messageID: v[3], subject: v[4], sender: v[5]))
        default: return nil
        }
    }

    /// The center the service posts to and the app observes: the distributed one on the Mac.
    public static var defaultCenter: NotificationCenter {
        #if os(macOS)
        DistributedNotificationCenter.default()
        #else
        .default
        #endif
    }

    /// Where this app hears its writer core's events: `defaultCenter`, except in the seeded-store Debug app, whose
    /// store is its own (an installed service's events aren't its news), where it is this process's.
    public static var appCenter: NotificationCenter {
        #if DEBUG
        if MailStoreChangeSignal.debugKeepsChangesInProcess { return .default }
        #endif
        return defaultCenter
    }

    public static func post(_ event: Event, to center: NotificationCenter = defaultCenter) {
        #if os(macOS)
        if let distributed = center as? DistributedNotificationCenter {
            distributed.postNotificationName(notificationName, object: nil, userInfo: userInfo(for: event), deliverImmediately: true)
            return
        }
        #endif
        center.post(name: notificationName, object: nil, userInfo: userInfo(for: event))
    }
}

extension CoreChangeSignal {
    /// What the app's views hear of one of the device's writer-core events, on both apps: the Mac service forwards
    /// these (`ServiceCoreEventForwarding`, with its change-log hints) and the iPhone's engine posts them in process
    /// (`IOSCoreMailEngine`). Nil for the events no view follows.
    public static func viewEvent(_ event: CoreAPIV1.CoreEvent) -> Event? {
        switch event {
        case .storeReset: .storeReset
        // A local job late or failed (P6-j2): Undo Send re-reads its jobs.
        case .jobLate, .jobFailed: .jobsChanged
        // A Direct reminder ended (P6-d1s): the app's local notification follows it.
        case .jobDue(let due): .jobDue(JobDue(due))
        // The calendar changed (P7-u1): the calendar's views read it again through the app's reader core.
        case .calendarChanged(let changed): calendarChanged(changed)
        // The Node client's status (B4a): the status line reads it again instead of every 5 s.
        case .nodeClientState: .nodeStatusChanged
        // A mirror pass committed (CR-8): the feature gate asks the core again (the pass read the Node's features).
        case .nodeMirrorCommitted: .nodeMirrorCommitted
        // A sync's progress (B4b): the activity list reads it again instead of every 10 s.
        case .syncState(let state): .syncStateChanged(accountID: state.accountID)
        // A store-first change ended (A4): "Waiting to sync" drops it instead of reading the journal every 10 s.
        case .mailIntentEnded(let ended): .mailIntentEnded(IntentEnded(ended))
        // A Send & Done ended (parity core): the window holding its conversation Done settles it.
        case .sendAndDoneEnded(let ended): .sendAndDoneEnded(SendAndDoneEnd(ended))
        // The Reminders lists may have changed (parity core): the shared refresher reads them again.
        case .remindersChanged(let changed): .remindersChanged(accountIDs: changed.accountIDs)
        default: nil
        }
    }

    /// The core's `CalendarChanged`, as the app hears it.
    public static func calendarChanged(_ changed: CoreAPIV1.CalendarChanged) -> Event {
        .calendarChanged(accountID: changed.accountID, scope: changed.scope.rawValue, operationIDs: changed.operationIDs ?? [])
    }

    /// The hint back as the core's event (nil for a scope this build doesn't know).
    public static func coreEvent(_ event: Event) -> CoreAPIV1.CoreEvent? {
        if case .storeReset = event { return .storeReset(.init()) }
        guard case .calendarChanged(let accountID, let scope, let operationIDs) = event,
              let scope = CoreAPIV1.CalendarChangedScope(rawValue: scope) else { return nil }
        return .calendarChanged(.init(accountID: accountID, scope: scope, operationIDs: operationIDs.isEmpty ? nil : operationIDs))
    }
}

extension CoreChangeSignal.JobDue {
    /// The core's event, as the app hears it.
    public init(_ due: CoreAPIV1.JobDue) {
        self.init(jobID: due.jobID, accountID: due.accountID, end: due.end.rawValue, notify: due.notify,
                  messageID: due.messageID, subject: due.subject, sender: due.sender)
    }
}
