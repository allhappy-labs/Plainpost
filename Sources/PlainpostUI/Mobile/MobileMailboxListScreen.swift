#if os(iOS)
import SwiftUI
import PlainpostAgent
import PlainpostCore

/// One mailbox's conversations, or one account folder's messages. The whole row opens the
/// conversation. Pulling the list down past its top offers Search, Refresh and Command:
/// straight down is Refresh (the app's sync), left on the way is Search, right is Command.
/// Select in a row's long-press menu chooses rows instead, for one batch from the selection bar.
struct MobileMailboxListScreen: View {
    let session: MailSession
    let kind: MobileMailbox
    /// The account the avatar narrowed the mail to.
    let accountScope: MailAccountScope
    /// How tall the floating nav and pill are, measured.
    let floatingHeight: CGFloat
    @ObservedObject var environment: MobileMailEnvironment
    /// Calendar shows over this list.
    let isCovered: Bool
    @ObservedObject var folderRows: FolderRowsModel
    /// The rows chosen with Select; the shell hides the nav and pill while it's active.
    @ObservedObject var selection: MailSelectMode
    /// Scrolling down tucks the floating nav and pill away, scrolling up brings them back.
    let floatingBars: MobileFloatingBarsTuck
    /// A drag on the split pill, which the list follows, and the neighbouring splits' rows it shows beside the list.
    let splitSwipe: InboxSplitLiveSwipe
    let splitPreviews: InboxSplitPreviews
    @ObservedObject private var mailbox: MailboxController
    @ObservedObject private var inboxSnapshot: InboxViewModelSnapshotStore
    @ObservedObject private var overlayState: MailboxOverlayProjectionState
    @ObservedObject private var refreshBus: MailboxRefreshBus
    @ObservedObject private var activity: MailActivityCoordinator
    @ObservedObject private var composeCoordinator: ComposeCoordinator
    @ObservedObject private var directory: MailboxDirectoryModel
    @ObservedObject private var splits: InboxSplitsModel
    /// Muted lists its muted senders above the conversations; it's empty only with neither.
    @ObservedObject private var mute: MuteController
    let openMessage: (String) -> Void
    let openDraft: (ComposerRestoreSnapshot) -> Void
    let compose: () -> Void
    let openDrawer: () -> Void
    /// The pull's Search: the Search tab.
    let openSearch: () -> Void
    /// What Command adds from the shell: Search, Ask AI and the drawer's places first, then
    /// accounts and Settings.
    let shellCommands: () -> MobileShellCommands
    @ObservedObject private var actionLayout = MailActionLayoutStore.shared
    @State private var labelRow: MessageRowModel?
    /// The row whose Move to… sheet is open.
    @State private var moveRow: MessageRowModel?
    /// The chosen rows' Label and Move sheets.
    @State private var labelSelection: BatchRows?
    @State private var moveSelection: BatchRows?
    @State private var getMeToZero: GetMeToZeroModel?
    @State private var flashedID: String?
    /// The top safe area the list would have (status bar, nav bar, banner).
    @State private var listTopInset: CGFloat = 0
    /// Drafts saved in this app's composer, listed above the server's Drafts folder.
    @State private var savedDrafts: [Draft] = []
    @State private var draftProblems: [DraftID: DraftSendProblem] = [:]
    @State private var draftFailure: String?
    @State private var showsCommand = false
    /// The pull's Refresh is running: a spinner shows under the bar until it's done.
    @State private var isRefreshing = false

    init(
        session: MailSession,
        kind: MobileMailbox,
        accountScope: MailAccountScope,
        floatingHeight: CGFloat,
        environment: MobileMailEnvironment,
        isCovered: Bool = false,
        folderRows: FolderRowsModel,
        selection: MailSelectMode,
        floatingBars: MobileFloatingBarsTuck = MobileFloatingBarsTuck(),
        splitSwipe: InboxSplitLiveSwipe = InboxSplitLiveSwipe(),
        splitPreviews: InboxSplitPreviews = InboxSplitPreviews(),
        openMessage: @escaping (String) -> Void,
        openDraft: @escaping (ComposerRestoreSnapshot) -> Void = { _ in },
        compose: @escaping () -> Void,
        openDrawer: @escaping () -> Void,
        openSearch: @escaping () -> Void = {},
        shellCommands: @escaping () -> MobileShellCommands = { MobileShellCommands() }
    ) {
        self.session = session
        self.kind = kind
        self.accountScope = accountScope
        self.floatingHeight = floatingHeight
        self.environment = environment
        self.isCovered = isCovered
        self.folderRows = folderRows
        self.selection = selection
        self.floatingBars = floatingBars
        self.splitSwipe = splitSwipe
        self.splitPreviews = splitPreviews
        _mailbox = ObservedObject(wrappedValue: session.mailbox)
        _inboxSnapshot = ObservedObject(wrappedValue: session.inboxSnapshot)
        _overlayState = ObservedObject(wrappedValue: session.actions.overlayState)
        _refreshBus = ObservedObject(wrappedValue: session.refreshBus)
        _activity = ObservedObject(wrappedValue: session.activity)
        _composeCoordinator = ObservedObject(wrappedValue: session.compose)
        _directory = ObservedObject(wrappedValue: session.directory)
        _splits = ObservedObject(wrappedValue: session.splits)
        _mute = ObservedObject(wrappedValue: session.mute)
        self.openMessage = openMessage
        self.openDraft = openDraft
        self.compose = compose
        self.openDrawer = openDrawer
        self.openSearch = openSearch
        self.shellCommands = shellCommands
    }

    @Environment(\.dynamicTypeSize) private var dynamicTypeSize
    @Environment(\.accessibilityVoiceOverEnabled) private var voiceOverOn
    @Environment(\.mailReplyDraftKeys) private var replyDraftKeys
    @Environment(\.mailAutoDraftKeys) private var autoDraftKeys
    /// What the rows' dates are counted from (the date headers read it in `MobileDatedRows`).
    @Environment(\.plainpostNow) private var plainpostNow

