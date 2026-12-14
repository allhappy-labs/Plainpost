import Combine
import PlainpostCalendarPresentation
import Foundation
import SwiftUI
import PlainpostAccountRuntime
import PlainpostNodeTransport
import PlainpostCore
import PlainpostProtocolTypes

/// What `load` reads: a week (the day grid is one day of it), three days from the selected one, a month's weeks, or
/// the agenda's days from the selected date on.
enum CalendarLoadRange: Equatable { case week, threeDay, month, agenda }

/// The Node answered the capability probe without calendar assembled.
struct CalendarNodeDisabled: Error {}

@MainActor
public final class CalendarWeekViewModel: ObservableObject {
    @Published public var selectedDate: Date
    @Published public var timezoneID: String { didSet { persistSettings() } }
    /// The shown calendars, by (account, calendar) (P7-u2): two accounts may share a calendar ID, and toggling one
    /// never toggles the other.
    @Published var visibleCalendars: Set<CalendarKey> = [] { didSet { persistSettings() } }
    /// The shown calendars by ID alone (a single account's view; previews and tests): setting an ID shows it for every
    /// account known to have it.
    public var visibleCalendarIDs: Set<String> {
        get { Set(visibleCalendars.map(\.calendarID)) }
        set {
            var next = visibleCalendars.filter { newValue.contains($0.calendarID) }
            for id in newValue where !next.contains(where: { $0.calendarID == id }) {
                let known = knownCalendars.filter { $0.calendarID == id }
                next.formUnion(known.isEmpty ? [CalendarKey(accountID: fallbackAccountID, calendarID: id)] : known)
            }
            visibleCalendars = next
        }
    }
    @Published public var showDeclined = false { didSet { persistSettings() } }
    @Published public private(set) var snapshot: NodeCalendarWindowSnapshot?
    @Published public var selectedEventID: String?
    @Published var editor: CalendarEventEditorViewModel?
    @Published public private(set) var connectionErrors: [String: String] = [:]
    @Published public private(set) var connections: [NodeCalendarConnection] = []
    /// The Direct Google accounts whose Google Calendar isn't connected (SPEC-H 8.1, `CalendarGoogleAccess`): the week
    /// says so and offers "Connect Google Calendar".
    @Published private(set) var googleAccessNeeded: [String] = []
    /// What the device calendar file has to say (R7, `CalendarStoreNotice`): a restore under way, one given up on.
    @Published private(set) var storeNotices: [CalendarStoreNotice] = []
    /// Where a closed failed restore is remembered; tests give their own. A close anywhere (Settings) closes it here.
    var storeDismissals: CalendarStoreNoticeDismissals = .shared { didSet { observeStoreDismissals() } }
    private var storeDismissalsObservation: AnyCancellable?
    @Published public private(set) var errorMessage: String?
    @Published public private(set) var isLoading = false
    @Published public private(set) var isCached = false
    let service: any CalendarServing
    private let clock: () -> Date
    /// The device's calendar files: the week's view settings (decision 12).
    private let files: CalendarDeviceFiles?
    private var hasSavedFilters = false
    private var knownCalendars: Set<CalendarKey> = []
    /// Whose each connection is, for the (account, calendar) keys.
    private var connectionAccounts: [String: String] = [:]
    /// The address each account's connections answer as, from every connections read so far: what a failure keyed
    /// by account (the merged calendar's) is named by, also once that account's connections stop reading.
    private var accountAddresses: [String: String] = [:]

    /// What a `connectionErrors` key is shown as: a connection's ID as it is, an account by its address, and an
    /// account this week never read an address for by a neutral name (never its ID).
    func failureLabel(_ key: String) -> String {
        if connections.contains(where: { $0.id == key }) { return key }
        return accountAddresses[key] ?? CalendarStatusLine.unknownAccountLabel
    }
    /// The account of each event whose response card was asked for, by its message.
    private var responseMessageAccounts: [String: String] = [:]
    /// The saved keys of accounts this week doesn't show, kept as they were.
    private var otherAccountsSettings: (visible: Set<CalendarKey>, known: Set<CalendarKey>) = ([], [])
    /// The times the core resolved for the window's events, by `CalendarTimes.spanKey` in the view's zone (P7-u1): the
    /// week draws them without asking again.
    private var knownTimes: [String: CalendarResolvedTimes] = [:]
    private var knownTimesZone = ""
    /// When the window's subscription was last renewed (`CalendarRefresh{subscribe}`; the core's lease is 15 minutes).
    private var subscribedAt: Date?
    static let subscriptionRenewal: TimeInterval = 10 * 60
    private var changesTask: Task<Void, Never>?
    private var generation: UInt64 = 0
    private var visibilityGeneration: UInt64 = 0
    public private(set) var isVisible = false
    public var isRefreshingPeriodically: Bool { timerTask != nil }
    private var requestTask: Task<Void, Never>?
    private var prefetchTask: Task<Void, Never>?
    private var timerTask: Task<Void, Never>?
    private var updatesTask: Task<Void, Never>?
    /// A thread card's exact occurrence, applied once its week has loaded.
    private var pendingSelection: CalendarEventSelection?

    /// The event popover's invitation responses share the thread card's model
    /// type and durable intent ledger.
    private let intents: CalendarResponseIntentStore
    private var responseModel: ThreadInvitationViewModel?
    /// Answers to Google invitations with no invitation email here (`CalendarEventAnswers`).
    private var answerModel: CalendarEventAnswers?
    /// New events: the open form and what is still on its way.
    let creates: CalendarCreateCoordinator
    private var createsChanges: AnyCancellable?
    private let followsDeviceZone: Bool
    /// When the day was last looked at (shown, stopped or checked): a day that has since ended
    /// isn't where to stay.
    private var dayCheckedAt: Date?
    private var dayChanges: AnyCancellable?
    /// The toast's Open: the event to select once its week has loaded.
    private var pendingOpenEventID: String?
    public convenience init(service: any CalendarServing, clock: @escaping () -> Date = Date.init) {
        self.init(service: service, clock: clock, files: nil)
    }
    init(service: any CalendarServing, clock: @escaping () -> Date, files: CalendarDeviceFiles?, intents: CalendarResponseIntentStore? = nil, creates: CalendarCreateCoordinator? = nil, followsDeviceZone: Bool = false, timeZonePreference: CalendarTimeZonePreference? = nil) {
        self.service = service; self.clock = clock; self.files = files; self.followsDeviceZone = followsDeviceZone
        self.timeZonePreference = timeZonePreference ?? .transient()
        self.creates = creates ?? CalendarCreateCoordinator(service: service, stores: .transient, clock: clock)
        self.intents = intents ?? CalendarResponseIntentStore.shared(for: service)
        selectedDate = clock(); timezoneID = TimeZone.current.identifier
        if let files, files.loadViewSettings() == nil, let account = (service as? any AccountCalendar)?.accountID {
            // The switch's settings merge (decision 12) before anything reads or writes the device's file: the first
            // load would otherwise write its own over the user's choices.
            CalendarSwitchImport.mergeViewSettings(files, legacy: CalendarSwitchImport.legacyDirectories(files), accountID: account)
        }
        if let settings = files?.loadViewSettings() {
            // Before a zone was ever chosen in the picker: the iPhone shows where it is, the Mac the zone its options
            // picker saved.
            timezoneID = followsDeviceZone ? TimeZone.current.identifier : TimeZone(identifier: settings.timezoneID)?.identifier ?? TimeZone.current.identifier
            usesDeviceTimeZone = timezoneID == TimeZone.current.identifier
            let accounts = Self.accountIDs(of: service)
            let shown = accounts.map { ids in settings.visible.filter { ids.contains($0.accountID) } } ?? settings.visible
            let seen = accounts.map { ids in settings.known.filter { ids.contains($0.accountID) } } ?? settings.known
            otherAccountsSettings = (settings.visible.subtracting(shown), settings.known.subtracting(seen))
            visibleCalendars = shown; showDeclined = settings.showDeclined; hasSavedFilters = true
            knownCalendars = seen.union(shown)
        }
        // A zone chosen in the picker (or the device's, chosen back) wins on both apps, wherever the device is.
        if let stored = self.timeZonePreference.stored {
            let chosen = stored.isEmpty ? nil : CalendarTimeZone.named(stored)?.identifier
            usesDeviceTimeZone = chosen == nil
            timezoneID = chosen ?? TimeZone.current.identifier
        }
        createsChanges = self.creates.objectWillChange.sink { [weak self] _ in self?.objectWillChange.send() }
        observeStoreDismissals()
    }
    // MARK: The time zone (the picker over the hours' gutter, `CalendarTimeZonePicker`)

