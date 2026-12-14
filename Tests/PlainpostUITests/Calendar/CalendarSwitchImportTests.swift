import XCTest
import PlainpostAccountRuntime
import PlainpostCalendarPresentation
import PlainpostCore
import PlainpostDB
import PlainpostTestSupport
import PlainpostNodeTransport
@testable import PlainpostUI

/// A core-backed calendar for the switch and the effects ledger: what it was handed, the receipts it knows.
actor SwitchTestCalendar: AccountCalendar {
    nonisolated let accountID: String
    private(set) var followed: [(String, CalendarFollowedOperation)] = []
    private var refusing: Set<String> = []
    private var receiptsByID: [String: NodeCalendarReceipt] = [:]
    private var unknown: Set<String> = []
    private var abandoned: Set<String> = []

    init(accountID: String = "acc_node") { self.accountID = accountID }

    func refuse(_ ids: Set<String>) { refusing = ids }
    func setReceipt(_ id: String, calendar: NodeCalendarStepState, delivery: NodeCalendarStepState = .notNeeded) {
        receiptsByID[id] = .init(operationID: id, owner: .email, calendar: calendar, delivery: delivery, code: "", eventID: "event-" + id, revision: "r")
    }
    func setAbandoned(_ ids: Set<String>) { abandoned = ids }
    func setUnknown(_ ids: Set<String>) { unknown = ids }
    var followedIDs: [String] { followed.map(\.0) }

    func followOperation(_ command: NodeCalendarCommand, operation: CalendarFollowedOperation) async throws -> Bool {
        if refusing.contains(command.operationID) { throw NodeCalendarError.unavailable }
        let known = followed.contains { $0.0 == command.operationID }
        followed.append((command.operationID, operation))
        return known
    }
    func receipts(operationIDs: [String]) async throws -> [NodeCalendarReceipt] {
        if operationIDs.contains(where: unknown.contains) { throw NodeCalendarError.unknownOperation }
        if operationIDs.contains(where: abandoned.contains) { throw NodeCalendarError.deliveryUncertain }
        return operationIDs.compactMap { receiptsByID[$0] }
    }
    func receiptSnapshot(operationIDs: [String]) async throws -> (receipts: [NodeCalendarReceipt], abandoned: [String]) {
        if operationIDs.contains(where: unknown.contains) { throw NodeCalendarError.unknownOperation }
        return (operationIDs.compactMap { receiptsByID[$0] }, operationIDs.filter(abandoned.contains))
    }
    func invalidate() async {}
    func currentSendingMailboxes() async -> [CalendarSendingMailbox] { [] }
    func calendarChanges() async -> AsyncStream<CoreCalendarChange> { AsyncStream { $0.finish() } }
    func accountID(ofConnection connectionID: String) async -> String { accountID }
    func capabilities() async throws -> NodeCalendarCapabilities { throw NodeCalendarError.unavailable }
    func connections() async throws -> [NodeCalendarConnection] { [] }
    func configure(_ command: NodeCalendarConnectionCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unavailable }
    func disconnect(_ command: NodeCalendarDisconnectCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unavailable }
    func window(_ request: NodeCalendarWindowRequest) async throws -> NodeCalendarWindowSnapshot { throw NodeCalendarError.unavailable }
    func event(id: String) async throws -> NodeCalendarEvent { throw NodeCalendarError.unavailable }
    func invitations(messageIDs: [String]) async throws -> [NodeCalendarInvitation] { [] }
    /// A send whose answer is lost, held until `releaseSubmit()` (after `submitHeld` yields).
    private var submitGate: AsyncStream<Void>.Continuation?
    let submitHeld = AsyncStream<Void>.makeStream()
    func releaseSubmit() { submitGate?.yield(); submitGate = nil }
    func submit(_ command: NodeCalendarCommand) async throws -> NodeCalendarReceipt {
        let (gate, continuation) = AsyncStream<Void>.makeStream()
        submitGate = continuation
        submitHeld.continuation.yield()
        for await _ in gate { break }
        throw NodeCalendarError.deliveryUncertain
    }
}

/// Decision 12 at the switch (P7-u1): nothing a user chose or started is lost.
@MainActor
final class CalendarSwitchImportTests: XCTestCase {
    private let now = ISO8601DateFormatter().date(from: "2026-11-13T10:00:00Z")!
    private var root: URL!