    /// An Inbox under an account scope reads that account's Inbox from the store, as the Mac does:
    /// a page of every account's mail can hold none of a quiet account's.
    private var readsScopedInbox: Bool {
        kind.isInbox && accountScope.accountID != nil
    }

    private var scopedInboxFolder: MailFolderRef? {
        guard readsScopedInbox, let account = accountScope.accountID else { return nil }
        return session.inboxFolder(ofAccount: account)
    }

    /// The list's rows. Each read filters the whole mailbox, so `body` reads it once and passes
    /// it on (`screen`), rather than every part of the screen reading it again.
    /// The rows shown: the list's own, or while a split just chosen is still being read, its page (`shownList`).
    private var currentRows: [MessageRowModel] { shownList.rows }

    /// The list's own rows, or until the split just chosen is read, that split's page read ahead for the pill's drag:
    /// never a blink of the last split's rows or of placeholders between them.
    private var shownList: InboxSplitPreviews.ShownList {
        let selected = showsSplitChips ? mailbox.selectedSplitID : nil
        let shown = InboxSplitPreviews.listShowing(
            listRows, isLoaded: listIsLoaded, listShows: listShowsSplit, selected: selected,
            page: selected.flatMap { splitPreviews.pages[$0] }
        )
        guard let selected, listShowsSplit != selected else { return shown }
        return InboxSplitPreviews.ShownList(
            rows: mailbox.visibleRows(InboxSplitPreviews.visible(shown.rows, hiding: overlayState.overlays, unreadOnly: false)),
            isLoaded: shown.isLoaded
        )
    }

    private var listRows: [MessageRowModel] {
        if readsScopedInbox {
            guard let source = rowsSource, folderRows.source == source else { return [] }
            return mailbox.visibleRows(folderRows.visible(hiding: overlayState.overlays))
        }
        if kind.loadsOwnRows { return mailbox.visibleRows(folderRows.visible(hiding: overlayState.overlays)) }
        return mailbox.visibleRows(inboxSnapshot.model.rows(for: kind.destination))
    }

    private var unreadCount: Int { currentRows.filter(\.isUnread).count }

    /// This list as Ask Mail's context.
    private func agentContext(_ rows: [MessageRowModel]) -> AgentScope {
        MailAgentScreenContext.list(
            parts: [kind.title, splitTitle ?? "", mailbox.unreadOnly ? "Unread only" : ""],
            rows: rows
        )
    }

    /// The split chip shown, on a Smart Inbox list that shows them.
    private var showsSplitChips: Bool { kind == .smartInbox && mailbox.showsSplitTabs }

    private var splitTitle: String? {
        showsSplitChips ? splits.title(of: mailbox.selectedSplitID) : nil
    }

    /// The mailbox's unread messages, as the Mailboxes list counts them; a split's are its
    /// tab's unread conversations. A list whose directory hasn't loaded counts its rows.
    private func subtitleUnreadCount(fallback: Int) -> Int {
        if showsSplitChips {
            return splits.tabs.first { $0.id == mailbox.selectedSplitID }?.unreadCount ?? fallback
        }
        let sections = accountScope.accountID.map { id in directory.sections.filter { $0.id == id } } ?? directory.sections
        return kind.unreadCount(in: sections) ?? fallback
    }

    /// A mixed list names each row's account; one account's folder doesn't.
    private func rowAccountLabel(_ row: MessageRowModel) -> String? {
        if case .folder = kind { return nil }
        return MessageRowAccountLabel.label(for: row.accountID, accounts: session.accountSetup.accounts)
    }

    private func subtitle(unreadCount fallback: Int) -> String {
        var accounts = session.accountSetup.accounts
        if case let .folder(ref) = kind { accounts = accounts.filter { $0.id == ref.accountID } }
        if let account = accountScope.accountID { accounts = accounts.filter { $0.id == account } }
        return MobileMailbox.subtitle(
            accountTitles: accounts.map(\.email.rawValue), spansAllAccounts: kind == .starred && accountScope == .all,
            unread: subtitleUnreadCount(fallback: fallback)
        )
    }

    private func markAllRead() {
        guard allowsMutations else { return }
        let ids = currentRows.filter(\.isUnread).map(\.id)
        Task { await session.actions.markAllRead(ids) }
    }

    private var emptyStateView: some View {
        let glyph = kind.emptyStateGlyph(unreadOnly: mailbox.unreadOnly, splitTitle: splitTitle)
        return EmptyState(emptyState.title, systemImage: glyph.systemImage, message: emptyState.detail, tint: glyph.tint)
            .accessibilityIdentifier("mailbox.empty")
    }

    /// Muted with no muted sender listed above its conversations.
    private var hasNoMutedSenders: Bool {
        kind != .muted || MutedView.senders(in: mute.index).isEmpty
    }

