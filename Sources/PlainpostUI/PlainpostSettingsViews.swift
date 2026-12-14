import PlainpostAccountRuntime
import SwiftUI
import PlainpostAI
import PlainpostAccounts
import PlainpostCore
import PlainpostDB
import PlainpostOperations

private struct PlainpostDownloadCompleteHistoryKey: EnvironmentKey {
    static let defaultValue: (@MainActor (AccountID) -> Void)? = nil
}

private struct PlainpostHistoryDownloadStatusKey: EnvironmentKey {
    static let defaultValue: String? = nil
}

private struct PlainpostHistoryDownloadAccountIDKey: EnvironmentKey {
    static let defaultValue: AccountID? = nil
}

public extension EnvironmentValues {
    /// Downloads one account's complete history.
    var plainpostDownloadCompleteHistory: (@MainActor (AccountID) -> Void)? {
        get { self[PlainpostDownloadCompleteHistoryKey.self] }
        set { self[PlainpostDownloadCompleteHistoryKey.self] = newValue }
    }

    var plainpostHistoryDownloadStatus: String? {
        get { self[PlainpostHistoryDownloadStatusKey.self] }
        set { self[PlainpostHistoryDownloadStatusKey.self] = newValue }
    }

    /// The account `plainpostHistoryDownloadStatus` reports on: the one whose history download
    /// the host last started.
    var plainpostHistoryDownloadAccountID: AccountID? {
        get { self[PlainpostHistoryDownloadAccountIDKey.self] }
        set { self[PlainpostHistoryDownloadAccountIDKey.self] = newValue }
    }
}

#if os(macOS)
import AppKit
#endif

#if os(iOS)
import UIKit

private let localDeviceName = "device"
private let localKeychainDescription = "this device's Keychain"
#else
private let localDeviceName = "Mac"
private let localKeychainDescription = "\(OnboardingCopy.thisDevice)'s Keychain"
#endif

enum PlainpostAIGenerationPolicy {
    static func isAvailable(
        isIOS: Bool,
        foundationAvailability: FoundationModelsAvailability
    ) -> Bool {
        !isIOS || foundationAvailability != .requiresNewerOS
    }

    static var current: Bool {
        #if os(iOS)
        isAvailable(isIOS: true, foundationAvailability: .current())
        #else
        true
        #endif
    }

    /// Whether AI work may run at all: the system allows it and the user hasn't turned AI off.
    /// Gates the Smart Inbox AI pass (and the labels it assigns) wherever it starts.
    static func allowsRuns(
        preferences: any AIProviderPreferenceStore = UserDefaultsAIProviderPreferenceStore()
    ) -> Bool {
        current && !AIProviderSelection.isOff(preferences)
    }
}

public struct SettingsWorkspace: View {
    @Environment(\.plainpostSettingsHost) private var settingsHost
    @Binding var selection: PlainpostSettingsDestination?
    /// Add Account was chosen only because no accounts had loaded yet; the first account
    /// replaces it once one arrives.
    @State private var showsAddAccountByDefault = false
    @ObservedObject var accountSetup: AccountSetupViewModel
    let deviceAccount: DeviceAccountModel?
    let nodeSettings: SyncNodeSettingsViewModel?
    @ObservedObject var aiProviderSettings: AIProviderSettingsViewModel
    @ObservedObject var translationSettings: TranslationLanguageSettingsViewModel
    let aiIndexStatus: AIIndexStatusModel
    @ObservedObject var auditLog: AuditLogViewModel
    @ObservedObject var mailRules: MailRulesViewModel
    @ObservedObject var mailLabels: MailLabelsViewModel
    @ObservedObject var mailTemplates: SnippetsViewModel
    @ObservedObject var maintenance: MailMaintenanceViewModel
    /// The Inbox's splits, for Settings › Inbox; nil where there are none (previews).
    let inboxSplits: InboxSplitsModel?

    public init(
        selection: Binding<PlainpostSettingsDestination?>,
        accountSetup: AccountSetupViewModel,
        deviceAccount: DeviceAccountModel? = nil,
        nodeSettings: SyncNodeSettingsViewModel? = nil,
        aiProviderSettings: AIProviderSettingsViewModel,
        translationSettings: TranslationLanguageSettingsViewModel? = nil,
        aiIndexStatus: AIIndexStatusModel,
        auditLog: AuditLogViewModel,
        mailRules: MailRulesViewModel,
        mailLabels: MailLabelsViewModel,
        mailTemplates: SnippetsViewModel = .preview(),
        maintenance: MailMaintenanceViewModel,
        inboxSplits: InboxSplitsModel? = nil
    ) {
        self._selection = selection
        self.accountSetup = accountSetup
        self.deviceAccount = deviceAccount
        self.nodeSettings = nodeSettings
        self.aiProviderSettings = aiProviderSettings
        self.translationSettings = translationSettings
            ?? TranslationLanguageSettingsViewModel(
                options: [
                    TranslationLanguageOption(
                        id: TranslationLanguageCatalog.defaultLanguageID,
                        localizedName: "English"
                    ),
                ]
            )
        self.aiIndexStatus = aiIndexStatus
        self.auditLog = auditLog
        self.mailRules = mailRules
        self.mailLabels = mailLabels
        self.mailTemplates = mailTemplates
        self.maintenance = maintenance
        self.inboxSplits = inboxSplits
    }

    private var accountRows: [SettingsAccountRow] {
        SettingsAccountRow.rows(accountSetup: accountSetup, host: settingsHost)
    }

    /// The sidebar: room for its longest label (about 170 pt) and the glyph, no more (r10: 220).
    static let sidebarWidth: CGFloat = 220
    #if os(macOS)
    /// The Mac settings window's width, fixed: the sidebar beside the pages' 640 pt column and
    /// its margins, with no empty band right of the column (it was 1120 pt wide, ~200 pt spare).
    public static var windowWidth: CGFloat { SettingsGroupMetrics.windowWidth }
    #endif

