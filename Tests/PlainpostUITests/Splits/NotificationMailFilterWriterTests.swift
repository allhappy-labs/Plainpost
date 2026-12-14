import Foundation
import PlainpostAccountProtocol
@testable import PlainpostUI
import XCTest

/// The notification filter's one writer: the latest record lands, a failed write is tried
/// again, and each runtime's accounts are kept beside the others'.
final class NotificationMailFilterWriterTests: XCTestCase {
    private final class FakeKeychain: @unchecked Sendable {
        private let lock = NSLock()
        private var stored: NotificationMailFilterRecord?
        private var failuresLeft = 0
        private(set) var saves: [NotificationMailFilterRecord] = []
        var slowFirstSave = false

        init(stored: NotificationMailFilterRecord? = nil, failures: Int = 0) {
            self.stored = stored
            failuresLeft = failures
        }

        var current: NotificationMailFilterRecord? { lock.lock(); defer { lock.unlock() }; return stored }

        var storage: NotificationMailFilterWriter.Storage {
            NotificationMailFilterWriter.Storage(
                load: { [self] in current },
                save: { [self] record in
                    lock.lock()
                    let slow = slowFirstSave && saves.isEmpty
                    lock.unlock()
                    if slow { Thread.sleep(forTimeInterval: 0.3) }
                    lock.lock(); defer { lock.unlock() }
                    if failuresLeft > 0 { failuresLeft -= 1; throw NotificationSharedStateError.unavailable }
                    stored = record
                    saves.append(record)
                }
            )
        }
    }

    private func record(_ policies: [String: NotificationMailFilterRecord.Policy], claiming: Set<String> = []) -> NotificationMailFilterRecord {
        NotificationMailFilterRecord(policyByAddress: policies, claimingCategories: claiming, pinnedImportant: [], pinnedElsewhere: [])
    }

    func testTheLatestRecordLandsLast() async {
        let keychain = FakeKeychain()
        keychain.slowFirstSave = true
        let writer = NotificationMailFilterWriter(storage: keychain.storage, retryDelay: .milliseconds(20))
        await writer.publish(record(["me@example.test": .all]))
        await writer.publish(record(["me@example.test": .none]))
        await writer.publish(record(["me@example.test": .important]))
        await writer.settled()
        XCTAssertEqual(keychain.current?.policyByAddress, ["me@example.test": .important])
    }

    func testAFailedWriteIsTriedAgainAndOnlyThenCountsAsPublished() async {
        let keychain = FakeKeychain(failures: 2)
        let writer = NotificationMailFilterWriter(storage: keychain.storage, retryDelay: .milliseconds(20))
        await writer.publish(record(["me@example.test": .none]))
        await writer.settled()
        XCTAssertEqual(keychain.current?.policyByAddress, ["me@example.test": .none])
        let written = await writer.written
        XCTAssertEqual(written?.policyByAddress, ["me@example.test": .none])
    }

    /// Two runtimes (a Node account's and the device's) each publish their own accounts.
    func testEachRuntimesAccountsAreKept() async {
        let keychain = FakeKeychain(stored: record(["node@example.test": .none], claiming: ["newsletter"]))
        let writer = NotificationMailFilterWriter(storage: keychain.storage, retryDelay: .milliseconds(20))
        await writer.publish(record(["me@example.test": .all], claiming: ["notification"]))
        await writer.settled()
        XCTAssertEqual(keychain.current?.policyByAddress, ["node@example.test": .none, "me@example.test": .all])
        XCTAssertEqual(keychain.current?.accounts["node@example.test"]?.claimingCategories, ["newsletter"],
                       "each account keeps its own runtime's splits")
        XCTAssertEqual(keychain.current?.accounts["me@example.test"]?.claimingCategories, ["notification"])
    }

    /// An account no longer on this device leaves the saved filter.
    func testRemovedAccountsAreDropped() async {
        let keychain = FakeKeychain(stored: record(["gone@example.test": .none, "me@example.test": .none]))
        let writer = NotificationMailFilterWriter(storage: keychain.storage, retryDelay: .milliseconds(20))
        await writer.publish(record(["me@example.test": .all]), liveAddresses: ["me@example.test"])
        await writer.settled()
        XCTAssertEqual(keychain.current?.policyByAddress, ["me@example.test": .all])
    }

    /// Issue #3 M2: the device's accounts that don't read prune nothing. Read as none, they took every account out of
    /// the saved filter, the newest record's too, and the extension then alerted every new mail.
    func testAccountsThatDontReadKeepTheSavedFilter() async {
        struct Unreadable: Error {}
        XCTAssertEqual(NotificationMailFilterWriter.liveAddresses { ["Me@Example.test"] }, [NotificationMailFilter.canonical("Me@Example.test")])
        let live = NotificationMailFilterWriter.liveAddresses { throw Unreadable() }
        XCTAssertNil(live, "unknown, not none")

        let keychain = FakeKeychain(stored: record(["node@example.test": .none, "me@example.test": .none]))
        let writer = NotificationMailFilterWriter(storage: keychain.storage, retryDelay: .milliseconds(20))
        await writer.publish(record(["me@example.test": .all]), liveAddresses: live)
        await writer.settled()
        XCTAssertEqual(keychain.current?.policyByAddress, ["node@example.test": .none, "me@example.test": .all])
    }
}
