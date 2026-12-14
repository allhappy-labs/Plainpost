#if os(iOS)
import Combine
import PlainpostCore
import SwiftUI

/// The drawer, a sheet from the top bar: the account switcher; the mailboxes; Auto Labels; each
/// account's folders; then Agent Approvals, Settings and Activity while work runs.
struct MobileDrawer: View {
    let session: MailSession
    @ObservedObject var environment: MobileMailEnvironment
    @Binding var scope: MailAccountScope
    let offersScopeChoice: Bool
    let open: (MobileDrawerTarget) -> Void
    let close: () -> Void
    @ObservedObject private var inboxSnapshot: InboxViewModelSnapshotStore
    @ObservedObject private var approvalQueue: ApprovalQueueViewModel
    @ObservedObject private var heldChanges: HeldChangesModel
    @ObservedObject private var directory: MailboxDirectoryModel
    @ObservedObject private var activity: MailActivityCoordinator
    @ObservedObject private var aiProviderSettings: AIProviderSettingsViewModel
    @ObservedObject private var starredCount: StarredCountModel
    @ObservedObject private var refreshBus: MailboxRefreshBus
    @AppStorage(CollapsedMailboxAccounts.storageKey) private var collapsedAccounts = CollapsedMailboxAccounts()
    /// Drafts saved on this iPhone, and those whose Send didn't go out. An account's folder list
    /// may have no Drafts folder (a Sync Node account whose mirror lists none), so the drawer is
    /// where they can always be found.
    @State private var savedDraftCount = 0
    @State private var notSentCount = 0
    /// Bumped when Scheduled's or Reminders' counts change; those models are optional.
    @State private var countsRevision = 0
    @Environment(\.dynamicTypeSize) private var dynamicTypeSize

    init(
        session: MailSession,
        environment: MobileMailEnvironment,
        scope: Binding<MailAccountScope>,
        offersScopeChoice: Bool,
        open: @escaping (MobileDrawerTarget) -> Void,
        close: @escaping () -> Void
    ) {
        self.session = session
        self.environment = environment
        _scope = scope
        self.offersScopeChoice = offersScopeChoice
        self.open = open
        self.close = close
        _inboxSnapshot = ObservedObject(wrappedValue: session.inboxSnapshot)
        _approvalQueue = ObservedObject(wrappedValue: session.approvalQueue)
        _heldChanges = ObservedObject(wrappedValue: session.heldChanges)
        _directory = ObservedObject(wrappedValue: session.directory)
        _activity = ObservedObject(wrappedValue: session.activity)
        _aiProviderSettings = ObservedObject(wrappedValue: session.aiProviderSettings)
        _starredCount = ObservedObject(wrappedValue: session.starredCount)
        _refreshBus = ObservedObject(wrappedValue: session.refreshBus)
    }

    /// Unread conversations across the scope's inboxes, from the directory (the badge's and the
    /// All tab's number); until it has loaded, the loaded inbox's.
    private var inboxUnread: Int {
        guard !directory.sections.isEmpty else { return inboxSnapshot.model.classicRows.filter(\.isUnread).count }
        if let id = scope.accountID {
            return directory.sections.first { $0.id == id }?.folders.filter { $0.role == .inbox }.reduce(0) { $0 + $1.unread } ?? 0
        }
        return directory.inboxUnreadCount
    }

    private var model: MobileDrawerModel {
        _ = countsRevision
        let scheduled = session.scheduledMail
        let snoozed = session.snoozedMail
        return MobileDrawerModel(.init(
            scope: scope,
            accounts: directory.sections,
            showsSmartInbox: aiProviderSettings.smartInboxEnabled,
            inboxUnread: inboxUnread,
            starredCount: starredCount.count ?? 0,
            savedDraftCount: savedDraftCount,
            notSentCount: notSentCount,
            reminderCount: inScope(snoozed?.rows ?? [], \.accountID)
                + inScope((scheduled?.followUps ?? []).filter(\.isDue), \.accountID),
            showsScheduled: scheduled?.showsScheduled ?? false,
            scheduledCount: inScope(scheduled?.scheduled ?? [], \.accountID),
            approvalCount: approvalQueue.pendingItemCount + heldChanges.pendingCount,
            labels: AIProviderSelection.isOff(UserDefaultsAIProviderPreferenceStore()) ? [] : session.splits.labels()
        ))
    }

