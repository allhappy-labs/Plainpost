import XCTest
import PlainpostCalendarPresentation
import PlainpostNodeTransport
@_spi(DesignPreview) @testable import PlainpostUI

/// The time zone picker over the hours' gutter, on both apps: its list, what it remembers, and the days it moves.
@MainActor
final class CalendarTimeZonePickerTests: XCTestCase {
    private let january = ISO8601DateFormatter().date(from: "2026-01-15T12:00:00Z")!
    private let now = ISO8601DateFormatter().date(from: "2026-09-16T12:00:00Z")!
    private let english = Locale(identifier: "en_US")
    private var suite: String!
    private var defaults: UserDefaults!

    override func setUp() async throws {
        suite = "calendar.timezone.tests." + UUID().uuidString
        defaults = UserDefaults(suiteName: suite)
    }
    override func tearDown() async throws { defaults.removePersistentDomain(forName: suite) }

    // MARK: The list

    func testTheDeviceZoneIsOnTopThenRecentOnesThenAllByCity() {
        let ids = ["Europe/Berlin", "Asia/Tokyo", "America/Argentina/Buenos_Aires", "Europe/Amsterdam", "Asia/Kolkata", "Europe/Zurich"]
        let sections = CalendarTimeZoneList.sections(query: "", device: "Europe/Berlin", recents: ["Asia/Tokyo", "Europe/Berlin"], at: january, identifiers: ids, locale: english)
        XCTAssertEqual(sections.device?.id, "Europe/Berlin")
        XCTAssertEqual(sections.recents.map(\.id), ["Asia/Tokyo"], "the device's zone isn't listed twice")
        XCTAssertEqual(sections.all.map(\.city), ["Amsterdam", "Buenos Aires", "Kolkata", "Zurich"], "the rest by city")
        XCTAssertEqual(sections.all[1].region, "America · Argentina")
    }

    func testEachZoneHasItsOffset() throws {
        let zone = { (id: String) in try XCTUnwrap(TimeZone(identifier: id)) }
        XCTAssertEqual(CalendarTimeZoneList.offset(try zone("Europe/Berlin"), at: january), "GMT+1")
        XCTAssertEqual(CalendarTimeZoneList.offset(try zone("Europe/Berlin"), at: now), "GMT+2", "summer time")
        XCTAssertEqual(CalendarTimeZoneList.offset(try zone("Asia/Kolkata"), at: january), "GMT+5:30")
        XCTAssertEqual(CalendarTimeZoneList.offset(try zone("America/Sao_Paulo"), at: january), "GMT-3")
        XCTAssertEqual(CalendarTimeZoneList.offset(try zone("UTC"), at: january), "GMT")
    }

    func testASearchFindsACityAnOffsetOrAName() {
        let ids = ["Europe/Berlin", "Asia/Tokyo", "America/Argentina/Buenos_Aires", "Asia/Kolkata", "America/Los_Angeles"]
        func found(_ query: String) -> [String] {
            let sections = CalendarTimeZoneList.sections(query: query, device: "Europe/Berlin", recents: [], at: january, identifiers: ids, locale: english)
            return [sections.device].compactMap { $0?.id } + sections.recents.map(\.id) + sections.all.map(\.id)
        }
        XCTAssertEqual(found("buenos"), ["America/Argentina/Buenos_Aires"])
        XCTAssertEqual(found("los angeles"), ["America/Los_Angeles"], "a city of two words")
        XCTAssertEqual(found("GMT+5:30"), ["Asia/Kolkata"])
        XCTAssertEqual(found("pacific"), ["America/Los_Angeles"], "its name")
        XCTAssertEqual(found("berlin"), ["Europe/Berlin"], "the device's, still on top")
        XCTAssertTrue(CalendarTimeZoneList.sections(query: "nowhere", device: "Europe/Berlin", recents: [], at: january, identifiers: ids).isEmpty)
    }

