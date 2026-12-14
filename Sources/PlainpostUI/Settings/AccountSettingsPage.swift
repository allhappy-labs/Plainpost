import PlainpostCore
import PlainpostDB
import PlainpostOperations
import SwiftUI

/// One direct mail account's settings: name and sign-in, what syncs, server settings (under
/// Advanced) for password accounts, and removal.
struct AccountSettingsPage: View {
    let accountID: AccountID
    @ObservedObject var viewModel: AccountSetupViewModel
    @Environment(\.plainpostDownloadCompleteHistory) private var downloadCompleteHistory
    @Environment(\.plainpostHistoryDownloadStatus) private var historyDownloadStatus
    @Environment(\.plainpostHistoryDownloadAccountID) private var historyDownloadAccountID
    @Environment(\.plainpostSettingsHost) private var host
    @Environment(\.isPresented) private var isPresented
    @Environment(\.dismiss) private var dismiss
    @State private var confirmsDeletion = false
    @State private var showsPasswordSheet = false
    /// "Use an App Password" for a Gmail account signed in with Google.
    @State private var showsAppPasswordSheet = false
    /// The name being edited, kept on the page so it is saved to this page's account even after
    /// another page has taken the shared selection.
    @State private var name = ""
    @State private var isNameLoaded = false
    /// When this device last mirrored the Sync Node, for a Sync Node account's Status.
    @State private var nodeLastSyncedAt: Date?
    /// The Status row's 30-second timeline starts once, when the page opens. A schedule built
    /// from `.now` on each body pass restarts on every re-render, and with it the `task(id:)`
    /// keyed on its date: a re-read that re-renders the page re-reads again, without end.
    @State private var statusTimelineStart = Date()
    @FocusState private var isNameFocused: Bool

    var body: some View {
        PlainpostForm(layout: .page) {
            AccountPageHeaderSection(heading: heading)
            // A Sync Node account's sign-in is its Sync Node section's: no banner offers this device's.
            if viewModel.selectedAccountNeedsReauthorization, syncNodeSignIn == nil {
                AccountReauthorizationSection(viewModel: viewModel, perform: perform)
            }
            if let syncNodeSignIn {
                syncNodeSection(syncNodeSignIn)
            }
            FormSection("Account") {
                FormTextField("Name", text: $name, prompt: "Name", kind: .name, focus: $isNameFocused, onSubmit: saveName)
                // A Sync Node account's sign-in is its Sync Node section's.
                if syncNodeSignIn == nil { signInRow }
                // The Change Password sheet closes on success; the confirmation lands here.
                if viewModel.credentialSettingsMessageKind == .success,
                   let message = viewModel.credentialSettingsMessage {
                    FormStatus(.ok, message)
                        .accessibilityIdentifier("credential-replacement-status")
                }
                if viewModel.accountSettingsSaveFailed, let message = viewModel.accountSettingsMessage {
                    FormStatus(.attention, message)
                }
            }
            FormSection("Sync") {
                statusRow
                FormPicker(
                    "Keep on this device",
                    selection: keepOnDevice,
                    options: KeepOnDeviceOption.pickerOptions(current: currentKeepOnDevice).map {
                        FormPickerOption($0, $0.title)
                    }
                )
                FormToggle("Instant updates", isOn: Binding(
                    get: { viewModel.realTimeMonitoringEnabled },
                    set: { applySync(realTime: $0) }
                ))
                FormLink("Folders", value: folderSummary) {
                    AccountFoldersPage(viewModel: viewModel, isSyncNodeAccount: syncNodeSignIn != nil)
                }
                .accessibilityIdentifier("settings.account.folders")
                // It attaches this page's account.
                if syncNodeSignIn == nil, let useSyncNode = host.useSyncNodeForAccount {
                    UseSyncNodeButton(move: host.syncNodeAccountMove) { useSyncNode(accountID) }
                }
            }
            // Server settings sit under Advanced, the only place the page names IMAP or SMTP.
            if syncNodeSignIn == nil, !viewModel.isSelectedAccountOAuth, !viewModel.isSelectedAccountICloud,
               !viewModel.isSelectedAccountGmail {
                FormSection("Advanced") {
                    FormLink("Server Settings") { AccountServerSettingsPage(viewModel: viewModel) }
                        .accessibilityIdentifier("settings.account.serverSettings")
                }
            }
            AccountDeletionDangerSection(viewModel: viewModel, requestConfirmation: { confirmsDeletion = true })
        }
        .task(id: accountID) {
            viewModel.selectAccount(id: accountID)
            name = viewModel.accounts.first { $0.id == accountID }?.displayName ?? viewModel.displayName
            isNameLoaded = true
            // Settings may open long after the service marked a grant refused.
            viewModel.refreshAccountAuthentications()
            viewModel.refreshMailboxSyncStatuses()
            await viewModel.refreshSyncNodeSignIns()
            // What the Node says of a Sync Node account (it may need a sign-in).
            if syncNodeSignIn != nil { await host.syncNodeAccounts?.refresh() }
        }
        .onChange(of: isNameFocused) { _, focused in
            if !focused { saveName() }
        }
        // Leaving the page (another sidebar row, Back) keeps the edit.
        .onDisappear(perform: saveName)
        .onChange(of: historyDownloadStatus) { _, _ in
            viewModel.refreshMailboxSyncStatuses()
        }
        .onReceive(MailStoreChangeSignal.mainThreadOperationChanges) { _ in
            Task { @MainActor in
                viewModel.refreshMailboxSyncStatuses()
                if syncNodeSignIn != nil { await refreshNodeLastSynced() }
            }
        }
        .onChange(of: viewModel.accounts.map(\.id)) { _, ids in
            // A pushed page (iPhone) leaves once its account is removed; selection-driven hosts
            // reconcile the selection instead.
            if isPresented, !ids.contains(accountID) { dismiss() }
        }
        .alert(AccountDeletionConfirmation.title(email: viewModel.email), isPresented: $confirmsDeletion) {
            AccountDeletionConfirmationActions(viewModel: viewModel)
        } message: {
            Text(AccountDeletionConfirmation.message(email: viewModel.email))
        }
        .sheet(isPresented: $showsPasswordSheet) {
            CredentialReplacementSheet(viewModel: viewModel) { showsPasswordSheet = false }
        }
        .sheet(isPresented: $showsAppPasswordSheet) {
            GoogleAppPasswordSwitchSheet(viewModel: viewModel) { showsAppPasswordSheet = false }
        }
    }

