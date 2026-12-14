import PlainpostCalendarPresentation
import PlainpostNodeTransport
import SwiftUI

/// The days read, grouped by day, from far back to far ahead: it opens on today, and more load as either end
/// comes into view.
struct CalendarAgendaList: View {
    @ObservedObject var model: CalendarWeekViewModel
    var desktop: CalendarDesktopChrome?
    /// The row on top: days read above it leave it where it is.
    @State private var position = ScrollPosition(idType: String.self)
    /// The top of the list is in view, or nearly: the days before read by themselves.
    @State private var nearTop = false
    /// The end of the list is in view, or nearly: the next days read by themselves.
    @State private var nearBottom = false
    @State private var isScrolling = false
    /// The opening (a read, or a Today press) already brought into view.
    @State private var placed: CalendarAgendaPresentation.Opening?
    #if os(macOS)
    /// Which row's popover: an event over several days has a row on each.
    @State private var popoverDay: Date?
    #endif

    var body: some View {
        let days = model.range == .agenda ? model.agendaDays : []
        let calendar = model.calendar, now = model.now
        let opening = openingDay(days)
        ScrollView {
            VStack(spacing: 0) {
                // Not one of the rows a scroll keeps its place by: at the top, the first day is what stays put.
                earlier
                LazyVStack(alignment: .leading, spacing: 0, pinnedViews: [.sectionHeaders]) {
                    if days.isEmpty {
                        pending
                        if !model.isLoading, model.pendingCreates.isEmpty, let interval = model.interval {
                            Text(CalendarAgendaPresentation.empty(from: model.agendaStart ?? interval.start, to: model.agendaEnd ?? interval.end, calendar: calendar))
                                .font(.callout)
                                .foregroundStyle(.secondary)
                                .padding(PlainpostTokens.Spacing.l)
                                .accessibilityIdentifier("calendar.agenda.empty")
                        }
                    }
                    ForEach(days.map { AgendaSection(day: $0, calendar: calendar) }) { section in
                        let day = section.day
                        let tone = CalendarAgendaPresentation.tone(day.day, now: now, calendar: calendar)
                        Section {
                            if day.day == opening { pending }
                            if day.allDay.isEmpty, day.timed.isEmpty {
                                if model.snapshot != nil, day.day != opening || model.pendingCreates.isEmpty { nothingPlanned.id(section.id + "|nothing") }
                            }
                            ForEach(day.allDay + day.timed, id: \.id) { event in
                                CalendarAgendaRow(event: event, day: day.day, model: model, desktop: desktop, isPast: tone == .past, isAnchor: isAnchor(event, day: day.day, in: days), select: { select(event, day: day.day) })
                                    .id(section.id + "|" + event.id)
                                // A window's rows go without rules, as the mail list's do.
                                if desktop == nil { Divider().padding(.leading, PlainpostTokens.Spacing.l) }
                            }
                        } header: {
                            header(day.day, tone: tone, calendar: calendar, now: now)
                        }
                    }
                    if model.isLoadingMoreAgenda {
                        ProgressView().frame(maxWidth: .infinity).padding(PlainpostTokens.Spacing.m)
                    } else {
                        Button(model.agendaPageFailed ? "Couldn't load more. Try again" : "Show more") {
                            Task { await model.loadMoreAgenda() }
                        }
                        .font(.subheadline)
                        .buttonStyle(.borderless)
                        .frame(maxWidth: .infinity, minHeight: 44)
                        .accessibilityIdentifier("calendar.agenda.more")
                    }
                }
                // Every header and row has an id, so the one on top is known and kept there as days are read above it.
                .scrollTargetLayout()
                #if os(macOS)
                // A list to read, not a window-wide band.
                .frame(maxWidth: 820)
                .frame(maxWidth: .infinity)
                #endif
            }
        }
        .scrollPosition($position, anchor: .top)
        .onScrollGeometryChange(for: Bool.self) { geometry in
            geometry.contentOffset.y + geometry.contentInsets.top < CalendarAgendaPresentation.nearTop
        } action: { _, near in nearTop = near }
        // Measured on the scroll view, not by a row at the end: a lazy row's task ran once as it came into view and
        // again only when its key changed, so a page that ended with the end still in view, or one that came back
        // with nothing new, left the list waiting on "Show more".
        .onScrollGeometryChange(for: Bool.self) { geometry in
            CalendarAgendaPresentation.isNearBottom(
                offset: geometry.contentOffset.y, visible: geometry.containerSize.height,
                content: geometry.contentSize.height, bottomInset: geometry.contentInsets.bottom)
        } action: { _, near in nearBottom = near }
        // A list still moving under a finger or a fling can't be held in place: the days before wait for it to stop.
        .onScrollPhaseChange { _, phase in isScrolling = phase != .idle }
        // Reads back each time a page ends with the top still in view, so empty stretches don't stop it;
        // past a year, or after a failure, it waits to be asked.
        .task(id: earlierKey) {
            // A moment for a read above to settle: the top is out of view again once the days kept in place are.
            try? await Task.sleep(for: .milliseconds(150))
            guard !Task.isCancelled, nearTop, !isScrolling, model.isVisible, model.agendaPagesBackByItself, !model.agendaEarlierFailed,
                  !model.isLoadingEarlierAgenda, model.snapshot != nil else { return }
            // Apart from this task, which the read's own start (`isLoadingEarlierAgenda`, in the key) cancels.
            Task { await model.loadEarlierAgenda() }
        }
        // Reads ahead each time a page ends with the end still near, so empty stretches don't stop it; past a year,
        // or after a failure, it waits to be asked.
        .task(id: laterKey) {
            guard CalendarAgendaPresentation.readsLater(nearBottom: nearBottom, isVisible: model.isVisible, pagesByItself: model.agendaPagesByItself,
                                                        failed: model.agendaPageFailed, isLoading: model.isLoadingMoreAgenda, hasFirstPage: model.snapshot != nil) else { return }
            // Apart from this task, which the read's own start (`isLoadingMoreAgenda`, in the key) cancels.
            Task { await model.loadMoreAgenda() }
        }
        // On the scroll view, as the Mail list does: its bottom runs under the floating nav.
        .calendarBottomNavMargin()
        .onChange(of: placingKey, initial: true) { _, _ in place(days) }
        .accessibilityIdentifier("calendar.agenda")
    }

