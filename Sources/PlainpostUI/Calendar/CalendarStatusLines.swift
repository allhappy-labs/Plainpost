import PlainpostAccountRuntime
import PlainpostCalendarPresentation
import SwiftUI

/// What the lines over the calendar say, on both apps: only what isn't its usual state. Events read from the device's
/// copy while the refresh runs say nothing: the refresh replaces them.
enum CalendarStatusLine: Equatable, Identifiable {
    /// The first read, with nothing cached to show meanwhile.
    case loading
    case error(String)
    /// One connection's refresh didn't finish: the others' events still show.
    case connection(String)
    /// A create that couldn't be made.
    case notice(String)
    /// Read, and there is no calendar connected. `onlyDirect`: every account's calendar is this device's own (P7-u2).
    case empty(onlyDirect: Bool = false)
    /// A Direct Google account's calendar waits for Google's consent (decision 15). `alone`: nothing else is connected.
    case needsCalendarAccess(alone: Bool)
    /// The device calendar file's state (R7): a restore under way, or one given up on.
    case store(CalendarStoreNotice)

    var id: String {
        switch self {
        case .loading: "loading"
        case .error: "error"
        case let .connection(text): "connection." + text
        case .notice: "notice"
        case .empty: "empty"
        case .needsCalendarAccess: "needsCalendarAccess"
        case let .store(notice): "store." + notice.id
        }
    }

    static let emptyText = "Connect Google Calendar or CalDAV to see your week."
    /// A Direct account's calendar is its own CalDAV server (decision 5).
    static let directEmptyText = "Connect your calendar’s CalDAV server to see your week."
    /// A Direct Google account's calendar, before Google allows it (decision 15).
    static let googleAccessText = "Allow Google Calendar access to see your week."
    static let googleAccessAlsoText = "A Google account’s calendar isn’t allowed yet."
    /// A calendar account whose failure shows before its address was ever read.
    static let unknownAccountLabel = "One calendar account"

    /// `label` names each `connectionErrors` key (`CalendarWeekViewModel.failureLabel`: a connection, or an account by
    /// its address); a line sorts by what it shows.
    static func lines(
        isLoading: Bool, hasSnapshot: Bool, error: String?,
        connectionErrors: [String: String], notice: String?, hasConnections: Bool, onlyDirect: Bool = false,
        googleAccessNeeded: Bool = false, storeNotices: [CalendarStoreNotice] = [], label: (String) -> String = { $0 }
    ) -> [CalendarStatusLine] {
        var lines: [CalendarStatusLine] = storeNotices.filter(\.showsOverWeek).map { .store($0) }
        // While the calendars are being restored, nothing is offered as if none were set up.
        let restoring = storeNotices.contains(.restoring)
        if isLoading, !hasSnapshot { lines.append(.loading) }
        if let error { lines.append(.error(error)) }
        // Two accounts with no address yet would say the same thing twice: once is enough.
        let failures = Set(connectionErrors.map { label($0.key) + ": " + CalendarWeekViewModel.connectionMessage($0.value) })
        for text in failures.sorted() {
            lines.append(.connection(text))
        }
        if let notice { lines.append(.notice(notice)) }
        if hasSnapshot, !isLoading, error == nil, !restoring {
            if googleAccessNeeded {
                lines.append(.needsCalendarAccess(alone: !hasConnections))
            } else if !hasConnections {
                lines.append(.empty(onlyDirect: onlyDirect))
            }
        }
        return lines
    }

    @MainActor static func lines(of model: CalendarWeekViewModel) -> [CalendarStatusLine] {
        let labels = Dictionary(uniqueKeysWithValues: model.connectionErrors.keys.map { ($0, model.failureLabel($0)) })
        return lines(
            isLoading: model.isLoading, hasSnapshot: model.snapshot != nil, error: model.errorMessage,
            connectionErrors: model.connectionErrors, notice: model.creates.notice, hasConnections: !model.connections.isEmpty,
            onlyDirect: CalendarAccessCopy.onlyDirect(model.service as? any AccountCalendar),
            googleAccessNeeded: !model.googleAccessNeeded.isEmpty, storeNotices: model.storeNotices,
            label: { labels[$0] ?? $0 }
        )
    }
}

/// The lines over the grid, the same on both apps.
struct CalendarStatusLines: View {
    @ObservedObject var model: CalendarWeekViewModel
    @ObservedObject private var creates: CalendarCreateCoordinator
    /// Nil where the calendar can't be set up (the Mac's cached calendar).
    let openSettings: (() -> Void)?
    @Environment(\.plainpostSettingsHost) private var settingsHost

    init(model: CalendarWeekViewModel, openSettings: (() -> Void)?) {
        self.model = model
        _creates = ObservedObject(wrappedValue: model.creates)
        self.openSettings = openSettings
    }

    var body: some View {
        // A stack (both apps put the lines in a zero-spacing stack already), so the task below runs with no line too.
        VStack(spacing: 0) { lines }
            // Which Direct Google accounts wait for Google, each time the calendars are read again.
            .task(id: model.connections) {
                await model.refreshGoogleAccess(isGoogleAccount: settingsHost.calendarGoogleConsent?.isGoogleAccount)
            }
    }

    private var lines: some View {
        ForEach(CalendarStatusLine.lines(of: model)) { line in
            switch line {
            case .loading:
                LoadingRow("Loading calendar…")
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .padding(.horizontal, PlainpostTokens.Spacing.l)
                    .padding(.vertical, PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs)
            case let .error(text):
                PlainpostNotice(.error, message: text, systemImage: "exclamationmark.triangle", style: .strip)
                    .accessibilityIdentifier("calendar.error")
            case let .connection(text):
                PlainpostNotice(.warning, message: text, systemImage: "exclamationmark.circle", style: .strip)
            case let .notice(text):
                PlainpostNotice(
                    .warning, message: text, systemImage: "calendar.badge.exclamationmark", style: .strip,
                    dismiss: { model.creates.dismissNotice() }
                ) {
                    if let openSettings {
                        Button("Settings", action: openSettings)
                            .buttonStyle(.plainpost(.secondary, size: .small))
                    }
                }
                .accessibilityIdentifier("calendar.create.notice")
            case let .empty(onlyDirect):
                PlainpostNotice(.neutral, message: onlyDirect ? CalendarStatusLine.directEmptyText : CalendarStatusLine.emptyText, systemImage: "calendar", style: .strip) {
                    if let openSettings {
                        Button("Connect calendar", action: openSettings)
                            .buttonStyle(.plainpost(.secondary, size: .small))
                    }
                }
                .accessibilityIdentifier("calendar.empty")
            case let .needsCalendarAccess(alone):
                PlainpostNotice(.neutral, message: alone ? CalendarStatusLine.googleAccessText : CalendarStatusLine.googleAccessAlsoText, systemImage: "calendar.badge.plus", style: .strip) {
                    if let openSettings {
                        Button(CalendarAccessCopy.Action.allowCalendarAccess.title) {
                            CalendarGoogleAccessRequest.shared.request()
                            openSettings()
                        }
                        .buttonStyle(.plainpost(.secondary, size: .small))
                        .accessibilityIdentifier(CalendarAccessCopy.Action.allowCalendarAccess.identifier)
                    }
                }
                .accessibilityIdentifier("calendar.needsCalendarAccess")
            case let .store(notice):
                CalendarStoreNoticeStrip(notice: notice) { model.dismissStoreNotice(notice) }
            }
        }
    }
}