    /// A Sync Node account's Status is the Node's word and when this device last mirrored it;
    /// this device's own sync only runs while the Node can't be reached.
    @ViewBuilder private var statusRow: some View {
        if syncNodeSignIn != nil {
            // Re-reads the relative time while the page stays open.
            TimelineView(.periodic(from: statusTimelineStart, by: 30)) { context in
                FormValueRow("Status", value: SyncNodeAccountSyncStatus.text(
                    lastSyncError: viewModel.lastSyncError,
                    health: account.flatMap { host.syncNodeAccounts?.row(for: $0.email.rawValue)?.health },
                    lastSyncedAt: nodeLastSyncedAt,
                    now: context.date
                ))
                .task(id: context.date) { await refreshNodeLastSynced() }
            }
        } else {
            // Re-reads the relative time, and the engine's latest sync, while the page stays open.
            TimelineView(.periodic(from: statusTimelineStart, by: 30)) { context in
                FormValueRow("Status", value: AccountHistoryDownloadScope.status(
                    lastSyncError: viewModel.lastSyncError,
                    hostStatus: historyDownloadStatus,
                    pageAccountID: accountID,
                    hostAccountID: historyDownloadAccountID,
                    syncStatusMessage: viewModel.syncStatusMessage(now: context.date)
                ))
                .task(id: context.date) { viewModel.refreshMailboxSyncStatuses() }
            }
        }
    }

    private func refreshNodeLastSynced() async {
        guard let read = host.syncNodeLastSyncedAt else { return }
        let latest = await read(accountID)
        if latest != nodeLastSyncedAt { nodeLastSyncedAt = latest }
    }

    private var account: Account? {
        viewModel.accounts.first { $0.id == accountID }
    }

    /// Set for a Sync Node account: whether this device can keep it syncing while its Node
    /// is away.
    private var syncNodeSignIn: SyncNodeSignIn? { viewModel.syncNodeSignIns[accountID] }

    private func syncNodeSection(_ signIn: SyncNodeSignIn) -> some View {
        AccountSyncNodeSection(
            email: account?.email.rawValue, signIn: signIn,
            nodeAccounts: host.syncNodeAccounts ?? .unavailable, signInAgain: host.syncNodeSignInAgain
        )
    }