    override func setUp() {
        root = FileManager.default.temporaryDirectory.appendingPathComponent("switch-\(UUID().uuidString)", isDirectory: true)
    }

    override func tearDown() { try? FileManager.default.removeItem(at: root) }

    private func draft(_ title: String) -> CalendarEventDraft {
        var draft = CalendarEventDraft.slot(.init(start: now, end: now.addingTimeInterval(1800), isAllDay: false), timezoneID: "UTC")
        draft.title = title
        draft.calendarID = "work"
        draft.sourceEmail = CalendarEventSourceEmail(messageID: "<\(title)@x>", accountID: "acc", subject: title)
        return draft
    }

    private func create(_ id: String, remembered: Bool = false) -> CalendarCreateIntent {
        let create = NodeCalendarCreate(
            calendarID: "work", title: id, location: "", notes: "", start: .init(kind: .date, value: "2027-01-01", timezone: "UTC"),
            end: .init(kind: .date, value: "2027-01-02", timezone: "UTC"), repeat: .none, guests: [], conference: .none)
        return CalendarCreateIntent(command: .create(operationID: id, connectionID: "conn", generation: 1, create), draft: draft(id), remembered: remembered)
    }

    private func response(_ id: String, receipt: NodeCalendarReceipt? = nil) -> CalendarResponseIntent {
        .init(command: .init(operationID: id, connectionID: "conn", generation: 1, eventID: "e", invitationID: "inv-" + id, revision: "r",
                             scope: .occurrence, response: .accepted), receipt: receipt)
    }

    /// Every pending create and response is handed over and leaves its file only once the core took it. A crash
    /// after the core took one but before the file was written hands it over again: the core knows it, and it goes.
    func testIntentsLeaveTheirFilesOnlyAfterTheCoreTookThem() async throws {
        let legacy = CalendarSnapshotCache(accountID: "membership", appDataRoot: root)
        try legacy.saveCreateIntents([create("c1"), create("c2")])
        try legacy.saveResponseIntents([
            "inv-r1": response("r1"),
            "inv-r2": response("r2", receipt: .init(operationID: "r2", owner: .email, calendar: .confirmed, delivery: .confirmed, code: "", eventID: "e", revision: "r")),
        ])
        let calendar = SwitchTestCalendar()
        await calendar.refuse(["c2"])
        let effects = CalendarCreateEffects(files: CalendarDeviceFiles(appDataRoot: root))

        let first = await CalendarSwitchImport.run(appDataRoot: root, calendar: calendar, effects: effects)
        XCTAssertEqual(first, .init(followed: 2, kept: 1))
        XCTAssertEqual(try legacy.loadCreateIntents()?.map(\.command.operationID), ["c2"], "the one the core didn't take stays")
        XCTAssertNil(try legacy.loadResponseIntents(), "the pending response went; the settled one has nothing to follow")
        XCTAssertTrue(CalendarSwitchImport.hasPendingIntents(appDataRoot: root))

        // A crash between the core's answer and the file's write: c1 is on disk again.
        try legacy.saveCreateIntents([create("c1"), create("c2")])
        await calendar.refuse([])
        let second = await CalendarSwitchImport.run(appDataRoot: root, calendar: calendar, effects: effects)
        XCTAssertEqual(second, .init(followed: 2, kept: 0))
        XCTAssertNil(try legacy.loadCreateIntents())
        XCTAssertFalse(CalendarSwitchImport.hasPendingIntents(appDataRoot: root))
        let followed = await calendar.followedIDs
        XCTAssertEqual(followed, ["c1", "r1", "c1", "c2"], "c1 handed over twice: the core takes a repeat as known")
    }

    /// A create whose effects weren't recorded joins the ledger before the core takes it; one already recorded (or
    /// Ask Mail's) doesn't.
    func testUnrecordedCreatesJoinTheEffectsLedger() async throws {
        let legacy = CalendarSnapshotCache(accountID: "membership", appDataRoot: root)
        var automatic = create("auto")
        automatic.isAutomatic = true
        try legacy.saveCreateIntents([create("owed"), create("done", remembered: true), automatic])
        let effects = CalendarCreateEffects(files: CalendarDeviceFiles(appDataRoot: root))
        _ = await CalendarSwitchImport.run(appDataRoot: root, calendar: SwitchTestCalendar(), effects: effects)
        XCTAssertEqual(effects.pending.keys.sorted(), ["owed"])
        XCTAssertEqual(effects.pending["owed"]?.accountID, "acc_node", "the calendar's account carries it now")
        XCTAssertEqual(CalendarDeviceFiles(appDataRoot: root).loadEffects().keys.sorted(), ["owed"], "durable")
    }