    public var body: some View {
        let rows = accountRows
        let destination = selection ?? SettingsAccountRow.reconciledDestination(current: nil, rows: rows)
        HStack(spacing: 0) {
            SettingsRootList(selection: $selection, accountRows: rows, navigation: .selection)
                .frame(width: Self.sidebarWidth)
                // The side layers' one neutral surface, not the window material, which took
                // the desktop's warmth.
                .background(PlainpostTokens.Palette.raisedSurface)

            // Raised meets the page: the pane hairline.
            Rectangle()
                .fill(PlainpostTokens.Palette.hairline)
                .frame(width: 1)

            // Account pages push Folders and Server Settings.
            NavigationStack {
                SettingsDetailWorkspace(
                    destination: destination,
                    accountSetup: accountSetup,
                    deviceAccount: deviceAccount,
                    nodeSettings: nodeSettings,
                    aiProviderSettings: aiProviderSettings,
                    translationSettings: translationSettings,
                    aiIndexStatus: aiIndexStatus,
                    auditLog: auditLog,
                    mailRules: mailRules,
                    mailLabels: mailLabels,
                    mailTemplates: mailTemplates,
                    maintenance: maintenance,
                    selection: $selection,
                    inboxSplits: inboxSplits
                )
                .settingsPageChrome()
            }
            #if os(macOS)
            // The forms draw no background of their own: the page is one canvas edge to edge,
            // not a column of the form's grey inside a wider one.
            .scrollContentBackground(.hidden)
            #endif
            // A new page starts a new stack, so a pushed Folders page doesn't outlive its account.
            .id(destination)
            // The page fills the pane; its form keeps a 640 pt column 32 pt from the sidebar,
            // left-aligned as System Settings' (r10: centred, it floated ~180 pt off the sidebar).
            .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .leading)
            // White cards on the grey settings canvas.
            .background(PlainpostTokens.Palette.settingsCanvas)
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .leading)
        .onChange(of: rows.map(\.destination), initial: true) { _, _ in
            reconcileSelection(rows: rows)
        }
        .onChange(of: selection) { _, newSelection in
            if newSelection != .section(.accounts) { showsAddAccountByDefault = false }
        }
    }

    private func reconcileSelection(rows: [SettingsAccountRow]) {
        if selection == nil, rows.isEmpty { showsAddAccountByDefault = true }
        let reconciled = SettingsAccountRow.reconciledDestination(
            current: selection,
            rows: rows,
            promotingAddAccount: showsAddAccountByDefault
        )
        if reconciled != selection { selection = reconciled }
    }
}

struct SettingsDetailWorkspace: View {
    @Environment(\.plainpostCalendarAuthority) private var calendarAuthority
    let destination: PlainpostSettingsDestination
    @ObservedObject var accountSetup: AccountSetupViewModel
    let deviceAccount: DeviceAccountModel?
    let nodeSettings: SyncNodeSettingsViewModel?
    @ObservedObject var aiProviderSettings: AIProviderSettingsViewModel
    @ObservedObject var translationSettings: TranslationLanguageSettingsViewModel
    let aiIndexStatus: AIIndexStatusModel
    @ObservedObject var auditLog: AuditLogViewModel
    @ObservedObject var mailRules: MailRulesViewModel
    @ObservedObject var mailLabels: MailLabelsViewModel
    @ObservedObject var mailTemplates: SnippetsViewModel
    @ObservedObject var maintenance: MailMaintenanceViewModel
    /// The host's settings selection, so a finished Add Account can open the new account.
    /// Nil where pages are pushed (iPhone).
    var selection: Binding<PlainpostSettingsDestination?>? = nil
    /// The Inbox's splits, for Settings › Inbox.
    var inboxSplits: InboxSplitsModel? = nil
    @Environment(\.plainpostSettingsHost) private var settingsHost

    var body: some View {
        Group {
            switch destination {
            case .section(let section):
                sectionDetail(section)
            case .account(let accountID):
                AccountSettingsPage(accountID: accountID, viewModel: accountSetup)
            case .nodeAccount(let id):
                if let account = settingsHost.nodeMailAccounts.first(where: { $0.logicalMailboxID == id }) {
                    NodeAccountSettingsPage(account: account)
                } else {
                    EmptyState("Account unavailable", systemImage: "exclamationmark.triangle", tint: PlainpostTokens.Palette.statusWarning)
                }
            }
        }
        .background(PlainpostTokens.Palette.settingsCanvas)
        .id(destination)
    }

    @ViewBuilder
    private func sectionDetail(_ selectedSection: PlainpostSettingsSection) -> some View {
        switch selectedSection {
        case .accounts:
            AddAccountSettingsPage(accountSetup: accountSetup, selection: selection)
        case .syncNode:
            SyncNodeSettingsPage(nodeSettings: nodeSettings)
        case .inbox:
            let splits = inboxSplits ?? InboxSplitsModel()
            InboxSettingsPage(splits: splits, library: SplitLibraryModel(splits: splits))
        case .ai:
            SmartInboxSettingsPage(
                settings: aiProviderSettings,
                translation: translationSettings,
                maintenance: maintenance
            )
        case .rulesLabels:
            RulesLabelsSettingsPage(rules: mailRules, labels: mailLabels)
        case .signatures:
            if let signatures = settingsHost.signatures {
                SignaturesSettingsPage(model: signatures)
            }
        case .snippets:
            SnippetsSettingsPage(model: mailTemplates)
        case .privacy:
            PrivacySettingsPage()
        case .advanced:
            AdvancedSettingsPage(
                auditLog: auditLog,
                maintenance: maintenance,
                accountSetup: accountSetup,
                aiIndexStatus: aiIndexStatus
            )
        case .general:
            GeneralSettingsPage()
        case .calendars:
            calendarsDetail
        }
    }

    /// The Calendars page draws its own settings form; without a calendar it explains why.
    @ViewBuilder
    private var calendarsDetail: some View {
        if let deviceAccount {
            CalendarSettingsDetail(
                override: calendarAuthority, deviceAccount: deviceAccount, accountNames: calendarAccountNames,
                googleConsent: .accountSetup(accountSetup))
        } else if let calendarAuthority {
            CalendarSettingsView(service: calendarAuthority, accountNames: calendarAccountNames, googleConsent: .accountSetup(accountSetup))
                .id(calendarAuthority.accountID)
        } else {
            CalendarSettingsDetail.unavailablePage(retry: nil)
        }
    }

    /// The mail accounts' addresses, for each Direct account's calendar section.
    private var calendarAccountNames: [String: String] {
        Dictionary(accountSetup.accounts.map { ($0.id.rawValue, $0.email.rawValue) }, uniquingKeysWith: { first, _ in first })
    }
}

/// Settings › Calendars over this device's account: it follows the calendar as it comes up. The
/// iPhone builds its calendar on first need, so a cold page starts it.
struct CalendarSettingsDetail: View {
    let override: (any AccountCalendar)?
    @ObservedObject var deviceAccount: DeviceAccountModel
    var accountNames: [String: String] = [:]
    var googleConsent: CalendarGoogleConsent?

    static func unavailablePage(retry: (() -> Void)?) -> some View {
        SettingsPage(.calendars) {
            FormSection(footer: unavailableFooter()) {
                FormActionRow {
                    FormStatus(.note, unavailableTitle)
                        .accessibilityIdentifier("settings.calendars.unavailable")
                } secondary: {
                    EmptyView()
                } primary: {
                    if let retry {
                        FormButton("Try Again", identifier: "settings.calendars.retry", action: retry)
                    }
                }
            }
        }
    }

