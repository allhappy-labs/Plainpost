import Foundation
import GRDB
import XCTest
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostDB

/// The writer profile's one row (v94) and its `writer_profile.v1` record through the Sync Node.
final class WriterProfileStoreTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_800_000_000)
    private let kind = WriterProfile.recordKind

    func testV94SaveAndLoad() throws {
        let store = try makeStore()
        XCTAssertNil(try store.writerProfile())
        try store.saveWriterProfile(WriterProfile(name: " Sam ", jobTitle: "CEO", company: "Acme", companyDescription: "", updatedAt: now))
        XCTAssertEqual(try store.writerProfile(), WriterProfile(name: "Sam", jobTitle: "CEO", company: "Acme", updatedAt: now))
        try store.saveWriterProfile(WriterProfile(name: "Sam", updatedAt: now.addingTimeInterval(1)))
        XCTAssertEqual(try store.writerProfile()?.company, "", "one row, replaced")
        XCTAssertThrowsError(try store.saveWriterProfile(WriterProfile(name: String(repeating: "a", count: 81), updatedAt: now)))
    }

    func testSaveQueuesUserRecord() throws {
        let store = try makeStore()
        XCTAssertEqual(try store.userRecordPendingChanges(kind: kind), [])
        try store.saveWriterProfile(WriterProfile(name: "Sam", updatedAt: now))
        try store.saveWriterProfile(WriterProfile(name: "Sam Lee", updatedAt: now))
        let pending = try store.userRecordPendingChanges(kind: kind)
        XCTAssertEqual(pending.map(\.recordID), [WriterProfile.recordID], "one waiting change, the newest")
        XCTAssertEqual(try WriterProfileRecordV1.decode(try XCTUnwrap(pending.first?.payload)).name, "Sam Lee")
    }

    func testRemoteProfileApplies() throws {
        let store = try makeStore()
        let theirs = WriterProfile(name: "Sam", jobTitle: "CEO", company: "Acme", companyDescription: "Rockets", updatedAt: now)
        XCTAssertTrue(try store.applyRemoteUserRecords(kind: kind, [remote(theirs, revision: 1)]))
        XCTAssertEqual(try store.writerProfile(), theirs)
        XCTAssertEqual(try store.userRecordPendingChanges(kind: kind), [], "a pull is never pushed back")
        XCTAssertFalse(try store.applyRemoteUserRecords(kind: kind, [remote(theirs, revision: 1)]), "applied revisions are skipped")

        // A waiting local edit wins; once acknowledged, a newer pull applies.
        try store.saveWriterProfile(WriterProfile(name: "Mine", updatedAt: now))
        XCTAssertFalse(try store.applyRemoteUserRecords(kind: kind, [remote(theirs, revision: 2)]))
        XCTAssertEqual(try store.writerProfile()?.name, "Mine")
        try store.acknowledgeUserRecordChanges(kind: kind, operationIDs: try store.userRecordPendingChanges(kind: kind).map(\.operationID))
        XCTAssertTrue(try store.applyRemoteUserRecords(kind: kind, [remote(theirs, revision: 3)]))
        XCTAssertEqual(try store.writerProfile()?.name, "Sam")

        // An unreadable record is parked, a tombstone deletes.
        XCTAssertFalse(try store.applyRemoteUserRecords(kind: kind, [
            UserRecordRemote(recordID: WriterProfile.recordID, revision: 4, payload: Data("{}".utf8), deleted: false),
        ]))
        XCTAssertEqual(try store.writerProfile()?.name, "Sam")
        XCTAssertTrue(try store.applyRemoteUserRecords(kind: kind, [
            UserRecordRemote(recordID: WriterProfile.recordID, revision: 5, payload: nil, deleted: true),
        ]))
        XCTAssertNil(try store.writerProfile())
    }

    func testInitialUploadSendsTheLocalProfileOnce() throws {
        let store = try makeStore()
        XCTAssertEqual(try store.prepareUserRecordInitialUpload(kind: kind), [], "no profile, nothing to send")
        try store.saveWriterProfile(WriterProfile(name: "Sam", updatedAt: now))
        try store.acknowledgeUserRecordChanges(kind: kind, operationIDs: try store.userRecordPendingChanges(kind: kind).map(\.operationID))
        try store.resetUserRecordRemoteState(kind: kind)
        let upload = try store.prepareUserRecordInitialUpload(kind: kind)
        XCTAssertEqual(upload.map(\.recordID), [WriterProfile.recordID])
    }

    private func remote(_ profile: WriterProfile, revision: Int64) throws -> UserRecordRemote {
        UserRecordRemote(recordID: WriterProfile.recordID, revision: revision, payload: try WriterProfileRecordV1.encode(profile), deleted: false)
    }

    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("writer-profile")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        return store
    }
}
