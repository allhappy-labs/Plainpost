import XCTest
import PlainpostDB
@testable import PlainpostUI

/// The Reminders lists stay true while nothing asks, on both apps: the core's `RemindersChanged` reads them again.
/// When the core says so (its burst policy) is pinned by the Go core's reminders_changed_test.go.
@MainActor
final class ReminderListsRefresherTests: XCTestCase {
    private func settle(_ condition: () -> Bool, timeout: TimeInterval = 5) async {
        let end = Date().addingTimeInterval(timeout)
        while !condition(), Date() < end { try? await Task.sleep(for: .milliseconds(10)) }
    }

    func testTheCoresWordReloadsTheLists() async {
        let center = NotificationCenter()
        var reloads = 0
        let subject = ReminderListsRefresher(reload: { reloads += 1 }, center: center)
        subject.start()
        CoreChangeSignal.post(.remindersChanged(accountIDs: ["a"]), to: center)
        await settle { reloads == 1 }
        XCTAssertEqual(reloads, 1)
    }

    /// Other core events read nothing.
    func testOtherEventsReadNothing() async {
        let center = NotificationCenter()
        var reloads = 0
        let subject = ReminderListsRefresher(reload: { reloads += 1 }, center: center)
        subject.start()
        CoreChangeSignal.post(.nodeMirrorCommitted, to: center)
        CoreChangeSignal.post(.mailboxChanged(seq: 3), to: center)
        try? await Task.sleep(for: .milliseconds(100))
        XCTAssertEqual(reloads, 0)
    }

    /// A word while a read runs is one more read once it ends, however many came.
    func testWordsDuringAReadFoldIntoOneMore() async {
        var reloads = 0
        var release: CheckedContinuation<Void, Never>?
        let subject = ReminderListsRefresher(reload: {
            reloads += 1
            if reloads == 1 { await withCheckedContinuation { release = $0 } }
        }, center: NotificationCenter())
        subject.remindersChanged()
        await settle { release != nil }
        subject.remindersChanged()
        subject.remindersChanged()
        release?.resume()
        await settle { reloads == 2 }
        try? await Task.sleep(for: .milliseconds(50))
        XCTAssertEqual(reloads, 2)
    }

    func testTheEventRoundTripsThroughItsNotification() {
        let info = CoreChangeSignal.userInfo(for: .remindersChanged(accountIDs: ["a", "b"]))
        let note = Notification(name: CoreChangeSignal.notificationName, object: nil, userInfo: info)
        XCTAssertEqual(CoreChangeSignal.event(from: note), .remindersChanged(accountIDs: ["a", "b"]))
        let ended = CoreChangeSignal.SendAndDoneEnd(id: "sd-1", accountID: "acc", messageID: "m1", outcome: "done", undoEntryID: "u1")
        let doneNote = Notification(name: CoreChangeSignal.notificationName, object: nil,
                                    userInfo: CoreChangeSignal.userInfo(for: .sendAndDoneEnded(ended)))
        XCTAssertEqual(CoreChangeSignal.event(from: doneNote), .sendAndDoneEnded(ended))
    }
}
