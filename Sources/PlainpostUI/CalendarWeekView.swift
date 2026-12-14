import PlainpostCalendarPresentation
import SwiftUI
import PlainpostAccountRuntime
import PlainpostNodeTransport

#if os(macOS)
struct CalendarWorkspace: View {
    @StateObject private var model: CalendarWeekViewModel
    var openSettings: () -> Void
    var openThread: ((String, String) -> Void)?
    var selection: CalendarEventSelection?
    var backToThread: (() -> Void)?
    var suggestions: RecipientSuggestionProvider?
    var commands: CalendarWorkspaceCommands?
    init(authority: any AccountCalendar, appDataRoot: URL, clock: @escaping () -> Date = Date.init, openSettings: @escaping () -> Void, openThread: ((String, String) -> Void)? = nil, selection: CalendarEventSelection? = nil, backToThread: (() -> Void)? = nil, creates: CalendarCreateCoordinator? = nil, suggestions: RecipientSuggestionProvider? = nil, commands: CalendarWorkspaceCommands? = nil) {
        _model = StateObject(wrappedValue: CalendarWeekViewModel(service: authority, clock: clock, files: CalendarDeviceFiles(appDataRoot: appDataRoot), creates: creates, timeZonePreference: .standard))
        self.suggestions = suggestions; self.commands = commands
        self.openSettings = openSettings; self.openThread = openThread; self.selection = selection; self.backToThread = backToThread
    }
    var body: some View {
        CalendarWeekView(model: model, openSettings: openSettings, openThread: openThread, selection: selection, backToThread: backToThread, suggestions: suggestions, commands: commands)
    }
}

/// The root view's handle on the week on screen, for its keys.
@MainActor
final class CalendarWorkspaceCommands {
    weak var model: CalendarWeekViewModel?
    /// The event the keyboard is on.
    var focusedEventID: String?

    func perform(_ command: CalendarKeyCommand) {
        // The week stays put behind an open form.
        guard let model, model.creator == nil else { return }
        switch command {
        case .newEvent: model.beginCreateAtNextHalfHour()
        case .today: model.goToToday()
        case .next: if let step = model.mode.step { Task { await model.move(step, by: 1) } }
        case .previous: if let step = model.mode.step { Task { await model.move(step, by: -1) } }
        case .openSelected: model.openSelectedEvent(focusedEventID: focusedEventID)
        case let .mode(mode): Task { await model.switchMode(mode) }
        }
    }
}

/// The open form's block in the week and the popover it anchors. The popover stays on the slot
/// the form opened on while the block follows the times being edited.
struct CalendarFormAnchor: View {
    @ObservedObject var form: CalendarEventCreateModel
    @ObservedObject var coordinator: CalendarCreateCoordinator
    let owner: ObjectIdentifier
    let isKeyWindow: () -> Bool
    let frame: (CalendarSlot) -> CGRect?
    let suggestions: RecipientSuggestionProvider
    let gridWidth: CGFloat
    /// Nil: toward the room there is.
    var arrowEdge: Edge?
    @State private var presented = false

    private var current: CalendarSlot { .init(start: form.draft.start, end: form.draft.end, isAllDay: form.draft.isAllDay) }
    private var opened: CalendarSlot { .init(start: form.prefill.start, end: form.prefill.end, isAllDay: form.prefill.isAllDay) }

    var body: some View {
        ZStack(alignment: .topLeading) {
            if form.draft.isAllDay == form.prefill.isAllDay, let block = frame(current) {
                CalendarSlotBlock(title: form.draft.title.isEmpty ? "New event" : form.draft.title)
                    .frame(width: block.width, height: block.height)
                    .offset(x: block.minX, y: block.minY)
                    .allowsHitTesting(false)
                    .accessibilityHidden(true)
            }
            // Off this week there is nothing to point at: the form waits for its week.
            if let anchor = frame(opened) {
            Color.clear
                .frame(width: anchor.width, height: anchor.height)
                .popover(isPresented: Binding(get: { presented && form.isOpen && coordinator.formOwner == owner }, set: { if !$0 { form.cancel() } }), arrowEdge: arrowEdge ?? CalendarWeekGrid.popoverEdge(anchorMaxX: anchor.maxX, anchorMinX: anchor.minX, gridWidth: gridWidth, popoverWidth: CalendarEventForm.width + 20)) {
                    CalendarEventForm(model: form, suggestions: suggestions)
                }
                // A popover presented in the anchor's first update never shows, and C may be
                // scrolling the anchor into view just then.
                .task(id: form.id) {
                    try? await Task.sleep(for: .milliseconds(80))
                    if isKeyWindow() { coordinator.claimForm(owner: owner) }
                    presented = true
                }
                .offset(x: anchor.minX, y: anchor.minY)
                .allowsHitTesting(false)
                .accessibilityIdentifier("calendar.create.anchor")
            }
        }
    }
}

