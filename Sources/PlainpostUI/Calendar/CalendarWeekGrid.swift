import PlainpostCalendarPresentation
import PlainpostNodeTransport
import SwiftUI

/// A row of the timed grid to scroll to. Its own type: the column rules' `ForEach` has Int IDs too,
/// and scrolling to an Int found those first, at the grid's top.
private struct HourRow: Hashable { let hour: Int }

/// Now's line in a grid's hours, to scroll to (`CalendarHoursOpening.now`).
struct CalendarNowRow: Hashable {}

/// A zero-height mark on now's line (`y` down the hours) that the hours scroll to.
struct CalendarNowMarker: View {
    let y: CGFloat

    var body: some View {
        VStack(spacing: 0) {
            Color.clear.frame(width: 1, height: max(y, 0))
            Color.clear.frame(width: 1, height: 0).id(CalendarNowRow())
        }
        .allowsHitTesting(false)
        .accessibilityHidden(true)
    }
}

extension ScrollViewProxy {
    /// Opens a grid's hours (`CalendarHoursOpening`): now a third of the way down, else the
    /// working day's hour at the top (`hour` gives that hour's scroll target).
    func scrollToOpening<ID: Hashable>(_ opening: CalendarHoursOpening, hour: (Int) -> ID) {
        switch opening {
        case .now:
            scrollTo(CalendarNowRow(), anchor: UnitPoint(x: 0, y: CalendarHoursOpening.nowFraction))
        case let .hour(value):
            scrollTo(hour(value), anchor: .top)
        }
    }
}

/// Columns on the wall-clock hours, seven for the week or three for 3 Days, on both apps. On the iPhone a swipe pages
/// to the days before or after (`CalendarPager`): an event opens its sheet, a day's header (or empty time in its
/// column) the day. On the Mac (`desktop`) the window's width shows them whole: an event opens its popover, a click or
/// a drag on empty time is a new event, and a day's header opens the day.
struct CalendarWeekGrid: View {
    @ObservedObject var model: CalendarWeekViewModel
    /// The ‹ week › row. The Mac's header has its own; the iPhone swipes, and shows the row only at the largest text
    /// sizes.
    var showsRangeRow = false
    var desktop: CalendarDesktopChrome?
    #if os(macOS)
    private let hourHeight: CGFloat = 60
    private let gutter: CGFloat = 58
    @GestureState private var draggedSlot: CalendarSlot?
    /// The event the keyboard is on, with its day: an event over several days has a block on each.
    @FocusState private var focusedBlock: String?
    /// Which block's popover.
    @State private var popoverAnchor: String?
    #else
    @Environment(\.dynamicTypeSize) private var typeSize
    /// Scaled with the text, no further than the grid's text goes (`CalendarGridTypeSize`).
    private var hourHeight: CGFloat { CalendarGridTypeSize.scaled(100, relativeTo: .body, at: typeSize) }
    private var gutter: CGFloat { CalendarGridTypeSize.scaled(46, relativeTo: .caption1, at: typeSize) }
    #endif
    /// The iPhone's all-day row: open in lanes, or folded to a count per day; open, every lane past the cap. The pages
    /// share them, so a swipe keeps the row as it was.
    @State private var allDayOpen = false
    @State private var allDayShowsAll = false

    /// Below this a window's day scrolls sideways.
    static let minimumDayWidth: CGFloat = 96
    /// How far below the top a window's scrolled-to hour line stops: room for the now chip above
    /// its label, clear of the top fade, so the first hour on screen shows its label whole.
    static let hourScrollMargin: CGFloat = 30

    /// A window's hours' scroll position: what part of the day shows, for the fades and the now chip.
    @State private var hoursViewport = CalendarHoursViewport()

    private var calendar: Calendar { model.calendar }
    private var isDesktop: Bool { desktop != nil }
    private var style: Style { isDesktop ? .desktop : .phone }

    private var showsRangeRowForTextSize: Bool {
        #if os(iOS)
        typeSize.isAccessibilitySize
        #else
        false
        #endif
    }

    var body: some View {
        VStack(spacing: 0) {
            if showsRangeRow || showsRangeRowForTextSize { CalendarRangeRow(model: model, step: model.mode.step ?? .week) }
            if isDesktop {
                desktopGrid
            } else {
                CalendarPager(model: model) { date, isCurrent in page(date, isCurrent: isCurrent) }
                    #if os(iOS)
                    .dynamicTypeSize(...CalendarGridTypeSize.cap)
                    #endif
            }
        }
        #if os(macOS)
        .onChange(of: focusedBlock) { _, block in
            desktop?.focusChanged(block.map { String($0[..<($0.lastIndex(of: "-") ?? $0.endIndex)]) })
        }
        .onChange(of: model.selectedEventID, initial: true) { _, id in
            // A programmatic selection opens the popover on the event's first day.
            guard let id, popoverAnchor?.hasPrefix(id + "-") != true,
                  let placement = model.placements.first(where: { $0.eventID == id }) else { return }
            popoverAnchor = Self.anchor(id, placement)
        }
        #endif
    }

    /// A window's week: the date on screen, with no pages beside it; a very narrow window scrolls it sideways.
    private var desktopGrid: some View {
        let days = CalendarWeekDays.days(of: model)
        let placements = model.range == .week || model.range == .threeDay ? model.placements : []
        let allDay = placements.filter { $0.allDaySpan > 0 }
        let timed = placements.filter { $0.allDaySpan == 0 }
        let events = model.pageEvents()
        return GeometryReader { geometry in
            let width = Self.gridWidth(available: geometry.size.width, gutter: gutter, minimumDayWidth: Self.minimumDayWidth, days: days.count)
            let column = Self.columnWidth(width: width, gutter: gutter, days: days.count)
            ScrollView(.horizontal) {
                VStack(spacing: 0) {
                    header(days, column: column, events: events, timed: timed, allDay: allDay)
                    allDayRow(allDay, days: days, column: column, width: width, events: events)
                    Rectangle().fill(PlainpostTokens.Palette.calendarLaneLine).frame(height: 1)
                    CalendarHoursScrollView(model: model, showsToday: showsToday(days), hourID: { HourRow(hour: $0) }, viewport: hoursViewportBinding) {
                        timedGrid(timed, days: days, column: column, width: width, events: events)
                    }
                    .modifier(DesktopHoursChrome(isDesktop: true, viewport: hoursViewport, nowChip: nowChip, columns: AnyView(columnFills(days, column: column))))
                }
                .frame(width: width)
            }
        }
    }

