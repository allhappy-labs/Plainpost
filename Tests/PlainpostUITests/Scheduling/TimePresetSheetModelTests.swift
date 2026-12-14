import XCTest
@testable import PlainpostCore
@testable import PlainpostUI

@MainActor
final class TimePresetSheetModelTests: XCTestCase {
    private var calendar: Calendar = {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: "Europe/Kyiv")!
        return calendar
    }()

    private func kyiv(_ text: String) -> Date {
        let formatter = DateFormatter()
        formatter.locale = Locale(identifier: "en_US_POSIX")
        formatter.timeZone = calendar.timeZone
        formatter.dateFormat = "yyyy-MM-dd HH:mm"
        return formatter.date(from: text)!
    }

    func testPresetsComeFromTheResolverForThePurpose() {
        let now = kyiv("2026-10-18 18:34")
        let model = TimePresetSheetModel(purpose: .snooze, now: { now }, calendar: calendar, locale: Locale(identifier: "en_GB"))
        XCTAssertEqual(model.presets.map(\.id), [.laterToday, .tomorrow, .inTwoDays, .nextWeek, .inTwoWeeks])
        let sendLater = TimePresetSheetModel(purpose: .sendLater, now: { now }, calendar: calendar, locale: Locale(identifier: "en_GB"))
        XCTAssertFalse(sendLater.presets.contains { $0.id == .nextWeek })
    }

    func testConfirmReturnsAFutureTime() {
        let now = kyiv("2026-10-16 10:00")
        let model = TimePresetSheetModel(purpose: .reminder, now: { now }, calendar: calendar, locale: Locale(identifier: "en_GB"))
        let pick = kyiv("2026-10-16 20:00")
        XCTAssertEqual(model.confirm(pick), pick)
        XCTAssertNil(model.errorMessage)
    }

    func testConfirmRefusesAPastTimeAndRefreshesThePresets() {
        var now = kyiv("2026-10-16 19:29")
        let model = TimePresetSheetModel(purpose: .sendLater, now: { now }, calendar: calendar, locale: Locale(identifier: "en_GB"))
        let thisEvening = model.presets.first { $0.id == .thisEvening }!.date
        now = kyiv("2026-10-16 20:01")
        XCTAssertNil(model.confirm(thisEvening))
        XCTAssertEqual(model.errorMessage, "That time has passed. Pick another.")
        XCTAssertFalse(model.presets.contains { $0.id == .thisEvening })
    }

    func testConfirmRefusesNowItself() {
        let now = kyiv("2026-10-16 10:00")
        let model = TimePresetSheetModel(purpose: .reminder, now: { now }, calendar: calendar, locale: Locale(identifier: "en_GB"))
        XCTAssertNil(model.confirm(now))
        XCTAssertEqual(model.errorMessage, TimePresetSheetModel.passedMessage)
    }

    func testPickDateStartsAboutAnHourAheadOnAWholeMinute() {
        let now = kyiv("2026-10-16 10:00").addingTimeInterval(37)
        let model = TimePresetSheetModel(purpose: .reminder, now: { now }, calendar: calendar, locale: Locale(identifier: "en_GB"))
        XCTAssertEqual(model.customDate, kyiv("2026-10-16 11:00"))
        XCTAssertGreaterThan(model.earliestCustomDate, now)
    }

    func testRefreshClearsAnEarlierError() {
        var now = kyiv("2026-10-16 10:00")
        let model = TimePresetSheetModel(purpose: .reminder, now: { now }, calendar: calendar, locale: Locale(identifier: "en_GB"))
        XCTAssertNil(model.confirm(kyiv("2026-10-16 09:00")))
        now = kyiv("2026-10-16 10:05")
        model.refresh()
        XCTAssertNil(model.errorMessage)
    }
}