    /// Where the chosen zone and the recent ones are kept.
    let timeZonePreference: CalendarTimeZonePreference
    /// The days follow the device's zone: a phone that travels shows where it is.
    @Published private(set) var usesDeviceTimeZone = true
    /// The picker is open (a sheet on the iPhone, a popover on the Mac).
    @Published var isChoosingTimeZone = false
    /// The zones picked lately, the latest first.
    var timeZoneRecents: [String] { timeZonePreference.recents }
    /// Shows the calendar in a zone (nil: the device's), remembered for the next launch. The views read again in it.
    func chooseTimeZone(_ identifier: String?) {
        let chosen = identifier.flatMap { CalendarTimeZone.named($0)?.identifier }
        guard identifier == nil || chosen != nil else { return }
        timeZonePreference.choose(chosen)
        usesDeviceTimeZone = chosen == nil
        isChoosingTimeZone = false
        let next = chosen ?? TimeZone.current.identifier
        if timezoneID != next { timezoneID = next }
    }
    /// The device's zone changed (`NSSystemTimeZoneDidChange`): followed unless another was chosen.
    func deviceTimeZoneChanged() {
        guard usesDeviceTimeZone, timezoneID != TimeZone.current.identifier else { return }
        timezoneID = TimeZone.current.identifier
    }

    public var calendar: Calendar { var result = Calendar.current; result.timeZone = TimeZone(identifier: timezoneID) ?? .current; return result }
    public var interval: DateInterval? { interval(for: range, around: selectedDate) }
    /// What a range reads around a date: its week, the three days from it, its month's weeks, or the agenda's first page.
    func interval(for range: CalendarLoadRange, around date: Date) -> DateInterval? {
        let calendar = calendar
        switch range {
        case .week: return CalendarWeekLayout.interval(containing: date, calendar: calendar)
        case .threeDay:
            let start = calendar.startOfDay(for: date)
            return calendar.date(byAdding: .day, value: 3, to: start).map { DateInterval(start: start, end: $0) }
        case .month: return CalendarMonthLayout.interval(containing: date, calendar: calendar)
        case .agenda:
            let start = calendar.startOfDay(for: date)
            return calendar.date(byAdding: .day, value: Self.agendaPageDays, to: start).map { DateInterval(start: start, end: $0) }
        }
    }
    /// Set before `load`: the week and day grids share `.week`.
    var range: CalendarLoadRange = .week
    /// The view on screen. Setting it sets what `load` reads; `switchMode` also reads it.
    @Published var mode: CalendarViewMode = .week { didSet { range = mode.range } }
    /// Another view: read again when the calendar shows and the view reads another range (Day
    /// and Week share the week's).
    func switchMode(_ next: CalendarViewMode) async {
        guard next != mode else { return }
        let previous = range
        mode = next
        if isVisible, range != previous { await load(refresh: true) }
    }
    /// A day's column or header: that day, in the Day view.
    func openDay(_ day: Date) async {
        let previous = range
        mode = .day
        guard range == previous else {
            selectedDate = day
            if isVisible { await load(refresh: true) }
            return
        }
        await selectDay(day)
    }
    /// ‹ and ›, and a swipe: the day, three days, week or month before or after.
    func move(_ step: CalendarRangeStep, by offset: Int) async {
        guard let date = step.date(selectedDate, by: offset, calendar: calendar, now: clock()) else { return }
        await selectDay(date)
    }
    /// The date the page `offset` pages from the one on screen shows (the swipe's pages).
    func pageDate(_ offset: Int) -> Date? {
        guard offset != 0 else { return selectedDate }
        return mode.step?.date(selectedDate, by: offset, calendar: calendar, now: clock())
    }
    /// The agenda's pages after the first. A window can't be longer than 31 days, so it pages.
    @Published private(set) var agendaLater: [NodeCalendarEvent] = []
    @Published private(set) var agendaEnd: Date?
    @Published private(set) var isLoadingMoreAgenda = false
    /// The last page couldn't be read, from the server or from disk.
    @Published private(set) var agendaPageFailed = false
    /// The agenda's pages before the first, read as it scrolls back: the earliest first.
    @Published private(set) var agendaEarlier: [NodeCalendarEvent] = []
    @Published private(set) var agendaStart: Date?
    @Published private(set) var isLoadingEarlierAgenda = false
    @Published private(set) var agendaEarlierFailed = false
    /// How far back the agenda pages by itself, past days with nothing on them.
    var agendaPagesBackByItself: Bool {
        guard let interval else { return false }
        return interval.start.timeIntervalSince(agendaStart ?? interval.start) < Double(Self.agendaAutomaticDays) * 86_400
    }
    /// How far the agenda pages by itself, past days with nothing on them.
    static let agendaAutomaticDays = 366
    var agendaPagesByItself: Bool {
        guard let interval, let end = agendaEnd ?? Optional(interval.end) else { return false }
        return end.timeIntervalSince(interval.start) < Double(Self.agendaAutomaticDays) * 86_400
    }
    private var agendaGeneration: UInt64 = 0
    nonisolated static let agendaPageDays = 30
    /// The agenda's days with something on them, and today (where it is in the days read) even when nothing is on.
    var agendaDays: [CalendarDayLayout.AgendaDay] {
        guard let interval else { return [] }
        var seen = Set<String>()
        // The first page's copy wins: it is the one each load refreshes.
        let all = (events + agendaEarlier + agendaLater).filter { isShown($0) && seen.insert($0.id).inserted }
        let from = agendaStart ?? interval.start, to = agendaEnd ?? interval.end
        var days = CalendarDayLayout.agenda(events: timed(all), from: from, to: to, calendar: calendar)
        let today = calendar.startOfDay(for: now)
        if today >= from, today < to, !days.contains(where: { $0.day == today }) {
            days.append(.init(day: today, allDay: [], timed: []))
            days.sort { $0.day < $1.day }
        }
        return days
    }
    /// One day, from the window read or a neighbour read ahead.
    func dayPlacements(_ day: Date) -> [CalendarEventPlacement] {
        let start = calendar.startOfDay(for: day)
        let end = calendar.date(byAdding: .day, value: 1, to: start) ?? start.addingTimeInterval(86_400)
        return CalendarDayLayout.placements(events: timedEvents(covering: DateInterval(start: start, end: end)), day: day, calendar: calendar)
    }
    /// A page's events: the loaded window's where it covers the page, else a neighbour read ahead (`neighbours`),
    /// else none yet.
    func timedEvents(covering page: DateInterval) -> [CalendarTimedEvent] {
        readSnapshot(covering: page).map { timed($0.events.filter(isShown)) } ?? []
    }
    /// The window read that covers a page: the one on screen, else a neighbour read ahead.
    private func readSnapshot(covering page: DateInterval) -> NodeCalendarWindowSnapshot? {
        if let shown = snapshotInterval, let snapshot, shown.start <= page.start, page.end <= shown.end { return snapshot }
        guard neighboursZone == timezoneID else { return nil }
        return neighbours.last(where: { $0.interval.start <= page.start && page.end <= $0.interval.end })?.snapshot
    }
    /// A page of the hour grid (a week, three days): its placements, from what has been read.
    func placements(in page: DateInterval) -> [CalendarEventPlacement] {
        CalendarWeekLayout.placements(events: timedEvents(covering: page), interval: page, calendar: calendar)
    }
    /// A month page's weeks with their events.
    func monthWeeks(in page: DateInterval) -> [CalendarMonthLayout.Week] {
        CalendarMonthLayout.weeks(events: timedEvents(covering: page), interval: page, calendar: calendar)
    }
    /// Windows read around the one on screen (and the last one shown), so a swipe draws its next page at once.
    private(set) var neighbours: [(interval: DateInterval, snapshot: NodeCalendarWindowSnapshot)] = []
    private var neighboursZone = ""
    private func keepNeighbour(_ interval: DateInterval, _ snapshot: NodeCalendarWindowSnapshot) {
        if neighboursZone != timezoneID { neighbours = []; neighboursZone = timezoneID }
        neighbours.removeAll { $0.interval == interval }
        neighbours.append((interval, snapshot))
        if neighbours.count > 8 { neighbours.removeFirst(neighbours.count - 8) }
        objectWillChange.send()
    }

    // MARK: The month overview (the title's card, `CalendarMonthOverviewCard`)