    static let unavailableTitle = "Calendar unavailable"

    static func unavailableFooter(_ wording: NodeWording = .current) -> String {
        wording.isHosted
            ? "Add a mail account or turn on Plainpost Sync to set up calendars."
            : "Add a mail account or connect your server to set up calendars."
    }

    var body: some View {
        Group {
            // Only wire a real mailbox-discovery retry when the authority comes from the device's
            // account; a design-preview or test override has no account to re-read mailboxes from.
            if let authority = override ?? deviceAccount.calendarAuthority {
                CalendarSettingsView(
                    service: authority,
                    // Non-destructive: re-reads the Node's mailbox assignments without invalidating
                    // or recreating the authority, which the week and thread invitations may be using.
                    refreshSendingMailboxes: override == nil ? { [weak deviceAccount] in
                        await deviceAccount?.refreshCalendarSendingMailboxes() ?? []
                    } : nil,
                    accountNames: accountNames, googleConsent: googleConsent
                ).id(ObjectIdentifier(authority))
            } else {
                Self.unavailablePage { Task { await deviceAccount.prepareCalendarAuthority() } }
            }
        }
        .task { await deviceAccount.prepareCalendarAuthority() }
    }
}

struct SettingsPageHeader: View {
    let title: String
    let detail: String
    let systemImage: String
    var tint: Color = PlainpostTokens.Palette.accent

    var body: some View {
        SystemSettingsHero(
            title: title,
            detail: detail,
            systemImage: systemImage,
            tint: tint
        )
    }
}

/// The on-device AI index's state, what it does, and how it's kept: a kit form on both apps.
struct AIIndexStatusWorkspace: View {
    let status: AIIndexStatusModel

    var body: some View {
        PlainpostForm(layout: .page) {
            FormSection("On-device index", footer: status.needsAttention
                ? "Rebuild the index before relying on semantic search results."
                : "The index is ready and current for the local mailbox cache.") {
                FormRow("State") {
                    FormStatus(status.needsAttention ? .attention : .ok, status.title)
                }
                FormValueRow("Messages", value: status.detail)
                FormValueRow("Provider", value: "Local search index")
                FormValueRow("Storage", value: "On this \(localDeviceName)")
            }
            FormSection("Capabilities") {
                FormRow("Semantic mail search", icon: "magnifyingglass")
                FormRow("Local message embeddings", icon: "cpu")
                FormRow("Automatic freshness tracking", icon: "clock.arrow.circlepath")
            }
            FormSection("Privacy and maintenance") {
                FormValueRow("Local-only embeddings", value: "Enabled")
                FormValueRow("Remote provider isolation", value: "Enabled")
                FormValueRow("Freshness", value: status.needsAttention ? "Needs attention" : "Current")
            }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
        .navigationTitle("AI Index Status")
        .background(PlainpostTokens.Palette.settingsCanvas)
    }
}

/// The account page's first section when the account must sign in again (`AccountReauthorizationPresentation`):
/// the state as a warning status with the step that fixes it (Mac: the trailing glass button; iPhone: the accent
/// row under it), and what it means in the footer.
struct AccountReauthorizationSection: View {
    @ObservedObject var viewModel: AccountSetupViewModel
    let perform: (AccountSignInPresentation.Action) -> Void

    var body: some View {
        let presentation = viewModel.selectedAccountReauthorization
        FormSection(footer: presentation.message) {
            FormActionRow {
                FormStatus(.attention, presentation.title)
                    .accessibilityIdentifier("settings.account.reauthorization")
            } secondary: {
                EmptyView()
            } primary: {
                if let action = presentation.action {
                    FormButton(action.title, role: .primary, isWorking: action.isWorking, identifier: action.identifier) {
                        perform(action.action)
                    }
                    .disabled(viewModel.reauthorizingAccountID != nil)
                }
            }
        }
    }
}

/// The Change Password sheet's fields: one app password for Gmail and iCloud, else the incoming and outgoing
/// passwords. Accounts signed in with Google or Microsoft have no password here; their Sign-in row
/// (`AccountSignInRow`) offers what they can do.
struct CredentialReplacementSection: View {
    @ObservedObject var viewModel: AccountSetupViewModel

    var body: some View {
        FormSection("Credentials") {
            if viewModel.usesSharedAppPassword {
                // One app password covers incoming and outgoing mail.
                let label = viewModel.isSelectedAccountGmail ? "Google App Password" : "App-specific password"
                FormTextField(label, text: $viewModel.imapPassword, prompt: label, kind: .password,
                              identifier: "credential-replacement-incoming")
            } else {
                FormTextField("Incoming mail password", text: $viewModel.imapPassword, prompt: "New password",
                              kind: .password, identifier: "credential-replacement-incoming")
                FormTextField("Outgoing mail password", text: $viewModel.smtpPassword, prompt: "New password",
                              kind: .password, identifier: "credential-replacement-outgoing")
            }
            // The sheet only ever shows a problem; a saved password closes it and the account
            // page confirms.
            if viewModel.credentialSettingsMessageKind != .success,
               let message = viewModel.credentialSettingsMessage {
                FormStatus(FormStatusKind(viewModel.credentialSettingsMessageKind), message)
                    .accessibilityIdentifier("credential-replacement-status")
            }
        }
        .disabled(viewModel.isSavingAccountCredentials)
    }
}

/// The Change Password sheet (both apps), a kit sheet (`FormSheet`): the new password(s), Cancel,
/// and Update Password, which shows its progress in place and closes the sheet once the password
/// is saved.
struct CredentialReplacementSheet: View {
    @ObservedObject var viewModel: AccountSetupViewModel
    let close: () -> Void

    var body: some View {
        FormSheet(
            "Change Password",
            cancel: .cancel(isEnabled: !viewModel.isSavingAccountCredentials, action: close),
            confirm: update,
            macWidth: 520, macHeight: viewModel.usesSharedAppPassword ? 260 : 300
        ) {
            CredentialReplacementSection(viewModel: viewModel)
        }
        .interactiveDismissDisabled(viewModel.isSavingAccountCredentials)
    }

    /// Update Password: "Updating…" with a spinner while it saves.
    var update: FormSheetAction {
        FormSheetAction(
            updateTitle, isEnabled: !viewModel.isCredentialSaveDisabled, isWorking: viewModel.isSavingAccountCredentials,
            identifier: "credential-replacement-update"
        ) {
            Task { if await viewModel.saveAccountPasswords() { close() } }
        }
    }

