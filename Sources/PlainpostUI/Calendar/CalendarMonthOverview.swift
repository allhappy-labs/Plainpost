import PlainpostCalendarPresentation
import PlainpostNodeTransport
import SwiftUI

/// A month's grid as the overview card draws it: its weeks laid out, and the events they name.
struct CalendarMonthOverviewGrid: Equatable {
    let weeks: [CalendarMonthLayout.Week]
    let events: [String: CalendarTimedEvent]
}

/// What the month overview decides, on both apps: a week's one lane of bars, a day's dots, how a day reads.
enum CalendarMonthOverview {
    /// A day shows at most this many dots.
    static let maxDots = 3

    /// The week's lane of bars: all-day events and those over several days in the first lane, titles truncated.
    static func bars(in week: CalendarMonthLayout.Week) -> [CalendarMonthLayout.Item] {
        week.items.filter { $0.isBar && $0.lane == 0 }.sorted { $0.dayIndex < $1.dayIndex }
    }

    /// Whether the weeks keep a lane for bars over their numbers: when any week of the month has one. Every week
    /// keeps it then, so the rows keep one rhythm; a month without any is the numbers and dots alone.
    static func showsBarLane(_ weeks: [CalendarMonthLayout.Week]) -> Bool {
        weeks.contains { !bars(in: $0).isEmpty }
    }

    /// A day's dots: its timed events by start, at most `maxDots`.
    static func dots(on day: Int, in week: CalendarMonthLayout.Week) -> [String] {
        week.items.filter { !$0.isBar && $0.covers(day) }
            .sorted { ($0.startMinute, $0.eventID) < ($1.startMinute, $1.eventID) }
            .prefix(maxDots).map(\.eventID)
    }

    /// Everything on a day, bars and timed events alike, for VoiceOver.
    static func eventCount(on day: Int, in week: CalendarMonthLayout.Week) -> Int {
        week.items.filter { $0.covers(day) }.count
    }

    struct DayState: Equatable {
        var isToday: Bool
        /// A day of the month shown; the weeks' days before and after it are dimmed.
        var inMonth: Bool
        /// The day the calendar shows.
        var isSelected: Bool
    }

    static func dayState(_ day: Date, month: Date, selected: Date, now: Date, calendar: Calendar) -> DayState {
        DayState(
            isToday: calendar.isDate(day, inSameDayAs: now),
            inMonth: calendar.isDate(day, equalTo: month, toGranularity: .month),
            isSelected: calendar.isDate(day, inSameDayAs: selected)
        )
    }

    /// The first of a date's month: what the card pages by.
    static func firstOfMonth(_ date: Date, calendar: Calendar) -> Date {
        calendar.dateInterval(of: .month, for: date)?.start ?? calendar.startOfDay(for: date)
    }

    /// ‹ and ›, and a swipe: the month before or after, from its first.
    static func month(_ month: Date, by offset: Int, calendar: Calendar) -> Date? {
        calendar.date(byAdding: .month, value: offset, to: firstOfMonth(month, calendar: calendar))
    }

    /// The month to show for a day the keyboard moved to: its own when it left the one shown, else nil.
    static func month(following day: Date, shown month: Date, calendar: Calendar) -> Date? {
        calendar.isDate(day, equalTo: month, toGranularity: .month) ? nil : firstOfMonth(day, calendar: calendar)
    }

    /// "Today, Monday, November 16, 3 events", "Tuesday, November 17, no events".
    static func label(_ day: Date, count: Int, state: DayState, calendar: Calendar) -> String {
        let events = switch count {
        case 0: "no events"
        case 1: "1 event"
        default: "\(count) events"
        }
        return (state.isToday ? "Today, " : "") + CalendarText.day(day, calendar: calendar) + ", " + events
    }

    /// "calendar.overview.day.2026-11-16", the day in the calendar's zone.
    static func identifier(_ day: Date, calendar: Calendar) -> String {
        let parts = calendar.dateComponents([.year, .month, .day], from: day)
        return String(format: "calendar.overview.day.%04d-%02d-%02d", parts.year ?? 0, parts.month ?? 0, parts.day ?? 0)
    }
}