    /// The month grids the card read from the device's copy, the latest last, in `overviewZone`.
    private var overviewReads: [(interval: DateInterval, snapshot: NodeCalendarWindowSnapshot)] = []
    private var overviewZone = ""
    nonisolated static let overviewMonthsKept = 6
    /// A month's grid for the card, laid out: from the window on screen or one read ahead where it covers the grid,
    /// else the card's own read of it; nil until one has it. Hidden calendars and declined events stay out.
    func overview(_ month: Date) -> CalendarMonthOverviewGrid? {
        guard let interval = interval(for: .month, around: month), let events = overviewEvents(interval) else { return nil }
        let timed = timed(events.filter(isShown))
        return CalendarMonthOverviewGrid(
            weeks: CalendarMonthLayout.weeks(events: timed, interval: interval, calendar: calendar),
            events: Dictionary(timed.map { ($0.id, $0) }, uniquingKeysWith: { first, _ in first })
        )
    }
    /// Reads a month's grid for the card, then the months beside it not read yet, from the device's copy (no provider
    /// traffic). A month the window on screen or one read ahead covers isn't read again.
    func readOverview(around month: Date) async {
        for (index, offset) in [0, -1, 1].enumerated() {
            guard !Task.isCancelled, let date = calendar.date(byAdding: .month, value: offset, to: month),
                  let interval = interval(for: .month, around: date) else { return }
            if readSnapshot(covering: interval) != nil { continue }
            if index > 0, overviewZone == timezoneID, overviewReads.contains(where: { $0.interval == interval }) { continue }
            await readOverviewMonth(interval)
        }
    }
    private func overviewEvents(_ interval: DateInterval) -> [NodeCalendarEvent]? {
        if let snapshot = readSnapshot(covering: interval) { return snapshot.events }
        guard overviewZone == timezoneID else { return nil }
        return overviewReads.last { $0.interval == interval }?.snapshot.events
    }
    private func readOverviewMonth(_ interval: DateInterval) async {
        let zone = timezoneID, calendar = calendar
        guard let read = try? await Self.timedWindow(service, interval, timezoneID: zone, refresh: false, calendar: calendar),
              zone == timezoneID else { return }
        remember(read)
        await CalendarTimes.prepare(unresolved(read.snapshot.events), zone: calendar.timeZone)
        guard zone == timezoneID else { return }
        if overviewZone != zone { overviewReads = []; overviewZone = zone }
        overviewReads.removeAll { $0.interval == interval }
        overviewReads.append((interval, read.snapshot))
        if overviewReads.count > Self.overviewMonthsKept { overviewReads.removeFirst(overviewReads.count - Self.overviewMonthsKept) }
        objectWillChange.send()
    }
    /// Another day: what the view reads around it is read only when it isn't what is on screen (the Day view's week).
    func selectDay(_ day: Date) async {
        if showDay(day) { await load(refresh: true) }
    }
    /// A swipe's move: the page swiped to shows its date at once; the read follows.
    func swipe(_ step: CalendarRangeStep, by offset: Int) {
        guard let date = step.date(selectedDate, by: offset, calendar: calendar, now: clock()), showDay(date) else { return }
        Task { await load(refresh: true) }
    }
    /// Shows a day. True when it needs another read.
    private func showDay(_ day: Date) -> Bool {
        let same = interval != nil && interval(for: range, around: day) == interval
        selectedDate = day
        return !same
    }
    /// An agenda page's read, apart from whoever asked: the list asks from a row's task, which SwiftUI cancels when the
    /// row scrolls away or the list redraws, and a read cancelled with it came back as a failure ("Couldn't load more")
    /// though nothing was wrong. Nil only when the read itself failed.
    nonisolated static func readPage(_ service: any CalendarServing, _ request: NodeCalendarWindowRequest) async -> CalendarTimedWindow? {
        await Task { try? await service.timedWindow(request) }.value
    }
    /// The agenda's days before those read. A failed page leaves the list as it is, to try again on the next scroll.
    func loadEarlierAgenda() async {
        guard range == .agenda, !isLoadingEarlierAgenda, let interval else { return }
        let end = agendaStart ?? interval.start
        guard let start = calendar.date(byAdding: .day, value: -Self.agendaPageDays, to: end) else { return }
        let current = agendaGeneration
        isLoadingEarlierAgenda = true
        defer { isLoadingEarlierAgenda = false }
        let page = await Self.readPage(service, Self.request(.init(start: start, end: end), timezoneID: timezoneID, refresh: true))
        guard current == agendaGeneration else { return }
        agendaEarlierFailed = page == nil
        guard let page else { return }
        remember(page)
        let known = Set(agendaEarlier.map(\.id))
        let added = page.snapshot.events.filter { !known.contains($0.id) }
        await CalendarTimes.prepare(unresolved(added), zone: calendar.timeZone)
        guard current == agendaGeneration else { return }
        agendaEarlier = added + agendaEarlier
        agendaStart = start
    }
    /// The agenda's next days. A failed page leaves the list as it is, to try again on the next scroll.
    func loadMoreAgenda() async {
        guard range == .agenda, !isLoadingMoreAgenda, let interval else { return }
        let start = agendaEnd ?? interval.end
        guard let end = calendar.date(byAdding: .day, value: Self.agendaPageDays, to: start) else { return }
        let current = agendaGeneration
        isLoadingMoreAgenda = true
        defer { isLoadingMoreAgenda = false }
        let request = Self.request(.init(start: start, end: end), timezoneID: timezoneID, refresh: true)
        let result = await Self.readPage(service, request)
        guard current == agendaGeneration else { return }
        agendaPageFailed = result == nil
        guard let result else { return }
        remember(result)
        let page = result.snapshot
        let known = Set(agendaLater.map(\.id))
        let added = page.events.filter { !known.contains($0.id) }
        await CalendarTimes.prepare(unresolved(added), zone: calendar.timeZone)
        guard current == agendaGeneration else { return }
        agendaLater += added
        agendaEnd = end
    }
    public var now: Date { clock() }
    public var events: [NodeCalendarEvent] { snapshot?.events.filter(isShown) ?? [] }
    private func isShown(_ event: NodeCalendarEvent) -> Bool {
        isCalendarVisible(connectionID: event.connectionID, calendarID: event.calendarID) && (showDeclined || event.response != .declined)
    }

    /// The account a calendar key names for this calendar: the first account's when nothing says otherwise.
    private var fallbackAccountID: String { (service as? any AccountCalendar)?.accountID ?? "" }

    /// The (account, calendar) key of a connection's calendar; nil while the connection's account isn't known yet.
    private func calendarKey(connectionID: String, calendarID: String) -> CalendarKey? {
        connectionAccounts[connectionID].map { CalendarKey(accountID: $0, calendarID: calendarID) }
    }

    /// Whether a connection's calendar shows. A connection not listed yet (the core's own copy painting first) shows
    /// when any account's calendar of that ID does.
    func isCalendarVisible(connectionID: String, calendarID: String) -> Bool {
        if let key = calendarKey(connectionID: connectionID, calendarID: calendarID) { return visibleCalendars.contains(key) }
        return visibleCalendars.contains { $0.calendarID == calendarID }
    }

    /// Shows or hides one account's calendar, never another account's of the same ID.
    func setCalendar(_ visible: Bool, connectionID: String, calendarID: String) {
        let key = calendarKey(connectionID: connectionID, calendarID: calendarID) ?? CalendarKey(accountID: fallbackAccountID, calendarID: calendarID)
        if visible { visibleCalendars.insert(key) } else { visibleCalendars.remove(key) }
    }

