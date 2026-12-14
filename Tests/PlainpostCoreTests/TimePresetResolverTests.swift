import XCTest
@testable import PlainpostCore

final class TimePresetResolverTests: XCTestCase {
    private static let kyiv = TimeZone(identifier: "Europe/Kyiv")!
    private static let calendar: Calendar = {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = kyiv
        return calendar
    }()
    private static let britishEnglish = Locale(identifier: "en_GB")
    private static let americanEnglish = Locale(identifier: "en_US")

    /// "2026-10-18 18:34" in Kyiv.
    private func kyiv(_ text: String) -> Date {
        let formatter = DateFormatter()
        formatter.locale = Locale(identifier: "en_US_POSIX")
        formatter.timeZone = Self.kyiv
        formatter.dateFormat = "yyyy-MM-dd HH:mm"
        return formatter.date(from: text)!
    }

    /// A date as Kyiv wall time with its UTC offset, so DST is visible: "2026-10-25 03:00 +02:00".
    private func wall(_ date: Date) -> String {
        let formatter = DateFormatter()
        formatter.locale = Locale(identifier: "en_US_POSIX")
        formatter.timeZone = Self.kyiv
        formatter.dateFormat = "yyyy-MM-dd HH:mm xxxxx"
        return formatter.string(from: date)
    }

    private func presets(
        _ now: String, _ purpose: TimePresetPurpose = .reminder,
        locale: Locale = britishEnglish, calendar: Calendar = calendar
    ) -> [TimePreset] {
        TimePresetResolver.presets(now: kyiv(now), calendar: calendar, locale: locale, purpose: purpose)
    }

    private func table(_ now: String, _ purpose: TimePresetPurpose = .reminder) -> [String] {
        presets(now, purpose).map { "\($0.id.rawValue) \(wall($0.date))" }
    }

    func testRemindMePresetTable() {
        let cases: [(label: String, now: String, expected: [String])] = [
            ("Morning: Later today is 18:00", "2026-10-16 09:00", [
                "laterToday 2026-10-16 18:00 +03:00",
                "tomorrow 2026-10-17 08:00 +03:00",
                "inTwoDays 2026-10-18 08:00 +03:00",
                "nextWeek 2026-10-19 08:00 +03:00",
                "inTwoWeeks 2026-10-30 08:00 +02:00",
            ]),
            ("Sunday evening: Tomorrow and Next week are both Monday and both shown", "2026-10-18 18:34", [
                "laterToday 2026-10-18 22:00 +03:00",
                "tomorrow 2026-10-19 08:00 +03:00",
                "inTwoDays 2026-10-20 08:00 +03:00",
                "nextWeek 2026-10-19 08:00 +03:00",
                "inTwoWeeks 2026-11-01 08:00 +02:00",
            ]),
            ("23:50: no Later today", "2026-10-14 23:50", [
                "tomorrow 2026-10-15 08:00 +03:00",
                "inTwoDays 2026-10-16 08:00 +03:00",
                "nextWeek 2026-10-19 08:00 +03:00",
                "inTwoWeeks 2026-10-28 08:00 +02:00",
            ]),
            ("Year end", "2026-12-31 21:10", [
                "tomorrow 2027-01-01 08:00 +02:00",
                "inTwoDays 2027-01-02 08:00 +02:00",
                "nextWeek 2027-01-04 08:00 +02:00",
                "inTwoWeeks 2027-01-14 08:00 +02:00",
            ]),
            ("DST starts in Kyiv on Sunday 29 March 2026: the wall clock holds", "2026-03-28 22:00", [
                "tomorrow 2026-03-29 08:00 +03:00",
                "inTwoDays 2026-03-30 08:00 +03:00",
                "nextWeek 2026-03-30 08:00 +03:00",
                "inTwoWeeks 2026-04-11 08:00 +03:00",
            ]),
            ("DST ends in Kyiv on Sunday 25 October 2026: the wall clock holds", "2026-10-24 22:00", [
                "tomorrow 2026-10-25 08:00 +02:00",
                "inTwoDays 2026-10-26 08:00 +02:00",
                "nextWeek 2026-10-26 08:00 +02:00",
                "inTwoWeeks 2026-11-07 08:00 +02:00",
            ]),
        ]
        for testCase in cases {
            XCTAssertEqual(table(testCase.now, .reminder), testCase.expected, testCase.label)
            XCTAssertEqual(table(testCase.now, .snooze), testCase.expected, testCase.label)
        }
    }

