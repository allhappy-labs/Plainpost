import PlainpostCore
#if canImport(UIKit)
import UIKit
#endif
import SwiftUI

/// One row of Settings › Inbox › Splits: Important (fixed first), All (fixed second, with its
/// switch), then each split with where its mail comes from.
struct InboxSettingsSplitRow: Identifiable, Equatable {
    static let footer = "Mail goes to the first split that matches, in this order. Mail no split takes stays in Important. All shows your whole Inbox."
    /// The All tab's row: fixed, with a switch instead of Edit or Remove.
    static let all = InboxSettingsSplitRow(
        id: .all, title: InboxSplitsModel.allTitle, detail: "Your whole Inbox",
        isFixed: true, isEditable: false, alsoShowInImportant: false, problem: nil, removal: nil
    )
    static let unreadableFilter = "Filter can't be read"
    /// A Label condition naming a label that no longer exists (it matches nothing).
    static let removedLabel = "Label removed"

    /// How Remove goes: a category split at once (the library adds it back); a filter or
    /// label split after asking, since a filter's conditions are lost.
    enum Removal: Equatable {
        case immediate
        case confirm(title: String, message: String)
    }

    let id: InboxSplitID
    let title: String
    /// "Always first", "Category: Newsletters", "Label: Work", "Filter: from anna@x.com".
    let detail: String
    /// Important and All: no "Also show in Important", Edit, Remove or drag.
    let isFixed: Bool
    /// Filter splits open the editor.
    let isEditable: Bool
    let alsoShowInImportant: Bool
    /// "Filter can't be read": a search the parser can't read (say, one from a newer
    /// device). It matches nothing until it's edited.
    let problem: String?
    /// Nil for Important and All, which can't be removed.
    let removal: Removal?

    static let alsoInImportant = "Also in Important"

    /// The row's second line: where its mail comes from, and "Also in Important" when it is.
    var subtitle: String { alsoShowInImportant ? "\(detail) · \(Self.alsoInImportant)" : detail }

    /// `unreadableQueries`: the `query:` values the core's grammar can't read (`InboxSplitsModel.unreadableQueries`,
    /// through `ParseSearchQuery`).
    static func rows(
        splits: [InboxSplit], labels: [MailLabelDefinition], unreadableQueries: Set<String> = []
    ) -> [InboxSettingsSplitRow] {
        let important = InboxSettingsSplitRow(
            id: .important, title: InboxSplitsModel.importantTitle, detail: "Always first",
            isFixed: true, isEditable: false, alsoShowInImportant: false, problem: nil, removal: nil
        )
        let labelTitles = Dictionary(labels.map { ($0.id, $0.title) }, uniquingKeysWith: { first, _ in first })
        return [important] + splits.map { split in
            var isEditable = false
            var problem: String?
            let detail: String
            let removal: Removal
            switch split.source {
            case .category:
                let title = InboxSplitCatalog.categoryLibrary.first { $0.source == split.source }?.title ?? split.title
                detail = "Category: \(title)"
                removal = .immediate
            case .label(let id):
                detail = "Label: \(labelTitles[id] ?? split.title)"
                removal = .confirm(
                    title: "Remove \(split.title)?", message: "The label stays. You can add the split again from Add Split."
                )
            case .filter(let criteria):
                isEditable = true
                detail = "Filter: " + (criteria.count == 1
                    ? phrase(criteria[0], labelTitles: labelTitles)
                    : "\(criteria.count) conditions")
                let unreadable = criteria.contains {
                    ($0.field == .query && unreadableQueries.contains($0.value)) || isRemovedLabel($0, labelTitles: labelTitles)
                }
                if criteria.isEmpty || unreadable {
                    problem = unreadableFilter
                }
                removal = .confirm(title: "Remove \(split.title)?", message: "Its filter will be deleted.")
            }
            return InboxSettingsSplitRow(
                id: split.id, title: split.title, detail: detail, isFixed: false, isEditable: isEditable,
                alsoShowInImportant: split.alsoShowInImportant, problem: problem, removal: removal
            )
        }
    }