    /// One of the iPhone's pages: the days around `date`, from what has been read for them.
    private func page(_ date: Date, isCurrent: Bool) -> some View {
        let days = CalendarWeekDays.days(of: model, around: date)
        let interval = model.interval(for: model.range == .threeDay ? .threeDay : .week, around: date)
        let placements = interval.map(model.placements(in:)) ?? []
        let allDay = placements.filter { $0.allDaySpan > 0 }
        let timed = placements.filter { $0.allDaySpan == 0 }
        let events = model.pageEvents()
        let pending = model.pendingCreates.filter(\.slot.isAllDay).compactMap { create in
            days.firstIndex { calendar.isDate($0, inSameDayAs: create.slot.start) }.map { (day: $0, create: create) }
        }
        return GeometryReader { geometry in
            let width = geometry.size.width
            let column = Self.columnWidth(width: width, gutter: gutter, days: days.count)
            VStack(spacing: 0) {
                header(days, column: column, events: events, timed: timed, allDay: allDay)
                Rectangle().fill(PlainpostTokens.Palette.hairline).frame(height: 0.5)
                if !allDay.isEmpty || !pending.isEmpty {
                    CalendarPhoneAllDayRow(
                        model: model, placements: allDay, pending: pending, dayCount: days.count, column: column, gutter: gutter,
                        events: events, isOpen: $allDayOpen, showsAll: $allDayShowsAll
                    )
                    Rectangle().fill(PlainpostTokens.Palette.hairline).frame(height: 0.5)
                }
                CalendarHoursScrollView(model: model, isCurrent: isCurrent, showsToday: showsToday(days), hourID: { HourRow(hour: $0) }) {
                    timedGrid(timed, days: days, column: column, width: width, events: events)
                }
                .calendarBottomNavMargin()
            }
        }
        // The pages beside the one on screen are out of VoiceOver's way (and of the UI tests').
        .accessibilityElement(children: .contain)
        .accessibilityHidden(!isCurrent)
        .environment(\.calendarPageIsCurrent, isCurrent)
    }

    private func showsToday(_ days: [Date]) -> Bool {
        days.contains { calendar.isDate($0, inSameDayAs: model.now) }
    }

    /// All the days fit whenever the window can show them: overlapping events share their day.
    static func gridWidth(available: CGFloat, gutter: CGFloat, minimumDayWidth: CGFloat, days: Int = 7) -> CGFloat {
        max(available, gutter + minimumDayWidth * CGFloat(max(days, 1)))
    }

    /// A day's column: the width beside the gutter, shared by the days shown.
    static func columnWidth(width: CGFloat, gutter: CGFloat, days: Int) -> CGFloat {
        max((width - gutter) / CGFloat(max(days, 1)), 1)
    }

    /// The side a popover opens on, so that it stays in the grid: toward the room there is.
    static func popoverEdge(anchorMaxX: CGFloat, anchorMinX: CGFloat, gridWidth: CGFloat, popoverWidth: CGFloat) -> Edge {
        anchorMaxX + popoverWidth <= gridWidth || anchorMinX < popoverWidth ? .trailing : .leading
    }

    // MARK: Headers