    func testOnlyZonesTheNodeTakesAreListed() {
        XCTAssertTrue(CalendarTimeZoneList.identifiers.contains("Europe/Berlin"))
        XCTAssertFalse(CalendarTimeZoneList.identifiers.contains { $0.hasPrefix("GMT+") || $0.hasPrefix("GMT-") })
    }

    func testTheLabelIsTheZonesShortName() throws {
        XCTAssertEqual(CalendarTimeZoneList.label(try XCTUnwrap(TimeZone(identifier: "UTC")), at: january), "GMT")
        XCTAssertFalse(CalendarTimeZoneList.label(try XCTUnwrap(TimeZone(identifier: "Asia/Tokyo")), at: january).isEmpty)
    }

    // MARK: What it remembers

    func testAChoiceAndTheRecentOnesAreRemembered() {
        let preference = CalendarTimeZonePreference(defaults: defaults)
        XCTAssertNil(preference.stored, "nothing chosen yet")
        for zone in ["Asia/Tokyo", "Europe/Paris", "Asia/Tokyo", "A/1", "A/2", "A/3", "A/4"] { preference.choose(zone) }
        let again = CalendarTimeZonePreference(defaults: defaults)
        XCTAssertEqual(again.stored, "A/4")
        XCTAssertEqual(again.recents, ["A/4", "A/3", "A/2", "A/1", "Asia/Tokyo"], "the latest first, once each, five kept")
        again.choose(nil)
        XCTAssertEqual(CalendarTimeZonePreference(defaults: defaults).stored, "", "the device's, chosen back")
    }

    // MARK: The days it moves

    private var other: String { TimeZone.current.identifier == "Asia/Tokyo" ? "America/Los_Angeles" : "Asia/Tokyo" }

    func testAZoneChosenMovesTheDaysAndTheReads() async throws {
        let service = CalendarWeekService()
        let model = CalendarWeekViewModel(service: service, clock: { self.now }, files: nil, followsDeviceZone: true, timeZonePreference: .init(defaults: defaults))
        XCTAssertTrue(model.usesDeviceTimeZone)
        model.isChoosingTimeZone = true
        model.chooseTimeZone(other)
        XCTAssertFalse(model.isChoosingTimeZone, "picking one closes the picker")
        XCTAssertFalse(model.usesDeviceTimeZone)
        XCTAssertEqual(model.calendar.timeZone.identifier, other)
        var zoned = Calendar(identifier: .gregorian)
        zoned.timeZone = try XCTUnwrap(TimeZone(identifier: other))
        model.mode = .threeDay
        XCTAssertEqual(model.interval?.start, zoned.startOfDay(for: now), "the days start at midnight there")
        model.mode = .agenda
        await model.load(refresh: true)
        let windows = await service.windows
        XCTAssertEqual(windows.last?.timezone, other, "the window is read in it")
        XCTAssertEqual(model.agendaDays.first.map { zoned.startOfDay(for: $0.day) }, model.agendaDays.first?.day, "agenda days are its days")
        model.stop()
    }

    func testTheChoiceIsKeptOnBothAppsAndTheDeviceZoneComesBack() {
        let preference = CalendarTimeZonePreference(defaults: defaults)
        let first = CalendarWeekViewModel(service: CalendarWeekService(), clock: { self.now }, files: nil, timeZonePreference: preference)
        first.chooseTimeZone(other)
        for followsDevice in [true, false] {
            let next = CalendarWeekViewModel(service: CalendarWeekService(), clock: { self.now }, files: nil, followsDeviceZone: followsDevice, timeZonePreference: .init(defaults: defaults))
            XCTAssertEqual(next.timezoneID, other, "reopens in the zone chosen (follows device: \(followsDevice))")
            next.deviceTimeZoneChanged()
            XCTAssertEqual(next.timezoneID, other, "a device that travels doesn't move a zone chosen")
        }
        XCTAssertEqual(first.timeZoneRecents, [other])
        first.chooseTimeZone(nil)
        XCTAssertTrue(first.usesDeviceTimeZone)
        XCTAssertEqual(first.timezoneID, TimeZone.current.identifier, "Use device time zone")
        let reopened = CalendarWeekViewModel(service: CalendarWeekService(), clock: { self.now }, files: nil, timeZonePreference: .init(defaults: defaults))
        XCTAssertTrue(reopened.usesDeviceTimeZone)
        XCTAssertEqual(reopened.timezoneID, TimeZone.current.identifier)
    }