    private var updateTitle: String {
        if viewModel.isSavingAccountCredentials { return "Updating…" }
        return viewModel.usesSharedAppPassword ? "Update Password" : "Update Passwords"
    }
}

enum AccountDeletionConfirmation {
    static func title(email: String) -> String {
        "Delete \(email) from Plainpost?"
    }

    static func message(email: String) -> String {
        "This permanently removes \(email), its credentials, cached mail, attachments, drafts, queued work, and account rules from Plainpost. Mail on your provider is not deleted."
    }
}

/// The account page's last section, on both apps: Remove Account… (red, a kit destructive
/// action) in a group of its own, with the outcome of the last removal beside it.
struct AccountDeletionDangerSection: View {
    @ObservedObject var viewModel: AccountSetupViewModel
    let requestConfirmation: () -> Void

    var body: some View {
        FormSection {
            FormActionRow {
                if let message = viewModel.accountDeletionMessage {
                    FormStatus(FormStatusKind(viewModel.accountDeletionMessageKind), message)
                        .accessibilityIdentifier("account-deletion-status")
                }
            } secondary: {
                EmptyView()
            } primary: {
                FormButton("Remove Account…", role: .destructive, identifier: "account-deletion-open-confirmation",
                           action: requestConfirmation)
                    .disabled(viewModel.isDeletingAccount)
            }
        }
    }
}

struct AccountDeletionConfirmationActions: View {
    @ObservedObject var viewModel: AccountSetupViewModel

    var body: some View {
        // form-kit-lint: allow (the confirmation dialog's buttons)
        Button("Cancel", role: .cancel) {}
            .accessibilityLabel("Cancel account deletion")
            .accessibilityIdentifier("account-deletion-cancel")

        // form-kit-lint: allow (the confirmation dialog's buttons)
        Button("Delete from Plainpost", role: .destructive) {
            deleteAccount()
        }
        .disabled(viewModel.isDeletingAccount)
        .accessibilityLabel(
            Text(verbatim: "Delete \(viewModel.account?.email.rawValue ?? viewModel.email) from Plainpost")
        )
        .accessibilityIdentifier("account-deletion-confirm")
    }

    func deleteAccount() {
        Task { await viewModel.deleteSelectedAccount() }
    }
}

public struct AccountSetupWorkspace: View {
    @ObservedObject var viewModel: AccountSetupViewModel
    /// Mac: "Done" after an add (Settings opens the new account's page).
    private let onDone: (() -> Void)?
    /// Settings › Add Account: laid out in the settings pages' column.
    private let inSettings: Bool

    public init(
        viewModel: AccountSetupViewModel, onDone: (() -> Void)? = nil, inSettings: Bool = false
    ) {
        self.viewModel = viewModel
        self.onDone = onDone
        self.inSettings = inSettings
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            if let recovery = viewModel.googleSetupRecoveryMessage {
                recoveryNotice(recovery, accountID: viewModel.googleSetupRecoveryAccountID, isGoogle: true)
            }
            if let recovery = viewModel.microsoftSetupRecoveryMessage {
                recoveryNotice(recovery, accountID: viewModel.microsoftSetupRecoveryAccountID, isGoogle: false)
            }
            // Every account is set up email-first: the address, then the detected provider's one
            // action.
            EmailFirstSetupHost(
                viewModel: viewModel, onDone: onDone, inSettings: inSettings)
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
        .background(inSettings ? PlainpostTokens.Palette.addAccountSettingsCanvas : PlainpostTokens.Palette.canvas)
        .navigationTitle("Add Account")
    }

    private func recoveryNotice(_ message: String, accountID: AccountID?, isGoogle: Bool) -> some View {
        PlainpostNotice(.warning, message: message, style: .card, actionsPlacement: .trailing) {
            if let accountID, let recovered = viewModel.accounts.first(where: { $0.id == accountID }) {
                FormButton("Open \(recovered.email.rawValue)", identifier: isGoogle
                    ? "account-setup.google-recovery.open" : "account-setup.microsoft-recovery.open") {
                    if isGoogle { viewModel.openRecoveredGoogleAccount() }
                    else { viewModel.openRecoveredMicrosoftAccount() }
                }
            }
        }
        .padding(.horizontal, PlainpostTokens.Spacing.xxl)
        .padding(.top, PlainpostTokens.Spacing.m)
        .accessibilityIdentifier(isGoogle
            ? "account-setup.google-recovery" : "account-setup.microsoft-recovery")
    }

}

/// Settings › Rules & Labels' Labels: the labels, each a row that opens its editor (a pushed
/// page, `mailLabelsEditing`), and Add Label as the list's last row. The page's account menu
/// (`AccountScopedFilterSection`) picks whose labels show.
public struct MailLabelsSettingsPanel: View {
    @ObservedObject var viewModel: MailLabelsViewModel

    public init(viewModel: MailLabelsViewModel) {
        self.viewModel = viewModel
    }

    public var body: some View {
        AccountScopedManagementPanel(
            title: "Labels",
            addTitle: "Add Label…",
            addAccessibilityLabel: "Add mail label",
            add: viewModel.addLabel
        ) {
            ForEach(viewModel.labels) { label in
                labelRow(label)
            }
        } footer: {
            if viewModel.labels.isEmpty {
                Text(MailLabelEditorText.emptyFooter).accessibilityIdentifier("labels.empty")
            }
        }
    }

    private func scopeLabel(_ scope: MailLabelScope) -> String {
        switch scope {
        case .allAccounts:
            "All Accounts"
        case .account(let id):
            AccountListNames.name(for: id, in: viewModel.accounts) ?? "This Account"
        }
    }

    private func labelRow(_ label: MailLabelDefinition) -> some View {
        let scope = scopeLabel(label.scope)
        return AccountScopedItemRow(
            title: label.title,
            subtitle: MailLabelEditorText.rowSubtitle(label, scope: scope),
            value: MailLabelEditorText.rowValue(label),
            open: { viewModel.selectLabel(id: label.id) },
            openAccessibilityName: "Edit label",
            identifier: "labels.row.\(label.id)",
            accessibilityLabel: MailLabelEditorText.rowLabel(label, scope: scope)
        )
    }
}

extension View {
    /// The label editor, pushed while a label (or a new one) is open, its confirmation sheet,
    /// and the labels' first load. On the Rules & Labels page, outside its form.
    func mailLabelsEditing(_ viewModel: MailLabelsViewModel) -> some View {
        modifier(MailLabelsEditing(viewModel: viewModel))
    }
}

private struct MailLabelsEditing: ViewModifier {
    @ObservedObject var viewModel: MailLabelsViewModel

