import XCTest
@testable import PlainpostDB
@testable import PlainpostUI

final class MailStoreChangeMonitorTests: XCTestCase {
    /// A private center: no other test's store signal can reach the monitor.
    private func post(_ scope: MailStoreChangeScope?, to center: NotificationCenter) {
        center.post(
            name: MailStoreChangeSignal.notificationName,
            object: nil,
            userInfo: scope.map { [MailStoreChangeSignal.scopeUserInfoKey: $0.rawValue] }
        )
    }

    /// Polls until `condition` holds or a deadline passes: the debounces
    /// are real sleeps, which a loaded machine can stretch far past them.
    @MainActor
    private func waitUntil(timeout: Duration = .seconds(20), _ condition: () -> Bool) async throws {
        let deadline = ContinuousClock.now + timeout
        while !condition() {
            guard ContinuousClock.now < deadline else { return XCTFail("condition did not become true") }
            try await Task.sleep(for: .milliseconds(10))
        }
    }

    @MainActor
    func testOperationChangeDoesNotInvalidateMailboxRevision() async throws {
        let center = NotificationCenter()
        let monitor = MailStoreChangeMonitor(notificationCenter: center, observeDistributedNotifications: false)

        post(.operations, to: center)
        // The operations debounce (500 ms) is the longest: once it fired, a
        // mailbox or account debounce (200 ms) would have fired too.
        try await waitUntil { monitor.operationRevision == 1 }

        XCTAssertEqual(monitor.mailboxRevision, 0)
        XCTAssertEqual(monitor.accountRevision, 0)
        XCTAssertEqual(monitor.operationRevision, 1)
    }

    @MainActor
    func testLegacyPayloadDefaultsToAllScopes() async throws {
        let center = NotificationCenter()
        let monitor = MailStoreChangeMonitor(notificationCenter: center, observeDistributedNotifications: false)

        post(nil, to: center)
        try await waitUntil {
            monitor.mailboxRevision == 1 && monitor.accountRevision == 1 && monitor.operationRevision == 1
        }

        XCTAssertEqual(monitor.mailboxRevision, 1)
        XCTAssertEqual(monitor.accountRevision, 1)
        XCTAssertEqual(monitor.operationRevision, 1)
    }

    /// A running job's progress moves only its own revision (the approvals and the status line follow
    /// `operationRevision`, which doesn't move), at once and then at most once a second, the last step always.
    @MainActor
    func testAJobsProgressMovesOnlyItsOwnRevisionAtMostOnceASecond() async throws {
        let center = NotificationCenter()
        let monitor = MailStoreChangeMonitor(notificationCenter: center, observeDistributedNotifications: false)
        let start = ContinuousClock.now

        for _ in 0..<20 {
            post(.jobProgress, to: center)
            try await Task.sleep(for: .milliseconds(20))
        }
        try await waitUntil { monitor.jobProgressRevision >= 1 }
        if ContinuousClock.now - start < .milliseconds(900) {
            XCTAssertEqual(monitor.jobProgressRevision, 1, "the first step at once, the rest wait out the second")
        }
        // The trailing one: the last step is never dropped.
        try await waitUntil { monitor.jobProgressRevision == 2 }
        let trailingAt = ContinuousClock.now - start
        XCTAssertGreaterThanOrEqual(trailingAt, .milliseconds(950))
        try await Task.sleep(for: .milliseconds(1_200))
        XCTAssertEqual(monitor.jobProgressRevision, 2, "nothing more without a new step")
        XCTAssertEqual(monitor.operationRevision, 0, "the approvals don't read again on a step")
        XCTAssertEqual(monitor.mailboxRevision, 0)
        XCTAssertEqual(monitor.accountRevision, 0)
    }
}
