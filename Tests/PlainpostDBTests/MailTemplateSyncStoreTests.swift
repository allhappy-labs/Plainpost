import Foundation
import GRDB
import XCTest
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostDB

final class MailTemplateSyncStoreTests: XCTestCase {
    private let epoch = Date(timeIntervalSince1970: 1_000)

    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("mail-template-sync")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        return store
    }

    private func template(_ id: String, _ name: String, body: String = "Body") -> MailTemplate {
        MailTemplate(id: id, name: name, bodyMarkdown: body, createdAt: epoch)
    }

    private func remote(_ template: MailTemplate, revision: Int64) throws -> MailTemplateRemoteRecord {
        MailTemplateRemoteRecord(recordID: template.id, revision: revision, payload: try template.payload(), deleted: false)
    }

    private func tombstone(_ id: String, revision: Int64) -> MailTemplateRemoteRecord {
        MailTemplateRemoteRecord(recordID: id, revision: revision, payload: nil, deleted: true)
    }

    func testMigrationRegistersTheSyncTables() throws {
        let store = try makeStore()
        let applied = try store.databasePool.read { try String.fetchAll($0, sql: "SELECT identifier FROM grdb_migrations") }
        XCTAssertTrue(applied.contains("v77-mail-template-sync"))
    }

    func testLocalEditsQueueOneChangePerTemplateUntilAcknowledged() throws {
        let store = try makeStore()
        try store.saveMailTemplate(template("tpl_a", "A"))
        try store.markMailTemplateUsed(id: "tpl_a", at: epoch.addingTimeInterval(5))

        let pending = try store.mailTemplatePendingChanges()
        XCTAssertEqual(pending.map(\.recordID), ["tpl_a"])
        let sent = try MailTemplate.decode(payload: XCTUnwrap(pending[0].payload), expectedID: "tpl_a")
        XCTAssertEqual(sent.lastUsedAt, epoch.addingTimeInterval(5))

        try store.acknowledgeMailTemplateChanges(operationIDs: pending.map(\.operationID))
        XCTAssertEqual(try store.mailTemplatePendingChanges(), [])
    }

    func testAcknowledgingAnOlderOperationKeepsANewerEdit() throws {
        let store = try makeStore()
        try store.saveMailTemplate(template("tpl_a", "A"))
        let first = try store.mailTemplatePendingChanges()[0]
        try store.saveMailTemplate(template("tpl_a", "A2"))

        try store.acknowledgeMailTemplateChanges(operationIDs: [first.operationID])

        let pending = try store.mailTemplatePendingChanges()
        XCTAssertEqual(pending.count, 1)
        XCTAssertNotEqual(pending[0].operationID, first.operationID)
    }

    func testDeletingQueuesATombstone() throws {
        let store = try makeStore()
        try store.saveMailTemplate(template("tpl_a", "A"))
        try store.deleteMailTemplate(id: "tpl_a")
        try store.deleteMailTemplate(id: "tpl_never")
        let pending = try store.mailTemplatePendingChanges()
        XCTAssertEqual(pending.map(\.recordID), ["tpl_a"])
        XCTAssertNil(pending[0].payload)
    }

    func testRemoteUpsertsAndTombstonesApplyInRevisionOrderWithoutQueueing() throws {
        let store = try makeStore()
        let a = template("tpl_a", "A")
        var a2 = a
        a2.name = "A2"
        let result = try store.applyRemoteMailTemplates([try remote(a2, revision: 3), try remote(a, revision: 1)])
        XCTAssertTrue(result.changed)
        XCTAssertEqual(try store.mailTemplate(id: "tpl_a")?.name, "A2")
        XCTAssertEqual(try store.mailTemplatePendingChanges(), [])
    }

    func testAnOlderRemoteRevisionIsIgnored() throws {
        let store = try makeStore()
        var newer = template("tpl_a", "New")
        try store.applyRemoteMailTemplates([try remote(newer, revision: 5)])
        newer.name = "Old"
        let result = try store.applyRemoteMailTemplates([try remote(newer, revision: 4)])
        XCTAssertFalse(result.changed)
        XCTAssertEqual(try store.mailTemplate(id: "tpl_a")?.name, "New")
    }

    func testALocalChangeWaitingToSendWinsOverAPulledRecord() throws {
        let store = try makeStore()
        try store.saveMailTemplate(template("tpl_a", "Mine"))
        let result = try store.applyRemoteMailTemplates([try remote(template("tpl_a", "Theirs"), revision: 2)])
        XCTAssertFalse(result.changed)
        XCTAssertEqual(try store.mailTemplate(id: "tpl_a")?.name, "Mine")
        XCTAssertEqual(try store.mailTemplatePendingChanges().map(\.recordID), ["tpl_a"])
    }

    func testAUseWaitingToSendDoesNotShieldAnEditFromAnotherDevice() throws {
        let store = try makeStore()
        let original = template("tpl_a", "A", body: "Old body")
        try store.applyRemoteMailTemplates([try remote(original, revision: 1)])
        try store.markMailTemplateUsed(id: "tpl_a", at: epoch.addingTimeInterval(50))

        var edited = original
        edited.bodyMarkdown = "New body"
        edited.updatedAt = epoch.addingTimeInterval(20)
        edited.lastUsedAt = epoch.addingTimeInterval(10)
        let result = try store.applyRemoteMailTemplates([try remote(edited, revision: 2)])

        XCTAssertTrue(result.changed)
        let local = try XCTUnwrap(store.mailTemplate(id: "tpl_a"))
        XCTAssertEqual(local.bodyMarkdown, "New body")
        XCTAssertEqual(local.lastUsedAt, epoch.addingTimeInterval(50), "the later use is kept")
        let pending = try store.mailTemplatePendingChanges()
        XCTAssertEqual(pending.map(\.recordID), ["tpl_a"])
        let sent = try MailTemplate.decode(payload: XCTUnwrap(pending[0].payload), expectedID: "tpl_a")
        XCTAssertEqual(sent.bodyMarkdown, "New body", "the edit goes back, not the old body")
        XCTAssertEqual(sent.lastUsedAt, epoch.addingTimeInterval(50))
    }

    func testAUseOlderThanThePulledOneIsDropped() throws {
        let store = try makeStore()
        let original = template("tpl_a", "A")
        try store.applyRemoteMailTemplates([try remote(original, revision: 1)])
        try store.markMailTemplateUsed(id: "tpl_a", at: epoch.addingTimeInterval(5))

        var newer = original
        newer.lastUsedAt = epoch.addingTimeInterval(9)
        try store.applyRemoteMailTemplates([try remote(newer, revision: 2)])

        XCTAssertEqual(try store.mailTemplate(id: "tpl_a")?.lastUsedAt, epoch.addingTimeInterval(9))
        XCTAssertEqual(try store.mailTemplatePendingChanges(), [], "nothing left to say")
    }

    func testAUseDoesNotBringBackATemplateDeletedElsewhere() throws {
        let store = try makeStore()
        try store.applyRemoteMailTemplates([try remote(template("tpl_a", "A"), revision: 1)])
        try store.markMailTemplateUsed(id: "tpl_a", at: epoch.addingTimeInterval(5))

        let result = try store.applyRemoteMailTemplates([tombstone("tpl_a", revision: 2)])

        XCTAssertTrue(result.changed)
        XCTAssertNil(try store.mailTemplate(id: "tpl_a"))
        XCTAssertEqual(try store.mailTemplatePendingChanges(), [])
    }

    func testAUseOnTopOfAWaitingEditStillWinsAsAnEdit() throws {
        let store = try makeStore()
        try store.applyRemoteMailTemplates([try remote(template("tpl_a", "A"), revision: 1)])
        try store.saveMailTemplate(template("tpl_a", "Mine"))
        try store.markMailTemplateUsed(id: "tpl_a", at: epoch.addingTimeInterval(5))

        let result = try store.applyRemoteMailTemplates([try remote(template("tpl_a", "Theirs"), revision: 2)])

        XCTAssertFalse(result.changed)
        XCTAssertEqual(try store.mailTemplate(id: "tpl_a")?.name, "Mine")
        let sent = try MailTemplate.decode(payload: XCTUnwrap(store.mailTemplatePendingChanges().first?.payload), expectedID: "tpl_a")
        XCTAssertEqual(sent.name, "Mine")
        XCTAssertEqual(sent.lastUsedAt, epoch.addingTimeInterval(5))
    }

    func testAPulledTombstoneDeletesSoAnOfflineDeviceDoesNotResurrectIt() throws {
        let store = try makeStore()
        try store.applyRemoteMailTemplates([try remote(template("tpl_a", "A"), revision: 1)])
        XCTAssertNotNil(try store.mailTemplate(id: "tpl_a"))

        let result = try store.applyRemoteMailTemplates([tombstone("tpl_a", revision: 2)])

        XCTAssertTrue(result.changed)
        XCTAssertNil(try store.mailTemplate(id: "tpl_a"))
        XCTAssertEqual(try store.mailTemplatePendingChanges(), [])
        XCTAssertEqual(try store.prepareMailTemplateInitialUpload(), [])
    }

    func testUndecodableOrOversizedRecordIsKeptAndChangesNothing() throws {
        let store = try makeStore()
        let records = [
            MailTemplateRemoteRecord(recordID: "tpl_bad", revision: 1, payload: Data("not json".utf8), deleted: false),
            MailTemplateRemoteRecord(recordID: "tpl_big", revision: 2,
                                     payload: Data(String(repeating: " ", count: MailTemplate.maximumPayloadBytes + 1).utf8), deleted: false),
            try remote(template("tpl_ok", "OK"), revision: 3),
        ]
        let result = try store.applyRemoteMailTemplates(records)
        XCTAssertEqual(result.undecodableRecordIDs, ["tpl_bad", "tpl_big"])
        XCTAssertEqual(try store.mailTemplates().map(\.id), ["tpl_ok"])
        let kept = try store.databasePool.read {
            try String.fetchOne($0, sql: "SELECT undecodable_payload FROM mail_template_remote WHERE record_id = 'tpl_bad'")
        }
        XCTAssertEqual(kept, "not json")
    }

    func testInitialUploadSendsEveryLocalTemplateAndMergesDuplicatesOfNodeTemplates() throws {
        let store = try makeStore()
        try store.applyRemoteMailTemplates([try remote(template("tpl_node", "Thanks", body: "Hi!"), revision: 1)])
        try store.saveMailTemplate(template("tpl_local_dup", "Thanks", body: "Hi!"))
        try store.saveMailTemplate(template("tpl_local", "Other", body: "Hi!"))
        try store.deleteMailTemplate(id: "tpl_gone")

        let upload = try store.prepareMailTemplateInitialUpload()

        XCTAssertEqual(upload.map(\.recordID), ["tpl_local"])
        XCTAssertNil(try store.mailTemplate(id: "tpl_local_dup"))
        XCTAssertEqual(Set(try store.mailTemplates().map(\.id)), ["tpl_node", "tpl_local"])
        XCTAssertEqual(try store.mailTemplatePendingChanges().map(\.operationID), upload.map(\.operationID))
    }

    func testInitialUploadSendsOnlyLocalOnlyTemplatesNotOnesThePullBroughtDown() throws {
        let store = try makeStore()
        try store.applyRemoteMailTemplates([
            try remote(template("tpl_one", "One", body: "1"), revision: 1),
            try remote(template("tpl_two", "Two", body: "2"), revision: 2),
        ])
        try store.saveMailTemplate(template("tpl_local", "Local", body: "L"))

        let upload = try store.prepareMailTemplateInitialUpload()

        XCTAssertEqual(upload.map(\.recordID), ["tpl_local"])
        XCTAssertEqual(try store.mailTemplatePendingChanges().map(\.recordID), ["tpl_local"])
        XCTAssertEqual(Set(try store.mailTemplates().map(\.id)), ["tpl_one", "tpl_two", "tpl_local"])
    }

    func testInitialUploadKeepsALocalEditWaitingForATemplateTheNodeHas() throws {
        let store = try makeStore()
        try store.applyRemoteMailTemplates([try remote(template("tpl_a", "A"), revision: 1)])
        try store.saveMailTemplate(template("tpl_a", "A edited"))

        let upload = try store.prepareMailTemplateInitialUpload()

        XCTAssertEqual(upload, [])
        XCTAssertEqual(try store.mailTemplatePendingChanges().map(\.recordID), ["tpl_a"])
        XCTAssertEqual(try store.mailTemplate(id: "tpl_a")?.name, "A edited")
    }

    func testAPulledRecordIdenticalToTheLocalCopyReportsNoChange() throws {
        let store = try makeStore()
        let a = template("tpl_a", "A")
        try store.applyRemoteMailTemplates([try remote(a, revision: 1)])
        let result = try store.applyRemoteMailTemplates([try remote(a, revision: 2)])
        XCTAssertFalse(result.changed)
    }

    func testASlashHeavyPayloadNearTheCapAppliesAsTheNodeSendsIt() throws {
        let store = try makeStore()
        // The Node writes "/" as is (about 40 KB); Swift used to write "\/" (about 80 KB). Both are valid JSON.
        let slashes = String(repeating: "/", count: 40_000)
        let sample = template("tpl_slash", "Links", body: slashes)
        let swiftPayload = try sample.payload()
        let nodePayload = Data(String(decoding: swiftPayload, as: UTF8.self).replacingOccurrences(of: "\\/", with: "/").utf8)
        XCTAssertLessThanOrEqual(nodePayload.count, MailTemplate.maximumPayloadBytes)
        let nodeText = String(decoding: nodePayload, as: UTF8.self)
        XCTAssertTrue(nodeText.contains("////"))

        let result = try store.applyRemoteMailTemplates([
            MailTemplateRemoteRecord(recordID: "tpl_slash", revision: 1, payload: nodePayload, deleted: false)
        ])

        XCTAssertEqual(result.undecodableRecordIDs, [])
        XCTAssertEqual(try store.mailTemplate(id: "tpl_slash")?.bodyMarkdown, slashes)
        try store.saveMailTemplate(sample)
    }

    func testMigratingAgainAppliesVersions76And77And85Once() throws {
        let store = try makeStore()
        try store.migrate()
        try store.migrate()
        let applied = try store.databasePool.read {
            try String.fetchAll($0, sql: """
                SELECT identifier FROM grdb_migrations
                WHERE identifier IN ('v76-mail-templates', 'v77-mail-template-sync', 'v85-mail-template-use-only')
                """)
        }
        XCTAssertEqual(applied.sorted(), ["v76-mail-templates", "v77-mail-template-sync", "v85-mail-template-use-only"])
    }

    func testAfterAResetForANewNodeLocalTemplatesUploadAndLowRevisionsApply() throws {
        let store = try makeStore()
        var theirs = template("tpl_a", "Old Node")
        try store.applyRemoteMailTemplates([try remote(theirs, revision: 40)])
        try store.saveMailTemplate(template("tpl_b", "Mine"))

        try store.resetMailTemplateRemoteState()

        // The new Node has nothing yet: every local template, including the one the old Node
        // sent, is uploaded.
        let upload = try store.prepareMailTemplateInitialUpload()
        XCTAssertEqual(Set(upload.map(\.recordID)), ["tpl_a", "tpl_b"])
        XCTAssertEqual(Set(try store.mailTemplates().map(\.id)), ["tpl_a", "tpl_b"])

        // The new Node's revision numbers start low; a rev 3 record is applied, not skipped.
        // (tpl_a has a change waiting, so use a template with none.)
        try store.acknowledgeMailTemplateChanges(operationIDs: upload.map(\.operationID))
        theirs.name = "New Node"
        let result = try store.applyRemoteMailTemplates([try remote(theirs, revision: 3)])
        XCTAssertTrue(result.changed)
        XCTAssertEqual(try store.mailTemplate(id: "tpl_a")?.name, "New Node")
    }

    func testAResetKeepsLocalTemplatesAndTheirWaitingChanges() throws {
        let store = try makeStore()
        try store.saveMailTemplate(template("tpl_a", "A"))
        let pending = try store.mailTemplatePendingChanges()
        try store.resetMailTemplateRemoteState()
        XCTAssertEqual(try store.mailTemplatePendingChanges(), pending)
        XCTAssertEqual(try store.mailTemplates().map(\.id), ["tpl_a"])
    }
}