    /// The days before those read: a button, which the top coming into view presses by itself (`nearTop`, once
    /// the list is still).
    @ViewBuilder
    private var earlier: some View {
        Group {
            if model.isLoadingEarlierAgenda {
                ProgressView()
            } else {
                Button(model.agendaEarlierFailed ? "Couldn't load earlier. Try again" : "Show earlier") {
                    Task { await model.loadEarlierAgenda() }
                }
                .font(.subheadline)
                .buttonStyle(.borderless)
                .accessibilityIdentifier("calendar.agenda.earlier")
            }
        }
        // One height either way, so the swap doesn't move the list.
        .frame(maxWidth: .infinity, minHeight: 44, maxHeight: 44)
    }

    private func header(_ day: Date, tone: CalendarAgendaPresentation.Tone, calendar: Calendar, now: Date) -> some View {
        Text(CalendarAgendaPresentation.header(day, now: now, calendar: calendar))
            .font(desktop != nil ? PlainpostTokens.Typography.sectionHeader : .subheadline.weight(.semibold))
            .foregroundStyle(tone == .today ? PlainpostTokens.Palette.accent : tone == .past ? PlainpostTokens.Palette.secondaryText : PlainpostTokens.Palette.primaryText)
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(.horizontal, PlainpostTokens.Spacing.l)
            .padding(.top, desktop != nil ? 14 : 8)
            .padding(.bottom, desktop != nil ? 4 : 8)
            .background(PlainpostTokens.Palette.canvas)
            .accessibilityAddTraits(.isHeader)
            .accessibilityIdentifier(CalendarAgendaPresentation.headerID(day, calendar: calendar))
            .id(Self.headerScrollID(day, calendar: calendar))
    }

    /// Today with nothing on it says so, quietly.
    private var nothingPlanned: some View {
        Text("Nothing planned")
            .font(.subheadline)
            .foregroundStyle(.secondary)
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(.horizontal, PlainpostTokens.Spacing.l)
            .padding(.vertical, desktop != nil ? 7 : 10)
            .accessibilityIdentifier("calendar.agenda.nothing")
    }

    private func openingDay(_ days: [CalendarDayLayout.AgendaDay]) -> Date? {
        guard let interval = model.interval else { return nil }
        return CalendarAgendaPresentation.openingDay(days.map(\.day), now: model.now, start: interval.start, calendar: model.calendar)
    }

    /// Each read of a new first page, and each Today press, brings the opening day to the top once.
    private var opening: CalendarAgendaPresentation.Opening? {
        model.interval.map { .init(start: $0.start, request: model.nowScrollRequest) }
    }

    private var placingKey: String {
        (model.interval?.start.timeIntervalSince1970.description ?? "") + "|\(model.nowScrollRequest)|" + (model.snapshot?.window.start ?? "")
    }

