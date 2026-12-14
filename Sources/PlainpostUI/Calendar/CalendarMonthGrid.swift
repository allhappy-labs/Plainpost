import PlainpostCalendarPresentation
import PlainpostNodeTransport
import SwiftUI

/// A month as weeks of days, on both apps: each week a row, its all-day and multi-day events as bars across their
/// days, its timed ones a line each under them, and "N more" where a day has more than its row fits. The rows share
/// the height. On the iPhone a day is one button that opens it in the Day view, and a swipe changes the month. On the
/// Mac (`desktop`) the wider cells show more, with times: an event opens its popover, a day's empty space or number
/// opens the day, and ‹ › / J K change the month.
struct CalendarMonthGrid: View {
    @ObservedObject var model: CalendarWeekViewModel
    var desktop: CalendarDesktopChrome?
    /// The event whose popover is open, by the week it shows in: an event over several weeks has a bar in each.
    @State private var popoverAnchor: CalendarMonthAnchor?
    #if os(iOS)
    @Environment(\.dynamicTypeSize) private var typeSize
    /// The phone's measures follow its text, which stops at `CalendarGridTypeSize.cap`: past it, taller lanes would
    /// leave room for nothing but "N more".
    private var scale: CGFloat { CalendarGridTypeSize.scaled(1, relativeTo: .caption1, at: typeSize) }
    #else
    private let scale: CGFloat = 1
    #endif

    private var isDesktop: Bool { desktop != nil }
    private var metrics: CalendarMonthMetrics { isDesktop ? .desktop : CalendarMonthMetrics.phone.scaled(scale) }

    var body: some View {
        VStack(spacing: 0) {
            weekdays
            Rectangle().fill(PlainpostTokens.Palette.calendarLaneLine).frame(height: 1)
            #if os(iOS)
            // The months beside the one on screen stay out of VoiceOver's way: their edge weeks repeat its days.
            CalendarPager(model: model) { date, isCurrent in page(date).accessibilityHidden(!isCurrent) }
                .padding(.bottom, MobileBottomNav.reservedHeight)
            #else
            page(model.selectedDate)
            #endif
        }
        .dynamicTypeSize(...DynamicTypeSize.xxxLarge)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("calendar.month")
    }

    private var weekdays: some View {
        let calendar = model.calendar
        let days = model.interval(for: .month, around: model.selectedDate)
            .map { CalendarWeekLayout.days(from: $0.start, count: 7, calendar: calendar) } ?? []
        return HStack(spacing: 0) {
            ForEach(days, id: \.self) { day in
                Text(CalendarText.monthWeekday(day, calendar: calendar, wide: isDesktop))
                    .font(isDesktop ? PlainpostTokens.Typography.calendarWeekday : .caption.weight(.medium))
                    .foregroundStyle(PlainpostTokens.Palette.calendarDayName(isToday: false, isWeekend: false))
                    .lineLimit(1)
                    .frame(maxWidth: .infinity, alignment: isDesktop ? .trailing : .center)
                    .padding(.trailing, isDesktop ? metrics.numberInset : 0)
            }
        }
        .frame(height: isDesktop ? 28 : 24)
        .accessibilityHidden(true)
    }

    private func page(_ date: Date) -> some View {
        CalendarMonthPage(model: model, date: date, metrics: metrics, desktop: desktop, popoverAnchor: $popoverAnchor)
    }
}

/// Which bar or line an event's popover opens from.
struct CalendarMonthAnchor: Hashable {
    let eventID: String
    let week: Int
}

/// The month grid's measures: a phone's tight cells, a window's roomier ones. A week row is the day number's band,
/// then lanes of events, one under the other.
struct CalendarMonthMetrics: Equatable {
    /// The band at the top of a cell that holds the day's number.
    var numberHeight: CGFloat
    var laneHeight: CGFloat
    var laneSpacing: CGFloat
    /// Room left under the last lane.
    var bottomInset: CGFloat
    /// The width a bar gives up in all, half at each end, so bars on neighbouring days don't touch.
    var trim: CGFloat
    /// The day number's gap from its cell's trailing edge (a window's; a phone's is centred).
    var numberInset: CGFloat

    static let phone = CalendarMonthMetrics(numberHeight: 28, laneHeight: 18, laneSpacing: 2, bottomInset: 4, trim: 4, numberInset: 0)
    static let desktop = CalendarMonthMetrics(numberHeight: 28, laneHeight: 20, laneSpacing: 2, bottomInset: 6, trim: 8, numberInset: 8)

    var laneStep: CGFloat { laneHeight + laneSpacing }

    /// The phone's measures for a larger text size (`scale` from 1).
    func scaled(_ scale: CGFloat) -> CalendarMonthMetrics {
        var result = self
        result.numberHeight = (numberHeight * scale).rounded()
        result.laneHeight = (laneHeight * scale).rounded()
        return result
    }