    private static func phrase(_ criterion: InboxSplitFilterCriterion, labelTitles: [String: String]) -> String {
        switch criterion.field {
        case .sender: "from \(criterion.value)"
        case .domain: "from anyone at \(criterion.value)"
        case .recipient: "to \(criterion.value)"
        case .subjectContains: "subject contains “\(criterion.value)”"
        case .label: labelTitles[criterion.value].map { "label \($0)" } ?? removedLabel
        case .query: "search “\(criterion.value)”"
        }
    }

    /// A Label condition whose label is gone: no mail carries it, so it matches nothing.
    private static func isRemovedLabel(_ criterion: InboxSplitFilterCriterion, labelTitles: [String: String]) -> Bool {
        criterion.field == .label && labelTitles[criterion.value] == nil
    }
}

/// The page's writes, each through `InboxSplitsModel` so it syncs at once.
@MainActor
enum InboxSettingsActions {
    static func remove(_ id: InboxSplitID, in model: InboxSplitsModel) throws {
        try model.delete(id)
    }

    /// `.onMove` over the splits (Important isn't among them): `destination` counts the rows
    /// before the move; `InboxSplitsModel.move` takes the index after it.
    static func move(splits: [InboxSplit], from source: IndexSet, to destination: Int, in model: InboxSplitsModel) throws {
        guard let index = source.first, splits.indices.contains(index) else { return }
        try model.move(splits[index].id, toIndex: destination > index ? destination - 1 : destination)
    }

    static func setAlsoShowInImportant(_ isOn: Bool, for split: InboxSplit, in model: InboxSplitsModel) throws {
        var split = split
        split.alsoShowInImportant = isOn
        split.updatedAt = max(model.currentDate, split.updatedAt.addingTimeInterval(0.001))
        try model.save(split)
    }
}

/// Settings › Inbox (spec §6.2), one page for the Mac and the iPhone: the conversation's actions
/// (the Mac edits its bar here; the iPhone opens Customize Actions, which has its swipes too), the
/// splits in order (each with its ⋯: Also in Important, Edit, Move, Remove), which mail alerts per
/// account, and the Alerts rows.
struct InboxSettingsPage: View {
    @ObservedObject var splits: InboxSplitsModel
    @StateObject private var library: SplitLibraryModel
    @State private var sheet: SplitLibraryRoute?
    @State private var failure: String?
    @State private var pendingRemoval: InboxSettingsSplitRow?

    init(splits: InboxSplitsModel, library: @autoclosure @escaping () -> SplitLibraryModel) {
        self.splits = splits
        _library = StateObject(wrappedValue: library())
    }

    var body: some View {
        SettingsPage(.inbox) {
            InboxActionsSection()
            if splits.isConnected {
                splitsSection
                if !splits.notificationPolicies.isEmpty {
                    notificationsSection
                }
            } else {
                FormSection(InboxSettingsCopy.splitsHeader, footer: InboxSettingsCopy.splitsUnavailable) {}
            }
            InboxAlertsSection()
        }
        .sheet(item: $sheet) { route in
            SplitLibrarySheet(library: library, route: route, close: { sheet = nil })
        }
        .inboxSplitRemovalConfirmation($pendingRemoval) { row in
            perform { try InboxSettingsActions.remove(row.id, in: splits) }
        }
        .alert("Splits", isPresented: Binding(get: { failure != nil }, set: { if !$0 { failure = nil } })) {
            Button("OK", role: .cancel) { failure = nil }
        } message: {
            Text(failure ?? "")
        }
    }

