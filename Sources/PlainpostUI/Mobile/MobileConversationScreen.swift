#if os(iOS)
import os
import PlainpostAI
import PlainpostCore
import SwiftUI

/// A conversation: newest message first, every message in full (`MobileThreadReader`). A
/// header's name opens that sender's card and its "to …" the People sheet. Two rows of Liquid Glass float over the mail: the reply
/// pill ("↩ ▾ Reply" opens the reply card here,
/// over the keyboard, in place of both rows; ↩ ▾ offers Reply All, Forward and Draft Reply
/// with AI) with ✦ (the conversation's agent chat, in a sheet) at its end; under them one
/// capsule with Mark Unread, Remind Me (snooze, where the Sync Node offers it), Done
/// (Archive), Star and ⌃⌄. The navigation bar's ⋯ has Delete, Move to… and the opened
/// message's other actions. Pulling the conversation down past its top opens Command: every
/// one of those actions in one searchable list, under the conversation.
struct MobileConversationScreen: View {
    @ObservedObject private var actionLayout = MailActionLayoutStore.shared
    @AppStorage(ThreadSummarySetting.key) private var showsSummaryLine = true
    @Environment(\.dynamicTypeSize) private var dynamicTypeSize
    @Environment(\.accessibilityVoiceOverEnabled) private var voiceOverOn
    @State private var showsContact = false
    @State private var showsLabelSheet = false
    /// The summary line was tapped: the chat asks for the full summary once it's up.
    @State private var asksForSummary = false
    let session: MailSession
    let messageID: String
    let orderedMessageIDs: () -> [String]
    /// The list row the conversation was opened from: its sender, date and subject show
    /// while the thread loads.
    let listRow: MessageRowModel?
    let compose: (ComposeRequest) -> Void
    /// The mailbox list under this conversation, if any; an archive folder offers no Archive.
    let openedFrom: MobileMailbox?
    /// Why replies can't be sent while the account is read-only; nil while it's writable.
    let readOnlyReason: String?
    /// Shows Settings ▸ AI; the ✦ chat's Open AI settings closes the sheet first.
    let openAISettings: () -> Void
    let openSettingsSection: (PlainpostSettingsSection) -> Void
    /// The shell's Compose sheet. It opens over the ✦ chat, as it does over Ask Mail.
    let composeSheet: () -> AnyView
    /// The shell's reply card.
    let composeCard: () -> AnyView
    @ObservedObject private var composeCoordinator: ComposeCoordinator
    @ObservedObject private var mailbox: MailboxController
    @ObservedObject private var inboxSnapshot: InboxViewModelSnapshotStore
    @ObservedObject private var translation: ThreadTranslationViewModel
    @ObservedObject private var translationSettings: TranslationLanguageSettingsViewModel
    @ObservedObject private var aiProviderSettings: AIProviderSettingsViewModel
    @ObservedObject private var conversationAI: ConversationAIPaneModel
    /// The message menu's Mark as Spam needs the account's folders, which nothing else may have loaded.
    @ObservedObject private var directory: MailboxDirectoryModel
    /// Whether the thread's invitation cards have a calendar to answer in.
    @ObservedObject private var calendarAccess: MobileCalendarAccess
    @State private var allowsRemoteContent = false
    /// Settings ▸ Privacy: with blocking off, remote images load without asking.
    @AppStorage(PlainpostPrivacyPreference.blockRemoteImagesKey) private var blockRemoteImages = true
    @State private var details: MessageDetails?
    @State private var showsAIPane = false
    @State private var showsMoveSheet = false
    @State private var showsCustomizeActions = false
    @State private var showsCommand = false
    @State private var calendarAccessSheet: CalendarAccessRoute?
    @AppStorage(AfterDonePreference.storageKey) private var afterDone: AfterDonePreference = .next
    @Environment(\.plainpostSettingsHost) private var settingsHost
    /// The message's flag as it was when the screen last looked; the action flips it.
    @State private var isFlagged = false
    @State private var aiPaneDetent: PresentationDetent = .medium
    /// The ✦ chat's height when it opens: all of its empty state, once measured.
    @State private var aiPaneFitHeight: CGFloat = 0

    init(
        session: MailSession,
        messageID: String,
        orderedMessageIDs: @escaping () -> [String],
        listRow: MessageRowModel? = nil,
        compose: @escaping (ComposeRequest) -> Void,
        openedFrom: MobileMailbox? = nil,
        readOnlyReason: String? = nil,
        openAISettings: @escaping () -> Void = {},
        openSettingsSection: @escaping (PlainpostSettingsSection) -> Void = { _ in },
        composeSheet: @escaping () -> AnyView = { AnyView(EmptyView()) },
        composeCard: @escaping () -> AnyView = { AnyView(EmptyView()) }
    ) {
        self.session = session
        self.messageID = messageID
        self.orderedMessageIDs = orderedMessageIDs
        self.listRow = listRow
        self.compose = compose
        self.openedFrom = openedFrom
        self.readOnlyReason = readOnlyReason
        self.openAISettings = openAISettings
        self.openSettingsSection = openSettingsSection
        self.composeSheet = composeSheet
        self.composeCard = composeCard
        _composeCoordinator = ObservedObject(wrappedValue: session.compose)
        _mailbox = ObservedObject(wrappedValue: session.mailbox)
        _inboxSnapshot = ObservedObject(wrappedValue: session.inboxSnapshot)
        _translation = ObservedObject(wrappedValue: session.threadTranslation)
        _translationSettings = ObservedObject(wrappedValue: session.translationSettings)
        _aiProviderSettings = ObservedObject(wrappedValue: session.aiProviderSettings)
        _conversationAI = ObservedObject(wrappedValue: session.conversationAI)
        _directory = ObservedObject(wrappedValue: session.directory)
        _calendarAccess = ObservedObject(wrappedValue: session.calendarAccess)
    }

    /// The loaded thread, once it is this conversation's (the snapshot refreshes after open).
    private var thread: ThreadDetailModel? {
        let thread = inboxSnapshot.model.thread(for: mailbox.selectedDestination)
        return thread.messages.contains { $0.id == messageID } ? thread : nil
    }

    /// This conversation as the ✦ pane sees it, once its thread has loaded.
    private var aiContext: ConversationAIContext? {
        thread.flatMap {
            ConversationAIContext.make(
                selectedMessageID: messageID, thread: $0, replyMessageID: session.compose.aiReplySourceMessageID(in: $0)
            )
        }
    }

    private var translationConfiguration: ThreadTranslationConfiguration {
        let option = translationSettings.selectedOption
        return ThreadTranslationConfiguration(targetLanguageID: option.id, targetLanguageName: option.localizedName)
    }