    func testANameTheNodeRefusesIsNotChosen() {
        let model = CalendarWeekViewModel(service: CalendarWeekService(), clock: { self.now }, files: nil, timeZonePreference: .init(defaults: defaults))
        let before = model.timezoneID
        model.chooseTimeZone("GMT+0100")
        XCTAssertEqual(model.timezoneID, before)
        XCTAssertTrue(model.usesDeviceTimeZone)
    }
}

#if os(macOS)
import AppKit
import SwiftUI

/// The Mac's zone over the week's hours: a click opens the picker in a popover; a zone picked there closes it and the
/// week is read again in that zone, its label saying so.
@MainActor
final class CalendarTimeZonePopoverHostedTests: XCTestCase {
    func testTheZoneLabelOpensAPopoverAndAZonePickedMovesTheWeek() async throws {
        let model = CalendarDesignPreview.model(scenario: "busy")
        let hosted = AcceptanceHost(CalendarWeekView(model: model), size: NSSize(width: 1100, height: 700))
        defer { hosted.close(); model.stop() }
        let started = await hosted.waitFor(seconds: 15) { _ in model.isVisible && model.snapshot != nil }
        XCTAssertTrue(started)
        await model.switchMode(.week)
        let shown = await hosted.waitFor(seconds: 15) { _ in hosted.element(identifier: "calendar.timezone.button") != nil }
        XCTAssertTrue(shown, hosted.axDump().joined(separator: "\n"))
        try await hosted.press(identifier: "calendar.timezone.button")
        XCTAssertTrue(model.isChoosingTimeZone)
        func popover() -> NSWindow? { hosted.visibleWindows().first { String(describing: type(of: $0)).contains("Popover") } }
        let opened = await hosted.waitFor(seconds: 10) { _ in popover() != nil && hosted.element(identifier: "calendar.timezone.search") != nil }
        XCTAssertTrue(opened, "the picker in a popover: " + hosted.axDump().joined(separator: "\n"))
        await hosted.settle(30)
        try snapshot(popover(), "mac-timezone-popover")
        // What a row does (its rows are the shared picker's, tapped in the iPhone's UI test).
        model.chooseTimeZone("Asia/Tokyo")
        let closed = await hosted.waitFor(seconds: 10) { _ in popover() == nil }
        XCTAssertTrue(closed, "the popover closed")
        let moved = await hosted.waitFor(seconds: 15) { _ in model.snapshot?.window.timezone == "Asia/Tokyo" && !model.isLoading }
        XCTAssertTrue(moved, "the week read again in Tokyo")
        let label = await hosted.waitFor(seconds: 10) { _ in
            hosted.element(identifier: "calendar.timezone.button").map { HostedAX.texts($0).joined().contains("Japan") } ?? false
        }
        XCTAssertTrue(label, "the label names the zone: " + hosted.texts(identifier: "calendar.timezone.button").joined(separator: " / "))
        await hosted.settle(20)
        try snapshot(hosted.window, "mac-week-tokyo")
    }

    /// With `PLAINPOST_DESIGN_SNAPSHOT_DIR` set, the window as a PNG there.
    private func snapshot(_ window: NSWindow?, _ name: String) throws {
        guard let path = ProcessInfo.processInfo.environment["PLAINPOST_DESIGN_SNAPSHOT_DIR"], !path.isEmpty,
              let view = window?.contentView?.superview ?? window?.contentView else { return }
        let bitmap = try XCTUnwrap(view.bitmapImageRepForCachingDisplay(in: view.bounds))
        view.cacheDisplay(in: view.bounds, to: bitmap)
        try XCTUnwrap(bitmap.representation(using: .png, properties: [:])).write(to: URL(fileURLWithPath: path).appendingPathComponent(name + ".png"))
    }
}
#endif