    /// The rows and their scrolling (the pull menu, the floating bars tucking away), apart from
    /// `body`'s modifiers so the compiler can check each in reasonable time.
    private func rowsList(_ rows: [MessageRowModel], isLoaded: Bool) -> some View {
        List {
            if let failure = activity.activities.first(where: { $0.kind == .syncFailure }) {
                // Retry beside the message while both fit whole; else under it, the message wrapping.
                ValueActionRow {
                    Label(failure.failureMessage, systemImage: "exclamationmark.triangle").font(.footnote)
                } action: {
                    Button("Retry") {
                        Task { await session.retry(failure, environment: environment) }
                    }
                    .frame(minHeight: 44)
                    .accessibilityIdentifier("direct-mail.retry-sync")
                }
            }
            if folderFailure != nil, !rows.isEmpty {
                ValueActionRow {
                    Label("Couldn't refresh this folder", systemImage: "exclamationmark.triangle").font(.footnote)
                } action: {
                    Button("Retry", action: retryFolder)
                        .frame(minHeight: 44)
                        .accessibilityIdentifier("mailbox.folder.retry")
                }
            }
            if !allowsMutations {
                // The host's reason: offline lease, reauthorization or offline.
                Label(environment.readOnlyReason.changesLine, systemImage: "lock")
                    .font(.footnote)
                    .foregroundStyle(.secondary)
                    .accessibilityElement(children: .combine)
                    .accessibilityIdentifier("mailbox.read-only")
            }
            if !savedDrafts.isEmpty {
                Section {
                    ForEach(savedDrafts, id: \.id) { draft in
                        Button { openDraft(session.localDrafts.snapshot(draft)) } label: {
                            MobileSavedDraftRow(draft: draft, problem: draftProblems[draft.id])
                        }
                        .buttonStyle(.plain)
                        .accessibilityIdentifier("mailbox.saved-draft.\(draft.id.rawValue)")
                        .listRowInsets(.leading, MobileMessageRow.leadingListInset)
                        .swipeActions(edge: .leading, allowsFullSwipe: false) {
                            if session.offersSendNow(draft, problem: draftProblems[draft.id]) {
                                Button { session.sendDraftNow(draft) } label: {
                                    Label("Send Now", systemImage: "paperplane")
                                }
                                .accessibilityIdentifier("mailbox.saved-draft.sendNow.\(draft.id.rawValue)")
                            }
                        }
                        .swipeActions(edge: .trailing, allowsFullSwipe: true) {
                            if allowsMutations {
                                Button(role: .destructive) { discard(draft) } label: {
                                    Label("Delete", systemImage: "trash")
                                }
                            }
                        }
                    }
                } header: {
                    Text("Saved on This iPhone")
                }
            }
            if kind == .muted {
                // The senders muted for every account, each with Unmute, above the conversations;
                // the empty state (over the list) only when neither is there.
                MutedSendersSection(senders: MutedView.senders(in: mute.index)) { sender in
                    Task { await mute.unmute(ruleID: sender.ruleID, restoreToInboxMessageID: nil) }
                }
            }
            if rows.isEmpty, !isLoaded {
                ForEach(0..<6, id: \.self) { index in
                    MobileMessageRow(row: .mobilePlaceholder(index)).redacted(reason: .placeholder)
                        .listRowInsets(.leading, MobileMessageRow.leadingListInset)
                }
            }
            // Under the date headers the Mac list shows too ("Today", "Yesterday", "October").
            MobileDatedRows(rows: rows) { row, isLast in messageRow(row, isLast: isLast) }
            if let footer = olderMail.footer {
                // The list's older mail on the server (scroll past the window), under its last row.
                OlderMailFooterView(footer: footer, trigger: olderMail.trigger) { force in
                    olderMail.load(force: force, selectedMessageID: mailbox.selectedMessageID, using: session.loadOlderMail)
                }
                .listRowSeparator(.hidden)
            }
        }
        .modifier(MobileMailListChrome(topInset: listTopInset))
        .onGeometryChange(for: CGFloat.self, of: { $0.safeAreaInsets.top }) { listTopInset = $0 }
        .modifier(MobilePullMenuModifier(handler: MobilePullHandler(
            menu: .mailboxList, isEnabled: !selection.isActive, perform: pull
        )))
        // With VoiceOver the nav stays put: its buttons mustn't vanish under the reader's swipes.
        .modifier(MobileScrollChromeReader(
            tuck: floatingBars, isEnabled: !selection.isActive && !voiceOverOn && !isCovered
        ))
        .overlay(alignment: .top) {
            if isRefreshing {
                ProgressView()
                    .frame(width: 44, height: 44)
                    .glassEffect(.regular, in: Circle())
                    .padding(.top, 8)
                    .transition(.scale.combined(with: .opacity))
                    .accessibilityLabel("Refreshing")
                    .accessibilityIdentifier("mailbox.refreshing")
            }
        }
        .animation(.snappy(duration: 0.25), value: isRefreshing)
    }

    /// One conversation's row: it opens the conversation, or chooses it while selecting.
    private func messageRow(_ row: MessageRowModel, isLast: Bool) -> some View {
        let text = MailRowText(row: row)
        let content = MailRowContent.conversation(
            row, text: text, replyDraftKeys: replyDraftKeys, autoDraftKeys: autoDraftKeys, now: plainpostNow()
        )
        // The account shows in the conversation; VoiceOver still names it here.
        let accountLabel = rowAccountLabel(row)
        let isChosen = selection.messageIDs.contains(row.id)
        let swipeContext = selection.isActive ? nil : actionContext(row)
        return Button {
            if selection.isActive { selection.toggle(row.id) } else { openMessage(row.id) }
        } label: {
            HStack(spacing: 6) {
                if selection.isActive { MailSelectionMark(isChosen: isChosen) }
                MobileMailRow(content: content).equatable()
            }
        }
            .buttonStyle(.plain)
            .accessibilityAddTraits(isChosen ? .isSelected : [])
            .accessibilityLabel(accountLabel.map { "\(text.accessibilityLabel), account \($0)" } ?? text.accessibilityLabel)
            .accessibilityValue(content.accessibilityValue)
            .accessibilityIdentifier("mailbox.row.\(row.id)")
            .listRowInsets(.leading, MobileMessageRow.leadingListInset)
            .listRowBackground(flashedID == row.id ? Color(uiColor: .systemFill) : Color.clear)
            .onAppear { if isLast { loadMore() } }
            .swipeActions(edge: .leading, allowsFullSwipe: true) {
                if let swipeContext { swipes(.right, row, context: swipeContext) }
            }
            .swipeActions(edge: .trailing, allowsFullSwipe: true) {
                if let swipeContext { swipes(.left, row, context: swipeContext) }
            }
            .contextMenu {
                if !selection.isActive { rowActions(row) }
            } preview: {
                MobileMessagePreview(row: row)
            }
    }

    var body: some View {
        let shown = shownList
        let unread = shown.rows.reduce(0) { $0 + ($1.isUnread ? 1 : 0) }
        screen(shown.rows, isLoaded: shown.isLoaded, unreadCount: unread)
    }