    static func syncNodeFooter(_ signIn: SyncNodeSignIn, wording: NodeWording = .current) -> String {
        let your = wording.yourName, yourAtStart = wording.yourNameCapitalized
        return switch signIn {
        case .signedIn:
            "\(yourAtStart) syncs this account. This \(ThisDevice.name) keeps its own sign-in and uses it only while \(your) can't be reached."
        case .unavailable:
            "\(yourAtStart) syncs this account. When it can't be reached, your changes wait on this \(ThisDevice.name) and go once it's back."
        }
    }

    private var heading: SettingsAccountHeading {
        SettingsAccountHeading(
            name: account?.displayName, email: account?.email.rawValue ?? viewModel.email, provider: providerName
        )
    }

    private var providerName: String {
        guard let account else { return "" }
        return SettingsAccountRow.providerName(account, method: viewModel.accountAuthentications[accountID]?.method)
    }

    /// The account's glyph: the sidebar's envelope, whatever the provider, so the page's header
    /// matches the row that opened it.
    static func providerSymbol(_ providerName: String) -> String {
        SettingsSymbols.account
    }

    /// How the account signs in and what can be done about it: one row for every provider, on both apps.
    @ViewBuilder private var signInRow: some View {
        if let signIn = viewModel.selectedAccountSignIn {
            // Under the sign-in-again section (shown when no Sync Node signs this account in) the section says it.
            let presentation = viewModel.selectedAccountNeedsReauthorization && syncNodeSignIn == nil
                ? signIn.underReauthorization(viewModel.selectedAccountReauthorization) : signIn
            AccountSignInRow(
                presentation: presentation,
                isDisabled: viewModel.isSavingAccountCredentials || viewModel.reauthorizingAccountID != nil,
                perform: perform)
            // Microsoft's answer to the last Sign In Again, once the banner above is gone.
            if viewModel.isSelectedAccountMicrosoftOAuth, !viewModel.selectedAccountNeedsReauthorization,
               let message = viewModel.microsoftReauthorizationMessage {
                FormStatus(.note, message)
                    .accessibilityIdentifier("settings.account.sign-in.microsoft-status")
            }
        }
    }

    private func perform(_ action: AccountSignInPresentation.Action) {
        switch action {
        case .changePassword:
            viewModel.resetCredentialReplacement()
            showsPasswordSheet = true
        case .useAppPassword:
            viewModel.resetCredentialReplacement()
            showsAppPasswordSheet = true
        case .signInAgainWithMicrosoft:
            Task { await viewModel.reauthorizeMicrosoft(accountID: accountID) }
        }
    }

    private func saveName() {
        guard isNameLoaded else { return }
        let viewModel = viewModel, name = name, accountID = accountID
        Task { await viewModel.saveDisplayName(name, accountID: accountID) }
    }

    private var currentKeepOnDevice: KeepOnDeviceOption {
        KeepOnDeviceOption.current(
            downloadCompleteHistory: viewModel.downloadCompleteHistory,
            keepDays: viewModel.keepDays,
            recentMessageLimit: viewModel.recentMessageLimit
        )
    }

    private var keepOnDevice: Binding<KeepOnDeviceOption> {
        Binding(
            get: { currentKeepOnDevice },
            set: { option in
                applySync(option: option)
                // Only start the download once the preference actually saved, for this page's
                // account.
                if option == .allMail, viewModel.downloadCompleteHistory {
                    downloadCompleteHistory?(accountID)
                }
            }
        )
    }

    private func applySync(option: KeepOnDeviceOption? = nil, realTime: Bool? = nil) {
        let option = option ?? currentKeepOnDevice
        let resolvedKeepDays: Int? = switch option {
        case .oneMonth, .threeMonths, .sixMonths, .oneYear: option.days
        case .allMail: viewModel.keepDays
        case .recentMessages: nil
        }
        viewModel.updateSyncPreferences(
            downloadCompleteHistory: option == .allMail,
            recentMessageLimit: viewModel.recentMessageLimit,
            realTimeMonitoringEnabled: realTime ?? viewModel.realTimeMonitoringEnabled,
            keepDays: resolvedKeepDays
        )
    }

