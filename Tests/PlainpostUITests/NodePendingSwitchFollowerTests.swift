import Foundation
import PlainpostAccounts
import PlainpostCore
import PlainpostDB
@testable import PlainpostUI
import XCTest

/// Client-runtime B4f: both apps check the core switcher's pending switches on an accounts change (a switch's
/// `sourceChanged`, so a switch shows as soon as the core makes it), and on a timer, once a minute, only while one
/// still waits (it was every 15 s, from when the app ran the switch itself).
@MainActor
final class NodePendingSwitchFollowerTests: XCTestCase {
    private let center = NotificationCenter()

    private func follower(recheck: Duration) -> NodePendingSwitchFollower {
        NodePendingSwitchFollower(
            storeChanges: MailStoreChangeMonitor(notificationCenter: center, observeDistributedNotifications: false),
            recheckInterval: recheck)
    }

    private func postAccountsChange() {
        center.post(name: MailStoreChangeSignal.notificationName, object: nil,
                    userInfo: [MailStoreChangeSignal.scopeUserInfoKey: MailStoreChangeScope.accounts.rawValue])
    }

    func testAnAccountsChangeNotATimerChecksWhenNoSwitchWaits() async {
        var checks = 0
        let follower = follower(recheck: .milliseconds(100))
        let following = Task { await follower.follow { checks += 1; return false } }
        defer { following.cancel() }
        await waitUntil { checks == 1 }
        try? await Task.sleep(for: .milliseconds(350))
        XCTAssertEqual(checks, 1, "nothing waits, so nothing checks on a timer")
        postAccountsChange()
        await waitUntil { checks == 2 }
    }

    func testAWaitingSwitchIsCheckedAgainUntilItEnds() async {
        var checks = 0
        var waiting = true
        let follower = follower(recheck: .milliseconds(100))
        let following = Task { await follower.follow { checks += 1; return waiting } }
        defer { following.cancel() }
        await waitUntil { checks >= 2 }
        waiting = false
        let ended = checks + 1
        await waitUntil { checks >= ended }
        let settled = checks
        try? await Task.sleep(for: .milliseconds(350))
        XCTAssertEqual(checks, settled, "the switch ended: no more rechecks")
    }

    func testTheMovesModelSaysWhetherASwitchWaits() {
        let model = SyncNodeAccountMoveModel { _ in .moved }
        XCTAssertFalse(model.hasWaitingSwitch)
        model.refresh(pendingSwitches: [AccountID("a"): .problem("No", code: nil)])
        XCTAssertFalse(model.hasWaitingSwitch)
        model.refresh(pendingSwitches: [AccountID("a"): .problem("No", code: nil), AccountID("b"): .waiting])
        XCTAssertTrue(model.hasWaitingSwitch)
        model.refresh(pendingSwitches: [AccountID("b"): .switching])
        XCTAssertTrue(model.hasWaitingSwitch)
    }

    private func waitUntil(file: StaticString = #filePath, line: UInt = #line, _ condition: () -> Bool) async {
        let deadline = ContinuousClock.now + .seconds(2)
        while !condition() {
            guard ContinuousClock.now < deadline else { return XCTFail("timed out", file: file, line: line) }
            try? await Task.sleep(for: .milliseconds(5))
        }
    }
}