    /// What translation is prepared for, keyed like the macOS reader: messages, language and provider.
    private var translationPreparationID: ThreadTranslationPreparationID? {
        guard let thread else { return nil }
        let provider = PlainpostRootView.translationProviderIdentity(providerID: aiProviderSettings.selectedProviderID)
        return ThreadTranslationPreparationID(
            orderedMessageIDs: thread.messages.map(\.id),
            orderedSourceFingerprints: thread.messages.map(\.translationSourceFingerprint),
            targetLanguageID: translationConfiguration.targetLanguageID,
            providerID: provider.providerID,
            modelID: provider.modelID
        )
    }

    /// The list this conversation's Archive and Delete act in, if it shows the message.
    private var actionList: MobileMailbox? {
        MobileMailbox.actionList(under: openedFrom, messageID: messageID, listMessageIDs: orderedMessageIDs())
    }
    private var allowsMutations: Bool { session.allowsMailboxMutations() }

    private var replyMenu: ReplyMenuState {
        ReplyMenuState(
            allowsMutations: allowsMutations,
            hasThread: thread != nil,
            aiReplyAvailable: conversationAI.draftAvailability(readOnlyReason: readOnlyReason).isAvailable,
            aiReplySourceMessageID: thread.flatMap { session.compose.aiReplySourceMessageID(in: $0) }
        )
    }

    private func adjacent(_ direction: MailboxController.Direction) -> String? {
        mailbox.adjacentMessageID(direction, in: orderedMessageIDs())
    }