    /// Makes sure a calendar something points at shows (a saved event, a thread card's event).
    private func reveal(connectionID: String, calendarID: String) {
        guard !isCalendarVisible(connectionID: connectionID, calendarID: calendarID) else { return }
        setCalendar(true, connectionID: connectionID, calendarID: calendarID)
    }
    /// The shown events with the times the core resolved in the view's zone (decision 11); one it refuses isn't drawn.
    var timedEvents: [CalendarTimedEvent] { timed(events) }
    /// The events placed in the view's zone: by the times the window carried, else asked of the core.
    private func timed(_ events: [NodeCalendarEvent]) -> [CalendarTimedEvent] {
        CalendarTimes.timed(events, calendar: calendar, known: knownTimesZone == timezoneID ? knownTimes : [:], zone: timezoneID)
    }
    /// Keeps the times a window carried, in the window's zone.
    private func remember(_ window: CalendarTimedWindow) {
        let zone = window.snapshot.window.timezone
        if knownTimesZone != zone || knownTimes.count > 20_000 { knownTimes = [:]; knownTimesZone = zone }
        for (event, times) in zip(window.snapshot.events, window.times) {
            guard let times else { continue }
            knownTimes[CalendarTimes.spanKey(start: event.start, end: event.end, zone: zone)] = CalendarResolvedTimes(
                start: Date(timeIntervalSince1970: Double(times.startInstant) / 1000), end: Date(timeIntervalSince1970: Double(times.endInstant) / 1000),
                startDay: times.startDay, endDay: times.endDay)
        }
    }
    /// The events the week still has to ask the core for (a window that carried no times).
    private func unresolved(_ events: [NodeCalendarEvent]) -> [NodeCalendarEvent] {
        guard knownTimesZone == timezoneID else { return events }
        return events.filter { knownTimes[CalendarTimes.spanKey(start: $0.start, end: $0.end, zone: timezoneID)] == nil }
    }
    var placements: [CalendarEventPlacement] { interval.map(placements(in:)) ?? [] }
    /// The open event: from the window read, the agenda's pages, or, while a swiped-to page's own read is on its way,
    /// the neighbour read ahead it is drawn from (a tap right after a swipe). Once the read lands only it answers, so
    /// an event declined, cancelled or deleted there closes its sheet.
    public var selectedEvent: NodeCalendarEvent? {
        guard let selectedEventID else { return nil }
        if let event = (events + agendaLater + agendaEarlier).first(where: { $0.id == selectedEventID }) { return event }
        guard snapshotInterval != interval, neighboursZone == timezoneID else { return nil }
        return neighbours.reversed().lazy.compactMap { $0.snapshot.events.first { $0.id == selectedEventID && self.isShown($0) } }.first
    }
    /// The hour to bring into view: C can open the form outside what is scrolled to. A clicked
    /// slot is already in view, and the grid stays still under the pointer.
    @Published var scrollRequest: Int?
    /// Asks the hour grid on screen to bring a time's hour into view. A view with no hours (Month, Agenda) asks
    /// nothing: the next grid shown would otherwise jump to an old hour.
    private func requestScroll(to date: Date) {
        guard mode.showsHours else { return }
        scrollRequest = calendar.component(.hour, from: date)
    }
    /// Bumped by Today: the hours bring now back to a third of the way down.
    @Published var nowScrollRequest = 0
    /// Who the form belongs to: the window's handle when there is one.
    var formOwner: ObjectIdentifier { windowOwner ?? ObjectIdentifier(self) }
    var windowOwner: ObjectIdentifier?
    /// The open form.
    var creator: CalendarEventCreateModel? { creates.form }
    /// Creates to draw as "Saving…": not yet in the week, on a calendar that is shown.
    var pendingCreates: [CalendarPendingCreate] {
        let known = Set(snapshot?.events.map(\.id) ?? [])
        return creates.pendingCreates.filter { !known.contains($0.eventID) && isCalendarVisible(connectionID: $0.connectionID, calendarID: $0.calendarID) }
    }
    /// Opens the form on a slot, showing the slot's week.
    func beginCreate(_ slot: CalendarSlot) {
        creates.begin(draft: .slot(slot, timezoneID: timezoneID), connections: connections, owner: formOwner)
        if let interval, !interval.contains(slot.start) {
            selectedDate = slot.start
            Task { await load(refresh: true) }
        }
    }
    /// The event ↩ opens: the one the keyboard is on, else the next to end from now in this week.
    func openSelectedEvent(focusedEventID: String?) {
        if let focusedEventID, events.contains(where: { $0.id == focusedEventID }) {
            selectedEventID = focusedEventID
            return
        }
        let now = clock()
        let ordered = timedEvents.filter { !$0.event.cancelled }.sorted { $0.start < $1.start }
        selectedEventID = (ordered.first { $0.end >= now } ?? ordered.first)?.id
    }
    func goToToday() {
        selectedDate = clock()
        nowScrollRequest += 1
        Task { await load(refresh: true) }
    }
    /// C: a new event at the next half hour.
    func beginCreateAtNextHalfHour() {
        let slot = CalendarSlot.nextHalfHour(after: clock(), calendar: calendar)
        beginCreate(slot)
        if creator != nil { requestScroll(to: slot.start) }
    }
    /// A click on an event while the form is open is about the form: it closes, or asks. True
    /// when there was a form.
    func closeFormBeforeSelecting() -> Bool {
        guard let form = creator else { return false }
        form.cancel()
        return true
    }
    /// The local message of the email an event was made from, when it is on this device.
    func linkedMessageID(for event: NodeCalendarEvent) -> String? {
        let links = creates.stores.links
        return links.link(eventID: event.id).flatMap(links.resolve)?.messageID.rawValue
    }
    /// Shows a date's week and brings its hour into view.
    func show(_ date: Date) {
        selectedDate = date
        requestScroll(to: date)
        Task { await load(refresh: true) }
    }
    /// Shows the week of a saved event and selects it once it is there.
    func open(_ saved: CalendarPendingCreate) {
        pendingOpenEventID = saved.eventID
        reveal(connectionID: saved.connectionID, calendarID: saved.calendarID)
        selectedDate = saved.slot.start
        Task { await load(refresh: true) }
    }
    public func load(refresh: Bool) async {
        guard let interval else { return }
        generation &+= 1; let current = generation
        requestTask?.cancel(); prefetchTask?.cancel()
        let request = Self.request(interval, timezoneID: timezoneID, refresh: refresh)
        let moved = snapshot?.window != request.window
        if moved {
            agendaGeneration &+= 1; agendaLater = []; agendaEnd = nil; agendaPageFailed = false
            agendaEarlier = []; agendaStart = nil; agendaEarlierFailed = false
            if let snapshot, let shown = snapshotInterval { keepNeighbour(shown, snapshot) }
            // A neighbour read ahead paints at once: a swipe lands on its page with the events on it.
            let ahead = neighboursZone == timezoneID ? neighbours.last(where: { $0.interval == interval })?.snapshot : nil
            snapshot = ahead
            snapshotInterval = ahead == nil ? nil : interval
            selectedEventID = nil
            isCached = ahead != nil
        } else if !refresh { isCached = snapshot != nil }
        if let snapshot { connectionErrors = snapshot.failures }
        isLoading = true; errorMessage = nil
        let task = Task { [weak self] in
            guard let self else { return }
            do {
                // The core's own copy paints first (a local read), while the refresh asks the providers.
                if moved, refresh, snapshot == nil, Self.readsLocally(service), let local = try? await Self.timedWindow(service, interval, timezoneID: timezoneID, refresh: false, calendar: calendar) {
                    guard generation == current, !Task.isCancelled else { return }
                    remember(local)
                    await CalendarTimes.prepare(unresolved(local.snapshot.events), zone: calendar.timeZone)
                    guard generation == current, !Task.isCancelled else { return }
                    if snapshot == nil { snapshot = local.snapshot; snapshotInterval = interval; isCached = true; applyPendingSelection() }
                }
                // A Node without Calendar takes the week away only when no account has a calendar of its own (P7-u2).
                if (service as? any AccountCalendar)?.directAccountIDs.isEmpty ?? true {
                    let capabilities = try await service.capabilities()
                    guard capabilities.enabled else { throw CalendarNodeDisabled() }
                }
                let connections = try await service.connections()
                let timed = try await Self.timedWindow(service, interval, timezoneID: timezoneID, refresh: refresh, calendar: calendar)
                let result = timed.snapshot
                guard generation == current, !Task.isCancelled else { return }
                self.connections = connections
                var accounts = connectionAccounts
                let fallback = fallbackAccountID
                for connection in connections {
                    accounts[connection.id] = await (service as? any AccountCalendar)?.accountID(ofConnection: connection.id) ?? fallback
                }
                guard generation == current, !Task.isCancelled else { return }
                connectionAccounts = accounts
                for connection in connections where !connection.attendeeAddress.isEmpty {
                    accountAddresses[accounts[connection.id] ?? fallback] = connection.attendeeAddress
                }
                let discovered = Set(connections.flatMap { connection in
                    connection.calendars.map { CalendarKey(accountID: accounts[connection.id] ?? fallback, calendarID: $0.id) }
                })
                let newlyDiscovered = discovered.subtracting(knownCalendars)
                knownCalendars.formUnion(discovered)
                hasSavedFilters = true
                visibleCalendars.formUnion(newlyDiscovered)
                persistSettings()
                creates.forgetLinks(ofCancelled: result.events)
                let projection = Self.preservingIncompleteCoverage(result, previous: snapshot)
                remember(timed)
                // The views draw by the core's times (decision 11): the window carries them; any it doesn't are
                // resolved here, off the main actor, not in a body.
                await CalendarTimes.prepare(unresolved(projection.events), zone: calendar.timeZone)
                guard generation == current, !Task.isCancelled else { return }
                snapshot = projection; snapshotInterval = interval; connectionErrors = result.failures; isCached = result.coverage != "complete"; isLoading = false
                if refresh { subscribedAt = clock() }
                applyPendingSelection()
                rereadIfChanged()
                if range == .agenda { await refreshAgendaLater(generation: current) }
                else { prefetch(interval: interval, generation: current) }
            } catch {
                guard generation == current, !Task.isCancelled else { return }
                isLoading = false; isCached = snapshot != nil
                errorMessage = Self.message(error)
                rereadIfChanged()
            }
        }
        requestTask = task
        await task.value
        // A failed read checks the device file's state (a restore may be why); a read that worked doesn't pay for it
        // (week switches stay one call, R7).
        if generation == current, errorMessage != nil { await refreshStoreState() }
    }
    /// Reads which Direct Google accounts wait for Google's consent, over the connections just read. Without a host
    /// that can ask Google (`isGoogleAccount` nil), none.
    func refreshGoogleAccess(isGoogleAccount: (@MainActor @Sendable (String) -> Bool)?) async {
        guard isGoogleAccount != nil, let calendar = service as? any AccountCalendar else {
            if !googleAccessNeeded.isEmpty { googleAccessNeeded = [] }
            return
        }
        let needed = await CalendarGoogleAccess.accountsNeedingAccess(calendar, connections: connections, isGoogleAccount: isGoogleAccount)
        if needed != googleAccessNeeded { googleAccessNeeded = needed }
    }
    /// Reads the device calendar file's state (`CalendarStoreNotice.read`): what shows over the week. A restore that
    /// just ended reads the week again: its calendars are back.
    func refreshStoreState() async {
        let wasRestoring = storeNotices.contains(.restoring)
        let reading = await CalendarStoreNotice.read(service as? any AccountCalendar)
        let notices = CalendarStoreNotice.notices(after: reading, current: storeNotices, dismissed: storeDismissals.dismissed)
            .filter(\.showsOverWeek)
        if notices != storeNotices { storeNotices = notices }
        if wasRestoring, !notices.contains(.restoring) { await load(refresh: true) }
    }
    private func observeStoreDismissals() {
        storeDismissalsObservation = storeDismissals.dismissedFiles.sink { [weak self] file in
            guard let self else { return }
            let notices = CalendarStoreNoticeDismissals.removing(file, from: self.storeNotices)
            if notices != self.storeNotices { self.storeNotices = notices }
        }
    }
    /// The user closed a notice: a failed restore doesn't come back for that file.
    func dismissStoreNotice(_ notice: CalendarStoreNotice) {
        guard notice.isDismissable else { return }
        storeDismissals.dismiss(notice)
        storeNotices.removeAll { $0 == notice }
    }
    public func moveWeek(by offset: Int) async {
        guard let moved = calendar.date(byAdding: .weekOfYear, value: offset, to: selectedDate) else { return }
        selectedDate = moved; await load(refresh: true)
    }
    /// A service whose reads are the core's local copy (no network): the week paints it before refreshing.
    private nonisolated static func readsLocally(_ service: any CalendarServing) -> Bool {
        service is CoreMergedCalendar || service is CoreCalendarAccount
    }