    private func screen(_ rows: [MessageRowModel], isLoaded: Bool, unreadCount: Int) -> some View {
        rowsList(rows, isLoaded: isLoaded)
        // Over the list, so it slides with it under the pill's drag.
        .overlay {
            if rows.isEmpty, let folderFailure {
                EmptyState.failure("Couldn't Load Folder", message: folderFailure) {
                    Button("Retry", systemImage: "arrow.clockwise", action: retryFolder)
                        .buttonStyle(.glassProminent)
                        .accessibilityIdentifier("mailbox.folder.retry")
                }
                .accessibilityIdentifier("mailbox.folder-failure")
            } else if rows.isEmpty, isLoaded, savedDrafts.isEmpty, hasNoMutedSenders, olderMail.footer == nil {
                // A folder whose mail is all older than the device's window shows its older-mail footer instead.
                emptyStateView
            }
        }
        // Another split is another list, which starts at its top as the page that slid in did.
        .id(showsSplitChips ? mailbox.selectedSplitID : nil)
        .modifier(MobileSplitSlide(swipe: splitSwipe, previews: splitPreviews, context: splitPreviewContext))
        // The page that slid in stays over the list until the list shows that split's rows.
        .onChange(of: listShowsSplit) { _, split in splitSwipe.listShows(split) }
        .onChange(of: splitPreviewKey, initial: true) { _, key in loadSplitPreviews(key) }
        .mobileCommandPalette(isPresented: $showsCommand, commands: { commands })
        // The pull has no VoiceOver gesture; with VoiceOver on, Refresh and Command are the
        // rows' actions instead. Only then: an action here lands on every element of the list.
        .accessibilityActions {
            if voiceOverOn {
                Button("Refresh") { pull(.refresh) }
                Button("Command") { pull(.command) }
            }
        }
        .safeAreaInset(edge: .bottom, spacing: 0) {
            if selection.isActive {
                MailSelectionBar(model: MailSelectionBarModel(count: selection.messageIDs.count, plan: selectionPlan), perform: performOnSelection)
                    .padding(.bottom, 8)
                    .transition(.move(edge: .bottom).combined(with: .opacity))
            }
        }
        .animation(.snappy(duration: 0.25), value: selection.isActive)
        // Another list, or the rows going away, ends selecting.
        .onChange(of: kind) { _, _ in selection.end() }
        .onChange(of: rows.map(\.id)) { _, ids in
            selection.reconcile(with: ids)
        }
        .onChange(of: mailbox.mailboxNavigation.route) { old, new in
            // Returning from a conversation flashes its row once; nothing stays highlighted.
            guard case let .reader(messageID, _) = old, case .list = new else { return }
            flashedID = messageID
            Task {
                try? await Task.sleep(for: .milliseconds(450))
                withAnimation(.easeOut(duration: 0.5)) { flashedID = nil }
            }
        }
        // The bar shows `listTitle` beside ☰ instead (`listToolbar`); this names the screen
        // for VoiceOver and the back button, and isn't drawn in the bar.
        .navigationTitle(kind.title)
        .toolbar(removing: .title)
        // Under Calendar the list is still installed, and nobody is looking at its mailboxes.
        .onChange(of: isCovered) { _, covered in directory.setVisible(!covered, host: .mailList) }
        .onAppear {
            directory.setVisible(!isCovered, host: .mailList)
            // Back from a conversation: the chat's context is this list again.
            session.agentChat.followSelection(agentContext(rows))
        }
        .onDisappear { directory.setVisible(false, host: .mailList) }
        // Ask Mail sees this list as it shows: its category, its filter and its rows.
        .onChange(of: agentContext(rows)) { _, context in session.agentChat.followSelection(context) }
        .navigationBarTitleDisplayMode(.inline)
        .safeAreaInset(edge: .top, spacing: 0) { environment.banner }
        .task(id: MobileFolderLoadKey(
            kind: kind,
            scope: accountScope,
            split: readsScopedInbox && showsSplitChips ? mailbox.selectedSplitID : nil,
            refreshRevision: refreshBus.revision,
            completedSnapshotRefreshes: inboxSnapshot.completedRefreshes,
            unreadOnly: mailbox.unreadOnly
        )) {
            await loadOwnRows()
        }
        .task(id: SavedDraftsLoadKey(
            accountID: draftsAccountID,
            composerOpen: composeCoordinator.isPresented,
            refreshRevision: refreshBus.revision
        )) {
            reloadSavedDrafts()
        }
        .alert("Couldn't Delete Draft", isPresented: Binding(
            get: { draftFailure != nil },
            set: { if !$0 { draftFailure = nil } }
        )) {
            Button("OK", role: .cancel) {}
        } message: {
            Text(draftFailure ?? "")
        }
        // Another list or account starts at its top. Only the list, not the stack around it.
        .id(ListIdentity(kind: kind, scope: accountScope))
        // The floating nav and pill cover this much of the screen; the last row scrolls clear of them.
        .contentMargins(.bottom, floatingHeight, for: .scrollContent)
        .toolbar {
            if selection.isActive {
                ToolbarItem(placement: .topBarLeading) {
                    Button("Cancel") { selection.end() }
                        .accessibilityIdentifier(MailSelectionAction.cancelIdentifier)
                }
            } else {
                listToolbar(unreadCount: unreadCount)
            }
        }
        .sheet(item: $labelSelection) { chosen in
            MobileLabelSheet(labels: session.messageLabelActions, messageIDs: chosen.ids, close: { labelSelection = nil })
        }
        .sheet(item: $moveSelection) { chosen in
            MoveToFolderSheet(
                folders: session.moveDestinations(
                    forMessageID: chosen.ids[0], excluding: kind.shownMailboxPath ?? session.menuMailboxPath(of: chosen.ids[0], shownIn: nil)
                ),
                choose: { folder in batch(.move(to: folder.path), chosen.ids) }
            )
        }
        .sheet(item: $getMeToZero) { model in
            GetMeToZeroFittedSheet(model: model, dismiss: { getMeToZero = nil })
        }
        .sheet(item: $labelRow) { row in
            MobileLabelSheet(labels: session.messageLabelActions, messageID: row.id, close: { labelRow = nil })
        }
        .sheet(item: $moveRow) { row in
            MoveToFolderSheet(
                folders: session.moveDestinations(forMessageID: row.id, excluding: kind.shownMailboxPath ?? session.menuMailboxPath(of: row.id, shownIn: nil)),
                choose: { folder in act(.move(to: folder.path), row.id) }
            )
        }
    }