    func testSnoozePresetsAtNineAM() {
        XCTAssertEqual(presets("2026-10-16 09:00", .snooze).map(\.title),
                       ["Later today", "Tomorrow", "In 2 days", "Next week", "In 2 weeks"])
    }

    func testLaterTodayBeforeThreeIsSixPM() {
        XCTAssertEqual(table("2026-10-16 14:59")[0], "laterToday 2026-10-16 18:00 +03:00")
    }

    func testLaterTodayAfterThreeIsPlusThreeHoursRoundedUp() {
        XCTAssertEqual(table("2026-10-16 15:00")[0], "laterToday 2026-10-16 18:00 +03:00")
        XCTAssertEqual(table("2026-10-16 15:10")[0], "laterToday 2026-10-16 18:30 +03:00")
        XCTAssertEqual(table("2026-10-16 15:30")[0], "laterToday 2026-10-16 18:30 +03:00")
        XCTAssertEqual(table("2026-10-16 16:00")[0], "laterToday 2026-10-16 19:00 +03:00")
        let secondsIn = kyiv("2026-10-16 16:00").addingTimeInterval(1)
        let later = TimePresetResolver.presets(now: secondsIn, calendar: Self.calendar, locale: Self.britishEnglish, purpose: .snooze)[0]
        XCTAssertEqual(wall(later.date), "2026-10-16 19:30 +03:00", "a second past the half hour rounds up, never down")
    }

    func testLaterTodayHiddenFromSeven() {
        XCTAssertEqual(table("2026-10-16 18:59")[0], "laterToday 2026-10-16 22:00 +03:00")
        XCTAssertFalse(presets("2026-10-16 19:00").contains { $0.id == .laterToday })
    }

    func testNextWeekOnMondayIsSevenDaysOn() throws {
        let nextWeek = try XCTUnwrap(presets("2026-10-19 12:00").first { $0.id == .nextWeek })
        XCTAssertEqual(wall(nextWeek.date), "2026-10-26 08:00 +02:00")
    }

    func testSendLaterPresetsUnchanged() {
        let cases: [(label: String, now: String, expected: [String])] = [
            ("Friday morning", "2026-10-16 10:00", [
                "laterToday 2026-10-16 13:00 +03:00",
                "thisEvening 2026-10-16 20:00 +03:00",
                "tomorrowMorning 2026-10-17 09:00 +03:00",
                "weekend 2026-10-18 09:00 +03:00",
            ]),
            ("Saturday morning: Tomorrow Morning and Weekend are both Sunday 09:00", "2026-10-17 08:00", [
                "laterToday 2026-10-17 11:00 +03:00",
                "thisEvening 2026-10-17 20:00 +03:00",
                "tomorrowMorning 2026-10-18 09:00 +03:00",
                "weekend 2026-10-18 09:00 +03:00",
            ]),
            ("23:50: Later Today would be tomorrow and This Evening has passed", "2026-10-14 23:50", [
                "tomorrowMorning 2026-10-15 09:00 +03:00",
                "weekend 2026-10-18 09:00 +03:00",
            ]),
            ("Month end, Saturday after 19:30", "2026-10-31 19:40", [
                "laterToday 2026-10-31 22:30 +02:00",
                "tomorrowMorning 2026-11-01 09:00 +02:00",
                "weekend 2026-11-01 09:00 +02:00",
            ]),
            ("Year end: Later Today rounds to midnight, which is tomorrow", "2026-12-31 21:10", [
                "tomorrowMorning 2027-01-01 09:00 +02:00",
                "weekend 2027-01-03 09:00 +02:00",
            ]),
            ("Sunday before 08:30: Weekend is this morning", "2026-10-18 08:10", [
                "laterToday 2026-10-18 11:00 +03:00",
                "thisEvening 2026-10-18 20:00 +03:00",
                "tomorrowMorning 2026-10-19 09:00 +03:00",
                "weekend 2026-10-18 09:00 +03:00",
            ]),
            ("Sunday at 08:30: Weekend is next Sunday", "2026-10-18 08:30", [
                "laterToday 2026-10-18 11:30 +03:00",
                "thisEvening 2026-10-18 20:00 +03:00",
                "tomorrowMorning 2026-10-19 09:00 +03:00",
                "weekend 2026-10-25 09:00 +02:00",
            ]),
            ("19:29: This Evening still shown", "2026-10-16 19:29", [
                "laterToday 2026-10-16 22:30 +03:00",
                "thisEvening 2026-10-16 20:00 +03:00",
                "tomorrowMorning 2026-10-17 09:00 +03:00",
                "weekend 2026-10-18 09:00 +03:00",
            ]),
            ("19:30: This Evening hidden", "2026-10-16 19:30", [
                "laterToday 2026-10-16 22:30 +03:00",
                "tomorrowMorning 2026-10-17 09:00 +03:00",
                "weekend 2026-10-18 09:00 +03:00",
            ]),
            ("18:50: 21:50 rounds up to 22:00", "2026-10-16 18:50", [
                "laterToday 2026-10-16 22:00 +03:00",
                "thisEvening 2026-10-16 20:00 +03:00",
                "tomorrowMorning 2026-10-17 09:00 +03:00",
                "weekend 2026-10-18 09:00 +03:00",
            ]),
            ("DST starts in Kyiv on Sunday 29 March 2026: Sunday 09:00 is EEST", "2026-03-28 22:00", [
                "tomorrowMorning 2026-03-29 09:00 +03:00",
                "weekend 2026-03-29 09:00 +03:00",
            ]),
        ]
        for testCase in cases {
            XCTAssertEqual(table(testCase.now, .sendLater), testCase.expected, testCase.label)
        }
    }