    /// The service's accounts, for the view settings' keys (nil: a service with no account, previews and tests).
    private nonisolated static func accountIDs(of service: any CalendarServing) -> Set<String>? {
        if let merged = service as? CoreMergedCalendar { return Set(merged.accountIDs) }
        if let calendar = service as? any AccountCalendar { return [calendar.accountID] }
        return nil
    }

    public func start(selection: CalendarEventSelection? = nil) async {
        if selection == nil { _ = rollOverIfTheDayEnded() } else { dayCheckedAt = clock() }
        isVisible = true; visibilityGeneration &+= 1; let visibleGeneration = visibilityGeneration
        observeDayChanges()
        if let selection {
            // The occurrence's day comes from the core: asked off the main actor before focusing.
            await CalendarTimes.prepare(spans: [(selection.start, selection.start)], zone: calendar.timeZone)
            focus(selection)
        }
        observeReceipts(visibleGeneration)
        observeChanges(visibleGeneration)
        await load(refresh: true)
        if let selection { settleFocus(selection) }
        // The device file's state once as the calendar opens; after that only `calendarChanged{access}`, a failed read
        // and, while a restore shows, the minute tick ask again.
        if errorMessage == nil { await refreshStoreState() }
        guard isVisible, visibilityGeneration == visibleGeneration, !Task.isCancelled, timerTask == nil else { return }
        timerTask = Task { [weak self] in
            while !Task.isCancelled {
                do { try await Task.sleep(for: .seconds(60)) } catch { return }
                guard let self, !Task.isCancelled else { return }
                await self.minuteTick()
            }
        }
    }
    /// The minute's tick (decision 9): no network of its own. Left open overnight, it finds the new day; the core
    /// refreshes a shown window every 5 minutes by itself, and the tick only renews that subscription before its lease
    /// ends.
    func minuteTick() async {
        if rollOverIfTheDayEnded() { await load(refresh: true); return }
        // A restore under way is checked each minute too, should nothing else be announced when it ends.
        if storeNotices.contains(.restoring) { await refreshStoreState() }
        if let subscribedAt, clock().timeIntervalSince(subscribedAt) >= Self.subscriptionRenewal { await load(refresh: true) }
    }
    /// The core's `calendarChanged` for the week's accounts: a changed window or connections is read again (a local
    /// read; decision 5 replaces the poll), and a changed access re-reads the device file's state (a restore ending).
    private func observeChanges(_ visibleGeneration: UInt64) {
        changesTask?.cancel()
        guard let calendarService = service as? any AccountCalendar else { return }
        changesTask = Task { [weak self] in
            for await change in await calendarService.calendarChanges()
            where change.scope == .window || change.scope == .connections || change.scope == .access {
                guard let self, self.isVisible, self.visibilityGeneration == visibleGeneration, !Task.isCancelled else { return }
                if change.scope == .access { await self.refreshStoreState(); continue }
                // A load on its way (a week move's refresh) is never cancelled by a change: it reads again after.
                if self.isLoading { self.changedWhileLoading = true; continue }
                await self.load(refresh: false)
            }
        }
    }
    /// A change arrived while a load was on its way: read once more now that it ended.
    private var changedWhileLoading = false
    private func rereadIfChanged() {
        guard changedWhileLoading, isVisible else { return }
        changedWhileLoading = false
        Task { await load(refresh: false) }
    }
    /// After midnight, a calendar on the day that ended shows today; another day chosen stays.
    /// True when it moved.
    @discardableResult
    func rollOverIfTheDayEnded() -> Bool {
        let now = clock()
        defer { dayCheckedAt = now }
        guard let checked = dayCheckedAt, !calendar.isDate(checked, inSameDayAs: now), calendar.isDate(selectedDate, inSameDayAs: checked) else { return false }
        selectedDate = now
        return true
    }
    /// Back in front (the window keyed, the app active): today if the day ended, and fresh events.
    func resume() async {
        rollOverIfTheDayEnded()
        await load(refresh: true)
    }
    /// The system's midnight and clock changes, while the calendar shows.
    private func observeDayChanges() {
        let center = NotificationCenter.default
        #if os(iOS)
        let significant = center.publisher(for: UIApplication.significantTimeChangeNotification)
        #else
        let significant = center.publisher(for: .NSSystemClockDidChange)
        #endif
        dayChanges = center.publisher(for: .NSCalendarDayChanged).merge(with: significant)
            .receive(on: DispatchQueue.main)
            .sink { [weak self] _ in
                guard let self, self.isVisible, self.rollOverIfTheDayEnded() else { return }
                Task { await self.load(refresh: true) }
            }
    }
    /// "Show in calendar" while the calendar already shows: its week, then the occurrence once it is there.
    func reveal(_ selection: CalendarEventSelection) async {
        await CalendarTimes.prepare(spans: [(selection.start, selection.start)], zone: calendar.timeZone)
        focus(selection)
        await load(refresh: true)
        settleFocus(selection)
    }
    /// After the read that was to show a focused occurrence. Found in the week shown before it moved, the selection
    /// went with that week: the new one selects it again. Not in the new week either, it is dropped once no other read
    /// is on its way, so a later read never selects it out of nowhere.
    private func settleFocus(_ selection: CalendarEventSelection) {
        if selectedEventID == nil { focus(selection) }
        if pendingSelection == selection, !isLoading { pendingSelection = nil }
    }
    /// Targets the week, calendar and original occurrence of a selection.
    func focus(_ selection: CalendarEventSelection) {
        pendingSelection = selection
        if let date = CalendarTimes.instant(selection.start, calendar: calendar) { selectedDate = date }
        reveal(connectionID: selection.connectionID, calendarID: selection.calendarID)
        applyPendingSelection()
    }
    private func applyPendingSelection() {
        if let id = pendingOpenEventID, snapshot?.events.contains(where: { $0.id == id }) == true {
            pendingOpenEventID = nil
            if let event = snapshot?.events.first(where: { $0.id == id }) { scrollToSelected(event) }
            selectedEventID = id
        }
        guard let selection = pendingSelection, let event = snapshot?.events.first(where: selection.matches) else { return }
        pendingSelection = nil
        scrollToSelected(event)
        selectedEventID = event.id
    }
    /// A popover won't open on an event scrolled out of view: the hours bring a timed event's
    /// start in, whatever they opened on (now, when the grid first showed today's week).
    private func scrollToSelected(_ event: NodeCalendarEvent) {
        guard event.start.kind == .dateTime, let start = CalendarTimes.instant(event.start, calendar: calendar) else { return }
        requestScroll(to: start)
    }
    /// Receipts admitted or read through the shared authority (thread cards,
    /// editor saves) refresh this week once the calendar write is confirmed.
    private func observeReceipts(_ visibleGeneration: UInt64) {
        updatesTask?.cancel()
        let service = service
        updatesTask = Task { [weak self] in
            for await receipt in await service.receiptUpdates() where receipt.calendar == .confirmed {
                guard let self, self.isVisible, self.visibilityGeneration == visibleGeneration else { return }
                await self.load(refresh: true)
            }
        }
    }
    func edit(_ event: NodeCalendarEvent) {
        guard editor == nil else {return}
        selectedEventID=nil
        editor=CalendarEventEditorViewModel(event:event,service:service)
    }
    func editorDidClose() async {
        let saved=editor?.receipt?.calendar == .confirmed
        editor=nil
        if saved {await mutationDidSucceed()}
    }
    public func mutationDidSucceed() async { await load(refresh: true) }
    /// The invitation response model for an attendee event linked to an
    /// invitation message, or nil when the event offers no response.
    func responses(for event: NodeCalendarEvent) -> ThreadInvitationViewModel? {
        guard !event.messageID.isEmpty, !event.attendeeAddress.isEmpty, !event.cancelled,
              event.organizer.lowercased() != event.attendeeAddress.lowercased() else { return nil }
        // The event's account answers its invitation: a Direct account's own calendar never waits on the Node's.
        if let account = connectionAccounts[event.connectionID] { responseMessageAccounts[event.messageID] = account }
        if let responseModel { return responseModel }
        let model = ThreadInvitationViewModel(service: service, intents: intents)
        model.messageAccount = { [weak self] in self?.responseMessageAccounts[$0] }
        responseModel = model
        return model
    }
    /// Accept, Maybe and Decline for a Google invitation with no linked invitation email: Google lets its attendee
    /// answer the event itself. Nil when the email's card answers it, or nothing does.
    func answering(_ event: NodeCalendarEvent) -> CalendarEventAnswers.Target? {
        guard let connection = connections.first(where: { $0.id == event.connectionID }),
              CalendarEventAnswers.offers(event, connection: connection) else { return nil }
        let model = answerModel ?? CalendarEventAnswers(service: service) { [weak self] in await self?.mutationDidSucceed() }
        answerModel = model
        return .init(model: model, connection: connection)
    }
    /// The linked invitation card that answers this exact event.
    static func responseCard(for event: NodeCalendarEvent, in model: ThreadInvitationViewModel) -> ThreadInvitationCardModel? {
        model.cards(forMessageID: event.messageID).first { $0.invitation.calendarEventID == event.id || $0.event?.id == event.id }
    }
    /// Bounded, provider-free per-connection (or per-account: the merged calendar's) refresh codes in plain language.
    nonisolated static func connectionMessage(_ code: String) -> String {
        switch code {
        case "events_skipped": "Some events couldn’t be shown"
        case "unavailable": "Refresh failed"
        case "unreadable": "Couldn’t be read"
        default: code
        }
    }
    /// The agenda's later pages again, from the stored projection, as the first page was refreshed.
    private func refreshAgendaLater(generation current: UInt64) async {
        await refreshAgendaEarlier(generation: current)
        guard let interval, let last = agendaEnd else { return }
        let agenda = agendaGeneration
        var start = interval.end
        var events: [String: NodeCalendarEvent] = [:]
        while start < last {
            guard let end = calendar.date(byAdding: .day, value: Self.agendaPageDays, to: start),
                  let timed = try? await service.timedWindow(Self.request(.init(start: start, end: end), timezoneID: timezoneID, refresh: false)),
                  generation == current, agenda == agendaGeneration else { return }
            remember(timed)
            for event in timed.snapshot.events { events[event.id] = event }
            start = end
        }
        let later = events.values.sorted { $0.id < $1.id }
        await CalendarTimes.prepare(unresolved(later), zone: calendar.timeZone)
        // A page read meanwhile (`loadMoreAgenda`) is kept: these pages no longer reach the end.
        guard generation == current, agenda == agendaGeneration, agendaEnd == last else { return }
        agendaLater = later
    }
    /// The agenda's earlier pages again, from the stored projection.
    private func refreshAgendaEarlier(generation current: UInt64) async {
        guard let interval, let first = agendaStart else { return }
        let agenda = agendaGeneration
        var events: [String: NodeCalendarEvent] = [:]
        var start = first
        while start < interval.start {
            let end = min(calendar.date(byAdding: .day, value: Self.agendaPageDays, to: start) ?? interval.start, interval.start)
            guard let timed = try? await service.timedWindow(Self.request(.init(start: start, end: end), timezoneID: timezoneID, refresh: false)),
                  generation == current, agenda == agendaGeneration else { return }
            remember(timed)
            for event in timed.snapshot.events { events[event.id] = event }
            start = end
        }
        let earlier = events.values.sorted { $0.id < $1.id }
        await CalendarTimes.prepare(unresolved(earlier), zone: calendar.timeZone)
        // A page read meanwhile (`loadEarlierAgenda`) is kept: these pages no longer reach the start.
        guard generation == current, agenda == agendaGeneration, agendaStart == first else { return }
        agendaEarlier = earlier
    }
    /// A hidden Calendar shows nothing: what was open over it closes.
    func closePresented() {
        selectedEventID = nil
        editor?.cancel()
        editor = nil
    }
    public func stop() {
        if isVisible { dayCheckedAt = clock() }
        dayChanges = nil
        isVisible = false; visibilityGeneration &+= 1
        generation &+= 1; requestTask?.cancel(); requestTask = nil; prefetchTask?.cancel(); prefetchTask = nil
        timerTask?.cancel(); timerTask = nil; updatesTask?.cancel(); updatesTask = nil; isLoading = false
        changesTask?.cancel(); changesTask = nil; subscribedAt = nil
        responseModel?.stop()
    }
    func waitForPrefetch() async { await prefetchTask?.value }
    private func prefetch(interval: DateInterval, generation current: UInt64) {
        let calendar = calendar, timezone = timezoneID, range = range
        let step: CalendarRangeStep = switch range {
        case .threeDay: .threeDay
        case .month: .month
        default: .week
        }
        let pages = [-1, 1].compactMap { offset in
            step.date(range == .month ? calendar.date(byAdding: .day, value: 15, to: interval.start) ?? interval.start : interval.start, by: offset, calendar: calendar)
                .flatMap { self.interval(for: range, around: $0) }
        }
        prefetchTask = Task { [weak self] in
            guard let self else { return }
            for page in pages {
                guard !Task.isCancelled, generation == current else { return }
                do {
                    // Prefetches read the core's copy; they never fetch providers (the core reads a Node's missing
                    // week in the background).
                    let result = try await Self.timedWindow(service, page, timezoneID: timezone, refresh: false, calendar: calendar)
                    guard generation == current, !Task.isCancelled else { return }
                    remember(result)
                    // The next page drawn asks no core while it draws.
                    await CalendarTimes.prepare(unresolved(result.snapshot.events), zone: calendar.timeZone)
                    guard generation == current, !Task.isCancelled else { return }
                    keepNeighbour(page, result.snapshot)
                } catch { return }
            }
        }
    }
    /// The window read for what `snapshot` holds.
    private var snapshotInterval: DateInterval?
    /// The core reads at most 31 days at a time: a longer interval (a month's six weeks) is read in parts of four
    /// weeks and put together, as one window of the whole.
    nonisolated static let windowPartDays = 28
    nonisolated static func timedWindow(
        _ service: any CalendarServing, _ interval: DateInterval, timezoneID: String, refresh: Bool, calendar: Calendar
    ) async throws -> CalendarTimedWindow {
        let parts = windowParts(interval, calendar: calendar)
        guard parts.count > 1 else { return try await service.timedWindow(request(interval, timezoneID: timezoneID, refresh: refresh)) }
        var read: [CalendarTimedWindow] = []
        for part in parts { read.append(try await service.timedWindow(request(part, timezoneID: timezoneID, refresh: refresh))) }
        return merged(read, window: request(interval, timezoneID: timezoneID, refresh: refresh).window)
    }
    nonisolated static func windowParts(_ interval: DateInterval, calendar: Calendar) -> [DateInterval] {
        // The agenda's 30 days are one read, as they always were.
        guard CalendarWeekLayout.dayCount(interval, calendar: calendar) > agendaPageDays else { return [interval] }
        var parts: [DateInterval] = []
        var start = interval.start
        while start < interval.end {
            let end = min(calendar.date(byAdding: .day, value: windowPartDays, to: start) ?? interval.end, interval.end)
            guard end > start else { break }
            parts.append(DateInterval(start: start, end: end))
            start = end
        }
        return parts
    }
    /// Parts of one window as the window: each event once, with its times; complete only when every part is.
    nonisolated static func merged(_ parts: [CalendarTimedWindow], window: NodeCalendarWindow) -> CalendarTimedWindow {
        var events: [NodeCalendarEvent] = [], times: [CalendarWindowEventTimes?] = [], seen = Set<String>()
        var failures: [String: String] = [:]
        for part in parts {
            for (index, event) in part.snapshot.events.enumerated() where seen.insert(event.id).inserted {
                events.append(event)
                times.append(index < part.times.count ? part.times[index] : nil)
            }
            failures.merge(part.snapshot.failures) { first, _ in first }
        }
        let coverage = parts.first { $0.snapshot.coverage != "complete" }?.snapshot.coverage ?? "complete"
        let refreshedAt = parts.map(\.snapshot.refreshedAt).filter { !$0.isEmpty }.min() ?? ""
        return CalendarTimedWindow(
            snapshot: .init(events: events, window: window, coverage: coverage, refreshedAt: refreshedAt, failures: failures, nextCursor: ""),
            times: times
        )
    }
    private nonisolated static func preservingIncompleteCoverage(_ incoming: NodeCalendarWindowSnapshot, previous: NodeCalendarWindowSnapshot?) -> NodeCalendarWindowSnapshot {
        guard incoming.coverage != "complete", let previous, previous.window == incoming.window else { return incoming }
        var result = incoming
        var events = Dictionary(previous.events.map { ($0.id, $0) }, uniquingKeysWith: { _, latest in latest })
        for event in incoming.events { events[event.id] = event }
        result.events = events.values.sorted { $0.id < $1.id }
        result.refreshedAt = previous.refreshedAt
        return result
    }
    private func persistSettings() {
        guard hasSavedFilters, let files else { return }
        try? files.saveViewSettings(.init(
            timezoneID: timezoneID, showDeclined: showDeclined,
            visible: visibleCalendars.union(otherAccountsSettings.visible),
            known: knownCalendars.union(visibleCalendars).union(otherAccountsSettings.known)))
    }
    nonisolated static func request(_ interval: DateInterval, timezoneID: String, refresh: Bool) -> NodeCalendarWindowRequest {
        let formatter = ISO8601DateFormatter()
        return .init(window: .init(start: formatter.string(from: interval.start), end: formatter.string(from: interval.end), timezone: timezoneID), cursor: "", refresh: refresh)
    }
    static func message(_ error: Error) -> String {
        if error is CalendarNodeDisabled { return CalendarAvailability.disabled.settingsMessage ?? "" }
        return switch error as? NodeCalendarError {
        case .unsupported: CalendarAvailability.updateRequired.settingsMessage ?? ""
        case .unauthorized: "Calendar authorization expired. Reconnect in Settings."
        case .deliveryUncertain: "Finishing setup… Refresh to check."
        case .conflict: "Calendar changed. Refresh and try again."
        default: "Calendar could not refresh. Cached events remain available."
        }
    }
}


