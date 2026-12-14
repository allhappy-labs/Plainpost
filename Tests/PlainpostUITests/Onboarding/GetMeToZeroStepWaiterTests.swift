import Foundation
import PlainpostDB
@testable import PlainpostUI
import XCTest

/// Client-runtime B4e: Get Me To Zero's onboarding step reads the first sync and the old-mail count again on a
/// signal (a mail change, a sync's move), not every second; only its longest wait is a clock.
@MainActor
final class GetMeToZeroStepWaiterTests: XCTestCase {
    private let storeCenter = NotificationCenter()
    private let coreChanges = NotificationCenter()

    private func waiter(longestWait: Duration = .seconds(120)) -> GetMeToZeroStepWaiter {
        GetMeToZeroStepWaiter(
            storeChanges: MailStoreChangeMonitor(notificationCenter: storeCenter, observeDistributedNotifications: false),
            coreChanges: coreChanges, longestWait: longestWait)
    }

    func testAMailChangeNotATimerShowsTheOldMail() async {
        var reads = 0
        var count = 0
        let waiter = waiter()
        let result = Task { await waiter.wait(firstSyncFinished: { false }, count: { reads += 1; return count }) }
        await waitUntil { reads == 1 }
        try? await Task.sleep(for: .milliseconds(1_200))
        XCTAssertEqual(reads, 1, "nothing reads again without a signal")

        count = 4
        storeCenter.post(name: MailStoreChangeSignal.notificationName, object: nil,
                         userInfo: [MailStoreChangeSignal.scopeUserInfoKey: MailStoreChangeScope.mailbox.rawValue])
        let next = await result.value
        XCTAssertEqual(next, .show)
        XCTAssertEqual(reads, 2)
    }

    func testASyncsMoveFinishesTheStepWhenThereIsNothingToMark() async {
        var finished = false
        var reads = 0
        let waiter = waiter()
        let result = Task { await waiter.wait(firstSyncFinished: { finished }, count: { reads += 1; return 0 }) }
        await waitUntil { reads == 1 }
        finished = true
        CoreChangeSignal.post(.syncStateChanged(accountID: "acc"), to: coreChanges)
        let next = await result.value
        XCTAssertEqual(next, .finish)
    }

    func testAFirstSyncThatNeverEndsLetsOnboardingGoAtTheLongestWait() async {
        let waiter = waiter(longestWait: .milliseconds(200))
        let next = await waiter.wait(firstSyncFinished: { false }, count: { 0 })
        XCTAssertEqual(next, .finish)
    }

    func testACancelledStepReturnsNothing() async {
        let waiter = waiter()
        let result = Task { await waiter.wait(firstSyncFinished: { false }, count: { 0 }) }
        try? await Task.sleep(for: .milliseconds(50))
        result.cancel()
        let next = await result.value
        XCTAssertNil(next)
    }

    private func waitUntil(file: StaticString = #filePath, line: UInt = #line, _ condition: () -> Bool) async {
        let deadline = ContinuousClock.now + .seconds(2)
        while !condition() {
            guard ContinuousClock.now < deadline else { return XCTFail("timed out", file: file, line: line) }
            try? await Task.sleep(for: .milliseconds(5))
        }
    }
}