/// Holds the hosting window weakly for key-window filtering.
final class CalendarHostWindow {
    weak var window: NSWindow?
}

/// Records the window that hosts the calendar week.
private struct CalendarHostWindowReader: NSViewRepresentable {
    let host: CalendarHostWindow
    func makeNSView(context: Context) -> NSView { Reader(host: host) }
    func updateNSView(_ nsView: NSView, context: Context) { host.window = nsView.window }
    final class Reader: NSView {
        let host: CalendarHostWindow
        init(host: CalendarHostWindow) { self.host = host; super.init(frame: .zero) }
        required init?(coder: NSCoder) { nil }
        override func viewDidMoveToWindow() { super.viewDidMoveToWindow(); host.window = window }
    }
}

/// Observes the editor itself, so Cancel, Discard and Save close the sheet as
/// soon as editing ends rather than on the week view's next unrelated update.
private struct CalendarEditorSheet: View {
    @ObservedObject var editor: CalendarEventEditorViewModel
    let closed: () -> Void
    var body: some View {
        CalendarEventEditorView(model: editor)
            .onChange(of: editor.isEditing) { _, editing in if !editing { closed() } }
    }
}

struct CalendarWeekView: View {
    @ObservedObject var model: CalendarWeekViewModel
    var openSettings: () -> Void = {}
    var canConfigure = true
    var openThread: ((String, String) -> Void)?
    var selection: CalendarEventSelection?
    var backToThread: (() -> Void)?
    var suggestions: RecipientSuggestionProvider?
    var commands: CalendarWorkspaceCommands?
    @Environment(\.scenePhase) private var scenePhase
    @State private var eventPopoverClosedAt: Date?
    @State private var fallbackSuggestions = RecipientSuggestionProvider(contacts: .unavailable(), correspondents: { [] })
    @State private var hostWindow = CalendarHostWindow()
    @AppStorage(CalendarViewMode.storageKey) private var storedMode = CalendarViewMode.standard
    @State private var showsOverview = false
    @State private var showsOptions = false
    /// The width the Ask panel covers on the trailing side.
    @Environment(\.mailboxTrailingOverlayInset) private var trailingOverlayInset
    /// The title bar band the controls sit in (`mailTitleBarBand()`), 0 outside it.
    @Environment(\.mailTitleBarInset) private var titleBarInset
    /// Where the controls start in the window, to keep clear of the traffic lights in the band.
    @State private var controlsMinX: CGFloat = 0

    /// How far below the top a scrolled-to hour's line stops (`CalendarWeekGrid.hourScrollMargin`).
    static var hourScrollMargin: CGFloat { CalendarWeekGrid.hourScrollMargin }

