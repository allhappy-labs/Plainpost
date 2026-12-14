import Foundation
import XCTest
@testable import PlainpostCore
@testable import PlainpostDB
import PlainpostOperations
import PlainpostTestSupport
@testable import PlainpostUI

/// The device mail engine's scheduling rules both apps share.
final class DeviceMailScheduleTests: XCTestCase {
    // MARK: Lifecycle gate (R4 M1)

    private final class Recorder: @unchecked Sendable {
        private let lock = NSLock()
        private var states: [DeviceMailLifecycle] = []
        func record(_ state: DeviceMailLifecycle) { lock.withLock { states.append(state) } }
        var sent: [DeviceMailLifecycle] { lock.withLock { states } }
    }

    func testABackgroundWindowEndingAfterTheAppOpenedLeavesTheCoreRunning() {
        let gate = DeviceMailLifecycleGate()
        let core = Recorder()
        gate.scene(.suspending, apply: core.record)      // the app left
        gate.beginWindow(apply: core.record)              // BGAppRefresh: RunFor
        gate.scene(.foreground, apply: core.record)       // the user opened the app meanwhile
        gate.endWindow(apply: core.record)                // RunFor returned
        XCTAssertEqual(core.sent, [.suspending, .foreground, .foreground],
                       "the window's end must not checkpoint the core under the foreground")
    }

    func testABackgroundWindowWhileTheAppIsAwayResumesAndCheckpointsTheCore() {
        let gate = DeviceMailLifecycleGate()
        let core = Recorder()
        gate.scene(.suspending, apply: core.record)
        gate.beginWindow(apply: core.record)
        gate.endWindow(apply: core.record)
        XCTAssertEqual(core.sent, [.suspending, .foreground, .suspending])
    }

    func testLeavingDuringAWindowCheckpointsWhenTheWindowEnds() {
        let gate = DeviceMailLifecycleGate()
        let core = Recorder()
        gate.scene(.foreground, apply: core.record)
        gate.beginWindow(apply: core.record)              // nothing to resume: the app is in use
        gate.scene(.suspending, apply: core.record)       // the window still runs
        XCTAssertEqual(core.sent, [.foreground])
        gate.endWindow(apply: core.record)
        XCTAssertEqual(core.sent, [.foreground, .suspending])
    }

    func testAwayMeansNeitherForegroundNorAWindow() {
        let gate = DeviceMailLifecycleGate()
        XCTAssertTrue(gate.isAway)
        gate.scene(.foreground) { _ in }
        XCTAssertFalse(gate.isAway)
        gate.scene(.suspending) { _ in }
        XCTAssertTrue(gate.isAway)
        gate.beginWindow { _ in }
        XCTAssertFalse(gate.isAway, "a BGTask window keeps the core running")
        gate.endWindow { _ in }
        XCTAssertTrue(gate.isAway)
    }

    func testOverlappingWindowsCheckpointOnceTheLastEnds() {
        let gate = DeviceMailLifecycleGate()
        let core = Recorder()
        gate.beginWindow(apply: core.record)
        gate.beginWindow(apply: core.record)
        gate.endWindow(apply: core.record)
        gate.endWindow(apply: core.record)
        gate.endWindow(apply: core.record)                // an unmatched end changes nothing
        XCTAssertEqual(core.sent, [.foreground, .suspending])
    }

    // MARK: Periodic pass (R4 M7)

    func testThePeriodicPassSyncsEveryAccountInstantUpdatesOnOrOff() throws {
        let url = SQLiteTestFiles.databaseURL("schedule")
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let on = AccountID("acc_b_on"), off = AccountID("acc_a_off"), unread = AccountID("acc_c_no_preferences")
        try store.cacheAccounts([on, off, unread].map {
            Account(id: $0, displayName: $0.rawValue, email: EmailAddress("\($0.rawValue)@example.test"),
                    imapHost: "imap.example.test", smtpHost: "smtp.example.test")
        })
        try store.saveSyncPreferences(MailSyncPreferences(accountID: on, realTimeMonitoringEnabled: true))
        try store.saveSyncPreferences(MailSyncPreferences(accountID: off, realTimeMonitoringEnabled: false))

        XCTAssertEqual(MailMonitorSchedule.periodicPassAccountIDs([on, off, unread, on], preferences: store), [off, on, unread])
        XCTAssertEqual(MailMonitorSchedule.periodicPassAccountIDs([], preferences: store), [])
        XCTAssertTrue(MailMonitorSchedule.pollsPeriodically(instantUpdates: false))
        XCTAssertFalse(MailMonitorSchedule.watchesWithIDLE(instantUpdates: false))
        XCTAssertTrue(MailMonitorSchedule.watchesWithIDLE(instantUpdates: true))
        XCTAssertEqual(MailMonitorSchedule.periodicInterval, .seconds(300))
    }

    @MainActor
    func testTheIPhoneMonitorUsesTheSharedInterval() {
        XCTAssertEqual(PlainpostAppRuntime.mailMonitorFallbackInterval, MailMonitorSchedule.periodicInterval)
    }
}
