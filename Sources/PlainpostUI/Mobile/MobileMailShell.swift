#if os(iOS)
import Combine
import os
import PlainpostCore
import QuickLook
import SwiftUI

/// The iPhone mail UI: one navigation stack from a list down to a conversation, Calendar as a
/// sibling stack under the floating bottom nav, and Compose as a sheet. The Mail stack is never
/// rebuilt: switching tabs only hides it. It owns one `MailSession`, built when SwiftUI first
/// installs it, and reads the app's `MobileMailEnvironment`.
public struct MobileMailShell: View {
    @Environment(\.plainpostSettingsHost) private var settingsHost
    @StateObject private var session: MailSession
    @StateObject private var mailbox: MailboxController
    @StateObject private var compose: ComposeCoordinator
    @StateObject private var accountSetup: AccountSetupViewModel
    @StateObject private var undoSend: UndoSendCoordinator
    @StateObject private var nodeStatus: NodeMailModeStatusModel
    @StateObject private var blockSender: BlockSenderController
    @StateObject private var aiProviderSettings: AIProviderSettingsViewModel
    /// Owned here and passed down; the list observes it, the shell doesn't need to.
    @State private var folderRows = FolderRowsModel()
    /// The list's Select: its bar takes the nav's and pill's place.
    @StateObject private var selection = MailSelectMode()
    @ObservedObject private var environment: MobileMailEnvironment
    @State private var navigator = MobileNavigator()
    @Environment(\.mailtoRequests) private var mailtoRequests
    /// The onboarding gate has read the accounts: until then a mailto link can't tell a fresh install.
    @State private var hasReadOnboardingGate = false
    /// False once a new runtime's shell replaced this one.
    @State private var liveness = MobileShellLiveness()
    @State private var failure: MobileMailFailure?
    @State private var attachmentArtifact: PlainpostAttachmentArtifact?
    @State private var isAskMailPresented = false
    @State private var askMailDetent: PresentationDetent = .large
    @State private var showsCalendar = false
    /// Calendar's stack is built on first use and then kept, as the Mail stack is.
    @State private var calendarOpened = false
    @State private var isDrawerPresented = false
    @State private var isAccountsPresented = false
    /// The account the mail is narrowed to, kept per device: a filter under the runtime.
    @AppStorage(MailAccountScope.storageKey) private var storedAccountScope = MailAccountScope.all.rawValue
    /// A notification's message is outside the stored scope: all accounts show until Back, and
    /// the stored scope stays as it was.
    @State private var scopeSetAsideForNotification = false
    /// How tall the floating nav and pill are, measured: the pill grows with text size.
    @State private var floatingHeight = MobileBottomNav.reservedHeight
    /// How far the floating nav and pill travel to leave the screen: their height, the home
    /// indicator's inset under them, and room for the glass's shadow.
    @State private var floatingTravel = MobileBottomNav.reservedHeight + 60
    /// The Mail list scrolled down: its nav and pill are tucked away until it scrolls back up.
    @State private var floatingBars = MobileFloatingBarsTuck()
    /// A drag on the split pill, which the list follows live, and the neighbouring splits' rows beside it: the pill
    /// and the list read them, the shell only owns them, so a drag frame doesn't redraw it.
    @State private var splitSwipe = InboxSplitLiveSwipe()
    @State private var splitPreviews = InboxSplitPreviews()
    @State private var isKeyboardUp = false

    public init(session: @autoclosure @escaping () -> MailSession, environment: MobileMailEnvironment) {
        // Lazy, so the session is built when SwiftUI installs the first of these state
        // objects, and every other one shares it. A re-init evaluates none of them.
        lazy var s: MailSession = {
            let built = session()
            // An iPhone list shows no selection, so leaving a conversation or entering a
            // mailbox must not restore one (it would mark that message read unseen).
            built.mailbox.restoresListSelection = false
            return built
        }()
        _session = StateObject(wrappedValue: s)
        _mailbox = StateObject(wrappedValue: s.mailbox)
        _compose = StateObject(wrappedValue: s.compose)
        _accountSetup = StateObject(wrappedValue: s.accountSetup)
        _undoSend = StateObject(wrappedValue: s.undoSend)
        _nodeStatus = StateObject(wrappedValue: s.nodeStatus)
        _blockSender = StateObject(wrappedValue: s.blockSender)
        _aiProviderSettings = StateObject(wrappedValue: s.aiProviderSettings)
        self.environment = environment
    }

