import Foundation
import XCTest
import PlainpostCore
import PlainpostTestSupport
@testable import PlainpostAccountRuntime
@testable import PlainpostDB
@testable import PlainpostUI

final class WritingStyleRecordConsumerTests: XCTestCase {
    private final class ChangeCounter: @unchecked Sendable {
        private let lock = NSLock()
        private var value = 0
        func bump() { lock.withLock { value += 1 } }
        var count: Int { lock.withLock { value } }
    }

    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("style-consumer")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        return store
    }

    private func style(_ text: String) -> WritingStyle {
        WritingStyle(text: text, origin: .learned, learnedAt: Date(timeIntervalSince1970: 1), sampleCount: 10, updatedAt: Date(timeIntervalSince1970: 1))
    }

    private func record(_ style: WritingStyle?, revision: Int64, kind: String = WritingStyle.recordKind, recordID: String = "default") throws -> NodeUserRecord {
        NodeUserRecord(kind: kind, recordID: recordID, revision: revision, payload: try style?.payload(), deleted: style == nil)
    }

    func testPendingChangeAndAcknowledge() async throws {
        let store = try makeStore()
        let consumer = WritingStyleRecordConsumer(store: store, isEnabled: { true }, onRemoteChange: {})
        XCTAssertEqual(consumer.kind, "writing_style.v1")
        try store.saveWritingStyle(style("Mine"))
        let changes = try await consumer.pendingChanges()
        XCTAssertEqual(changes.map(\.recordID), ["default"])
        XCTAssertEqual(try WritingStyle.decode(payload: XCTUnwrap(changes[0].payload)).text, "Mine")
        try await consumer.acknowledge(operationIDs: changes.map(\.operationID))
        let remaining = try await consumer.pendingChanges()
        XCTAssertTrue(remaining.isEmpty)
    }

    func testApplyRemoteIgnoresOtherKindsAndRecordIDsAndReportsAChange() async throws {
        let store = try makeStore()
        let counter = ChangeCounter()
        let consumer = WritingStyleRecordConsumer(store: store, isEnabled: { true }, onRemoteChange: { counter.bump() })
        try await consumer.applyRemote([
            try record(style("Template"), revision: 1, kind: "template.v1"),
            try record(style("Other"), revision: 2, recordID: "other"),
        ])
        XCTAssertNil(try store.writingStyle())
        XCTAssertEqual(counter.count, 0)
        try await consumer.applyRemote([try record(style("Node"), revision: 3)])
        XCTAssertEqual(try store.writingStyle()?.text, "Node")
        XCTAssertEqual(counter.count, 1)
    }

    func testInitialUploadOnlyWhenTheNodeHasNoStyle() async throws {
        let store = try makeStore()
        let consumer = WritingStyleRecordConsumer(store: store, isEnabled: { true }, onRemoteChange: {})
        try store.saveWritingStyle(style("Mine"))
        let upload = try await consumer.initialUpload()
        XCTAssertEqual(upload.map(\.recordID), ["default"])

        let other = try makeStore()
        let otherConsumer = WritingStyleRecordConsumer(store: other, isEnabled: { true }, onRemoteChange: {})
        try other.saveWritingStyle(style("Mine"))
        try await otherConsumer.applyRemote([try record(style("Node"), revision: 1)])
        let none = try await otherConsumer.initialUpload()
        XCTAssertTrue(none.isEmpty)
        XCTAssertEqual(try other.writingStyle()?.text, "Node")
    }

    func testLastWriteWinsByRevision() async throws {
        let store = try makeStore()
        let consumer = WritingStyleRecordConsumer(store: store, isEnabled: { true }, onRemoteChange: {})
        _ = try await consumer.initialUpload()
        try await consumer.applyRemote([try record(style("Five"), revision: 5), try record(style("Seven"), revision: 7)])
        XCTAssertEqual(try store.writingStyle()?.text, "Seven")
        try await consumer.applyRemote([try record(style("Six"), revision: 6)])
        XCTAssertEqual(try store.writingStyle()?.text, "Seven")
    }

    func testResetForNewNodeKeepsTheLocalStyle() async throws {
        let store = try makeStore()
        let consumer = WritingStyleRecordConsumer(store: store, isEnabled: { true }, onRemoteChange: {})
        _ = try await consumer.initialUpload()
        try await consumer.applyRemote([try record(style("Node"), revision: 5)])
        try await consumer.resetForNewNode()
        XCTAssertEqual(try store.writingStyle()?.text, "Node")
        XCTAssertFalse(try store.writingStyleState().nodeChecked)
        let upload = try await consumer.initialUpload()
        XCTAssertEqual(upload.count, 1, "the new Node has none, so it receives this one")
    }

    func testInactiveWithoutRulesOrTemplates() async throws {
        let store = try makeStore()
        let inactive = WritingStyleRecordConsumer(store: store, isEnabled: { false }, onRemoteChange: {})
        let active = WritingStyleRecordConsumer(store: store, isEnabled: { true }, onRemoteChange: {})
        let isInactiveActive = await inactive.isActive
        let isActiveActive = await active.isActive
        XCTAssertFalse(isInactiveActive)
        XCTAssertTrue(isActiveActive)
    }
}