    /// The mailbox and its subtitle, left aligned beside ☰ whatever their width; the sync
    /// indicator follows the mailbox's name (the Mac's follows its tabs).
    private func listTitle(unreadCount: Int) -> some View {
        VStack(alignment: .leading, spacing: 0) {
            HStack(spacing: PlainpostTokens.Spacing.xs) {
                Text(kind.title)
                    .font(.headline)
                MailSyncIndicatorView(activity: activity, queued: session.actions.queued, undoSend: session.undoSend)
            }
            // At accessibility sizes a top bar with its four buttons has no room for a second line.
            if !dynamicTypeSize.isAccessibilitySize {
                Text(subtitle(unreadCount: unreadCount))
                    .font(.footnote)
                    .foregroundStyle(.secondary)
            }
        }
        .lineLimit(1)
        // A leading toolbar item is offered little width: it takes its own, up to what leaves
        // Compose and ⋯ their room; a longer folder name truncates.
        .frame(maxWidth: 190, alignment: .leading)
        .fixedSize()
        .accessibilityElement(children: .combine)
        .accessibilityAddTraits(.isHeader)
        // The bar caps its items' text below the accessibility sizes, as it does the system's
        // titles; a long press shows the title large instead, like the bottom nav's items.
        .accessibilityShowsLargeContentViewer { Text(kind.title) }
        .accessibilityIdentifier("mail.topbar.title")
    }

    /// ☰, then Compose and ⋯. Ask Mail is in the bottom nav.
    @ToolbarContentBuilder private func listToolbar(unreadCount: Int) -> some ToolbarContent {
        ToolbarItem(placement: .topBarLeading) {
            Button(action: openDrawer) { Label("Mailboxes", systemImage: "line.3.horizontal") }
                .accessibilityIdentifier("mail.topbar.menu")
        }
        // Leading, after ☰, as Calendar's month: in the principal place the system centred a
        // title whose subtitle was short ("All accounts · 2 unread").
        ToolbarItem(placement: .topBarLeading) { listTitle(unreadCount: unreadCount) }
            .sharedBackgroundVisibility(.hidden)
        ToolbarItem(placement: .topBarTrailing) {
            Button(action: compose) { Label("Compose", systemImage: "square.and.pencil") }
                .disabled(!allowsMutations)
                .accessibilityIdentifier("mailbox.toolbar.compose")
        }
        ToolbarItem(placement: .topBarTrailing) {
            MobileMailboxMoreMenu(
                unreadOnly: mailbox.unreadOnly,
                canMarkAllRead: unreadCount > 0 && allowsMutations,
                showsGetMeToZero: kind.isInbox && session.selectInboxOlderThan != nil,
                allowsMutations: allowsMutations,
                setUnreadOnly: { mailbox.setUnreadOnly($0) },
                markAllRead: markAllRead,
                openGetMeToZero: openGetMeToZero
            )
            .equatable()
        }
    }

    /// Get Me To Zero over the whole Inbox in the account scope: one Done batch with a 30 s Undo.
    private func openGetMeToZero() {
        guard let select = session.selectInboxOlderThan else { return }
        let actions = session.actions
        getMeToZero = GetMeToZeroModel(select: select) { selection, sweep in
            GetMeToZeroModel.markDone(selection, sweep: sweep, with: actions)
        }
    }

    // MARK: Selection

    /// The chosen rows, each with the context its own swipe resolves in.
    private var selectionPlan: MailSelectionPlan {
        MailSelectionPlan(listRole: listRole, rows: chosenRows.map {
            MailSelectionPlan.Row(id: $0.id, accountID: $0.accountID, context: actionContext($0))
        })
    }

    /// The list's own folder role: Done reads as an archive.
    private var listRole: MailboxFolder.Role? {
        switch kind {
        case let .folder(ref): ref.role
        case .done: .archive
        case .smartInbox, .allInboxes, .starred, .muted, .label: nil
        }
    }

    /// The chosen rows, in list order.
    private var chosenRows: [MessageRowModel] {
        currentRows.filter { selection.messageIDs.contains($0.id) }
    }

    /// One batch over the chosen rows, with its toast and Undo; selecting ends with it. Nothing
    /// asks first. What each action does is the shared executor's, as on the Mac.
    private func performOnSelection(_ action: MailSelectionAction) {
        let plan = selectionPlan
        guard !plan.rows.isEmpty, allowsMutations else { return }
        let directory = session.directory
        MailSelectionExecutor(
            batch: { mail, ids, folderName, isNotDone in batch(mail, ids, folderName: folderName, isNotDone: isNotDone) },
            remindMe: { ids in session.requestRemindMe(ids.map { MessageID($0) }, anchors: ids.map { .row($0) }) },
            label: { labelSelection = BatchRows(ids: $0) },
            move: { moveSelection = BatchRows(ids: $0) },
            inboxPath: { directory.inboxMailboxPath(forAccount: $0) }
        ).perform(action, on: plan)
        selection.end()
    }

    private func batch(_ action: InboxMailAction, _ ids: [String], folderName: String? = nil, isNotDone: Bool = false) {
        guard allowsMutations, !ids.isEmpty else { return }
        let actions = session.actions
        let shownIn = kind.shownMailboxPath
        let scope = kind.actionScope
        Task {
            _ = await actions.performBatch(
                action, messageIDs: ids, shownIn: shownIn, folderName: folderName, scope: scope, isNotDone: isNotDone
            )
        }
    }

    private func pull(_ action: MobilePullAction) {
        switch action {
        case .refresh:
            guard !isRefreshing else { return }
            isRefreshing = true
            Task {
                await refresh()
                isRefreshing = false
            }
        case .search: openSearch()
        case .command: MobileCommandPresentation.present($showsCommand)
        }
    }