    var body: some View {
        VStack(spacing: 0) {
            controls
            Divider()
            CalendarStatusLines(model: model, openSettings: canConfigure ? openSettings : nil)
            switch model.mode {
            case .week, .threeDay: CalendarWeekGrid(model: model, showsRangeRow: false, desktop: desktop)
            case .month: CalendarMonthGrid(model: model, desktop: desktop)
            case .day: CalendarDayGrid(model: model, showsRangeRow: false, desktop: desktop)
            case .agenda: CalendarAgendaList(model: model, desktop: desktop)
            }
        }
        // The agenda and the month have no time to point at, nor the day grid an all-day row: the form opens
        // under the header.
        .overlay(alignment: .topTrailing) {
            if model.mode == .agenda || model.mode == .month || model.mode == .day && model.creator?.prefill.isAllDay == true {
                CalendarConversationFormAnchor(coordinator: model.creates, suggestions: formSuggestions, owner: model.formOwner)
            }
        }
        // The Ask panel lies over the trailing side. The calendar lays out in the width beside
        // it, so the week's days divide that width and no column hides under the panel; the
        // panel's scroll margin is then not wanted here.
        .contentMargins(.trailing, 0, for: .scrollContent)
        .padding(.trailing, trailingOverlayInset)
        .background(PlainpostTokens.Palette.canvas)
        .accessibilityIdentifier("calendar.week")
        .sheet(isPresented: Binding(get: { model.editor != nil }, set: { if !$0 { model.editor?.cancel() } })) {
            if let editor = model.editor {
                CalendarEditorSheet(editor: editor) { Task { await model.editorDidClose() } }
            }
        }
        .task {
            model.mode = storedMode
            await model.start(selection: selection)
        }
        .onChange(of: model.mode) { _, mode in storedMode = mode }
        // A form opened on another day (C late at night, Ask Mail) brings its day into the Day view.
        .onChange(of: model.creator.map(ObjectIdentifier.init)) { _, _ in
            guard model.mode == .day, let form = model.creator, !model.calendar.isDate(form.prefill.start, inSameDayAs: model.selectedDate) else { return }
            Task { await model.selectDay(form.prefill.start) }
        }
        .onAppear {
            commands?.model = model
            model.windowOwner = commands.map { ObjectIdentifier($0) }
        }
        .onChange(of: model.selectedEventID) { old, new in
            if old != nil, new == nil { eventPopoverClosedAt = Date() }
        }
        // Try again from Mail or another week: the form's week first.
        .onChange(of: model.creates.formWeekRequest, initial: true) { _, date in
            guard let date, hostWindow.window?.isKeyWindow != false else { return }
            model.creates.formWeekRequest = nil
            model.show(date)
        }
        .onChange(of: model.creates.openRequest, initial: true) { _, request in
            guard let request else { return }
            model.creates.openRequest = nil
            model.open(request)
        }
        .onDisappear { model.stop() }
        .onChange(of: scenePhase) { _, phase in if phase == .active { Task { await model.resume() } } }
        .onChange(of: model.timezoneID) { _, _ in Task { await model.load(refresh: true) } }
        .onReceive(NotificationCenter.default.publisher(for: .NSSystemTimeZoneDidChange)) { _ in model.deviceTimeZoneChanged() }
        .background(CalendarHostWindowReader(host: hostWindow))
        .onReceive(NotificationCenter.default.publisher(for: NSWindow.didBecomeKeyNotification)) { notification in
            guard Self.refreshesOnKey(notification.object as AnyObject?, host: hostWindow.window) else { return }
            Task { await model.resume() }
        }
        .focusSection()
    }

    /// The window's popovers, clicks and drags, for the shared Day, Week and Agenda views.
    private var desktop: CalendarDesktopChrome {
        CalendarDesktopChrome(
            canCreate: canConfigure, beginCreate: beginCreateFromSlot, isKeyWindow: { [hostWindow] in hostWindow.window?.isKeyWindow == true },
            suggestions: formSuggestions, popover: { event in AnyView(popover(for: event)) },
            focusChanged: { [commands] id in commands?.focusedEventID = id }
        )
    }

    private func popover(for event: NodeCalendarEvent) -> some View {
        let look = CalendarEventLook(event: event, model: model)
        return CalendarEventPopover(
            event: event, calendarName: look.calendarName, calendar: model.calendar, tint: look.tint, account: look.account,
            openThread: openThread, edit: { model.edit(event) },
            backToThread: backToThread, responses: model.responses(for: event), answering: model.answering(event),
            openEmail: model.linkedMessageID(for: event).flatMap { messageID in openThread.map { open in { open("", messageID) } } }
        )
    }