    private static func headerScrollID(_ day: Date, calendar: Calendar) -> String {
        CalendarAgendaPresentation.headerID(day, calendar: calendar) + "|header"
    }

    private func place(_ days: [CalendarDayLayout.AgendaDay]) {
        guard let opening, placed != opening, model.snapshot != nil, let day = openingDay(days) else { return }
        // Today, pressed over the days read, scrolls there; a new read just opens on it.
        let scrolls = placed?.start == opening.start
        placed = opening
        let id = Self.headerScrollID(day, calendar: model.calendar)
        if scrolls {
            withAnimation(.snappy) { position.scrollTo(id: id, anchor: .top) }
        } else {
            position.scrollTo(id: id, anchor: .top)
        }
    }

    private func select(_ event: NodeCalendarEvent, day: Date) {
        #if os(macOS)
        if desktop != nil, model.closeFormBeforeSelecting() { return }
        popoverDay = day
        #endif
        model.selectedEventID = event.id
    }

    /// The row the event's popover comes from: the one clicked, else its first.
    private func isAnchor(_ event: NodeCalendarEvent, day: Date, in days: [CalendarDayLayout.AgendaDay]) -> Bool {
        #if os(macOS)
        if let popoverDay, days.contains(where: { $0.day == popoverDay && ($0.allDay + $0.timed).contains { $0.id == event.id } }) {
            return popoverDay == day
        }
        return days.first { ($0.allDay + $0.timed).contains { $0.id == event.id } }?.day == day
        #else
        return true
        #endif
    }

    @ViewBuilder
    private var pending: some View {
        ForEach(model.pendingCreates) { create in
            CalendarSavingBlock(title: create.title)
                .frame(height: 44)
                .padding(.horizontal, PlainpostTokens.Spacing.l)
                .padding(.vertical, PlainpostTokens.Spacing.xs)
                .accessibilityIdentifier("calendar.pending." + create.operationID)
        }
    }

    /// What the next days' read waits on: the end coming near, a page read (or failing), a read ending.
    private var laterKey: String {
        "\(nearBottom)|\(model.isLoadingMoreAgenda)|\(model.agendaPageFailed)|" + (model.agendaEnd?.timeIntervalSince1970.description ?? "first") + "|" + (model.snapshot?.window.start ?? "") + "|\(model.isVisible)"
    }

    private var earlierKey: String {
        "\(nearTop)|\(isScrolling)|\(model.isLoadingEarlierAgenda)|" + (model.agendaStart?.timeIntervalSince1970.description ?? "first") + "|" + (model.snapshot?.window.start ?? "") + "|\(model.isVisible)"
    }
}

/// A day of the agenda, known by its header's identifier: what a scroll keeps in place and Today goes to.
private struct AgendaSection: Identifiable {
    let day: CalendarDayLayout.AgendaDay
    let id: String
    init(day: CalendarDayLayout.AgendaDay, calendar: Calendar) {
        self.day = day
        id = CalendarAgendaPresentation.headerID(day.day, calendar: calendar)
    }
}

/// What the agenda decides: the day it opens on, what a day's header says, and how loud a day reads.
enum CalendarAgendaPresentation {
    enum Tone: Equatable { case past, today, upcoming }
    /// How close to the top, in points, the days before start to read.
    static let nearTop: CGFloat = 400
    /// How close to the end, in points, the next days start to read: about a screen ahead.
    static let nearBottom: CGFloat = 800

    /// The end of what was read is within `nearBottom` of the screen's bottom edge (`bottomInset`: the scroll view's
    /// content inset there, the floating nav's among it; the offset is in the same space, from -top inset).
    static func isNearBottom(offset: CGFloat, visible: CGFloat, content: CGFloat, bottomInset: CGFloat) -> Bool {
        content + bottomInset - (offset + visible) < nearBottom
    }

    /// Whether the next days read by themselves now: the end near, the calendar on screen with its first page, within
    /// a year (`agendaPagesByItself`), no read under way and none failed (that waits for "Try again").
    static func readsLater(nearBottom: Bool, isVisible: Bool, pagesByItself: Bool, failed: Bool, isLoading: Bool, hasFirstPage: Bool) -> Bool {
        nearBottom && isVisible && pagesByItself && !failed && !isLoading && hasFirstPage
    }
    /// A first page read, and the Today presses on it.
    struct Opening: Equatable { let start: Date; let request: Int }

