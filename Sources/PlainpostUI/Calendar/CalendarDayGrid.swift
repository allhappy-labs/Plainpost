import PlainpostCalendarPresentation
import PlainpostNodeTransport
import SwiftUI

/// What the Mac's window adds to the shared Day, Week and Agenda views: popovers in place of the
/// iPhone's sheets, and the click that opens the form in place. Nil on the iPhone.
struct CalendarDesktopChrome {
    /// False for a cached calendar that can't make events.
    var canCreate: Bool
    /// A click on empty time: the shell decides whether it is a create.
    var beginCreate: (CalendarSlot) -> Void
    var isKeyWindow: () -> Bool
    var suggestions: RecipientSuggestionProvider
    /// An event's details, for its popover.
    var popover: (NodeCalendarEvent) -> AnyView
    /// The event the keyboard is on in the week, for the window's keys.
    var focusChanged: (String?) -> Void = { _ in }

    /// The edge an event's popover opens from. A row as wide as the window (the agenda's) opens
    /// below it, so the popover stays inside the window; a block in a column opens beside it.
    static func popoverEdge(fillsWidth: Bool) -> Edge {
        fillsWidth ? .bottom : .trailing
    }
}

extension View {
    /// The Mac's popover for an event, from the view that shows it; on the iPhone the shell's sheet
    /// shows it instead.
    @ViewBuilder
    func calendarEventPopover(
        model: CalendarWeekViewModel, event: NodeCalendarEvent, isAnchor: Bool, desktop: CalendarDesktopChrome?, fillsWidth: Bool = false
    ) -> some View {
        #if os(macOS)
        if let desktop {
            popover(isPresented: Binding(
                get: { isAnchor && model.selectedEventID == event.id },
                set: { if !$0 { model.selectedEventID = nil } }
            ), arrowEdge: CalendarDesktopChrome.popoverEdge(fillsWidth: fillsWidth)) { desktop.popover(event) }
        } else {
            self
        }
        #else
        self
        #endif
    }

    /// Room under the scrolling content for the iPhone's floating nav.
    @ViewBuilder
    func calendarBottomNavMargin() -> some View {
        #if os(iOS)
        contentMargins(.bottom, MobileBottomNav.reservedHeight + 16, for: .scrollContent)
        #else
        self
        #endif
    }
}

/// One day as a scrolling hour grid. On the iPhone it sits under its week's strip, which stays put while a swipe pages
/// the day's timeline (`CalendarPager`); a window's Day view is the one day its title names.
struct CalendarDayGrid: View {
    @ObservedObject var model: CalendarWeekViewModel
    /// The ‹ day › row. The Mac's header has its own; the iPhone swipes, and shows the row only at the largest text
    /// sizes, where the strip doesn't fit.
    var showsRangeRow = false
    var desktop: CalendarDesktopChrome?
    #if os(macOS)
    @ScaledMetric(relativeTo: .body) private var hourHeight: CGFloat = 60
    @ScaledMetric(relativeTo: .caption) private var gutter: CGFloat = 58
    #else
    /// Scaled with the text, no further than the grid's text goes (`CalendarGridTypeSize`).
    private var hourHeight: CGFloat { CalendarGridTypeSize.scaled(100, relativeTo: .body, at: typeSize) }
    private var gutter: CGFloat { CalendarGridTypeSize.scaled(46, relativeTo: .caption1, at: typeSize) }
    #endif
    /// One all-day row: a pill with one line of its title.
    @ScaledMetric(relativeTo: .caption) private var allDayRowHeight: CGFloat = 26
    @Environment(\.dynamicTypeSize) private var typeSize
    /// The iPhone's all-day row, as the week's: folded or open, and open past its cap.
    @State private var allDayOpen = false
    @State private var allDayShowsAll = false

    private var calendar: Calendar { model.calendar }

    private var showsRangeRowForTextSize: Bool {
        #if os(iOS)
        typeSize.isAccessibilitySize
        #else
        false
        #endif
    }