    /// Only the window hosting this calendar becoming key is a foregrounding
    /// refresh; other windows, panels and sheets are not.
    static func refreshesOnKey(_ window: AnyObject?, host: AnyObject?) -> Bool {
        guard let window, let host else { return false }
        return window === host
    }
    /// One row in the window's title bar band, as the mail list's header is, every control 28 pt and on the traffic
    /// lights' centre line: the title (a click opens the month's overview) on the leading side; ‹ Today ›, the view
    /// switcher, then the calendars and New event on the trailing side, in groups `CalendarHeaderMetrics.groupSpacing`
    /// apart. A narrow window turns the switcher into a menu, then keeps only the arrows; the title truncates last.
    private var controls: some View {
        HStack(spacing: CalendarHeaderMetrics.groupSpacing) {
            if let backToThread {
                Button(action: backToThread) {
                    HStack(spacing: PlainpostTokens.Spacing.xs) {
                        Image(systemName: "chevron.left").font(MailHeaderMetrics.iconFont)
                        Text("Thread").font(MailHeaderMetrics.tabFont)
                    }
                    .padding(.horizontal, PlainpostTokens.Spacing.s)
                    .frame(height: MailHeaderMetrics.controlSize)
                    .contentShape(Rectangle())
                }
                .buttonStyle(.plainpostIcon(.tile))
                .help("Back to thread")
                .accessibilityLabel("Back to thread")
                .accessibilityIdentifier("calendar.backToThread")
            }
            titleButton
                .layoutPriority(1)
            Spacer(minLength: 0)
            ViewThatFits(in: .horizontal) {
                trailingControls(switcher: .segments, showsToday: true)
                trailingControls(switcher: .menu, showsToday: true)
                trailingControls(switcher: .menu, showsToday: false)
            }
        }
        .frame(height: CalendarHeaderMetrics.controlHeight)
        .padding(.leading, Self.controlsLeadingPadding(titleBarInset: titleBarInset, minX: controlsMinX))
        .padding(.trailing, CalendarHeaderMetrics.trailingPadding)
        .padding(.top, MailHeaderMetrics.topPadding(titleBarInset: titleBarInset))
        .padding(.bottom, MailHeaderMetrics.bottomPadding)
        .onGeometryChange(for: CGFloat.self, of: { $0.frame(in: .global).minX }) { controlsMinX = $0 }
        .accessibilityElement(children: .contain).accessibilitySortPriority(100)
    }

    /// "November 2026 ⌄": the view's span in the page's title weight, its year quieter on the same baseline, on a
    /// header tile that stays lit while the overview is open.
    private var titleButton: some View {
        let title = CalendarHeaderTitle.make(mode: model.mode, selected: model.selectedDate, calendar: model.calendar)
        return Button { showsOverview.toggle() } label: {
            HStack(spacing: CalendarHeaderMetrics.chevronSpacing) {
                // Short month names before the title truncates.
                ViewThatFits(in: .horizontal) {
                    titleText(title)
                    titleText(CalendarHeaderTitle.make(mode: model.mode, selected: model.selectedDate, calendar: model.calendar, compact: true))
                }
                // The style's grey, primary under the pointer.
                Image(systemName: "chevron.down")
                    .font(CalendarHeaderMetrics.chevronFont)
            }
            .padding(.horizontal, CalendarHeaderMetrics.titleHorizontalPadding)
            .frame(height: CalendarHeaderMetrics.controlHeight)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plainpostIcon(.tile, isSelected: showsOverview))
        .help("Show the month overview")
        .accessibilityLabel(title.spoken)
        // What the view shows, read with the title (and by `Scripts/measure-calendar.swift` to see a step land).
        .accessibilityValue(rangeText)
        .accessibilityAddTraits(.isHeader)
        .accessibilityHint("Shows the month overview")
        .accessibilityIdentifier("calendar.title")
        .popover(isPresented: $showsOverview, arrowEdge: .bottom) {
            // The iPhone's card, in the popover: a day shows it in the view on screen.
            CalendarMonthOverviewCard(model: model, floats: false) { showsOverview = false }
        }
    }

    private func titleText(_ title: CalendarHeaderTitle) -> some View {
        HStack(alignment: .firstTextBaseline, spacing: CalendarHeaderMetrics.yearSpacing) {
            Text(title.title)
                .font(CalendarHeaderMetrics.titleFont)
                .foregroundStyle(PlainpostTokens.Palette.primaryText)
                .truncationMode(.tail)
            Text(title.year)
                .font(CalendarHeaderMetrics.yearFont)
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .fixedSize()
        }
        .lineLimit(1)
    }

    /// The days on screen, said in full: the week's or three days', the day, the month, or where the agenda starts.
    private var rangeText: String {
        model.mode.step.map { CalendarText.rangeLabel($0, selected: model.selectedDate, calendar: model.calendar) }
            ?? "From " + CalendarText.day(model.selectedDate, calendar: model.calendar)
    }

