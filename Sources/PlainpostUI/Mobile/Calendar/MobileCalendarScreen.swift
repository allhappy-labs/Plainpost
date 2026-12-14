#if os(iOS)
import PlainpostAccountRuntime
import PlainpostCalendarPresentation
import PlainpostNodeTransport
import SwiftUI

/// The Calendar tab: what is in the way full screen, or the calendar. It is built when the tab is
/// first selected, and only while it shows does it read anything.
struct MobileCalendarScreen: View {
    let session: MailSession
    @ObservedObject var environment: MobileMailEnvironment
    let isShown: Bool
    /// Switches to Mail and opens the message.
    let openMessage: (String) -> Void
    let openSettings: (PlainpostSettingsSection) -> Void
    @ObservedObject private var access: MobileCalendarAccess
    @Environment(\.plainpostSettingsHost) private var settingsHost

    init(
        session: MailSession, environment: MobileMailEnvironment, isShown: Bool,
        openMessage: @escaping (String) -> Void, openSettings: @escaping (PlainpostSettingsSection) -> Void
    ) {
        self.session = session
        self.environment = environment
        self.isShown = isShown
        self.openMessage = openMessage
        self.openSettings = openSettings
        _access = ObservedObject(wrappedValue: session.calendarAccess)
    }

    var body: some View {
        NavigationStack {
            content
                .navigationBarTitleDisplayMode(.inline)
                .safeAreaInset(edge: .top, spacing: 0) { environment.banner }
        }
        .accessibilityIdentifier("mobile.calendar.root")
        .task(id: isShown) {
            access.isGoogleAccount = settingsHost.calendarGoogleConsent?.isGoogleAccount
            if isShown { await access.refresh() }
        }
        // A "Show in calendar" the tab couldn't show (no calendar yet) goes with it: it never jumps to it later.
        .onChange(of: isShown) { _, shown in if !shown { access.dropRevealRequest() } }
    }

    @ViewBuilder
    private var content: some View {
        let route = access.route
        if let authority = access.authority, route == .ready || access.hasCalendars {
            MobileCalendarLoaded(
                authority: authority, access: access, isShown: isShown,
                openMessage: openMessage, openSettings: { openSettings(.calendars) }
            )
            .id(ObjectIdentifier(authority))
        } else if access.isFirstLook {
            ProgressView().frame(maxWidth: .infinity, maxHeight: .infinity).navigationTitle("Calendar")
        } else if let copy = CalendarAccessCopy(route: route, host: settingsHost, authority: access.authority) {
            CalendarAccessPage(copy: copy, perform: perform)
                .navigationTitle("Calendar")
        }
    }

    private func perform(_ action: CalendarAccessCopy.Action) {
        CalendarAccessCopy.perform(action, host: settingsHost, openSettings: openSettings) { Task { await access.refresh() } }
    }
}

/// The calendar itself, for one authority. Its model reads only while the tab shows and the app is
/// up; hidden, it stops. The cached week paints first.
struct MobileCalendarLoaded: View {
    @StateObject private var model: CalendarWeekViewModel
    /// Where a thread card's "Show in calendar" arrives; a bare one in previews and tests.
    @ObservedObject private var access: MobileCalendarAccess
    let isShown: Bool
    let openMessage: (String) -> Void
    let openSettings: () -> Void
    @AppStorage(CalendarViewMode.storageKey) private var mode = CalendarViewMode.standard
    /// The month overview over the calendar (`CalendarMonthOverviewCard`), from the title.
    @State private var showsOverview = false
    @Environment(\.scenePhase) private var scenePhase
    @Environment(\.dynamicTypeSize) private var typeSize

    init(authority: any AccountCalendar, access: MobileCalendarAccess, isShown: Bool, openMessage: @escaping (String) -> Void, openSettings: @escaping () -> Void) {
        self.init(
            model: CalendarWeekViewModel(service: authority, clock: Date.init, files: access.files, creates: access.coordinator(for: authority), followsDeviceZone: true, timeZonePreference: .standard),
            access: access, isShown: isShown, openMessage: openMessage, openSettings: openSettings
        )
    }