    var body: some View {
        VStack(spacing: 0) {
            if showsRangeRow || showsRangeRowForTextSize { CalendarRangeRow(model: model, step: .day) }
            #if os(macOS)
            page(model.selectedDate, isCurrent: true)
            #else
            // The phone's day picker.
            if !typeSize.isAccessibilitySize { CalendarWeekStrip(model: model, gutter: gutter) }
            Rectangle().fill(PlainpostTokens.Palette.hairline).frame(height: 0.5)
            CalendarPager(model: model) { date, isCurrent in page(date, isCurrent: isCurrent) }
                .dynamicTypeSize(...CalendarGridTypeSize.cap)
            #endif
        }
    }

    /// A day's page: its all-day events over its hours.
    private func page(_ day: Date, isCurrent: Bool) -> some View {
        let placements = model.dayPlacements(day)
        let events = model.pageEvents()
        return GeometryReader { geometry in
            VStack(spacing: 0) {
                allDay(placements.filter { $0.allDaySpan > 0 }, day: day, width: geometry.size.width, events: events)
                CalendarHoursScrollView(
                    model: model, isCurrent: isCurrent, showsToday: calendar.isDate(day, inSameDayAs: model.now),
                    reopensOn: calendar.startOfDay(for: day), hourID: { DayHourRow(index: row(forHour: $0, day: day)) }
                ) {
                    grid(placements.filter { $0.allDaySpan == 0 }, day: day, events: events)
                }
                .calendarBottomNavMargin()
            }
        }
        .accessibilityElement(children: .contain)
        .accessibilityHidden(!isCurrent)
        .environment(\.calendarPageIsCurrent, isCurrent)
    }

    /// The row that reads this hour: on a DST day the two part ways.
    private func row(forHour hour: Int, day: Date) -> Int {
        let hours = CalendarDayLayout.hours(of: day, calendar: calendar)
        return hours.firstIndex { calendar.component(.hour, from: $0.date) >= hour } ?? 0
    }

    @ViewBuilder
    private func allDay(_ placements: [CalendarEventPlacement], day: Date, width: CGFloat, events: [String: NodeCalendarEvent]) -> some View {
        let pending = model.pendingCreates.filter { $0.slot.isAllDay && $0.slot.start <= day && day < $0.slot.end || $0.slot.isAllDay && calendar.isDate($0.slot.start, inSameDayAs: day) }
        if !placements.isEmpty || !pending.isEmpty {
            #if os(macOS)
            // A row per event, each its own height (a block fills what it's given, and the band would otherwise
            // share the day's height with the hours); past three the band scrolls, so the hours keep the screen.
            let band = CalendarDayAllDayBand.layout(rows: placements.count + pending.count, rowHeight: allDayRowHeight)
            let rows = VStack(spacing: CalendarDayAllDayBand.spacing) {
                ForEach(placements, id: \.eventID) { placement in
                    if let event = model.events.first(where: { $0.id == placement.eventID }) {
                        CalendarEventBlock(event: event, model: model, showsDetail: false, desktop: desktop, isAllDay: true)
                            .frame(height: allDayRowHeight)
                    }
                }
                ForEach(pending) { create in
                    CalendarSavingBlock(title: create.title)
                        .frame(height: allDayRowHeight)
                        .accessibilityIdentifier("calendar.pending." + create.operationID)
                }
            }
            Group {
                if band.scrolls {
                    ScrollView { rows }
                        .scrollIndicators(.visible)
                        .frame(height: band.height)
                        .accessibilityIdentifier("calendar.day.allDay.scroll")
                } else {
                    rows.frame(height: band.height)
                }
            }
            .padding(.horizontal, PlainpostTokens.Spacing.m)
            .padding(.vertical, PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs)
            // Only under a band that shows: with none, the header's own rule is the one line.
            Divider()
            #else
            // The week's row, one day wide: a lane per event.
            CalendarPhoneAllDayRow(
                model: model, placements: CalendarWeekLayout.laned(placements), pending: pending.map { (day: 0, create: $0) }, dayCount: 1,
                column: max(width - gutter, 1), gutter: gutter, events: events, isOpen: $allDayOpen, showsAll: $allDayShowsAll
            )
            Rectangle().fill(PlainpostTokens.Palette.hairline).frame(height: 0.5)
            #endif
        }
    }