    /// The trailing groups: ‹ Today ›, the view switcher, the calendars and New event.
    private func trailingControls(switcher: CalendarHeaderSwitcherStyle, showsToday: Bool) -> some View {
        HStack(spacing: CalendarHeaderMetrics.groupSpacing) {
            CalendarHeaderNavigation(
                step: model.mode.step, showsToday: showsToday,
                today: { model.goToToday() },
                move: { step, by in Task { await model.move(step, by: by) } }
            )
            modeSwitcher(switcher)
            HStack(spacing: MailHeaderMetrics.iconSpacing) {
                optionsButton
                if canConfigure {
                    Button { model.beginCreateAtNextHalfHour() } label: { PlainpostIconGlyph(systemImage: "plus") }
                        .buttonStyle(.plainpostIcon(.tile))
                        .help("New event (C)")
                        .accessibilityLabel("New event")
                        .accessibilityIdentifier("calendar.newEvent")
                }
            }
        }
        .fixedSize()
    }

    private var modeBinding: Binding<CalendarViewMode> {
        Binding(get: { model.mode }, set: { mode in Task { await model.switchMode(mode) } })
    }

    /// Day · 3 Days · Week · Month · Agenda: the app's one segmented control at the header's height, or, narrow, the
    /// chosen view's title opening a menu of all five.
    @ViewBuilder
    private func modeSwitcher(_ style: CalendarHeaderSwitcherStyle) -> some View {
        switch style {
        case .segments:
            // The app's one segmented control: the chosen view raised in neutral, not an accent block.
            PlainpostSegmentedControl(
                options: CalendarViewMode.allCases,
                selection: modeBinding,
                height: CalendarHeaderMetrics.controlHeight,
                title: \.title,
                identifier: { "calendar.mode.\($0.rawValue)" },
                help: { "\($0.title) (\($0.key.uppercased()))" }
            )
            .accessibilityLabel("View")
            .accessibilityIdentifier("calendar.mode")
        case .menu:
            Menu {
                Picker("View", selection: modeBinding) {
                    ForEach(CalendarViewMode.allCases) { mode in
                        Text(mode.title).tag(mode)
                    }
                }
                .pickerStyle(.inline)
            } label: {
                HStack(spacing: CalendarHeaderMetrics.chevronSpacing) {
                    Text(model.mode.title).font(CalendarHeaderMetrics.segmentFont)
                    Image(systemName: "chevron.up.chevron.down").font(CalendarHeaderMetrics.chevronFont)
                }
                .foregroundStyle(PlainpostTokens.Palette.primaryText)
                .padding(.horizontal, PlainpostSegmentedMetrics.segmentHorizontalPadding)
                .frame(height: CalendarHeaderMetrics.controlHeight - 2 * PlainpostSegmentedMetrics.inset)
                .plainpostSegmentTrack(height: CalendarHeaderMetrics.controlHeight)
                .contentShape(Rectangle())
            }
            .menuStyle(.button)
            .buttonStyle(.plain)
            .menuIndicator(.hidden)
            .fixedSize()
            .help("View: \(model.mode.title)")
            .accessibilityLabel("View")
            .accessibilityValue(model.mode.title)
            .accessibilityIdentifier("calendar.mode")
        }
    }

