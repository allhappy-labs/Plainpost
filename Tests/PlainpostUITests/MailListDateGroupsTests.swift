import XCTest
import PlainpostCore
@testable import PlainpostUI

/// The date headers both mail lists show (`MailListDateGrouping`).
final class MailListDateGroupsTests: XCTestCase {
    private var calendar: Calendar = {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: "Europe/Zurich")!
        calendar.locale = Locale(identifier: "en_US_POSIX")
        // Weeks start on Monday.
        calendar.firstWeekday = 2
        return calendar
    }()

    private let locale = Locale(identifier: "en_US_POSIX")

    /// Thursday 2026-11-05, 15:00 in Zurich.
    private var now: Date { date(2026, 11, 5, 15) }

    private func date(_ year: Int, _ month: Int, _ day: Int, _ hour: Int = 12) -> Date {
        calendar.date(from: DateComponents(year: year, month: month, day: day, hour: hour))!
    }

    private func row(_ id: String, _ sentAt: Date?, reminderAt: Date? = nil) -> MessageRowModel {
        MessageRowModel(
            id: id, sender: "a@example.com", subject: id, preview: "", category: .personal, categoryLabel: "Personal",
            isUnread: false, isPinned: false,
            dateLabel: MailTimestampFormatter.inboxLabel(for: sentAt, now: now, calendar: calendar, locale: dayMonthLocale),
            sentAt: sentAt, actions: []
        )
    }

    /// A locale that writes "4 Nov" and "18:44", as the reviewer's Mac does.
    private let dayMonthLocale = Locale(identifier: "en_GB")

    private func group(_ date: Date) -> MailListDateGroup {
        MailListDateGroup.of(date, now: now, calendar: calendar)
    }

    func testEachDateFallsInItsGroup() {
        XCTAssertEqual(group(date(2026, 11, 5, 0)), .today)
        XCTAssertEqual(group(date(2026, 11, 5, 23)), .today, "later today (a clock ahead) is still today")
        XCTAssertEqual(group(date(2026, 11, 7)), .today, "a date after today counts as today")
        XCTAssertEqual(group(date(2026, 11, 4, 23)), .yesterday)
        XCTAssertEqual(group(date(2026, 11, 4, 0)), .yesterday)
        XCTAssertEqual(group(date(2026, 11, 3)), .thisWeek, "Tuesday, in the week that started Monday")
        XCTAssertEqual(group(date(2026, 11, 2, 0)), .thisWeek, "the week's first day")
        XCTAssertEqual(group(date(2026, 11, 1)), .earlierThisMonth, "the Sunday before the week")
        XCTAssertEqual(group(date(2026, 10, 31)), .month(year: 2026, month: 10))
        XCTAssertEqual(group(date(2025, 12, 24)), .month(year: 2025, month: 12))
    }

    func testAWeekStartedLastMonthKeepsItsDaysInThisWeek() {
        // Tuesday 2026-12-01: the week started Monday 30 November.
        let tuesday = date(2026, 12, 1, 9)
        XCTAssertEqual(MailListDateGroup.of(date(2026, 11, 30), now: tuesday, calendar: calendar), .yesterday)
        XCTAssertEqual(MailListDateGroup.of(date(2026, 11, 29), now: tuesday, calendar: calendar), .month(year: 2026, month: 11))
    }

    func testTitlesNameTheYearOnlyForAnotherYear() {
        XCTAssertEqual(MailListDateGroup.today.title(now: now, calendar: calendar, locale: locale), "Today")
        XCTAssertEqual(MailListDateGroup.yesterday.title(now: now, calendar: calendar, locale: locale), "Yesterday")
        XCTAssertEqual(MailListDateGroup.thisWeek.title(now: now, calendar: calendar, locale: locale), "This week")
        XCTAssertEqual(MailListDateGroup.earlierThisMonth.title(now: now, calendar: calendar, locale: locale), "Earlier this month")
        XCTAssertEqual(MailListDateGroup.month(year: 2026, month: 10).title(now: now, calendar: calendar, locale: locale), "October")
        XCTAssertEqual(MailListDateGroup.month(year: 2025, month: 12).title(now: now, calendar: calendar, locale: locale), "December 2025")
    }

    func testRowsSplitWhereTheGroupChangesInListOrder() {
        let rows = [
            row("a", date(2026, 11, 5, 10)), row("b", date(2026, 11, 5, 8)),
            row("c", date(2026, 11, 4)),
            row("d", date(2026, 11, 3)),
            row("e", date(2026, 11, 1)),
            row("f", date(2026, 10, 20)), row("g", date(2026, 10, 2)),
            row("h", date(2025, 12, 24)),
        ]
        let sections = MailListDateGrouping.sections(rows, now: now, calendar: calendar, locale: locale)
        XCTAssertEqual(sections.map(\.title), ["Today", "Yesterday", "This week", "Earlier this month", "October", "December 2025"])
        XCTAssertEqual(sections.map { $0.rows.map(\.id) }, [["a", "b"], ["c"], ["d"], ["e"], ["f", "g"], ["h"]])
        XCTAssertEqual(Set(sections.map(\.id)).count, sections.count, "each header has its own id")
    }

    func testARowOutOfDateOrderStaysInTheGroupItFollows() {
        // A pinned row from last month leads, then today's mail: no second "Today" further down,
        // and no "October" header over today's rows.
        let rows = [row("today", date(2026, 11, 5)), row("old", date(2026, 10, 1)), row("newer", date(2026, 11, 5))]
        let sections = MailListDateGrouping.sections(rows, now: now, calendar: calendar, locale: locale)
        XCTAssertEqual(sections.map(\.title), ["Today", "October"])
        XCTAssertEqual(sections.map { $0.rows.map(\.id) }, [["today"], ["old", "newer"]])
    }

    func testAReturnedReminderIsGroupedByWhenItCameBack() {
        let reminded = MessageRowModel(message: MailboxListMessage(
            id: MessageID("reminded"), threadID: nil, from: EmailAddress("a@x.test"), subject: "S", preview: "",
            smartCategory: .personal, sentAt: date(2026, 9, 1), returnedReminderAt: date(2026, 11, 5, 9)
        ))
        XCTAssertTrue(reminded.isReturnedReminder)
        let rows = [reminded, row("today", date(2026, 11, 5, 8)), row("yesterday", date(2026, 11, 4))]
        let sections = MailListDateGrouping.sections(rows, now: now, calendar: calendar, locale: locale)
        XCTAssertEqual(sections.map(\.title), ["Today", "Yesterday"])
        XCTAssertEqual(sections.first?.rows.map(\.id), ["reminded", "today"])
    }

    func testUndatedRowsJoinTheGroupAroundThem() {
        let rows = [row("undated-first", nil), row("today", date(2026, 11, 5)), row("undated", nil), row("october", date(2026, 10, 3))]
        let sections = MailListDateGrouping.sections(rows, now: now, calendar: calendar, locale: locale)
        XCTAssertEqual(sections.map(\.title), ["Today", "October"])
        XCTAssertEqual(sections.map { $0.rows.map(\.id) }, [["undated-first", "today", "undated"], ["october"]])

        let onlyUndated = MailListDateGrouping.sections([row("x", nil)], now: now, calendar: calendar, locale: locale)
        XCTAssertEqual(onlyUndated.map(\.title), [nil], "rows with no date at all show without a header")
        XCTAssertTrue(MailListDateGrouping.sections([], now: now, calendar: calendar, locale: locale).isEmpty)
    }

    func testTodayAndYesterdayRowsShowTheTimeOlderRowsTheDay() {
        let rows = [
            row("today", date(2026, 11, 5, 9).addingTimeInterval(44 * 60)),
            row("yesterday", date(2026, 11, 4, 18).addingTimeInterval(44 * 60)),
            row("week", date(2026, 11, 3)),
            row("october", date(2026, 10, 20)),
            row("lastYear", date(2025, 12, 24)),
        ]
        let sections = MailListDateGrouping.sections(rows, now: now, calendar: calendar, locale: dayMonthLocale)
        XCTAssertEqual(sections.map(\.title), ["Today", "Yesterday", "This week", "October", "December 2025"])
        XCTAssertEqual(sections.flatMap { $0.rows.map(\.dateLabel) }, ["09:44", "18:44", "3 Nov", "20 Oct", "24 Dec 2025"],
                       "the header names Today's and Yesterday's day, so their rows show the time")
    }

    func testAReturnedReminderUnderTodayShowsWhenItCameBackNeverYesterday() {
        // Sent yesterday at 18:00, came back today at 09:00: it leads Today with "09:00".
        let reminded = MessageRowModel(message: MailboxListMessage(
            id: MessageID("reminded"), threadID: nil, from: EmailAddress("a@x.test"), subject: "S", preview: "",
            smartCategory: .personal, sentAt: date(2026, 11, 4, 18), returnedReminderAt: date(2026, 11, 5, 9)
        ))
        XCTAssertEqual(MailListDateGrouping.dateLabel(for: reminded, in: .today, now: now, calendar: calendar,
                                                      locale: dayMonthLocale), "09:00")
        let sections = MailListDateGrouping.sections([reminded, row("today", date(2026, 11, 5, 8))], now: now,
                                                     calendar: calendar, locale: dayMonthLocale)
        XCTAssertEqual(sections.map(\.title), ["Today"])
        XCTAssertEqual(sections.first?.rows.map(\.dateLabel), ["09:00", "08:00"])

        // One that came back yesterday, still unseen, under Yesterday: the time it came back.
        let older = MessageRowModel(message: MailboxListMessage(
            id: MessageID("older"), threadID: nil, from: EmailAddress("a@x.test"), subject: "S", preview: "",
            smartCategory: .personal, sentAt: date(2026, 9, 1), returnedReminderAt: date(2026, 11, 4, 7)
        ))
        XCTAssertEqual(MailListDateGrouping.dateLabel(for: older, in: .yesterday, now: now, calendar: calendar,
                                                      locale: dayMonthLocale), "07:00")
        // Under an older header it names the day it came back, not the day it was sent.
        let lastWeek = MessageRowModel(message: MailboxListMessage(
            id: MessageID("lastWeek"), threadID: nil, from: EmailAddress("a@x.test"), subject: "S", preview: "",
            smartCategory: .personal, sentAt: date(2026, 9, 1), returnedReminderAt: date(2026, 11, 3, 7)
        ))
        XCTAssertEqual(MailListDateGrouping.dateLabel(for: lastWeek, in: .thisWeek, now: now, calendar: calendar,
                                                      locale: dayMonthLocale), "3 Nov")
    }

    func testARowUnderAHeaderThatIsntItsDayKeepsItsDay() {
        // A pinned row sent yesterday that sits under Today, out of date order.
        let pinned = row("pinned", date(2026, 11, 4, 18))
        let label = MailListDateGrouping.dateLabel(for: pinned, in: .today, now: now, calendar: calendar, locale: dayMonthLocale)
        XCTAssertEqual(label, "Yesterday", "sent yesterday: not a time that reads as today's")
        XCTAssertEqual(MailListDateGrouping.dateLabel(for: row("x", date(2026, 11, 5, 8)), in: nil, now: now,
                                                      calendar: calendar, locale: dayMonthLocale), "08:00",
                       "no header: the row's own label, already a time for today")
        XCTAssertEqual(MailListDateGrouping.dateLabel(for: row("y", date(2026, 11, 4, 8)), in: nil, now: now,
                                                      calendar: calendar, locale: dayMonthLocale), "Yesterday",
                       "no header to name the day: the row names it")
    }

    /// A returned reminder's row says when it came back, by the row's date rules; its mark is a
    /// labelled bell chip, never a second clock beside the Remind Me action's.
    func testReminderMarkSaysWhenTheReminderCameBack() {
        XCTAssertNil(MailRowReminder.label(returnedAt: nil, now: now, calendar: calendar, locale: dayMonthLocale))
        XCTAssertEqual(MailRowReminder.label(returnedAt: date(2026, 11, 5, 9), now: now, calendar: calendar,
                                             locale: dayMonthLocale), "09:00")
        XCTAssertEqual(MailRowReminder.label(returnedAt: date(2026, 11, 4, 9), now: now, calendar: calendar,
                                             locale: dayMonthLocale), "Yesterday")
        XCTAssertEqual(MailRowReminder.accessibilityLabel("09:00"), "Reminder, 09:00")
        XCTAssertEqual(MailRowReminder.title, "Reminder")
        XCTAssertEqual(MailRowReminder.systemImage, "bell")
        XCTAssertNotEqual(MailRowReminder.systemImage,
                          MailboxRowHoverActionBar.systemImage(.snooze, isStarred: false),
                          "the mark's glyph is not the Remind Me action's")
    }
}
