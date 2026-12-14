import XCTest
@testable import PlainpostAccountRuntime
import PlainpostCalendarPresentation
import PlainpostNodeTransport
import PlainpostProtocolTypes
@_spi(DesignPreview) @testable import PlainpostUI

/// The merged week once Direct accounts join (P7-u2), on both apps' shared models: two accounts may share a calendar
/// ID, and each toggles alone (in memory and in the device's view settings); the effects ledger reads each entry's
/// receipt from the account it went through.
@MainActor
final class CalendarDirectAccountsTests: XCTestCase {
    /// Two accounts, each with a calendar named `work` on its own connection, one event on each.
    final class Core: @unchecked Sendable {
        private let lock = NSLock()
        private var log: [CoreAPIV1.Request] = []
        private var failing: Set<String> = []
        private var refreshFailing: Set<String> = []
        private var connectionsFailing: Set<String> = []
        var requests: [CoreAPIV1.Request] { lock.withLock { log } }
        /// Accounts whose route fails: the window and the refresh name their problem, and show none of their events;
        /// `connectionsToo`, their connections don't read either.
        func fail(_ accounts: Set<String>, connectionsToo: Bool = false) {
            lock.withLock { failing = accounts; refreshFailing = accounts; connectionsFailing = connectionsToo ? accounts : [] }
        }
        /// Accounts whose refresh fails while the device's copy still reads.
        func failRefreshOnly(_ accounts: Set<String>) { lock.withLock { failing = []; refreshFailing = accounts; connectionsFailing = [] } }
        static let start = 1_789_564_020_000

        func answer(_ request: CoreAPIV1.Request) -> CoreAPIV1.ResponseEnvelope {
            let (failing, refreshFailing, connectionsFailing) = lock.withLock {
                log.append(request); return (self.failing, self.refreshFailing, self.connectionsFailing)
            }
            let problem = CoreAPIV1.CalendarWireProblem(category: .unavailable)
            switch request {
            case .calendarCapabilities:
                return .init(ok: true, result: .calendarCapabilitiesResult(.init(enabled: true, version: 1, providers: [.caldav], google: .init(configured: false))))
            case .calendarConnections(let read):
                return .init(ok: true, result: .calendarConnectionsResult(.init(accounts: read.accountIDs.map {
                    connectionsFailing.contains($0)
                        ? .init(accountID: $0, route: $0 == "n1" ? .node : .direct, connections: [], problem: problem)
                        : .init(accountID: $0, route: $0 == "n1" ? .node : .direct, connections: [Self.connection(for: $0)])
                })))
            case .calendarRefresh(let refresh):
                return .init(ok: true, result: .calendarRefreshResult(.init(accounts: refresh.accountIDs.map {
                    .init(accountID: $0, route: .node, stale: false, problem: refreshFailing.contains($0) ? problem : nil)
                })))
            case .calendarWindow(let read):
                return .init(ok: true, result: .calendarWindowResult(.init(
                    events: read.accountIDs.filter { !failing.contains($0) }.map {
                        .init(accountID: $0, color: "#3366ff", startInstant: Self.start, endInstant: Self.start + 3_600_000, event: Self.event(for: $0))
                    },
                    accounts: read.accountIDs.map {
                        .init(accountID: $0, route: $0 == "n1" ? .node : .direct, stale: false, coverage: "complete", problem: failing.contains($0) ? problem : nil)
                    })))
            case .calendarAccess(let read):
                return .init(ok: true, result: .calendarAccessResult(.init(accountID: read.accountID, route: read.accountID == "n1" ? .node : .direct, state: .ready)))
            case .calendarReceipts(let read):
                // Only the account the operation went through knows it.
                let mine = read.operationIDs.filter { $0.hasPrefix(read.accountID + "-") }
                return .init(ok: true, result: .calendarReceiptsResult(.init(
                    receipts: mine.map { .init(operationID: $0, owner: .email, calendar: .confirmed, delivery: .confirmed, code: "", eventID: "ev-" + $0, revision: "r") },
                    unknownOperationIDs: read.operationIDs.filter { !mine.contains($0) }, abandonedOperationIDs: [])))
            default:
                return .init(ok: false, error: .init(code: .invalidRequest, message: "not scripted"))
            }
        }

        static func connection(for account: String) -> CoreAPIV1.CalendarWireConnection {
            .init(id: "conn-" + account, generation: 1, kind: .caldav, sendingMailbox: "", attendeeAddress: account + "@example.com", delivery: .email, enabled: true,
                  calendars: [.init(id: "work", name: "Work", color: "#3366ff", timezone: "UTC", writable: true, scheduling: false, meet: false)])
        }

        static func event(for account: String) -> CoreAPIV1.CalendarWireEvent {
            .init(id: "e-" + account, revision: "r1", sequence: 0, stamp: "", title: "Planning " + account, location: "", notes: "",
                  start: .init(kind: .dateTime, value: "2026-09-16T10:00:00", timezone: "UTC"),
                  end: .init(kind: .dateTime, value: "2026-09-16T11:00:00", timezone: "UTC"),
                  recurring: false, cancelled: false, attendeeAddress: "", response: nil, canEditOccurrence: false, canEditSeries: false, canRespond: false,
                  disabledReason: "", threadID: "", messageID: "", providerLink: "", connectionID: "conn-" + account, calendarID: "work", recurrenceID: "",
                  organizer: "", conferenceURL: "")
        }
    }

    private let noon = ISO8601DateFormatter().date(from: "2026-09-16T12:00:00Z")!

    private func calendar(_ core: Core) async -> CoreMergedCalendar {
        let service = CoreCalendarService(transport: .init(call: { core.answer($0) }, submit: { core.answer($0) }))
        return await service.merged(accounts: [.init(accountID: "n1", route: .node), .init(accountID: "d1", route: .direct)])
    }