    /// Where the row starts: in the title bar band, the title's tile where every header's first control does
    /// (`MailHeaderMetrics.firstControlX`, in window points, wherever the row's own edge `minX` is), so its text lands on
    /// `firstTextX` with the wordmark's and a search field's; elsewhere (under the band, or well clear of the traffic
    /// lights beside a pinned drawer) its text 16 pt in.
    static func controlsLeadingPadding(titleBarInset: CGFloat, minX: CGFloat) -> CGFloat {
        let standard = CalendarHeaderMetrics.standardTextInset - CalendarHeaderMetrics.titleHorizontalPadding
        guard titleBarInset > 0 else { return standard }
        return MailHeaderMetrics.leadingInset(headerMinX: minX, target: MailHeaderMetrics.firstControlX, minimum: standard)
    }
    /// The calendars shown, declined events and the time zone, behind one quiet glyph.
    private var optionsButton: some View {
        Button { showsOptions.toggle() } label: { PlainpostIconGlyph(systemImage: "line.3.horizontal.decrease") }
            .buttonStyle(.plainpostIcon(.tile, isSelected: showsOptions))
            .help("Calendars and time zone")
            .accessibilityLabel("Calendars")
            .accessibilityIdentifier("calendar.calendars")
            .popover(isPresented: $showsOptions, arrowEdge: .bottom) { options }
    }
    private var options: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs) {
            // The same choice as the picker over the hours' gutter: "" follows the device.
            Picker("Time zone", selection: Binding(get: { model.usesDeviceTimeZone ? "" : model.timezoneID }, set: { model.chooseTimeZone($0.isEmpty ? nil : $0) })) {
                Text("Device · " + TimeZone.current.identifier).tag("")
                ForEach(CalendarTimeZoneList.identifiers, id: \.self) { Text($0).tag($0) }
            }
            .pickerStyle(.menu)
            .accessibilityIdentifier("calendar.timezone")
            Divider()
            Text("Calendars").font(PlainpostTokens.Typography.sectionHeader).foregroundStyle(.secondary)
            let collections = model.connections.flatMap { connection in connection.calendars.map { CalendarToggleEntry(connection: connection.id, calendar: $0) } }
            if collections.isEmpty {
                Text("No calendars connected").font(.callout).foregroundStyle(.secondary)
            }
            // One toggle per account's calendar: two accounts may share a calendar ID (P7-u2).
            ForEach(collections) { entry in
                let collection = entry.calendar
                Toggle(isOn: Binding(
                    get: { model.isCalendarVisible(connectionID: entry.connection, calendarID: collection.id) },
                    set: { model.setCalendar($0, connectionID: entry.connection, calendarID: collection.id) })) {
                    HStack(spacing: PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs) {
                        Circle().fill(Self.color(collection.color)).frame(width: 8, height: 8).accessibilityHidden(true)
                        Text(collection.name).lineLimit(1)
                    }
                }
                .toggleStyle(.checkbox)
                .accessibilityLabel(collection.name)
                .accessibilityIdentifier("calendar.visible." + collection.id)
            }
            Toggle("Show declined", isOn: $model.showDeclined).toggleStyle(.checkbox)
            Divider()
            HStack {
                Button("Refresh") { Task { await model.load(refresh: true) } }.help("Refresh calendar")
                Spacer(minLength: 8)
                if canConfigure {
                    Button("Calendar Settings…") { showsOptions = false; openSettings() }
                }
            }
            .buttonStyle(.borderless)
        }
        .padding(PlainpostTokens.Spacing.l)
        .frame(width: 300)
    }
    /// The click that closes an event's popover only closes it.
    private func beginCreateFromSlot(_ slot: CalendarSlot) {
        guard CalendarSlotGestureRules.startsCreate(popoverClosedAt: eventPopoverClosedAt, now: Date()) else { return }
        model.beginCreate(slot)
    }
    private var formSuggestions: RecipientSuggestionProvider { suggestions ?? fallbackSuggestions }
    static func color(_ hex: String?) -> Color { CalendarEventColor.color(hex) }
}

/// The Mac calendar header's measures: one control height for every control in it (the title's tile, ‹ Today ›, the
/// switcher's track, the glyph tiles), the band's own (`MailHeaderMetrics.controlSize`), so they share a centre line
/// with the traffic lights.
enum CalendarHeaderMetrics {
    static let controlHeight: CGFloat = MailHeaderMetrics.controlSize
    /// Between the header's groups: the title, ‹ Today ›, the switcher, the glyphs.
    static let groupSpacing: CGFloat = 12
    static let trailingPadding: CGFloat = 12
    /// The title's text inside its tile: where an icon button's glyph sits in its own, so the title's text starts on
    /// `MailHeaderMetrics.firstTextX` when the tile starts on `firstControlX`.
    static let titleHorizontalPadding: CGFloat = MailHeaderMetrics.firstTextX - MailHeaderMetrics.firstControlX
    /// The title's text off the window's band (under it, beside a pinned drawer).
    static let standardTextInset: CGFloat = 16
    /// The sheet title's 17 pt: a page's 20 pt crowded the band's 14 pt tabs and 28 pt controls.
    static let titleFont = PlainpostTokens.Typography.sheetTitle
    static let yearFont = PlainpostTokens.Typography.sheetTitle.weight(.regular)
    static let yearSpacing: CGFloat = 5
    static let chevronSpacing: CGFloat = 5
    static let chevronFont = PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xxs, weight: .semibold)
    /// ‹ and ›: a step under the tiles' 14 pt glyphs, so Today leads the group.
    static let arrowFont = PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xs, weight: .semibold)
    static let arrowWidth: CGFloat = 26
    static let segmentFont = Font.system(size: PlainpostSegmentedMetrics.titleSize, weight: .medium)
}

