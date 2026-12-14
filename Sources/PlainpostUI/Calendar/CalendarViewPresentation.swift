import Foundation
import PlainpostCalendarPresentation
import PlainpostNodeTransport
import SwiftUI

/// The calendar's views, on both apps. The choice is remembered per device; each app opens on its own default the
/// first time.
enum CalendarViewMode: String, CaseIterable, Identifiable, Sendable {
    case day, threeDay, week, month, agenda

    /// What each app opens on the first time: a phone the days ahead, a window the week.
    static let iPhoneStandard = CalendarViewMode.agenda
    static let macStandard = CalendarViewMode.week
    #if os(iOS)
    static let storageKey = "Plainpost.iphone.calendarMode"
    static let standard = iPhoneStandard
    #else
    static let storageKey = "Plainpost.mac.calendarMode"
    static let standard = macStandard
    #endif

    var id: String { rawValue }
    var title: String {
        switch self {
        case .day: "Day"
        case .threeDay: "3 Days"
        case .week: "Week"
        case .month: "Month"
        case .agenda: "Agenda"
        }
    }
    var systemImage: String {
        switch self {
        case .day: "calendar.day.timeline.left"
        case .threeDay: "rectangle.split.3x1"
        case .week: "calendar"
        case .month: "square.grid.3x3"
        case .agenda: "list.bullet"
        }
    }
    /// The Mac's single key for it, in the calendar.
    var key: String {
        switch self {
        case .day: "d"
        case .threeDay: "3"
        case .week: "w"
        case .month: "m"
        case .agenda: "a"
        }
    }
    /// What it reads: Day and Week a week, 3 Days its days, Month its weeks, Agenda its days.
    var range: CalendarLoadRange {
        switch self {
        case .day, .week: .week
        case .threeDay: .threeDay
        case .month: .month
        case .agenda: .agenda
        }
    }
    /// What ‹ and › (and a swipe) step by. The agenda scrolls instead.
    var step: CalendarRangeStep? {
        switch self {
        case .day: .day
        case .threeDay: .threeDay
        case .week: .week
        case .month: .month
        case .agenda: nil
        }
    }
    /// An hour grid: Day, 3 Days and Week.
    var showsHours: Bool { self == .day || self == .threeDay || self == .week }

    static func stored(in defaults: UserDefaults) -> CalendarViewMode {
        defaults.string(forKey: storageKey).flatMap(CalendarViewMode.init(rawValue:)) ?? standard
    }
}

extension CalendarViewMode {
    /// Whether the view shows today: the day itself for Day, the agenda's first page and the other views' range.
    /// Today is the way back when it doesn't.
    static func showsToday(_ mode: CalendarViewMode, selected: Date, interval: DateInterval?, now: Date, calendar: Calendar) -> Bool {
        switch mode {
        case .day: return calendar.isDate(selected, inSameDayAs: now)
        case .month: return calendar.isDate(selected, equalTo: now, toGranularity: .month)
        default: return interval?.contains(now) ?? false
        }
    }
}

/// ‹ and ›, and a swipe: a day, three days, a week or a month.
enum CalendarRangeStep: Sendable {
    case day, threeDay, week, month

    /// The date `offset` steps from `date`. A month lands on today when today is in it, else on its first day, so
    /// stepping through short months never drifts the day (31 › 28 › 28).
    func date(_ date: Date, by offset: Int, calendar: Calendar, now: Date? = nil) -> Date? {
        if self == .month {
            guard let month = calendar.dateInterval(of: .month, for: date),
                  let target = calendar.date(byAdding: .month, value: offset, to: month.start) else { return nil }
            if let now, calendar.isDate(now, equalTo: target, toGranularity: .month) { return now }
            return target
        }
        return switch self {
        case .day: calendar.date(byAdding: .day, value: offset, to: date)
        case .threeDay: calendar.date(byAdding: .day, value: 3 * offset, to: date)
        case .week: calendar.date(byAdding: .weekOfYear, value: offset, to: date)
        case .month: calendar.date(byAdding: .month, value: offset, to: date)
        }
    }
    var previousTitle: String {
        switch self {
        case .day: "Previous day"
        case .threeDay: "Previous 3 days"
        case .week: "Previous week"
        case .month: "Previous month"
        }
    }
    var nextTitle: String {
        switch self {
        case .day: "Next day"
        case .threeDay: "Next 3 days"
        case .week: "Next week"
        case .month: "Next month"
        }
    }
}

