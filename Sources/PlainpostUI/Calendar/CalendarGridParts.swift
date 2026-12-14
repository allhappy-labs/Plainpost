import PlainpostCalendarPresentation
import PlainpostNodeTransport
import SwiftUI

/// A grid's hours as a vertical scroll view, on both apps: it opens on now a third of the way down (else the working
/// day's hour, a scroll asked for first winning), and while its page is the one on screen follows Today and the
/// model's scroll requests. In the iPhone's pager (`CalendarHoursScroll`) the pages keep one offset, so a swipe keeps
/// the hours in view.
struct CalendarHoursScrollView<Content: View, ID: Hashable & Sendable>: View {
    @ObservedObject var model: CalendarWeekViewModel
    var isCurrent = true
    /// Whether the page shows today: it opens on now.
    let showsToday: Bool
    /// Outside the pager, a change of this (the Day view's day) opens the hours again.
    var reopensOn: Date?
    /// The scroll target for an hour.
    let hourID: (Int) -> ID
    /// A window's: the part of the day on screen, for its fades and now chip.
    var viewport: Binding<CalendarHoursViewport>?
    @ViewBuilder let content: () -> Content
    @Environment(CalendarHoursScroll.self) private var shared: CalendarHoursScroll?
    @State private var position = ScrollPosition()
    /// Whether the hours have opened: once they are laid out (in the pager's lazy pages that is after they appear).
    @State private var opened = false

    var body: some View {
        ScrollViewReader { proxy in
            ScrollView(.vertical) { content() }
                .scrollPosition($position)
                .onScrollGeometryChange(for: CGFloat.self) { $0.contentOffset.y + $0.contentInsets.top } action: { _, y in
                    if isCurrent, opened, let shared { shared.y = y }
                }
                .onScrollGeometryChange(for: CalendarHoursViewport.self) { geometry in
                    CalendarHoursViewport(top: geometry.contentOffset.y, height: geometry.containerSize.height, contentHeight: geometry.contentSize.height)
                } action: { _, new in viewport?.wrappedValue = new }
                .onScrollGeometryChange(for: Bool.self) { $0.contentSize.height > 0 && $0.containerSize.height > 0 } action: { _, ready in
                    if ready { openOnce(proxy) }
                }
                .task {
                    // Laid out already (no change for the reader above to see): open on the next turn.
                    try? await Task.sleep(for: .milliseconds(50))
                    openOnce(proxy)
                }
                .onChange(of: shared?.syncs) { _, _ in
                    guard !isCurrent, let y = shared?.y else { return }
                    position.scrollTo(y: y)
                }
                .onChange(of: model.nowScrollRequest) { _, _ in
                    guard isCurrent else { return }
                    open(.target(showsToday: showsToday, requestedHour: nil), proxy)
                }
                .onChange(of: model.scrollRequest) { _, hour in
                    guard isCurrent, let hour else { return }
                    model.scrollRequest = nil
                    proxy.scrollTo(hourID(max(hour - 1, 0)), anchor: .top)
                }
                .onChange(of: reopensOn) { _, _ in
                    guard shared == nil else { return }
                    open(.target(showsToday: showsToday, requestedHour: nil), proxy)
                }
        }
    }

    /// The first opening: at the pages' shared offset when there is one, else on now or the morning (a scroll asked
    /// for before the grid appeared, Show in calendar, winning).
    private func openOnce(_ proxy: ScrollViewProxy) {
        guard !opened else { return }
        opened = true
        if let y = shared?.y {
            position.scrollTo(y: y)
            return
        }
        var requested: Int?
        if isCurrent {
            requested = model.scrollRequest
            model.scrollRequest = nil
        }
        open(.target(showsToday: showsToday, requestedHour: requested), proxy)
    }

    private func open(_ opening: CalendarHoursOpening, _ proxy: ScrollViewProxy) {
        proxy.scrollToOpening(opening, hour: hourID)
    }
}

/// An hour grid's scroll targets, one per hour: each `margin` above its line (midnight's at the top), so the hour
/// scrolled to shows its label whole under the top edge.
struct CalendarHourAnchors<ID: Hashable>: View {
    let hourHeight: CGFloat
    let margin: CGFloat
    var hours = 24
    let id: (Int) -> ID

    var body: some View {
        VStack(spacing: 0) {
            Color.clear.frame(height: 0).id(id(0))
            Color.clear.frame(height: max(hourHeight - margin, 0))
            ForEach(1..<max(hours, 2), id: \.self) { hour in
                Color.clear.frame(height: hourHeight).id(id(hour))
            }
        }
        .allowsHitTesting(false)
        .accessibilityHidden(true)
    }
}