/// How the header shows the view switcher: all five segments, or (narrow) the chosen view opening a menu.
enum CalendarHeaderSwitcherStyle {
    case segments, menu
}

/// ‹ Today ›: one control on the switcher's grey track, so the two read as one family. Today keeps its place whatever
/// the view; the arrows go where there is no step (the agenda), and Today goes before them in a narrow window (T still
/// works).
private struct CalendarHeaderNavigation: View {
    let step: CalendarRangeStep?
    let showsToday: Bool
    let today: () -> Void
    let move: (CalendarRangeStep, Int) -> Void

    var body: some View {
        HStack(spacing: 0) {
            if let step {
                arrow("chevron.left", title: step.previousTitle, key: "K", id: "calendar.previous") { move(step, -1) }
            }
            if showsToday || step == nil {
                Button(action: today) {
                    Text("Today")
                        .font(CalendarHeaderMetrics.segmentFont)
                        .lineLimit(1)
                        .fixedSize()
                        .padding(.horizontal, PlainpostSegmentedMetrics.segmentHorizontalPadding)
                        .frame(maxHeight: .infinity)
                }
                .buttonStyle(CalendarHeaderSegmentStyle())
                .help("Today (T)")
                .accessibilityLabel("Today")
                .accessibilityIdentifier("calendar.today")
            }
            if let step {
                arrow("chevron.right", title: step.nextTitle, key: "J", id: "calendar.next") { move(step, 1) }
            }
        }
        .plainpostSegmentTrack(height: CalendarHeaderMetrics.controlHeight)
        .fixedSize()
        .accessibilityElement(children: .contain)
    }

    private func arrow(_ systemImage: String, title: String, key: String, id: String, action: @escaping () -> Void) -> some View {
        Button(action: action) {
            Image(systemName: systemImage)
                .font(CalendarHeaderMetrics.arrowFont)
                .frame(width: CalendarHeaderMetrics.arrowWidth)
                .frame(maxHeight: .infinity)
        }
        .buttonStyle(CalendarHeaderSegmentStyle())
        .help("\(title) (\(key))")
        .accessibilityLabel(title)
        .accessibilityIdentifier(id)
    }
}

/// A segment that acts rather than chooses (‹ Today ›): secondary on the track, primary on a hover tile under the
/// pointer, a step darker while pressed. A chosen segment's raised face is the switcher's (`PlainpostSegmentButtonStyle`).
struct CalendarHeaderSegmentStyle: ButtonStyle {
    func makeBody(configuration: Configuration) -> some View {
        Face(configuration: configuration)
    }

    private struct Face: View {
        let configuration: Configuration
        @State private var isHovered = false
        @Environment(\.isEnabled) private var isEnabled

        var body: some View {
            let shape = RoundedRectangle(cornerRadius: PlainpostSegmentedMetrics.radius - PlainpostSegmentedMetrics.inset, style: .continuous)
            let state = HoverTileState.resolve(pressed: configuration.isPressed && isEnabled, hovered: isHovered && isEnabled)
            configuration.label
                .foregroundStyle(
                    !isEnabled ? PlainpostTokens.Palette.tertiaryText
                        : state == .rest ? PlainpostTokens.Palette.secondaryText : PlainpostTokens.Palette.primaryText
                )
                .background { if let fill = HoverTileLook.fill(state) { shape.fill(fill) } }
                .contentShape(shape)
                .onHover { isHovered = $0 }
                .animation(.easeOut(duration: 0.12), value: isHovered)
        }
    }
}
#endif

/// A calendar's colour, from the `#rrggbb` its provider gave, tuned per appearance so a block
/// reads in both: lifted in the dark (a provider's muted navy turned to a clear blue), deepened in
/// the light (so a pale yellow still shows as a bar and a tint). Greys stay grey.
enum CalendarEventColor {
    static func color(_ hex: String?) -> Color {
        guard let rgb = rgb(hex) else { return PlainpostTokens.Palette.accent }
        return dynamic(light: display(rgb, dark: false), dark: display(rgb, dark: true))
    }