    /// The device's view settings come from the per-account files (zone and declined from the newest, the calendars
    /// as the union), which then go (P7-d), as do the window caches.
    func testSettingsAreMergedThenTheFilesAndCachesGo() throws {
        let older = CalendarSnapshotCache(accountID: "old", appDataRoot: root)
        let newer = CalendarSnapshotCache(accountID: "membership", appDataRoot: root)
        try older.saveSettings(.init(timezoneID: "Asia/Tokyo", visibleCalendarIDs: ["a"], showDeclined: false, knownCalendarIDs: ["a", "hidden"]))
        try FileManager.default.setAttributes([.modificationDate: Date().addingTimeInterval(-3600)], ofItemAtPath: older.directory.appendingPathComponent("settings.json").path)
        try newer.saveSettings(.init(timezoneID: "Europe/Berlin", visibleCalendarIDs: ["b"], showDeclined: true))
        try newer.write(["cached": true], name: "0123abcd.json")
        try newer.write(["cached": true], name: "connections.json")

        let device = CalendarDeviceFiles(appDataRoot: root)
        let legacy = CalendarSwitchImport.legacyDirectories(device)
        CalendarSwitchImport.mergeViewSettings(device, legacy: legacy, accountID: "acc_node")
        legacy.forEach(CalendarSwitchImport.dropCaches)
        let merged = try XCTUnwrap(device.loadViewSettings())
        XCTAssertEqual(merged.timezoneID, "Europe/Berlin")
        XCTAssertTrue(merged.showDeclined)
        XCTAssertEqual(Set(merged.visible.map(\.calendarID)), ["a", "b"])
        XCTAssertEqual(Set(merged.known.map(\.calendarID)), ["a", "b", "hidden"])
        XCTAssertEqual(Set(merged.visible.map(\.accountID)), ["acc_node"])
        XCTAssertNil(try newer.loadSettings(), "merged, then deleted")
        XCTAssertNil(try older.loadSettings())
        let left = try FileManager.default.contentsOfDirectory(atPath: newer.directory.path)
        XCTAssertEqual(left, [])

        // Once merged, the device's own settings win, and a stray per-account file still goes.
        try older.saveSettings(.init(timezoneID: "UTC", visibleCalendarIDs: [], showDeclined: false))
        CalendarSwitchImport.mergeViewSettings(device, legacy: legacy, accountID: "acc_node")
        XCTAssertEqual(device.loadViewSettings()?.timezoneID, "Europe/Berlin")
        XCTAssertNil(try older.loadSettings())
    }
}

/// The create-effects ledger (decision 12): a create's last-used choices and email link are recorded once, whoever
/// sees the confirmation first; refused and long-unknown entries go.
@MainActor
final class CalendarCreateEffectsTests: XCTestCase {
    private let now = ISO8601DateFormatter().date(from: "2026-11-13T10:00:00Z")!

    private func effect(_ id: String, at: Date? = nil) -> CalendarCreateEffect {
        var draft = CalendarEventDraft.slot(.init(start: now, end: now.addingTimeInterval(1800), isAllDay: false), timezoneID: "UTC")
        draft.title = id
        draft.calendarID = "cal-" + id
        draft.meeting = .zoom
        draft.sourceEmail = CalendarEventSourceEmail(messageID: "<\(id)@x>", accountID: "acc", subject: id)
        return CalendarCreateEffect(operationID: id, accountID: "acc_node", draft: draft, typedZoomLink: "https://zoom.us/j/\(id)", addedAt: at ?? now)
    }