    private var splitsSection: some View {
        let rows = InboxSettingsSplitRow.rows(
            splits: splits.splits, labels: library.allLabels, unreadableQueries: splits.unreadableQueries
        )
        return FormSection(InboxSettingsCopy.splitsHeader) {
            if let important = rows.first {
                InboxSplitRowLabel(row: important)
                    .moveDisabled(true)
                    .accessibilityElement(children: .contain)
                    .accessibilityIdentifier("settings.inbox.split.\(important.id.rawValue)")
            }
            FormToggle(
                InboxSettingsSplitRow.all.title, subtitle: InboxSettingsSplitRow.all.detail,
                isOn: Binding(get: { splits.showsAllTab }, set: { splits.setShowsAllTab($0) }),
                identifier: "settings.inbox.split.all"
            )
            .moveDisabled(true)
            ForEach(Array(zip(rows.dropFirst(), splits.splits)), id: \.0.id) { row, split in
                splitRow(row, split: split)
            }
            .onMove { source, destination in
                perform { try InboxSettingsActions.move(splits: splits.splits, from: source, to: destination, in: splits) }
            }
            FormActionRow {
                FormButton(InboxSettingsCopy.addSplit, identifier: "settings.inbox.addSplit") { sheet = .library }
            }
            .moveDisabled(true)
        } footer: {
            Text(InboxSettingsSplitRow.footer)
        }
    }

    /// Which new mail alerts on this device, per account. Decided when the mail syncs (on the
    /// iPhone, when a Sync push arrives), from its split; never after AI.
    private var notificationsSection: some View {
        FormSection(InboxNotificationPolicyRow.header, footer: InboxNotificationPolicyRow.footer) {
            ForEach(splits.notificationPolicies) { row in
                FormPicker(
                    row.title, subtitle: row.subtitle,
                    selection: Binding(
                        get: { row.policy },
                        set: { policy in perform { try splits.setNotificationPolicy(policy, accountID: row.accountID) } }
                    ),
                    options: InboxNotificationPolicyRow.choices.map { FormPickerOption($0.policy, $0.title) },
                    identifier: "settings.inbox.notifications.\(row.accountID.rawValue)"
                )
            }
        }
    }

    /// A split: its name, where its mail comes from (and "Also in Important"), and its ⋯ for the
    /// rest: Also in Important, Edit Filter, the order (which the footer says matters), Remove.
    private func splitRow(_ row: InboxSettingsSplitRow, split: InboxSplit) -> some View {
        InboxSplitRowLabel(row: row) {
            FormMoreMenu(
                InboxSettingsCopy.optionsLabel(row.title), help: InboxSettingsCopy.optionsHelp(row.title),
                identifier: "settings.inbox.split.\(row.id.rawValue).options"
            ) {
                Toggle(InboxSettingsCopy.alsoShowInImportant, isOn: alsoShowBinding(split))
                    .accessibilityIdentifier("settings.inbox.split.\(row.id.rawValue).alsoImportant")
                if row.isEditable, let draft = library.draft(editing: split) {
                    Button(InboxSettingsCopy.editFilter) { sheet = .filter(draft) }
                        .accessibilityIdentifier("settings.inbox.split.\(row.id.rawValue).edit")
                }
                Divider()
                moveMenu(split)
                Divider()
                Button(InboxSettingsCopy.removeSplit, role: .destructive) { requestRemoval(row) }
                    .accessibilityIdentifier("settings.inbox.split.\(row.id.rawValue).remove")
            }
        }
        .contextMenu { moveMenu(split) }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("settings.inbox.split.\(row.id.rawValue)")
    }

    @ViewBuilder
    private func moveMenu(_ split: InboxSplit) -> some View {
        if let index = splits.splits.firstIndex(of: split) {
            // form-kit-lint: allow (menu items: the ⋯ menu's and the context menu's Move Up and Move Down)
            Button("Move Up") {
                perform { try splits.move(split.id, toIndex: index - 1) }
            }
            .disabled(index == 0)
            // form-kit-lint: allow (menu items, as above)
            Button("Move Down") {
                perform { try splits.move(split.id, toIndex: index + 1) }
            }
            .disabled(index == splits.splits.count - 1)
        }
    }

    private func alsoShowBinding(_ split: InboxSplit) -> Binding<Bool> {
        Binding(
            get: { split.alsoShowInImportant },
            set: { isOn in perform { try InboxSettingsActions.setAlsoShowInImportant(isOn, for: split, in: splits) } }
        )
    }