    /// The rows share the height.
    static func rowHeight(available: CGFloat, weeks: Int) -> CGFloat {
        weeks > 0 ? max(available, 0) / CGFloat(weeks) : 0
    }

    /// The lanes a week row this tall has room for: at least one, for "N more".
    func lanes(rowHeight: CGFloat) -> Int {
        max(1, Int(((rowHeight - numberHeight - bottomInset + laneSpacing) / laneStep).rounded(.down)))
    }

    /// An event's place in its week row, with columns `column` wide: from its first day over its span, in its lane.
    func frame(dayIndex: Int, span: Int, lane: Int, column: CGFloat) -> CGRect {
        CGRect(
            x: column * CGFloat(dayIndex) + trim / 2, y: numberHeight + CGFloat(lane) * laneStep,
            width: max(column * CGFloat(max(span, 1)) - trim, 1), height: laneHeight
        )
    }
}

extension CalendarText {
    /// A month's weekday heading: "Mo" on a phone, "Mon" in a window.
    static func monthWeekday(_ date: Date, calendar: Calendar, wide: Bool) -> String {
        var style = Date.FormatStyle(date: .omitted, time: .omitted).weekday(wide ? .abbreviated : .short)
        style.timeZone = calendar.timeZone
        return date.formatted(style)
    }

    /// A month's first day in a window's cell says its month: "Oct 1".
    static func monthDayNumber(_ date: Date, calendar: Calendar) -> String {
        var style = Date.FormatStyle(date: .omitted, time: .omitted).month(.abbreviated).day()
        style.timeZone = calendar.timeZone
        return date.formatted(style)
    }
}

/// A day cell's words for VoiceOver and its identifier.
enum CalendarMonthDayText {
    /// "Monday, November 16: Stand-up, Lunch", or "…, nothing on"; today says so.
    static func label(_ day: Date, titles: [String], isToday: Bool, calendar: Calendar) -> String {
        let name = (isToday ? "Today, " : "") + CalendarText.day(day, calendar: calendar)
        return titles.isEmpty ? name + ", nothing on" : name + ": " + titles.joined(separator: ", ")
    }

    /// "calendar.month.day.2026-11-16", the day in the calendar's zone.
    static func identifier(_ day: Date, calendar: Calendar) -> String {
        let parts = calendar.dateComponents([.year, .month, .day], from: day)
        return String(format: "calendar.month.day.%04d-%02d-%02d", parts.year ?? 0, parts.month ?? 0, parts.day ?? 0)
    }

    /// Whether a day is the month's own, not one of the weeks' days before or after it (dimmed). The month's end is
    /// the next month's first, which `DateInterval.contains` counts in.
    static func isInMonth(_ day: Date, month: DateInterval?) -> Bool {
        guard let month else { return true }
        return month.start <= day && day < month.end
    }

    /// A day's events in the order the cell shows them: bars first, then the timed ones by start.
    static func items(on day: Int, in week: CalendarMonthLayout.Week) -> [CalendarMonthLayout.Item] {
        week.items.filter { $0.covers(day) }.sorted {
            ($0.isBar ? 0 : 1, $0.isBar ? $0.lane : 0, $0.startMinute, $0.lane) < ($1.isBar ? 0 : 1, $1.isBar ? $1.lane : 0, $1.startMinute, $1.lane)
        }
    }
}

/// One month's weeks: the page on screen, or one beside it as a swipe brings it in.
private struct CalendarMonthPage: View {
    @ObservedObject var model: CalendarWeekViewModel
    let date: Date
    let metrics: CalendarMonthMetrics
    let desktop: CalendarDesktopChrome?
    @Binding var popoverAnchor: CalendarMonthAnchor?

    private var calendar: Calendar { model.calendar }
    private var isDesktop: Bool { desktop != nil }

    var body: some View {
        let calendar = calendar
        let interval = model.interval(for: .month, around: date)
        let timed = interval.map { model.timedEvents(covering: $0) } ?? []
        let weeks = interval.map { CalendarMonthLayout.weeks(events: timed, interval: $0, calendar: calendar) } ?? []
        let events = Dictionary(timed.map { ($0.id, $0) }, uniquingKeysWith: { first, _ in first })
        let month = calendar.dateInterval(of: .month, for: date)
        GeometryReader { geometry in
            let column = geometry.size.width / 7
            let rowHeight = CalendarMonthMetrics.rowHeight(available: geometry.size.height, weeks: weeks.count)
            let lanes = metrics.lanes(rowHeight: rowHeight)
            let shown = weeks.map { CalendarMonthLayout.visible($0, lanes: lanes) }
            let firstAnchors = Self.firstAnchors(shown)
            VStack(spacing: 0) {
                ForEach(Array(weeks.enumerated()), id: \.element.start) { index, week in
                    row(week, index: index, shown: shown[index], lanes: lanes, events: events, month: month, column: column, firstAnchors: firstAnchors)
                        .frame(width: geometry.size.width, height: rowHeight, alignment: .topLeading)
                }
            }
        }
        .background(PlainpostTokens.Palette.canvas)
    }