    func testConfirmedCreateWithSubsecondClockPersistsItsEmailLink() throws {
        let url = SQLiteTestFiles.databaseURL("calendar-effects")
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let records = SQLiteCalendarRecordStore(store: store)
        let stores = CalendarRecordStores(preferences: records, links: records)
        let ledger = CalendarCreateEffects()
        let created = effect("op", at: now.addingTimeInterval(0.123456))
        XCTAssertTrue(ledger.add(created))
        XCTAssertTrue(ledger.confirmed("op", eventID: "confirmed-event", stores: stores, now: created.addedAt))
        XCTAssertEqual(records.link(eventID: "confirmed-event")?.messageID, "<op@x>")
        XCTAssertTrue(ledger.pending.isEmpty)

        // Another event with unchanged choices does not rewrite the preference timestamp.
        let later = CalendarCreateEffect(operationID: "op2", accountID: created.accountID, draft: created.draft,
            typedZoomLink: created.typedZoomLink, addedAt: now.addingTimeInterval(60))
        XCTAssertTrue(ledger.add(later))
        XCTAssertTrue(ledger.confirmed("op2", eventID: "second-event", stores: stores, now: later.addedAt))
        XCTAssertEqual(records.link(eventID: "second-event")?.messageID, "<op@x>")
        XCTAssertTrue(ledger.pending.isEmpty)
    }

    func testAbandonedDeliveryPreservesConfirmedCreateEffects() async throws {
        let records = TransientCalendarRecords()
        let stores = CalendarRecordStores(preferences: records, links: records)
        let ledger = CalendarCreateEffects()
        let calendar = SwitchTestCalendar()
        for id in ["confirmed", "pending"] { ledger.add(effect(id)) }
        await calendar.setReceipt("confirmed", calendar: .confirmed, delivery: .pending)
        await calendar.setReceipt("pending", calendar: .pending)
        await calendar.setAbandoned(["confirmed", "pending"])
        await ledger.sweep(calendar, stores: stores, now: now)
        XCTAssertTrue(ledger.pending.isEmpty)
        XCTAssertEqual(records.link(eventID: "event-confirmed")?.messageID, "<confirmed@x>")
        XCTAssertNil(records.link(eventID: "event-pending"))
    }