    private func grid(_ placements: [CalendarEventPlacement], day: Date, events: [String: NodeCalendarEvent]) -> some View {
        let hours = CalendarDayLayout.hours(of: day, calendar: calendar)
        let height = hourHeight * CGFloat(hours.count)
        let isToday = calendar.isDate(day, inSameDayAs: model.now)
        return GeometryReader { geometry in
            let column = max(geometry.size.width - gutter - 8, 1)
            ZStack(alignment: .topLeading) {
                TimelineView(.everyMinute) { _ in
                    let nowY: CGFloat? = calendar.isDate(day, inSameDayAs: model.now)
                        ? y(CalendarDayLayout.minute(model.now, day: day, calendar: calendar)) : nil
                    hourRows(hours, nowY: nowY)
                }
                if isToday {
                    CalendarNowMarker(y: y(CalendarDayLayout.minute(model.now, day: day, calendar: calendar)))
                }
                // Empty time, under the events: a tap (a click on the Mac) is thirty minutes there.
                // No drag: it fights the scrolling. VoiceOver reads the hours.
                if desktop?.canCreate ?? true {
                    ForEach(0..<(hours.count * 2), id: \.self) { index in
                        let minute = Double(index) * 30
                        let slot = CalendarDayLayout.slot(atMinute: minute, day: day, calendar: calendar)
                        let time = CalendarText.time(slot.start, calendar: calendar)
                        Button { begin(slot) } label: { Color.clear.contentShape(Rectangle()) }
                            .buttonStyle(.plain)
                            .frame(width: column, height: hourHeight / 2)
                            .offset(x: gutter, y: y(minute))
                            .accessibilityLabel("New event at \(time)")
                            .calendarIdentifier("calendar.slot.\(time)")
                            .accessibilityHidden(index % 2 == 1)
                    }
                }
                if isToday {
                    // Now's red line, under the events (opaque), so it never strikes through a
                    // title; its dot and its time are drawn over them, below.
                    TimelineView(.everyMinute) { _ in
                        Rectangle().fill(PlainpostTokens.Palette.now).frame(width: column, height: desktop != nil ? 1.5 : 2)
                            .offset(x: gutter, y: y(CalendarDayLayout.minute(model.now, day: day, calendar: calendar)) - (desktop != nil ? 0.75 : 1))
                    }
                    .allowsHitTesting(false)
                    .accessibilityHidden(true)
                }
                ForEach(placements, id: \.eventID) { placement in
                    if let event = events[placement.eventID] {
                        let frame = CalendarBlockFrame.timed(
                            placement, gutter: gutter, column: column, hourHeight: hourHeight, inset: 1.5, gap: 3, heightTrim: 2,
                            minHeight: 22, dayHeight: height
                        )
                        let narrow = desktop == nil && CalendarBlockDetail.isNarrow(width: frame.width)
                        let parts = CalendarBlockDetail.parts(height: frame.height, narrow: narrow)
                        CalendarEventBlock(event: event, model: model, showsDetail: parts.time, desktop: desktop, showsPlace: parts.place, narrow: narrow, short: frame.height < 34)
                            .frame(width: frame.width, height: frame.height)
                            .offset(x: frame.minX, y: frame.minY)
                    }
                }
                ForEach(model.pendingCreates.filter { !$0.slot.isAllDay && calendar.isDate($0.slot.start, inSameDayAs: day) }) { create in
                    let start = CalendarDayLayout.minute(create.slot.start, day: day, calendar: calendar)
                    CalendarSavingBlock(title: create.title)
                        .frame(width: column - 3, height: max(y(create.slot.end.timeIntervalSince(create.slot.start) / 60) - 2, 22))
                        .offset(x: gutter, y: y(start))
                        .accessibilityIdentifier("calendar.pending." + create.operationID)
                }
                #if os(macOS)
                if let desktop, let form = model.creator, !form.prefill.isAllDay {
                    CalendarFormAnchor(
                        form: form, coordinator: model.creates, owner: model.formOwner, isKeyWindow: desktop.isKeyWindow,
                        frame: { frame(of: $0, column: column, day: day) }, suggestions: desktop.suggestions,
                        gridWidth: geometry.size.width, arrowEdge: .bottom
                    )
                }
                #endif
                if isToday {
                    TimelineView(.everyMinute) { _ in
                        // The week's now: the time in red in the gutter, and where the red line starts a dot on the
                        // Mac, a tick on the iPhone.
                        let nowY = y(CalendarDayLayout.minute(model.now, day: day, calendar: calendar))
                        ZStack(alignment: .topLeading) {
                            CalendarNowTime(date: model.now, calendar: calendar, width: gutter - (desktop != nil ? 6 : 4))
                                .offset(y: nowY - CalendarNowTime.height / 2)
                            if desktop != nil {
                                Circle().fill(PlainpostTokens.Palette.now).frame(width: 8, height: 8)
                                    .offset(x: gutter - 4, y: nowY - 4)
                            } else {
                                Capsule().fill(PlainpostTokens.Palette.now).frame(width: 3, height: 12)
                                    .offset(x: gutter, y: nowY - 6)
                            }
                        }
                        .allowsHitTesting(false)
                        .accessibilityElement(children: .ignore)
                        .accessibilityLabel("Current time")
                    }
                }
            }
            .frame(width: geometry.size.width, height: height, alignment: .topLeading)
        }
        .frame(height: height)
        // Room above the first hour for its label, which sits up on its line.
        .padding(.top, Self.hourLabelRoom)
        // What the scroll view brings into view: outside the reader, where it can find them.
        // Each starts the label's room above its hour, so the label at the top isn't cut off.
        .background(alignment: .top) {
            VStack(spacing: 0) {
                ForEach(0..<hours.count, id: \.self) { hour in
                    Color.clear.frame(height: hourHeight).id(DayHourRow(index: hour))
                }
            }
            .accessibilityHidden(true)
        }
        .accessibilityElement(children: .contain)
        .accessibilityLabel(CalendarText.day(day, calendar: calendar))
        .calendarIdentifier("calendar.day.grid")
    }