    var body: some View {
        let model = model
        List {
            if offersScopeChoice {
                Section {
                    scopeRow(.all, title: "All accounts", id: "all")
                    ForEach(directory.sections) { section in
                        scopeRow(.account(section.id), title: title(for: section), id: section.id.rawValue)
                    }
                }
            }
            Section {
                ForEach(model.mailboxes) { row($0) }
            }
            if !model.autoLabels.isEmpty {
                Section("Auto Labels ✦") {
                    ForEach(model.autoLabels) { row($0) }
                }
            }
            ForEach(model.folders) { folders in
                Section { accountFolders(folders) }
            }
            Section {
                ForEach(model.footer) { row($0) }
            }
            // Last and unpinned: it scrolls with the list and shows only while work runs.
            if !activity.activities.isEmpty {
                Section("Activity") {
                    ForEach(activity.activities) { item in
                        HStack(spacing: PlainpostTokens.Spacing.m) {
                            if item.kind == .syncFailure {
                                Image(systemName: "exclamationmark.triangle.fill").foregroundStyle(PlainpostTokens.Palette.statusWarning)
                            } else if let fraction = item.fraction {
                                ProgressView(value: fraction).frame(width: 36)
                            } else {
                                ProgressView()
                            }
                            if item.retry {
                                // Retry beside the line while both fit whole; else under it, the
                                // line wrapping in full rather than cut short.
                                ValueActionRow(spacing: 8) {
                                    Text(item.line)
                                } action: {
                                    Button("Retry") { Task { await session.retry(item, environment: environment) } }
                                        .frame(minHeight: 44)
                                        .accessibilityIdentifier(item.retryAccessibilityIdentifier(in: activity.activities))
                                }
                            } else {
                                // One line, as in the spec; at accessibility sizes it wraps in full.
                                Text(item.line)
                                    .lineLimit(dynamicTypeSize.isAccessibilitySize ? nil : 1)
                                Spacer(minLength: 8)
                            }
                        }
                        .frame(minHeight: 44)
                        .accessibilityElement(children: .contain)
                        .accessibilityIdentifier("mailboxes.activity.\(item.id)")
                    }
                }
            }
        }
        .listStyle(.insetGrouped)
        .accessibilityIdentifier("mail.drawer.list")
        .listSectionSpacing(.compact)
        .contentMargins(.top, 10, for: .scrollContent)
        .foregroundStyle(.primary)
        .onAppear { directory.setVisible(true) }
        .onDisappear { directory.setVisible(false) }
        .task {
            countSavedDrafts()
            await session.scheduledMail?.reload()
            // A failed scheduled send is known once its jobs are read.
            countSavedDrafts()
        }
        .task { await session.snoozedMail?.reload() }
        .task(id: StarredCountKey(revision: refreshBus.revision, scope: scope)) {
            let account = scope.accountID
            await starredCount.reload { try await session.loadStarredCount(account) }
        }
        .onChange(of: scope) { _, _ in countSavedDrafts() }
        .onReceive(session.compose.$isPresented) { _ in countSavedDrafts() }
        .onReceive(session.refreshBus.$revision) { _ in countSavedDrafts() }
        .onReceive(session.draftSendChanges) { countSavedDrafts() }
        .onReceive(Self.changes(of: session.scheduledMail)) { _ in bumpCounts() }
        .onReceive(Self.changes(of: session.snoozedMail)) { _ in bumpCounts() }
        .navigationTitle("Mailboxes")
        .navigationBarTitleDisplayMode(.inline)
        .safeAreaInset(edge: .top, spacing: 0) { environment.banner }
        .toolbar {
            ToolbarItem(placement: .topBarTrailing) {
                Button("Close", systemImage: "xmark", action: close)
                    .accessibilityIdentifier("mail.drawer.close")
            }
        }
    }

    /// How many of `rows` the account scope covers.
    private func inScope<Row>(_ rows: [Row], _ account: KeyPath<Row, AccountID>) -> Int {
        guard let id = scope.accountID else { return rows.count }
        return rows.filter { $0[keyPath: account] == id }.count
    }

    private static func changes<Model: ObservableObject>(of model: Model?) -> AnyPublisher<Void, Never> {
        guard let model else { return Empty().eraseToAnyPublisher() }
        return model.objectWillChange.map { _ in () }.eraseToAnyPublisher()
    }

    /// A model says it will change before it has; the count is read on the next turn.
    private func bumpCounts() {
        DispatchQueue.main.async { countsRevision &+= 1 }
    }

    private func countSavedDrafts() {
        let counts = session.savedDraftCounts(in: scope)
        savedDraftCount = counts.saved
        notSentCount = counts.notSent
    }