    /// The launch sweep for confirmed, refused and unknown entries.
    func testTheSweepRecordsConfirmedDropsRefusedAndKeepsUnknown() async throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: root) }
        let records = TransientCalendarRecords()
        let stores = CalendarRecordStores(preferences: records, links: records)
        let ledger = CalendarCreateEffects(files: CalendarDeviceFiles(appDataRoot: root))
        for id in ["confirmed", "refused", "unknown", "pending"] { ledger.add(effect(id)) }
        let calendar = SwitchTestCalendar()
        await calendar.setReceipt("confirmed", calendar: .confirmed)
        await calendar.setReceipt("refused", calendar: .failed)
        await calendar.setReceipt("pending", calendar: .pending)
        await calendar.setUnknown(["unknown"])

        await ledger.sweep(calendar, stores: stores, now: now)
        XCTAssertEqual(ledger.pending.keys.sorted(), ["pending", "unknown"])
        XCTAssertEqual(records.link(eventID: "event-confirmed")?.messageID, "<confirmed@x>")
        // By (account, calendar): the account the create went through (P7-g2).
        XCTAssertEqual(records.load().lastCalendarID, "account:acc_node:calendar:cal-confirmed")
        XCTAssertEqual(records.load().zoomLink, "https://zoom.us/j/confirmed")
        XCTAssertNil(records.link(eventID: "event-refused"))
        XCTAssertEqual(CalendarCreateEffects(files: CalendarDeviceFiles(appDataRoot: root)).pending.keys.sorted(), ["pending", "unknown"], "durable")

        // Once: a second confirmation of the same create records nothing more.
        XCTAssertFalse(ledger.confirmed("confirmed", eventID: "event-confirmed", stores: stores, now: now))

        // An entry nobody could settle for 30 days is given up.
        await ledger.sweep(calendar, stores: stores, now: now.addingTimeInterval(CalendarCreateEffects.kept + 1))
        XCTAssertTrue(ledger.pending.isEmpty)
    }

    func testEffectsAreNotAcknowledgedWhenTheirFileCannotBeWritten() throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: root) }
        // A regular file in place of the directory makes the durable write fail deterministically.
        try Data().write(to: root)
        let ledger = CalendarCreateEffects(files: CalendarDeviceFiles(appDataRoot: root))
        XCTAssertFalse(ledger.add(effect("op")))
        XCTAssertTrue(ledger.pending.isEmpty)
    }

    func testAnImportedCreateCannotReapplyEffectsAfterRelaunch() throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: root) }
        let files = CalendarDeviceFiles(appDataRoot: root)
        let records = TransientCalendarRecords()
        let stores = CalendarRecordStores(preferences: records, links: records)
        let original = effect("op")
        let ledger = CalendarCreateEffects(files: files)
        ledger.add(original)
        XCTAssertTrue(ledger.confirmed("op", eventID: "event-op", stores: stores, now: now))
        // The old intent file survived the import's acknowledgement; a later launch imports it again.
        let relaunched = CalendarCreateEffects(files: files)
        relaunched.add(original)
        XCTAssertTrue(relaunched.pending.isEmpty)
        XCTAssertFalse(relaunched.confirmed("op", eventID: "event-op", stores: stores, now: now.addingTimeInterval(100)))
    }

    /// The form records through the ledger: a confirmation seen by the form applies and drops the entry, so the
    /// sweep after a relaunch has nothing left to record.
    func testTheFormsConfirmationAppliesOnce() async throws {
        let records = TransientCalendarRecords()
        let stores = CalendarRecordStores(preferences: records, links: records)
        let ledger = CalendarCreateEffects()
        ledger.add(effect("op"))
        XCTAssertTrue(ledger.confirmed("op", eventID: "event-op", stores: stores, now: now))
        records.delete(eventID: "event-op")
        let calendar = SwitchTestCalendar()
        await calendar.setReceipt("op", calendar: .confirmed)
        await ledger.sweep(calendar, stores: stores, now: now)
        XCTAssertNil(records.link(eventID: "event-op"), "not recorded twice")
    }

    /// A send that may have arrived records its effects once: a sweep that recorded and dropped them meanwhile isn't
    /// given them again by the form (review).
    func testAFormRecordsItsEffectsOncePerOperation() async throws {
        let records = TransientCalendarRecords()
        let stores = CalendarRecordStores(preferences: records, links: records)
        let ledger = CalendarCreateEffects()
        let service = SwitchTestCalendar()
        var draft = CalendarEventDraft.slot(.init(start: now, end: now.addingTimeInterval(1800), isAllDay: false), timezoneID: "UTC")
        draft.title = "Lunch"
        let connection = NodeCalendarConnection(id: "conn", generation: 1, kind: .caldav, sendingMailbox: "", attendeeAddress: "", delivery: .email, enabled: true,
            calendars: [.init(id: "work", name: "Work", color: "#000000", timezone: "UTC", writable: true, scheduling: false)])
        let form = CalendarEventCreateModel(draft: draft, service: service, preferences: records, links: records, connections: [connection],
                                            clock: { [now] in now }, sleep: { _ in try await Task.sleep(for: .seconds(600)) })
        form.effects = ledger
        let saving = Task { await form.save() }
        for await _ in service.submitHeld.stream { break }
        // The sweep (another launch's, or a receipts change) confirms it while the reply is on its way.
        let id = try XCTUnwrap(form.operationID)
        XCTAssertNotNil(ledger.pending[id], "owed before the send")
        await service.setReceipt(id, calendar: .confirmed)
        await ledger.sweep(service, stores: stores, now: now)
        XCTAssertNil(ledger.pending[id])
        await service.releaseSubmit()
        await saving.value
        XCTAssertNil(ledger.pending[id], "the lost reply doesn't owe it again")
    }

    /// The default calendar across accounts (decision 4): a calendar ID found in two accounts is the first in account
    /// order (the merged connections are in account order).
    func testTheDefaultCalendarIsTheFirstAccountsWhenAnIDRepeats() {
        func connection(_ id: String, calendar: String, name: String) -> NodeCalendarConnection {
            .init(id: id, generation: 1, kind: .caldav, sendingMailbox: "", attendeeAddress: "", delivery: .email, enabled: true,
                  calendars: [.init(id: calendar, name: name, color: "#000000", timezone: "UTC", writable: true, scheduling: false)])
        }
        let chosen = CalendarDefaultCalendar.choose(
            chosen: "shared", lastUsed: nil, connections: [connection("a", calendar: "shared", name: "First"), connection("b", calendar: "shared", name: "Second")])
        XCTAssertEqual(chosen?.name, "First")
    }
}
