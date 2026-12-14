import Foundation
import PlainpostAccountProtocol
@testable import PlainpostCore
import XCTest

/// The filter as it goes to the Sync Node: the phone's record, deterministic, within the
/// Node's record cap.
final class NotificationFilterNodeRecordTests: XCTestCase {
    private let newsletters = InboxSplitID("newsletters")

    /// The record the core builds (`NotificationFilterRecord`) for one Newsletters split: Important accounts have it
    /// claim newsletters and carry the pins, newest first, each list to the sender limit.
    private func record(
        policies: [(address: String, policy: NotificationMailFilterRecord.Policy)], overrides: [SenderSplitOverride]
    ) -> NotificationMailFilterRecord {
        let newestFirst = overrides.sorted { $0.updatedAt > $1.updatedAt }
        let important = newestFirst.filter { $0.target == .important }.map { NotificationMailFilter.canonical($0.address) }
        let elsewhere = newestFirst.filter { $0.target == .split(newsletters) }.map { NotificationMailFilter.canonical($0.address) }
        var accounts: [String: NotificationMailFilterRecord.Account] = [:]
        for row in policies {
            accounts[NotificationMailFilter.canonical(row.address)] = .init(
                policy: row.policy, claimingCategories: ["newsletter"],
                pinnedImportant: Set(important.prefix(NotificationMailFilterRecord.senderLimit)),
                pinnedElsewhere: Set(elsewhere.prefix(NotificationMailFilterRecord.senderLimit))
            )
        }
        return NotificationMailFilterRecord(accounts: accounts)
    }

    private func decode(_ payload: Data) throws -> NotificationMailFilterRecord {
        try JSONDecoder().decode(NotificationMailFilterRecord.self, from: payload)
    }

    func testPayloadIsThePhonesRecord() throws {
        let overrides = [
            SenderSplitOverride(address: "Ada@Example.com", target: .split(newsletters), updatedAt: Date(timeIntervalSince1970: 1)),
            SenderSplitOverride(address: "boss@example.com", target: .important, updatedAt: Date(timeIntervalSince1970: 2)),
        ]
        let phone = record(policies: [("Me@Example.com", .important), ("quiet@example.com", .none)], overrides: overrides)
        let payload = try NotificationFilterNodeRecord.payload(phone, overrides: overrides)

        let sent = try decode(payload)
        XCTAssertEqual(sent.accounts["me@example.com"], phone.accounts["me@example.com"])
        // None reads no pins or categories: they don't go.
        XCTAssertEqual(sent.accounts["quiet@example.com"], .init(policy: .none, claimingCategories: [], pinnedImportant: [], pinnedElsewhere: []))
        XCTAssertEqual(NotificationFilterNodeRecord.kind, "notification_filter.v1")
    }

    func testPayloadBytesAreDeterministic() throws {
        let pins = (0..<50).map { SenderSplitOverride(address: "sender\($0)@example.com", target: .split(newsletters), updatedAt: Date(timeIntervalSince1970: 1)) }
        let first = try NotificationFilterNodeRecord.payload(
            record(policies: [("me@example.com", .important), ("you@example.com", .important)], overrides: pins), overrides: pins
        )
        let second = try NotificationFilterNodeRecord.payload(
            record(policies: [("you@example.com", .important), ("me@example.com", .important)], overrides: pins.reversed()),
            overrides: pins.reversed()
        )
        XCTAssertEqual(first, second)
        XCTAssertEqual(first.first, UInt8(ascii: "{"))
    }

    /// Over the cap, pins to other splits go first, oldest first; pins to Important only after
    /// them, oldest first.
    func testTrimsTheOldestPinsElsewhereFirst() throws {
        let record = NotificationMailFilterRecord(accounts: ["me@example.com": .init(
            policy: .important, claimingCategories: ["newsletter"],
            pinnedImportant: ["i-new@example.com", "i-old@example.com"],
            pinnedElsewhere: ["e-new@example.com", "e-mid@example.com", "e-old@example.com"]
        )])
        let order = ["i-new@example.com", "e-new@example.com", "e-mid@example.com", "i-old@example.com", "e-old@example.com"]
        let full = try NotificationFilterNodeRecord.payload(record, newestFirst: order, maxBytes: .max)
        // Each address in a list is its quoted spelling and a comma.
        let perAddress = "\"e-old@example.com\",".utf8.count
        // Dropping all three leaves "[]": the last address has no comma of its own.
        let allElsewhere = 3 * perAddress - 1

        let oneLess = try decode(NotificationFilterNodeRecord.payload(record, newestFirst: order, maxBytes: full.count - 1))
        XCTAssertEqual(oneLess.accounts["me@example.com"]?.pinnedElsewhere, ["e-new@example.com", "e-mid@example.com"])
        XCTAssertEqual(oneLess.accounts["me@example.com"]?.pinnedImportant, ["i-new@example.com", "i-old@example.com"])

        let noElsewhere = try decode(NotificationFilterNodeRecord.payload(record, newestFirst: order, maxBytes: full.count - allElsewhere))
        XCTAssertEqual(noElsewhere.accounts["me@example.com"]?.pinnedElsewhere, [])
        XCTAssertEqual(noElsewhere.accounts["me@example.com"]?.pinnedImportant, ["i-new@example.com", "i-old@example.com"])

        let lessImportant = try decode(NotificationFilterNodeRecord.payload(record, newestFirst: order, maxBytes: full.count - allElsewhere - 1))
        XCTAssertEqual(lessImportant.accounts["me@example.com"]?.pinnedImportant, ["i-new@example.com"])
        XCTAssertEqual(lessImportant.accounts["me@example.com"]?.claimingCategories, ["newsletter"])
    }

    /// Should no pins fit, no account goes: the Node then pushes everything.
    func testNothingFitsSendsNoAccounts() throws {
        let record = NotificationMailFilterRecord(accounts: ["me@example.com": .init(policy: .none, claimingCategories: [], pinnedImportant: [], pinnedElsewhere: [])])
        let payload = try NotificationFilterNodeRecord.payload(record, newestFirst: [], maxBytes: 10)
        XCTAssertEqual(try decode(payload).accounts, [:])
    }

    /// Thousands of pins over several accounts still fit the Node's 64 KiB, newest kept.
    func testLargeFilterFitsTheNodeCap() throws {
        let overrides = (0..<4_000).map { index in
            SenderSplitOverride(
                address: "a-rather-long-sender-address-\(index)@newsletters.example.com",
                target: index.isMultiple(of: 2) ? .important : .split(newsletters),
                updatedAt: Date(timeIntervalSince1970: TimeInterval(index))
            )
        }
        let payload = try NotificationFilterNodeRecord.payload(
            record(policies: [("one@example.com", .important), ("two@example.com", .important)], overrides: overrides),
            overrides: overrides
        )
        XCTAssertLessThanOrEqual(payload.count, NotificationFilterNodeRecord.maxPayloadBytes)
        let sent = try decode(payload)
        let one = try XCTUnwrap(sent.accounts["one@example.com"])
        XCTAssertTrue(one.pinnedImportant.contains("a-rather-long-sender-address-3998@newsletters.example.com"))
        XCTAssertFalse(one.pinnedImportant.contains("a-rather-long-sender-address-0@newsletters.example.com"))
        XCTAssertGreaterThan(payload.count, NotificationFilterNodeRecord.maxPayloadBytes - 200, "fills the cap")
    }
}