/// Where an event's block sits in an hour grid: inside its own day's column, `inset` clear of the day rules, and
/// overlapping events side by side in the column's share (`columnIndex` of `columnCount`), `gap` apart. Nothing reaches
/// into the next day.
enum CalendarBlockFrame {
    static func timed(
        _ placement: CalendarEventPlacement, gutter: CGFloat, column: CGFloat, hourHeight: CGFloat,
        inset: CGFloat, gap: CGFloat, heightTrim: CGFloat, minHeight: CGFloat, dayHeight: CGFloat? = nil
    ) -> CGRect {
        let count = CGFloat(max(placement.columnCount, 1))
        let inner = max(column - 2 * inset, 1)
        // Equal widths, `gap` between them, together the column's inner width.
        let width = max((inner - gap * (count - 1)) / count, 1)
        let x = gutter + CGFloat(placement.dayIndex) * column + inset + CGFloat(placement.columnIndex) * (width + gap)
        let day = dayHeight ?? hourHeight * 24
        let top = CGFloat(placement.startMinute / 60) * hourHeight
        let bottom = min(CGFloat(placement.endMinute / 60) * hourHeight, day)
        let height = min(max(bottom - top - heightTrim, minHeight), day)
        // A short event late in the day keeps its least height by starting a little earlier, not by running past midnight.
        return CGRect(x: x, y: max(min(top, day - height), 0), width: width, height: height)
    }

    /// An all-day bar: across its days, on its lane.
    static func allDay(_ placement: CalendarEventPlacement, column: CGFloat, inset: CGFloat, top: CGFloat, step: CGFloat, height: CGFloat) -> CGRect {
        CGRect(
            x: CGFloat(placement.dayIndex) * column + inset, y: top + CGFloat(placement.columnIndex) * step,
            width: max(CGFloat(max(placement.allDaySpan, 1)) * column - 2 * inset, 1), height: height
        )
    }
}

/// What an event's block says beside its title, by its size: when it runs, then where. A narrow block (a week's column,
/// or a share of a column overlapping events split) shows only the title, wrapped as the block allows.
enum CalendarBlockDetail {
    /// Below this a block is narrow.
    static let narrowWidth: CGFloat = 64

    static func isNarrow(width: CGFloat) -> Bool { width < narrowWidth }

    /// Below this a title would stack a letter or two to a line: the block shows its colour alone.
    static let titleWidth: CGFloat = 22

    static func showsTitle(width: CGFloat) -> Bool { width >= titleWidth }

    static func parts(height: CGFloat, narrow: Bool) -> (time: Bool, place: Bool) {
        guard !narrow else { return (false, false) }
        return (height >= 44, height >= 64)
    }

    /// A place's icon: a call's camera, else a pin.
    static func placeIcon(_ location: String) -> String {
        let text = location.lowercased()
        let call = ["zoom", "meet.google", "teams.microsoft", "webex", "http://", "https://"].contains { text.contains($0) }
        return call ? "video" : "mappin"
    }
}

/// The iPhone's all-day row, in the week, three days and the day: folded to a count per day (the default), or open in
/// lanes, a long list capped at `cap` lanes and a "+N more" row that opens the rest.
enum CalendarAllDayLanes {
    /// The lanes an open row shows before "+N more".
    static let cap = 4
    /// Past this many lanes an open row scrolls.
    static let scrollsPast = 8

    /// The lanes an open row draws, and how many events its "+N more" row stands for (0: no such row). One lane over
    /// the cap shows whole: its "+1 more" would take the same room.
    static func shown(_ placements: [CalendarEventPlacement], extraLanes: Int = 0, showsAll: Bool) -> (lanes: Int, hidden: Int) {
        let eventLanes = placements.map { $0.columnIndex + 1 }.max() ?? 0
        let lanes = eventLanes + max(extraLanes, 0)
        guard !showsAll, lanes > cap + 1 else { return (lanes, 0) }
        // The extra lanes (pills being saved) come after the events'.
        let hiddenExtra = max(0, lanes - max(cap, eventLanes))
        return (cap, placements.filter { $0.columnIndex >= cap }.count + hiddenExtra)
    }

    /// A folded day's chip: "1 event", "3 events".
    static func countLabel(_ count: Int) -> String { count == 1 ? "1 event" : "\(count) events" }

    /// What VoiceOver reads for a folded day's chip.
    static func countAccessibilityLabel(_ count: Int) -> String { count == 1 ? "1 all-day event" : "\(count) all-day events" }
}

#if os(iOS)
/// How far the iPhone's grids (day, three days, week, month) follow the text size: up to `cap`, as the month always
/// did. Past it seven columns can't hold a date, so their text and measures stay put; the toolbar, the ‹ › row, the
/// agenda and the sheets grow on.
enum CalendarGridTypeSize {
    static let cap = DynamicTypeSize.xxxLarge

