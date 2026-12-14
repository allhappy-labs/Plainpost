import Foundation
import GRDB
import XCTest
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostDB

/// Built-ins and Auto Done through `mail_label.v1`.
final class AutoLabelSyncTests: XCTestCase {
    private let kind = MailLabelRecordV1.kind
    private let now = Date(timeIntervalSince1970: 1_800_000_000)

    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("auto-label-sync")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        return store
    }

    private func record(_ id: String, revision: Int64, payload: Data?) -> UserRecordRemote {
        UserRecordRemote(recordID: id, revision: revision, payload: payload, deleted: payload == nil)
    }

    func testAutoDoneRoundTripsInMailLabelRecord() throws {
        let label = try MailLabelDefinition.validated(
            id: "x", title: "T", description: "d", isSmartInboxEnabled: true, autoDone: true, scope: .allAccounts,
            createdAt: now, updatedAt: now
        )
        let data = try MailLabelRecordV1.encode(label)
        XCTAssertTrue(String(decoding: data, as: UTF8.self).contains("\"autoDone\":true"))
        XCTAssertEqual(try MailLabelRecordV1.decode(data).autoDone, true)
    }

    func testAbsentAutoDoneDecodesFalse() throws {
        let json = """
            {"kind":"mail_label.v1","id":"x","title":"T","description":"d","smartInbox":true,
             "scope":{"type":"allAccounts"},"createdAt":"2026-10-29T00:00:00Z","updatedAt":"2026-10-29T00:00:00Z"}
            """
        XCTAssertEqual(try MailLabelRecordV1.decode(Data(json.utf8)).autoDone, false)
    }

    func testPulledAutoDoneIsApplied() throws {
        let store = try makeStore()
        var label = try XCTUnwrap(try store.mailLabel(id: "builtin.news"))
        label.autoDone = true
        _ = try store.applyRemoteUserRecords(kind: kind, [record(label.id, revision: 1, payload: try MailLabelRecordV1.encode(label))])
        XCTAssertEqual(try store.mailLabel(id: "builtin.news")?.autoDone, true)
    }

    func testLocalAutoDoneQueuesItsRecord() throws {
        let store = try makeStore()
        try store.setMailLabelAutoDone(id: "builtin.news", isEnabled: true)
        let pending = try store.userRecordPendingChanges(kind: kind)
        XCTAssertEqual(pending.map(\.recordID), ["builtin.news"])
        XCTAssertEqual(try MailLabelRecordV1.decode(try XCTUnwrap(pending[0].payload)).autoDone, true)
    }

    /// One device uploads its seeds; the other, with the same seeds, pulls them: one label per ID.
    func testBuiltInsSeededOnTwoDevicesConverge() throws {
        let first = try makeStore()
        let second = try makeStore()
        let uploads = try first.prepareUserRecordInitialUpload(kind: kind)
        XCTAssertEqual(uploads.map(\.recordID).sorted(), ["builtin.marketing", "builtin.news", "builtin.pitch", "builtin.social"])

        let records = uploads.enumerated().map { record($1.recordID, revision: Int64($0 + 1), payload: $1.payload) }
        _ = try second.applyRemoteUserRecords(kind: kind, records)
        XCTAssertEqual(try second.mailLabels(effectiveFor: nil).map(\.id).sorted(), ["builtin.marketing", "builtin.news", "builtin.pitch", "builtin.social"])
        XCTAssertEqual(try second.prepareUserRecordInitialUpload(kind: kind), [], "the Node's copies win: nothing goes up")
        // Identical seeds: pulling them is no change.
        XCTAssertEqual(try second.userRecordPendingChanges(kind: kind), [])
    }

    func testBuiltInTombstoneIsNotReseeded() throws {
        let first = try makeStore()
        try first.deleteMailLabel(id: "builtin.pitch")
        let tombstone = try XCTUnwrap(try first.userRecordPendingChanges(kind: kind).first { $0.recordID == "builtin.pitch" })
        XCTAssertNil(tombstone.payload)

        let second = try makeStore()
        _ = try second.applyRemoteUserRecords(kind: kind, [record("builtin.pitch", revision: 1, payload: nil)])
        XCTAssertNil(try second.mailLabel(id: "builtin.pitch"))
        XCTAssertFalse(try second.prepareUserRecordInitialUpload(kind: kind).contains { $0.recordID == "builtin.pitch" })
        try second.migrate()
        XCTAssertNil(try second.mailLabel(id: "builtin.pitch"), "a later launch doesn't bring it back")
    }
}