    func body(content: Content) -> some View {
        content
            .accountScopedEditing(
                isEditorPresented: Binding(
                    get: { viewModel.draft != nil },
                    set: { presented in
                        if !presented {
                            viewModel.selectedLabelID = nil
                            viewModel.draft = nil
                        }
                    }
                ),
                isConfirmationPresented: Binding(
                    get: { viewModel.confirmation != nil },
                    set: { if !$0 { viewModel.dismissConfirmation() } }
                ),
                editor: { MailLabelEditor(viewModel: viewModel) },
                confirmation: {
                    if let confirmation = viewModel.confirmation {
                        MailLabelConfirmationSheet(viewModel: viewModel, confirmation: confirmation)
                    }
                }
            )
            .task { await viewModel.load() }
            // An account removed or added in the session shows in the picker at once (#104).
            .onReceive(MailStoreChangeSignal.mainThreadChanges) { scope in
                guard scope == .all || scope == .accounts else { return }
                viewModel.accountsDidChange()
            }
    }
}

enum MailLabelEditorText {
    static let autoDoneTitle = "Auto Done"
    static let autoDoneFooter = "New mail with this label skips the Inbox and is marked Done."
    static let autoDoneTag = "Auto Done"
    static let smartInboxTitle = "Use in Smart Inbox"
    static let descriptionTitle = "Description"
    static let descriptionPrompt = "What mail belongs here? Smart Inbox matches this."
    static let smartInboxFooter = "Smart Inbox gives this label to new mail that matches the description."
    static let emptyFooter = "No labels yet. Add one to organize mail."
    static let smartInboxValue = "Smart Inbox"
    static let descriptionLimit = 280

    /// What VoiceOver hears for a label row, and how the tag shows on one.
    static func rowLabel(_ label: MailLabelDefinition, scope: String) -> String {
        label.autoDone ? "\(label.title), \(scope), \(autoDoneTag)" : "\(label.title), \(scope)"
    }

    /// A label row's second line: its scope, and Auto Done when it's on.
    static func rowSubtitle(_ label: MailLabelDefinition, scope: String) -> String {
        label.autoDone ? "\(scope) · \(autoDoneTag)" : scope
    }

    /// A label row's state, trailing: "Smart Inbox" while the AI sorts mail into it.
    static func rowValue(_ label: MailLabelDefinition) -> String? {
        label.isSmartInboxEnabled ? smartInboxValue : nil
    }

    /// The Auto Done switch's subtitle, or nil where the switch isn't shown (a read-only store). Auto Done runs in
    /// the core on every device, so both apps offer it alike.
    static func autoDoneNote(offersAutoDone: Bool) -> String? {
        offersAutoDone ? autoDoneFooter : nil
    }

    /// The description's count under its editor: "42 / 280".
    static func descriptionCount(_ description: String) -> String {
        "\(description.count) / \(descriptionLimit)"
    }
}

private struct MailLabelEditor: View {
    /// Reclassifying runs the AI: with AI off it isn't offered.
    @AppStorage(UserDefaultsAIProviderPreferenceStore.selectedProviderDefaultsKey) private var aiProviderID = ""
    @ObservedObject var viewModel: MailLabelsViewModel

    private var isExisting: Bool { viewModel.draft?.existingLabelID != nil }
    private var isAIOff: Bool { aiProviderID == AIProviderSelection.offProviderID }

    var body: some View {
        SettingsSubpage(title) {
            FormSection("Label") {
                FormTextField("Title", text: draftBinding(\.title, default: ""), prompt: "Name",
                              identifier: "labels.editor.title")
                FormValueRow("Scope", value: scopeText)
            }
            // What Smart Inbox does with the label: the switch, what it matches, and (where it
            // runs) whether that mail skips the Inbox, together, since each needs the one above.
            FormSection("Smart Inbox") {
                FormToggle(
                    MailLabelEditorText.smartInboxTitle,
                    isOn: Binding(
                        get: { viewModel.draft?.isSmartInboxEnabled == true },
                        set: { viewModel.setSmartInboxEnabled($0) }
                    ),
                    identifier: "labels.editor.smartInbox"
                )
                FormTextEditor(
                    MailLabelEditorText.descriptionTitle, text: draftBinding(\.description, default: ""),
                    prompt: MailLabelEditorText.descriptionPrompt, height: 72, lines: 2...8,
                    identifier: "labels.editor.description"
                )
                // Where the store is writable: the core marks the mail Done on every device.
                if let note = MailLabelEditorText.autoDoneNote(offersAutoDone: viewModel.offersAutoDone) {
                    FormToggle(
                        MailLabelEditorText.autoDoneTitle,
                        subtitle: note,
                        isOn: Binding(
                            get: { viewModel.draft?.autoDone == true },
                            set: { viewModel.setAutoDone($0) }
                        ),
                        identifier: "labels.editor.autoDone"
                    )
                    .disabled(viewModel.draft?.isSmartInboxEnabled != true)
                }
            } footer: {
                HStack(alignment: .firstTextBaseline, spacing: PlainpostTokens.Spacing.m) {
                    Text(MailLabelEditorText.smartInboxFooter)
                    Spacer(minLength: 0)
                    Text(MailLabelEditorText.descriptionCount(viewModel.draft?.description ?? ""))
                        .monospacedDigit()
                        .accessibilityLabel("\(viewModel.draft?.description.count ?? 0) of \(MailLabelEditorText.descriptionLimit) characters")
                }
            }
            FormSection(footer: isExisting && isAIOff ? AIProviderSelection.turnOnToReclassify : nil) {
                if let message = viewModel.validationMessage {
                    FormStatus(.error, message)
                }
                if let progress = viewModel.progress {
                    FormStatus(.note, progress.summary)
                }
                FormActionRow {
                    if isExisting, !isAIOff {
                        FormButton("Reclassify Existing…") {
                            Task { await viewModel.previewReclassification() }
                        }
                    }
                } primary: {
                    FormButton("Save Label", role: .primary, isWorking: viewModel.isWorking) {
                        Task { await viewModel.save() }
                    }
                }
            }
            if isExisting {
                FormSection {
                    FormActionRow {
                        FormButton("Delete Label…", role: .destructive, identifier: "labels.editor.delete") {
                            Task { await viewModel.previewDeletion() }
                        }
                    }
                }
            }
        }
    }

    /// The pushed page's title: the label's name, or New Label.
    private var title: String {
        guard let draft = viewModel.draft else { return "Label" }
        guard draft.existingLabelID != nil else { return "New Label" }
        let name = draft.title.trimmingCharacters(in: .whitespacesAndNewlines)
        return name.isEmpty ? "Label" : name
    }