    private func requestRemoval(_ row: InboxSettingsSplitRow) {
        switch row.removal {
        case .immediate: perform { try InboxSettingsActions.remove(row.id, in: splits) }
        case .confirm: pendingRemoval = row
        case nil: break
        }
    }

    private func perform(_ write: () throws -> Void) {
        do {
            try write()
        } catch {
            failure = SplitLibraryModel.message(for: error)
        }
    }
}

/// Settings › Inbox's words, the same on both apps.
enum InboxSettingsCopy {
    static let splitsHeader = "Splits"
    static let splitsUnavailable = "Splits aren't available for this account yet."
    static let addSplit = "Add Split…"
    static let alsoShowInImportant = "Also Show in Important"
    static let editFilter = "Edit Filter…"
    static let removeSplit = "Remove Split"
    static let alertsHeader = "Alerts"
    static let notificationsRow = "Notifications"
    static let allowNotifications = "Allow Notifications"
    static let customizeFooter = "The conversation's bar and what swiping a row does, on this iPhone."

    static func optionsLabel(_ title: String) -> String { "\(title) Options" }
    static func optionsHelp(_ title: String) -> String { "Also in Important, Edit, Move or Remove \(title)" }

    #if os(macOS)
    static let openNotificationSettings = "Open System Settings"
    static let alertsFooter: String? = nil
    #else
    static let openNotificationSettings = "Open Settings"
    static let alertsFooter: String? =
        "Plainpost checks for new mail in the background when iOS allows it, so an alert can arrive a while after the message."
    #endif
}

/// The notification permission row's state, the same on both apps: the status, and the one
/// action it offers (ask, or open the system's settings once it's denied).
enum NotificationPermissionRowPresentation: Equatable {
    case allowed, notRequested, denied, unavailable

    init(_ status: LocalNotificationAuthorization?) {
        switch status {
        case .authorized?: self = .allowed
        case .notDetermined?: self = .notRequested
        case .denied?: self = .denied
        case .unavailable?, nil: self = .unavailable
        }
    }

    var statusKind: FormStatusKind {
        switch self {
        case .allowed: .ok
        case .notRequested, .unavailable: .note
        case .denied: .attention
        }
    }

    var statusText: String {
        switch self {
        case .allowed: "Allowed"
        case .notRequested: "Not requested yet"
        case .denied: "Off for Plainpost"
        case .unavailable: "Temporarily unavailable"
        }
    }

    enum Action: Equatable { case allow, openSettings }

    var action: Action? {
        switch self {
        case .notRequested: .allow
        case .denied: .openSettings
        case .allowed, .unavailable: nil
        }
    }
}

/// The conversation's actions: the Mac edits its header bar right here; the iPhone opens
/// Customize Actions (its bar and its swipes).
private struct InboxActionsSection: View {
    #if os(macOS)
    @ObservedObject private var actionLayout = MailActionLayoutStore.shared
    #endif

    var body: some View {
        #if os(macOS)
        ActionLayoutSection(
            title: CustomizeActionsCopy.barTitle, id: "bar", list: $actionLayout.layout.bar,
            limit: MailActionLayout.maxBar, footer: CustomizeActionsCopy.barFooter,
            reset: { actionLayout.reset() }, canReset: actionLayout.layout.bar != MailActionLayout.default.bar
        )
        #else
        if UIDevice.current.userInterfaceIdiom == .phone {
            FormSection(footer: InboxSettingsCopy.customizeFooter) {
                FormLink(CustomizeActionsCopy.title) { MobileCustomizeActionsScreen() }
                    .accessibilityIdentifier("settings.inbox.customize")
            }
        }
        #endif
    }
}

/// A split row's name, where its mail comes from (and "Also in Important"), any problem with it,
/// and its trailing control.
private struct InboxSplitRowLabel<Trailing: View>: View {
    let row: InboxSettingsSplitRow
    @ViewBuilder var trailing: Trailing

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
            FormRow(row.title, subtitle: row.subtitle) { trailing }
            if let problem = row.problem {
                FormStatus(.attention, problem)
            }
        }
    }
}