    public var body: some View {
        Group {
                ZStack {
                    mailStack
                    if calendarOpened {
                        MobileCalendarScreen(
                            session: session,
                            environment: environment,
                            isShown: showsCalendar,
                            openMessage: { _ = environment.openNotificationMessage($0) },
                            openSettings: openFromCalendar(settings:)
                        )
                            .opacity(showsCalendar ? 1 : 0)
                            .allowsHitTesting(showsCalendar)
                            .accessibilityHidden(!showsCalendar)
                    }
                }
                .overlay(alignment: .bottom) {
                    if navigator.showsBottomNav(tab: selectedTab), !isKeyboardUp, !selection.isActive {
                        VStack(spacing: 8) {
                            // Leaving, the nav goes first and the pill follows; returning, the
                            // pill leads. They part on the way rather than slide over each other.
                            Group {
                                MobileStatusLine(actions: actions, activity: session.activity, autoDone: session.autoDone)
                                if showsSplitPill {
                                    MobileSplitPill(splits: session.splits, mailbox: mailbox, swipe: splitSwipe)
                                }
                            }
                            .mobileFloatingBarTuck(tuck: floatingBars, isAllowed: tucksFloatingBars, travel: floatingTravel, lag: (hide: 0.045, show: 0))
                            MobileBottomNav(
                                selection: tabBinding,
                                avatar: navAvatar,
                                askMail: openAskMail,
                                openAccounts: { isAccountsPresented = true },
                                accountOptions: navAccountOptions,
                                selectedScope: accountScope,
                                selectScope: setScope
                            )
                            .mobileFloatingBarTuck(tuck: floatingBars, isAllowed: tucksFloatingBars, travel: floatingTravel, lag: (hide: 0, show: 0.045))
                        }
                        .onGeometryChange(for: CGFloat.self, of: { $0.size.height }, action: { floatingHeight = $0 })
                        .onGeometryChange(for: CGFloat.self, of: { $0.size.height + $0.safeAreaInsets.bottom + 24 }) {
                            floatingTravel = max($0, MobileBottomNav.reservedHeight + 60)
                        }
                    }
                }
                // Rows and the list's VoiceOver text read which conversations have an unsent reply.
                .modifier(ReplyDraftKeysModifier(markers: session.replyDrafts, compose: session.compose))
                // Closing Ask Mail stops its turn: a pending card can't be approved later.
                .sheet(isPresented: $isAskMailPresented, onDismiss: { session.agentChat.stop(); session.agentChat.closeSource() }) {
                    MobileAgentChatSheetContent(
                        chat: session.agentChat,
                        compose: compose,
                        session: session,
                        close: { isAskMailPresented = false },
                        composeSheet: { composeSheet }
                    )
                    .presentationDetents([.medium, .large], selection: $askMailDetent)
                    .presentationBackgroundInteraction(.enabled(upThrough: .medium))
                    .onAppear(perform: session.attachAgentChat)
                }
        }
        .overlay(alignment: .bottom) { notices }
        #if DEBUG
        .overlay(alignment: .topLeading) { sessionIdentityProbe }
        #endif
        .sheet(isPresented: composeOverMail) { composeSheet }
        // Block and Snooze open from here only while no chat sheet is up; otherwise the chat
        // or its source reader presents them.
        .modifier(MobileMailActionPresenting(session: session, blockSender: blockSender, isTopmost: isTopmost))
        .onChange(of: compose.isPresented) { _, presented in
            // People mailed since the last compose appear in suggestions.
            guard presented else { return }
            Task { await session.recipientSuggestions.refreshCorrespondents() }
        }
        .alert(failure?.title ?? "", isPresented: failureIsPresented, presenting: failure) { _ in
            Button("OK") { failure = nil }
        } message: { failure in
            Text(failure.message)
        }
        .quickLookPreview(attachmentURL)
        .modifier(MailSessionLifecycle(session: session, hooks: hooks))
        // The Reminders lists follow the core's RemindersChanged, as the Mac's do (one shared refresher).
        .onAppear { session.startReminderRefresh() }
        // A thread card's "Show in calendar": the Calendar tab, which opens on that occurrence.
        .onReceive(session.calendarAccess.$revealRequest.compactMap { $0 }) { _ in select(tab: .calendar) }
        #if DEBUG
        // The interaction budgets' driver types into search on screen (`InteractionBudgetProbe`).
        .onReceive(NotificationCenter.default.publisher(for: InteractionBudgetProbe.showSearchNotification)) { _ in openSearch() }
        // Design captures: one toast kind, held (`MailSession.showSampleToast`).
        .task {
            guard let name = ProcessInfo.processInfo.environment["PLAINPOST_UI_TEST_TOAST"] else { return }
            try? await Task.sleep(for: .seconds(2))
            session.showSampleToast(name)
        }
        // Design captures: a drag on the split pill held part of the way to the next split (a fraction; negative
        // towards the previous), as a finger would hold it.
        .task {
            guard let held = ProcessInfo.processInfo.environment["PLAINPOST_UI_TEST_SPLIT_DRAG"].flatMap(Double.init) else { return }
            // `PLAINPOST_UI_TEST_SPLIT_FROM`: the split to drag from ("last" for the last tab), chosen first.
            if let from = ProcessInfo.processInfo.environment["PLAINPOST_UI_TEST_SPLIT_FROM"] {
                try? await Task.sleep(for: .seconds(2))
                let id = from == "last" ? session.splits.tabs.last?.id : InboxSplitID(from)
                if let id { mailbox.selectedSplitID = id }
            }
            try? await Task.sleep(for: .seconds(4))
            let selected = mailbox.selectedSplitID
            splitSwipe.change(
                translation: CGSize(width: -held * splitSwipe.pageWidth, height: 0), selected: selected, reducesMotion: false
            ) { [splits = session.splits] in splits.neighbour(of: selected, step: $0) }
        }
        #endif
        // Well after launch, so an open never waits on it: a create the app quit on goes on.
        .task {
            for delay in [3, 30, 120, 600] {
                do { try await Task.sleep(for: .seconds(delay)) } catch { return }
                if await session.calendarAccess.resumeSavedCreates() { return }
            }
        }
        .onChange(of: aiProviderSettings.smartInboxEnabled, initial: true) { _, enabled in
            let shown = navigator.root
            navigator.applySmartInboxEnabled(enabled)
            if navigator.root != shown { select(navigator.root) }
        }
        .onChange(of: mailbox.mailboxNavigation.route) { _, _ in reconcile() }
        .modifier(MobileSetupStateWatcher(snapshot: session.inboxSnapshot) { environment.onboarding.accountsMayHaveChanged() })
        // A mailto link waits for the gate's first read and for the cover to come down.
        .modifier(MobileMailtoHandler(requests: mailtoRequests, onboarding: environment.onboarding, hasReadGate: hasReadOnboardingGate) { [compose, liveness, mailtoRequests] link in
            Task {
                // A runtime swap can retire this shell before the draft opens.
                mailtoRequests?.deliver(link, toLiveShell: liveness.isLive) { link in
                    Task { _ = await compose.request(.mailto(link)) }
                }
            }
        })
        .onChange(of: environment.hostActivities, initial: true) { _, host in
            session.activity.hostActivities = host.map(MailActivity.init(host:))
        }
        .onChange(of: mailbox.selectedDestination) { _, _ in reconcile() }
        // The split counts and the mail actions' scope follow the account chosen.
        .onChange(of: accountScope.accountID, initial: true) { _, account in
            session.splitAccountScope = account
            // Another account has none of this account's folders.
            if let account, case let .folder(ref) = navigator.root, ref.accountID != account {
                open(aiProviderSettings.smartInboxEnabled ? .smartInbox : .allInboxes)
            }
        }
        // A new message sends from the account whose mail is shown, as on the Mac.
        .onChange(of: contextAccount, initial: true) { _, account in session.reportComposeContext(account) }
        // A conversation opened from anywhere (a notification, Ask Mail) shows over Calendar.
        .onChange(of: navigator.path) { _, path in
            // Anything pushed is on the Mail stack: Settings from the avatar, a notification.
            if !path.isEmpty { showsCalendar = false }
            if navigator.leftNotificationConversation {
                let restored = navigator.takeRootToRestore()
                scopeSetAsideForNotification = false
                if let restored { open(restored) }
            }
        }
        .onReceive(NotificationCenter.default.publisher(for: UIResponder.keyboardWillShowNotification)) { _ in isKeyboardUp = true }
        .onReceive(NotificationCenter.default.publisher(for: UIResponder.keyboardWillHideNotification)) { _ in isKeyboardUp = false }
        .onDisappear { liveness.isLive = false }
        .onAppear {
            launchTimingLogger.info("mail_shell_appeared")
            // Needs Plainpost Sync's buttons: Turn on, and the Settings pages that make it work.
            if let plainpostSync = settingsHost.plainpostSync { session.connectHostedSync(plainpostSync) }
            // The sheet's Turn on, and whatever asks for a Settings page: the paused banner, a
            // service notice's tap. As the Mac shell does at its start. Settings shows over Mail,
            // with Calendar and Ask Mail out of the way.
            let settingsNavigator = $navigator
            let settingsCalendar = $showsCalendar
            let settingsAskMail = $isAskMailPresented
            session.openSettingsDestination = { destination in
                settingsCalendar.wrappedValue = false
                settingsAskMail.wrappedValue = false
                settingsNavigator.wrappedValue.openSettings(at: destination)
            }
            environment.attachOnboarding(to: session)
            hasReadOnboardingGate = true
            liveness.isLive = true
            let opening: String? = if case let .reader(id, _) = mailbox.mailboxNavigation.route { id } else { nil }
            navigator.adoptLaunchDestination(mailbox.selectedDestination, opensConversation: opening != nil)
            if let opening { setScopeAside(ifOutside: opening) }
            reconcile()
            environment.settleStartedActions = { [weak actions = session.actions] in
                await actions?.waitForStartedActions()
            }
            // A notification tap opens its message here, over whatever is shown, rather than
            // rebuilding the session (and reloading every list) around it.
            let openNavigator = $navigator
            let calendarShown = $showsCalendar
            let drawer = $isDrawerPresented
            let accounts = $isAccountsPresented
            let askMailShown = $isAskMailPresented
            let setAside = $scopeSetAsideForNotification
            let stored = storedAccountScope
            environment.openNotificationMessage = { [weak session, weak mailbox, weak selection] messageID in
                guard let session, let mailbox else { return false }
                // The message opens over the list: choosing rows ends with it.
                selection?.end()
                calendarShown.wrappedValue = false
                session.calendarAccess.messageOpenedBehind()
                drawer.wrappedValue = false
                accounts.wrappedValue = false
                askMailShown.wrappedValue = false
                let allInboxes = MobileMailbox.allInboxes
                mailbox.enterMailbox(allInboxes.destination)
                guard let messageID else {
                    openNavigator.wrappedValue.openMailbox(allInboxes)
                    return true
                }
                // The list under the message has to show it: a scope that leaves it out steps aside.
                if let scope = MailAccountScope(rawValue: UserDefaults.standard.string(forKey: MailAccountScope.storageKey) ?? stored)?.accountID,
                   let account = session.menuAccount(forMessageID: messageID)?.id, account != scope {
                    setAside.wrappedValue = true
                }
                openNavigator.wrappedValue.openForNotification()
                session.openMailboxMessage(messageID, destination: allInboxes.destination, from: mailbox.currentListContext())
                return true
            }
            // A folder isn't the inbox projection: apply commits to its rows directly.
            actions.didCommit = { [weak folderRows] messageID, action in
                folderRows?.applyCommitted(messageID, action)
            }
            // A result shown from Ask Mail lowers the sheet so its conversation is visible. A sheet
            // with the keyboard up stays at full height, so the chat's text field lets go first.
            let detent = $askMailDetent
            session.willShowAskMailMessage = {
                UIApplication.shared.sendAction(#selector(UIResponder.resignFirstResponder), to: nil, from: nil, for: nil)
                detent.wrappedValue = .medium
            }
            // Open AI settings closes the sheet and shows AI over Settings.
            let askMail = $isAskMailPresented
            let navigator = $navigator
            session.agentChat.openSettings = {
                askMail.wrappedValue = false
                navigator.wrappedValue.openSettings(at: .section(.ai))
            }
        }
    }

    private func setScopeAside(ifOutside messageID: String) {
        guard let scope = accountScope.accountID, let account = session.menuAccount(forMessageID: messageID)?.id,
              account != scope else { return }
        scopeSetAsideForNotification = true
    }


    // MARK: Navigation

    /// The one Mail stack. Hidden under Calendar, never removed: a conditional around it would
    /// change its identity, which rebuilds the session's screens and slows notification opens.
    private var mailStack: some View {
        NavigationStack(path: pathBinding) {
            MobileMailboxListScreen(
                session: session,
                kind: navigator.root,
                accountScope: accountScope,
                floatingHeight: floatingHeight,
                environment: environment,
                isCovered: showsCalendar,
                folderRows: folderRows,
                selection: selection,
                floatingBars: floatingBars,
                splitSwipe: splitSwipe,
                splitPreviews: splitPreviews,
                openMessage: { openMessage($0, in: navigator.root) },
                openDraft: { request(.restore($0)) },
                compose: { request(.new) },
                openDrawer: { isDrawerPresented = true },
                openSearch: { select(tab: .search) },
                shellCommands: { shellCommands }
            )
            .navigationDestination(for: MobileRoute.self) { destination(for: $0) }
        }
        .opacity(showsCalendar ? 0 : 1)
        .allowsHitTesting(!showsCalendar)
        .accessibilityHidden(showsCalendar)
        .sheet(isPresented: $isDrawerPresented) {
            NavigationStack {
                MobileDrawer(
                    session: session,
                    environment: environment,
                    scope: accountScopeBinding,
                    offersScopeChoice: offersScopeChoice,
                    open: { target in
                        isDrawerPresented = false
                        open(target)
                    },
                    close: { isDrawerPresented = false }
                )
            }
        }
        .sheet(isPresented: $isAccountsPresented) {
            MobileAccountsSheet(
                accounts: accountSetup.accounts,
                scope: accountScopeBinding,
                offersScopeChoice: offersScopeChoice,
                addAccount: {
                    isAccountsPresented = false
                    navigator.openSettings(at: .section(.accounts))
                },
                openSettings: {
                    isAccountsPresented = false
                    navigator.openFromDrawer(.settings)
                },
                close: { isAccountsPresented = false }
            )
        }
    }

    /// A drawer row's place: a list becomes the root, a screen goes over it.
    private func open(_ target: MobileDrawerTarget) {
        switch target {
        case let .mailbox(kind): open(kind)
        case let .route(route): navigator.openFromDrawer(route)
        }
    }

    /// The drawer's places as it would list them for this scope; counts don't matter here.
    private var drawerPlaces: MobileDrawerModel {
        let drafts = session.savedDraftCounts(in: accountScope)
        return MobileDrawerModel(.init(
            scope: accountScope,
            accounts: session.directory.sections,
            showsSmartInbox: aiProviderSettings.smartInboxEnabled,
            savedDraftCount: drafts.saved,
            notSentCount: drafts.notSent,
            showsScheduled: session.scheduledMail?.showsScheduled ?? false,
            labels: AIProviderSelection.isOff(UserDefaultsAIProviderPreferenceStore()) ? [] : session.splits.labels()
        ))
    }

    /// What a list's Command offers from here: Search, Ask AI, Go to each of the drawer's
    /// places but the one shown, and Calendar; then the account scopes, Agent Approvals, Add
    /// Account and Settings.
    private var shellCommands: MobileShellCommands {
        var leading = [
            MobileCommand(id: "search", title: "Search", systemImage: "magnifyingglass") { select(tab: .search) },
            MobileCommand(id: "askAI", title: "Ask AI", systemImage: "sparkles", keywords: ["ask mail", "chat"], run: openAskMail),
        ]
        let places = drawerPlaces
        for row in places.mailboxes + places.autoLabels where row.target != .mailbox(navigator.root) {
            leading.append(MobileCommand(id: "go.\(row.id)", title: "Go to \(row.title)", systemImage: row.systemImage) {
                open(row.target)
            })
        }
        leading.append(MobileCommand(id: "calendar", title: "Open Calendar", systemImage: "calendar") { select(tab: .calendar) })

        var trailing: [MobileCommand] = []
        if offersScopeChoice {
            if accountScope != .all {
                trailing.append(MobileCommand(id: "scope.all", title: "Switch to All Accounts", systemImage: "person.2") { setScope(.all) })
            }
            for account in accountSetup.accounts where accountScope != .account(account.id) {
                trailing.append(MobileCommand(
                    id: "scope.\(account.id.rawValue)", title: "Switch to \(account.email.rawValue)", systemImage: "person.crop.circle"
                ) { setScope(.account(account.id)) })
            }
        }
        trailing += [
            MobileCommand(id: "approvals", title: ApprovalsCopy.title, systemImage: ApprovalsCopy.systemImage) { navigator.openFromDrawer(.approvals) },
            MobileCommand(id: "addAccount", title: "Add Account", systemImage: "person.crop.circle.badge.plus") {
                navigator.openSettings(at: .section(.accounts))
            },
            MobileCommand(id: "settings", title: "Settings", systemImage: "gearshape") { navigator.openFromDrawer(.settings) },
            MobileCommand(id: "inboxSettings", title: "Inbox Settings", systemImage: "gearshape", keywords: ["split", "notifications"]) {
                navigator.openSettings(at: .section(.inbox))
            },
        ]
        return MobileShellCommands(leading: leading, trailing: trailing)
    }

    /// The stored scope, while its account is still on this device.
    private var accountScope: MailAccountScope {
        guard offersScopeChoice, !scopeSetAsideForNotification else { return .all }
        return MailAccountScope.resolve(rawValue: storedAccountScope, accounts: accountSetup.accounts.map(\.id))
    }

    /// Several accounts on a runtime that can read one account's Inbox.
    private var offersScopeChoice: Bool {
        session.offersAccountScope && accountSetup.accounts.count > 1
    }

    private var accountScopeBinding: Binding<MailAccountScope> {
        Binding(get: { accountScope }, set: { setScope($0) })
    }

    private func setScope(_ scope: MailAccountScope) {
        scopeSetAsideForNotification = false
        storedAccountScope = scope.rawValue
    }

    /// The avatar's long press options: All accounts and each account.
    private var navAccountOptions: [MobileNavAccountOption] {
        guard offersScopeChoice else { return [] }
        return [MobileNavAccountOption(id: "all", scope: .all, title: "All accounts")]
            + accountSetup.accounts.map { account in
                MobileNavAccountOption(id: account.id.rawValue, scope: .account(account.id), title: account.email.rawValue)
            }
    }

    /// Only the Mail list tucks its bars; Calendar and Search keep theirs. Whether they're
    /// tucked now is `floatingBars`, read only by the bars and the notices.
    private var tucksFloatingBars: Bool {
        selectedTab == .mail && navigator.path.isEmpty
    }

    /// The session's action controller and mailbox snapshot. The shell only hands them on (the
    /// views that show them observe them), so their changes, several for each Done, don't
    /// re-render the whole mail screen.
    private var actions: MessageActionController { session.actions }
    private var inboxSnapshot: InboxViewModelSnapshotStore { session.inboxSnapshot }

    /// The pill is the split Inbox's, on the list itself.
    private var showsSplitPill: Bool {
        selectedTab == .mail && navigator.path.isEmpty && navigator.root == .smartInbox && mailbox.showsSplitTabs
    }

    private var selectedTab: MobileShellTab { showsCalendar ? .calendar : navigator.mailStackTab }

    private var tabBinding: Binding<MobileShellTab> {
        Binding(get: { selectedTab }, set: select(tab:))
    }

    private func select(tab: MobileShellTab) {
        let searchShows = navigator.path == [.search]
        switch tab {
        case .mail, .calendar:
            if searchShows { apply(navigator.applySystemPath([])) }
            if tab == .calendar { calendarOpened = true }
            showsCalendar = tab == .calendar
        case .search:
            showsCalendar = false
            if !searchShows { openSearch() }
        }
    }

    /// A Settings page from Calendar: it opens on the Mail stack, like every pushed screen.
    private func openFromCalendar(settings section: PlainpostSettingsSection) {
        showsCalendar = false
        navigator.openSettings(at: .section(section))
    }

    /// The account in scope, or the all-accounts glyph with several.
    private var navAvatar: MobileNavAvatar {
        let accounts = accountSetup.accounts
        let shown = accountScope.accountID.flatMap { id in accounts.first { $0.id == id } } ?? (accounts.count == 1 ? accounts.first : nil)
        guard let account = shown else { return .allAccounts }
        return MobileNavAvatar(address: account.email.rawValue, displayName: account.displayName)
    }

    private var pathBinding: Binding<[MobileRoute]> {
        Binding(
            get: { navigator.path },
            set: { apply(navigator.applySystemPath($0)) }
        )
    }

    private func apply(_ effects: [MobileNavigationEffect]) {
        for effect in effects {
            switch effect {
            case .returnFromConversation: mailbox.returnToList()
            case .closeSearch: session.search.close()
            case let .showMailbox(kind): mailbox.returnFromSearch(to: kind.destination)
            }
        }
    }

    private func reconcile() {
        navigator.reconcile(destination: mailbox.selectedDestination, route: mailbox.mailboxNavigation.route)
    }

    private func open(_ kind: MobileMailbox) {
        select(kind)
        navigator.openMailbox(kind)
    }

    /// Points the shared mailbox state at `kind`.
    private func select(_ kind: MobileMailbox) {
        mailbox.enterMailbox(kind.destination)
    }

    private func openMessage(_ messageID: String, in kind: MobileMailbox) {
        session.openMailboxMessage(messageID, destination: kind.destination, from: mailbox.currentListContext())
    }

    /// The account whose mail is shown: the open folder's, else the scope's; nil for every account's.
    private var contextAccount: AccountID? {
        let folder: MailFolderRef? = if case let .folder(ref) = navigator.root { ref } else { nil }
        return accountScope.composeContextAccount(folder: folder)
    }

    /// Search covers every account, or only the account whose folder it was started from.
    private func openSearch() {
        session.search.present(query: nil, accountScope: contextAccount.map { [$0] } ?? [])
        navigator.openSearch()
    }

    /// What Search covers, when it isn't all mail.
    private var scopeSearchTitle: String? {
        accountScope.accountID.flatMap { id in accountSetup.accounts.first { $0.id == id }?.email.rawValue }
    }

    private func openHit(_ hit: MailSearchHit) {
        session.search.open(session.mailSearch.messageToOpen(for: hit), closesSearch: false)
    }

    /// The mailbox row a conversation was opened from: its header shows while the body loads.
    private func listRow(for messageID: String) -> MessageRowModel? {
        let kind = navigator.root
        let rows = usesFolderRows(kind) ? folderRows.rows : inboxSnapshot.model.rows(for: kind.destination)
        return rows.first { $0.id == messageID }
    }

    /// The order of the list under the open conversation, for ⌃⌄.
    private func orderedMessageIDs() -> [String] {
        if navigator.path.contains(.search) {
            return session.mailSearch.rows.map { session.mailSearch.messageToOpen(for: $0).rawValue }
        }
        let kind = navigator.root
        if usesFolderRows(kind) {
            return mailbox.visibleRows(folderRows.visible(hiding: actions.overlayState.overlays)).map(\.id)
        }
        return mailbox.visibleRows(inboxSnapshot.model.rows(for: kind.destination)).map(\.id)
    }

    /// Whether the list reads `folderRows`: its own rows, or an Inbox under an account scope.
    private func usesFolderRows(_ kind: MobileMailbox) -> Bool {
        kind.loadsOwnRows || (kind.isInbox && accountScope.accountID != nil)
    }

    /// The mailbox list a conversation sits on; none when it was opened from Search.
    private var mailboxUnderConversation: MobileMailbox? {
        navigator.path.contains(.search) ? nil : navigator.root
    }

    private func openAskMail() {
        askMailDetent = .large
        isAskMailPresented = true
    }

    /// No chat sheet is up, so the shell presents the Block and Snooze sheets and their toasts.
    private var isTopmost: Bool { !isAskMailPresented && !session.isConversationChatPresented }

    /// Compose over the mail, unless a chat sheet is up: then it opens over that chat. The
    /// reply card shows in its conversation instead.
    private var composeOverMail: Binding<Bool> {
        Binding(get: { compose.isPresented && compose.embeddedStyle == .sheet && !isAskMailPresented && !session.isConversationChatPresented },
                set: { if !$0, compose.embeddedStyle == .sheet { compose.isPresented = false } })
    }

    private var composeSheet: some View {
        MobileComposeSheet(
            composer: session.composer,
            suggestions: session.recipientSuggestions,
            fromAddress: environment.fromAddress,
            aiMenu: session.composeAIMenu,
            takesAIDraftOnOpen: { compose.takeAIDraftOnOpen() },
            // A read-only account can't send; the Compose buttons that open this are disabled too.
            readOnlyReason: session.allowsMailboxMutations() ? nil : environment.readOnlyReason.sendingLine,
            banner: environment.banner,
            close: { compose.isPresented = false },
            discard: { Task { await compose.discardWithUndo() } },
            keepDictation: { compose.keepDictation($0) },
            card: cardControls,
            opensOnRecipients: { compose.takeSheetOpensOnRecipients() }
        )
            .alert("This account was removed", isPresented: Binding(
                get: { compose.asksToDiscardRemovedAccountDraft },
                set: { if !$0 { compose.asksToDiscardRemovedAccountDraft = false } }
            )) {
                Button("Discard Draft", role: .destructive) { compose.discardRemovedAccountDraft() }
                Button("Keep", role: .cancel) {}
            } message: {
                Text("This draft can't be sent from an account that's no longer on this device.")
            }
    }

    /// A reply opened from a conversation's reply pill: its ↩ ▾ and ↗, in the card and in
    /// the page it expands to.
    private var cardControls: MobileComposeSheet.CardControls? {
        guard let replyModes = compose.replyModeControls(offersReplyAll: { session.offersReplyAll(toMessageID: $0, in: compose.thread()) })
        else { return nil }
        return MobileComposeSheet.CardControls(replyModes: replyModes, expand: { compose.expandCard(onRecipients: $0) })
    }

    /// The reply card under a conversation: the sheet's composer in the card layout. The
    /// conversation's own bars show its status lines, so the card has none.
    private var composeCard: some View {
        MobileComposeSheet(
            composer: session.composer,
            suggestions: session.recipientSuggestions,
            fromAddress: environment.fromAddress,
            aiMenu: session.composeAIMenu,
            takesAIDraftOnOpen: { compose.takeAIDraftOnOpen() },
            readOnlyReason: session.allowsMailboxMutations() ? nil : environment.readOnlyReason.sendingLine,
            banner: nil,
            close: { compose.isPresented = false },
            keepDictation: { compose.keepDictation($0) },
            layout: .card,
            card: cardControls
        )
    }

    @ViewBuilder
    private func destination(for route: MobileRoute) -> some View {
        switch route {
        case let .conversation(messageID):
            MobileConversationScreen(
                session: session,
                messageID: messageID,
                orderedMessageIDs: orderedMessageIDs,
                listRow: listRow(for: messageID),
                compose: request,
                openedFrom: mailboxUnderConversation,
                readOnlyReason: session.allowsMailboxMutations() ? nil : environment.readOnlyReason.sendingLine,
                openAISettings: { navigator.openSettings(at: .section(.ai)) },
                openSettingsSection: { navigator.openSettings(at: .section($0)) },
                composeSheet: { AnyView(composeSheet) },
                composeCard: { AnyView(composeCard) }
            )
        case .search:
            MobileSearchScreen(session: session, scopeTitle: scopeSearchTitle, openHit: openHit)
        case .approvals:
            MobileApprovalsScreen(approvalQueue: session.approvalQueue, heldChanges: session.heldChanges)
        case let .approval(requestID):
            MobileApprovalDetailScreen(approvalQueue: session.approvalQueue, requestID: requestID)
        case .settings:
            MobileSettingsListScreen(environment: environment, accountSetup: session.accountSetup)
        case let .settingsDestination(destination):
            MobileSettingsDestinationScreen(session: session, destination: destination)
                .replayTour(environment.onboarding) {
                    // The tour goes over the list, not Settings.
                    if environment.onboarding.replayTour() { apply(navigator.applySystemPath([])) }
                }
        case .scheduled:
            if let model = session.scheduledMail {
                ScheduledMailboxView(model: model) { row in
                    Task {
                        // Read from the Node, so this works on a device that didn't schedule it.
                        guard let snapshot = await model.openForEdit(row) else { return }
                        request(.restore(snapshot))
                    }
                }
            }
        case let .savedDrafts(notSentOnly):
            MobileSavedDraftsScreen(session: session, scope: accountScope, notSentOnly: notSentOnly,
                                    openDraft: { request(.restore($0)) })
        case .reminders:
            MobileRemindersScreen(session: session)
        }
    }

    private func request(_ request: ComposeRequest) {
        Task { _ = await compose.request(request) }
    }

    // MARK: Session hooks, notices, failures

    private var hooks: MailSessionLifecycleHooks {
        let failure = $failure
        let attachmentArtifact = $attachmentArtifact
        return MailSessionLifecycleHooks(
            reportFailure: { failure.wrappedValue = .messageAction($0) },
            presentAskMail: { [askMail = $isAskMailPresented, detent = $askMailDetent] _ in
                detent.wrappedValue = .large
                askMail.wrappedValue = true
            },
            // The mobile shell has no selected approval row; the queue still refreshes.
            didRefreshApprovals: {},
            // No Smart Inbox run while first-run setup shows: there's no mail to triage yet.
            allowsSmartInboxRefreshOnAppear: { [weak session] in
                MailSession.allowsSmartInboxRefreshOnAppear(isAccountSetupPending: session?.isAccountSetupPending ?? true)
            },
            markReadFailed: { failure.wrappedValue = .markRead($0) },
            attachmentEvent: { event in
                switch event.outcome {
                case let .saved(artifact): attachmentArtifact.wrappedValue = artifact
                case let .failed(attachmentFailure): failure.wrappedValue = .attachment(attachmentFailure)
                }
            }
        )
    }

    #if DEBUG
    /// UI acceptance: which `MailSession` this shell holds, so a test can see it never changes.
    @ViewBuilder
    private var sessionIdentityProbe: some View {
        if ProcessInfo.processInfo.environment["PLAINPOST_UI_TEST_SHOW_SESSION_ID"] == "1" {
            Text(String(describing: ObjectIdentifier(session)))
                .font(PlainpostTokens.Typography.glyph(1))
                .opacity(0.02)
                .allowsHitTesting(false)
                .accessibilityIdentifier("debug.mail-session")
        }
    }
    #endif

    @ViewBuilder
    private var notices: some View {
        VStack(spacing: PlainpostTokens.Spacing.s) {
            // A chat sheet shows these itself while it's up.
            if isTopmost {
                MobileMailActionNotices(session: session, blockSender: blockSender)
            }
            if undoSend.snackbarState == nil, let notice = nodeStatus.notice {
                NodeSendOutcomeNoticeView(notice: notice) { nodeStatus.dismissNotice() }
            }
            // The iPhone has no status line: a wrong clock (ENG-4) says so here, as the Mac's mailbox header does.
            if let line = nodeStatus.clockNotice {
                NodeClockWrongNoticeView(line: line) { nodeStatus.dismissClockNotice() }
            }
            if let notice = environment.notice {
                MailPassingNotice(message: notice) { environment.notice = nil }
            }
            MobileCalendarCreatesHost(
                access: session.calendarAccess, suggestions: session.recipientSuggestions, toasts: session.toastFeed
            ) {
                calendarOpened = true
                if !navigator.path.isEmpty { apply(navigator.applySystemPath([])) }
                showsCalendar = true
            }
        }
        .padding(.horizontal, 16)
        // Above whichever floating bars show; a toast follows the tucked bars down.
        .mobileNoticeInset(
            tuck: floatingBars,
            isAllowed: tucksFloatingBars,
            barsShow: navigator.showsBottomNav(tab: selectedTab) && !isKeyboardUp,
            barsInset: floatingHeight + 8,
            otherInset: noticeInsetWithoutBars
        )
    }

    /// The notices' inset with no floating bars under them: above a conversation's bars.
    private var noticeInsetWithoutBars: CGFloat {
        if case .conversation? = navigator.path.last { return Self.conversationBarsHeight + 8 }
        return 16
    }

    /// A conversation's reply pill and action capsule, together.
    private static let conversationBarsHeight: CGFloat = 124

    private var failureIsPresented: Binding<Bool> {
        Binding(get: { failure != nil }, set: { if !$0 { failure = nil } })
    }

    private var attachmentURL: Binding<URL?> {
        Binding(
            get: { attachmentArtifact?.url },
            set: { url in
                guard url == nil else { return }
                session.attachmentState.clear()
                attachmentArtifact = nil
            }
        )
    }
}
extension MailActivity {
    init(host: MobileHostActivity) {
        switch host.kind {
        case .syncing:
            self = .hostSync(accountTitle: host.accountTitle, detail: host.detail, fraction: host.fraction)
        case .failed:
            self = .hostSyncFailure(accountTitle: host.accountTitle, message: host.detail ?? "Check your connection and retry.")
        }
    }
}

/// Above the pill: "Marking 1,240 Done…" while a large Done commits, a long sync's progress
/// ("Downloading Archive history · 1,200 of 9,000"), or Auto Done's failure line; nothing otherwise. A routine sync
/// and a change waiting to leave are the header's indicator (`MailSyncIndicatorView`). A commit's line stays at least two seconds, so one that
/// finishes at once can still be read (`MessageActionController.shownBulkCommitStatus`, the Mac's too).
struct MobileStatusLine: View {
    @ObservedObject var actions: MessageActionController
    @ObservedObject var activity: MailActivityCoordinator
    var autoDone: AutoDoneHost? = nil
    @State private var autoDoneStatus: String?