    init(
        model: @autoclosure @escaping () -> CalendarWeekViewModel,
        access: MobileCalendarAccess = MobileCalendarAccess(deviceAccount: nil, stores: nil, appDataRoot: nil), isShown: Bool,
        openMessage: @escaping (String) -> Void, openSettings: @escaping () -> Void
    ) {
        _model = StateObject(wrappedValue: model())
        _access = ObservedObject(wrappedValue: access)
        self.isShown = isShown
        self.openMessage = openMessage
        self.openSettings = openSettings
    }

    private var isActive: Bool { isShown && scenePhase != .background }

    var body: some View {
        VStack(spacing: 0) {
            CalendarStatusLines(model: model, openSettings: openSettings)
            switch mode {
            case .day: CalendarDayGrid(model: model)
            case .week, .threeDay: CalendarWeekGrid(model: model)
            case .month: CalendarMonthGrid(model: model)
            case .agenda: CalendarAgendaList(model: model)
            }
        }
        .background(PlainpostTokens.Palette.canvas)
        .overlay(alignment: .top) { if showsOverview { overview } }
        .toolbar { toolbar }
        .task(id: isActive) {
            if isActive {
                model.mode = mode
                // Opened by a thread card's "Show in calendar": on that occurrence.
                await model.start(selection: access.takeRevealRequest())
            } else {
                model.stop()
            }
        }
        .onChange(of: mode) { _, next in
            showsOverview = false
            model.mode = next
            guard isActive else { return }
            Task { await model.load(refresh: true) }
        }
        // A week's column opens its day through the model: the view follows.
        .onChange(of: model.mode) { _, next in if mode != next { mode = next } }
        .onChange(of: model.timezoneID) { _, _ in Task { await model.load(refresh: true) } }
        .onChange(of: isShown) { _, shown in if !shown { model.closePresented(); showsOverview = false } }
        // Today, or a day picked: the card has done its job.
        .onChange(of: model.selectedDate) { _, _ in setOverview(false) }
        .onReceive(NotificationCenter.default.publisher(for: .NSSystemTimeZoneDidChange)) { _ in model.deviceTimeZoneChanged() }
        // The zone over the hours' gutter: a sheet to pick another.
        .sheet(isPresented: $model.isChoosingTimeZone) {
            CalendarTimeZonePicker(model: model).presentationDragIndicator(.visible)
        }
        // Try again from Mail or another week: the form's week first. Open: the saved event.
        .onChange(of: model.creates.formWeekRequest, initial: true) { _, date in
            guard let date else { return }
            model.creates.formWeekRequest = nil
            model.show(date)
        }
        // Asked while the calendar already shows. A tab that is only opening (`isActive` turning true in the same
        // update) leaves it to the start above, so one read, in order, shows it.
        .onChange(of: access.revealRequest) { _, request in
            guard request != nil, model.isVisible, let selection = access.takeRevealRequest() else { return }
            Task { await model.reveal(selection) }
        }
        .onChange(of: model.creates.openRequest, initial: true) { _, request in
            guard let request else { return }
            model.creates.openRequest = nil
            model.open(request)
        }
        .sheet(item: sheet) { sheet in
            switch sheet {
            case let .event(event):
                MobileCalendarEventSheet(model: model, event: event, openMessage: { id in
                    model.selectedEventID = nil
                    openMessage(id)
                })
            case let .editor(editor):
                MobileCalendarEditorSheet(editor: editor) { Task { await model.editorDidClose() } }
            }
        }
    }

    private var monthTitle: String { CalendarText.monthTitle(model.selectedDate, now: model.now, calendar: model.calendar) }
    private var isThisYear: Bool { model.calendar.isDate(model.selectedDate, equalTo: model.now, toGranularity: .year) }