    /// Command on a list: the shell's places, this list's own ⋯ and Compose, then the shell's
    /// accounts and Settings.
    private var commands: [MobileCommand] {
        let shell = shellCommands()
        var list = shell.leading
        list.append(MobileCommand(id: "newMessage", title: "New Message", systemImage: "square.and.pencil", isEnabled: allowsMutations,
                                  keywords: ["compose"]) { compose() })
        list.append(MobileCommand(id: "refresh", title: "Refresh", systemImage: "arrow.triangle.2.circlepath", keywords: ["sync"]) {
            pull(.refresh)
        })
        list.append(MobileCommand(
            id: "unreadOnly", title: mailbox.unreadOnly ? "Show All Mail" : "Show Unread Only",
            systemImage: "line.3.horizontal.decrease", keywords: ["unread", "filter"]
        ) { mailbox.setUnreadOnly(!mailbox.unreadOnly) })
        list.append(MobileCommand(
            id: "markAllRead", title: "Mark All as Read", systemImage: "envelope.open",
            isEnabled: unreadCount > 0 && allowsMutations, run: markAllRead
        ))
        if kind.isInbox, session.selectInboxOlderThan != nil {
            list.append(MobileCommand(id: "getMeToZero", title: "Get Me To Zero", systemImage: "checkmark.circle",
                                      isEnabled: allowsMutations, run: openGetMeToZero))
        }
        return list + shell.trailing
    }

    private func refresh() async {
        await environment.sync()
        // Node accounts have no host sync: reloading the snapshot is their refresh.
        session.refreshBus.bump()
    }

    /// The shown folder's (or Starred's) load failure; nil for the inbox mailboxes.
    private var folderFailure: String? {
        guard let source = rowsSource, folderRows.source == source else { return nil }
        return folderRows.failure
    }

    /// What `folderRows` holds for this list; nil for the inbox mailboxes.
    private var rowsSource: FolderRowsModel.Source? {
        switch kind {
        case let .folder(ref): .folder(ref)
        case .starred: .starred(accountScope.accountID)
        case .done: .done(accountScope.accountID)
        case .muted: .muted(accountScope.accountID)
        case let .label(id, _): .label(id, accountScope.accountID)
        case .smartInbox, .allInboxes: scopedInboxFolder.map { .folder($0) }
        }
    }

    private func retryFolder() {
        Task { await loadOwnRows() }
    }

    /// Reads the list's rows; a folder-backed list (a folder, the scoped Inbox and its tabs, Done) for Unread only
    /// while the filter is on.
    private func loadOwnRows() async {
        let account = accountScope.accountID
        let unreadOnly = mailbox.unreadOnly
        switch kind {
        case let .folder(ref): await folderRows.load(ref, unreadOnly: unreadOnly, using: session.loadFolderRows)
        case .starred: await folderRows.loadStarred(accountID: account, using: session.loadStarredRows)
        case .done: await folderRows.loadDone(accountID: account, unreadOnly: unreadOnly, using: session.loadDoneRows)
        case .muted: await folderRows.loadMuted(accountID: account, using: session.loadMutedRows)
        case let .label(id, _): await folderRows.loadLabel(id, accountID: account, using: session.loadLabelRows)
        case .smartInbox, .allInboxes:
            guard let folder = scopedInboxFolder else { return }
            if showsSplitChips {
                await folderRows.loadInbox(
                    folder, split: mailbox.selectedSplitID, unreadOnly: unreadOnly, using: session.loadInboxSplitRows
                )
            } else {
                await folderRows.load(folder, unreadOnly: unreadOnly, using: session.loadFolderRows)
            }
        }
    }

    /// The last row came into view: the next page.
    private func loadMore() {
        let account = accountScope.accountID
        switch kind {
        case .starred: Task { await folderRows.loadMoreStarred(accountID: account, using: session.loadStarredRows) }
        case .done: Task { await folderRows.loadMoreDone(accountID: account, using: session.loadDoneRows) }
        case .muted: Task { await folderRows.loadMoreMuted(accountID: account, using: session.loadMutedRows) }
        case let .label(id, _): Task { await folderRows.loadMoreLabel(id, accountID: account, using: session.loadLabelRows) }
        case .folder: Task { await folderRows.loadMore(using: session.loadFolderRows) }
        case .smartInbox, .allInboxes:
            guard !readsScopedInbox else {
                if showsSplitChips {
                    Task { await folderRows.loadMoreInbox(using: session.loadInboxSplitRows) }
                } else {
                    Task { await folderRows.loadMore(using: session.loadFolderRows) }
                }
                return
            }
            Task { await inboxSnapshot.loadMore(selectedMessageID: mailbox.selectedMessageID, destination: kind.destination) }
        }
    }

    private var allowsMutations: Bool { session.allowsMailboxMutations() }

    // MARK: Older mail (scroll past the window)

    /// Offline (the session runs on its offline lease): older mail waits until Plainpost reconnects.
    private var isOffline: Bool { environment.readOnlyReason?.isOffline == true }

    /// Older-mail footer, trigger and load routing for this list (shared with `PlainpostRootView`).
    /// Under Unread only the list's reads say so, so its older mail is the folders' unread mail (Starred and
    /// Muted page their own views either way).
    private var olderMail: MailListOlderMail {
        let backing: MailListOlderMail.Backing = if kind.loadsOwnRows || readsScopedInbox {
            .folder(source: rowsSource, split: showsSplitChips ? mailbox.selectedSplitID : nil)
        } else {
            .snapshot(destination: kind.destination)
        }
        return MailListOlderMail(backing: backing, folderRows: folderRows, inboxSnapshot: inboxSnapshot, isOffline: isOffline)
    }

    // MARK: Split pill drag

    /// The split whose rows the list shows now; nil while it's still reading the one chosen, or with no splits.
    private var listShowsSplit: InboxSplitID? {
        guard showsSplitChips else { return nil }
        if readsScopedInbox {
            guard let source = rowsSource, folderRows.source == source, folderRows.isLoaded else { return nil }
            return folderRows.split
        }
        guard inboxSnapshot.hasRefreshed, inboxSnapshot.shownListKey == inboxSnapshot.listKey else { return nil }
        return mailbox.selectedSplitID
    }