    func testLaterTodayIsThreeElapsedHoursAcrossADSTChange() throws {
        for now in ["2026-03-29 01:00", "2026-10-25 01:00"] {
            let later = try XCTUnwrap(presets(now, .sendLater).first { $0.id == .laterToday })
            XCTAssertEqual(later.date.timeIntervalSince(kyiv(now)), 3 * 60 * 60, now)
        }
        XCTAssertEqual(wall(presets("2026-03-29 01:00", .sendLater)[0].date), "2026-03-29 05:00 +03:00")
        XCTAssertEqual(wall(presets("2026-10-25 01:00", .sendLater)[0].date), "2026-10-25 03:00 +02:00")
    }

    func testPresetDatesAreWholeMinutesWhateverTheSecondsOfNow() {
        for now in ["2026-10-16 10:00", "2026-10-16 16:10"] {
            let date = kyiv(now).addingTimeInterval(37.25)
            for purpose in [TimePresetPurpose.snooze, .sendLater] {
                let presets = TimePresetResolver.presets(now: date, calendar: Self.calendar, locale: Self.britishEnglish, purpose: purpose)
                XCTAssertFalse(presets.isEmpty)
                for preset in presets {
                    XCTAssertEqual(preset.date.timeIntervalSince1970.truncatingRemainder(dividingBy: 60), 0, preset.id.rawValue)
                }
            }
        }
    }

    func testFirstWeekdayLocaleDoesNotMoveNextWeek() {
        var sundayFirst = Self.calendar
        sundayFirst.firstWeekday = 1
        var mondayFirst = Self.calendar
        mondayFirst.firstWeekday = 2
        for now in ["2026-10-16 10:00", "2026-10-18 18:34", "2026-10-19 12:00"] {
            for purpose in [TimePresetPurpose.snooze, .sendLater] {
                XCTAssertEqual(
                    presets(now, purpose, calendar: sundayFirst).map(\.date),
                    presets(now, purpose, calendar: mondayFirst).map(\.date),
                    now
                )
            }
        }
    }

    func testTrailingTextIsTimeTodayWeekdayThisWeekAndFullDateBeyondSixDays() {
        let sundayEvening = presets("2026-10-18 18:34")
        XCTAssertEqual(sundayEvening[0].trailingText, "22:00")
        XCTAssertEqual(sundayEvening[1].trailingText, "Mon 08:00")
        XCTAssertEqual(sundayEvening[3].trailingText, "Mon 08:00")
        // Beyond six days: the exact joiner (" at ", ", ") is ICU's, so only the parts are pinned.
        let twoWeeks = sundayEvening[4].trailingText
        XCTAssertTrue(twoWeeks.hasPrefix("Sun"), twoWeeks)
        XCTAssertTrue(twoWeeks.contains("1 Nov"), twoWeeks)
        XCTAssertTrue(twoWeeks.contains("08:00"), twoWeeks)
    }

    func testTrailingTextFollowsTheLocalesHourCycle() {
        let twelveHour = presets("2026-10-18 18:34", locale: Self.americanEnglish)
        XCTAssertTrue(twelveHour[0].trailingText.contains("10:00"), twelveHour[0].trailingText)
        XCTAssertTrue(twelveHour[0].trailingText.contains("PM"), twelveHour[0].trailingText)
        XCTAssertFalse(twelveHour[0].trailingText.contains("22"), twelveHour[0].trailingText)
        XCTAssertTrue(twelveHour[1].trailingText.contains("AM"), twelveHour[1].trailingText)
    }
}