/// The title's month card, on both apps: the month with ‹ › to page it, its whole weeks, each with one lane of all-day
/// and multi-day bars over the days, and under each day's number up to three dots for its timed events in their
/// calendars' colours. Today on the accent, the day shown marked, the days of the months beside dimmed. A day closes
/// the card and shows that day in the view on screen. On the iPhone it floats under the toolbar (`floats`) and a swipe
/// pages it; on the Mac it fills the title's popover, and the arrows, Return and Page Up/Down work it.
struct CalendarMonthOverviewCard: View {
    @ObservedObject var model: CalendarWeekViewModel
    /// Its own glass, corners and shadow (the iPhone); a popover brings its own (the Mac).
    let floats: Bool
    let close: () -> Void
    @State private var month: Date
    @State private var pageEdge: Edge = .trailing
    @Environment(\.accessibilityReduceMotion) private var reduceMotion
    @Environment(\.colorScheme) private var colorScheme
    @ScaledMetric(relativeTo: .body) private var scale: CGFloat = 1
    #if os(macOS)
    /// The day the keyboard is on.
    @State private var focusedDay: Date?
    @FocusState private var gridFocused: Bool
    #endif

    /// The Mac popover's width.
    static let popoverWidth: CGFloat = 320

    init(model: CalendarWeekViewModel, floats: Bool, close: @escaping () -> Void) {
        self.model = model
        self.floats = floats
        self.close = close
        _month = State(initialValue: CalendarMonthOverview.firstOfMonth(model.selectedDate, calendar: model.calendar))
    }

    private var calendar: Calendar { model.calendar }
    private var barHeight: CGFloat { (16 * min(scale, 1.3)).rounded() }
    private var numberSize: CGFloat { (floats ? 34 : 30) * min(scale, 1.3) }

    var body: some View {
        let shape = RoundedRectangle(cornerRadius: floats ? 28 : 0, style: .continuous)
        VStack(alignment: .leading, spacing: floats ? PlainpostTokens.Spacing.s : PlainpostTokens.Spacing.xs) {
            header
            weekdays
            grid
                .id(month)
                .transition(reduceMotion ? .opacity : .push(from: pageEdge))
        }
        .padding(.horizontal, floats ? PlainpostTokens.Spacing.m : PlainpostTokens.Spacing.s)
        .padding(.top, floats ? PlainpostTokens.Spacing.m : PlainpostTokens.Spacing.s)
        .padding(.bottom, floats ? PlainpostTokens.Spacing.m : PlainpostTokens.Spacing.s)
        .frame(width: floats ? nil : Self.popoverWidth)
        .clipShape(shape)
        .background {
            if floats {
                shape.fill(.regularMaterial)
                    .overlay(shape.strokeBorder(PlainpostTokens.Elevation.overlayStroke(colorScheme), lineWidth: PlainpostTokens.Elevation.overlayStrokeWidth))
                    .shadow(color: PlainpostTokens.Elevation.overlayShadow(colorScheme), radius: PlainpostTokens.Elevation.overlayShadowRadius, y: 8)
            }
        }
        .dynamicTypeSize(...DynamicTypeSize.xxLarge)
        #if os(iOS)
        .contentShape(shape)
        .gesture(DragGesture(minimumDistance: 24).onEnded { value in
            let width = value.translation.width
            guard abs(width) > 44, abs(width) > abs(value.translation.height) else { return }
            step(width < 0 ? 1 : -1)
        })
        #endif
        .accessibilityElement(children: .contain)
        .accessibilityAddTraits(.isModal)
        .accessibilityAction(.escape, close)
        .accessibilityIdentifier("calendar.overview")
        .task(id: month) { await model.readOverview(around: month) }
    }

    private var header: some View {
        HStack(spacing: 0) {
            Text(CalendarText.monthTitle(month, now: model.now, calendar: calendar))
                .font(floats ? .title2.weight(.bold) : .title3.weight(.semibold))
                .foregroundStyle(PlainpostTokens.Palette.primaryText)
                .lineLimit(1)
                .minimumScaleFactor(0.7)
                .padding(.leading, PlainpostTokens.Spacing.xs)
                .accessibilityAddTraits(.isHeader)
                .accessibilityIdentifier("calendar.overview.title")
            Spacer(minLength: PlainpostTokens.Spacing.s)
            pageButton("chevron.left", label: "Previous month", id: "calendar.overview.previous") { step(-1) }
            pageButton("chevron.right", label: "Next month", id: "calendar.overview.next") { step(1) }
        }
    }