    /// `value` scaled as `style` is at `size`, no further than at `cap`: a grid's `@ScaledMetric`, capped.
    static func scaled(_ value: CGFloat, relativeTo style: UIFont.TextStyle, at size: DynamicTypeSize) -> CGFloat {
        let traits = UITraitCollection(preferredContentSizeCategory: UIContentSizeCategory(min(size, cap)))
        return UIFontMetrics(forTextStyle: style).scaledValue(for: value, compatibleWith: traits)
    }
}
#endif

extension CalendarText {
    /// "Mo": a week's narrow column on the iPhone.
    static func twoLetterWeekday(_ date: Date, calendar: Calendar) -> String {
        var style = Date.FormatStyle(date: .omitted, time: .omitted).weekday(.short)
        style.timeZone = calendar.timeZone
        return date.formatted(style)
    }
}

extension CalendarWeekDays {
    /// The days of the page that shows `date`: its three days, or its week.
    @MainActor static func days(of model: CalendarWeekViewModel, around date: Date) -> [Date] {
        model.interval(for: model.range == .threeDay ? .threeDay : .week, around: date)
            .map { CalendarWeekLayout.days(from: $0.start, count: CalendarWeekLayout.dayCount($0, calendar: model.calendar), calendar: model.calendar) } ?? []
    }
}

extension CalendarWeekViewModel {
    /// The events a page can show, by ID: the loaded window's, and those of the windows read ahead for the pages
    /// beside it.
    func pageEvents() -> [String: NodeCalendarEvent] {
        var result: [String: NodeCalendarEvent] = [:]
        for neighbour in neighbours {
            for event in neighbour.snapshot.events { result[event.id] = event }
        }
        for event in events { result[event.id] = event }
        return result
    }
}

/// A day's number in an iPhone header: today's on the accent, filled; today's outlined while another day is the one
/// chosen (the Day view's strip); the chosen day's filled in the text colour.
struct CalendarDayNumberBadge: View {
    let text: String
    let isToday: Bool
    var isSelected = false
    var font: Font = .title3
    var size: CGFloat = 32

    var body: some View {
        let shape = RoundedRectangle(cornerRadius: 8, style: .continuous)
        Text(text)
            .font(font.weight(isToday || isSelected ? .semibold : .regular))
            .monospacedDigit()
            .lineLimit(1)
            .minimumScaleFactor(0.7)
            .foregroundStyle(foreground)
            .padding(.horizontal, 4)
            .frame(minWidth: size, minHeight: size)
            .background { if let fill { shape.fill(fill) } }
            .overlay { if isToday, !isSelected, outlined { shape.strokeBorder(PlainpostTokens.Palette.accent, lineWidth: 1.5) } }
    }

    /// Today's outline shows only beside another chosen day (the strip); a week's header fills today.
    var outlined = false

    private var fill: Color? {
        if isToday, isSelected || !outlined { return PlainpostTokens.Palette.accentFill }
        if isSelected { return PlainpostTokens.Palette.primaryText }
        return nil
    }

    private var foreground: Color {
        if isToday, isSelected || !outlined { return PlainpostTokens.Palette.onAccent }
        if isSelected { return PlainpostTokens.Palette.canvas }
        if isToday { return PlainpostTokens.Palette.accent }
        return PlainpostTokens.Palette.primaryText
    }
}

/// The all-day row's fold, in its gutter: two chevrons pointing apart (open it) or together (fold it).
struct CalendarAllDayToggle: View {
    let isOpen: Bool
    let toggle: () -> Void

    var body: some View {
        Button(action: toggle) {
            VStack(spacing: isOpen ? 1 : 3) {
                Image(systemName: isOpen ? "chevron.down" : "chevron.up")
                Image(systemName: isOpen ? "chevron.up" : "chevron.down")
            }
            .font(.system(size: 10, weight: .bold))
            .foregroundStyle(.secondary)
            .frame(width: 44, height: 28)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityLabel(isOpen ? "Hide all-day events" : "Show all-day events")
        .calendarIdentifier("calendar.allDay.toggle")
    }
}

extension EnvironmentValues {
    /// False on the pager's pages beside the one on screen (`CalendarPager`): their elements carry no identifiers, so
    /// VoiceOver and the UI tests find the one on screen.
    @Entry var calendarPageIsCurrent = true
}

extension View {
    /// An identifier for an element of a calendar page: only the page on screen carries it.
    func calendarIdentifier(_ id: String) -> some View { modifier(CalendarPageIdentifier(id: id)) }
}

private struct CalendarPageIdentifier: ViewModifier {
    let id: String
    @Environment(\.calendarPageIsCurrent) private var isCurrent

    func body(content: Content) -> some View { content.accessibilityIdentifier(isCurrent ? id : "") }
}