    var body: some View {
        content
            .modifier(AutoDoneStatusReader(host: autoDone, status: $autoDoneStatus))
    }

    @ViewBuilder private var content: some View {
        if let text = InboxStatusLine.phoneText(
            bulkCommit: actions.shownBulkCommitStatus, activities: activity.activities,
            retryNote: activity.retryNote, fallback: autoDoneStatus
        ) {
            Text(text)
                .font(PlainpostTokens.Typography.footnote.weight(.medium).monospacedDigit())
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .padding(.horizontal, PlainpostTokens.Spacing.m)
                .frame(minHeight: 30)
                .glassEffect(.regular, in: Capsule())
                .accessibilityIdentifier("mail.status-line")
        }
    }
}

@MainActor
private final class MobileShellLiveness {
    var isLive = true
}

private struct MobileMailtoHandler: ViewModifier {
    let requests: MailtoRequests?
    @ObservedObject var onboarding: OnboardingModel
    let hasReadGate: Bool
    let open: @MainActor (MailtoLink) -> Void

    func body(content: Content) -> some View {
        content.modifier(MailtoRequestHandler(requests: requests, canOpen: hasReadGate && !onboarding.presentsPages, open: open))
    }
}

/// Tells onboarding when the mailbox's setup state changes. A view of its own, so the shell
/// doesn't observe the snapshot (which publishes on every mailbox read) for this one value.
private struct MobileSetupStateWatcher: ViewModifier {
    @ObservedObject var snapshot: InboxViewModelSnapshotStore
    let changed: () -> Void

    func body(content: Content) -> some View {
        content.onChange(of: snapshot.model.setupState) { _, _ in changed() }
    }
}
#endif
