#if DEBUG
import Foundation
import GRDB
@testable import PlainpostAccountRuntime
@testable import PlainpostCore
import PlainpostCoreTestSupport
@testable import PlainpostDB
import PlainpostNodeTransport
import PlainpostProtocolTypes
@testable import PlainpostUI
import XCTest

/// Swift's record kinds through a real writer core and its user-record engine (P6-u4; `CoreUserRecordFixture`): every
/// kind both ways, the switch from Swift's own sync (its state merged once, its waiting changes carried under their
/// operation IDs, a user's edit made meanwhile never overwritten by an older Node copy), and the snippets' capability
/// and outage behaviour, as `NodeUserRecordSync`'s tests had them.
final class CoreUserRecordPumpTests: XCTestCase {
    private var fixtures: [CoreUserRecordFixture] = []

    override func tearDown() async throws {
        for fixture in fixtures { fixture.close() }
        let directories = fixtures.map(\.directory)
        fixtures = []
        for directory in directories { CoreUserRecordFixture.removeFiles(at: directory) }
        try await super.tearDown()
    }

    private func fixture(
        node: UserRecordFixtureNode = UserRecordFixtureNode(), legacy: UserDefaults? = nil, settled: Bool = true
    ) async throws -> CoreUserRecordFixture {
        let made = try await CoreUserRecordFixture(node: node, legacy: legacy, settled: settled)
        fixtures.append(made)
        return made
    }

    private func legacyDefaults() throws -> UserDefaults {
        let suite = "core-user-record-pump-\(UUID().uuidString)"
        addTeardownBlock { UserDefaults(suiteName: suite)?.removePersistentDomain(forName: suite) }
        return try XCTUnwrap(UserDefaults(suiteName: suite))
    }

    private func template(_ id: String, _ name: String, body: String = "") -> MailTemplate {
        MailTemplate(id: id, name: name, bodyMarkdown: body, createdAt: Date(timeIntervalSince1970: 0))
    }

    private static let nodeID = CoreUserRecordFixture.nodeID

    /// The template IDs on the Node (the core's own kinds, its default splits, sync alongside).
    private func templateIDs(_ node: UserRecordFixtureNode) async -> [String] {
        await node.records.keys.filter { $0.kind == SnippetRecordConsumer.recordKind }.map(\.id).sorted()
    }

    private func templatePuts(_ node: UserRecordFixtureNode) async -> [String] {
        await node.puts.filter { $0.kind == SnippetRecordConsumer.recordKind }.map(\.id)
    }

    // MARK: Every kind