    var body: some View {
        Group {
            if let thread {
                content(thread)
            } else if let listRow {
                loading(listRow)
            } else {
                ProgressView().frame(maxWidth: .infinity, maxHeight: .infinity)
            }
        }
        .onAppear { notificationOpenLogger.notice("reader_appeared loaded=\(thread != nil, privacy: .public)") }
        .onChange(of: thread != nil) { _, loaded in
            if loaded { notificationOpenLogger.notice("reader_thread_loaded") }
        }
        // The reader swaps a message's `cid:` images for its own parts through this.
        .environment(\.inlineImageParts, InlineImagePartsLoader(session))
        .environment(\.messageBodyLoader, MessageBodyLoader(session))
        .environment(\.attachmentPreviewLoader, AttachmentPreviewLoader(load: session.loadAttachmentPreview))
        .environment(\.attachmentOpenState, session.attachmentState)
        .navigationTitle(title)
        .navigationBarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItem(placement: .principal) { senderPill }
            ToolbarItem(placement: .topBarTrailing) { moreMenu }
        }
        .sheet(isPresented: $showsContact) { contactSheet }
        .mobileCommandPalette(isPresented: $showsCommand, commands: { commands }) { commandCard }
        .sheet(isPresented: $showsCustomizeActions) {
            NavigationStack {
                MobileCustomizeActionsScreen()
                    .toolbar {
                        ToolbarItem(placement: .confirmationAction) {
                            Button("Done") { showsCustomizeActions = false }
                                .accessibilityIdentifier("customize.close")
                        }
                    }
            }
        }
        .sheet(isPresented: $showsLabelSheet) {
            MobileLabelSheet(labels: session.messageLabelActions, messageID: messageID, close: { showsLabelSheet = false })
        }
        // The reply card stands in for both glass rows, riding the keyboard. The rows are
        // never up while it is: glass floating over a text field can swallow its edit menu.
        .safeAreaInset(edge: .bottom, spacing: 0) {
            if showsCard, composeCoordinator.cardReply != nil {
                composeCard()
                    .transition(.move(edge: .bottom).combined(with: .opacity))
            } else if thread != nil || listRow != nil {
                VStack(spacing: 10) {
                    if let card = session.autoDraftCard, let thread, allowsMutations {
                        AutoDraftCard(
                            model: card,
                            placement: composeCoordinator.autoDraftPlacement(in: thread),
                            edit: { editAutoDraft(in: thread) }
                        )
                        .padding(.horizontal, 16)
                    }
                    glassControls
                }
            }
        }
        .modifier(ThreadDraftOfferRefresh(compose: composeCoordinator, markers: session.replyDrafts, thread: thread))
        // The card under the conversation is for its last message only.
        .onChange(of: thread?.messages.last?.id, initial: true) { _, last in session.autoDraftCard?.show(messageID: last) }
        // Back from a conversation pushed over this one: the card is this one's again.
        .onAppear { session.autoDraftCard?.show(messageID: thread?.messages.last?.id) }
        .animation(.snappy(duration: 0.28), value: showsCard)
        // Leaving the conversation, or moving to its neighbour, closes its card; what was
        // written stays in Drafts.
        .onChange(of: messageID) { _, _ in composeCoordinator.closeCard() }
        .sheet(item: $details) { MessageDetailsSheet(details: $0) }
        .sheet(item: $calendarAccessSheet) { route in
            if let copy = CalendarAccessCopy(route: route, host: settingsHost, authority: session.calendarAccess.authority) {
                CalendarAccessSheet(copy: copy, perform: performCalendarAccess)
                    .presentationDetents([.medium])
            }
        }
        .sheet(isPresented: $showsMoveSheet) {
            MoveToFolderSheet(
                folders: session.moveDestinations(
                    forMessageID: messageID, excluding: session.menuMailboxPath(of: messageID, shownIn: actionShownIn)
                ),
                choose: { folder in
                    session.actions.perform(.move(to: folder.path), messageID: messageID, shownIn: actionShownIn, scope: .reader)
                }
            )
        }
        .task(id: messageID) {
            isFlagged = session.isMessageFlagged(messageID)
            session.markReminderSeen(messageID)
        }
        .sheet(isPresented: $showsAIPane, onDismiss: aiPaneDidClose) { aiPane }
        // While the ✦ chat is up, Compose opens over it, not over the mail.
        .onChange(of: showsAIPane) { _, shows in
            session.isConversationChatPresented = shows
            if shows, asksForSummary {
                asksForSummary = false
                session.conversationChat.askForSummary()
            }
        }
        // The chat follows this conversation. The old pane's model still names the source
        // language for the translation pill.
        .onChange(of: aiContext, initial: true) { _, context in
            conversationAI.setConversation(context)
            session.conversationChat.follow(context.map(AgentChatModel.scope(for:)))
        }
        .onAppear { directory.setVisible(true, host: .conversation) }
        // Leaving the conversation clears the old pane's model and ends the chat's turn.
        .onDisappear {
            session.autoDraftCard?.hide(ifShowing: thread?.messages.last?.id)
            composeCoordinator.closeCard()
            directory.setVisible(false, host: .conversation)
            conversationAI.leave(messageID: messageID)
            session.conversationChat.stop()
            session.isConversationChatPresented = false
        }
        .task(id: translationPreparationID) {
            guard let thread else { return }
            await translation.prepare(messages: thread.messages, configuration: translationConfiguration)
        }
        #if DEBUG
        // Regression test hook: simulates background sync / snapshot refreshes while a conversation
        // menu is open so UI tests can verify that presented menus stay responsive.
        .task {
            guard let ms = ProcessInfo.processInfo.environment["PLAINPOST_UI_TEST_CONVERSATION_REPROJECT_MS"].flatMap(Int.init),
                  ms > 0 else { return }
            while !Task.isCancelled {
                try? await Task.sleep(for: .milliseconds(ms))
                inboxSnapshot.reproject()
            }
        }
        #endif
    }

    /// Remote images load once the user shows them here, or always when blocking is off.
    private var loadsRemoteContent: Bool { allowsRemoteContent || !blockRemoteImages }

    private var title: String {
        guard let count = thread?.messages.count ?? listRow?.threadMessageCount, count > 1 else { return "" }
        return "\(count) Messages"
    }

    private var aiPane: some View {
        MobileAgentChatSheetContent(
            chat: session.conversationChat,
            compose: session.compose,
            session: session,
            close: { showsAIPane = false },
            composeSheet: composeSheet
        )
            .modifier(MobileAgentChatFitDetents(selection: $aiPaneDetent, fitHeight: $aiPaneFitHeight))
            .onAppear {
                session.attachAgentChat()
                // Back on a lower conversation screen, the chat may still be scoped to another.
                session.conversationChat.follow(aiContext.map(AgentChatModel.scope(for:)))
                session.conversationChat.openSettings = AgentChatModel.settingsAction(
                    closeChat: { showsAIPane = false }, openSettings: openAISettings
                )
                // Translate changes the mail under the sheet, so the sheet closes to show it.
                session.conversationChat.translateConversation = { [session] in
                    guard session.translateOpenConversation() else { return false }
                    showsAIPane = false
                    return true
                }
                // Show in Mailbox leaves the chat: it closes, then shows the message.
                session.conversationChat.showSourceInMailbox = { showInMailbox($0) }
            }
    }

    /// Show in Mailbox from the ✦ chat. The chat closes. A message of this thread is selected
    /// here, in place, the way ⌃⌄ opens a neighbour; any other message opens in the mailbox.
    private func showInMailbox(_ source: PresentedSource) {
        showsAIPane = false
        if source.isIn(thread), case let .reader(_, returnContext) = mailbox.mailboxNavigation.route {
            session.openMailboxMessage(source.messageID, destination: mailbox.selectedDestination, from: returnContext)
        } else {
            session.showAskMailMessage(source.messageID, mailboxPath: source.mailboxPath ?? "INBOX")
        }
    }

    /// Closing the chat cancels its pending confirmations and closes its reader.
    private func aiPaneDidClose() {
        session.conversationChat.stop()
        session.conversationChat.closeSource()
        aiPaneDetent = MobileAgentChatFitDetents.fit(aiPaneFitHeight)
    }

    private func content(_ thread: ThreadDetailModel) -> some View {
        // The Mac's reader is built the same way: the cards when the device calendar hosts them.
        ThreadInvitationReaderHost(session: session, authority: calendarAccess.authority, availability: calendarAccess.availability) { invitations in
            reader(thread, invitations: invitations)
        }
        .task {
            calendarAccess.isGoogleAccount = settingsHost.calendarGoogleConsent?.isGoogleAccount
            await calendarAccess.prepareForInvitations()
        }
    }

    private func reader(_ thread: ThreadDetailModel, invitations: ThreadInvitationViewModel?) -> some View {
        let blocked = Set(thread.messages.flatMap(\.blockedRemoteImageURLs)).count
        return MobileThreadReader(
            thread: thread,
            displayedBody: { translation.displayedBody(for: $0) },
            allowsRemoteContent: loadsRemoteContent,
            openAttachment: session.openAttachment,
            // The opened message's actions are in the navigation bar's ⋯, so the messages
            // carry no "…" of their own.
            ownAddresses: session.menuOwnAddresses,
            // Not while the reply card is up: a drag there lowers its keyboard.
            pull: MobilePullHandler(menu: MobilePullMenu(actions: [.command]), isEnabled: !showsCard) { _ in
                MobileCommandPresentation.present($showsCommand)
            },
            invitations: invitations,
            showInCalendar: { calendarAccess.show($0) }
        ) {
            // The AI lines, one close under the other, in one style and one motion.
            VStack(alignment: .leading, spacing: 0) {
                threadSummaryLine(thread)
                TranslationStatusLine(
                    translation: translation,
                    sourceLanguageName: conversationAI.sourceLanguageName
                )
            }
            if let code = thread.verificationCode {
                VerificationCodeBanner(code: code)
                    .id(code)
            }
            if blocked > 0, !loadsRemoteContent {
                RemoteImagesBanner(blockedCount: blocked, showImages: { allowsRemoteContent = true })
            }
        } subjectLines: {
            // What the conversation is (reminder, Done or its folder, labels, Muted), under the
            // subject as the Mac shows it; nothing without any.
            ConversationStateLine(
                session: session, messageID: messageID, shownIn: actionShownIn,
                labelTitles: inboxSnapshot.model.rows(for: mailbox.selectedDestination).first { $0.id == messageID }?.labelTitles
                    ?? listRow?.labelTitles,
                actions: stateActions
            )
        }
        // A header's name opens that sender's card; its "to …" everyone on the message.
        .mobileMessagePeople(session: session, open: openContactConversation, unsubscribe: unsubscribe)
        // The pull has no VoiceOver gesture; with VoiceOver on, Command is an action instead.
        // Only then: an action here lands on every text in the reader.
        .accessibilityActions {
            if voiceOverOn {
                Button("Command") { MobileCommandPresentation.present($showsCommand) }
            }
        }
    }

    @ViewBuilder
    private func threadSummaryLine(_ thread: ThreadDetailModel) -> some View {
        if let summaries = session.threadSummaries {
            let latest = thread.messages.last?.id
            let context = latest.flatMap { PlainpostRootView.askMailContext(selectedMessageID: $0, thread: thread) }
            ThreadSummaryStatusLine(
                summaries: summaries,
                openSummary: {
                    asksForSummary = true
                    showsAIPane = true
                }
            )
            .task(id: ThreadSummaryLoadKey(
                conversationKey: context?.conversationKey, messageIDs: thread.messages.map(\.id),
                providerID: session.aiProviderSettings.selectedProviderID, settingIsOn: showsSummaryLine,
                languageID: translationSettings.selectedLanguageID
            )) {
                guard showsSummaryLine, let latest, let context else {
                    summaries.clear()
                    return
                }
                await summaries.load(
                    threadKey: context.conversationKey, threadID: thread.messages.last?.sourceThreadID,
                    latestMessageID: MessageID(latest)
                )
            }
        }
    }

    /// The sender Unsubscribe would act for; nil where it isn't offered.
    private var unsubscribeSender: String? {
        openedSender.flatMap(session.unsubscribeSender(for:))
    }

    private func beginUnsubscribe() {
        guard let openedSender else { return }
        session.beginUnsubscribe(for: openedSender)
    }

    /// Unsubscribe on a person's card, where it is offered.
    private func unsubscribe(_ person: ContactPaneSender) -> (() -> Void)? {
        session.unsubscribeSender(for: person).map { _ in { session.beginUnsubscribe(for: person) } }
    }

    /// A conversation from a contact card's Recent Conversations.
    private func openContactConversation(_ row: MessageRowModel) {
        session.search.open(MessageID(row.id), closesSearch: false)
    }

    /// The opened message's sender, whose card the pill opens.
    private var openedSender: ContactPaneSender? {
        pillSender.map { sender in
            let address = MailSenderDisplay.address(sender.address)
            return ContactPaneSender(
                messageID: messageID, address: address, displayName: sender.name,
                isOwn: session.menuOwnAddresses.contains(MailContact.normalizedEmail(address))
            )
        }
    }

    /// Who the conversation is with, in the top bar: a tap opens their card.
    @ViewBuilder
    private var senderPill: some View {
        if let sender = pillSender {
            Button { showsContact = true } label: {
                HStack(spacing: 8) {
                    MailSenderAvatar(sender: MailSenderDisplay.address(sender.address), displayName: sender.name, size: 28)
                        .accessibilityHidden(true)
                    // A bar's text can't grow: at accessibility sizes the avatar stands for it,
                    // and the name is under the subject anyway.
                    if !dynamicTypeSize.isAccessibilitySize {
                        Text(MailRowText(sender: sender.address, senderDisplayName: sender.name, subject: "", preview: "").sender)
                            .font(.subheadline.weight(.medium))
                            .lineLimit(1)
                    }
                }
                .padding(.leading, 4)
                .padding(.trailing, 12)
                .frame(minHeight: 44)
                .contentShape(Capsule())
            }
            .buttonStyle(.plain)
            .accessibilityLabel(MailRowText(sender: sender.address, senderDisplayName: sender.name, subject: "", preview: "").sender)
            .accessibilityHint("Opens their contact card")
            .accessibilityIdentifier("conversation.sender-pill")
        }
    }

    private var pillSender: (address: String, name: String?)? {
        if let message = openedMessage ?? thread?.messages.last { return (message.sender, message.senderDisplayName) }
        return listRow.map { ($0.sender, $0.senderDisplayName) }
    }

    @ViewBuilder
    private var contactSheet: some View {
        if let person = openedSender {
            MobileContactSheet(
                session: session, person: person,
                open: { row in
                    showsContact = false
                    openContactConversation(row)
                },
                unsubscribe: unsubscribe(person).map { begin in
                    {
                        showsContact = false
                        begin()
                    }
                },
                close: { showsContact = false }
            )
        }
    }

    /// The opened message's menu entries for ⋯, without Reply, Reply All and Forward (the
    /// reply pill has those) or Snooze (the capsule's Remind Me).
    private var openedMessageMenu: (message: ThreadMessageModel, entries: [MessageMenuEntry])? {
        guard let message = openedMessage else { return nil }
        let entries = session.messageMenuEntries(for: message, shownIn: shownIn(message))
            .filter { $0.group != .respond && $0.group != .snooze }
            .filter { entry in
                actionLayout.layout.overflow.contains(.spam) || (entry.action != .markAsSpam && entry.action != .markNotSpam)
            }
        return entries.isEmpty ? nil : (message, entries)
    }

    private var menuHost: MessageMenuHost {
        MessageMenuHost(compose: { compose($0) }, showDetails: { details = $0 })
    }

    /// The opened message is shown from this screen's list; another message of the thread is
    /// filed where it is, which the session looks up.
    private func shownIn(_ message: ThreadMessageModel) -> String? {
        message.id == messageID ? actionList?.shownMailboxPath : nil
    }

    /// The row's header and subject, laid out as the loaded message's, over a spinner for the body.
    private func loading(_ row: MessageRowModel) -> some View {
        let header = ThreadMessageModel(
            id: messageID,
            sender: row.sender,
            senderDisplayName: row.senderDisplayName,
            dateLabel: row.readerDateLabel,
            body: .plainText("")
        )
        return ScrollView {
            VStack(alignment: .leading, spacing: 12) {
                MobileThreadMessage(
                    message: header,
                    subject: row.subject.isEmpty ? "(No subject)" : row.subject,
                    displayedBody: header.renderedBodySnapshot,
                    allowsRemoteContent: false,
                    bodyIsLoading: true,
                    openAttachment: session.openAttachment
                )
            }
            .padding(.horizontal, 16)
            .padding(.bottom, 8)
        }
    }

    private var showsCard: Bool {
        composeCoordinator.isPresented && composeCoordinator.embeddedStyle == .card
    }

    /// The Auto Draft's Edit: the reply card with the chosen text. Once the card has it, the draft
    /// is used up; if the card didn't open, the Auto Draft stays.
    private func editAutoDraft(in thread: ThreadDetailModel) {
        guard let card = session.autoDraftCard, let last = thread.messages.last?.id,
              let recipient = SourceVerifiedReplyTarget.recipient(selectedMessageID: last, thread: thread) else { return }
        Task {
            try? await card.edit { body in
                await composeCoordinator.requestCard(autoDraft: body, messageID: last, recipient: recipient) == .embedded
            }
        }
    }

    private func replyInCard(_ mode: ComposeCoordinator.ReplyMode, draftingWithAI: Bool = false) {
        Task { await composeCoordinator.requestCard(mode, messageID: messageID, draftingWithAI: draftingWithAI) }
    }

    /// The two glass rows: the reply pill and ✦; then the action capsule. No Compose here (a
    /// new message starts from the lists): in Superhuman this spot is a team comment.
    private var glassControls: some View {
        GlassEffectContainer(spacing: 10) {
            VStack(spacing: 10) {
                replyPill
                actionCapsule
            }
        }
        .padding(.horizontal, 16)
        .padding(.bottom, 8)
    }

    /// "↩ ▾ Reply" on glass: a tap opens the reply card; ↩ ▾ offers Reply, Reply All, Forward
    /// and Draft Reply with AI. Read-only mail disables the replies, not ↩ ▾. ✦ sits at its end.
    private var replyPill: some View {
        let menu = replyMenu
        return HStack(spacing: 0) {
            MobileConversationReplyMenu(
                allowsReplies: menu.allowsReplies,
                offersReplyAll: session.offersReplyAll(toMessageID: messageID, in: thread),
                showsDraftReplyWithAI: menu.showsDraftReplyWithAI,
                allowsDraftReplyWithAI: menu.allowsDraftReplyWithAI,
                rowHeight: Self.rowHeight,
                reply: { mode, draftingWithAI in replyInCard(mode, draftingWithAI: draftingWithAI) }
            )
            .equatable()
            // With a draft in the conversation (saved in Drafts, or another device's or app's on the
            // server) the pill shows it and a tap continues it in the reply card, as the Mac's pill does.
            let draft = draftOffer
            let content = replyPillContent(draft: draft)
            Button {
                if let draft, let thread {
                    Task { await composeCoordinator.continueDraft(draft, in: thread) }
                } else {
                    replyInCard(.reply)
                }
            } label: {
                ReplyPillText(content: content)
                    .frame(maxWidth: .infinity, minHeight: Self.rowHeight, alignment: .leading)
                    .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .disabled(!menu.allowsReplies)
            .accessibilityLabel(content.isDraft ? "Continue Draft" : "Reply")
            .accessibilityValue(content.isDraft ? content.text : "")
            .accessibilityIdentifier("conversation.toolbar.reply")
            aiButton
                .padding(.trailing, 5)
        }
        .glassEffect(.regular.interactive(), in: Capsule())
    }

    /// The conversation's saved draft, which the pill shows and continues.
    private var draftOffer: ComposeCoordinator.DraftOffer? {
        guard let thread, allowsMutations, let offer = composeCoordinator.draftOffer(in: thread), offer.isSaved else { return nil }
        return offer
    }

    /// The Mac pill's copy: the draft, else "Reply to Priya Shah…" (a tap replies to the opened message).
    private func replyPillContent(draft: ComposeCoordinator.DraftOffer?) -> ReplyPillContent {
        let message = thread?.messages.first { $0.id == messageID }
        return ReplyPillModel.content(recipientName: message.map(ReplyPillModel.recipientName(for:)), replyGoesToAll: false, draft: draft)
    }

    /// ✦: the conversation's agent chat, in a sheet. A tinted circle at the pill's end.
    private var aiButton: some View {
        Button { showsAIPane = true } label: {
            Image(systemName: "sparkles")
                .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.l, weight: .medium))
                .foregroundStyle(.white)
                .frame(width: Self.rowHeight - 10, height: Self.rowHeight - 10)
                .background(Circle().fill(PlainpostTokens.Palette.accent))
                .contentShape(Circle())
        }
        .buttonStyle(.plain)
        .opacity(thread == nil ? 0.5 : 1)
        .disabled(thread == nil)
        .accessibilityLabel("Conversation AI")
        .accessibilityIdentifier("conversation.toolbar.ai")
    }

    /// The bar's actions, as Customize Actions orders them, and the fixed ⌃⌄ menu, in one glass capsule.
    /// Equatable so background snapshot, sync, or translation updates while ⌃⌄ is open do not
    /// rebuild the presented UIMenu (which on iOS 26 restarts its glass animation and swallows taps).
    private var actionCapsule: some View {
        let context = triageContext
        let remind = remindEntry
        let items = barItems(in: context, remind: remind)
        let overflow = overflowItems(in: context, remind: remind)
        return MobileConversationActionCapsule(
            barItems: items,
            isFlagged: isFlagged,
            remindDisabledReason: remind?.disabledReason,
            overflowItems: overflow,
            rowHeight: Self.rowHeight,
            runBarAction: { run($0) },
            runOverflowItem: { runOverflowCommand(id: $0) },
            customizeActions: { showsCustomizeActions = true }
        )
        .equatable()
    }

    /// The saved bar as it resolves here (`ConversationActionBar`, the Mac header's too): Remind Me
    /// only where the account offers it, Done not inside an archive folder.
    private func barItems(in context: MailActionContext, remind: MessageMenuEntry?) -> [ConversationActionBarItem] {
        ConversationActionBar.items(
            actionLayout.layout.bar, in: context,
            isOffered: { $0 != .remindMe || remind != nil },
            isEnabled: { action in
                switch action {
                case .remindMe: remind?.isEnabled ?? false
                case .done: notDone(in: context) != nil || offersDone
                default: session.conversationActionCanAct(action, messageID: messageID, shownIn: actionShownIn)
                }
            }
        )
    }

    /// What the state line's chips do here: Remind Me's sheet, the Move and Label sheets, Unmute.
    private var stateActions: ConversationStateActions {
        ConversationStateActions(
            changeReminder: { run(.remindMe) },
            removeReminder: { session.removeConversationReminder(messageID: messageID) },
            move: { showsMoveSheet = true },
            labels: { showsLabelSheet = true },
            unmute: { if triageContext.isMuted { perform(.mute) } }
        )
    }

    /// The bar's identifiers, as the iPhone's UI tests know them.
    static func barIdentifier(_ action: MailTriageAction) -> String {
        switch action {
        case .markUnread: "conversation.toolbar.mark-unread"
        case .remindMe: "conversation.toolbar.remind"
        default: "conversation.toolbar.\(action.rawValue)"
        }
    }

    /// A bar action: Done's own (the next conversation after it), Mark Unread's and Star's; the
    /// rest as ⌃⌄ runs them.
    private func run(_ action: MailTriageAction) {
        switch action {
        case .markUnread: markUnread()
        case .remindMe:
            if let message = openedMessage {
                session.performMenuAction(.snooze, on: message, shownIn: shownIn(message), host: menuHost)
            }
        case .done: if notDone(in: triageContext) != nil { perform(.done) } else { done() }
        case .star: toggleStar()
        case .move, .label, .trash, .spam, .mute: perform(action)
        }
    }

    /// What this conversation offers, from the list under it, as the Mac's header resolves it
    /// (`conversationActionContext`). The reader has read it, so Mark Unread.
    private var triageContext: MailActionContext {
        let listRole: MailboxFolder.Role? = switch actionList {
        case let .folder(ref)?: ref.role
        case .done?: .archive
        default: nil
        }
        return session.conversationActionContext(
            messageID: messageID, shownIn: actionShownIn, listRole: listRole,
            isUnread: false, isFlagged: isFlagged, trashOffersDeletePermanently: true
        )
    }

    /// Done on mail that's already Done: Not done.
    private func notDone(in context: MailActionContext) -> MailResolvedAction? {
        guard context.folderRole == .archive else { return nil }
        return MailTriageAction.done.resolve(in: context)
    }

    /// An action from the bar or ⋯ that isn't one of the bar's own defaults.
    private func perform(_ action: MailTriageAction) {
        switch action {
        case .move:
            showsMoveSheet = true
        case .label:
            showsLabelSheet = true
        default:
            if let resolved = action.resolve(in: triageContext) {
                session.performTriage(resolved, messageID: messageID, shownIn: actionShownIn, scope: .reader)
            }
        }
    }

    /// The overflow menu's value descriptors, in catalogue order.
    private func overflowItems(in context: MailActionContext, remind: MessageMenuEntry?) -> [MobileConversationOverflowItem] {
        actionLayout.layout.overflow.flatMap { triageCommands($0, in: context, remind: remind) }.map { command in
            MobileConversationOverflowItem(
                id: command.id,
                title: command.title,
                systemImage: command.systemImage,
                isEnabled: command.isEnabled,
                isDestructive: command.isDestructive,
                accessibilityID: command.accessibilityID ?? command.id
            )
        }
    }

    /// Runs the chosen ⌃⌄ menu item against live screen state.
    private func runOverflowCommand(id: String) {
        let context = triageContext
        let remind = remindEntry
        let commands = actionLayout.layout.overflow.flatMap { triageCommands($0, in: context, remind: remind) }
        commands.first { $0.id == id }?.run()
    }

    /// One catalogue action, as ⌃⌄ and Command offer it: none where it isn't offered (Remind Me
    /// before the thread loads), and one per removal for Trash.
    private func triageCommands(
        _ action: MailTriageAction,
        in context: MailActionContext? = nil,
        remind: MessageMenuEntry? = nil
    ) -> [MobileCommand] {
        let resolvedContext = { context ?? triageContext }
        switch action {
        case .markUnread:
            return [MobileCommand(.markUnread, legacyID: "markUnread", isEnabled: allowsMutations, run: markUnread)]
        case .remindMe:
            guard let remind = remind ?? remindEntry, let message = openedMessage else { return [] }
            return [MobileCommand(.snooze, legacyID: "remindMe", isEnabled: remind.isEnabled) {
                session.performMenuAction(.snooze, on: message, shownIn: shownIn(message), host: menuHost)
            }]
        case .done:
            if let notDone = notDone(in: resolvedContext()) {
                return [MobileCommand(notDone.command, legacyID: "done", isEnabled: allowsMutations) { perform(.done) }]
            }
            return [MobileCommand(.archive, legacyID: "done", isEnabled: offersDone, run: done)]
        case .star:
            return [MobileCommand(isFlagged ? .unflag : .flag, legacyID: "star", isEnabled: allowsMutations, run: toggleStar)]
        case .move:
            return [MobileCommand(.move, legacyID: "move", isEnabled: allowsMutations) { perform(.move) }]
        case .label:
            return [MobileCommand(.labelAdd, legacyID: action.rawValue, isEnabled: allowsMutations) { perform(action) }]
        case .mute:
            // Unmute for a muted conversation, as the Mac's ⇧M toggles it.
            let resolved = action.resolve(in: resolvedContext())
            return [MobileCommand(resolved?.command ?? .mute, legacyID: action.rawValue, isEnabled: resolved != nil && allowsMutations) {
                perform(action)
            }]
        case .trash:
            return moreRemovals.map { removal in
                MobileCommand(
                    id: removal.command.rawValue,
                    title: actionList?.removalTitle(for: removal) ?? MailRemovalPolicy.title(for: removal),
                    systemImage: MailRemovalPolicy.systemImage(for: removal),
                    isEnabled: allowsMutations, isDestructive: true, accessibilityID: "delete"
                ) {
                    session.actions.perform(removal, messageID: messageID, shownIn: actionShownIn, scope: .reader)
                }
            }
        case .spam:
            let resolved = action.resolve(in: resolvedContext())
            return [MobileCommand(resolved?.command ?? .spam, legacyID: "spam", isEnabled: resolved != nil && allowsMutations) {
                perform(.spam)
            }]
        }
    }

    // MARK: Command

    /// Everything this conversation offers in its bars and menus, in one list: the chat, the
    /// replies, the catalogue's triage actions, Unsubscribe and New Event, the opened message's
    /// own actions, then New Message and Customize Actions.
    private var commands: [MobileCommand] {
        let menu = replyMenu
        var list = [
            MobileCommand(id: "askAI", title: "Ask AI", systemImage: "sparkles", isEnabled: thread != nil, keywords: ["chat"]) {
                showsAIPane = true
            },
        ]
        if menu.showsDraftReplyWithAI {
            list.append(MobileCommand(
                id: "draftReplyWithAI", title: "Draft Reply with AI", systemImage: "wand.and.sparkles",
                isEnabled: menu.allowsDraftReplyWithAI, keywords: ["write with AI"]
            ) { replyInCard(.reply, draftingWithAI: true) })
        }
        list.append(MobileCommand(.reply, legacyID: "reply", isEnabled: menu.allowsReplies) { replyInCard(.reply) })
        if session.offersReplyAll(toMessageID: messageID, in: thread) {
            list.append(MobileCommand(.replyAll, legacyID: "replyAll", isEnabled: menu.allowsReplies) { replyInCard(.replyAll) })
        }
        list.append(MobileCommand(.forward, legacyID: "forward", isEnabled: menu.allowsReplies) { replyInCard(.forward) })
        list += MailTriageAction.allCases.flatMap { triageCommands($0) }
        if unsubscribeSender != nil {
            list.append(MobileCommand(id: "unsubscribe", title: "Unsubscribe", systemImage: "envelope.badge.minus", run: beginUnsubscribe))
        }
        list.append(MobileCommand(id: "newEvent", title: "New Event", systemImage: "calendar.badge.plus", keywords: ["calendar"]) {
            beginEvent()
        })
        if session.threadSummaries != nil, thread != nil {
            list.append(MobileCommand(id: "summarize", title: "Summarize Conversation", systemImage: "text.append") {
                asksForSummary = true
                showsAIPane = true
            })
        }
        list += messageMenuCommands
        list.append(MobileCommand(id: "newMessage", title: "New Message", systemImage: "square.and.pencil", isEnabled: allowsMutations,
                                  keywords: ["compose"]) { compose(.new) })
        list.append(MobileCommand(id: "customizeActions", title: "Customize Actions", systemImage: "gearshape") {
            showsCustomizeActions = true
        })
        return list
    }

    /// The opened message's own menu entries, less what Command lists already (the replies,
    /// Remind Me, spam); submenus open out ("Block Sender: …", "Quick Reply: …").
    private var messageMenuCommands: [MobileCommand] {
        guard let message = openedMessage else { return [] }
        let address = MailSenderDisplay.address(message.sender)
        let entries = session.messageMenuEntries(for: message, shownIn: shownIn(message))
            .filter { ![.respond, .snooze, .spam].contains($0.group) }
            .flatMap { $0.children.isEmpty ? [$0] : $0.children }
        return entries.compactMap { entry in
            guard let action = entry.action else { return nil }
            let title = switch entry.id {
            case "block-sender": "Block Sender: \(address)"
            case "block-domain": "Block Domain: \(address.split(separator: "@").last.map(String.init) ?? address)"
            default: entry.group == .quickReply ? "Quick Reply: \(entry.title)" : entry.title
            }
            return MobileCommand(id: "message.\(entry.id)", title: title, systemImage: entry.systemImage, isEnabled: entry.isEnabled) {
                session.performMenuAction(action, on: message, shownIn: shownIn(message), host: menuHost)
            }
        }
    }

    /// The conversation above its Command, as its list row reads.
    @ViewBuilder
    private var commandCard: some View {
        if let sender = pillSender {
            let summary: String? = if case let .text(text)? = session.threadSummaries?.line { text } else { nil }
            MobileCommandConversationCard(
                sender: MailRowText(sender: sender.address, senderDisplayName: sender.name, subject: "", preview: "").sender,
                date: openedMessage?.dateLabel ?? listRow?.dateLabel ?? "",
                subject: (thread?.subject ?? listRow?.subject).flatMap { $0.isEmpty ? nil : $0 } ?? "(No subject)",
                summary: summary
            )
        }
    }

    /// ⋯ in the navigation bar: Unsubscribe, New Event, then the opened message's own actions.
    /// The triage actions the bar doesn't hold are in its ⌃⌄.
    private var moreMenu: some View {
        let menu = openedMessageMenu
        return MobileConversationMoreMenu(
            showsUnsubscribe: unsubscribeSender != nil,
            entries: menu?.entries ?? [],
            unsubscribe: beginUnsubscribe,
            newEvent: beginEvent,
            performEntry: { action in
                guard let message = openedMessage else { return }
                session.performMenuAction(action, on: message, shownIn: shownIn(message), host: menuHost)
            }
        )
        .equatable()
    }

    private static let rowHeight: CGFloat = 54

    // MARK: Actions

    /// The form with this conversation's people and subject, or what is in the way.
    private func beginEvent() {
        let messageID = messageID
        Task {
            session.calendarAccess.isGoogleAccount = settingsHost.calendarGoogleConsent?.isGoogleAccount
            let route = await session.calendarAccess.beginEvent { session.conversationEventStart(messageID: messageID) }
            calendarAccessSheet = route == .ready ? nil : route
        }
    }

    private func performCalendarAccess(_ action: CalendarAccessCopy.Action) {
        calendarAccessSheet = nil
        CalendarAccessCopy.perform(action, host: settingsHost, openSettings: openSettingsSection, retry: beginEvent)
    }

    private var openedMessage: ThreadMessageModel? {
        thread?.messages.first { $0.id == messageID }
    }

    /// Snooze, which the capsule shows as Remind Me: nil where it's hidden (Direct accounts,
    /// a Node without it), disabled with its reason while read-only or unreachable.
    private var remindEntry: MessageMenuEntry? {
        guard let message = openedMessage else { return nil }
        return session.messageMenuEntries(for: message, shownIn: shownIn(message)).first { $0.action == .snooze }
    }

    /// The copy an action here touches: the list's, or the message's own for Starred and for
    /// a conversation that isn't on the list under it.
    private var actionShownIn: String? { actionList?.shownMailboxPath }

    /// The removals this conversation offers, primary first.
    private var removals: [InboxMailAction] {
        let primary = session.removalAction(forMessageID: messageID)
        return actionList?.removalActions(primary: primary, offersPermanentDelete: session.offersPermanentDelete)
            ?? [primary, MailRemovalPolicy.secondaryAction(for: primary)]
    }

    /// The removals ⋯ offers: all but Archive, which is Done.
    private var moreRemovals: [InboxMailAction] { removals.filter { $0 != .archive } }

    /// Done archives: not offered inside an archive folder, or for mail already filed there.
    private var offersDone: Bool {
        guard allowsMutations, removals.contains(.archive) else { return false }
        guard let accountID = session.menuAccount(forMessageID: messageID)?.id,
              let path = session.menuMailboxPath(of: messageID, shownIn: actionShownIn) else { return true }
        return directory.role(ofPath: path, forAccount: accountID) != .archive
    }

    /// Done: archives the conversation, then opens the next one on the list, or goes back to
    /// the list after the last. A starred conversation keeps its star (and its Starred row).
    private func done() {
        let next = afterDone == .list ? nil : adjacent(.next)
        let returnContext: MailboxListContext? = if case let .reader(_, context) = mailbox.mailboxNavigation.route {
            context
        } else { nil }
        session.actions.perform(.archive, messageID: messageID, shownIn: actionShownIn, scope: .reader)
        if let next, let returnContext {
            session.openMailboxMessage(next, destination: mailbox.selectedDestination, from: returnContext)
        }
    }

    /// Mark Unread: the conversation goes back to unread and the list shows again, so it isn't
    /// read again here.
    private func markUnread() {
        session.actions.perform(.markUnread, messageID: messageID, shownIn: actionShownIn)
        mailbox.returnToList()
    }

    private func toggleStar() {
        session.actions.perform(isFlagged ? .unflag : .flag, messageID: messageID, shownIn: actionShownIn)
        isFlagged.toggle()
    }
}