    private var folderSummary: String {
        let names = viewModel.availableMailboxPaths
            .filter(viewModel.isMailboxSelected)
            .map(MailboxDisplayName.name(for:))
        return names.isEmpty ? "None" : ListFormatter.localizedString(byJoining: names)
    }
}

/// The folders an account syncs, by friendly name, each with its download progress. Any
/// folder can be turned on or off. For a Sync Node account they are this device's own
/// backup sync's folders: the Node chooses what it syncs.
struct AccountFoldersPage: View {
    @ObservedObject var viewModel: AccountSetupViewModel
    var isSyncNodeAccount = false

    static func syncNodeFooter(_ wording: NodeWording = .current) -> String {
        "These are the folders this \(ThisDevice.name) syncs on its own, only while \(wording.yourName) can’t be reached. They don’t change what \(wording.yourName) syncs."
    }

    var body: some View {
        SettingsSubpage("Folders") {
            FormSection(footer: isSyncNodeAccount ? Self.syncNodeFooter() : nil) {
                ForEach(viewModel.availableMailboxPaths, id: \.self) { path in
                    FormToggle(
                        MailboxDisplayName.name(for: path),
                        subtitle: viewModel.mailboxSyncStatuses.first(where: { $0.mailboxPath == path })
                            .flatMap(MailboxSyncStatusText.text),
                        isOn: Binding(
                            get: { viewModel.isMailboxSelected(path) },
                            set: { viewModel.setMailboxSelected($0, path: path) }
                        ),
                        identifier: "settings.account.folder.\(path)")
                }
            }
        }
    }
}

/// Incoming and outgoing servers for a plain IMAP account.
struct AccountServerSettingsPage: View {
    @ObservedObject var viewModel: AccountSetupViewModel

    var body: some View {
        SettingsSubpage("Server Settings") {
            FormSection("Incoming mail (IMAP)") {
                FormTextField("Server", text: $viewModel.imapHost, kind: .host)
                FormTextField("Port", text: $viewModel.imapPort, kind: .number)
                FormTextField("Username", text: $viewModel.username, kind: .username)
            }
            FormSection("Outgoing mail (SMTP)") {
                FormTextField("Server", text: $viewModel.smtpHost, kind: .host)
                FormTextField("Port", text: $viewModel.smtpPort, kind: .number)
            }
            FormSection {
                if let message = viewModel.accountSettingsMessage {
                    FormStatus(viewModel.accountSettingsSaveFailed ? .error : .ok, message)
                }
                FormActionRow {
                    FormButton("Save", role: .primary) { Task { await viewModel.saveAccountSettings() } }
                        .disabled(viewModel.isAccountSaveDisabled)
                }
            }
        }
    }
}

/// Add Account: the setup flow on its own model, so the page being edited isn't disturbed.
/// A finished add reloads the account list. On the Mac the email-first setup then shows
/// "<email> is ready" with Add Another Account and Done, and Done opens the new account's
/// page; elsewhere the page opens right away.
struct AddAccountSettingsPage: View {
    @ObservedObject var accountSetup: AccountSetupViewModel
    var selection: Binding<PlainpostSettingsDestination?>?
    @StateObject private var newAccount: AccountSetupViewModel

    init(
        accountSetup: AccountSetupViewModel,
        selection: Binding<PlainpostSettingsDestination?>?
    ) {
        self.accountSetup = accountSetup
        self.selection = selection
        _newAccount = StateObject(wrappedValue: accountSetup.makeAdditionalAccountViewModel())
    }

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m) {
            if let message = accountSetup.accountDeletionMessage {
                StatusMessage(accountSetup.accountDeletionMessageKind, message)
                    .accessibilityIdentifier("account-deletion-status")
                    .modifier(AddAccountNoticeInset())
            }
            AccountSetupWorkspace(
                viewModel: newAccount, onDone: openAdded, inSettings: true)
        }
        .onChange(of: newAccount.completedAddEvent) { _, event in
            guard let event else { return }
            lastAddedAccountID = event.accountID
            accountSetup.reloadAccounts(selecting: event.accountID)
            #if !os(macOS)
            selection?.wrappedValue = .account(event.accountID)
            #endif
        }
    }

    @State private var lastAddedAccountID: AccountID?

    private var openAdded: (() -> Void)? {
        guard let selection else { return nil }
        return {
            if let lastAddedAccountID { selection.wrappedValue = .account(lastAddedAccountID) }
        }
    }
}