    /// Each event's first bar or line on the page: a popover asked for without a click (the keyboard, Show in
    /// calendar) opens from it.
    private static func firstAnchors(_ shown: [(items: [CalendarMonthLayout.Item], more: [Int])]) -> [String: CalendarMonthAnchor] {
        var result: [String: CalendarMonthAnchor] = [:]
        for (week, visible) in shown.enumerated() {
            for item in visible.items where result[item.eventID] == nil { result[item.eventID] = CalendarMonthAnchor(eventID: item.eventID, week: week) }
        }
        return result
    }

    // MARK: A week

    @ViewBuilder
    private func row(
        _ week: CalendarMonthLayout.Week, index: Int, shown: (items: [CalendarMonthLayout.Item], more: [Int]), lanes: Int,
        events: [String: CalendarTimedEvent], month: DateInterval?, column: CGFloat, firstAnchors: [String: CalendarMonthAnchor]
    ) -> some View {
        ZStack(alignment: .topLeading) {
            HStack(spacing: 0) {
                ForEach(Array(week.days.enumerated()), id: \.element) { day, date in
                    cell(date, titles: CalendarMonthDayText.items(on: day, in: week).compactMap { events[$0.eventID].map { CalendarText.title($0.event) } },
                         inMonth: CalendarMonthDayText.isInMonth(date, month: month))
                        .frame(width: column)
                }
            }
            ForEach(shown.items, id: \.eventID) { item in
                if let event = events[item.eventID] {
                    let frame = metrics.frame(dayIndex: item.dayIndex, span: item.span, lane: item.lane, column: column)
                    itemView(item, event: event, anchor: CalendarMonthAnchor(eventID: item.eventID, week: index), firstAnchors: firstAnchors)
                        .frame(width: frame.width, height: frame.height)
                        .offset(x: frame.minX, y: frame.minY)
                }
            }
            ForEach(Array(shown.more.enumerated()), id: \.offset) { day, count in
                if count > 0 {
                    let frame = metrics.frame(dayIndex: day, span: 1, lane: lanes - 1, column: column)
                    more(count, day: week.days[day])
                        .frame(width: frame.width, height: frame.height, alignment: .leading)
                        .offset(x: frame.minX, y: frame.minY)
                }
            }
        }
        .overlay(alignment: .top) {
            Rectangle().fill(PlainpostTokens.Palette.calendarHourLine).frame(height: 1).allowsHitTesting(false)
        }
        .clipped()
    }