    /// Each hour's label and line; the label now's pill would crowd hides.
    private func hourRows(_ hours: [CalendarDayLayout.HourRow], nowY: CGFloat?) -> some View {
        // One stack, so the rows sit at their offsets rather than in a column.
        ZStack(alignment: .topLeading) {
        ForEach(Array(hours.enumerated()), id: \.offset) { _, row in
            HStack(alignment: .top, spacing: 0) {
                Text(CalendarText.hour(calendar.component(.hour, from: row.date), calendar: calendar))
                    .font(Self.hourFont)
                    .foregroundStyle(.secondary)
                    .lineLimit(1)
                    .minimumScaleFactor(0.6)
                    .frame(width: gutter - 6, alignment: .trailing)
                    .padding(.trailing, PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs)
                    .offset(y: -Self.hourLabelLift)
                    .opacity(CalendarNowTime.hourLabelOpacity(labelCenterY: y(row.minute), nowY: nowY))
                Rectangle().fill(desktop != nil ? PlainpostTokens.Palette.calendarHourLine : PlainpostTokens.Palette.hairline).frame(height: desktop != nil ? 1 : 0.5)
            }
            .offset(y: y(row.minute))
            .accessibilityHidden(true)
        }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
    }

    private func begin(_ slot: CalendarSlot) {
        if let desktop { desktop.beginCreate(slot) } else { model.beginCreate(slot) }
    }

    /// A timed slot's place on this day, for the form; nil on another day.
    private func frame(of slot: CalendarSlot, column: CGFloat, day: Date) -> CGRect? {
        guard !slot.isAllDay, calendar.isDate(slot.start, inSameDayAs: day) else { return nil }
        let start = CalendarDayLayout.minute(slot.start, day: day, calendar: calendar)
        let height = max(y(slot.end.timeIntervalSince(slot.start) / 60) - 2, 22)
        return CGRect(x: gutter, y: y(start), width: column - 3, height: height)
    }

    private func y(_ minute: Double) -> CGFloat { CGFloat(minute / 60) * hourHeight }

    /// How far an hour's label rises above its line, and the room kept above an hour scrolled to
    /// the top for it.
    static let hourLabelLift: CGFloat = 6
    static let hourLabelRoom: CGFloat = 10
    #if os(macOS)
    /// The week's hour labels' size, in a window.
    static let hourFont = PlainpostTokens.Typography.caption.monospacedDigit()
    #else
    static let hourFont = Font.caption.monospacedDigit()
    #endif
}

/// A row of the day's hours to scroll to: its own type, so a scroll never lands on the slots' Int IDs.
private struct DayHourRow: Hashable { let index: Int }

/// An event on a grid: tapping it opens its sheet, or on the Mac its popover.
/// The grids' look: a tinted fill under a 3 pt bar, the title semibold in primary, when it runs
/// under it in secondary, and where under that once there is room; an all-day event is a filled pill.
struct CalendarEventBlock: View {
    let event: NodeCalendarEvent
    @ObservedObject var model: CalendarWeekViewModel
    let showsDetail: Bool
    var desktop: CalendarDesktopChrome?
    var isAllDay = false
    /// Where (a place, or a call), under the time.
    var showsPlace = false
    /// A week's narrow column on the iPhone: the title alone, smaller, wrapped as the column allows (inside a word
    /// when it must).
    var narrow = false
    /// Too short for the usual padding: the title keeps to the top.
    var short = false
    /// Too narrow for a title to read (three or more at once in a week's column): the colour alone. VoiceOver still
    /// reads it, and a tap still opens it.
    var showsTitle = true