    func testTwoAccountsSharingACalendarIDToggleApart() async throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent("cal-direct-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: root) }
        let files = CalendarDeviceFiles(appDataRoot: root)
        let core = Core()
        let calendar = await calendar(core)
        let model = CalendarWeekViewModel(service: calendar, clock: { self.noon }, files: files)
        model.timezoneID = "UTC"
        await model.load(refresh: true)
        XCTAssertEqual(Set(model.events.map(\.id)), ["e-n1", "e-d1"])
        XCTAssertTrue(model.isCalendarVisible(connectionID: "conn-d1", calendarID: "work"))

        model.setCalendar(false, connectionID: "conn-d1", calendarID: "work")
        XCTAssertEqual(model.events.map(\.id), ["e-n1"], "hiding the Direct account's Work keeps the Node's")
        XCTAssertTrue(model.isCalendarVisible(connectionID: "conn-n1", calendarID: "work"))
        XCTAssertFalse(model.isCalendarVisible(connectionID: "conn-d1", calendarID: "work"))
        let saved = try XCTUnwrap(files.loadViewSettings())
        XCTAssertEqual(saved.visible, [CalendarKey(accountID: "n1", calendarID: "work")])
        XCTAssertEqual(saved.known, [CalendarKey(accountID: "n1", calendarID: "work"), CalendarKey(accountID: "d1", calendarID: "work")])
        model.stop()

        // The choice survives a new week over the same accounts.
        let again = CalendarWeekViewModel(service: calendar, clock: { self.noon }, files: files)
        again.timezoneID = "UTC"
        await again.load(refresh: true)
        XCTAssertEqual(again.events.map(\.id), ["e-n1"])
        again.stop()
    }

    /// Issue #3 M1: an account whose calendar didn't read isn't shown as an account with no events. The others' events
    /// still show, and a line over the week says which account's calendar is missing, on both apps.
    func testAnAccountWhoseCalendarFailedSaysSoWhileTheOthersShow() async throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent("cal-direct-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: root) }
        let core = Core()
        core.fail(["d1"])
        let calendar = await calendar(core)
        let model = CalendarWeekViewModel(service: calendar, clock: { self.noon }, files: CalendarDeviceFiles(appDataRoot: root))
        model.timezoneID = "UTC"
        await model.load(refresh: true)
        XCTAssertEqual(model.events.map(\.id), ["e-n1"], "the account that answered still shows")
        XCTAssertNil(model.errorMessage, "one account's failure isn't the whole calendar's")
        XCTAssertEqual(model.connectionErrors, ["d1": "unreadable"], "the window's own failure, over its refresh's")
        XCTAssertEqual(CalendarStatusLine.lines(of: model), [.connection("d1@example.com: Couldn’t be read")], "named by its address, not its ID")

        // Only its refresh fails: the device's copy shows, and the line says the refresh failed.
        core.failRefreshOnly(["d1"])
        await model.load(refresh: true)
        XCTAssertEqual(Set(model.events.map(\.id)), ["e-n1", "e-d1"])
        XCTAssertEqual(model.connectionErrors, ["d1": "unavailable"])
        XCTAssertEqual(CalendarStatusLine.lines(of: model), [.connection("d1@example.com: Refresh failed")])

        // Its connections don't read either: the address read before still names it.
        core.fail(["d1"], connectionsToo: true)
        await model.load(refresh: true)
        XCTAssertEqual(CalendarStatusLine.lines(of: model), [.connection("d1@example.com: Couldn’t be read")])

        // It reads again: the line goes.
        core.fail([])
        await model.load(refresh: true)
        XCTAssertEqual(Set(model.events.map(\.id)), ["e-n1", "e-d1"])
        XCTAssertEqual(model.connectionErrors, [:])
        XCTAssertEqual(CalendarStatusLine.lines(of: model), [])
        model.stop()

        // A week that never read the account's connections has no address for it: a neutral name, never its ID.
        core.fail(["d1"], connectionsToo: true)
        let fresh = CalendarWeekViewModel(service: calendar, clock: { self.noon }, files: CalendarDeviceFiles(appDataRoot: root))
        fresh.timezoneID = "UTC"
        await fresh.load(refresh: true)
        XCTAssertEqual(fresh.connectionErrors, ["d1": "unreadable"])
        XCTAssertEqual(CalendarStatusLine.lines(of: fresh), [.connection("One calendar account: Couldn’t be read")])
        fresh.stop()
    }

    func testTheSweepReadsEachEntryFromItsOwnAccount() async throws {
        let core = Core()
        let calendar = await calendar(core)
        let records = TransientCalendarRecords()
        let stores = CalendarRecordStores(preferences: records, links: records)
        let ledger = CalendarCreateEffects()
        let draft = CalendarEventDraft(start: noon, end: noon.addingTimeInterval(3600), timezoneID: "UTC", calendarID: "work")
        XCTAssertTrue(ledger.add(.init(operationID: "d1-op", accountID: "d1", draft: draft, typedZoomLink: nil, addedAt: noon)))
        XCTAssertTrue(ledger.add(.init(operationID: "n1-op", accountID: "n1", draft: draft, typedZoomLink: nil, addedAt: noon)))
        await ledger.sweep(calendar, stores: stores, now: noon)
        XCTAssertTrue(ledger.pending.isEmpty, "both confirmed")
        let reads = core.requests.compactMap { if case .calendarReceipts(let read) = $0 { read } else { nil } }
        for read in reads {
            XCTAssertTrue(read.operationIDs.allSatisfy { $0.hasPrefix(read.accountID + "-") }, "each read goes to the entry's own account: \(read)")
        }
    }
}
