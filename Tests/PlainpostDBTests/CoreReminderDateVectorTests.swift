import Foundation
import PlainpostCore
@testable import PlainpostDB
import PlainpostTestSupport
import XCTest

/// Reads Protocol/reminder-date-v1/fixtures/parse-v1.json through the bridge (P5-S2b): each case's text parsed by the
/// core's `ParseReminderDate` on a test store's reader core, as Remind Me's field asks it (`CoreReminderDateParser`,
/// with the case's now, zone and locale read as the host reads them: `ReminderDateParseOptions`). The answer must
/// equal what the Swift parser answered when the family was captured (deleted in P5-S2b).
final class CoreReminderDateVectorTests: XCTestCase {
    private static let family = "reminder-date-v1"

    private struct Input: Decodable {
        let text: String
        let now: String
        let timeZone: String
        let locale: String
    }

    func testVectorReminderDateParseThroughTheCore() throws {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("core-reminder-date-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let store = try SQLiteMailStore(path: directory.appendingPathComponent("mail.sqlite").path)
        try store.migrate()
        let parser = CoreReminderDateParser(store: store)
        let file = "parse-v1.json"
        let run = try ProtocolVectors.forEachCase(family: Self.family, file: file) { vector in
            let input = try vector.decodeInput(Input.self)
            let timeZone = try SwiftCapturedVectors.timeZone(input.timeZone)
            let parsed = parser.parse(
                input.text, now: try SwiftCapturedVectors.date(input.now),
                calendar: SwiftCapturedVectors.gregorian(timeZone), locale: Locale(identifier: input.locale)
            )
            let actual: ProtocolJSON
            switch parsed {
            case .empty:
                actual = .object(["result": .string("empty")])
            case .unparseable:
                actual = .object(["result": .string("unparseable")])
            case .date(let date):
                guard date.timeIntervalSince1970.rounded() == date.timeIntervalSince1970 else {
                    throw SwiftCapturedVectors.Unreadable(description: "\(date) has a fraction of a second")
                }
                actual = .object([
                    "result": .string("date"),
                    "date": .string(SwiftCapturedVectors.utc(date)),
                    "local": .string(SwiftCapturedVectors.local(date, in: timeZone)),
                ])
            }
            try SwiftCapturedVectors.check(actual, vector, family: Self.family, file: file)
        }
        XCTAssertEqual(run.ran, 153)
    }
}