    /// What the neighbouring splits' pages are read for: nil where the pill doesn't show.
    private var splitPreviewKey: InboxSplitPreviews.Key? {
        guard showsSplitChips, !isCovered else { return nil }
        return InboxSplitPreviews.Key(
            shown: mailbox.selectedSplitID, tabs: splits.tabs, account: readsScopedInbox ? accountScope.accountID : nil,
            revision: [refreshBus.revision, inboxSnapshot.completedRefreshes], unreadOnly: mailbox.unreadOnly
        )
    }

    private func loadSplitPreviews(_ key: InboxSplitPreviews.Key?) {
        guard let key else { return splitPreviews.clear() }
        let load = session.loadInboxSplitPreviewRows
        splitPreviews.refresh(key) { split in
            try await load(split, key.account, key.unreadOnly, InboxSplitPreviews.rowLimit)
        }
    }

    private var splitPreviewContext: MobileSplitPreviewContext {
        MobileSplitPreviewContext(
            kind: kind,
            unreadOnly: mailbox.unreadOnly,
            titles: Dictionary(splits.tabs.map { ($0.id, $0.title) }, uniquingKeysWith: { first, _ in first }),
            overlays: overlayState.overlays,
            topInset: listTopInset
        )
    }

    /// The account whose saved drafts this list shows: only an account's Drafts folder has any.
    private var draftsAccountID: AccountID? {
        guard case let .folder(ref) = kind, ref.role == .drafts else { return nil }
        return ref.accountID
    }

    private func reloadSavedDrafts() {
        // An open composer may still be saving; the list catches up when it closes.
        guard !composeCoordinator.isPresented else { return }
        savedDrafts = draftsAccountID.map(session.localDrafts.load) ?? []
        draftProblems = draftsAccountID.map(session.draftSendProblems) ?? [:]
    }

    private func discard(_ draft: Draft) {
        do {
            try session.localDrafts.discard(draft)
        } catch {
            draftFailure = error.localizedDescription
        }
        reloadSavedDrafts()
    }

    /// The row's removal actions, primary first; an archive folder offers no Archive.
    private func removalActions(_ row: MessageRowModel) -> [InboxMailAction] {
        kind.removalActions(primary: session.removalAction(forMessageID: row.id), offersPermanentDelete: session.offersPermanentDelete)
    }

    /// False until the first snapshot (or, for a folder, its first load) has arrived.
    private var listIsLoaded: Bool {
        if kind.loadsOwnRows || readsScopedInbox { return rowsSource != nil && folderRows.isLoaded && folderRows.source == rowsSource }
        return inboxSnapshot.hasRefreshed
    }

    private var emptyState: (title: String, detail: String) {
        kind.emptyState(unreadOnly: mailbox.unreadOnly, splitTitle: splitTitle)
    }

    private func act(_ action: InboxMailAction, _ messageID: String) {
        guard allowsMutations else { return }
        session.actions.perform(action, messageID: messageID, shownIn: kind.shownMailboxPath, scope: kind.actionScope)
    }

    /// One side's swipes, from the layout: the first is the full swipe. What isn't offered on
    /// this row drops out, so a side can end up with none.
    @ViewBuilder
    private func swipes(_ side: MailActionLayout.SwipeSide, _ row: MessageRowModel, context: MailActionContext) -> some View {
        ForEach(actionLayout.layout.swipes(side, in: context), id: \.action) { resolved in
            Button(role: resolved.isDestructive ? .destructive : nil) { perform(resolved, row) } label: {
                Label(resolved.title, systemImage: resolved.systemImage)
            }
            .tint(resolved.action.swipeTint)
            .accessibilityIdentifier("mailbox.row.swipe.\(resolved.action.rawValue)")
        }
    }

    private func actionContext(_ row: MessageRowModel) -> MailActionContext {
        let role: MailboxFolder.Role? = switch kind {
        case let .folder(ref): ref.role
        case .done: .archive
        case .starred, .muted, .label: session.triageRole(ofMessage: row.id)
        case .smartInbox, .allInboxes: nil
        }
        return MailActionContext(
            isUnread: row.isUnread, isFlagged: row.isFlagged, allowsMutations: allowsMutations,
            offersPermanentDelete: session.offersPermanentDelete, folderRole: role,
            primaryRemoval: session.removalAction(forMessageID: row.id),
            // Only the Muted view offers Unmute on a row, as on the Mac: elsewhere the
            // conversation read would run per row per render.
            isMuted: kind == .muted && session.threadMuteRule(forMessageID: row.id) != nil
        )
    }

    private func perform(_ resolved: MailResolvedAction, _ row: MessageRowModel) {
        switch resolved.action {
        case .remindMe: session.requestSnooze(for: row)
        case .move: moveRow = row
        case .label: labelRow = row
        default: session.performTriage(resolved, messageID: row.id, shownIn: kind.shownMailboxPath, scope: kind.actionScope)
        }
    }