/// The calendar's words for dates and events, in the calendar's zone.
enum CalendarText {
    /// A grid's hour label, in the user's 12- or 24-hour clock: "9:00 AM" or "09:00"; compact
    /// (a narrow gutter): "9 AM" or "09". Every grid (Day, Week, both apps) reads it.
    static func hour(_ hour: Int, calendar: Calendar, compact: Bool = false, locale: Locale = .autoupdatingCurrent) -> String {
        var fixed = calendar
        fixed.timeZone = TimeZone(identifier: "UTC") ?? calendar.timeZone
        // A day with every hour in it (no DST change) stands in for any.
        let date = fixed.date(from: DateComponents(year: 2001, month: 1, day: 1, hour: hour)) ?? Date(timeIntervalSinceReferenceDate: Double(hour) * 3_600)
        var style = compact
            ? Date.FormatStyle(date: .omitted, time: .omitted).hour(.defaultDigits(amPM: .abbreviated))
            : Date.FormatStyle(date: .omitted, time: .shortened)
        style.timeZone = fixed.timeZone
        style.locale = locale
        return date.formatted(style)
    }

    static func time(_ date: Date, calendar: Calendar) -> String {
        var style = Date.FormatStyle(date: .omitted, time: .shortened)
        style.timeZone = calendar.timeZone
        return date.formatted(style)
    }

    /// A window's event block's second line: when it runs, "09:00 – 10:30", in the user's clock.
    static func timeRange(start: Date, end: Date, calendar: Calendar) -> String {
        time(start, calendar: calendar) + " – " + time(end, calendar: calendar)
    }

    /// The gutter chip that points to now while it's scrolled out of view: "↑ 01:47" when now
    /// lies above the hours on screen, "↓ 01:47" below.
    static func nowChipLabel(direction: CalendarNowDirection, now: Date, calendar: Calendar) -> String {
        (direction == .above ? "↑ " : "↓ ") + time(now, calendar: calendar)
    }

    static func weekday(_ date: Date, calendar: Calendar, wide: Bool = false) -> String {
        var style = Date.FormatStyle(date: .omitted, time: .omitted)
        style.timeZone = calendar.timeZone
        return date.formatted(wide ? style.weekday(.wide) : style.weekday(.narrow))
    }

    /// "Mon": a column wide enough for it.
    static func shortWeekday(_ date: Date, calendar: Calendar) -> String {
        var style = Date.FormatStyle(date: .omitted, time: .omitted).weekday(.abbreviated)
        style.timeZone = calendar.timeZone
        return date.formatted(style)
    }

    static func dayNumber(_ date: Date, calendar: Calendar) -> String {
        var style = Date.FormatStyle(date: .omitted, time: .omitted).day()
        style.timeZone = calendar.timeZone
        return date.formatted(style)
    }

    /// "Thursday, November 5".
    static func day(_ date: Date, calendar: Calendar) -> String {
        var style = Date.FormatStyle(date: .omitted, time: .omitted).weekday(.wide).month(.wide).day()
        style.timeZone = calendar.timeZone
        return date.formatted(style)
    }

    /// The header's title: "November 2026".
    static func month(_ date: Date, calendar: Calendar) -> String {
        var style = Date.FormatStyle(date: .omitted, time: .omitted).month(.wide).year()
        style.timeZone = calendar.timeZone
        return date.formatted(style)
    }

    /// The iPhone's title: "November" this year, "November 2027" in another.
    static func monthTitle(_ date: Date, now: Date, calendar: Calendar) -> String {
        guard calendar.isDate(date, equalTo: now, toGranularity: .year) else { return month(date, calendar: calendar) }
        var style = Date.FormatStyle(date: .omitted, time: .omitted).month(.wide)
        style.timeZone = calendar.timeZone
        return date.formatted(style)
    }