    /// The colour a block's fill is a tint of. In the dark it is the block's colour; on white a
    /// muted calendar colour at 18% washes to the same grey-lavender for every hue, so the fill
    /// takes the hue brighter and more saturated (`fillDisplay`), and blue and green read apart.
    static func fillColor(_ hex: String?) -> Color {
        guard let rgb = rgb(hex) else { return PlainpostTokens.Palette.accent }
        return dynamic(light: fillDisplay(rgb), dark: display(rgb, dark: true))
    }

    /// The light appearance's fill hue: at least this saturated, this bright, so a block holds
    /// its own in the tinted today column (r11 panel: a #DFE3F5 lavender all but vanished there).
    /// A grey stays grey.
    static let lightFillMinSaturation = 0.88, lightFillBrightness = 0.94

    static func fillDisplay(_ rgb: RGB) -> RGB {
        let (h, s, v) = hsb(rgb)
        guard s >= greySaturation else { return fromHSB(h, s, min(v, lightMaxBrightness)) }
        return fromHSB(h, max(s, lightFillMinSaturation), lightFillBrightness)
    }

    private static func dynamic(light: RGB, dark: RGB) -> Color {
        #if os(macOS)
        return Color(nsColor: NSColor(name: nil) { appearance in
            let c = appearance.bestMatch(from: [.aqua, .darkAqua]) == .darkAqua ? dark : light
            return NSColor(srgbRed: c.r, green: c.g, blue: c.b, alpha: 1)
        })
        #else
        return Color(uiColor: UIColor { traits in
            let c = traits.userInterfaceStyle == .dark ? dark : light
            return UIColor(red: c.r, green: c.g, blue: c.b, alpha: 1)
        })
        #endif
    }

    struct RGB: Equatable { var r: Double; var g: Double; var b: Double }

    static func rgb(_ hex: String?) -> RGB? {
        guard let hex, hex.count == 7, hex.first == "#", let value = UInt32(hex.dropFirst(), radix: 16) else { return nil }
        return RGB(r: Double((value >> 16) & 255) / 255, g: Double((value >> 8) & 255) / 255, b: Double(value & 255) / 255)
    }

    /// Below this saturation a colour is a grey, and stays one.
    static let greySaturation = 0.12
    /// The dark appearance's floor: at least this bright, and a hue at least this saturated.
    static let darkMinBrightness = 0.86, darkMinSaturation = 0.5
    /// The light appearance's ceiling: at most this bright, so it holds on white.
    static let lightMaxBrightness = 0.7, lightMinSaturation = 0.55

    /// The colour a block draws in, in that appearance.
    static func display(_ rgb: RGB, dark: Bool) -> RGB {
        var (h, s, v) = hsb(rgb)
        if s >= greySaturation { s = max(s, dark ? darkMinSaturation : lightMinSaturation) }
        v = dark ? max(v, darkMinBrightness) : min(v, lightMaxBrightness)
        return fromHSB(h, s, v)
    }

    static func hsb(_ c: RGB) -> (Double, Double, Double) {
        let maxC = max(c.r, c.g, c.b), minC = min(c.r, c.g, c.b), delta = maxC - minC
        var h = 0.0
        if delta > 0 {
            if maxC == c.r { h = (c.g - c.b) / delta } else if maxC == c.g { h = (c.b - c.r) / delta + 2 } else { h = (c.r - c.g) / delta + 4 }
            h = (h / 6).truncatingRemainder(dividingBy: 1)
            if h < 0 { h += 1 }
        }
        return (h, maxC == 0 ? 0 : delta / maxC, maxC)
    }

    static func fromHSB(_ h: Double, _ s: Double, _ v: Double) -> RGB {
        let i = Int(h * 6) % 6, f = h * 6 - Double(Int(h * 6))
        let p = v * (1 - s), q = v * (1 - f * s), t = v * (1 - (1 - f) * s)
        switch i {
        case 0: return RGB(r: v, g: t, b: p)
        case 1: return RGB(r: q, g: v, b: p)
        case 2: return RGB(r: p, g: v, b: t)
        case 3: return RGB(r: p, g: q, b: v)
        case 4: return RGB(r: t, g: p, b: v)
        default: return RGB(r: v, g: p, b: q)
        }
    }
}

/// One account's calendar in the sidebar's list: its connection keeps two accounts' same calendar ID apart.
private struct CalendarToggleEntry: Identifiable {
    let connection: String
    let calendar: NodeCalendarCollection
    var id: String { connection + "/" + calendar.id }
}
