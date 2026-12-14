import Foundation
import PlainpostCore
import Synchronization
import XCTest

/// STO-5: the process's damaged-storage signal. A core response refused `store_corrupt` reports it once (one
/// notification) until a reset clears it; the app's prompt claims it once per damage.
final class MailStorageDamageMonitorTests: XCTestCase {
    func testAStoreCorruptResponseReportsItAndNothingElseDoes() {
        let monitor = MailStorageDamageMonitor()
        monitor.inspect(Data(#"{"ok":true,"result":{"kind":"MailboxPageResult","messages":[]}}"#.utf8))
        monitor.inspect(Data(#"{"ok":false,"error":{"code":"store_unavailable","message":"no store"}}"#.utf8))
        // A message whose text names the code is JSON-escaped inside its string: not an answer.
        monitor.inspect(Data(#"{"ok":true,"result":{"subject":"{\"code\":\"store_corrupt\"}"}}"#.utf8))
        XCTAssertFalse(monitor.isDamaged)
        monitor.inspect(Data(#"{"ok":false,"error":{"code":"store_corrupt","message":"database disk image is malformed"}}"#.utf8))
        XCTAssertTrue(monitor.isDamaged)
    }

    func testItNotifiesOncePerDamageAndTheAppAsksOnce() {
        let monitor = MailStorageDamageMonitor()
        let count = PostCount()
        var posted: Int { count.value.withLock { $0 } }
        let observer = NotificationCenter.default.addObserver(
            forName: MailStorageDamageMonitor.damageReported, object: monitor, queue: nil) { _ in count.value.withLock { $0 += 1 } }
        defer { NotificationCenter.default.removeObserver(observer) }
        XCTAssertFalse(monitor.claimPrompt(), "nothing to ask about yet")
        monitor.report()
        monitor.report()
        XCTAssertEqual(posted, 1)
        XCTAssertTrue(monitor.claimPrompt())
        XCTAssertFalse(monitor.claimPrompt(), "once per damage, whichever prompt asks")
        monitor.clear()
        XCTAssertFalse(monitor.isDamaged)
        monitor.report()
        XCTAssertEqual(posted, 2, "after a reset the next damage reports again")
        XCTAssertTrue(monitor.claimPrompt())
    }

    func testTheTypedErrorSaysWhatToDo() {
        let error = MailStorageDamaged(detail: "database disk image is malformed")
        XCTAssertTrue(MailStorageDamaged.isDamage(error))
        XCTAssertFalse(MailStorageDamaged.isDamage(CocoaError(.fileReadCorruptFile)))
        XCTAssertEqual(error.localizedDescription,
                       "Plainpost's mail storage on this device is damaged. Reset Mail Storage to start it over; your drafts and unsent mail are kept.")
    }
}

private final class PostCount: Sendable {
    let value = Mutex(0)
}