    /// "Nov 2 – Nov 8".
    static func range(_ start: Date, _ end: Date, calendar: Calendar) -> String {
        var style = Date.FormatStyle(date: .omitted, time: .omitted).month(.abbreviated).day()
        style.timeZone = calendar.timeZone
        return start.formatted(style) + " – " + end.formatted(style)
    }

    /// What the range row says: the day, the three days' or the week's first and last, or the month.
    static func rangeLabel(_ step: CalendarRangeStep, selected: Date, calendar: Calendar) -> String {
        switch step {
        case .day: return day(selected, calendar: calendar)
        case .threeDay:
            let first = calendar.startOfDay(for: selected)
            guard let last = calendar.date(byAdding: .day, value: 2, to: first) else { return "" }
            return range(first, last, calendar: calendar)
        case .week:
            guard let interval = CalendarWeekLayout.interval(containing: selected, calendar: calendar),
                  let last = calendar.date(byAdding: .day, value: 6, to: interval.start) else { return "" }
            return range(interval.start, last, calendar: calendar)
        case .month: return month(selected, calendar: calendar)
        }
    }

    /// An agenda day's header: today and tomorrow say so.
    static func agendaHeader(_ day: Date, now: Date, calendar: Calendar) -> String {
        let name = self.day(day, calendar: calendar)
        if calendar.isDate(day, inSameDayAs: now) { return "Today · " + name }
        if let tomorrow = calendar.date(byAdding: .day, value: 1, to: now), calendar.isDate(day, inSameDayAs: tomorrow) { return "Tomorrow · " + name }
        return name
    }

    /// An event's name, never blank.
    static func title(_ event: NodeCalendarEvent) -> String {
        event.title.isEmpty ? "Untitled event" : event.title
    }
}

/// How the grids and the agenda draw one event.
struct CalendarEventLook {
    let title: String
    let calendarName: String
    let tint: Color
    /// What the block's fill is a tint of: on white a brighter, more saturated take on `tint`.
    let fill: Color
    let isUnanswered: Bool
    /// The address of the account the calendar is in; empty when unknown.
    let account: String

    @MainActor init(event: NodeCalendarEvent, model: CalendarWeekViewModel) {
        let collection = model.connections.flatMap(\.calendars).first { $0.id == event.calendarID }
        account = model.connections.first { $0.id == event.connectionID }?.attendeeAddress ?? ""
        title = CalendarText.title(event)
        calendarName = collection?.name ?? "Calendar"
        tint = CalendarEventColor.color(collection?.color)
        fill = CalendarEventColor.fillColor(collection?.color)
        isUnanswered = event.response == .needsAction
    }

    /// A block's fill: fainter for an invitation not answered yet.
    static func fillOpacity(isUnanswered: Bool) -> Double { isUnanswered ? 0.09 : 0.17 }
    /// A barred block (`.bar`, every window grid and the iPhone's Day): its calendar's colour at
    /// 28% in the dark (22% of the fill hue on white) under a solid full-colour 3 pt bar, half
    /// that for an invitation not answered yet. Laid on the work area, so the block is opaque:
    /// the now line and the today tint run under it, never through its title.
    static func barFillOpacity(isUnanswered: Bool, dark: Bool = true) -> Double {
        let full = dark ? 0.28 : 0.22
        return isUnanswered ? full / 2 : full
    }
    /// An all-day pill (`.pill`): in the dark the timed blocks' own fill (r11 panel: a stronger
    /// 40% read lighter and louder than every block under it); on white a step stronger, so the
    /// lane reads as banners over the hours.
    static func pillFillOpacity(isUnanswered: Bool, dark: Bool = true) -> Double {
        let full = dark ? barFillOpacity(isUnanswered: false, dark: true) : 0.28
        return isUnanswered ? full / 2 : full
    }
    static let strokeOpacity = 0.55
    /// An unanswered invitation's outline is dashed.
    static func strokeDash(isUnanswered: Bool) -> [CGFloat] { isUnanswered ? [3, 2] : [] }
}

