import PlainpostDB
import PlainpostProtocolTypes
@testable import PlainpostService
import XCTest

/// The service forwards its writer core's change events to the app (P4-f2): `MailboxChanged{seq}`, `StoreReset`
/// and `NewMail` become `CoreChangeSignal`s, and the view events (jobs, reminders, the calendar, the Node client's
/// status, a sync's state) hints of their own; logs and faults stay in the service.
final class ServiceCoreEventForwardingTests: XCTestCase {
    func testTheChangeEventsReachTheAppAndNothingElse() {
        XCTAssertEqual(
            ServiceCoreEventForwarding.forwarded(.mailboxChanged(.init(accountID: "acc", seq: 41))), .mailboxChanged(seq: 41))
        XCTAssertEqual(ServiceCoreEventForwarding.forwarded(.storeReset(.init())), .storeReset)
        XCTAssertEqual(
            ServiceCoreEventForwarding.forwarded(.newMail(.init(accountID: "acc", ids: ["m"], suppressed: []))), .newMail)
        // A sync's progress (B4b): the app's activity list reads it again; the progress itself stays in the core.
        XCTAssertEqual(ServiceCoreEventForwarding.forwarded(.syncState(.init(accountID: "acc", phase: .failed, error: "x"))),
                       .syncStateChanged(accountID: "acc"))
        // A local job late or failed (P6-j2): the app's Undo Send re-reads its jobs.
        XCTAssertEqual(ServiceCoreEventForwarding.forwarded(.jobLate(.init(
            jobID: "j", jobKind: .undoSend, accountID: "acc", dueAt: 1, beganAt: 600, lateSeconds: 599))), .jobsChanged)
        XCTAssertEqual(ServiceCoreEventForwarding.forwarded(.jobFailed(.init(
            jobID: "j", jobKind: .undoSend, accountID: "acc", failure: .sourceChanged))), .jobsChanged)
    }

    /// A Direct reminder's end reaches the app with what its local notification needs (P6-d1s), through the
    /// distributed notification's property list.
    func testAJobDueReachesTheAppWithItsEnd() throws {
        let due = CoreAPIV1.JobDue(jobID: "snooze-1", jobKind: .directSnooze, accountID: "acc", dueAt: 10, endedAt: 9,
                                   end: .returnedNow, notify: true, recorded: true, messageID: "m", subject: "Plans", sender: "Ada")
        let forwarded = try XCTUnwrap(ServiceCoreEventForwarding.forwarded(.jobDue(due)))
        let expected = CoreChangeSignal.JobDue(jobID: "snooze-1", accountID: "acc", end: "returnedNow", notify: true,
                                               messageID: "m", subject: "Plans", sender: "Ada")
        XCTAssertEqual(forwarded, .jobDue(expected))
        let plist = try PropertyListSerialization.data(fromPropertyList: CoreChangeSignal.userInfo(for: forwarded), format: .binary, options: 0)
        let decoded = try XCTUnwrap(PropertyListSerialization.propertyList(from: plist, format: nil) as? [String: Any])
        let note = Notification(name: CoreChangeSignal.notificationName, object: nil, userInfo: decoded)
        XCTAssertEqual(CoreChangeSignal.event(from: note), .jobDue(expected))
        let quiet = CoreChangeSignal.JobDue(jobID: "j", accountID: "a", end: "cancel", notify: false, messageID: "", subject: "", sender: "")
        XCTAssertEqual(CoreChangeSignal.event(from: Notification(name: CoreChangeSignal.notificationName, object: nil,
                                                                 userInfo: CoreChangeSignal.userInfo(for: .jobDue(quiet)))), .jobDue(quiet))
    }

    /// The signal survives the distributed notification's property list (P6-j2's `jobsChanged`).
    /// P7-u1: the calendar's change reaches the app's calendar (across processes, property-list safe) and becomes the
    /// core's event again there.
    func testACalendarChangeReachesTheAppsCalendar() throws {
        let changed = CoreAPIV1.CalendarChanged(accountID: "acc", scope: .receipts, operationIDs: ["op-1", "op-2"])
        let forwarded = try XCTUnwrap(ServiceCoreEventForwarding.forwarded(.calendarChanged(changed)))
        let plist = try PropertyListSerialization.data(fromPropertyList: CoreChangeSignal.userInfo(for: forwarded), format: .binary, options: 0)
        let decoded = try XCTUnwrap(PropertyListSerialization.propertyList(from: plist, format: nil) as? [String: Any])
        let event = try XCTUnwrap(CoreChangeSignal.event(from: Notification(name: CoreChangeSignal.notificationName, object: nil, userInfo: decoded)))
        XCTAssertEqual(CoreChangeSignal.coreEvent(event), .calendarChanged(changed))
        XCTAssertNil(CoreChangeSignal.coreEvent(.calendarChanged(accountID: "acc", scope: "newer-scope", operationIDs: [])))
    }

