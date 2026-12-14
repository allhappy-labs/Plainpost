import Foundation

/// How old a conversation in a mail list is, for the list's date headers: Today, Yesterday,
/// This week, Earlier this month, then one group per month ("October", "October 2025").
enum MailListDateGroup: Hashable, Sendable {
    case today
    case yesterday
    case thisWeek
    case earlierThisMonth
    /// A month before this one; `year` and `month` as the calendar counts them.
    case month(year: Int, month: Int)

    /// The group `date` falls in, seen from `now`. A date after today (a clock running ahead)
    /// counts as today.
    static func of(_ date: Date, now: Date, calendar: Calendar) -> Self {
        let startOfToday = calendar.startOfDay(for: now)
        if date >= startOfToday { return .today }
        if let startOfYesterday = calendar.date(byAdding: .day, value: -1, to: startOfToday), date >= startOfYesterday {
            return .yesterday
        }
        if let week = calendar.dateInterval(of: .weekOfYear, for: now), date >= week.start { return .thisWeek }
        if let month = calendar.dateInterval(of: .month, for: now), date >= month.start { return .earlierThisMonth }
        let parts = calendar.dateComponents([.year, .month], from: date)
        return .month(year: parts.year ?? 0, month: parts.month ?? 0)
    }

    /// Newer groups first: a list that runs newest first goes up this order.
    var age: Int {
        switch self {
        case .today: 0
        case .yesterday: 1
        case .thisWeek: 2
        case .earlierThisMonth: 3
        case let .month(year, month): 4 + max(0, (9_999 - year) * 12 + (12 - month))
        }
    }

    /// The header's text: a month names its year only when it isn't this year's.
    func title(now: Date, calendar: Calendar, locale: Locale) -> String {
        switch self {
        case .today: "Today"
        case .yesterday: "Yesterday"
        case .thisWeek: "This week"
        case .earlierThisMonth: "Earlier this month"
        case let .month(year, month):
            Self.monthTitle(year: year, month: month, showsYear: year != calendar.component(.year, from: now),
                            calendar: calendar, locale: locale)
        }
    }

    /// A stable id for the group's header row.
    var id: String {
        switch self {
        case .today: "today"
        case .yesterday: "yesterday"
        case .thisWeek: "this-week"
        case .earlierThisMonth: "earlier-this-month"
        case let .month(year, month): "month-\(year)-\(month)"
        }
    }

    private static func monthTitle(year: Int, month: Int, showsYear: Bool, calendar: Calendar, locale: Locale) -> String {
        var localized = calendar
        localized.locale = locale
        let symbols = localized.standaloneMonthSymbols
        let name = symbols.indices.contains(month - 1) ? symbols[month - 1] : "\(month)"
        return showsYear ? "\(name) \(year)" : name
    }
}

/// One run of a mail list's rows under a date header. `title` is nil for rows that come
/// before any dated row (no date to name them by).
struct MailListDateSection: Identifiable, Equatable {
    let id: String
    let title: String?
    /// The rows, each dated for its header (`MailListDateGrouping.dateLabel`).
    let rows: [MessageRowModel]
}

/// Splits a mail list, newest first, into date sections. Shared by the Mac list and the iPhone
/// list, so both group the same way.
enum MailListDateGrouping {
    /// The date a row is grouped by: when its reminder came back (those rows lead the list),
    /// else when it was sent.
    static func date(of row: MessageRowModel) -> Date? {
        row.returnedReminderAt ?? row.sentAt
    }

    /// A row's trailing date under `group`'s header: the time ("18:44") where the header names
    /// the row's day already (Today, Yesterday), so the column doesn't say "Yesterday" eight
    /// times; else its day as the row has it ("4 Nov", "4 Nov 2025"). A returned reminder is
    /// dated by when it came back, the date it's grouped by: one sent yesterday that came back
    /// at 01:47 shows "01:47" under Today, never "Yesterday" under Today. A row whose date isn't
    /// the header's day (a pinned row out of date order) keeps its own day.
    static func dateLabel(
        for row: MessageRowModel, in group: MailListDateGroup?, now: Date, calendar: Calendar, locale: Locale
    ) -> String {
        guard let group, let date = date(of: row) else { return row.dateLabel }
        if group == .today || group == .yesterday, MailListDateGroup.of(date, now: now, calendar: calendar) == group {
            return MailTimestampFormatter.timeLabel(for: date, calendar: calendar, locale: locale)
        }
        if let returnedAt = row.returnedReminderAt {
            return MailTimestampFormatter.inboxLabel(for: returnedAt, now: now, calendar: calendar, locale: locale)
        }
        return row.dateLabel
    }

    /// The rows in their order, cut where the group changes. A list's order is kept as it is:
    /// a row newer than the group it follows (a pinned or reminded row out of date order)
    /// stays in that group rather than opening a second header of a group shown above, and a
    /// row without a date stays in the group before it.
    static func sections(
        _ rows: [MessageRowModel], now: Date, calendar: Calendar, locale: Locale
    ) -> [MailListDateSection] {
        var sections: [MailListDateSection] = []
        var current: (group: MailListDateGroup?, rows: [MessageRowModel]) = (nil, [])

        func close() {
            guard !current.rows.isEmpty else { return }
            let id = current.group.map { "date-group-\($0.id)" } ?? "date-group-undated"
            let group = current.group
            let rows = current.rows.map { row in
                var dated = row
                dated.dateLabel = dateLabel(for: row, in: group, now: now, calendar: calendar, locale: locale)
                return dated
            }
            sections.append(MailListDateSection(
                id: id, title: group?.title(now: now, calendar: calendar, locale: locale), rows: rows
            ))
        }

        for row in rows {
            guard let date = date(of: row) else {
                current.rows.append(row)
                continue
            }
            let group = MailListDateGroup.of(date, now: now, calendar: calendar)
            if let open = current.group, group.age <= open.age {
                current.rows.append(row)
            } else if current.group == nil, !current.rows.isEmpty {
                // Undated rows at the top take the first dated row's group.
                current.group = group
                current.rows.append(row)
            } else {
                close()
                current = (group, [row])
            }
        }
        close()
        return sections
    }
}
