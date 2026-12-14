import Foundation
import GRDB
import XCTest
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostDB

final class WritingStyleSyncStoreTests: XCTestCase {
    private let epoch = Date(timeIntervalSince1970: 1_000)

    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("writing-style-sync")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        return store
    }

    private func style(_ text: String, origin: WritingStyleOrigin = .learned) -> WritingStyle {
        WritingStyle(text: text, origin: origin, learnedAt: origin == .learned ? epoch : nil,
                     sampleCount: origin == .learned ? 40 : nil, provider: nil, updatedAt: epoch)
    }

    private func remote(_ style: WritingStyle, revision: Int64) throws -> (revision: Int64, payload: Data?, deleted: Bool) {
        (revision: revision, payload: try style.payload(), deleted: false)
    }

    func testMigrationRegistersV86() throws {
        let store = try makeStore()
        let applied = try store.databasePool.read { try String.fetchAll($0, sql: "SELECT identifier FROM grdb_migrations") }
        XCTAssertTrue(applied.contains("v86-writing-style"))
        XCTAssertNil(try store.writingStyle())
        XCTAssertEqual(try store.writingStyleState(), WritingStyleState(autoLearnDisabled: false, lastAutomaticAttemptAt: nil, nodeChecked: false, lastFailure: nil))
    }

    func testSavingQueuesOneChangeUntilAcknowledged() throws {
        let store = try makeStore()
        try store.recordWritingStyleFailure(.failed)
        try store.saveWritingStyle(style("One"))
        try store.saveWritingStyle(style("Two"))
        XCTAssertEqual(try store.writingStyle()?.text, "Two")
        XCTAssertNil(try store.writingStyleState().lastFailure, "a saved style clears the last failure")
        let pending = try XCTUnwrap(try store.writingStylePendingChange())
        XCTAssertEqual(try WritingStyle.decode(payload: XCTUnwrap(pending.payload)).text, "Two")
        try store.acknowledgeWritingStyleChanges(operationIDs: ["other"])
        XCTAssertNotNil(try store.writingStylePendingChange())
        try store.acknowledgeWritingStyleChanges(operationIDs: [pending.operationID])
        XCTAssertNil(try store.writingStylePendingChange())
    }

    func testClearingQueuesATombstoneAndTurnsOffAutomaticLearning() throws {
        let store = try makeStore()
        try store.saveWritingStyle(style("One"))
        try store.clearWritingStyle()
        XCTAssertNil(try store.writingStyle())
        let pending = try XCTUnwrap(try store.writingStylePendingChange())
        XCTAssertNil(pending.payload)
        XCTAssertTrue(try store.writingStyleState().autoLearnDisabled)
    }

    func testANewerRemoteRevisionReplacesTheStyleAndAnOlderOneIsIgnored() throws {
        let store = try makeStore()
        _ = try store.prepareWritingStyleInitialUpload()
        XCTAssertTrue(try store.applyRemoteWritingStyle([try remote(style("Five"), revision: 5)]))
        XCTAssertFalse(try store.applyRemoteWritingStyle([try remote(style("Three"), revision: 3)]))
        XCTAssertEqual(try store.writingStyle()?.text, "Five")
        XCTAssertNil(try store.writingStylePendingChange(), "a pulled style isn't sent back")
    }

    func testAfterTheFirstPullALocalChangeWaitingWins() throws {
        let store = try makeStore()
        _ = try store.prepareWritingStyleInitialUpload()
        try store.saveWritingStyle(style("Mine", origin: .edited))
        XCTAssertFalse(try store.applyRemoteWritingStyle([try remote(style("Theirs"), revision: 2)]))
        XCTAssertEqual(try store.writingStyle()?.text, "Mine")
        XCTAssertNotNil(try store.writingStylePendingChange())
    }

    func testBeforeTheFirstPullTheNodesStyleReplacesALocalOneAndDropsItsChange() throws {
        let store = try makeStore()
        try store.saveWritingStyle(style("Local", origin: .edited))
        XCTAssertTrue(try store.applyRemoteWritingStyle([try remote(style("Node"), revision: 2)]))
        XCTAssertEqual(try store.writingStyle()?.text, "Node")
        XCTAssertNil(try store.writingStylePendingChange())
        XCTAssertNil(try store.prepareWritingStyleInitialUpload())
        XCTAssertTrue(try store.writingStyleState().nodeChecked)
    }

    func testInitialUploadSendsTheLocalStyleOnlyWhenTheNodeHasNone() throws {
        let store = try makeStore()
        try store.saveWritingStyle(style("Local"))
        let upload = try XCTUnwrap(try store.prepareWritingStyleInitialUpload())
        XCTAssertEqual(try WritingStyle.decode(payload: XCTUnwrap(upload.payload)).text, "Local")

        let other = try makeStore()
        try other.saveWritingStyle(style("Local"))
        _ = try other.applyRemoteWritingStyle([(revision: 4, payload: nil, deleted: true)])
        XCTAssertNil(try other.prepareWritingStyleInitialUpload(), "a Node tombstone counts as the Node having one")
    }

    func testAPulledTombstoneDeletesAndTurnsOffAutomaticLearning() throws {
        let store = try makeStore()
        _ = try store.prepareWritingStyleInitialUpload()
        try store.saveWritingStyle(style("One"))
        try store.acknowledgeWritingStyleChanges(operationIDs: [XCTUnwrap(try store.writingStylePendingChange()).operationID])
        XCTAssertTrue(try store.applyRemoteWritingStyle([(revision: 7, payload: nil, deleted: true)]))
        XCTAssertNil(try store.writingStyle())
        XCTAssertTrue(try store.writingStyleState().autoLearnDisabled)
    }

    func testUndecodableRecordIsKeptAndChangesNothing() throws {
        let store = try makeStore()
        _ = try store.prepareWritingStyleInitialUpload()
        try store.saveWritingStyle(style("One"))
        try store.acknowledgeWritingStyleChanges(operationIDs: [XCTUnwrap(try store.writingStylePendingChange()).operationID])
        XCTAssertFalse(try store.applyRemoteWritingStyle([(revision: 3, payload: Data("{\"v\":9}".utf8), deleted: false)]))
        XCTAssertEqual(try store.writingStyle()?.text, "One")
        let kept = try store.databasePool.read { try String.fetchOne($0, sql: "SELECT undecodable_payload FROM writing_style_remote") }
        XCTAssertEqual(kept, "{\"v\":9}")
    }

    func testTextOverTheLimitIsRejected() throws {
        let store = try makeStore()
        XCTAssertThrowsError(try store.saveWritingStyle(style(String(repeating: "a", count: 4_001)))) {
            XCTAssertEqual($0 as? WritingStyleValidationError, .tooLong)
        }
        XCTAssertThrowsError(try store.saveWritingStyle(style("   "))) {
            XCTAssertEqual($0 as? WritingStyleValidationError, .empty)
        }
        XCTAssertNil(try store.writingStyle())
    }

    func testAutomaticAttemptAndFailureAreRemembered() throws {
        let store = try makeStore()
        try store.recordWritingStyleAutomaticAttempt(at: epoch)
        try store.recordWritingStyleFailure(.interrupted)
        let state = try store.writingStyleState()
        XCTAssertEqual(state.lastAutomaticAttemptAt, epoch)
        XCTAssertEqual(state.lastFailure, .interrupted)
    }

    func testDeletingSyncNodeRecordStateForgetsWritingStyleSyncButKeepsTheStyle() throws {
        let store = try makeStore()
        try store.saveWritingStyle(style("Mine"))
        _ = try store.prepareWritingStyleInitialUpload()
        _ = try store.applyRemoteWritingStyle([try remote(style("Mine"), revision: 2)])
        try store.deleteSyncNodeRecordState()
        XCTAssertEqual(try store.writingStyle()?.text, "Mine")
        XCTAssertNil(try store.writingStylePendingChange())
        XCTAssertFalse(try store.writingStyleState().nodeChecked)
        XCTAssertNotNil(try store.prepareWritingStyleInitialUpload(), "a Node connected later receives it")
    }
}