/// The shapes an event block takes.
enum CalendarEventBlockKind {
    /// A phone's narrow week column: a faint fill and an outline.
    case outline
    /// A timed block: a tinted fill and a 3 pt leading bar.
    case bar
    /// An all-day banner: a stronger fill, no bar.
    case pill
}

extension View {
    /// An event block's fill and outline, the same in every grid (Day, Week, both apps). `bar`:
    /// a tinted fill and a 3 pt leading bar in the tint, with an edge only for an unanswered
    /// invitation, dashed. `pill`: the all-day lane's filled banner.
    func calendarEventBlockStyle(tint: Color, isUnanswered: Bool, cornerRadius: CGFloat, bar: Bool = false) -> some View {
        modifier(CalendarEventBlockStyle(tint: tint, fill: tint, isUnanswered: isUnanswered, cornerRadius: cornerRadius, kind: bar ? .bar : .outline))
    }

    func calendarEventBlockStyle(tint: Color, fill: Color? = nil, isUnanswered: Bool, cornerRadius: CGFloat, kind: CalendarEventBlockKind) -> some View {
        modifier(CalendarEventBlockStyle(tint: tint, fill: fill ?? tint, isUnanswered: isUnanswered, cornerRadius: cornerRadius, kind: kind))
    }
}

private struct CalendarEventBlockStyle: ViewModifier {
    let tint: Color
    let fill: Color
    let isUnanswered: Bool
    let cornerRadius: CGFloat
    let kind: CalendarEventBlockKind
    @Environment(\.colorScheme) private var colorScheme

    @ViewBuilder
    func body(content: Content) -> some View {
        let dark = colorScheme == .dark
        let shape = RoundedRectangle(cornerRadius: cornerRadius, style: .continuous)
        switch kind {
        case .bar, .pill:
            let opacity = kind == .bar
                ? CalendarEventLook.barFillOpacity(isUnanswered: isUnanswered, dark: dark)
                : CalendarEventLook.pillFillOpacity(isUnanswered: isUnanswered, dark: dark)
            content
                .background(fill.opacity(opacity))
                // Opaque: what is drawn under the block (the now line, the today tint) stays under it.
                .background(PlainpostTokens.Palette.canvas)
                .overlay(alignment: .leading) { if kind == .bar { Rectangle().fill(tint).frame(width: 3) } }
                .clipShape(shape)
                .overlay {
                    if isUnanswered {
                        shape.strokeBorder(tint.opacity(0.7), style: StrokeStyle(lineWidth: 1, dash: CalendarEventLook.strokeDash(isUnanswered: true)))
                    }
                }
        case .outline:
            content
                .background(tint.opacity(CalendarEventLook.fillOpacity(isUnanswered: isUnanswered)), in: RoundedRectangle(cornerRadius: cornerRadius))
                .overlay(RoundedRectangle(cornerRadius: cornerRadius).stroke(
                    tint.opacity(CalendarEventLook.strokeOpacity),
                    style: StrokeStyle(lineWidth: 1, dash: CalendarEventLook.strokeDash(isUnanswered: isUnanswered))
                ))
        }
    }
}

enum CalendarWeekDays {
    /// The days the hour grid shows: the week's (Day's strip, Week), or the three days'.
    @MainActor static func days(of model: CalendarWeekViewModel) -> [Date] {
        model.interval(for: model.range == .threeDay ? .threeDay : .week, around: model.selectedDate)
            .map { CalendarWeekLayout.days(from: $0.start, count: CalendarWeekLayout.dayCount($0, calendar: model.calendar), calendar: model.calendar) } ?? []
    }
}

/// An event's title in a week block, on both apps: wrapped between words, never inside one. Full
/// (a window's columns): as many words to a line as fit, a word wider than the block ending in "…"
/// at its edge. Compact (a phone's narrow columns): a word to a line, clipped by the column.
struct CalendarEventTitle: View {
    let title: String
    let font: Font
    /// At most this many lines; nil, as many as the height takes.
    var maxLines: Int?
    var compact = false