    private var scopeText: String {
        guard let draft = viewModel.draft else { return "" }
        return viewModel.scopeDisplayName(draft.scope)
    }

    private func draftBinding<T>(
        _ keyPath: WritableKeyPath<MailLabelDraft, T>,
        default value: T
    ) -> Binding<T> {
        Binding(
            get: { viewModel.draft?[keyPath: keyPath] ?? value },
            set: { newValue in
                guard var draft = viewModel.draft else { return }
                draft[keyPath: keyPath] = newValue
                viewModel.draft = draft
            }
        )
    }
}

@_spi(DesignPreview)
public struct MailLabelConfirmationDesignPreview: View {
    @ObservedObject private var viewModel: MailLabelsViewModel

    public init(viewModel: MailLabelsViewModel) {
        self.viewModel = viewModel
    }

    public var body: some View {
        if let confirmation = viewModel.confirmation {
            MailLabelConfirmationSheet(
                viewModel: viewModel,
                confirmation: confirmation
            )
        }
    }
}

private struct MailLabelConfirmationSheet: View {
    @ObservedObject var viewModel: MailLabelsViewModel
    let confirmation: MailLabelConfirmation
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        FormSheet(
            title,
            cancel: .cancel {
                viewModel.dismissConfirmation()
                dismiss()
            },
            confirm: FormSheetAction(confirmButtonTitle, role: isDelete ? .destructive : .primary, action: confirm),
            macHeight: 340
        ) {
            FormSection(footer: detail) {
                switch confirmation {
                case .disableForEmptyDescription:
                    FormValueRow("Smart Inbox", value: "Will be disabled")
                case .reclassify(let preview):
                    FormValueRow("Scope", value: scopeText(preview.scope))
                    FormValueRow("Messages", value: "\(preview.affectedMessageCount)")
                    FormValueRow("Updates", value: "Category and Smart Inbox labels")
                case .delete(let preview):
                    FormValueRow("Scope", value: scopeText(preview.scope))
                    FormValueRow("Messages", value: "\(preview.affectedMessageCount)")
                    FormValueRow("Mail Rules", value: "\(preview.affectedRuleCount)")
                }
            }
        }
    }

    private var isDelete: Bool {
        if case .delete = confirmation { return true }
        return false
    }

    private var title: String {
        switch confirmation {
        case .disableForEmptyDescription:
            "Disable Smart Inbox for This Label?"
        case .reclassify:
            "Reclassify Existing Mail?"
        case .delete:
            "Delete Label?"
        }
    }

    private var detail: String {
        switch confirmation {
        case .disableForEmptyDescription:
            "A description is required for Smart Inbox classification. Saving will disable Smart Inbox for this label."
        case .reclassify:
            "Unified Smart Inbox classification will update the built-in category and all Smart Inbox-owned labels in this scope."
        case .delete:
            "Assignments and exclusions will be removed. Affected label-only Mail Rules will be disabled."
        }
    }

    private var confirmButtonTitle: String {
        switch confirmation {
        case .disableForEmptyDescription: "Disable and Save"
        case .reclassify: "Reclassify"
        case .delete: "Delete"
        }
    }

    private func confirm() {
        Task {
            switch confirmation {
            case .disableForEmptyDescription:
                await viewModel.confirmDescriptionClearAndSave()
            case .reclassify:
                await viewModel.confirmReclassification()
            case .delete:
                await viewModel.confirmDeletion()
            }
            dismiss()
        }
    }

    private func scopeText(_ scope: MailLabelScope) -> String {
        viewModel.scopeDisplayName(scope)
    }
}

/// Settings › Rules & Labels' Rules: the paused status, the rules, each a row that opens its
/// editor (a pushed page, `mailRulesEditing`), and Add Rule as the list's last row; notes on
/// rules this device can't use yet in the footer. The page's account menu
/// (`AccountScopedFilterSection`) picks whose rules show.
public struct MailRulesSettingsPanel: View {
    @ObservedObject var viewModel: MailRulesViewModel

    public init(viewModel: MailRulesViewModel) {
        self.viewModel = viewModel
    }

    public var body: some View {
        AccountScopedManagementPanel(
            title: "Rules",
            addTitle: "Add Rule…",
            addAccessibilityLabel: "Add mail rule",
            add: viewModel.beginAddingRule
        ) {
            MailRulesStatusLine()
            ForEach(viewModel.visibleRules) { rule in
                ruleRow(rule)
            }
        } footer: {
            if viewModel.visibleRules.isEmpty || !viewModel.syncNotes.isEmpty {
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs) {
                if viewModel.visibleRules.isEmpty {
                    Text(MailRuleRowText.emptyFooter).accessibilityIdentifier("rules.empty")
                }
                // Rules from other devices (through the Sync Node) that this one can't use yet.
                ForEach(viewModel.syncNotes, id: \.self) { note in
                    Text(note).accessibilityIdentifier("rules.syncNote")
                }
            }
            }
        }
    }

    private func scopeLabel(_ scope: MailRuleScope) -> String {
        switch scope {
        case .allAccounts: "All Accounts"
        case .account(let id): AccountListNames.name(for: id, in: viewModel.accounts) ?? "This Account"
        }
    }

    @ViewBuilder private func ruleRow(_ rule: MailRule) -> some View {
        let notes = [
            viewModel.runLocationNote(for: rule), viewModel.nodeStatusNote(for: rule), viewModel.labelNote(for: rule),
            viewModel.readOnlyNote(for: rule),
        ].compactMap { $0 }
        let junkNote = viewModel.junkWarning(for: rule)
        AccountScopedItemRow(
            title: rule.name,
            subtitle: MailRuleRowText.subtitle(scope: scopeLabel(rule.scope), notes: notes),
            value: MailRuleRowText.value(isEnabled: rule.isEnabled),
            open: { viewModel.selectRule(id: rule.id) },
            openAccessibilityName: "Edit rule",
            identifier: "rules.row.\(rule.id)",
            accessibilityLabel: MailRuleRowText.accessibilityLabel(
                rule.name, scope: scopeLabel(rule.scope), isEnabled: rule.isEnabled, notes: notes + [junkNote].compactMap { $0 })
        )
        // A warning, so it keeps its colour and glyph, under the rule it's about.
        if let junkNote {
            FormStatus(.attention, junkNote)
        }
    }
}

/// A rule row's words, shared by both apps.
enum MailRuleRowText {
    static let emptyFooter = "No rules yet. Add one to reduce inbox noise."
    static let offValue = "Off"

    /// The second line: the rule's scope, then its notes, each on a line of its own.
    static func subtitle(scope: String, notes: [String]) -> String {
        ([scope] + notes).joined(separator: "\n")
    }