    private func header(_ days: [Date], column: CGFloat, events: [String: NodeCalendarEvent], timed: [CalendarEventPlacement], allDay: [CalendarEventPlacement]) -> some View {
        HStack(spacing: 0) {
            Group {
                CalendarZoneButton(model: model, date: isDesktop ? model.selectedDate : days.first ?? model.selectedDate, width: gutter, isDesktop: isDesktop)
            }
            .frame(width: gutter)
            ForEach(Array(days.enumerated()), id: \.offset) { index, day in
                let isToday = calendar.isDate(day, inSameDayAs: model.now)
                // A tap on a day's header (on the Mac a click) opens it in the Day view.
                Button { openDay(day) } label: {
                    dayLabel(day, isToday: isToday, oneLine: days.count <= 3)
                        .frame(width: column, height: style.headerHeight ?? (days.count <= 3 ? 44 : 56), alignment: .center)
                        .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .modifier(DayHeaderAccessibility(
                    isDesktop: isDesktop, day: day, index: index, calendar: calendar, step: model.mode.step, model: model,
                    label: Self.columnLabel(day, index: index, events: Array(events.values), timed: timed, allDay: allDay, calendar: calendar)
                ))
            }
        }
        .background(alignment: .leading) { if isDesktop { columnFills(days, column: column) } }
    }

    /// A window's columns: today's a touch of the accent, the weekend's a shade apart, the same
    /// down the header, the all-day row and the hours.
    private func columnFills(_ days: [Date], column: CGFloat) -> some View {
        HStack(spacing: 0) {
            Color.clear.frame(width: gutter)
            ForEach(days, id: \.self) { day in
                Rectangle()
                    .fill(PlainpostTokens.Palette.calendarColumnFill(isToday: calendar.isDate(day, inSameDayAs: model.now), isWeekend: calendar.isDateInWeekend(day)))
                    .frame(width: column)
            }
        }
        .frame(width: gutter + column * CGFloat(days.count), alignment: .leading)
        .allowsHitTesting(false)
        .accessibilityHidden(true)
    }

    @ViewBuilder
    private func dayLabel(_ day: Date, isToday: Bool, oneLine: Bool) -> some View {
        if isDesktop {
            // One line per day, centred over its column: an 11 pt weekday, the date 4 pt after it,
            // today's on an accent circle.
            HStack(alignment: .center, spacing: PlainpostTokens.Spacing.xs) {
                Text(CalendarText.shortWeekday(day, calendar: calendar)).font(PlainpostTokens.Typography.calendarWeekday)
                    .foregroundStyle(PlainpostTokens.Palette.calendarDayName(isToday: isToday, isWeekend: false))
                Text(CalendarText.dayNumber(day, calendar: calendar)).font(PlainpostTokens.Typography.calendarDayNumber).monospacedDigit()
                    .foregroundStyle(isToday ? PlainpostTokens.Palette.onAccent : PlainpostTokens.Palette.primaryText)
                    .frame(minWidth: isToday ? CalendarDayHeader.todayCircle : nil, minHeight: CalendarDayHeader.todayCircle)
                    .background { if isToday { Circle().fill(PlainpostTokens.Palette.accentFill) } }
            }
        } else if oneLine {
            // Three days: "Mon 16" on one line, today's date on the accent.
            HStack(spacing: PlainpostTokens.Spacing.xs + 2) {
                Text(CalendarText.shortWeekday(day, calendar: calendar)).font(.body)
                    .foregroundStyle(isToday ? PlainpostTokens.Palette.primaryText : PlainpostTokens.Palette.secondaryText)
                CalendarDayNumberBadge(text: CalendarText.dayNumber(day, calendar: calendar), isToday: isToday, font: .body, size: 30)
            }
            .lineLimit(1)
            .minimumScaleFactor(0.7)
        } else {
            // The week: "Mo" over "16", today's date on the accent.
            VStack(spacing: 2) {
                Text(CalendarText.twoLetterWeekday(day, calendar: calendar)).font(.footnote)
                    .foregroundStyle(isToday ? PlainpostTokens.Palette.accent : PlainpostTokens.Palette.secondaryText)
                    .lineLimit(1)
                    .minimumScaleFactor(0.7)
                CalendarDayNumberBadge(text: CalendarText.dayNumber(day, calendar: calendar), isToday: isToday, font: .body, size: 30)
            }
        }
    }

    private func openDay(_ day: Date) {
        Task { await model.openDay(day) }
    }

    // MARK: All day

    /// A window's all-day row: a lane per row, an event on its lane across its days (`CalendarWeekLayout.laned`), the
    /// pills being saved below them.
    private func allDayRow(_ placements: [CalendarEventPlacement], days: [Date], column: CGFloat, width: CGFloat, events: [String: NodeCalendarEvent]) -> some View {
        let pending = model.pendingCreates.filter(\.slot.isAllDay)
        let lanes = placements.map { $0.columnIndex + 1 }.max() ?? 0
        let rows = lanes + pending.count
        let isEmpty = rows == 0 && !allDayDraftShows
        let height = CalendarAllDayBand.height(eventRows: rows, isEmpty: isEmpty)
        // Past three rows the band scrolls (as the day view's does), so the hours keep the screen.
        let band = CalendarDayAllDayBand.weekLayout(rows: rows, fullHeight: height, top: style.allDayTop, step: style.allDayStep, pillHeight: style.allDayHeight)
        return HStack(alignment: .top, spacing: 0) {
            // In the gutter, centred on the lane (or on its first row of events).
            Text("All day").font(PlainpostTokens.Typography.caption).foregroundStyle(PlainpostTokens.Palette.tertiaryText)
                .frame(width: gutter - 8, height: isEmpty ? height : CalendarAllDayBand.rowHeight + 3, alignment: .trailing)
                .padding(.trailing, PlainpostTokens.Spacing.s)
                .frame(width: gutter)
            CalendarAllDayBandScroll(
                scrolls: band.scrolls, height: band.height, rows: rows, top: style.allDayTop, step: style.allDayStep,
                revealRow: CalendarDayAllDayBand.weekRevealRow(draftShows: allDayDraftShows, eventRows: lanes, pendingRows: pending.count)
            ) {
            ZStack(alignment: .topLeading) {
                #if os(macOS)
                if let desktop, desktop.canCreate {
                    let row = geometry(days, column: column, gutter: 0)
                    CalendarSlotGestureLayer(
                        slot: { start, end, _ in row.allDay(fromX: start.x, toX: end.x) },
                        dragging: $draggedSlot,
                        ended: desktop.beginCreate
                    )
                }
                #endif
                Color.clear
                ForEach(Array(placements.enumerated()), id: \.offset) { _, placement in
                    if let event = events[placement.eventID] {
                        let edge = placement.dayIndex + placement.allDaySpan >= days.count ? style.allDayEdgeInset : 0
                        block(event, placement: placement, width: width, size: CGSize(width: column, height: style.allDayHeight), narrow: false)
                            .frame(width: max(column * CGFloat(placement.allDaySpan) - style.allDayTrim - edge, 1), height: style.allDayHeight)
                            .offset(x: column * CGFloat(placement.dayIndex) + style.allDayTrim / 2, y: style.allDayTop + CGFloat(placement.columnIndex) * style.allDayStep)
                    }
                }
                ForEach(Array(pending.enumerated()), id: \.element.id) { index, create in
                    if let day = days.firstIndex(where: { calendar.isDate($0, inSameDayAs: create.slot.start) }) {
                        CalendarSavingBlock(title: create.title)
                            .frame(width: max(column - style.allDayTrim, 1), height: style.allDayHeight)
                            .offset(x: column * CGFloat(day) + style.allDayTrim / 2, y: style.allDayTop + CGFloat(lanes + index) * style.allDayStep)
                            .accessibilityIdentifier("calendar.pending." + create.operationID)
                    }
                }
                #if os(macOS)
                if let desktop {
                    let row = geometry(days, column: column, gutter: 0)
                    if let slot = draggedSlot, slot.isAllDay, let frame = row.allDayFrame(of: slot, height: style.allDayHeight) {
                        CalendarSlotBlock(title: "New event").frame(width: frame.width, height: frame.height).offset(x: frame.minX, y: frame.minY).allowsHitTesting(false)
                    }
                    if let form = model.creator, form.prefill.isAllDay {
                        CalendarFormAnchor(
                            form: form, coordinator: model.creates, owner: model.formOwner, isKeyWindow: desktop.isKeyWindow,
                            frame: { row.allDayFrame(of: $0, height: style.allDayHeight) }, suggestions: desktop.suggestions, gridWidth: width, arrowEdge: .bottom
                        )
                    }
                }
                #endif
            }
            .frame(height: height, alignment: .topLeading)
            }
        }
        .background(alignment: .leading) { columnFills(days, column: column) }
    }

    /// A drag or an open form on the all-day row: the empty lane takes a row's height for it.
    private var allDayDraftShows: Bool {
        #if os(macOS)
        draggedSlot?.isAllDay == true || model.creator?.prefill.isAllDay == true
        #else
        false
        #endif
    }

    // MARK: Timed

    private func timedGrid(_ placements: [CalendarEventPlacement], days: [Date], column: CGFloat, width: CGFloat, events: [String: NodeCalendarEvent]) -> some View {
        let today = days.firstIndex { calendar.isDate($0, inSameDayAs: model.now) }
        return ZStack(alignment: .topLeading) {
            if isDesktop {
                columnFills(days, column: column)
            } else {
                // Empty time in a phone's column opens its day; VoiceOver opens it from the header.
                HStack(spacing: 0) {
                    Color.clear.frame(width: gutter)
                    ForEach(Array(days.enumerated()), id: \.offset) { _, day in
                        Button { openDay(day) } label: { Color.clear.contentShape(Rectangle()) }
                            .buttonStyle(.plain)
                            .frame(width: column)
                    }
                }
                .accessibilityHidden(true)
            }
            // The hours re-read the clock (the model's, as now's line does) each minute: the label now's pill would crowd hides.
            TimelineView(.everyMinute) { _ in
                let showsNow = days.contains { calendar.isDate($0, inSameDayAs: model.now) }
                hourLines(width: width, nowY: showsNow ? y(CalendarWeekLayout.minute(model.now, calendar: calendar)) : nil)
            }
            // The day rules, one at each column's leading edge.
            ForEach(0..<days.count, id: \.self) { day in
                Rectangle().fill(isDesktop ? PlainpostTokens.Palette.calendarHourLine : PlainpostTokens.Palette.hairline)
                    .frame(width: isDesktop ? 1 : 0.5, height: hourHeight * 24)
                    .offset(x: gutter + CGFloat(day) * column).accessibilityHidden(true)
            }
            CalendarHourAnchors(hourHeight: hourHeight, margin: Self.hourScrollMargin, id: { HourRow(hour: $0) })
            if today != nil {
                CalendarNowMarker(y: y(CalendarWeekLayout.minute(model.now, calendar: calendar)))
            }
            #if os(macOS)
            if let desktop, desktop.canCreate {
                let grid = geometry(days, column: column, gutter: gutter)
                CalendarSlotGestureLayer(
                    slot: { start, end, isClick in isClick ? grid.click(at: start) : grid.drag(from: start, to: end) },
                    dragging: $draggedSlot,
                    ended: desktop.beginCreate
                )
            }
            #endif
            if let today {
                // Now's red line, under the events (opaque), so it never strikes through a title;
                // its time (and the Mac's dot) are drawn over them, below. A faint line runs across
                // the days so now reads from any column, the solid one in today's.
                TimelineView(.everyMinute) { _ in
                    let nowY = y(CalendarWeekLayout.minute(model.now, calendar: calendar))
                    ZStack(alignment: .topLeading) {
                        Rectangle().fill(PlainpostTokens.Palette.now.opacity(CalendarNowTime.weekLineOpacity))
                            .frame(width: max(width - gutter, 0), height: 1)
                            .offset(x: gutter, y: nowY - 0.5)
                        Rectangle().fill(PlainpostTokens.Palette.now).frame(width: column, height: isDesktop ? 1.5 : 2)
                            .offset(x: gutter + CGFloat(today) * column, y: nowY - (isDesktop ? 0.75 : 1))
                    }
                }
                .allowsHitTesting(false)
                .accessibilityHidden(true)
            }
            ForEach(Array(placements.enumerated()), id: \.offset) { _, placement in
                if let event = events[placement.eventID] {
                    let frame = CalendarBlockFrame.timed(
                        placement, gutter: gutter, column: column, hourHeight: hourHeight, inset: style.inset, gap: style.gap,
                        heightTrim: style.heightTrim, minHeight: style.minHeight
                    )
                    block(event, placement: placement, width: width, size: frame.size, narrow: days.count > 3)
                        .frame(width: frame.width, height: frame.height)
                        // A window's: 1 pt clear of the hour lines.
                        .offset(x: frame.minX, y: frame.minY + (isDesktop ? 1 : 0))
                }
            }
            #if os(macOS)
            if let desktop {
                let grid = geometry(days, column: column, gutter: gutter)
                if let slot = draggedSlot, !slot.isAllDay, let frame = grid.frame(of: slot) {
                    CalendarSlotBlock(title: "New event").frame(width: frame.width, height: frame.height).offset(x: frame.minX, y: frame.minY).allowsHitTesting(false)
                }
                if let form = model.creator, !form.prefill.isAllDay {
                    CalendarFormAnchor(
                        form: form, coordinator: model.creates, owner: model.formOwner, isKeyWindow: desktop.isKeyWindow,
                        frame: { grid.frame(of: $0) }, suggestions: desktop.suggestions, gridWidth: width
                    )
                }
            }
            #endif
            ForEach(model.pendingCreates.filter { !$0.slot.isAllDay }) { create in
                if let index = days.firstIndex(where: { calendar.isDate($0, inSameDayAs: create.slot.start) }) {
                    let top = y(CalendarWeekLayout.minute(create.slot.start, calendar: calendar))
                    let length = y(create.slot.end.timeIntervalSince(create.slot.start) / 60)
                    CalendarSavingBlock(title: create.title)
                        .frame(width: max(column - 2 * style.inset, 1), height: max(min(length, hourHeight * 24 - top) - style.heightTrim, style.minHeight))
                        .offset(x: gutter + CGFloat(index) * column + style.inset, y: top)
                        .accessibilityIdentifier("calendar.pending." + create.operationID)
                }
            }
            if let today {
                // It moves with the clock, as the Day view's does: the time as a red pill in the
                // gutter (an hour label it would crowd hides), and where today's red line (drawn
                // under the events, above) starts, a dot on the Mac, a tick on the iPhone.
                TimelineView(.everyMinute) { _ in
                    let nowY = y(CalendarWeekLayout.minute(model.now, calendar: calendar))
                    ZStack(alignment: .topLeading) {
                        CalendarNowTime(date: model.now, calendar: calendar, width: gutter - (isDesktop ? 8 : 4))
                            .offset(y: nowY - CalendarNowTime.height / 2)
                        if isDesktop {
                            Circle().fill(PlainpostTokens.Palette.now).frame(width: 8, height: 8)
                                .offset(x: gutter + CGFloat(today) * column - 4, y: nowY - 4)
                        } else {
                            Capsule().fill(PlainpostTokens.Palette.now).frame(width: 3, height: 12)
                                .offset(x: gutter + CGFloat(today) * column, y: nowY - 6)
                        }
                    }
                }
                .allowsHitTesting(false)
                .accessibilityLabel("Current time")
                .accessibilityHidden(!isDesktop)
            }
        }
        .frame(width: width, height: hourHeight * 24)
    }

    /// What VoiceOver reads for a day: the day, and what is on it.
    static func columnLabel(
        _ day: Date, index: Int, events: [NodeCalendarEvent], timed: [CalendarEventPlacement], allDay: [CalendarEventPlacement], calendar: Calendar
    ) -> String {
        let covering = allDay.filter { index >= $0.dayIndex && index < $0.dayIndex + $0.allDaySpan } + timed.filter { $0.dayIndex == index }
        let titles = covering.compactMap { placement in events.first { $0.id == placement.eventID } }.map(CalendarText.title)
        let name = CalendarText.day(day, calendar: calendar)
        return titles.isEmpty ? name + ", nothing on" : name + ": " + titles.joined(separator: ", ")
    }

    private func y(_ minute: Double) -> CGFloat { CGFloat(minute / 60) * hourHeight }

    // MARK: Events

    /// An event's block: on the Mac a window's own, with its popover; on the iPhone the grids' shared block, the
    /// week's narrow columns showing only the title.
    @ViewBuilder
    private func block(_ event: NodeCalendarEvent, placement: CalendarEventPlacement, width gridWidth: CGFloat, size: CGSize, narrow: Bool) -> some View {
        #if os(macOS)
        if let desktop {
            let look = CalendarEventLook(event: event, model: model)
            let label = CalendarEventPopover.accessibilityLabel(event: event, calendarName: look.calendarName, calendar: calendar)
            let anchor = Self.anchor(event.id, placement)
            Button {
                guard !model.closeFormBeforeSelecting() else { return }
                popoverAnchor = anchor
                model.selectedEventID = event.id
            } label: {
                desktopBlockLabel(event, look: look, placement: placement)
            }
            .buttonStyle(.plain)
            .overlay(RoundedRectangle(cornerRadius: PlainpostTokens.Radius.tag, style: .continuous).stroke(focusedBlock == anchor ? PlainpostTokens.Palette.accent : .clear, lineWidth: 2))
            .help(label)
            .focused($focusedBlock, equals: anchor)
            .accessibilityIdentifier("calendar.event." + event.id)
            .accessibilityLabel(label)
            .accessibilitySortPriority(Double(90 - placement.dayIndex) - placement.startMinute / 1440)
            .popover(
                isPresented: Binding(get: { model.selectedEventID == event.id && popoverAnchor == anchor }, set: { if !$0 { model.selectedEventID = nil } }),
                arrowEdge: popoverEdge(placement, gridWidth: gridWidth)
            ) { desktop.popover(event) }
        } else {
            phoneBlock(event, size: size, narrow: narrow)
        }
        #else
        phoneBlock(event, size: size, narrow: narrow)
        #endif
    }

    private func phoneBlock(_ event: NodeCalendarEvent, size: CGSize, narrow week: Bool) -> some View {
        let narrow = week || CalendarBlockDetail.isNarrow(width: size.width)
        let parts = CalendarBlockDetail.parts(height: size.height, narrow: narrow)
        return CalendarEventBlock(
            event: event, model: model, showsDetail: parts.time, showsPlace: parts.place, narrow: narrow, short: size.height < 34,
            showsTitle: CalendarBlockDetail.showsTitle(width: size.width)
        )
    }

    /// The hours' lines and labels, on both apps: a quiet line on each hour (no half-hour rules), every hour labelled
    /// right-aligned in the gutter and centred on its line (`CalendarHourLabel`); the label now's pill would crowd
    /// hides.
    private func hourLines(width: CGFloat, nowY: CGFloat?) -> some View {
        VStack(spacing: 0) {
            ForEach(0..<24, id: \.self) { hour in
                ZStack(alignment: .topLeading) {
                    Rectangle().fill(isDesktop ? PlainpostTokens.Palette.calendarHourLine : PlainpostTokens.Palette.hairline)
                        .frame(height: isDesktop ? 1 : 0.5).padding(.leading, gutter)
                    // Midnight's label, at the very top, hangs below its line.
                    Text(CalendarText.hour(hour, calendar: calendar))
                        .font(isDesktop ? PlainpostTokens.Typography.caption.monospacedDigit() : .caption.monospacedDigit())
                        .foregroundStyle(.secondary)
                        .lineLimit(1)
                        .minimumScaleFactor(0.6)
                        .frame(width: gutter - (isDesktop ? 8 : 6), height: hourLabelHeight, alignment: .trailing)
                        .offset(y: CalendarHourLabel.offset(hour: hour, height: hourLabelHeight))
                        .opacity(CalendarNowTime.hourLabelOpacity(
                            labelCenterY: CGFloat(hour) * hourHeight + CalendarHourLabel.offset(hour: hour, height: hourLabelHeight) + hourLabelHeight / 2,
                            nowY: nowY
                        ))
                }
                .frame(width: width, height: hourHeight, alignment: .topLeading)
            }
        }
        .allowsHitTesting(false)
        .accessibilityHidden(true)
    }

    /// An hour label's box: a window's fixed 11 pt label's, a phone's as tall as its caption is at the text size (a
    /// fixed box shrank it).
    private var hourLabelHeight: CGFloat {
        #if os(iOS)
        CalendarGridTypeSize.scaled(CalendarHourLabel.height + 2, relativeTo: .caption1, at: typeSize)
        #else
        CalendarHourLabel.height
        #endif
    }

    private var hoursViewportBinding: Binding<CalendarHoursViewport> {
        Binding(get: { hoursViewport }, set: { hoursViewport = $0 })
    }

    /// The now chip in the gutter, at the edge now lies past ("↑ 01:47" at the top, "↓" at the
    /// bottom) while today's week shows and now is scrolled out of view. A click scrolls to now.
    /// Neutral, a grey capsule with secondary text, so it doesn't read as an error; red is kept
    /// for the now line and its time. Right-aligned with the hour labels.
    private func nowChip(_ edge: VerticalEdge) -> AnyView {
        AnyView(TimelineView(.everyMinute) { _ in
            let showsToday = CalendarWeekDays.days(of: model).contains { calendar.isDate($0, inSameDayAs: model.now) }
            let nowY = y(CalendarWeekLayout.minute(model.now, calendar: calendar))
            if showsToday, let direction = hoursViewport.nowDirection(nowY: nowY, clearance: CalendarNowTime.height / 2), (direction == .above) == (edge == .top) {
                Button {
                    model.scrollRequest = calendar.component(.hour, from: model.now)
                } label: {
                    Text(CalendarText.nowChipLabel(direction: direction, now: model.now, calendar: calendar))
                        .font(PlainpostTokens.Typography.calendarNow.monospacedDigit())
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                        .lineLimit(1)
                        .fixedSize()
                        .padding(.horizontal, 5)
                        .frame(height: 16)
                        .background(Capsule().fill(PlainpostTokens.Palette.quietTagFill))
                        // Opaque under the tint, so a label scrolled beneath doesn't show through.
                        .background(Capsule().fill(PlainpostTokens.Palette.canvas))
                        .contentShape(Capsule())
                }
                .buttonStyle(.plain)
                .help("Scroll to now")
                .accessibilityLabel(direction == .above ? "Now, above. Scroll to now" : "Now, below. Scroll to now")
                .accessibilityIdentifier("calendar.nowChip")
                .frame(width: gutter - 8, alignment: .trailing)
                .padding(edge == .top ? .top : .bottom, 4)
            }
        })
    }

    #if os(macOS)
    /// A window's event: a fill and a leading bar in its calendar's colour, the title, and when it
    /// runs on a second line once there is room. The calendar's name is left to the colour; only
    /// an unanswered invitation adds an edge, dashed.
    private func desktopBlockLabel(_ event: NodeCalendarEvent, look: CalendarEventLook, placement: CalendarEventPlacement) -> some View {
        let isTimed = placement.allDaySpan == 0
        let length = placement.endMinute - placement.startMinute
        let detailed = isTimed && length >= 35
        return VStack(alignment: .leading, spacing: 1) {
            CalendarEventTitle(title: look.title, font: PlainpostTokens.Typography.footnote.weight(.semibold), maxLines: detailed ? 2 : 1)
                .foregroundStyle(PlainpostTokens.Palette.primaryText)
            if detailed {
                if let times = CalendarTimes.resolve(start: event.start, end: event.end, calendar: calendar) {
                    Text(CalendarText.timeRange(start: times.start, end: times.end, calendar: calendar))
                        .font(PlainpostTokens.Typography.caption.monospacedDigit()).foregroundStyle(.secondary).lineLimit(1)
                }
                if look.isUnanswered || event.cancelled {
                    Text(CalendarEventPopover.status(event)).font(PlainpostTokens.Typography.tag).foregroundStyle(.secondary).lineLimit(1)
                }
            }
        }
        .padding(.leading, PlainpostTokens.Spacing.s).padding(.trailing, PlainpostTokens.Spacing.xs).padding(.vertical, isTimed && length < 24 ? 1 : 4)
        .frame(minWidth: 0, maxWidth: .infinity, minHeight: 0, maxHeight: .infinity, alignment: isTimed ? .topLeading : .leading)
        .calendarEventBlockStyle(tint: look.tint, fill: look.fill, isUnanswered: look.isUnanswered, cornerRadius: PlainpostTokens.Radius.tag, kind: isTimed ? .bar : .pill)
        .contentShape(Rectangle())
    }

    private static func anchor(_ id: String, _ placement: CalendarEventPlacement) -> String { id + "-" + String(placement.dayIndex) }

    private func popoverEdge(_ placement: CalendarEventPlacement, gridWidth: CGFloat) -> Edge {
        let column = Self.columnWidth(width: gridWidth, gutter: gutter, days: CalendarWeekDays.days(of: model).count)
        return Self.popoverEdge(
            anchorMaxX: gutter + column * CGFloat(placement.dayIndex + max(placement.allDaySpan, 1)),
            anchorMinX: gutter + column * CGFloat(placement.dayIndex), gridWidth: gridWidth, popoverWidth: 360
        )
    }

    private func geometry(_ days: [Date], column: CGFloat, gutter: CGFloat) -> CalendarGridGeometry {
        CalendarGridGeometry(gutter: gutter, columnWidth: column, hourHeight: hourHeight, days: days, calendar: calendar)
    }
    #endif

    /// The two looks of the grid: a window's roomier blocks and a phone's tight ones.
    struct Style: Equatable {
        /// A block's gap from its column's rules, and between overlapping blocks side by side.
        var inset: CGFloat
        var gap: CGFloat
        var heightTrim: CGFloat
        var minHeight: CGFloat
        var allDayHeight: CGFloat
        var allDayStep: CGFloat
        var allDayTop: CGFloat
        var allDayTrim: CGFloat
        /// More room at the window's trailing edge for a pill that runs into the last day.
        var allDayEdgeInset: CGFloat = 0
        var headerHeight: CGFloat?

        static let phone = Style(
            inset: 1.5, gap: 1.5, heightTrim: 1, minHeight: 16, allDayHeight: 22, allDayStep: 25, allDayTop: 4, allDayTrim: 3,
            headerHeight: nil
        )
        static let desktop = Style(
            inset: 2.5, gap: 5, heightTrim: 2, minHeight: 15, allDayHeight: 22, allDayStep: 25, allDayTop: 3, allDayTrim: 8, allDayEdgeInset: 4,
            headerHeight: CalendarDayHeader.height
        )
    }
}

/// The iPhone's all-day row, over a week's, three days' or a day's hours: folded (the default) it says how many
/// all-day events each day has; open, each event is a bar on its lane across its days (`CalendarWeekLayout.laned`), at
/// most `CalendarAllDayLanes.cap` lanes and a "+N more" row that opens the rest. The gutter's chevrons fold and open it.
struct CalendarPhoneAllDayRow: View {
    @ObservedObject var model: CalendarWeekViewModel
    /// Laned: `columnIndex` is the lane.
    let placements: [CalendarEventPlacement]
    /// Pills being saved, by day: a lane each, after the events'.
    let pending: [(day: Int, create: CalendarPendingCreate)]
    let dayCount: Int
    let column: CGFloat
    let gutter: CGFloat
    let events: [String: NodeCalendarEvent]
    @Binding var isOpen: Bool
    @Binding var showsAll: Bool