    private func pageButton(_ symbol: String, label: String, id: String, action: @escaping () -> Void) -> some View {
        Button(action: action) {
            Image(systemName: symbol)
                .font(floats ? .title3.weight(.medium) : .body.weight(.semibold))
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .frame(width: floats ? 44 : 28, height: floats ? 44 : 28)
                .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .help(label)
        .accessibilityLabel(label)
        .accessibilityIdentifier(id)
    }

    private var weekdays: some View {
        let days = CalendarMonthLayout.interval(containing: month, calendar: calendar)
            .map { CalendarWeekLayout.days(from: $0.start, count: 7, calendar: calendar) } ?? []
        return HStack(spacing: 0) {
            ForEach(days, id: \.self) { day in
                Text(CalendarText.monthWeekday(day, calendar: calendar, wide: false))
                    .font(floats ? .subheadline : .caption)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .lineLimit(1)
                    .frame(maxWidth: .infinity)
            }
        }
        .accessibilityHidden(true)
    }

    // MARK: The weeks

    private var grid: some View {
        let calendar = calendar
        let interval = CalendarMonthLayout.interval(containing: month, calendar: calendar)
        let overview = model.overview(month)
            ?? CalendarMonthOverviewGrid(weeks: interval.map { CalendarMonthLayout.weeks(events: [], interval: $0, calendar: calendar) } ?? [], events: [:])
        let selected = model.selectedDate, now = model.now
        let showsBars = CalendarMonthOverview.showsBarLane(overview.weeks)
        // A week's bars sit tight over its numbers, the weeks further apart: a bar reads as its week's, not as
        // something between two.
        return VStack(spacing: floats ? PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs : PlainpostTokens.Spacing.xs) {
            ForEach(overview.weeks, id: \.start) { week in
                VStack(spacing: 1) {
                    if showsBars { bars(week, events: overview.events) }
                    HStack(spacing: 0) {
                        ForEach(Array(week.days.enumerated()), id: \.element) { index, day in
                            dayCell(day, index: index, week: week, events: overview.events,
                                    state: CalendarMonthOverview.dayState(day, month: month, selected: selected, now: now, calendar: calendar))
                        }
                    }
                }
            }
        }
        #if os(macOS)
        .focusable()
        .focused($gridFocused)
        .focusEffectDisabled()
        .onKeyPress(keys: [.leftArrow, .rightArrow, .upArrow, .downArrow, .pageUp, .pageDown, .return, .space]) { press in
            key(press.key) ? .handled : .ignored
        }
        .onAppear {
            if focusedDay == nil { focusedDay = calendar.startOfDay(for: model.selectedDate) }
            gridFocused = true
        }
        #endif
    }

    /// The week's one lane: each bar from its first day over its span, its title cut short.
    private func bars(_ week: CalendarMonthLayout.Week, events: [String: CalendarTimedEvent]) -> some View {
        GeometryReader { geometry in
            let column = geometry.size.width / 7
            ZStack(alignment: .topLeading) {
                ForEach(CalendarMonthOverview.bars(in: week), id: \.eventID) { item in
                    if let event = events[item.eventID] {
                        let look = CalendarEventLook(event: event.event, model: model)
                        Text(look.title)
                            .font(.caption2.weight(.medium))
                            .foregroundStyle(PlainpostTokens.Palette.primaryText)
                            .lineLimit(1)
                            .padding(.horizontal, 4)
                            .frame(width: max(column * CGFloat(item.span) - 3, 1), height: barHeight, alignment: .leading)
                            .calendarEventBlockStyle(tint: look.tint, fill: look.fill, isUnanswered: look.isUnanswered, cornerRadius: 4, kind: .pill)
                            .offset(x: column * CGFloat(item.dayIndex) + 1.5)
                    }
                }
            }
        }
        .frame(height: barHeight)
        .accessibilityHidden(true)
    }

    private func dayCell(_ day: Date, index: Int, week: CalendarMonthLayout.Week, events: [String: CalendarTimedEvent], state: CalendarMonthOverview.DayState) -> some View {
        let dots = CalendarMonthOverview.dots(on: index, in: week)
        return Button { pick(day) } label: {
            VStack(spacing: 3) {
                number(day, state: state)
                HStack(spacing: 3) {
                    ForEach(dots, id: \.self) { id in
                        let look = events[id].map { CalendarEventLook(event: $0.event, model: model) }
                        Circle()
                            .fill((look?.tint ?? PlainpostTokens.Palette.secondaryText).opacity(look?.isUnanswered == true ? 0.5 : 1))
                            .frame(width: 5, height: 5)
                    }
                }
                .frame(height: 5)
                .opacity(state.inMonth ? 1 : 0.55)
            }
            .padding(.bottom, 2)
            .frame(maxWidth: .infinity)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .help(CalendarText.day(day, calendar: calendar))
        .accessibilityLabel(CalendarMonthOverview.label(day, count: CalendarMonthOverview.eventCount(on: index, in: week), state: state, calendar: calendar))
        .accessibilityHint("Shows the day")
        .accessibilityAddTraits(state.isSelected ? .isSelected : [])
        .accessibilityIdentifier(CalendarMonthOverview.identifier(day, calendar: calendar))
    }

    /// The number: today's on the accent, the day shown on the selection's tint, the months beside dimmed.
    private func number(_ day: Date, state: CalendarMonthOverview.DayState) -> some View {
        let shape = RoundedRectangle(cornerRadius: floats ? 9 : 7, style: .continuous)
        return Text(CalendarText.dayNumber(day, calendar: calendar))
            .font((floats ? Font.body : Font.callout).weight(state.isToday || state.isSelected ? .semibold : .regular).monospacedDigit())
            .foregroundStyle(state.isToday ? PlainpostTokens.Palette.onAccent
                             : state.inMonth ? PlainpostTokens.Palette.primaryText : PlainpostTokens.Palette.tertiaryText)
            .lineLimit(1)
            .frame(minWidth: numberSize, minHeight: numberSize * 0.88)
            .background {
                if state.isToday { shape.fill(PlainpostTokens.Palette.accentFill) }
                else if state.isSelected { shape.fill(PlainpostTokens.Palette.selectionFill) }
            }
            .overlay {
                #if os(macOS)
                if gridFocused, let focusedDay, calendar.isDate(day, inSameDayAs: focusedDay) {
                    shape.strokeBorder(PlainpostTokens.Palette.accent, lineWidth: 2)
                }
                #endif
            }
    }

    // MARK: Moving

    private func step(_ offset: Int) {
        guard let next = CalendarMonthOverview.month(month, by: offset, calendar: calendar) else { return }
        show(next, forward: offset > 0)
        #if os(macOS)
        // The keyboard's day comes along to the same day of the month, or its last.
        if let day = focusedDay, let moved = calendar.date(byAdding: .month, value: offset, to: day) { focusedDay = moved }
        #endif
    }

    private func show(_ next: Date, forward: Bool) {
        pageEdge = forward ? .trailing : .leading
        withAnimation(.snappy(duration: 0.28)) { month = next }
    }

    /// A day: the card closes and the view on screen shows it.
    private func pick(_ day: Date) {
        close()
        Task { await model.selectDay(calendar.startOfDay(for: day)) }
    }

    #if os(macOS)
    /// The arrows move the day, a row a week; Return or Space shows it; Page Up and Down change the month.
    private func key(_ key: KeyEquivalent) -> Bool {
        let days: Int
        switch key {
        case .return, .space:
            if let focusedDay { pick(focusedDay) }
            return true
        case .pageUp: step(-1); return true
        case .pageDown: step(1); return true
        case .leftArrow: days = -1
        case .rightArrow: days = 1
        case .upArrow: days = -7
        case .downArrow: days = 7
        default: return false
        }
        guard let next = calendar.date(byAdding: .day, value: days, to: focusedDay ?? calendar.startOfDay(for: model.selectedDate)) else { return true }
        focusedDay = next
        if let following = CalendarMonthOverview.month(following: next, shown: month, calendar: calendar) {
            show(following, forward: following > month)
        }
        return true
    }
    #endif
}