    /// The row's actions, in the long-press menu.
    @ViewBuilder
    private func rowActions(_ row: MessageRowModel) -> some View {
        let showsIcons = true
        let removals = removalActions(row)
        let primary = removals[0]
        let secondary = removals.dropFirst().first
        Group {
            Button("Select", systemImage: "checkmark.circle") { selection.begin(with: row.id) }
                .accessibilityIdentifier("mailbox.row.select")
            rowAction(row.isUnread ? "Mark as Read" : "Mark as Unread", systemImage: row.isUnread ? "envelope.open" : "envelope.badge", showsIcon: showsIcons) {
                act(row.isUnread ? .markRead : .markUnread, row.id)
            }
            rowAction(row.isFlagged ? "Unstar" : "Star", systemImage: row.isFlagged ? "star.slash" : "star", showsIcon: showsIcons) {
                act(row.isFlagged ? .unflag : .flag, row.id)
            }
            if let snooze = session.snoozeRowEntry(for: row) {
                snoozeRowAction(snooze, row: row, showsIcon: showsIcons)
            }
            rowAction("Move to…", systemImage: "folder", showsIcon: showsIcons) {
                moveRow = row
            }
            let spam = session.spamRowAction(forMessageID: row.id, shownIn: kind.shownMailboxPath)
            rowAction(spam.entry.title, systemImage: spam.entry.systemImage, showsIcon: showsIcons) {
                if let action = spam.mailAction { act(action, row.id) }
            }
            .disabled(spam.mailAction == nil)
            rowAction("Reply", systemImage: "arrowshape.turn.up.left", showsIcon: showsIcons) {
                Task { await session.composeFromList(.reply(messageID: row.id), messageID: row.id, destination: kind.destination) }
            }
            rowAction("Forward", systemImage: "arrowshape.turn.up.right", showsIcon: showsIcons) {
                Task { await session.composeFromList(.forward(messageID: row.id), messageID: row.id, destination: kind.destination) }
            }
            let context = actionContext(row)
            if context.folderRole == .archive,
               let notDone = MailTriageAction.done.resolve(in: context) {
                rowAction(notDone.title, systemImage: notDone.systemImage, showsIcon: showsIcons) { perform(notDone, row) }
            }
            if let secondary {
                rowAction(kind.removalTitle(for: secondary), systemImage: MailRemovalPolicy.systemImage(for: secondary), showsIcon: showsIcons) {
                    act(secondary, row.id)
                }
            }
            rowAction(kind.removalTitle(for: primary), systemImage: MailRemovalPolicy.systemImage(for: primary), role: .destructive, showsIcon: showsIcons) {
                act(primary, row.id)
            }
        }
        .disabled(!allowsMutations)
    }

    /// Snooze…: disabled with its reason as the subtitle while the Sync Node is unreachable,
    /// as the message menu shows it.
    private func snoozeRowAction(_ entry: MessageMenuEntry, row: MessageRowModel, showsIcon: Bool) -> some View {
        Button { session.requestSnooze(for: row) } label: {
            MessageMenuEntryLabel(entry: entry, showsIcon: showsIcon)
        }
        .disabled(!entry.isEnabled)
        .accessibilityIdentifier("mailbox.row.snooze")
    }

    @ViewBuilder
    private func rowAction(
        _ title: String,
        systemImage: String,
        role: ButtonRole? = nil,
        showsIcon: Bool,
        action: @escaping () -> Void
    ) -> some View {
        if showsIcon {
            Button(title, systemImage: systemImage, role: role, action: action)
        } else {
            Button(title, role: role, action: action)
        }
    }
}

/// The long-press preview: the message as its row reads, with more of the preview.
private struct MobileMessagePreview: View {
    let row: MessageRowModel

    var body: some View {
        let text = MailRowText(row: row)
        VStack(alignment: .leading, spacing: 6) {
            Text(text.sender).font(.headline)
            Text(text.subject).font(.subheadline.weight(.semibold))
            Text(text.preview).font(.subheadline).foregroundStyle(.secondary).lineLimit(8)
        }
        .padding(16)
        .frame(width: 320, alignment: .leading)
    }
}

extension MessageRowModel {
    /// A stand-in row for the redacted first-load placeholder.
    static func mobilePlaceholder(_ index: Int) -> MessageRowModel {
        MessageRowModel(
            id: "placeholder-\(index)", sender: "sender@example.com", senderDisplayName: "Placeholder Sender",
            subject: "Loading the subject line", preview: "Loading the first lines of this message preview",
            category: .personal, categoryLabel: "", isUnread: false, isPinned: false, dateLabel: "00:00", actions: []
        )
    }
}
/// Isolated toolbar `⋯` menu for `MobileMailboxListScreen`: equatable on its visible flags so
/// background refreshes, sync activity, and snapshot updates don't rebuild an open glass `Menu`.
private struct MobileMailboxMoreMenu: View, Equatable {
    let unreadOnly: Bool
    let canMarkAllRead: Bool
    let showsGetMeToZero: Bool
    let allowsMutations: Bool
    let setUnreadOnly: (Bool) -> Void
    let markAllRead: () -> Void
    let openGetMeToZero: () -> Void

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.unreadOnly == rhs.unreadOnly
            && lhs.canMarkAllRead == rhs.canMarkAllRead
            && lhs.showsGetMeToZero == rhs.showsGetMeToZero
            && lhs.allowsMutations == rhs.allowsMutations
    }

    var body: some View {
        Menu {
            Toggle(isOn: Binding(get: { unreadOnly }, set: setUnreadOnly)) {
                Label("Unread Only", systemImage: "line.3.horizontal.decrease")
            }
            Button("Mark All as Read", systemImage: "envelope.open", action: markAllRead)
                .disabled(!canMarkAllRead)
            if showsGetMeToZero {
                Button("Get Me To Zero", systemImage: "checkmark.circle", action: openGetMeToZero)
                    .disabled(!allowsMutations)
                    .accessibilityIdentifier("mailbox.more.getMeToZero")
            }
        } label: {
            Label("More", systemImage: "ellipsis")
        }
        .accessibilityIdentifier("mailbox.toolbar.more")
    }
}

/// The rows a Label or Move sheet acts on.
private struct BatchRows: Identifiable {
    let id = UUID()
    let ids: [String]
}

private struct ListIdentity: Hashable {
    let kind: MobileMailbox
    let scope: MailAccountScope
}

private struct SavedDraftsLoadKey: Equatable {
    let accountID: AccountID?
    let composerOpen: Bool
    let refreshRevision: Int
}

/// A pinned date header's background: clear under the bar's backdrop, a short fade to the list's
/// background, and solid from the title down, so rows pass under the title while the backdrop
/// ends past the bar's buttons with a soft edge instead of the header's top cutting across them.
struct MobileDateHeaderBackdrop: View {
    var body: some View {
        let fill = Color(uiColor: .systemBackground)
        VStack(spacing: 0) {
            Color.clear.frame(height: MailListDateHeaderMetrics.phoneBackdropOverhang)
            LinearGradient(colors: [fill.opacity(0), fill], startPoint: .top, endPoint: .bottom)
                .frame(height: MailListDateHeaderMetrics.phoneBackdropFade)
            fill
        }
        .allowsHitTesting(false)
    }
}
#endif