    private var style: CalendarWeekGrid.Style { .phone }

    var body: some View {
        HStack(alignment: .top, spacing: 0) {
            CalendarAllDayToggle(isOpen: isOpen) { isOpen.toggle(); if !isOpen { showsAll = false } }
                .frame(width: gutter, height: 32)
            if isOpen { lanes } else { folded }
        }
    }

    /// A chip per day with its count; a tap anywhere on it opens the row.
    private var folded: some View {
        let counts = zip(CalendarWeekLayout.allDayCounts(placements, days: dayCount), pendingCounts).map { $0 + $1 }
        return Button { isOpen = true } label: {
            HStack(spacing: 0) {
                ForEach(Array(counts.enumerated()), id: \.offset) { _, count in
                    Group {
                        if count > 0 {
                            // "3 events" where it fits, else "3" (never "3 ev…"); from the leading edge in a wide column.
                            ViewThatFits(in: .horizontal) {
                                Text(CalendarAllDayLanes.countLabel(count))
                                Text(String(count))
                            }
                            .font(.footnote.weight(.semibold))
                            .foregroundStyle(PlainpostTokens.Palette.primaryText)
                            .lineLimit(1)
                            .padding(.horizontal, wide ? 8 : 4)
                            .frame(maxWidth: .infinity, minHeight: 24, alignment: wide ? .leading : .center)
                            .background(PlainpostTokens.Palette.quietTagFill, in: RoundedRectangle(cornerRadius: 6, style: .continuous))
                            .padding(.horizontal, 2)
                        } else {
                            Color.clear
                        }
                    }
                    .frame(width: column, height: 32)
                }
            }
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityHidden(true)
    }

    /// Three days' or a day's column: room for the count's words, read from the leading edge as the bars are.
    private var wide: Bool { column >= 90 }

    private var pendingCounts: [Int] {
        (0..<max(dayCount, 0)).map { day in pending.filter { $0.day == day }.count }
    }

    /// The bars, lane by lane, capped; past `scrollsPast` lanes the open row scrolls.
    @ViewBuilder
    private var lanes: some View {
        let eventLanes = placements.map { $0.columnIndex + 1 }.max() ?? 0
        let shown = CalendarAllDayLanes.shown(placements, extraLanes: pending.count, showsAll: showsAll)
        let rows = shown.lanes + (shown.hidden > 0 ? 1 : 0)
        let height = 2 * style.allDayTop + CGFloat(rows) * style.allDayStep - (style.allDayStep - style.allDayHeight)
        let content = ZStack(alignment: .topLeading) {
            Color.clear
            ForEach(Array(placements.enumerated()), id: \.offset) { _, placement in
                if placement.columnIndex < shown.lanes, let event = events[placement.eventID] {
                    let frame = CalendarBlockFrame.allDay(placement, column: column, inset: style.allDayTrim / 2, top: style.allDayTop, step: style.allDayStep, height: style.allDayHeight)
                    CalendarEventBlock(event: event, model: model, showsDetail: false, isAllDay: true)
                        .frame(width: frame.width, height: frame.height)
                        .offset(x: frame.minX, y: frame.minY)
                }
            }
            ForEach(Array(pending.enumerated()), id: \.offset) { index, item in
                if eventLanes + index < shown.lanes {
                    CalendarSavingBlock(title: item.create.title)
                        .frame(width: max(column - style.allDayTrim, 1), height: style.allDayHeight)
                        .offset(x: column * CGFloat(item.day) + style.allDayTrim / 2, y: style.allDayTop + CGFloat(eventLanes + index) * style.allDayStep)
                        .calendarIdentifier("calendar.pending." + item.create.operationID)
                }
            }
            if shown.hidden > 0 {
                Button { showsAll = true } label: {
                    Text("+\(shown.hidden) more")
                        .font(.footnote)
                        .foregroundStyle(.secondary)
                        .frame(maxWidth: .infinity, maxHeight: .infinity)
                        .background(PlainpostTokens.Palette.quietTagFill, in: RoundedRectangle(cornerRadius: 6, style: .continuous))
                        .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .frame(width: max(column * CGFloat(dayCount) - style.allDayTrim, 1), height: style.allDayHeight)
                .offset(x: style.allDayTrim / 2, y: style.allDayTop + CGFloat(shown.lanes) * style.allDayStep)
                .accessibilityLabel("\(shown.hidden) more all-day events")
                .calendarIdentifier("calendar.allDay.more")
            }
        }
        .frame(width: column * CGFloat(dayCount), height: height, alignment: .topLeading)
        if shown.lanes > CalendarAllDayLanes.scrollsPast {
            ScrollView(.vertical) { content }
                .scrollIndicators(.visible)
                .frame(height: style.allDayTop + (CGFloat(CalendarAllDayLanes.scrollsPast) + 0.5) * style.allDayStep)
                .calendarIdentifier("calendar.week.allDay.scroll")
        } else {
            content
        }
    }
}

/// A day's header opens the day, on both apps. On the Mac it reads as the day; on the iPhone, with what is on it, and
/// it carries the moves to the days before and after (the swipe's, for VoiceOver).
private struct DayHeaderAccessibility: ViewModifier {
    let isDesktop: Bool
    let day: Date
    let index: Int
    let calendar: Calendar
    let step: CalendarRangeStep?
    let model: CalendarWeekViewModel
    /// The day and what is on it (`CalendarWeekGrid.columnLabel`).
    let label: String

    @ViewBuilder
    func body(content: Content) -> some View {
        if isDesktop {
            content
                .help("Open " + CalendarText.day(day, calendar: calendar))
                .accessibilityLabel(CalendarText.day(day, calendar: calendar))
                .accessibilityHint("Opens the day")
                .accessibilityIdentifier("calendar.week.day.\(index)")
        } else {
            content
                .accessibilityLabel(label)
                .accessibilityHint("Opens the day")
                .calendarIdentifier("calendar.week.day.\(index)")
                .calendarStepActions(model: model, step: step)
        }
    }
}

extension View {
    /// The swipe's moves as VoiceOver actions: the days, three days or week before and after.
    @ViewBuilder
    func calendarStepActions(model: CalendarWeekViewModel, step: CalendarRangeStep?) -> some View {
        if let step {
            accessibilityAction(named: step.previousTitle) { Task { await model.move(step, by: -1) } }
                .accessibilityAction(named: step.nextTitle) { Task { await model.move(step, by: 1) } }
        } else {
            self
        }
    }
}

/// A window's hours as they scroll: 12 pt fades where more hours lie above or below the part of the day on screen
/// (`viewport`, which the hours' scroll view writes), and the now chip at the edge now lies past. A phone's hours take
/// none of it.
private struct DesktopHoursChrome: ViewModifier {
    let isDesktop: Bool
    let viewport: CalendarHoursViewport
    let nowChip: (VerticalEdge) -> AnyView
    /// The columns' fills, carried into the fades so today's tint runs to the lane.
    let columns: AnyView

    @ViewBuilder
    func body(content: Content) -> some View {
        #if os(macOS)
        if isDesktop {
            content
                .overlay(alignment: .topLeading) { CalendarScrollFade(edge: .top, columns: columns).opacity(viewport.hasMoreAbove ? 1 : 0) }
                .overlay(alignment: .bottomLeading) { CalendarScrollFade(edge: .bottom, columns: columns).opacity(viewport.hasMoreBelow ? 1 : 0) }
                .overlay(alignment: .topLeading) { nowChip(.top) }
                .overlay(alignment: .bottomLeading) { nowChip(.bottom) }
        } else {
            content
        }
        #else
        content
        #endif
    }
}

/// The all-day band over a window's hours: a 24 pt lane while nothing is in it (still read as a
/// lane, with its label in the gutter and a hairline under it), a 25 pt row per event (a 22 pt
/// pill).
enum CalendarAllDayBand {
    static let emptyHeight: CGFloat = 24
    static let rowHeight: CGFloat = 25

    static func height(eventRows: Int, isEmpty: Bool) -> CGFloat {
        isEmpty ? emptyHeight : max(30, CGFloat(eventRows) * rowHeight + 6)
    }
}

/// The week's all-day lane as it shows: whole, or (past three rows) a scrolling window of `height` onto it. A row the
/// band must show (`revealRow`: a drag's or a form's draft on the first row, a pill being saved below the events)
/// scrolls into view when it appears. The lane's own content may ignore touches (the phone's pills); the scroll view
/// still takes the swipe.
private struct CalendarAllDayBandScroll<Content: View>: View {
    let scrolls: Bool
    let height: CGFloat
    let rows: Int
    let top: CGFloat
    let step: CGFloat
    let revealRow: Int?
    @ViewBuilder let content: () -> Content

    var body: some View {
        if scrolls {
            ScrollViewReader { proxy in
                ScrollView(.vertical) {
                    content()
                        .background(alignment: .topLeading) {
                            // Row anchors for `scrollTo`: the pills are placed by offset, which `scrollTo` doesn't see.
                            VStack(spacing: 0) {
                                Color.clear.frame(height: top).id(-1)
                                ForEach(0..<max(rows, 1), id: \.self) { row in Color.clear.frame(height: step).id(row) }
                            }
                            .accessibilityHidden(true)
                        }
                }
                .scrollIndicators(.visible)
                .frame(height: height)
                .contentShape(Rectangle())
                .accessibilityIdentifier("calendar.week.allDay.scroll")
                .onChange(of: revealRow, initial: true) { _, row in
                    guard let row else { return }
                    // The first row from the band's very top (its inset above the pills too).
                    if row == 0 { proxy.scrollTo(-1, anchor: .top) } else { proxy.scrollTo(row, anchor: .bottom) }
                }
            }
        } else {
            content()
        }
    }
}

/// An hour label's place in a window's week: an 11 pt label in a box this tall, centred on its
/// hour's line; midnight's, at the grid's top edge, hangs below its line instead of being cut off.
enum CalendarHourLabel {
    static let height: CGFloat = 14

    static func offset(hour: Int, height: CGFloat = height) -> CGFloat { hour == 0 ? 0 : -height / 2 }
}

/// The day header over a window's week: one line per day, an 11 pt "Mon" beside an 18 pt "2",
/// 40 pt, so with the empty all-day lane under it the band above the hours is 64 pt.
enum CalendarDayHeader {
    static let height: CGFloat = 40
    static let todayCircle: CGFloat = 28
}

/// Now's time in a grid's hour gutter: a small red pill with white digits, right-aligned with
/// the hour labels and centred on now's line. An hour label the pill would touch or crowd
/// (closer than `labelGap`) hides while now is there, as Apple's Calendar does: the pill reads
/// the time in its place (r11 panel: the 20:00 label stepped aside sat jammed against 20:03).
struct CalendarNowTime: View {
    static let height: CGFloat = 16
    /// The faint now line across the week's other days.
    static let weekLineOpacity: Double = 0.25
    /// The least air between the pill and an hour label that shows.
    static let labelGap: CGFloat = 4

    /// Whether an hour label centred at `labelCenterY` shows beside the pill on `nowY`: 1, or
    /// 0 when it would come within `labelGap` of the pill.
    static func hourLabelOpacity(labelCenterY: CGFloat, nowY: CGFloat?) -> Double {
        guard let nowY else { return 1 }
        let clearance = height / 2 + CalendarHourLabel.height / 2 + labelGap
        return abs(labelCenterY - nowY) < clearance ? 0 : 1
    }

    let date: Date
    let calendar: Calendar
    let width: CGFloat

    var body: some View {
        Text(CalendarText.time(date, calendar: calendar))
            .font(PlainpostTokens.Typography.calendarNow.monospacedDigit())
            .foregroundStyle(.white)
            .lineLimit(1)
            .minimumScaleFactor(0.7)
            .padding(.horizontal, PlainpostTokens.Spacing.xs)
            .frame(height: Self.height)
            .background(PlainpostTokens.Palette.now, in: Capsule())
            .frame(width: width, height: Self.height, alignment: .trailing)
            .accessibilityHidden(true)
    }
}

/// A 12 pt fade from the work area into the hours, where more of the day lies past that edge.
private struct CalendarScrollFade: View {
    let edge: VerticalEdge
    let columns: AnyView

    var body: some View {
        let start: UnitPoint = edge == .top ? .top : .bottom, end: UnitPoint = edge == .top ? .bottom : .top
        ZStack(alignment: .leading) {
            LinearGradient(colors: [PlainpostTokens.Palette.canvas, PlainpostTokens.Palette.canvas.opacity(0)], startPoint: start, endPoint: end)
            columns.mask(LinearGradient(colors: [.black, .clear], startPoint: start, endPoint: end))
        }
            .frame(height: CalendarHoursViewport.fadeHeight)
            .allowsHitTesting(false)
            .accessibilityHidden(true)
    }
}
