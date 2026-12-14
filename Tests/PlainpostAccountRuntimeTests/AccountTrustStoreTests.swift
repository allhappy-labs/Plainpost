import Foundation
import XCTest
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime

/// The trust store's own fail-closed checks of its snapshot index, and the clean break from trust v1.
final class AccountTrustStoreTests: XCTestCase {
    func testMalformedAndOverCapIndexesFailClosedBeforeProcessing() throws {
        let accountID = try PlainpostAccountID("00112233-4455-6677-8899-aabbccddeeff")
        for (service, value) in [
            ("test.trust.gc-malformed", Data("not-json".utf8)),
            ("test.trust.gc-over-cap", try overCapIndexData(accountID: accountID)),
        ] {
            let backing = InMemoryAccountSecretStore()
            try backing.replace(value, key: AccountSecretKey(service: service, account: "trust-gc-index.v2.\(accountID.rawValue)"), attributes: .deviceOnly)
            let store = AccountTrustStore(secretStore: backing, service: service, operationFence: testAccountOperationFence)
            XCTAssertThrowsError(try store.loadState(for: accountID))
            XCTAssertEqual(backing.records.count, 1)
        }
    }

    func testTheIndexRejectsAnotherAccountsOrANearPrefixBeforeAnyDelete() throws {
        let accountID = try PlainpostAccountID("00112233-4455-6677-8899-aabbccddeeff")
        let otherAccountID = try PlainpostAccountID("10112233-4455-6677-8899-aabbccddeeff")
        let locator = AccountWireCodec.encodeBase64URL(Data(repeating: 0xA1, count: 32))
        let invalidAccounts = [
            "trust-snapshot.v4.\(otherAccountID.rawValue).\(locator)",
            "trust-snapshot.v3.\(accountID.rawValue).\(locator)",
            "trust-snapshot.v4.\(accountID.rawValue)x.\(locator)",
        ]
        for (index, invalidAccount) in invalidAccounts.enumerated() {
            let service = "test.trust.gc-scope-\(index)"
            let backing = InMemoryAccountSecretStore()
            let victim = AccountSecretKey(service: service, account: invalidAccount)
            try backing.replace(Data("must-survive".utf8), key: victim, attributes: .deviceOnly)
            var index = StoredTrustGCIndex()
            index.snapshots = [invalidAccount]
            try backing.replace(JSONEncoder().encode(index), key: AccountSecretKey(service: service, account: "trust-gc-index.v2.\(accountID.rawValue)"), attributes: .deviceOnly)
            let store = AccountTrustStore(secretStore: backing, service: service, operationFence: testAccountOperationFence)
            XCTAssertThrowsError(try store.loadState(for: accountID))
            XCTAssertEqual(try backing.load(victim)?.value, Data("must-survive".utf8))
            XCTAssertEqual(backing.records.count, 2)
        }
    }

    /// The clean break (team-foundations §4.6): the first use of a trust v2 build drops every trust v1 item, the
    /// membership and its siblings included, so the device starts unlinked. Nothing of v1 is read.
    func testTheFirstUseDropsEveryTrustV1Item() throws {
        let backing = InMemoryAccountSecretStore()
        let accountID = "00112233-4455-6677-8899-aabbccddeeff"
        let trustService = "test.trust.v1-drop", nodeService = "test.node-account.v1-drop"
        let v1Trust = ["trust-head.v3.\(accountID)", "trust-snapshot.v3.\(accountID).AAAA", "trust-material.v3.\(accountID).AAAA.matching", "trust-gc-index.v1.\(accountID)"]
        for account in v1Trust { try backing.replace(Data("v1".utf8), key: AccountSecretKey(service: trustService, account: account), attributes: .deviceOnly) }
        let unrelated = AccountSecretKey(service: trustService, account: "something-else.v1")
        try backing.replace(Data("keep".utf8), key: unrelated, attributes: .deviceOnly)
        let v1Membership = AccountSecretKey(service: nodeService, account: "membership.v1")
        try backing.replace(Data(#"{"accountID":"\#(accountID)"}"#.utf8), key: v1Membership, attributes: .deviceOnly)
        try backing.replace(Data("[]".utf8), key: AccountSecretKey(service: nodeService, account: "pending-commits.v1"), attributes: .deviceOnly)
        let trustStore = AccountTrustStore(secretStore: backing, service: trustService, operationFence: testAccountOperationFence)
        let nodeAccounts = NodeAccountStore(secretStore: backing, service: nodeService, dropsTrustV1: { known in try trustStore.dropTrustV1(knownAccountIDs: known) })

        XCTAssertNil(try nodeAccounts.loadActiveMembership(), "a v1 membership is never read: the device starts unlinked")
        for account in v1Trust { XCTAssertNil(try backing.load(AccountSecretKey(service: trustService, account: account)), account) }
        XCTAssertNil(try backing.load(v1Membership))
        XCTAssertNil(try backing.load(AccountSecretKey(service: nodeService, account: "pending-commits.v1")))
        XCTAssertNotNil(try backing.load(unrelated))
        // Once: the memberships.v2 list marks it done, so a later membership stays.
        XCTAssertEqual(try backing.load(AccountSecretKey(service: nodeService, account: "memberships.v2"))?.value, Data("[]".utf8))
    }

    func testTheKeptWindowIsBoundedAndEndsAtTheLast() throws {
        XCTAssertEqual(AccountTrustStore.window([]).count, 0)
        XCTAssertEqual(AccountTrustStore.recentWindowEntries, 64)
        XCTAssertEqual(AccountTrustStore.recentWindowBytes, 2 << 20)
    }
}

private final class TestAccountOperationFence: AccountOperationFencing, @unchecked Sendable {
    private let lock = NSRecursiveLock()

    func withLock<T>(accountID _: PlainpostAccountID, _ operation: () throws -> T) throws -> T {
        lock.lock()
        defer { lock.unlock() }
        return try operation()
    }
}

private let testAccountOperationFence: any AccountOperationFencing = TestAccountOperationFence()

private func overCapIndexData(accountID: PlainpostAccountID) throws -> Data {
    var index = StoredTrustGCIndex()
    index.snapshots = (0 ... StoredTrustGCIndex.maximumSnapshots).map { "trust-snapshot.v4.\(accountID.rawValue).\(AccountWireCodec.encodeBase64URL(Data(repeating: UInt8($0), count: 32)))" }.sorted()
    return try JSONEncoder().encode(index)
}