    /// The day the list opens on and Today brings back: today when it was read, else the first day on or after
    /// where the first page starts, else the last before it.
    static func openingDay(_ days: [Date], now: Date, start: Date, calendar: Calendar) -> Date? {
        let today = calendar.startOfDay(for: now)
        if days.contains(today) { return today }
        let from = calendar.startOfDay(for: start)
        return days.first { $0 >= from } ?? days.last
    }

    /// Today and tomorrow say so, as does yesterday now that the list reads back.
    static func header(_ day: Date, now: Date, calendar: Calendar) -> String {
        if let yesterday = calendar.date(byAdding: .day, value: -1, to: now), calendar.isDate(day, inSameDayAs: yesterday) {
            return "Yesterday · " + CalendarText.day(day, calendar: calendar)
        }
        return CalendarText.agendaHeader(day, now: now, calendar: calendar)
    }

    /// Days gone by read a step quieter than those ahead.
    static func tone(_ day: Date, now: Date, calendar: Calendar) -> Tone {
        if calendar.isDate(day, inSameDayAs: now) { return .today }
        return day < calendar.startOfDay(for: now) ? .past : .upcoming
    }

    /// Nothing on any day read, today not among them: the days it covers ("Nov 2 – Dec 1"), the end exclusive.
    static func empty(from: Date, to: Date, calendar: Calendar) -> String {
        let last = calendar.date(byAdding: .day, value: -1, to: to).map { max($0, from) } ?? from
        return "Nothing planned " + CalendarText.range(from, last, calendar: calendar)
    }

    /// A day header's identifier: `calendar.agenda.day.2026-09-16`.
    static func headerID(_ day: Date, calendar: Calendar) -> String {
        let parts = calendar.dateComponents([.year, .month, .day], from: day)
        return String(format: "calendar.agenda.day.%04d-%02d-%02d", parts.year ?? 0, parts.month ?? 0, parts.day ?? 0)
    }
}

private struct CalendarAgendaRow: View {
    let event: NodeCalendarEvent
    let day: Date
    @ObservedObject var model: CalendarWeekViewModel
    let desktop: CalendarDesktopChrome?
    let isPast: Bool
    let isAnchor: Bool
    let select: () -> Void
    @ScaledMetric(relativeTo: .footnote) private var timeWidth: CGFloat = 64
    @Environment(\.dynamicTypeSize) private var typeSize

    var body: some View {
        let look = CalendarEventLook(event: event, model: model)
        Button(action: select) {
            // The time on the title's baseline (the smaller time sat high against it); the bar beside the lines.
            HStack(alignment: .firstTextBaseline, spacing: PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs) {
                if !typeSize.isAccessibilitySize {
                    time.frame(width: timeWidth, alignment: .leading)
                }
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
                    Text(look.title).font(desktop != nil ? PlainpostTokens.Typography.headline : .body.weight(.medium))
                        .foregroundStyle(PlainpostTokens.Palette.primaryText).lineLimit(3)
                    if typeSize.isAccessibilitySize { time }
                    Text(detail(look)).font(.footnote).foregroundStyle(.secondary).lineLimit(2)
                }
                .padding(.leading, 3 + PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs)
                // geometry: a 3 pt accent bar, as round as it is thick
                .background(alignment: .leading) { RoundedRectangle(cornerRadius: 2).fill(look.tint).frame(width: 3) }
                Spacer(minLength: 0)
            }
            .padding(.horizontal, PlainpostTokens.Spacing.l)
            .padding(.vertical, desktop != nil ? 7 : 10)
            // Days gone by, a step quieter.
            .opacity(isPast ? 0.72 : 1)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityIdentifier("calendar.event." + event.id)
        .accessibilityLabel(CalendarEventPopover.accessibilityLabel(event: event, calendarName: look.calendarName, calendar: model.calendar))
        .calendarEventPopover(model: model, event: event, isAnchor: isAnchor, desktop: desktop, fillsWidth: true)
    }

    private var time: some View {
        Text(timeText).font(.footnote.monospacedDigit()).foregroundStyle(.secondary)
    }

    private var timeText: String {
        guard let times = CalendarTimes.resolve(start: event.start, end: event.end, calendar: model.calendar), !times.isAllDay else { return "All day" }
        // A night's event on its second day has no start worth reading there.
        return model.calendar.isDate(times.start, inSameDayAs: day) ? CalendarText.time(times.start, calendar: model.calendar) : "Until " + CalendarText.time(times.end, calendar: model.calendar)
    }

    private func detail(_ look: CalendarEventLook) -> String {
        let status = event.response == .needsAction || event.cancelled ? CalendarEventPopover.status(event) : nil
        return [status, CalendarEventDetails.place(event), look.calendarName].compactMap { $0 }.joined(separator: " · ")
    }
}