    #if os(macOS)
    private var titleFont: Font { PlainpostTokens.Typography.footnote.weight(.semibold) }
    private static let detailFont = PlainpostTokens.Typography.caption.monospacedDigit()
    #else
    private var titleFont: Font {
        if narrow { return .caption2.weight(.medium) }
        return isAllDay ? .footnote.weight(.semibold) : .subheadline.weight(.semibold)
    }
    private static let detailFont = Font.caption.monospacedDigit()
    #endif

    var body: some View {
        let look = CalendarEventLook(event: event, model: model)
        Button {
            if desktop != nil, model.closeFormBeforeSelecting() { return }
            model.selectedEventID = event.id
        } label: {
            VStack(alignment: .leading, spacing: 1) {
                Text(look.title).font(titleFont).foregroundStyle(PlainpostTokens.Palette.primaryText)
                    .lineLimit(isAllDay ? 1 : narrow ? nil : showsDetail ? 2 : nil)
                    .opacity(showsTitle ? 1 : 0)
                if showsDetail, let range = timeRange {
                    Text(range).font(Self.detailFont).foregroundStyle(.secondary).lineLimit(1)
                }
                // A place, never a call's link: the details' Join button is the call.
                if showsPlace, let place = CalendarEventDetails.place(event) {
                    Label {
                        Text(place)
                    } icon: {
                        Image(systemName: CalendarBlockDetail.placeIcon(place)).imageScale(.small)
                    }
                    .labelStyle(CalendarPlaceLabelStyle())
                    .font(Self.detailFont).foregroundStyle(.secondary).lineLimit(1)
                }
                if showsDetail, look.isUnanswered || event.cancelled {
                    Text(CalendarEventPopover.status(event)).font(Self.detailFont).foregroundStyle(.secondary).lineLimit(1)
                }
            }
            .padding(.leading, isAllDay ? 8 : narrow ? 5 : 9)
            .padding(.trailing, narrow ? 1 : PlainpostTokens.Spacing.xs)
            .padding(.vertical, short ? (narrow ? 1 : 2) : narrow ? 3 : PlainpostTokens.Spacing.xs)
            // Exactly the block's frame, whatever the title would take: the block clips it at its own edges.
            .frame(minWidth: 0, maxWidth: .infinity, minHeight: 0, maxHeight: .infinity, alignment: isAllDay ? .leading : .topLeading)
            .clipped()
            .calendarEventBlockStyle(tint: look.tint, fill: look.fill, isUnanswered: look.isUnanswered, cornerRadius: isAllDay ? 5 : 4, kind: isAllDay ? .pill : .bar)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .calendarIdentifier("calendar.event." + event.id)
        .accessibilityLabel(CalendarEventPopover.accessibilityLabel(event: event, calendarName: look.calendarName, calendar: model.calendar))
        .calendarEventPopover(model: model, event: event, isAnchor: true, desktop: desktop)
    }

    private var timeRange: String? {
        guard let times = CalendarTimes.resolve(start: event.start, end: event.end, calendar: model.calendar) else { return nil }
        return CalendarText.timeRange(start: times.start, end: times.end, calendar: model.calendar)
    }
}

/// A block's place: a small icon, tight beside the text.
private struct CalendarPlaceLabelStyle: LabelStyle {
    func makeBody(configuration: Configuration) -> some View {
        HStack(spacing: 3) { configuration.icon; configuration.title }
    }
}

/// A create on its way: dashed, until the event is read back.
struct CalendarSavingBlock: View {
    let title: String
    var body: some View {
        Text("Saving… " + title)
            .font(.caption.weight(.semibold))
            .lineLimit(2)
            .padding(PlainpostTokens.Spacing.xs)
            .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
            .overlay(RoundedRectangle(cornerRadius: PlainpostTokens.Radius.control).stroke(PlainpostTokens.Palette.accent, style: StrokeStyle(lineWidth: 1, dash: [4, 3])))
    }
}

/// ‹ range ›: moves by a day or a week. Works at every text size, where the strip doesn't fit.
struct CalendarRangeRow: View {
    @ObservedObject var model: CalendarWeekViewModel
    let step: CalendarRangeStep