#if DEBUG
#if os(iOS)
/// The phone's week grid over a design scenario (`CalendarDesignPreview`), for UI tests that touch it: the iPhone app
/// shows it over the mail with `PLAINPOST_CALENDAR_WEEK_PREVIEW=<scenario>`.
public struct CalendarWeekPreviewScreen: View {
    @State private var model: CalendarWeekViewModel

    public init(scenario: String) {
        let model = CalendarDesignPreview.model(scenario: scenario)
        model.mode = .week
        _model = State(initialValue: model)
    }

    public var body: some View {
        CalendarWeekGrid(model: model)
            .background(PlainpostTokens.Palette.canvas.ignoresSafeArea())
            .task {
                // The calendar's rules come with the app's runtime, which may start after this does: until then
                // nothing is placed, so read again.
                for _ in 0..<60 {
                    await model.load(refresh: true)
                    if !model.placements.isEmpty || Task.isCancelled { break }
                    try? await Task.sleep(for: .milliseconds(500))
                }
            }
    }
}

/// The whole iPhone calendar (toolbar, views, swipes, sheets) over a design scenario, in any view: the iPhone app shows
/// it over the mail with `PLAINPOST_CALENDAR_PREVIEW=<scenario>` and `PLAINPOST_CALENDAR_PREVIEW_MODE=<day|threeDay|week|
/// month|agenda>`. "busy" fills every day: meetings at the same hours, overlaps, all-day and multi-day events.
public struct CalendarPreviewScreen: View {
    @State private var model: CalendarWeekViewModel

