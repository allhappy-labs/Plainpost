import Foundation
import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime
import PlainpostCore
import PlainpostTestSupport
@testable import PlainpostDB
@testable import PlainpostUI
import XCTest
import PlainpostNodeSeeding

/// The iPhone's alert filter going to its Sync Node: once per change, under the device ID the
/// Node pushes to, with the Node's accounts only.
final class NotificationFilterRecordConsumerTests: XCTestCase {
    private final class Box<Value>: @unchecked Sendable {
        private let lock = NSLock()
        private var stored: Value
        init(_ value: Value) { stored = value }
        var value: Value {
            get { lock.withLock { stored } }
            set { lock.withLock { stored = newValue } }
        }
    }

    private let device = "a5be1f45-6473-4d29-bc58-18b63f13b1ea"

    private func consumer(
        device: Box<String?>, payload: Box<Data>, uploaded: Box<NotificationFilterRecordConsumer.Uploaded?>
    ) -> NotificationFilterRecordConsumer {
        NotificationFilterRecordConsumer(
            isEnabled: { true },
            recipientDeviceID: { device.value },
            payload: { payload.value },
            storage: .init(load: { uploaded.value }, save: { uploaded.value = $0 })
        )
    }

    func testRepeatedPendingReadsKeepTheOperationAndItsAcknowledgement() async throws {
        let device = Box<String?>(self.device)
        let payload = Box(Data(#"{"accounts":[]}"#.utf8))
        let uploaded = Box<NotificationFilterRecordConsumer.Uploaded?>(nil)
        let consumer = consumer(device: device, payload: payload, uploaded: uploaded)
        let first = try await consumer.pendingChanges()
        let again = try await consumer.pendingChanges()
        XCTAssertEqual(first.map(\.operationID), again.map(\.operationID))
        try await consumer.acknowledge(operationIDs: first.map(\.operationID))
        let after = try await consumer.pendingChanges()
        XCTAssertTrue(after.isEmpty)
    }

    func testRevertingTheFilterWhileAnUploadWaitsQueuesTheRevert() async throws {
        let device = Box<String?>(self.device)
        let payload = Box(Data(#"{"accounts":[]}"#.utf8))
        let uploaded = Box<NotificationFilterRecordConsumer.Uploaded?>(nil)
        let consumer = consumer(device: device, payload: payload, uploaded: uploaded)
        let original = try await consumer.pendingChanges()
        try await consumer.acknowledge(operationIDs: original.map(\.operationID))
        let initial = payload.value
        payload.value = Data(#"{"accounts":[1]}"#.utf8)
        let changed = try await consumer.pendingChanges()
        payload.value = initial
        let reverted = try await consumer.pendingChanges()
        XCTAssertEqual(reverted.last?.payload, initial)
        XCTAssertNotEqual(changed.last?.operationID, reverted.last?.operationID)
        try await consumer.acknowledge(operationIDs: changed.map(\.operationID))
        let stillWaiting = try await consumer.pendingChanges()
        XCTAssertEqual(stillWaiting.map(\.operationID), reverted.map(\.operationID))
        try await consumer.acknowledge(operationIDs: reverted.map(\.operationID))
        let done = try await consumer.pendingChanges()
        XCTAssertTrue(done.isEmpty)
    }

    func testPendingFilterSurvivesRelaunchUnderTheSameOperationID() async throws {
        let suite = "filter-pending-\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let storage = NotificationFilterRecordConsumer.Storage.userDefaults(defaults)
        let make = { NotificationFilterRecordConsumer(isEnabled: { true }, recipientDeviceID: { "a5be1f45-6473-4d29-bc58-18b63f13b1ea" },
            payload: { Data(#"{"accounts":[]}"#.utf8) }, storage: storage) }
        let first = try await make().pendingChanges()
        let relaunched = make()
        let again = try await relaunched.pendingChanges()
        XCTAssertEqual(first, again)
        try await relaunched.acknowledge(operationIDs: first.map(\.operationID))
        let done = try await make().pendingChanges()
        XCTAssertTrue(done.isEmpty)
    }

    func testUploadsOncePerChangeUnderTheRecipientDeviceID() async throws {
        let device = Box<String?>(self.device.uppercased())
        let payload = Box(Data(#"{"accounts":{}}"#.utf8))
        let uploaded = Box<NotificationFilterRecordConsumer.Uploaded?>(nil)
        let consumer = consumer(device: device, payload: payload, uploaded: uploaded)
        XCTAssertEqual(consumer.kind, "notification_filter.v1")

        let first = try await consumer.initialUpload()
        XCTAssertEqual(first.map(\.recordID), [self.device], "the Node's lowercase spelling")
        XCTAssertEqual(first.first?.payload, payload.value)
        // Not acknowledged yet: it goes again.
        let retry = try await consumer.pendingChanges()
        XCTAssertEqual(retry.count, 1)
        XCTAssertEqual(retry[0].operationID, first[0].operationID, "a retry replays the same Node operation")
        try await consumer.acknowledge(operationIDs: retry.map(\.operationID))
        let afterAcknowledge = try await consumer.pendingChanges()
        XCTAssertEqual(afterAcknowledge, [])

        payload.value = Data(#"{"accounts":{"me@example.com":{"claimingCategories":[],"pinnedElsewhere":[],"pinnedImportant":[],"policy":"none"}}}"#.utf8)
        let changed = try await consumer.pendingChanges()
        XCTAssertEqual(changed.map(\.payload), [payload.value])
        try await consumer.acknowledge(operationIDs: changed.map(\.operationID))
        let settled = try await consumer.pendingChanges()
        XCTAssertEqual(settled, [])
    }

    func testNothingGoesWithoutNodePushes() async throws {
        let consumer = consumer(device: Box(nil), payload: Box(Data("{}".utf8)), uploaded: Box(nil))
        let initial = try await consumer.initialUpload()
        let pending = try await consumer.pendingChanges()
        XCTAssertEqual(initial, [])
        XCTAssertEqual(pending, [])
        let invalid = self.consumer(device: Box("not-a-device"), payload: Box(Data("{}".utf8)), uploaded: Box(nil))
        let refused = try await invalid.pendingChanges()
        XCTAssertEqual(refused, [])
    }

    /// The device joined again under a new ID: the old record goes, the new one comes.
    func testANewDeviceIDDeletesTheOldRecord() async throws {
        let device = Box<String?>(self.device)
        let payload = Box(Data("{}".utf8))
        let uploaded = Box<NotificationFilterRecordConsumer.Uploaded?>(nil)
        let consumer = consumer(device: device, payload: payload, uploaded: uploaded)
        let first = try await consumer.pendingChanges()
        try await consumer.acknowledge(operationIDs: first.map(\.operationID))

        device.value = "b5be1f45-6473-4d29-bc58-18b63f13b1eb"
        let moved = try await consumer.pendingChanges()
        XCTAssertEqual(moved.map(\.recordID), [self.device, "b5be1f45-6473-4d29-bc58-18b63f13b1eb"])
        XCTAssertNil(moved[0].payload)
        XCTAssertEqual(moved[1].payload, payload.value)
        try await consumer.acknowledge(operationIDs: moved.map(\.operationID))
        XCTAssertEqual(uploaded.value?.recordID, "b5be1f45-6473-4d29-bc58-18b63f13b1eb")
        let settled = try await consumer.pendingChanges()
        XCTAssertEqual(settled, [])
    }

    func testANewNodeGetsTheFilterAgain() async throws {
        let uploaded = Box<NotificationFilterRecordConsumer.Uploaded?>(nil)
        let consumer = consumer(device: Box(device), payload: Box(Data("{}".utf8)), uploaded: uploaded)
        let first = try await consumer.pendingChanges()
        try await consumer.acknowledge(operationIDs: first.map(\.operationID))
        try await consumer.resetForNewNode()
        XCTAssertNil(uploaded.value)
        let again = try await consumer.initialUpload()
        XCTAssertEqual(again.map(\.recordID), [device])
    }

    func testRemoteRecordsChangeNothing() async throws {
        let uploaded = Box<NotificationFilterRecordConsumer.Uploaded?>(nil)
        let consumer = consumer(device: Box(device), payload: Box(Data("{}".utf8)), uploaded: uploaded)
        try await consumer.applyRemote([NodeUserRecord(kind: "notification_filter.v1", recordID: "c5be1f45-6473-4d29-bc58-18b63f13b1ec", revision: 3, payload: Data("{}".utf8), deleted: false)])
        XCTAssertNil(uploaded.value)
    }

    func testUserDefaultsStorageRoundTrips() throws {
        let suite = "notification-filter-consumer-\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        addTeardownBlock { UserDefaults(suiteName: suite)?.removePersistentDomain(forName: suite) }
        let storage = NotificationFilterRecordConsumer.Storage.userDefaults(defaults)
        XCTAssertNil(storage.load())
        storage.save(.init(recordID: device, digest: "ab"))
        XCTAssertEqual(storage.load(), .init(recordID: device, digest: "ab"))
        LegacyNodeUserRecordSyncState(defaults: defaults).removeAll()
        XCTAssertEqual(storage.load(), .init(recordID: device, digest: "ab"), "the old sync state's removal leaves the consumer's own")
    }

    /// The payload holds the store's Sync Node accounts only, with their policies and the pins.
    func testPayloadHoldsTheNodeAccountsOnly() throws {
        let url = SQLiteTestFiles.databaseURL("notification-filter-consumer")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.cacheAccounts([
            Account(id: AccountID("direct"), displayName: "Direct", email: EmailAddress("direct@example.com"), imapHost: "imap.example.com", smtpHost: "smtp.example.com"),
            Account(id: AccountID("node"), displayName: "Node", email: EmailAddress("Node@Example.com"), imapHost: "imap.example.com", smtpHost: "smtp.example.com"),
        ])
        let direct = try store.mailSource(accountID: AccountID("node"))
        try store.replaceMailSource(direct.nodeBacked(
            nodeID: "A5BE1F45-6473-4D29-BC58-18B63F13B1EA",
            logicalMailboxID: String(repeating: "A", count: 43),
            providerIdentity: "node@example.com"
        ), expectedGeneration: direct.generation)
        try store.setInboxNotificationPolicy(.none, accountID: AccountID("node"))
        try store.setSmartInboxEnabled(true)
        try store.setSenderSplitOverride(address: "boss@example.com", target: .important, now: Date(timeIntervalSince1970: 2))

        let record = try JSONDecoder().decode(NotificationMailFilterRecord.self, from: NotificationFilterRecordConsumer.payload(store: store))
        XCTAssertEqual(record.policyByAddress, ["node@example.com": .none])

        try store.setInboxNotificationPolicy(.important, accountID: AccountID("node"))
        let important = try JSONDecoder().decode(NotificationMailFilterRecord.self, from: NotificationFilterRecordConsumer.payload(store: store))
        XCTAssertEqual(important.accounts["node@example.com"]?.pinnedImportant, ["boss@example.com"])
    }
}