    /// Each account is titled with its address; until the account list has it, with the
    /// directory's title (display name, else address).
    private func title(for section: MailboxAccountSection) -> String {
        session.accountSetup.accounts.first { $0.id == section.id }?.email.rawValue ?? section.title
    }

    private func scopeRow(_ value: MailAccountScope, title: String, id: String) -> some View {
        Button {
            scope = value
        } label: {
            // An address is cut in its middle, never hyphenated across lines at large text.
            PlainpostRow(icon: nil, title: title, style: .list) {
                PlainpostRowCheckmark(isOn: scope == value)
            }
        }
        .accessibilityAddTraits(scope == value ? .isSelected : [])
        .accessibilityIdentifier("mail.drawer.scope.\(id)")
    }

    private func row(_ row: MobileDrawerRow) -> some View {
        Button { open(row.target) } label: {
            MailDrawerRowLabel(title: row.title, systemImage: row.systemImage, count: row.count, isAlert: row.isAlert)
        }
        .accessibilityIdentifier(row.accessibilityIdentifier)
    }

    @ViewBuilder
    private func accountFolders(_ folders: MobileDrawerFolders) -> some View {
        let section = directory.sections.first { $0.id == folders.id }
        if let section, folders.title != nil || section.status.message != nil {
            // The account's title is the section's first row, so a collapsed account is a card
            // like the mailboxes above rather than bare text on the background.
            Button {
                collapsedAccounts.toggle(section.id)
            } label: {
                HStack {
                    VStack(alignment: .leading, spacing: 2) {
                        // The account's address, whole: it wraps rather than losing its middle.
                        Text(identifier: title(for: section)).font(.headline).foregroundStyle(Color.primary)
                            .identifierWrapping()
                        if let status = section.status.message {
                            Label(status, systemImage: "exclamationmark.triangle.fill")
                                .font(.footnote)
                                .foregroundStyle(.secondary)
                                .accessibilityIdentifier("mailboxes.account-status.\(section.id.rawValue)")
                        }
                    }
                    Spacer()
                    Image(systemName: collapsedAccounts.contains(section.id) ? "chevron.forward" : "chevron.down")
                        .font(.footnote.weight(.semibold))
                        .foregroundStyle(.tint)
                }
                .contentShape(Rectangle())
            }
            // Plain, so the title keeps the primary color and only the chevron is tinted.
            .buttonStyle(.plain)
            // VoiceOver keeps the directory's title (display name, else address): the
            // accessibility audit rejects a bare address as a label. Voice Control also
            // accepts the address shown on screen.
            .accessibilityLabel(section.title)
            .accessibilityInputLabels([section.title, title(for: section)])
            .accessibilityValue(
                ([collapsedAccounts.contains(section.id) ? "Collapsed" : "Expanded"] + [section.status.message].compactMap { $0 })
                    .joined(separator: ", ")
            )
            .accessibilityAddTraits(.isHeader)
            .accessibilityIdentifier("mailboxes.account.\(section.id.rawValue)")
        }
        // An account that can't sync says so; this row opens what fixes it.
        if let section, let link = section.settingsLink {
            Button { open(.route(.settingsDestination(link.destination))) } label: {
                MailDrawerRowLabel(title: link.title, systemImage: link.systemImage)
            }
            .accessibilityIdentifier("mailboxes.account-settings.\(section.id.rawValue)")
        }
        if folders.title == nil || !collapsedAccounts.contains(folders.id) {
            ForEach(folders.rows) { row in
                Button { open(row.target) } label: {
                    MailDrawerRowLabel(title: row.title, systemImage: row.systemImage, count: row.count, isAlert: row.isAlert)
                }
                .accessibilityIdentifier(row.accessibilityIdentifier)
            }
        }
    }
}

private struct StarredCountKey: Equatable {
    let revision: Int
    let scope: MailAccountScope
}

/// A drawer row in the iPhone's list: the shared row (`PlainpostRow(.list)`): the accent glyph,
/// the title and its unread count. The whole list row is the target; the list keeps it at
/// least 44 pt tall.
private struct MailDrawerRowLabel: View {
    let title: String
    let systemImage: String
    var count: Int?
    var isAlert = false

    var body: some View {
        let tone: PlainpostRowTone = isAlert ? .alert : .standard
        PlainpostRow(icon: .symbol(systemImage), title: title, style: .list, tone: tone) {
            PlainpostRowCount(count: count, style: .list, tone: tone)
        }
        .accessibilityElement(children: .combine)
    }
}
#endif