    var body: some View {
        Group {
            if compact {
                // The block clips it, at its own edge.
                Text(Self.compactLines(title))
                    .font(font)
                    .fixedSize(horizontal: true, vertical: false)
                    .lineLimit(maxLines)
                    .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
            } else {
                CalendarWordLines(maxLines: maxLines) {
                    ForEach(Array(Self.words(title).enumerated()), id: \.offset) { _, word in
                        Text(word).font(font).lineLimit(1)
                    }
                }
                .frame(maxWidth: .infinity, alignment: .topLeading)
                .clipped()
            }
        }
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(title)
    }

    /// The words a title breaks into: lines break only between them.
    nonisolated static func words(_ title: String) -> [String] {
        title.split(whereSeparator: \.isWhitespace).map(String.init)
    }

    /// The compact title: a word to a line.
    nonisolated static func compactLines(_ title: String) -> String {
        words(title).joined(separator: "\n")
    }

    /// The full title's lines, as indices into `words`, for words of these widths in a block this
    /// wide: a word goes on the line before when it fits after a space, else starts the next.
    nonisolated static func lineBreaks(widths: [CGFloat], available: CGFloat, spacing: CGFloat) -> [[Int]] {
        var lines: [[Int]] = []
        var current: [Int] = []
        var width: CGFloat = 0
        for (index, word) in widths.enumerated() {
            if !current.isEmpty, width + spacing + word > available {
                lines.append(current)
                current = []
            }
            width = current.isEmpty ? word : width + spacing + word
            current.append(index)
        }
        if !current.isEmpty { lines.append(current) }
        return lines
    }
}

/// Lays words out as lines: each word at its own width, the next on a new line when it doesn't
/// fit. A height proposal shorter than the lines leaves out the lines that don't fit whole.
struct CalendarWordLines: Layout {
    var maxLines: Int?
    var spacing: CGFloat = 3

    func sizeThatFits(proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) -> CGSize {
        let lines = shown(lines(width: proposal.width ?? .infinity, subviews: subviews), height: proposal.height)
        let width = lines.map(\.width).max() ?? 0
        let height = lines.reduce(0) { $0 + $1.height }
        return CGSize(width: min(width, proposal.width ?? width), height: height)
    }

    func placeSubviews(in bounds: CGRect, proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) {
        let all = lines(width: bounds.width, subviews: subviews)
        let visible = shown(all, height: bounds.height)
        var y = bounds.minY
        for (number, line) in all.enumerated() {
            var x = bounds.minX
            for index in line.indices {
                let size = subviews[index].sizeThatFits(.unspecified)
                if number < visible.count {
                    // A word wider than the block ends in "…" at its edge: nothing spills out.
                    let width = min(size.width, max(bounds.maxX - x, 0))
                    subviews[index].place(at: CGPoint(x: x, y: y), proposal: ProposedViewSize(width: width, height: size.height))
                } else {
                    // A line that doesn't fit whole isn't drawn.
                    subviews[index].place(at: bounds.origin, proposal: .zero)
                }
                x += size.width + spacing
            }
            y += line.height
        }
    }

    /// The whole lines that fit a height: always the first.
    private func shown(_ lines: [Line], height: CGFloat?) -> [Line] {
        let height = height ?? .infinity
        var total: CGFloat = 0
        var result: [Line] = []
        for line in lines {
            if !result.isEmpty, total + line.height > height || result.count == maxLines { break }
            total += line.height
            result.append(line)
        }
        return result
    }

    private struct Line { var indices: [Int] = []; var width: CGFloat = 0; var height: CGFloat = 0 }

    private func lines(width: CGFloat, subviews: Subviews) -> [Line] {
        let sizes = subviews.map { $0.sizeThatFits(.unspecified) }
        return CalendarEventTitle.lineBreaks(widths: sizes.map(\.width), available: width, spacing: spacing).map { indices in
            Line(
                indices: indices,
                width: indices.map { sizes[$0].width }.reduce(0, +) + spacing * CGFloat(max(indices.count - 1, 0)),
                height: indices.map { sizes[$0].height }.max() ?? 0
            )
        }
    }
}