    @ToolbarContentBuilder
    private var toolbar: some ToolbarContent {
        ToolbarItem(placement: .topBarLeading) {
            // The month: a tap opens the month overview over the view, another closes it.
            Button { setOverview(!showsOverview) } label: {
                HStack(spacing: PlainpostTokens.Spacing.xs) {
                    // Large, as the month names the page, not a navigation title's headline; a step smaller with
                    // another year's number after it, so "September 2027" keeps clear of the buttons.
                    Text(monthTitle)
                        .font((isThisYear ? Font.title2 : .title3).weight(.bold))
                        .lineLimit(1)
                        .minimumScaleFactor(0.6)
                    Image(systemName: "chevron.up.chevron.down")
                        .font(.footnote.weight(.semibold))
                        .foregroundStyle(.secondary)
                        .accessibilityHidden(true)
                }
                .dynamicTypeSize(...DynamicTypeSize.xxLarge)
                .fixedSize()
            }
            .buttonStyle(.plain)
            .accessibilityLabel(monthTitle)
            .accessibilityHint(showsOverview ? "Closes the month overview" : "Shows the month overview")
            .accessibilityAddTraits(.isHeader)
            .accessibilityIdentifier("calendar.title")
        }
        .sharedBackgroundVisibility(.hidden)
        // At accessibility sizes the day would push the others into an overflow menu.
        if !typeSize.isAccessibilitySize {
            ToolbarItem(placement: .topBarTrailing) {
                Button { model.goToToday() } label: { MobileCalendarTodayLabel(day: todayNumber, isShowingToday: isShowingToday) }
                    .accessibilityLabel("Today")
                    .accessibilityIdentifier("calendar.today")
            }
        }
        ToolbarItem(placement: .topBarTrailing) {
            MobileCalendarModeMenu(
                mode: mode,
                showsTodayItem: typeSize.isAccessibilitySize,
                showDeclined: model.showDeclined,
                calendars: calendarToggleItems,
                goToToday: { model.goToToday() },
                setMode: { mode = $0 },
                setCalendarVisible: { visible, connectionID, calendarID in
                    model.setCalendar(visible, connectionID: connectionID, calendarID: calendarID)
                },
                setShowDeclined: { model.showDeclined = $0 },
                openSettings: openSettings
            )
            .equatable()
        }
        ToolbarItem(placement: .topBarTrailing) {
            Button("New event", systemImage: "plus") { model.beginCreateAtNextHalfHour() }
                .accessibilityIdentifier("calendar.newEvent")
        }
    }

    /// The card under the toolbar; a tap anywhere else closes it.
    private var overview: some View {
        ZStack(alignment: .top) {
            Color.clear
                .contentShape(Rectangle())
                .onTapGesture { setOverview(false) }
                .accessibilityHidden(true)
            CalendarMonthOverviewCard(model: model, floats: true) { setOverview(false) }
                .frame(maxWidth: 440)
                .padding(.horizontal, PlainpostTokens.Spacing.s)
                .padding(.top, PlainpostTokens.Spacing.xs)
        }
        .transition(.opacity.combined(with: .scale(scale: 0.96, anchor: .top)))
    }

    private func setOverview(_ shows: Bool) {
        guard shows != showsOverview else { return }
        withAnimation(.snappy(duration: 0.25)) { showsOverview = shows }
    }

    private var todayNumber: String { CalendarText.dayNumber(model.now, calendar: model.calendar) }
    /// Whether what shows has today in it: the Today button fills when it would take you somewhere.
    private var isShowingToday: Bool {
        CalendarViewMode.showsToday(mode, selected: model.selectedDate, interval: model.interval, now: model.now, calendar: model.calendar)
    }

    private var calendarToggleItems: [MobileCalendarToggleItem] {
        model.connections.flatMap { connection in
            connection.calendars.map { collection in
                MobileCalendarToggleItem(
                    connectionID: connection.id,
                    calendarID: collection.id,
                    name: collection.name,
                    isVisible: model.isCalendarVisible(connectionID: connection.id, calendarID: collection.id)
                )
            }
        }
    }