    var body: some View {
        HStack {
            Button { Task { await model.move(step, by: -1) } } label: { Label(step.previousTitle, systemImage: "chevron.left") }
                .accessibilityIdentifier("calendar.previous")
            Spacer(minLength: 4)
            Text(CalendarText.rangeLabel(step, selected: model.selectedDate, calendar: model.calendar))
                .font(.subheadline.weight(.medium)).multilineTextAlignment(.center)
                .accessibilityIdentifier("calendar.range")
            Spacer(minLength: 4)
            Button { Task { await model.move(step, by: 1) } } label: { Label(step.nextTitle, systemImage: "chevron.right") }
                .accessibilityIdentifier("calendar.next")
        }
        .labelStyle(.iconOnly)
        .buttonStyle(.borderless)
        .frame(minHeight: 44)
        .padding(.horizontal, PlainpostTokens.Spacing.l)
    }
}

/// The seven days of the selected week: a tap picks one. On the iPhone the zone sits in the hours' gutter beside them,
/// the chosen day filled, today's date in the accent (filled when chosen, else outlined).
struct CalendarWeekStrip: View {
    @ObservedObject var model: CalendarWeekViewModel
    /// The hours' gutter under it, for the zone (the iPhone's).
    var gutter: CGFloat = 0

    var body: some View {
        let calendar = model.calendar
        HStack(spacing: 0) {
            #if os(iOS)
            CalendarZoneButton(model: model, date: model.selectedDate, width: gutter)
            #endif
            ForEach(CalendarWeekDays.days(of: model), id: \.self) { day in
                let isSelected = calendar.isDate(day, inSameDayAs: model.selectedDate)
                let isToday = calendar.isDate(day, inSameDayAs: model.now)
                Button { Task { await model.selectDay(day) } } label: {
                    VStack(spacing: PlainpostTokens.Spacing.xxs) {
                        Text(weekday(day, calendar: calendar)).font(Self.weekdayFont)
                            .foregroundStyle(weekdayColor(isToday: isToday, isSelected: isSelected))
                            .lineLimit(1)
                            .minimumScaleFactor(0.7)
                        number(day, calendar: calendar, isToday: isToday, isSelected: isSelected)
                    }
                    .frame(maxWidth: .infinity, minHeight: 44)
                    .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .accessibilityLabel(CalendarText.day(day, calendar: calendar))
                .accessibilityAddTraits(isSelected ? .isSelected : [])
                .accessibilityIdentifier("calendar.strip.\(calendar.component(.weekday, from: day))")
                .calendarStepActions(model: model, step: .day)
            }
        }
        #if os(macOS)
        .padding(.horizontal, PlainpostTokens.Spacing.s)
        #endif
        .padding(.vertical, PlainpostTokens.Spacing.xs)
        // Its days keep their own identifiers inside the Mac's calendar.
        .accessibilityElement(children: .contain)
    }

    #if os(macOS)
    /// A window's strip reads as the week's header: an 11 pt weekday over an 18 pt date, the
    /// selected day on the filled accent.
    private static let weekdayFont = PlainpostTokens.Typography.calendarWeekday

    private func weekdayColor(isToday: Bool, isSelected: Bool) -> Color {
        isToday ? PlainpostTokens.Palette.accent : PlainpostTokens.Palette.secondaryText
    }

    private func number(_ day: Date, calendar: Calendar, isToday: Bool, isSelected: Bool) -> some View {
        Text(CalendarText.dayNumber(day, calendar: calendar))
            .font(PlainpostTokens.Typography.calendarDayNumber).monospacedDigit()
            .foregroundStyle(isSelected ? PlainpostTokens.Palette.onAccent : isToday ? PlainpostTokens.Palette.accent : PlainpostTokens.Palette.primaryText)
            .frame(width: 30, height: 30)
            .background(isSelected ? PlainpostTokens.Palette.accentFill : .clear, in: Circle())
    }
    #else
    private static let weekdayFont = Font.footnote

    private func weekdayColor(isToday: Bool, isSelected: Bool) -> Color {
        isSelected ? PlainpostTokens.Palette.primaryText : PlainpostTokens.Palette.secondaryText
    }

    private func number(_ day: Date, calendar: Calendar, isToday: Bool, isSelected: Bool) -> some View {
        CalendarDayNumberBadge(text: CalendarText.dayNumber(day, calendar: calendar), isToday: isToday, isSelected: isSelected, font: .body, size: 32, outlined: true)
    }
    #endif

    /// "Mo" in a phone's strip, "Mon" across a window.
    private func weekday(_ day: Date, calendar: Calendar) -> String {
        #if os(macOS)
        CalendarText.shortWeekday(day, calendar: calendar)
        #else
        CalendarText.twoLetterWeekday(day, calendar: calendar)
        #endif
    }
}

/// The day view's all-day band, on both apps: a row per event up to `maxVisibleRows`; with more, the band shows half
/// of the next row and scrolls, so however many all-day events (or however large the text) the hours keep the screen.
enum CalendarDayAllDayBand {
    static let maxVisibleRows = 3
    static let spacing: CGFloat = 3