    /// The rule's state, trailing: "Off" while it's turned off, nothing while it runs.
    static func value(isEnabled: Bool) -> String? {
        isEnabled ? nil : offValue
    }

    static func accessibilityLabel(_ name: String, scope: String, isEnabled: Bool, notes: [String]) -> String {
        ([name, scope] + (isEnabled ? [] : [offValue]) + notes).joined(separator: ", ")
    }
}

extension View {
    /// The rule editor, pushed while a rule (or a new one) is open, the Apply to Existing
    /// confirmation, and the rules' loading. On the Rules & Labels page, outside its form.
    func mailRulesEditing(_ viewModel: MailRulesViewModel) -> some View {
        modifier(MailRulesEditing(viewModel: viewModel))
    }
}

private struct MailRulesEditing: ViewModifier {
    @ObservedObject var viewModel: MailRulesViewModel

    func body(content: Content) -> some View {
        content
            .accountScopedEditing(
                isEditorPresented: Binding(
                    get: { viewModel.draft != nil },
                    set: { presented in
                        if !presented {
                            viewModel.selectedRuleID = nil
                            viewModel.draft = nil
                        }
                    }
                ),
                isConfirmationPresented: Binding(
                    get: { viewModel.existingPreview != nil },
                    set: { if !$0 { viewModel.dismissExistingPreview() } }
                ),
                editor: { MailRuleEditor(viewModel: viewModel) },
                confirmation: {
                    if let preview = viewModel.existingPreview {
                        MailRuleExistingConfirmation(viewModel: viewModel, preview: preview)
                    }
                }
            )
            // A rule pulled from the Sync Node (or changed by another process) shows up while open.
            .onReceive(MailStoreChangeSignal.mainThreadChanges) { scope in
                guard scope == .all || scope == .accounts else { return }
                viewModel.storeDidChange()
            }
            .onAppear { viewModel.reload() }
    }
}

private struct MailRuleEditor: View {
    @ObservedObject var viewModel: MailRulesViewModel

    private var isExisting: Bool { viewModel.draft?.existingRuleID != nil }

    var body: some View {
        let readOnly = viewModel.draftReadOnlyNote != nil
        return SettingsSubpage(title) {
            Group {
                FormSection("Rule") {
                    FormTextField("Name", text: draftBinding(\.name, default: ""), prompt: "Rule name",
                                  identifier: "rules.editor.name")
                    FormToggle("Enabled", isOn: draftBinding(\.isEnabled, default: true), identifier: "rules.editor.enabled")
                    FormValueRow("Scope", value: scopeText)
                } footer: {
                    ruleNotes
                }
                FormSection("Match all conditions") {
                    if let draft = viewModel.draft {
                        ForEach(Array(draft.conditions.enumerated()), id: \.element.id) { index, condition in
                            if condition.field == .thread {
                                // Only Mute makes a thread condition; the menus never offer it.
                                FormRow(draft.conversationConditionText)
                                    .accessibilityIdentifier("rules.threadCondition")
                            } else {
                                FormCriterionRow(
                                    field: conditionBinding(index, \.field, condition.field),
                                    fields: Self.editableFields.map { FormPickerOption($0, fieldTitle($0)) },
                                    match: conditionBinding(index, \.operator, condition.operator),
                                    operators: validOperators(for: condition.field).map { FormPickerOption($0, operatorTitle($0)) },
                                    value: .text(conditionBinding(index, \.value, condition.value),
                                                 prompt: valuePrompt(condition.operator)),
                                    identifier: "rules.condition.\(index)",
                                    onRemove: { removeCondition(index) }
                                )
                            }
                        }
                    }
                    FormActionRow {
                        FormButton("Add Condition", systemImage: "plus", identifier: "rules.addCondition") { addCondition() }
                    }
                }
                FormSection(
                    "Actions",
                    footer: viewModel.draft?.actions.isSuperset(of: [.skipInbox, .moveToJunk]) == true
                        ? "Move to Junk wins over Skip Inbox." : nil
                ) {
                    ForEach(MailRuleAction.allCases, id: \.self) { action in
                        FormToggle(actionTitle(action), isOn: actionBinding(action))
                    }
                }
                if !viewModel.availableLabelActions.isEmpty {
                    FormSection("Labels") {
                        ForEach(viewModel.availableLabelActions) { label in
                            FormToggle(label.title, isOn: labelBinding(label.id))
                        }
                    }
                }
            }
            .disabled(readOnly)
            FormSection {
                if let message = viewModel.validationMessage {
                    FormStatus(.error, message)
                }
                if let run = viewModel.activeRun {
                    FormStatus(.working, "Queued \(run.enqueuedItemCount) of \(run.totalItemCount) existing messages")
                }
                FormActionRow {
                    if isExisting {
                        FormButton("Apply to Existing…", identifier: "rules.editor.applyExisting") {
                            Task { await viewModel.previewExisting() }
                        }
                        .disabled(readOnly || !viewModel.canApplyToExisting(scope: viewModel.draft?.scope ?? .allAccounts))
                    }
                } primary: {
                    FormButton("Save Rule", role: .primary, isWorking: viewModel.isWorking, identifier: "rules.editor.save") {
                        viewModel.saveDraft()
                    }
                    .disabled(readOnly)
                }
            } footer: {
                if isExisting, let scope = viewModel.draft?.scope, let note = viewModel.existingMailNote(scope: scope) {
                    Text(note).accessibilityIdentifier("rules.existingMailNote")
                }
            }
            if isExisting {
                FormSection {
                    FormActionRow {
                        FormButton("Delete Rule", role: .destructive, identifier: "rules.editor.delete") {
                            viewModel.deleteSelectedRule()
                        }
                        .disabled(readOnly)
                    }
                }
            }
        }
        .alert(
            MailRulesViewModel.editConflictMessage,
            isPresented: Binding(
                get: { viewModel.hasEditConflict },
                set: { if !$0 { viewModel.dismissEditConflict() } }
            )
        ) {
            Button("Reload") { viewModel.resolveEditConflictByReloading() }
            Button("Keep Mine") { viewModel.resolveEditConflictKeepingMine() }
            Button("Cancel", role: .cancel) { viewModel.dismissEditConflict() }
        } message: {
            Text("Reload shows the other device's version. Keep Mine saves your changes and takes theirs in the fields you didn't change.")
        }
    }

