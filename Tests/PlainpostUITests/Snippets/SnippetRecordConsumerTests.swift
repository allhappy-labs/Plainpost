import Foundation
import XCTest
import PlainpostCore
import PlainpostTestSupport
@testable import PlainpostAccountRuntime
import PlainpostNodeTransport
@testable import PlainpostDB
@testable import PlainpostUI

final class SnippetRecordConsumerTests: XCTestCase {
    private final class ChangeCounter: @unchecked Sendable {
        private let lock = NSLock()
        private var value = 0
        func bump() { lock.withLock { value += 1 } }
        var count: Int { lock.withLock { value } }
    }

    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("template-consumer")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        return store
    }

    private func template(_ id: String, _ name: String) -> MailTemplate {
        MailTemplate(id: id, name: name, createdAt: Date(timeIntervalSince1970: 0))
    }

    func testPushesLocalChangesAsTemplateRecordsUntilAcknowledged() async throws {
        let store = try makeStore()
        let consumer = SnippetRecordConsumer(store: store, onRemoteChange: {})
        XCTAssertEqual(consumer.kind, "template.v1")
        try store.saveMailTemplate(template("tpl_a", "A"))

        let changes = try await consumer.pendingChanges()
        XCTAssertEqual(changes.map(\.recordID), ["tpl_a"])
        XCTAssertEqual(try MailTemplate.decode(payload: XCTUnwrap(changes[0].payload), expectedID: "tpl_a").name, "A")

        try await consumer.acknowledge(operationIDs: changes.map(\.operationID))
        let remaining = try await consumer.pendingChanges()
        XCTAssertEqual(remaining, [])
    }

    func testAppliesOnlyTemplateRecordsAndReportsChangesOnce() async throws {
        let store = try makeStore()
        let counter = ChangeCounter()
        let consumer = SnippetRecordConsumer(store: store, onRemoteChange: { counter.bump() })
        let payload = try template("tpl_a", "A").payload()

        try await consumer.applyRemote([
            NodeUserRecord(kind: "mail_rule.v1", recordID: "rule_1", revision: 1, payload: Data("{}".utf8), deleted: false),
            NodeUserRecord(kind: "template.v1", recordID: "tpl_a", revision: 2, payload: payload, deleted: false),
        ])
        XCTAssertEqual(try store.mailTemplates().map(\.id), ["tpl_a"])
        XCTAssertEqual(counter.count, 1)

        try await consumer.applyRemote([
            NodeUserRecord(kind: "template.v1", recordID: "tpl_a", revision: 2, payload: payload, deleted: false),
        ])
        XCTAssertEqual(counter.count, 1, "an already-applied revision changes nothing")
    }

    func testInitialUploadReturnsOnlyLocalOnlyTemplatesAfterThePull() async throws {
        let store = try makeStore()
        let counter = ChangeCounter()
        let consumer = SnippetRecordConsumer(store: store, onRemoteChange: { counter.bump() })
        try store.saveMailTemplate(template("tpl_local", "Local"))
        try store.saveMailTemplate(template("tpl_same", "Same"))

        try await consumer.applyRemote([
            NodeUserRecord(kind: "template.v1", recordID: "tpl_node", revision: 1, payload: try template("tpl_node", "Node").payload(), deleted: false),
            NodeUserRecord(kind: "template.v1", recordID: "tpl_pulled_same", revision: 2, payload: try template("tpl_pulled_same", "Same").payload(), deleted: false),
        ])
        let upload = try await consumer.initialUpload()

        XCTAssertEqual(upload.map(\.recordID), ["tpl_local"])
        XCTAssertEqual(Set(try store.mailTemplates().map(\.id)), ["tpl_node", "tpl_pulled_same", "tpl_local"])
    }

    func testAnUndecodablePulledRecordDoesNotThrowOrStopTheRest() async throws {
        let store = try makeStore()
        let consumer = SnippetRecordConsumer(store: store, onRemoteChange: {})
        try await consumer.applyRemote([
            NodeUserRecord(kind: "template.v1", recordID: "tpl_bad", revision: 1, payload: Data("nope".utf8), deleted: false),
            NodeUserRecord(kind: "template.v1", recordID: "tpl_ok", revision: 2, payload: try template("tpl_ok", "OK").payload(), deleted: false),
        ])
        XCTAssertEqual(try store.mailTemplates().map(\.id), ["tpl_ok"])
    }

    func testTheConsumerIsActiveOnlyWhileTheCapabilityIsOn() async throws {
        final class Switch: @unchecked Sendable {
            private let lock = NSLock()
            private var on = false
            var value: Bool { get { lock.withLock { on } } set { lock.withLock { on = newValue } } }
        }
        let store = try makeStore()
        let flag = Switch()
        let consumer = SnippetRecordConsumer(store: store, isEnabled: { flag.value }, onRemoteChange: {})
        let off = await consumer.isActive
        XCTAssertFalse(off)
        flag.value = true
        let on = await consumer.isActive
        XCTAssertTrue(on)
    }

    // The template cases that ran through Swift's sync engine (capability off then on, an outage, a use before a
    // pull) run through the core's now: `CoreUserRecordPumpTests` (P6-u4).

    func testOnlyANodeWithoutTemplatesTakesTheConsumerOutOfSync() {
        XCTAssertTrue(SnippetsViewModel.syncsTemplates(.available))
        XCTAssertTrue(SnippetsViewModel.syncsTemplates(.unavailable(reason: "x")))
        XCTAssertFalse(SnippetsViewModel.syncsTemplates(.hidden))
    }

    func testResettingForANewNodeKeepsLocalTemplatesAndAppliesLowRevisions() async throws {
        let store = try makeStore()
        let consumer = SnippetRecordConsumer(store: store, onRemoteChange: {})
        let payload = try template("tpl_a", "A").payload()
        try await consumer.applyRemote([NodeUserRecord(kind: "template.v1", recordID: "tpl_a", revision: 40, payload: payload, deleted: false)])

        try await consumer.resetForNewNode()

        let upload = try await consumer.initialUpload()
        XCTAssertEqual(upload.map(\.recordID), ["tpl_a"])
        try await consumer.acknowledge(operationIDs: upload.map(\.operationID))
        let renamed = try template("tpl_a", "Renamed").payload()
        try await consumer.applyRemote([NodeUserRecord(kind: "template.v1", recordID: "tpl_a", revision: 3, payload: renamed, deleted: false)])
        XCTAssertEqual(try store.mailTemplate(id: "tpl_a")?.name, "Renamed")
    }
}