    private enum Sheet: Identifiable {
        case event(NodeCalendarEvent)
        case editor(CalendarEventEditorViewModel)
        var id: String {
            switch self {
            case let .event(event): "event." + event.id
            case let .editor(editor): "editor.\(ObjectIdentifier(editor))"
            }
        }
    }

    /// One presenter: an event closing into its editor is one sheet giving way to the other.
    private var sheet: Binding<Sheet?> {
        Binding(
            get: {
                if let editor = model.editor { return .editor(editor) }
                return model.selectedEvent.map(Sheet.event)
            },
            set: { value in
                guard value == nil else { return }
                if model.editor != nil { model.editor?.cancel() } else { model.selectedEventID = nil }
            }
        )
    }
}

/// One calendar toggle inside `MobileCalendarModeMenu`, equatable so unrelated calendar ticks
/// or event updates don't rebuild an open mode/calendars menu.
private struct MobileCalendarToggleItem: Equatable, Identifiable {
    let connectionID: String
    let calendarID: String
    let name: String
    let isVisible: Bool

    var id: String { "\(connectionID)\u{1F}\(calendarID)" }
}

private struct MobileCalendarModeMenu: View, Equatable {
    let mode: CalendarViewMode
    let showsTodayItem: Bool
    let showDeclined: Bool
    let calendars: [MobileCalendarToggleItem]
    let goToToday: () -> Void
    let setMode: (CalendarViewMode) -> Void
    let setCalendarVisible: (Bool, String, String) -> Void
    let setShowDeclined: (Bool) -> Void
    let openSettings: () -> Void

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.mode == rhs.mode
            && lhs.showsTodayItem == rhs.showsTodayItem
            && lhs.showDeclined == rhs.showDeclined
            && lhs.calendars == rhs.calendars
    }

    var body: some View {
        Menu {
            if showsTodayItem {
                Button("Today", systemImage: "calendar.circle", action: goToToday)
                    .accessibilityIdentifier("calendar.today")
            }
            Picker("View", selection: Binding(get: { mode }, set: setMode)) {
                ForEach(CalendarViewMode.allCases) { Label($0.title, systemImage: $0.systemImage).tag($0) }
            }
            Divider()
            Menu("Calendars", systemImage: "line.3.horizontal.decrease") {
                ForEach(calendars) { calendar in
                    // Per account: two accounts may share a calendar ID (P7-u2).
                    Toggle(calendar.name, isOn: Binding(
                        get: { calendar.isVisible },
                        set: { setCalendarVisible($0, calendar.connectionID, calendar.calendarID) }
                    ))
                }
                Divider()
                Toggle("Show declined", isOn: Binding(get: { showDeclined }, set: setShowDeclined))
                Button("Calendar settings", action: openSettings)
            }
        } label: {
            Label("View: \(mode.title)", systemImage: mode.systemImage)
        }
        .accessibilityIdentifier("calendar.mode")
    }
}

/// The Today button: today's date in a rounded square, filled with the accent while what shows doesn't have today.
struct MobileCalendarTodayLabel: View {
    let day: String
    let isShowingToday: Bool

    var body: some View {
        Text(day)
            .font(.subheadline.weight(.semibold).monospacedDigit())
            .foregroundStyle(isShowingToday ? PlainpostTokens.Palette.primaryText : PlainpostTokens.Palette.onAccent)
            .frame(minWidth: 28, minHeight: 28)
            .background(
                RoundedRectangle(cornerRadius: 7, style: .continuous)
                    .fill(isShowingToday ? Color.clear : PlainpostTokens.Palette.accentFill)
            )
            .overlay(
                RoundedRectangle(cornerRadius: 7, style: .continuous)
                    .strokeBorder(isShowingToday ? PlainpostTokens.Palette.secondaryText : .clear, lineWidth: 1.5)
            )
    }
}
#endif