    /// The rule's notes, under its group: why it can't be edited here, where it runs, its labels,
    /// and a Junk warning in the warning's colour. From the draft, so they follow the actions as
    /// they are edited.
    @ViewBuilder private var ruleNotes: some View {
        if let draft = viewModel.draft {
            let rule = draft.existingRuleID.flatMap { id in viewModel.visibleRules.first { $0.id == id } }
            let notes = [
                viewModel.draftReadOnlyNote, viewModel.runLocationNote(scope: draft.scope),
                rule.flatMap { viewModel.nodeStatusNote(for: $0) },
                viewModel.labelNote(scope: draft.scope, hasLabels: !draft.selectedLabelIDs.isEmpty),
            ].compactMap { $0 }
            let junk = viewModel.junkWarning(scope: draft.scope, actions: draft.actions, ruleID: draft.existingRuleID)
            if !notes.isEmpty || junk != nil {
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs) {
                ForEach(notes, id: \.self) { note in
                    Text(note).accessibilityIdentifier(note == viewModel.draftReadOnlyNote ? "rules.readOnlyNote" : "")
                }
                if let junk {
                    FormStatus(.attention, junk)
                }
            }
            }
        }
    }

    /// The value field's prompt: an address, a domain, or words in the subject.
    private func valuePrompt(_ op: MailRuleConditionOperator) -> String {
        switch op {
        case .emailIs: "name@example.com"
        case .domainIs: "example.com"
        case .contains, .threadIs: "Words"
        }
    }

    /// The pushed page's title: the rule's name, or New Rule.
    private var title: String {
        guard let draft = viewModel.draft else { return "Rule" }
        guard draft.existingRuleID != nil else { return "New Rule" }
        let name = draft.name.trimmingCharacters(in: .whitespacesAndNewlines)
        return name.isEmpty ? "Rule" : name
    }

    private var scopeText: String {
        guard let draft = viewModel.draft else { return "" }
        return switch draft.scope {
        case .allAccounts: "All Accounts"
        case .account: "Selected Account"
        }
    }

    private func draftBinding<T>(_ keyPath: WritableKeyPath<MailRuleDraft, T>, default value: T) -> Binding<T> {
        Binding(
            get: { viewModel.draft?[keyPath: keyPath] ?? value },
            set: { newValue in
                guard var draft = viewModel.draft else { return }
                draft[keyPath: keyPath] = newValue
                viewModel.draft = draft
            }
        )
    }

    private func conditionBinding<T>(
        _ index: Int,
        _ keyPath: KeyPath<MailRuleCondition, T>,
        _ fallback: T
    ) -> Binding<T> {
        Binding(
            get: { viewModel.draft?.conditions[safe: index]?[keyPath: keyPath] ?? fallback },
            set: { newValue in updateCondition(index, keyPath: keyPath, value: newValue) }
        )
    }

    private func updateCondition<T>(_ index: Int, keyPath: KeyPath<MailRuleCondition, T>, value: T) {
        guard var draft = viewModel.draft, draft.conditions.indices.contains(index) else { return }
        let old = draft.conditions[index]
        let field = keyPath == \MailRuleCondition.field ? value as! MailRuleConditionField : old.field
        let op = keyPath == \MailRuleCondition.operator ? value as! MailRuleConditionOperator : old.operator
        let text = keyPath == \MailRuleCondition.value ? value as! String : old.value
        draft.conditions[index] = .init(id: old.id, field: field, operator: op, value: text)
        viewModel.draft = draft
    }

    private func addCondition() {
        guard var draft = viewModel.draft else { return }
        draft.conditions.append(.init(field: .from, operator: .emailIs, value: ""))
        viewModel.draft = draft
    }

    private func removeCondition(_ index: Int) {
        guard var draft = viewModel.draft, draft.conditions.indices.contains(index) else { return }
        draft.conditions.remove(at: index)
        viewModel.draft = draft
    }

    private func actionBinding(_ action: MailRuleAction) -> Binding<Bool> {
        Binding(
            get: { viewModel.draft?.actions.contains(action) == true },
            set: { enabled in
                guard var draft = viewModel.draft else { return }
                if enabled { draft.actions.insert(action) } else { draft.actions.remove(action) }
                viewModel.draft = draft
            }
        )
    }

    private func labelBinding(_ labelID: String) -> Binding<Bool> {
        Binding(
            get: { viewModel.draft?.selectedLabelIDs.contains(labelID) == true },
            set: { enabled in
                guard var draft = viewModel.draft else { return }
                if enabled {
                    draft.selectedLabelIDs.insert(labelID)
                } else {
                    draft.selectedLabelIDs.remove(labelID)
                }
                viewModel.draft = draft
            }
        )
    }

    /// The fields a person can pick. The thread condition is Mute's alone.
    private static let editableFields = MailRuleConditionField.allCases.filter { $0 != .thread }

    private func validOperators(for field: MailRuleConditionField) -> [MailRuleConditionOperator] {
        switch field {
        case .subject: [.contains]
        case .thread: [.threadIs]
        case .from, .recipients: [.emailIs, .domainIs]
        }
    }

    private func fieldTitle(_ field: MailRuleConditionField) -> String {
        switch field { case .from: "From"; case .recipients: "To / Cc"; case .subject: "Subject"; case .thread: "Conversation" }
    }

    private func operatorTitle(_ op: MailRuleConditionOperator) -> String {
        switch op { case .emailIs: "is email"; case .domainIs: "is domain"; case .contains: "contains"; case .threadIs: "is" }
    }

    private func actionTitle(_ action: MailRuleAction) -> String {
        switch action {
        case .skipInbox: "Skip Inbox (Mark Done)"
        case .markAsRead: "Mark as Read"
        case .suppressNotification: "Suppress Notification"
        case .moveToJunk: "Move to Junk"
        }
    }
}

private struct MailRuleExistingConfirmation: View {
    @ObservedObject var viewModel: MailRulesViewModel
    let preview: MailRuleExistingPreview
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        FormSheet(
            "Apply Rule to Existing Mail?",
            cancel: .cancel {
                viewModel.dismissExistingPreview()
                dismiss()
            },
            confirm: FormSheetAction("Apply", identifier: "rules.existing.apply") {
                Task { await viewModel.confirmApplyExisting(); dismiss() }
            },
            macHeight: 480
        ) {
            FormSection {
                FormValueRow("Matching messages", value: preview.matches.count.formatted())
                FormValueRow("Marked done", value: preview.archiveCount.formatted())
                FormValueRow("Moved to Junk", value: preview.junkCount.formatted())
                FormValueRow("Marked read", value: preview.markReadCount.formatted())
            }
            FormSection("Messages") {
                ForEach(preview.matches.prefix(100)) { match in
                    FormRow(match.subject, subtitle: match.sender.rawValue)
                }
            }
        }
    }
}

private extension Collection {
    subscript(safe index: Index) -> Element? { indices.contains(index) ? self[index] : nil }
}