extension InboxSplitRowLabel where Trailing == EmptyView {
    init(row: InboxSettingsSplitRow) {
        self.init(row: row) { EmptyView() }
    }
}

private extension View {
    /// "Remove <name>?" for a split whose removal asks first.
    func inboxSplitRemovalConfirmation(
        _ pending: Binding<InboxSettingsSplitRow?>, remove: @escaping (InboxSettingsSplitRow) -> Void
    ) -> some View {
        let confirmation: (title: String, message: String)? = {
            if case .confirm(let title, let message) = pending.wrappedValue?.removal { return (title, message) }
            return nil
        }()
        return confirmationDialog(
            confirmation?.title ?? "",
            isPresented: Binding(get: { confirmation != nil }, set: { if !$0 { pending.wrappedValue = nil } }),
            titleVisibility: .visible,
            presenting: pending.wrappedValue
        ) { row in
            Button("Remove", role: .destructive) {
                pending.wrappedValue = nil
                remove(row)
            }
            .accessibilityIdentifier("settings.inbox.confirmRemove")
            Button("Cancel", role: .cancel) { pending.wrappedValue = nil }
        } message: { _ in
            Text(confirmation?.message ?? "")
        }
    }
}

/// Settings › Inbox › Alerts: the system permission, how alerts look and sound, and the
/// approval and sync-failure alerts. Which mail alerts is each account's policy above.
private struct InboxAlertsSection: View {
    @AppStorage(PlainpostNotificationPreference.newMailPreviewKey) private var newMailPreview = true
    @AppStorage(PlainpostNotificationPreference.notificationSoundsKey) private var sounds = true
    @AppStorage(PlainpostNotificationPreference.pendingSendApprovalsKey) private var approvals = true
    @AppStorage(PlainpostNotificationPreference.syncFailuresKey) private var syncFailures = true
    @Environment(\.notificationPermissionModel) private var permission

    var body: some View {
        FormSection(InboxSettingsCopy.alertsHeader, footer: InboxSettingsCopy.alertsFooter) {
            if let permission {
                NotificationPermissionRows(model: permission)
            } else {
                NotificationPermissionRowContent(presentation: .unavailable, allow: {})
            }
            FormToggle("Show preview", isOn: $newMailPreview, identifier: "settings.inbox.alerts.preview")
            FormToggle("Sounds", isOn: $sounds, identifier: "settings.inbox.alerts.sounds")
            FormToggle("Send approvals", isOn: $approvals, identifier: "settings.inbox.alerts.approvals")
            FormToggle("Sync failures", isOn: $syncFailures, identifier: "settings.inbox.alerts.syncFailures")
        }
    }
}

/// The permission row over the live model. Plainpost asks only when the user taps Allow; a
/// denied permission can only be changed in the system's settings.
private struct NotificationPermissionRows: View {
    @ObservedObject var model: NotificationPermissionModel

    var body: some View {
        NotificationPermissionRowContent(presentation: .init(model.status)) {
            Task { await model.enable() }
        }
    }
}

private struct NotificationPermissionRowContent: View {
    let presentation: NotificationPermissionRowPresentation
    let allow: () -> Void
    @Environment(\.openURL) private var openURL

    var body: some View {
        FormActionRow {
            FormRow(InboxSettingsCopy.notificationsRow) {
                FormStatus(presentation.statusKind, presentation.statusText)
            }
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("settings.inbox.alerts.permission")
        } secondary: {
            EmptyView()
        } primary: {
            switch presentation.action {
            case .allow?:
                FormButton(InboxSettingsCopy.allowNotifications, role: .primary, action: allow)
            case .openSettings?:
                FormButton(InboxSettingsCopy.openNotificationSettings) {
                    if let url = Self.settingsURL { openURL(url) }
                }
            case nil:
                EmptyView()
            }
        }
    }

    private static var settingsURL: URL? {
        #if os(macOS)
        URL(string: "x-apple.systempreferences:com.apple.Notifications-Settings.extension")
        #else
        URL(string: UIApplication.openNotificationSettingsURLString)
        #endif
    }
}