/// One item in the conversation's ⌃⌄ overflow menu, as an Equatable descriptor so background
/// updates to `MobileConversationScreen` never rebuild a presented menu whose items didn't change.
struct MobileConversationOverflowItem: Equatable, Identifiable, Sendable {
    let id: String
    let title: String
    let systemImage: String
    let isEnabled: Bool
    let isDestructive: Bool
    let accessibilityID: String
}

/// The bottom action capsule and its ⌃⌄ overflow menu. Conforming to `Equatable` (ignoring
/// action closures) keeps SwiftUI from re-evaluating the `Menu` and restarting its iOS 26 glass
/// presentation while unrelated screen state (sync, snapshot refresh, translation) updates.
private struct MobileConversationActionCapsule: View, Equatable {
    let barItems: [ConversationActionBarItem]
    let isFlagged: Bool
    let remindDisabledReason: String?
    let overflowItems: [MobileConversationOverflowItem]
    let rowHeight: CGFloat
    let runBarAction: (MailTriageAction) -> Void
    let runOverflowItem: (String) -> Void
    let customizeActions: () -> Void

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.barItems == rhs.barItems
            && lhs.isFlagged == rhs.isFlagged
            && lhs.remindDisabledReason == rhs.remindDisabledReason
            && lhs.overflowItems == rhs.overflowItems
            && lhs.rowHeight == rhs.rowHeight
    }

    var body: some View {
        HStack(spacing: 0) {
            ForEach(barItems) { item in
                let tint: Color? = item.isActive ? MailboxRowStyle.starColor : item.isPrimary && item.isEnabled ? PlainpostTokens.Palette.accent : nil
                Button {
                    runBarAction(item.action)
                } label: {
                    Image(systemName: item.systemImage)
                        .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xl, weight: item.isPrimary ? .semibold : .regular))
                        .foregroundStyle(tint.map(AnyShapeStyle.init) ?? AnyShapeStyle(.primary))
                        .frame(maxWidth: .infinity, minHeight: rowHeight)
                        .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .accessibilityLabel(item.title)
                .accessibilityIdentifier(MobileConversationScreen.barIdentifier(item.action))
                .disabled(!item.isEnabled)
                .accessibilityValue(item.action == .star ? (isFlagged ? "Starred" : "Not starred") : "")
                .accessibilityHint(item.action == .remindMe ? (remindDisabledReason ?? "") : "")
            }
            Menu {
                ForEach(overflowItems) { item in
                    Button(item.title, systemImage: item.systemImage, role: item.isDestructive ? .destructive : nil) {
                        runOverflowItem(item.id)
                    }
                    .disabled(!item.isEnabled)
                    .accessibilityIdentifier("conversation.more.\(item.accessibilityID)")
                }
                Divider()
                Button("Customize Actions", systemImage: "gearshape", action: customizeActions)
                    .accessibilityIdentifier("conversation.more.customize")
            } label: {
                // The stacked ⌃⌄ glyph, both chevrons in the bar's icon colour.
                VStack(spacing: 3) {
                    Image(systemName: "chevron.up")
                    Image(systemName: "chevron.down")
                }
                .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.m, weight: .semibold))
                .foregroundStyle(.primary)
                .frame(maxWidth: .infinity, minHeight: rowHeight)
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityLabel("More Actions")
            .accessibilityIdentifier("conversation.toolbar.actions")
        }
        .frame(height: rowHeight)
        .glassEffect(.regular.interactive(), in: Capsule())
    }
}

