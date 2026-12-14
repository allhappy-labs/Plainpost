import Foundation
import PlainpostDB
@testable import PlainpostUI
import XCTest

/// Client-runtime B4c: Settings › Advanced reads its activity again on a signal (a job write, a mail change, a
/// sync's or job's core event), never on a timer.
@MainActor
final class OperationsActivityFollowerTests: XCTestCase {
    func testASignalNotATimerReadsTheActivityAgain() async {
        let storeCenter = NotificationCenter()
        let coreChanges = NotificationCenter()
        let follower = OperationsActivityFollower(
            storeChanges: MailStoreChangeMonitor(notificationCenter: storeCenter, observeDistributedNotifications: false),
            coreChanges: coreChanges)
        var reads = 0
        let following = Task { await follower.follow { reads += 1 } }
        defer { following.cancel() }
        await waitUntil { reads == 1 }
        try? await Task.sleep(for: .milliseconds(700))
        XCTAssertEqual(reads, 1, "the page reads once when it opens, then only on a signal")

        // A job queued, claimed, moved on or ended (the operations change, after its 500 ms window).
        storeCenter.post(name: MailStoreChangeSignal.notificationName, object: nil,
                         userInfo: [MailStoreChangeSignal.scopeUserInfoKey: MailStoreChangeScope.operations.rawValue])
        await waitUntil { reads == 2 }
        // Mail changed (a sync's new mail, Smart Inbox's moves).
        storeCenter.post(name: MailStoreChangeSignal.notificationName, object: nil,
                         userInfo: [MailStoreChangeSignal.scopeUserInfoKey: MailStoreChangeScope.mailbox.rawValue])
        await waitUntil { reads == 3 }
        // A sync moved, a job was late or failed.
        CoreChangeSignal.post(.syncStateChanged(accountID: "acc"), to: coreChanges)
        await waitUntil { reads == 4 }
        CoreChangeSignal.post(.jobsChanged, to: coreChanges)
        await waitUntil { reads == 5 }
        // A running job's progress (its own scope, at most once a second).
        storeCenter.post(name: MailStoreChangeSignal.notificationName, object: nil,
                         userInfo: [MailStoreChangeSignal.scopeUserInfoKey: MailStoreChangeScope.jobProgress.rawValue])
        await waitUntil { reads == 6 }
        // Not the page's.
        CoreChangeSignal.post(.nodeStatusChanged, to: coreChanges)
        try? await Task.sleep(for: .milliseconds(100))
        XCTAssertEqual(reads, 6)

        following.cancel()
        await following.value
        CoreChangeSignal.post(.jobsChanged, to: coreChanges)
        try? await Task.sleep(for: .milliseconds(50))
        XCTAssertEqual(reads, 6, "a closed page reads nothing")
    }

    private func waitUntil(file: StaticString = #filePath, line: UInt = #line, _ condition: () -> Bool) async {
        let deadline = ContinuousClock.now + .seconds(2)
        while !condition() {
            guard ContinuousClock.now < deadline else { return XCTFail("timed out", file: file, line: line) }
            try? await Task.sleep(for: .milliseconds(5))
        }
    }
}