    public init(scenario: String, mode: String?) {
        if let mode = mode.flatMap(CalendarViewMode.init(rawValue:)) {
            UserDefaults.standard.set(mode.rawValue, forKey: CalendarViewMode.storageKey)
        }
        _model = State(initialValue: CalendarDesignPreview.model(scenario: scenario))
    }

    public var body: some View {
        NavigationStack {
            MobileCalendarLoaded(model: model, isShown: true, openMessage: { _ in }, openSettings: {})
                .navigationBarTitleDisplayMode(.inline)
        }
        .background(PlainpostTokens.Palette.canvas.ignoresSafeArea())
        .task {
            // The calendar's rules come with the app's runtime, which may start after this does.
            for _ in 0..<60 {
                try? await Task.sleep(for: .milliseconds(500))
                if !model.timedEvents.isEmpty || Task.isCancelled { break }
                await model.load(refresh: true)
            }
        }
    }
}
#endif

@_spi(DesignPreview)
public enum CalendarDesignPreview {
    @MainActor public static func model(scenario: String) -> CalendarWeekViewModel {
        let now = ISO8601DateFormatter().date(from: "2026-09-16T10:00:00Z")!
        let model = CalendarWeekViewModel(service: CalendarFixtureService(scenario: scenario), clock: { now })
        model.chooseTimeZone("Europe/Zurich")
        return model
    }
    #if os(macOS)
    @MainActor public static func view(scenario: String) -> AnyView { AnyView(CalendarWeekView(model: model(scenario: scenario))) }
    @MainActor public static func allDayDetailsView() -> AnyView {
        var event = CalendarFixtureService(scenario: "all-day").event("offsite", "Team offsite", "2026-09-16", "2026-09-17", allDay: true)
        event.start.timezone = "Pacific/Auckland"; event.end.timezone = "Pacific/Auckland"
        var display = Calendar(identifier: .gregorian)
        display.timeZone = TimeZone(identifier: "America/Los_Angeles")!
        return AnyView(CalendarEventPopover(event: event, calendarName: "Work", calendar: display).frame(maxWidth: .infinity, maxHeight: .infinity).background(PlainpostTokens.Palette.canvas))
    }
    /// The Mac's popover over the busy day's Google invitation: in the account's own calendar, answered from here.
    @MainActor public static func inviteDetailsView() -> AnyView {
        let fixture = CalendarFixtureService(scenario: "busy")
        var event = fixture.event("invite-2026-09-16", "Quarterly planning", "2026-09-16T14:30:00+02:00", "2026-09-16T15:30:00+02:00", needsAction: true)
        event.calendarID = "primary"
        event.organizer = "maria.chen@example.test"
        event.canRespond = true
        event.location = "Kalkbreite, Badenerstrasse 171, 8003 Zürich"
        event.conferenceURL = "https://meet.google.com/abc-defg-hij"
        event.notes = ""
        event.providerLink = "https://www.google.com/calendar/event?eid=design-invite"
        event.disabledReason = ""
        let connection = NodeCalendarConnection(id: "design", generation: 1, kind: .google, sendingMailbox: "", attendeeAddress: "me@example.test", delivery: .google, enabled: true)
        var display = Calendar(identifier: .gregorian)
        display.timeZone = TimeZone(identifier: "Europe/Zurich")!
        let popover = CalendarEventPopover(
            event: event, calendarName: "me@example.test", calendar: display, tint: CalendarEventColor.color("#2E9C9C"), account: "me@example.test",
            answering: .init(model: CalendarEventAnswers(service: fixture), connection: connection))
        return AnyView(popover.fixedSize(horizontal: false, vertical: true).padding(24).frame(maxWidth: .infinity, maxHeight: .infinity).background(PlainpostTokens.Palette.canvas))
    }
    @MainActor public static func reconnectView() -> AnyView {
        let model = CalendarSettingsModel(service: CalendarFixtureService(scenario: "normal"))
        model.beginReconnect(.init(id: "design", generation: 1, kind: .google, sendingMailbox: "", attendeeAddress: "me@example.test", delivery: .google, enabled: true))
        return AnyView(CalendarSettingsView(model: model).frame(width: 760).padding(24).frame(maxWidth: .infinity, maxHeight: .infinity).background(PlainpostTokens.Palette.canvas))
    }