/// The reply pill's ↩ ▾ menu, isolated from unrelated conversation redraws while open.
private struct MobileConversationReplyMenu: View, Equatable {
    let allowsReplies: Bool
    let offersReplyAll: Bool
    let showsDraftReplyWithAI: Bool
    let allowsDraftReplyWithAI: Bool
    let rowHeight: CGFloat
    let reply: (ComposeCoordinator.ReplyMode, Bool) -> Void

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.allowsReplies == rhs.allowsReplies
            && lhs.offersReplyAll == rhs.offersReplyAll
            && lhs.showsDraftReplyWithAI == rhs.showsDraftReplyWithAI
            && lhs.allowsDraftReplyWithAI == rhs.allowsDraftReplyWithAI
            && lhs.rowHeight == rhs.rowHeight
    }

    var body: some View {
        Menu {
            Group {
                Button("Reply", systemImage: "arrowshape.turn.up.left") { reply(.reply, false) }
                    .accessibilityIdentifier("conversation.reply-menu.reply")
                if offersReplyAll {
                    Button("Reply All", systemImage: "arrowshape.turn.up.left.2") { reply(.replyAll, false) }
                        .accessibilityIdentifier("conversation.reply-menu.reply-all")
                }
                Button("Forward", systemImage: "arrowshape.turn.up.right") { reply(.forward, false) }
                    .accessibilityIdentifier("conversation.reply-menu.forward")
            }
            .disabled(!allowsReplies)
            if showsDraftReplyWithAI {
                Button("Draft Reply with AI", systemImage: "wand.and.sparkles") { reply(.reply, true) }
                    .disabled(!allowsDraftReplyWithAI)
                    .accessibilityIdentifier("conversation.reply-menu.draft-with-ai")
            }
        } label: {
            HStack(spacing: 4) {
                Image(systemName: "arrowshape.turn.up.left")
                    .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xl))
                Image(systemName: "chevron.down")
                    .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.s, weight: .semibold))
                    .foregroundStyle(.secondary)
            }
            .foregroundStyle(.primary)
            .padding(.leading, 20)
            .padding(.trailing, 10)
            .frame(height: rowHeight)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityLabel("Reply options")
        .accessibilityIdentifier("conversation.reply-mode")
    }
}

/// The navigation bar's ⋯ menu, isolated from unrelated conversation redraws while open.
private struct MobileConversationMoreMenu: View, Equatable {
    let showsUnsubscribe: Bool
    let entries: [MessageMenuEntry]
    let unsubscribe: @MainActor () -> Void
    let newEvent: @MainActor () -> Void
    let performEntry: @MainActor (MessageMenuAction) -> Void

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.showsUnsubscribe == rhs.showsUnsubscribe && lhs.entries == rhs.entries
    }

    var body: some View {
        Menu {
            if showsUnsubscribe {
                Button("Unsubscribe", systemImage: "envelope.badge.minus", action: unsubscribe)
                    .accessibilityIdentifier("conversation.more.unsubscribe")
            }
            Button("New Event", systemImage: "calendar.badge.plus", action: newEvent)
                .accessibilityIdentifier("conversation.more.newEvent")
            if !entries.isEmpty {
                Divider()
                // Each entry carries its own read-only reason; Details stays usable.
                MessageMenuItems(entries: entries, perform: performEntry)
            }
        } label: {
            Label("More", systemImage: "ellipsis")
        }
        .accessibilityIdentifier("conversation.toolbar.more")
    }
}
#endif