    func testEveryKindTravelsBothWaysThroughTheCore() async throws {
        let device = try await fixture()
        let store = device.store
        let now = Date(timeIntervalSince1970: 1_800_000_000)
        for consumer: any NodeUserRecordConsumer in [
            SnippetRecordConsumer(store: store, onRemoteChange: {}),
            WritingStyleRecordConsumer(store: store, isEnabled: { true }, onRemoteChange: {}),
            StoreUserRecordConsumer(kind: MailLabelRecordV1.kind, store: store, isEnabled: { true }, onRemoteChange: {}),
            StoreUserRecordConsumer(kind: WriterProfile.recordKind, store: store, isEnabled: { true }, onRemoteChange: {}),
            StoreUserRecordConsumer(kind: MailSignatureRecordV1.kind, store: store, isEnabled: { true }, onRemoteChange: {}),
            StoreUserRecordConsumer(kind: SignatureDefaultsRecordV1.kind, store: store, isEnabled: { true }, onRemoteChange: {}),
            StoreUserRecordConsumer(kind: CalendarPreferences.recordKind, store: store, isEnabled: { true }, onRemoteChange: {}),
            StoreUserRecordConsumer(kind: CalendarEventLink.recordKind, store: store, isEnabled: { true }, onRemoteChange: {}),
            NotificationFilterRecordConsumer(
                isEnabled: { true }, recipientDeviceID: { "c5be1f45-6473-4d29-bc58-18b63f13b1ec" },
                payload: { Data(#"{"accounts":[]}"#.utf8) },
                storage: .userDefaults(try legacyDefaults())
            ),
        ] { device.pump.register(consumer) }

        try store.saveMailTemplate(template("tpl_a", "Thanks", body: "Thank you"))
        try store.saveWritingStyle(WritingStyle(text: "Short and warm.", origin: .edited, updatedAt: now))
        try store.saveMailLabel(try MailLabelDefinition.validated(
            id: "work", title: "Work", description: "My job", isSmartInboxEnabled: true, scope: .allAccounts))
        try store.saveWriterProfile(WriterProfile(name: "Sam", updatedAt: now))
        try store.saveMailSignature(try MailSignature.validated(id: "sig_a", name: "Work", bodyMarkdown: "Sam", updatedAt: now))
        try store.setSignatureDefaults(accountAddress: "node@gmail.com", newMail: "sig_a", reply: nil, now: now)
        try store.saveCalendarPreferences(CalendarPreferences(zoomLink: "", lastCalendarID: "cal", lastMeeting: .none, updatedAt: now))
        try store.saveCalendarEventLink(CalendarEventLink(eventID: "event", messageID: "<m@x>", accountID: "acc-node", subject: "Hi", createdAt: now))

        // Up: the first round registers the kinds and queues the waiting changes; the core asks each kind's first
        // upload, which the next round answers.
        try await device.sync()
        for _ in 0..<3 { try await device.sync() }
        let kinds: Set<String> = [
            SnippetRecordConsumer.recordKind, WritingStyle.recordKind, MailLabelRecordV1.kind, WriterProfile.recordKind,
            MailSignatureRecordV1.kind, SignatureDefaultsRecordV1.kind, CalendarPreferences.recordKind,
            CalendarEventLink.recordKind, NotificationFilterRecordConsumer.recordKind,
        ]
        let onNode = await device.node.kinds()
        XCTAssertEqual(onNode.intersection(kinds), kinds, "every kind reached the Node")
        let uploaded = await device.node.record(SnippetRecordConsumer.recordKind, "tpl_a")
        XCTAssertEqual(try MailTemplate.decode(payload: XCTUnwrap(uploaded?.payload), expectedID: "tpl_a").bodyMarkdown, "Thank you")
        for kind in kinds {
            XCTAssertEqual(try store.coreUserRecordOutbox(kind: kind).count, 0, "\(kind): nothing left waiting in the core")
        }
        XCTAssertTrue(try store.mailTemplatePendingChanges().isEmpty, "the Node's acknowledgement reached the consumer")

        // Down: another device's edit and deletes.
        var renamed = template("tpl_a", "Thanks", body: "Many thanks")
        renamed.updatedAt = now
        try await device.node.write(kind: SnippetRecordConsumer.recordKind, recordID: "tpl_a", payload: renamed.payload())
        try await device.node.write(kind: WritingStyle.recordKind, recordID: WritingStyle.recordID, payload: nil)
        try await device.node.write(kind: MailLabelRecordV1.kind, recordID: "work", payload: nil)
        try await device.node.write(kind: MailSignatureRecordV1.kind, recordID: "sig_a", payload: nil)
        let link = try XCTUnwrap(try store.calendarEventLink(eventID: "event"))
        try await device.node.write(kind: CalendarEventLink.recordKind, recordID: link.recordID, payload: nil)
        try await device.sync()
        XCTAssertEqual(try store.mailTemplate(id: "tpl_a")?.bodyMarkdown, "Many thanks")
        XCTAssertNil(try store.writingStyle())
        XCTAssertNil(try store.mailLabel(id: "work"))
        XCTAssertEqual(try store.mailSignatures().map(\.id), [])
        XCTAssertNil(try store.calendarEventLink(eventID: "event"))
        let puts = await device.node.puts
        XCTAssertEqual(Set(puts.map(\.kind)).intersection(kinds), kinds)
        XCTAssertEqual(puts.filter { $0.kind == SnippetRecordConsumer.recordKind }.count, 1, "a pulled record isn't pushed back")
    }

    // MARK: The switch from Swift's own sync

    /// Swift had uploaded the templates to this Node: the core asks no first upload again and resets nothing; the
    /// change Swift still waited to send goes under its own operation ID; the old state is gone from UserDefaults.
    func testSwiftsSyncStateAndWaitingChangesCarryOver() async throws {
        let node = UserRecordFixtureNode()
        let legacy = try legacyDefaults()
        let device = try await fixture(node: node, legacy: legacy)
        let consumer = CountingConsumer(SnippetRecordConsumer(store: device.store, onRemoteChange: {}))
        device.pump.register(consumer)
        // Before the switch: Swift pulled tpl_a from the Node, and an offline edit made tpl_b.
        let first = try await node.write(kind: SnippetRecordConsumer.recordKind, recordID: "tpl_a", payload: template("tpl_a", "On the Node").payload())
        try await SnippetRecordConsumer(store: device.store, onRemoteChange: {}).applyRemote([NodeUserRecord(
            kind: SnippetRecordConsumer.recordKind, recordID: "tpl_a", revision: Int64(first.revision),
            payload: try template("tpl_a", "On the Node").payload(), deleted: false)])
        try device.store.saveMailTemplate(template("tpl_b", "Made offline"))
        let waiting = try XCTUnwrap(try device.store.mailTemplatePendingChanges().first)
        legacy.set(Self.nodeID, forKey: "PlainpostNodeUserRecords.lastNode")
        legacy.set(String(first.revision), forKey: "PlainpostNodeUserRecords.cursor.\(Self.nodeID)")
        legacy.set([SnippetRecordConsumer.recordKind, "mail_rule.v1"], forKey: "PlainpostNodeUserRecords.uploaded.\(Self.nodeID)")
        legacy.set(Data("{}".utf8), forKey: "PlainpostNodeUserRecords.notificationFilter.uploaded")

        for _ in 0..<2 { try await device.sync() }

        let puts = await templatePuts(node)
        XCTAssertEqual(puts, ["tpl_b"], "nothing Swift had uploaded goes again")
        let tookOperation = await node.operationID(of: SnippetRecordConsumer.recordKind, "tpl_b")
        XCTAssertEqual(tookOperation, waiting.operationID)
        XCTAssertEqual(consumer.counts.initialUploads, 0, "no first upload asked again")
        XCTAssertEqual(consumer.counts.resets, 0, "nothing started over")
        XCTAssertEqual(Set(try device.store.mailTemplates().map(\.id)), ["tpl_a", "tpl_b"])
        XCTAssertTrue(try device.store.mailTemplatePendingChanges().isEmpty)
        XCTAssertNil(legacy.string(forKey: "PlainpostNodeUserRecords.lastNode"), "merged once, then forgotten")
        XCTAssertNil(legacy.stringArray(forKey: "PlainpostNodeUserRecords.uploaded.\(Self.nodeID)"))
        XCTAssertNotNil(legacy.data(forKey: "PlainpostNodeUserRecords.notificationFilter.uploaded"), "a consumer's own key stays")
    }

    /// Without Swift's state the core starts the kind as new: its first upload is asked, and still sends only what the
    /// Node lacks (nothing duplicated).
    func testWithoutSwiftsStateTheFirstUploadSendsOnlyWhatTheNodeLacks() async throws {
        let node = UserRecordFixtureNode()
        let device = try await fixture(node: node)
        let consumer = CountingConsumer(SnippetRecordConsumer(store: device.store, onRemoteChange: {}))
        device.pump.register(consumer)
        try await node.write(kind: SnippetRecordConsumer.recordKind, recordID: "tpl_a", payload: template("tpl_a", "On the Node").payload())
        try device.store.saveMailTemplate(template("tpl_a", "On the Node"))
        try device.store.saveMailTemplate(template("tpl_b", "Mine"))

        for _ in 0..<3 { try await device.sync() }

        XCTAssertEqual(consumer.counts.initialUploads, 1)
        XCTAssertEqual(Set(try device.store.mailTemplates().map(\.id)), ["tpl_a", "tpl_b"])
        let onNode = await templateIDs(node)
        XCTAssertEqual(onNode, ["tpl_a", "tpl_b"])
    }

    /// An edit the user makes while the switch runs (a change waiting here when the core pulls the Node's older copy)
    /// is never overwritten: it goes to the Node and stays here.
    func testAnEditMadeDuringTheSwitchIsNotOverwrittenByAnOlderNodeCopy() async throws {
        let node = UserRecordFixtureNode()
        let legacy = try legacyDefaults()
        let device = try await fixture(node: node, legacy: legacy)
        device.pump.register(SnippetRecordConsumer(store: device.store, onRemoteChange: {}))
        let old = try await node.write(kind: SnippetRecordConsumer.recordKind, recordID: "tpl_a", payload: template("tpl_a", "Old").payload())
        try await SnippetRecordConsumer(store: device.store, onRemoteChange: {}).applyRemote([NodeUserRecord(
            kind: SnippetRecordConsumer.recordKind, recordID: "tpl_a", revision: Int64(old.revision),
            payload: try template("tpl_a", "Old").payload(), deleted: false)])
        // Swift's cursor is behind the Node's copy: the core pulls it again after the switch.
        legacy.set(Self.nodeID, forKey: "PlainpostNodeUserRecords.lastNode")
        legacy.set("0", forKey: "PlainpostNodeUserRecords.cursor.\(Self.nodeID)")
        legacy.set([SnippetRecordConsumer.recordKind], forKey: "PlainpostNodeUserRecords.uploaded.\(Self.nodeID)")
        try device.store.saveMailTemplate(template("tpl_a", "Edited during the switch"))

        await device.pump.run()
        try device.store.resetMailTemplateRemoteState()   // the strongest case: nothing says rev 1 was applied
        try await device.corePass()
        await device.pump.run()
        XCTAssertEqual(try device.store.mailTemplate(id: "tpl_a")?.name, "Edited during the switch")
        // The change waits while the pulled copy is unread here, then goes.
        for _ in 0..<2 { try await device.sync() }

        XCTAssertEqual(try device.store.mailTemplate(id: "tpl_a")?.name, "Edited during the switch")
        let onNode = await node.record(SnippetRecordConsumer.recordKind, "tpl_a")
        XCTAssertEqual(try MailTemplate.decode(payload: XCTUnwrap(onNode?.payload), expectedID: "tpl_a").name, "Edited during the switch")
    }

    // MARK: Snippets (`NodeUserRecordSync`'s template cases, through the core)

    func testTemplatesMadeAndPulledWhileTheCapabilityWasOffSyncOnceItTurnsOn() async throws {
        let node = UserRecordFixtureNode()
        let device = try await fixture(node: node)
        let flag = Flag()
        device.pump.register(SnippetRecordConsumer(store: device.store, isEnabled: { flag.value }, onRemoteChange: {}))
        try await node.write(kind: SnippetRecordConsumer.recordKind, recordID: "tpl_node", payload: template("tpl_node", "From the Node").payload())
        try device.store.saveMailTemplate(template("tpl_local", "Made while off"))

        for _ in 0..<2 { try await device.sync() }
        let whileOff = await templateIDs(node)
        XCTAssertEqual(whileOff, ["tpl_node"], "nothing uploaded while off")
        XCTAssertEqual(try device.store.mailTemplates().map(\.id), ["tpl_local"], "nothing applied while off")

        flag.value = true
        for _ in 0..<3 { try await device.sync() }
        let afterOn = await templateIDs(node)
        XCTAssertEqual(afterOn, ["tpl_local", "tpl_node"])
        XCTAssertEqual(Set(try device.store.mailTemplates().map(\.id)), ["tpl_local", "tpl_node"])
    }

    func testANodeOutageDoesNotMakeTemplatesStartOver() async throws {
        let node = UserRecordFixtureNode()
        let device = try await fixture(node: node)
        let availability = AvailabilityBox()
        let consumer = CountingConsumer(SnippetRecordConsumer(
            store: device.store, isEnabled: { SnippetsViewModel.syncsTemplates(availability.value) }, onRemoteChange: {}))
        device.pump.register(consumer)
        try await node.write(kind: SnippetRecordConsumer.recordKind, recordID: "tpl_node", payload: template("tpl_node", "Already on the Node").payload())
        try device.store.saveMailTemplate(template("tpl_local", "Local"))
        for _ in 0..<3 { try await device.sync() }
        let putsBefore = await templatePuts(node).count
        XCTAssertEqual(putsBefore, 1)
        let resetsBefore = consumer.counts.resets

        availability.value = .unavailable(reason: SyncNodeFeatureAvailability.unreachableReason)
        await node.setFailing(true)
        let outage = try await device.sync()
        XCTAssertTrue(outage.failed)

        availability.value = .available
        await node.setFailing(false)
        for _ in 0..<2 { try await device.sync() }

        let putsAfter = await templatePuts(node).count
        XCTAssertEqual(putsAfter, 1, "no re-upload")
        XCTAssertEqual(consumer.counts.resets, resetsBefore, "nothing started over")
        XCTAssertEqual(consumer.counts.initialUploads, 1, "the first upload ran once")
    }

    /// A template used on this device before it pulled another device's edit: the Node, and here, end with the
    /// other device's body and this device's last use (the store merges a use into a pulled edit).
    func testUsingATemplateBeforePullingDoesNotWipeAnEditMadeOnAnotherDevice() async throws {
        let node = UserRecordFixtureNode()
        let phone = try await fixture(node: node)
        phone.pump.register(SnippetRecordConsumer(store: phone.store, onRemoteChange: {}))
        var original = template("tpl_a", "Thanks")
        original.bodyMarkdown = "Old body"
        try await node.write(kind: SnippetRecordConsumer.recordKind, recordID: "tpl_a", payload: original.payload())
        for _ in 0..<2 { try await phone.sync() }
        XCTAssertEqual(try phone.store.mailTemplate(id: "tpl_a")?.bodyMarkdown, "Old body")

        // The Mac's edit reaches the Node; the phone uses the template before it pulls.
        var edited = original
        edited.bodyMarkdown = "New body"
        edited.lastUsedAt = Date(timeIntervalSince1970: 100)
        try await node.write(kind: SnippetRecordConsumer.recordKind, recordID: "tpl_a", payload: edited.payload())
        try phone.store.markMailTemplateUsed(id: "tpl_a", at: Date(timeIntervalSince1970: 200))
        for _ in 0..<2 { try await phone.sync() }

        let nodeRecord = await node.record(SnippetRecordConsumer.recordKind, "tpl_a")
        let onNode = try MailTemplate.decode(payload: XCTUnwrap(nodeRecord?.payload), expectedID: "tpl_a")
        for (place, copy) in [("Node", onNode), ("iPhone", try XCTUnwrap(phone.store.mailTemplate(id: "tpl_a")))] {
            XCTAssertEqual(copy.bodyMarkdown, "New body", place)
            XCTAssertEqual(copy.lastUsedAt, Date(timeIntervalSince1970: 200), place)
        }
    }

    func testAPendingUseNeverResurrectsARemotelyDeletedTemplate() async throws {
        let device = try await fixture()
        device.pump.register(SnippetRecordConsumer(store: device.store, onRemoteChange: {}))
        try await device.node.write(kind: SnippetRecordConsumer.recordKind, recordID: "tpl_a", payload: template("tpl_a", "Thanks").payload())
        for _ in 0..<2 { try await device.sync() }
        try device.store.markMailTemplateUsed(id: "tpl_a", at: Date(timeIntervalSince1970: 200))
        await device.pump.run() // the old use is now also waiting in the core
        try await device.node.write(kind: SnippetRecordConsumer.recordKind, recordID: "tpl_a", payload: nil)
        _ = try await device.corePass()
        await device.pump.run() // applying the tombstone drops the use in Swift
        XCTAssertNil(try device.store.mailTemplate(id: "tpl_a"))
        _ = try await device.corePass()
        await device.pump.run()
        let remote = await device.node.record(SnippetRecordConsumer.recordKind, "tpl_a")
        XCTAssertTrue(remote?.deleted == true, "the core must discard the obsolete use before releasing the tombstone")
        XCTAssertNil(try device.store.mailTemplate(id: "tpl_a"))
    }

    // MARK: The pump alone

    /// A labels' re-pull (an account came back whose labels were deleted here) restarts the kind in the core: reset,
    /// pulled again, asked again. The re-pull is taken only once the core was told.
    func testALabelRepullRestartsTheKindInTheCore() async throws {
        let node = UserRecordFixtureNode()
        let device = try await fixture(node: node)
        let consumer = CountingConsumer(StoreUserRecordConsumer(kind: MailLabelRecordV1.kind, store: device.store, isEnabled: { true }, onRemoteChange: {}))
        device.pump.register(consumer)
        for _ in 0..<3 { try await device.sync() }
        // A reset when this kind met the Node before the core's own kinds did (the Node client's first tick races).
        let resetsBefore = consumer.counts.resets
        XCTAssertEqual(consumer.counts.initialUploads, 1)
        try await device.store.databasePool.write { database in
            try database.execute(sql: "INSERT INTO user_record_repull (kind, account_ids_json) VALUES (?, '[]')", arguments: [MailLabelRecordV1.kind])
        }
        XCTAssertTrue(try device.store.userRecordRepullIsDue(kind: MailLabelRecordV1.kind))

        for _ in 0..<3 { try await device.sync() }

        XCTAssertEqual(consumer.counts.resets, resetsBefore + 1, "started over once")
        XCTAssertEqual(consumer.counts.initialUploads, 2)
        XCTAssertFalse(try device.store.userRecordRepullIsDue(kind: MailLabelRecordV1.kind), "taken")
    }

    /// A change the core refuses for good (over the Node's bounds) is dropped and acknowledged, as the Node's refusals
    /// were; the other changes still go.
    func testAChangeTheCoreRefusesIsDroppedAndTheOthersGo() async throws {
        let device = try await fixture()
        let consumer = ScriptedConsumer(kind: "test_kind.v1", pending: [
            NodeUserRecordChange(operationID: "op-big", recordID: "big", payload: Data(repeating: 0x61, count: 70_000)),
            NodeUserRecordChange(operationID: "op-ok", recordID: "ok", payload: Data(#"{"v":1}"#.utf8)),
        ])
        device.pump.register(consumer)
        let report = await device.pump.run()
        XCTAssertEqual(report.dropped, ["op-big"])
        XCTAssertEqual(report.queued, 1)
        let acknowledged = await consumer.acknowledged
        XCTAssertEqual(acknowledged, ["op-big"])
        XCTAssertEqual(try device.store.coreUserRecordOutbox(kind: "test_kind.v1").map(\.operationID), ["op-ok"])
    }

    /// While a core pass runs the old state can't be merged: the pump waits (nothing registered), then merges.
    func testThePumpWaitsForTheStateImport() async throws {
        let legacy = try legacyDefaults()
        legacy.set("node-x", forKey: "PlainpostNodeUserRecords.lastNode")
        // The client's start may still be running its tick's pass: the import may have to wait for it.
        let device = try await fixture(legacy: legacy, settled: false)
        device.pump.register(ScriptedConsumer(kind: "test_kind.v1", pending: []))
        var report = await device.pump.run()
        for _ in 0..<100 where report.waitingForImport {
            XCTAssertNil(try device.store.coreUserRecordKinds()["test_kind.v1"], "nothing registered before the merge")
            try await Task.sleep(for: .milliseconds(50))
            report = await device.pump.run()
        }
        XCTAssertFalse(report.waitingForImport)
        XCTAssertEqual(try device.store.coreUserRecordKinds()["test_kind.v1"]?.host, true)
        XCTAssertNil(legacy.string(forKey: "PlainpostNodeUserRecords.lastNode"))
    }
}

private final class Flag: @unchecked Sendable {
    private let lock = NSLock()
    private var on = false
    var value: Bool { get { lock.withLock { on } } set { lock.withLock { on = newValue } } }
}

private final class AvailabilityBox: @unchecked Sendable {
    private let lock = NSLock()
    private var current = SyncNodeFeatureAvailability.available
    var value: SyncNodeFeatureAvailability { get { lock.withLock { current } } set { lock.withLock { current = newValue } } }
}

/// A consumer that counts the inbox's resets and first-upload requests reaching it.
private final class CountingConsumer: NodeUserRecordConsumer, @unchecked Sendable {
    struct Counts { var resets = 0; var initialUploads = 0 }
    private let inner: any NodeUserRecordConsumer
    private let lock = NSLock()
    private var current = Counts()
    var counts: Counts { lock.withLock { current } }
    var kind: String { inner.kind }

    init(_ inner: any NodeUserRecordConsumer) { self.inner = inner }

    var isActive: Bool { get async { await inner.isActive } }
    var restartIsDue: Bool { get async { await inner.restartIsDue } }
    func restartSent() async { await inner.restartSent() }
    func pendingChanges() async throws -> [NodeUserRecordChange] { try await inner.pendingChanges() }
    func acknowledge(operationIDs: [String]) async throws { try await inner.acknowledge(operationIDs: operationIDs) }
    func applyRemote(_ records: [NodeUserRecord]) async throws { try await inner.applyRemote(records) }
    func initialUpload() async throws -> [NodeUserRecordChange] {
        lock.withLock { current.initialUploads += 1 }
        return try await inner.initialUpload()
    }
    func resetForNewNode() async throws {
        lock.withLock { current.resets += 1 }
        try await inner.resetForNewNode()
    }
}

private actor ScriptedConsumer: NodeUserRecordConsumer {
    nonisolated let kind: String
    private var pending: [NodeUserRecordChange]
    private(set) var acknowledged: [String] = []
    init(kind: String, pending: [NodeUserRecordChange]) {
        self.kind = kind
        self.pending = pending
    }
    func pendingChanges() async throws -> [NodeUserRecordChange] { pending }
    func acknowledge(operationIDs: [String]) async throws {
        acknowledged += operationIDs
        pending.removeAll { operationIDs.contains($0.operationID) }
    }
    func applyRemote(_ records: [NodeUserRecord]) async throws {}
    func initialUpload() async throws -> [NodeUserRecordChange] { [] }
}
#endif