/// The removal notice over Add Account, in the setup's column: on the Mac the settings
/// column's, on the iPhone the setup's own margins.
private struct AddAccountNoticeInset: ViewModifier {
    func body(content: Content) -> some View {
        #if os(macOS)
        content
            .frame(maxWidth: SettingsGroupMetrics.columnWidth, alignment: .leading)
            .padding(.leading, SettingsGroupMetrics.columnLeading)
            .padding(.trailing, SettingsGroupMetrics.columnTrailing)
            .padding(.top, SettingsGroupMetrics.columnTop)
            .frame(maxWidth: .infinity, alignment: .leading)
        #else
        content.padding(.horizontal, PlainpostTokens.Spacing.xxl)
        #endif
    }
}

/// Use Sync Node on an account's page, offered while a Sync Node is connected.
private struct UseSyncNodeButton: View {
    let move: SyncNodeAccountMoveModel?
    let action: () -> Void

    static func title(_ wording: NodeWording = .current) -> String { "Sync this account with \(wording.productName)" }

    var body: some View {
        if let move {
            Observed(move: move, action: action)
        } else {
            button
        }
    }

    private var button: some View {
        FormActionRow {
            FormButton(UseSyncNodeButton.title(), identifier: "local-mail.attach-node", action: action)
        }
    }

    private struct Observed: View {
        @ObservedObject var move: SyncNodeAccountMoveModel
        let action: () -> Void

        var body: some View {
            if move.isAvailable {
                FormActionRow {
                    FormButton(UseSyncNodeButton.title(), identifier: "local-mail.attach-node", action: action)
                }
            }
        }
    }
}

/// A Sync Node account page's "Sync Node" section: the Node's word on the account (and its Sign In Again), then
/// whether this device keeps its own sign-in for when the Node is away. No Google sign-in is offered here: Gmail
/// mail doesn't sign in with Google (SPEC-H §8.1).
private struct AccountSyncNodeSection: View {
    let email: String?
    let signIn: SyncNodeSignIn
    @ObservedObject var nodeAccounts: SyncNodeAccountsModel
    let signInAgain: SyncNodeSignInAgainModel?

    var body: some View {
        FormSection(NodeWording.current.productName, footer: AccountSettingsPage.syncNodeFooter(signIn)) {
            // The Node's own word on the account first: it can't sign in, and Sign In Again.
            if let email {
                SyncNodeAccountHealthRows(email: email, nodeAccounts: nodeAccounts, signInAgain: signInAgain)
            }
            switch signIn {
            case .signedIn:
                FormStatus(.ok, "Signed in on this \(ThisDevice.name)")
                    .accessibilityIdentifier("account.sync-node.signed-in")
            case .unavailable:
                FormValueRow("Syncs through", value: NodeWording.current.yourNameCapitalized)
            }
        }
    }
}

/// An account page's header, the same for a direct account and a Sync Node one: the sidebar's
/// envelope, the account's title (often its address, whole) and the line under it, borderless
/// above the first card on both apps (Mac: the settings page header).
struct AccountPageHeaderSection: View {
    let heading: SettingsAccountHeading

    var body: some View {
        #if os(macOS)
        SettingsHeaderSection(
            title: heading.title, detail: heading.subtitle,
            systemImage: AccountSettingsPage.providerSymbol(""), tint: PlainpostTokens.Palette.accent)
        #else
        Section {
        } header: {
            HStack(spacing: PlainpostTokens.Spacing.m) {
                IconTile(symbol: AccountSettingsPage.providerSymbol(""), size: .large)
                    .accessibilityHidden(true)
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
                    Text(identifier: heading.title)
                        .font(PlainpostTokens.Typography.headline)
                        .foregroundStyle(PlainpostTokens.Palette.primaryText)
                        // Often the address: whole, on a second line where it needs one.
                        .identifierWrapping()
                    if !heading.subtitle.isEmpty {
                        Text(heading.subtitle)
                            .font(PlainpostTokens.Typography.callout)
                            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    }
                }
                Spacer(minLength: 0)
            }
            .textCase(nil)
            .padding(.vertical, PlainpostTokens.Spacing.s)
            .accessibilityElement(children: .combine)
            .accessibilityAddTraits(.isHeader)
        }
        #endif
    }
}