    /// The band's height for `rows` rows of `rowHeight`, and whether it scrolls.
    static func layout(rows: Int, rowHeight: CGFloat) -> (height: CGFloat, scrolls: Bool) {
        guard rows > maxVisibleRows else {
            let shown = CGFloat(max(rows, 0))
            return (shown * rowHeight + max(shown - 1, 0) * spacing, false)
        }
        let shown = CGFloat(maxVisibleRows)
        return (shown * rowHeight + shown * spacing + rowHeight / 2, true)
    }

    /// The week's all-day band, capped the same way: its rows sit `step` apart from `top`, each a `pillHeight` pill,
    /// and `fullHeight` is what the band takes with every row. Past `maxVisibleRows` it shows three rows and half of
    /// the next pill and scrolls, so a week full of holidays doesn't push the hours off the window.
    static func weekLayout(rows: Int, fullHeight: CGFloat, top: CGFloat, step: CGFloat, pillHeight: CGFloat) -> (height: CGFloat, scrolls: Bool) {
        guard rows > maxVisibleRows else { return (fullHeight, false) }
        return (min(fullHeight, top + CGFloat(maxVisibleRows) * step + pillHeight / 2), true)
    }

    /// The week band's row to bring into view: a draft (a drag, an open form) sits on the first row; a pill being
    /// saved goes below the events, the newest last. Nil when nothing new shows.
    static func weekRevealRow(draftShows: Bool, eventRows: Int, pendingRows: Int) -> Int? {
        if draftShows { return 0 }
        return pendingRows > 0 ? eventRows + pendingRows - 1 : nil
    }
}