    /// Client-runtime B4a: the Node client's status reaches the app's status line as a hint (it was read every 5 s),
    /// through the distributed notification's property list.
    func testTheNodeClientsStatusReachesTheAppAsAHint() throws {
        let forwarded = try XCTUnwrap(ServiceCoreEventForwarding.forwarded(
            .nodeClientState(.init(nodeAccountID: "member-1", nodeID: "40000000-0000-4000-8000-000000000917", running: true, status: .reconnectRequired, mirrorUnreachable: false))))
        XCTAssertEqual(forwarded, .nodeStatusChanged)
        let sync = CoreChangeSignal.userInfo(for: .syncStateChanged(accountID: "acc"))
        let syncPlist = try PropertyListSerialization.data(fromPropertyList: sync, format: .binary, options: 0)
        let syncDecoded = try XCTUnwrap(PropertyListSerialization.propertyList(from: syncPlist, format: nil) as? [String: Any])
        XCTAssertEqual(CoreChangeSignal.event(from: Notification(name: CoreChangeSignal.notificationName, object: nil, userInfo: syncDecoded)),
                       .syncStateChanged(accountID: "acc"))
        let plist = try PropertyListSerialization.data(fromPropertyList: CoreChangeSignal.userInfo(for: forwarded), format: .binary, options: 0)
        let decoded = try XCTUnwrap(PropertyListSerialization.propertyList(from: plist, format: nil) as? [String: Any])
        XCTAssertEqual(CoreChangeSignal.event(from: Notification(name: CoreChangeSignal.notificationName, object: nil, userInfo: decoded)),
                       .nodeStatusChanged)
    }

    /// #48: a store-first change's end (`MailIntentEnded`) reaches the app's "Waiting to sync" with what it needs,
    /// through the distributed notification's property list, with or without the core's notice.
    func testAMailIntentEndReachesTheAppWithItsOutcome() throws {
        let failed = CoreAPIV1.MailIntentEnded(accountID: "acc", dispatch: .init(
            operationID: "op-1", route: .direct, state: .failed, outcome: .failed, failure: "Couldn’t move to X."))
        let forwarded = try XCTUnwrap(ServiceCoreEventForwarding.forwarded(.mailIntentEnded(failed)))
        let expected = CoreChangeSignal.IntentEnded(accountID: "acc", operationID: "op-1", state: "failed", outcome: "failed",
                                                    failure: "Couldn’t move to X.")
        XCTAssertEqual(forwarded, .mailIntentEnded(expected))
        XCTAssertTrue(expected.failed)
        let confirmed = CoreChangeSignal.IntentEnded(accountID: "acc", operationID: "op-2", state: "confirmed", outcome: "confirmed")
        for event in [forwarded, .mailIntentEnded(confirmed)] {
            let plist = try PropertyListSerialization.data(fromPropertyList: CoreChangeSignal.userInfo(for: event), format: .binary, options: 0)
            let decoded = try XCTUnwrap(PropertyListSerialization.propertyList(from: plist, format: nil) as? [String: Any])
            XCTAssertEqual(CoreChangeSignal.event(from: Notification(name: CoreChangeSignal.notificationName, object: nil, userInfo: decoded)), event)
        }
        XCTAssertFalse(confirmed.failed)
        XCTAssertNil(CoreChangeSignal.event(from: Notification(name: CoreChangeSignal.notificationName, object: nil,
                                                               userInfo: ["event": "mailIntentEnded", "accountID": "acc"])))
    }

    func testTheJobsSignalRoundTripsThroughItsNotification() {
        let note = Notification(name: CoreChangeSignal.notificationName, object: nil,
                                userInfo: CoreChangeSignal.userInfo(for: .jobsChanged))
        XCTAssertEqual(CoreChangeSignal.event(from: note), .jobsChanged)
    }

    /// A finished pass gets the app's post-sync work (Smart Inbox, search upkeep); a failed or running one doesn't.
    func testAFinishedPassStartsTheAppsPostSyncWork() {
        XCTAssertTrue(ServiceCoreEventForwarding.passFinished(.syncState(.init(accountID: "acc", phase: .done))))
        XCTAssertFalse(ServiceCoreEventForwarding.passFinished(.syncState(.init(accountID: "acc", phase: .failed, error: "x"))))
        XCTAssertFalse(ServiceCoreEventForwarding.passFinished(.syncState(.init(accountID: "acc", phase: .syncing))))
        XCTAssertFalse(ServiceCoreEventForwarding.passFinished(.mailboxChanged(.init(accountID: "acc", seq: 1))))
    }
}
