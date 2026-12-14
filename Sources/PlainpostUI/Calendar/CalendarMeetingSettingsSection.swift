import Combine
import Foundation
import PlainpostCalendarPresentation
import PlainpostCore
import PlainpostNodeTransport
import SwiftUI

/// Settings › Calendars › New events: the personal meeting link (any service's: Zoom, Meet, Teams…) and the calendar
/// new events start on, both in the synced calendar preferences. The link keeps its first record and field names
/// (`zoom`, `zoomLink`): other devices and the Sync Node read them.
@MainActor
final class CalendarMeetingSettingsModel: ObservableObject {
    static let invalidZoomLinkMessage = "That doesn't look like a meeting link. Paste the whole link, starting with https://."
    static let linkLabel = "Meeting link"
    static let linkPrompt = "https://…"
    static let footer = "New events can add your personal meeting link — Zoom, Meet, Teams or any other."

    @Published var zoomLink = ""
    /// What is wrong with what is typed, for as long as it is wrong.
    var zoomLinkMessage: String? { Self.zoomLinkProblem(zoomLink) }
    @Published private(set) var savedZoomLink = ""
    @Published private(set) var defaultCalendarID = ""

    private let preferences: any CalendarPreferencesStore
    private let clock: () -> Date

    init(preferences: any CalendarPreferencesStore, clock: @escaping () -> Date = Date.init) {
        self.preferences = preferences
        self.clock = clock
        reload()
    }

    /// Another device's change doesn't overwrite what is being typed.
    func reload() {
        let saved = preferences.load()
        if zoomLink == savedZoomLink { zoomLink = saved.zoomLink }
        savedZoomLink = saved.zoomLink
        defaultCalendarID = saved.defaultCalendarID
    }

    var canSaveZoomLink: Bool {
        zoomLink.trimmingCharacters(in: .whitespacesAndNewlines) != savedZoomLink && zoomLinkMessage == nil
    }

    static func zoomLinkProblem(_ typed: String) -> String? {
        let trimmed = typed.trimmingCharacters(in: .whitespacesAndNewlines)
        return trimmed.isEmpty || PersonalMeetingLink.validated(trimmed) != nil ? nil : invalidZoomLinkMessage
    }

    /// An empty field removes the link.
    func saveZoomLink() {
        let typed = zoomLink.trimmingCharacters(in: .whitespacesAndNewlines)
        let link: String
        if typed.isEmpty {
            link = ""
        } else if let valid = PersonalMeetingLink.validated(typed) {
            link = valid.absoluteString
        } else {
            return
        }
        zoomLink = link
        update { $0.zoomLink = link }
        savedZoomLink = link
    }

    /// `stored`: a `CalendarChoiceKey`'s stored form, or empty for "Last used".
    func chooseDefaultCalendar(_ stored: String) {
        defaultCalendarID = stored
        update { $0.defaultCalendarID = stored }
    }

    /// One calendar the picker offers: its (account, calendar) key, stored, and its name.
    struct Choice: Equatable, Identifiable {
        let stored: String
        let name: String
        var id: String { stored }
    }

    /// The writable calendars of enabled connections, keyed by (account, calendar): two accounts can name a calendar
    /// alike (P7-g2). A name shared by two calendars also says whose each is.
    static func writableCalendars(_ connections: [NodeCalendarConnection], accounts: [String: String] = [:]) -> [Choice] {
        let enabled = connections.filter(\.enabled)
        let all = enabled.flatMap { connection in connection.calendars.filter(\.writable).map { (connection, $0) } }
        let names = Dictionary(grouping: all, by: { $0.1.name }).mapValues(\.count)
        var seen = Set<String>()
        return all.compactMap { connection, calendar in
            let stored = CalendarChoiceKey(accountID: accounts[connection.id] ?? "", calendarID: calendar.id).stored
            guard seen.insert(stored).inserted else { return nil }
            let name = (names[calendar.name] ?? 0) > 1
                ? calendar.name + " · " + CalendarEventFormPresenter.connectionName(connection) : calendar.name
            return Choice(stored: stored, name: name)
        }
    }

    /// The picker's selection for the saved choice: the offered calendar it names, else "Last used".
    static func selection(_ saved: String, in choices: [Choice]) -> String {
        guard let key = CalendarChoiceKey(stored: saved) else { return "" }
        return choices.first { choice in
            CalendarChoiceKey(stored: choice.stored).map { key.names(calendarID: $0.calendarID, accountID: $0.accountID) } ?? false
        }?.stored ?? ""
    }

    private func update(_ change: (inout CalendarPreferences) -> Void) {
        var saved = preferences.load()
        change(&saved)
        saved.updatedAt = clock()
        preferences.save(saved)
    }
}

/// New events: the calendar they start on and the personal meeting link, below the accounts.
struct CalendarMeetingSettingsSection: View {
    let stores: CalendarRecordStores
    let connections: [NodeCalendarConnection]
    @StateObject private var model: CalendarMeetingSettingsModel

    /// Each connection's account, for the (account, calendar) keys.
    let accounts: [String: String]

    init(stores: CalendarRecordStores, connections: [NodeCalendarConnection], accounts: [String: String] = [:]) {
        self.stores = stores
        self.connections = connections
        self.accounts = accounts
        _model = StateObject(wrappedValue: CalendarMeetingSettingsModel(preferences: stores.preferences))
    }

    var body: some View {
        FormSection(
            "New events", footer: CalendarMeetingSettingsModel.footer
        ) {
            let calendars = CalendarMeetingSettingsModel.writableCalendars(connections, accounts: accounts)
            if !calendars.isEmpty {
                FormPicker(
                    "New events go to",
                    selection: Binding(
                        get: { CalendarMeetingSettingsModel.selection(model.defaultCalendarID, in: calendars) },
                        set: { model.chooseDefaultCalendar($0) }
                    ),
                    options: [FormPickerOption("", "Last used")] + calendars.map { FormPickerOption($0.stored, $0.name) },
                    identifier: "calendar.meeting.defaultCalendar"
                )
            }
            FormTextField(
                CalendarMeetingSettingsModel.linkLabel, text: $model.zoomLink, prompt: CalendarMeetingSettingsModel.linkPrompt, kind: .url, isInvalid: model.zoomLinkMessage != nil,
                identifier: "calendar.meeting.zoomLink", onSubmit: { model.saveZoomLink() }
            )
            if let message = model.zoomLinkMessage {
                FormStatus(.attention, message)
                    .accessibilityIdentifier("calendar.meeting.zoomLinkMessage")
            }
            if model.canSaveZoomLink {
                FormActionRow {
                    FormButton("Save", role: .primary, identifier: "calendar.meeting.saveZoomLink") { model.saveZoomLink() }
                }
            }
        }
        .onReceive(stores.remoteChanges.receive(on: DispatchQueue.main)) { model.reload() }
    }
}