    #endif
}
private struct CalendarFixtureService: CalendarServing {
    let scenario: String
    func capabilities() async throws -> NodeCalendarCapabilities { .init(version: 1, providers: [.google, .caldav], enabled: true, google: .init(clientID: "calendar-client.example.apps.googleusercontent.com")) }
    func connections() async throws -> [NodeCalendarConnection] { [.init(id: "design", generation: 1, kind: .google, sendingMailbox: "", attendeeAddress: "me@example.test", delivery: .google, enabled: true, calendars: [.init(id: "work", name: "Work", color: "#557AC6", timezone: "Europe/Zurich", writable: true, scheduling: true), .init(id: "personal", name: "Personal", color: "#488A78", timezone: "Europe/Zurich", writable: false, scheduling: false), .init(id: "primary", name: "me@example.test", color: "#2E9C9C", timezone: "Europe/Zurich", writable: true, scheduling: true)])] }
    func window(_ request: NodeCalendarWindowRequest) async throws -> NodeCalendarWindowSnapshot {
        var events: [NodeCalendarEvent] = []
        if scenario == "busy" {
            events = busyEvents(request.window)
        } else if scenario == "overlap" {
            events = [event("review", "Product review", "2026-09-16T09:00:00+02:00", "2026-09-16T11:30:00+02:00"), event("planning", "Weekly planning", "2026-09-16T09:30:00+02:00", "2026-09-16T11:00:00+02:00"), event("design", "Design discussion", "2026-09-16T10:00:00+02:00", "2026-09-16T12:00:00+02:00", needsAction: true)]
        } else if scenario == "all-day-many" {
            // More all-day events on one day than the all-day band shows (day and week views): it scrolls them (CalendarDayAllDayBand).
            events = ["Public holiday", "Team offsite · Zürich", "Planning deadline", "Anna’s birthday", "Release freeze", "Office closed"]
                .enumerated().map { event("all-day-\($0.offset)", $0.element, "2026-09-16", "2026-09-17", allDay: true, personal: $0.offset.isMultiple(of: 2)) }
                + [event("lunch", "Lunch with Anna", "2026-09-16T12:00:00+02:00", "2026-09-16T13:00:00+02:00", personal: true)]
        } else if scenario == "all-day" {
            events = [event("trip", "Team offsite · Zürich", "2026-09-14", "2026-09-17", allDay: true), event("leave", "Annual leave", "2026-09-17", "2026-09-21", allDay: true, personal: true), event("deadline", "Planning deadline", "2026-09-16", "2026-09-17", allDay: true)]
        } else {
            events = [event("standup", "Team check-in", "2026-09-14T09:00:00+02:00", "2026-09-14T09:45:00+02:00"), event("focus", "Product direction", "2026-09-15T10:00:00+02:00", "2026-09-15T11:30:00+02:00"), event("lunch", "Lunch with Anna", "2026-09-16T12:00:00+02:00", "2026-09-16T13:00:00+02:00", personal: true), event("review", "Design review", "2026-09-17T09:30:00+02:00", "2026-09-17T11:00:00+02:00", needsAction: true), event("walk", "Afternoon walk", "2026-09-18T14:00:00+02:00", "2026-09-18T15:00:00+02:00", personal: true), event("birthday", "Anna’s birthday", "2026-09-19", "2026-09-20", allDay: true, personal: true)]
        }
        return .init(events: events, window: request.window, coverage: "complete", refreshedAt: "2026-09-16T10:00:00Z", failures: [:], nextCursor: "")
    }
    /// Every day of the window: a stand-up, two meetings at the same time, a long afternoon one, an evening one every
    /// other day; leave over several days and a day off now and then.
    private func busyEvents(_ window: NodeCalendarWindow) -> [NodeCalendarEvent] {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: "Europe/Zurich")!
        let formatter = ISO8601DateFormatter()
        formatter.timeZone = calendar.timeZone
        let days = DateFormatter()
        days.calendar = calendar; days.timeZone = calendar.timeZone; days.locale = Locale(identifier: "en_US_POSIX"); days.dateFormat = "yyyy-MM-dd"
        guard let start = formatter.date(from: window.start), let end = formatter.date(from: window.end) else { return [] }
        var result: [NodeCalendarEvent] = []
        var day = calendar.startOfDay(for: start)
        while day < end {
            let ordinal = calendar.ordinality(of: .day, in: .era, for: day) ?? 0
            let key = days.string(from: day)
            func at(_ hour: Int, _ minute: Int) -> String { formatter.string(from: calendar.date(bySettingHour: hour, minute: minute, second: 0, of: day)!) }
            let weekend = calendar.isDateInWeekend(day)
            if !weekend {
                result.append(event("standup-\(key)", "Team stand-up", at(9, 0), at(9, 30)))
                result.append(event("appointment-\(key)", "Appointment at the barber", at(12, 15), at(13, 0), personal: true))
                result.append(event("haircut-\(key)", "Haircut · Sumatrastrasse 25", at(12, 15), at(13, 0)))
                if ordinal % 2 == 0 { result.append(event("review-\(key)", "Design review", at(12, 30), at(14, 0), needsAction: true)) }
                result.append(event("physio-\(key)", "Physiotherapy", at(16, 0), at(17, 0), personal: true))
            }
            if key == "2026-09-16" { result = detailedEvents(result, at: at) }
            if ordinal % 3 == 0 { result.append(event("coffee-\(key)", "Coffee", at(14, 0), at(14, 30), personal: true)) }
            if ordinal % 2 == 1 { result.append(event("dinner-\(key)", "Dinner with friends", at(19, 0), at(21, 30), personal: true)) }
            if ordinal % 7 == 0, let next = calendar.date(byAdding: .day, value: 10, to: day) {
                result.append(event("leave-\(key)", "Anna (Time off - 10 days)", key, days.string(from: next), allDay: true, personal: true))
            }
            if ordinal % 5 == 0, let next = calendar.date(byAdding: .day, value: 1, to: day) {
                result.append(event("holiday-\(key)", "Public holiday", key, days.string(from: next), allDay: true))
            }
            day = calendar.date(byAdding: .day, value: 1, to: day)!
        }
        return result
    }
    /// The details sheet's cases on the preview's day: a weekly call with a Zoom link, a link in its notes and a
    /// Google page; the physiotherapy as a shared family calendar has it (a group calendar's organizer, no
    /// invitation, an address); an invitation to answer as Google shows one: in the account's own calendar (named
    /// after its address), answerable at Google, its email never opened here.
    private func detailedEvents(_ events: [NodeCalendarEvent], at: (Int, Int) -> String) -> [NodeCalendarEvent] {
        var sync = event("sync-2026-09-16", "Product sync", at(10, 30), at(11, 15))
        sync.location = "https://us02web.zoom.us/j/81234567890?pwd=design"
        sync.notes = "Agenda:<br>1. Launch checklist<br>2. Calendar polish<br><br>Doc: <a href=\"https://docs.example.test/sync\">https://docs.example.test/sync</a><br>Dial in from the Zoom app if the link doesn’t open. Bring the numbers from last week and anything blocking the release, so we can close it out before Friday."
        sync.recurring = true
        sync.providerLink = "https://www.google.com/calendar/event?eid=design-sync"
        sync.canEditOccurrence = true
        sync.disabledReason = ""
        var invite = event("invite-2026-09-16", "Quarterly planning", at(14, 30), at(15, 30), needsAction: true)
        invite.calendarID = "primary"
        invite.organizer = "maria.chen@example.test"
        invite.canRespond = true
        invite.location = "Kalkbreite, Badenerstrasse 171, 8003 Zürich"
        invite.conferenceURL = "https://meet.google.com/abc-defg-hij"
        invite.notes = ""
        invite.providerLink = "https://www.google.com/calendar/event?eid=design-invite"
        invite.disabledReason = ""
        return events.map { event in
            guard event.id == "physio-2026-09-16" else { return event }
            var physio = event
            physio.title = "16:00 фізіотерапія"
            physio.organizer = "family08403246268441303908@group.calendar.google.com"
            physio.response = .none
            physio.location = "Sumatrastrasse 25, 8006 Zürich"
            physio.notes = ""
            physio.providerLink = "https://www.google.com/calendar/event?eid=design-physio"
            physio.canEditOccurrence = true
            physio.disabledReason = ""
            return physio
        } + [sync, invite]
    }
    fileprivate func event(_ id: String, _ title: String, _ start: String, _ end: String, allDay: Bool = false, personal: Bool = false, needsAction: Bool = false) -> NodeCalendarEvent {
        .init(id: id, connectionID: "design", calendarID: personal ? "personal" : "work", recurrenceID: "", organizer: "anna@example.test", revision: "1", sequence: 0, stamp: "", title: title, location: "Zürich", notes: "Discuss this week’s plans and next steps.", start: .init(kind: allDay ? .date : .dateTime, value: start, timezone: "Europe/Zurich"), end: .init(kind: allDay ? .date : .dateTime, value: end, timezone: "Europe/Zurich"), recurring: false, cancelled: false, attendeeAddress: "me@example.test", response: needsAction ? .needsAction : .accepted, canEditOccurrence: false, canEditSeries: false, canRespond: false, disabledReason: "Read-only calendar overview", threadID: "", messageID: "", providerLink: "")
    }
    func configure(_ command: NodeCalendarConnectionCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unsupported }
    func disconnect(_ command: NodeCalendarDisconnectCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unsupported }
    func event(id: String) async throws -> NodeCalendarEvent { throw NodeCalendarError.unsupported }
    func invitations(messageIDs: [String]) async throws -> [NodeCalendarInvitation] { [] }
    /// An answer is Google's to deliver: confirmed at once.
    func submit(_ command: NodeCalendarCommand) async throws -> NodeCalendarReceipt {
        guard command.response != nil else { throw NodeCalendarError.unsupported }
        return .init(operationID: command.operationID, owner: .google, calendar: .confirmed, delivery: .notNeeded, code: "", eventID: command.eventID, revision: command.revision)
    }
    func receipts(operationIDs: [String]) async throws -> [NodeCalendarReceipt] { [] }
}
#endif
