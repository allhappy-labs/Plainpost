import Foundation
import PlainpostCore
@testable import PlainpostDB
import XCTest

/// The core reads a grammar's zone from the platform's zoneinfo, not from the tzdata the archive embeds (P5-S2b;
/// `core/ffi/zones.go`). Go has no platform zone source on iOS, so before this the iPhone's core read the embedded
/// copy: Go 1.26's is 2025c, which moves Cuba to -5 from November 2026, where the OS's 2026f keeps Havana at -4. So a
/// Remind Me time and a search date in Havana after that change follow the platform's files.
///
/// The expectation comes from the platform's zoneinfo version, not from Foundation in this process: an XCTest process
/// reads the tz data its OS shipped with (2026b on macOS 27 here), while apps read the updated data (2026f), so
/// Foundation here can disagree with the files the core and the apps read.
final class CoreZoneRulesTests: XCTestCase {
    private var directory: URL!
    private var store: SQLiteMailStore!
    private let havana = TimeZone(identifier: "America/Havana")!
    /// Tuesday 2026-11-10 12:00 in Havana (16:00 UTC).
    private let now = ISO8601DateFormatter().date(from: "2026-11-10T16:00:00Z")!

    override func setUpWithError() throws {
        // The platform's zoneinfo (the simulator's process reads the host's), at 2026f or later: Cuba's 2026 rule.
        let version = ["/var/db/timezone/zoneinfo/+VERSION", "/usr/share/zoneinfo/+VERSION"].lazy
            .compactMap { try? String(contentsOfFile: $0, encoding: .utf8) }
            .first?.trimmingCharacters(in: .whitespacesAndNewlines)
        guard let version, version >= "2026f" else {
            throw XCTSkip("the platform's zoneinfo (\(version ?? "unreadable")) predates Cuba's 2026 rule")
        }
        directory = FileManager.default.temporaryDirectory.appendingPathComponent("core-zones-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        store = try SQLiteMailStore(path: directory.appendingPathComponent("mail.sqlite").path)
        try store.migrate()
    }

    override func tearDownWithError() throws {
        store = nil
        if let directory { try? FileManager.default.removeItem(at: directory) }
    }

    func testRemindMeTimeInHavanaFollowsThePlatformsZoneRules() throws {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = havana
        let parsed = CoreReminderDateParser(store: store)
            .parse("nov 16 9am", now: now, calendar: calendar, locale: Locale(identifier: "en_US"))
        // 9 AM at -4 (2026f); the embedded 2025c would say 14:00 UTC.
        XCTAssertEqual(parsed, .date(ISO8601DateFormatter().date(from: "2026-11-16T13:00:00Z")!))
    }

    func testSearchDateInHavanaFollowsThePlatformsZoneRules() throws {
        let service = CoreMailSearchService(store: store, now: { [now] in now }, timeZone: { [havana] in havana })
        let parsed = try service.parse("before:2026-11-20")
        guard case .date(let interval) = parsed.expression else { return XCTFail("\(parsed.expression)") }
        XCTAssertNil(interval.lowerBound)
        // Midnight at -4 (2026f); the embedded 2025c would say 05:00 UTC.
        XCTAssertEqual(interval.upperBound, ISO8601DateFormatter().date(from: "2026-11-20T04:00:00Z"))
    }
}