    /// A day: its number and the space under its events. On the iPhone the whole cell is the button (the events on
    /// it only show their shape); in a window the events are buttons of their own over it.
    private func cell(_ day: Date, titles: [String], inMonth: Bool) -> some View {
        let isToday = calendar.isDate(day, inSameDayAs: model.now)
        return Button {
            Task { await model.openDay(day) }
        } label: {
            ZStack(alignment: isDesktop ? .topTrailing : .top) {
                Rectangle().fill(isDesktop ? PlainpostTokens.Palette.calendarColumnFill(isToday: isToday, isWeekend: calendar.isDateInWeekend(day)) : .clear)
                number(day, isToday: isToday, inMonth: inMonth)
                    .frame(height: metrics.numberHeight)
                    .padding(.trailing, metrics.numberInset)
            }
            .overlay(alignment: .leading) { Rectangle().fill(PlainpostTokens.Palette.calendarHourLine).frame(width: 1) }
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .help(isDesktop ? "Open " + CalendarText.day(day, calendar: calendar) : "")
        .accessibilityLabel(CalendarMonthDayText.label(day, titles: titles, isToday: isToday, calendar: calendar))
        .accessibilityHint("Opens the day")
        .accessibilityIdentifier(CalendarMonthDayText.identifier(day, calendar: calendar))
    }

    /// The day's number, today's on the accent; a day of the month before or after dimmed.
    private func number(_ day: Date, isToday: Bool, inMonth: Bool) -> some View {
        let first = isDesktop && calendar.component(.day, from: day) == 1
        let text = first ? CalendarText.monthDayNumber(day, calendar: calendar) : CalendarText.dayNumber(day, calendar: calendar)
        return Text(text)
            .font(isDesktop ? .system(size: 13, weight: isToday ? .semibold : .medium) : .subheadline.weight(isToday ? .semibold : .medium))
            .monospacedDigit()
            .lineLimit(1)
            .foregroundStyle(isToday ? PlainpostTokens.Palette.onAccent : inMonth ? PlainpostTokens.Palette.primaryText : PlainpostTokens.Palette.tertiaryText.opacity(0.75))
            .padding(.horizontal, isToday ? (isDesktop ? 5 : 6) : 0)
            .padding(.vertical, isToday ? 1 : 0)
            .background { if isToday { RoundedRectangle(cornerRadius: isDesktop ? 5 : 6, style: .continuous).fill(PlainpostTokens.Palette.accentFill) } }
    }

    // MARK: Events

    @ViewBuilder
    private func itemView(_ item: CalendarMonthLayout.Item, event: CalendarTimedEvent, anchor: CalendarMonthAnchor, firstAnchors: [String: CalendarMonthAnchor]) -> some View {
        let look = CalendarEventLook(event: event.event, model: model)
        let label = item.isBar ? barLabel(look) : AnyView(lineLabel(look, start: event.start))
        #if os(macOS)
        if let desktop {
            Button {
                guard !model.closeFormBeforeSelecting() else { return }
                popoverAnchor = anchor
                model.selectedEventID = event.id
            } label: { label.contentShape(Rectangle()) }
            .buttonStyle(.plain)
            .help(CalendarEventPopover.accessibilityLabel(event: event.event, calendarName: look.calendarName, calendar: calendar))
            .accessibilityLabel(CalendarEventPopover.accessibilityLabel(event: event.event, calendarName: look.calendarName, calendar: calendar))
            .accessibilityIdentifier("calendar.event." + event.id)
            .calendarEventPopover(
                model: model, event: event.event,
                isAnchor: (popoverAnchor?.eventID == event.id ? popoverAnchor : firstAnchors[event.id]) == anchor,
                desktop: desktop
            )
        } else {
            phoneItem(label, id: event.id)
        }
        #else
        phoneItem(label, id: event.id)
        #endif
    }

    /// On the iPhone the day under it is the button, and reads it out with the day's other events.
    private func phoneItem(_ label: AnyView, id: String) -> some View {
        label
            .allowsHitTesting(false)
            .accessibilityIdentifier("calendar.event." + id)
            .accessibilityHidden(true)
    }

    /// An all-day event, or one over several days: a filled bar across its days.
    private func barLabel(_ look: CalendarEventLook) -> AnyView {
        AnyView(
            Text(look.title)
                .font(itemFont.weight(.medium))
                .foregroundStyle(PlainpostTokens.Palette.primaryText)
                .lineLimit(1)
                .padding(.horizontal, isDesktop ? 6 : 4)
                .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .leading)
                .calendarEventBlockStyle(tint: look.tint, fill: look.fill, isUnanswered: look.isUnanswered, cornerRadius: PlainpostTokens.Radius.tag, kind: .pill)
        )
    }

    /// A timed event: a line with its calendar's colour on the leading edge; in a window its start first.
    private func lineLabel(_ look: CalendarEventLook, start: Date) -> some View {
        HStack(spacing: isDesktop ? 5 : 3) {
            RoundedRectangle(cornerRadius: 1.5, style: .continuous)
                .fill(look.tint.opacity(look.isUnanswered ? 0.5 : 1))
                .frame(width: 3)
                .padding(.vertical, 2)
            if isDesktop {
                Text(CalendarText.time(start, calendar: calendar))
                    .font(itemFont.monospacedDigit())
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .lineLimit(1)
                    .fixedSize()
            }
            Text(look.title)
                .font(itemFont)
                .foregroundStyle(look.isUnanswered ? PlainpostTokens.Palette.secondaryText : PlainpostTokens.Palette.primaryText)
                .lineLimit(1)
        }
        .padding(.leading, isDesktop ? 2 : 1)
        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .leading)
    }

    private var itemFont: Font { isDesktop ? PlainpostTokens.Typography.footnote : .caption }

    /// "3 more": the day's events past what its row fits. It opens the day.
    @ViewBuilder
    private func more(_ count: Int, day: Date) -> some View {
        let text = Text("\(count) more")
            .font(isDesktop ? PlainpostTokens.Typography.footnote.weight(.medium) : .caption)
            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
            .lineLimit(1)
            .padding(.leading, isDesktop ? 6 : 2)
        if isDesktop {
            Button { Task { await model.openDay(day) } } label: {
                text.frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .leading).contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .help("Open " + CalendarText.day(day, calendar: calendar))
            .accessibilityLabel("\(count) more on " + CalendarText.day(day, calendar: calendar))
        } else {
            // "+3" where "3 more" won't fit (larger text), never "3 m…".
            ViewThatFits(in: .horizontal) {
                text
                Text("+\(count)").font(.caption).foregroundStyle(PlainpostTokens.Palette.secondaryText).lineLimit(1).padding(.leading, 2)
            }
            .allowsHitTesting(false).accessibilityHidden(true)
        }
    }
}
