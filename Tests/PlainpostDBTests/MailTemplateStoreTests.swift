import Foundation
import GRDB
import XCTest
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostDB

final class MailTemplateStoreTests: XCTestCase {
    private let epoch = Date(timeIntervalSince1970: 1_000)

    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("mail-templates")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        return store
    }

    func testMigrationRegistersTheTemplatesTable() throws {
        let store = try makeStore()
        let applied = try store.databasePool.read { try String.fetchAll($0, sql: "SELECT identifier FROM grdb_migrations") }
        XCTAssertTrue(applied.contains("v76-mail-templates"))
    }

    func testTemplatesRoundTripUpdateAndDelete() throws {
        let store = try makeStore()
        var template = MailTemplate(id: "tpl_a", name: "Thanks", to: "maria@northwind.example",
                                    subject: "Thanks", bodyMarkdown: "Hi {{recipient.first_name}},", createdAt: epoch)
        try store.saveMailTemplate(template)
        XCTAssertEqual(try store.mailTemplate(id: "tpl_a"), template)

        template.name = "Thank you"
        template.updatedAt = epoch.addingTimeInterval(10)
        try store.saveMailTemplate(template)
        XCTAssertEqual(try store.mailTemplates(), [template])

        try store.deleteMailTemplate(id: "tpl_a")
        XCTAssertNil(try store.mailTemplate(id: "tpl_a"))
        XCTAssertEqual(try store.mailTemplates(), [])
    }

    func testMarkUsedSetsLastUsedAndOrdersRecentFirst() throws {
        let store = try makeStore()
        try store.saveMailTemplate(MailTemplate(id: "tpl_b", name: "Beta", createdAt: epoch))
        try store.saveMailTemplate(MailTemplate(id: "tpl_a", name: "Alpha", createdAt: epoch))
        try store.markMailTemplateUsed(id: "tpl_b", at: epoch.addingTimeInterval(60))
        try store.markMailTemplateUsed(id: "tpl_missing", at: epoch)

        let stored = try store.mailTemplates()
        XCTAssertEqual(MailTemplate.alphabetical(stored).map(\.id), ["tpl_a", "tpl_b"])
        XCTAssertEqual(MailTemplate.recentFirst(stored).map(\.id), ["tpl_b", "tpl_a"])
        XCTAssertEqual(try store.mailTemplate(id: "tpl_b")?.lastUsedAt, epoch.addingTimeInterval(60))
    }

    func testSavingRejectsANamelessOrOversizedTemplate() throws {
        let store = try makeStore()
        XCTAssertThrowsError(try store.saveMailTemplate(MailTemplate(name: " ", createdAt: epoch))) {
            XCTAssertEqual($0 as? MailTemplateValidationError, .missingName)
        }
        XCTAssertThrowsError(try store.saveMailTemplate(MailTemplate(
            name: "Big", bodyMarkdown: String(repeating: "a", count: 70_000), createdAt: epoch
        ))) {
            XCTAssertEqual($0 as? MailTemplateValidationError, .tooLarge)
        }
        XCTAssertEqual(try store.mailTemplates(), [])
    }

    func testAnUndecodableRowIsSkippedNotFatal() throws {
        let store = try makeStore()
        try store.saveMailTemplate(MailTemplate(id: "tpl_good", name: "Good", createdAt: epoch))
        try store.databasePool.write {
            try $0.execute(sql: "INSERT INTO mail_templates (id, payload_json, updated_at) VALUES ('tpl_bad', 'not json', 0)")
        }
        XCTAssertEqual(try store.mailTemplates().map(\.id), ["tpl_good"])
        XCTAssertNil(try store.mailTemplate(id: "tpl_bad"))
    }
}
