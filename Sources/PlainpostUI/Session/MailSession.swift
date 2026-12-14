import Foundation
import Combine
import PlainpostCore
import PlainpostAccountProtocol
import PlainpostDB
import PlainpostOperations
import PlainpostAI

/// One mail UI's controllers, view models and runtime hooks, wired to each other and
/// independent of any platform UI. `PlainpostRootView` and `MobileMailShell` each own one
/// for their runtime and apply `MailSessionLifecycle` with explicit presentation hooks.
/// Replacing an account runtime replaces its session; admitted durable actions must be
/// flushed by the host before replacement, independently of view-task cancellation.
///
/// The session wires its own objects together when it's built (search's after-open refresh,
/// the message actions' reprojection, compose's default thread source). A host connects
/// only what needs its own view state: `openComposerWindow` for a composer window,
/// `willShowAskMailMessage` for any view-only list scoping, `attachAskMailHost()` when
/// Ask Mail appears, and `attachConversationAskMailHost(beforeOpening:openCompose:)` when the
/// ✦ pane appears.
@MainActor
public final class MailSession: ObservableObject {
    private var smartInboxPolicySubscription: AnyCancellable?
    /// What views ask about each message on every redraw (its account and folder), read once
    /// per load. See `MessageFactsCache`.
    let messageFacts = MessageFactsCache()
    private var messageFactsSubscription: AnyCancellable?
    private var splitSubscriptions: Set<AnyCancellable> = []
    /// The Inbox's split tabs and sender overrides. The runtime connects its store; without
    /// one (previews) the Inbox isn't split.
    let splits = InboxSplitsModel()
    /// Points the runtime's Inbox reads at a split tab (nil: the whole Inbox). The runtime sets
    /// it; the session calls it when `MailboxController.inboxSplit` changes, then reloads.
    var applyInboxSplit: (InboxSplitID?) -> Void = { _ in }
    /// Points the runtime's Inbox and Sent reads at Unread only (`MailboxController.unreadOnly`): their queries say the
    /// list shows only its unread rows. The runtime sets it; the session calls it when the filter changes, then reloads.
    var applyInboxUnreadOnly: (Bool) -> Void = { _ in }
    /// The accounts the split tabs count when no account scope narrows them: the runtime's.
    var inboxAccountFilter: () -> MailboxAccountFilter = { .all }
    /// Get Me To Zero's selection over the runtime's store, under the split tabs' account scope
    /// (`inboxScope`); nil without a store (previews, a Sync Node authority's runtime).
    private(set) var selectInboxOlderThan: GetMeToZeroModel.Select?
    /// The account scope the Mac's account switcher narrows the split counts to; nil for all.
    var splitAccountScope: AccountID? {
        didSet { if splitAccountScope != oldValue { reloadSplits() } }
    }
    /// Whether one account's Inbox can be read from the store. A runtime whose mail lives on one
    /// Sync Node reads none, and so offers no account scope.
    var offersAccountScope = false
    /// A page of an account's Inbox read as a split tab, one row per conversation (#120), newest first (the
    /// Mac list under an account scope): `limit` rows after the cursor (nil: the first page), read for Unread only
    /// when the Bool says so (`mailboxQuery.unreadOnly`). The runtime sets it; previews have none.
    var loadInboxSplitRows: (AccountID, InboxSplitID, Bool, String?, Int) async throws -> MailRowsPage = { _, _, _, _, _ in
        .empty
    }
    /// A split tab's first `limit` rows, as its list shows them: an account's Inbox narrowed to it, or (nil) every
    /// account's Inbox as Smart Inbox reads it, read for Unread only when the Bool says so. The iPhone's split pill
    /// shows them beside the list while it's dragged (`InboxSplitPreviews`). The runtime sets it; previews have none.
    var loadInboxSplitPreviewRows: (InboxSplitID, AccountID?, Bool, Int) async throws -> [MessageRowModel] = { _, _, _, _ in
        []
    }
    /// Reports the account of the mail the shell shows (`MailAccountScope.composeContextAccount`), which a new
    /// message sends from by default; nil for every account's. Each shell reports it as its scope or folder
    /// changes (and a Mac window as it comes to the front); the runtime sets it.
    var reportComposeContext: (AccountID?) -> Void = { _ in }
    let mailbox: MailboxController
    let refreshBus: MailboxRefreshBus
    let actions: MessageActionController
    let compose: ComposeCoordinator
    let search: SearchController
    let activity: MailActivityCoordinator
    let inboxSnapshot: InboxViewModelSnapshotStore
    /// Each account's folders with unread counts. Loads when a host first refreshes it,
    /// then follows every snapshot refresh.
    let directory: MailboxDirectoryModel
    /// Contacts and recent correspondents for recipient fields. Loads only when a host's
    /// composer asks (see `RecipientSuggestionProvider`).
    let recipientSuggestions: RecipientSuggestionProvider
    /// The synced calendar preferences and event links. The runtime sets it; previews have none.
    var calendarRecordStores: CalendarRecordStores?
    /// Where the calendar keeps its cached weeks and unfinished creates.
    var calendarAppDataRoot: URL?
    /// Throws when they can't be read: that is never taken for "no accounts".
    var mailAccountsExist: (@MainActor () throws -> Bool)?
    var makeOnboardingAIServices: (@MainActor () -> OnboardingAIModel.Services)?
    /// Every account's first sync has finished; false when that can't be read.
    var firstSyncFinished: (@MainActor () async -> Bool)?
    #if os(iOS)
    /// The iPhone's way to the calendar. Costs nothing until something asks it.
    private(set) lazy var calendarAccess = MobileCalendarAccess(
        deviceAccount: deviceAccount, stores: calendarRecordStores, appDataRoot: calendarAppDataRoot
    )
    #endif

    let composer: ComposerViewModel
    let undoSend: UndoSendCoordinator
    let askMail: AskMailViewModel
    /// Ask Mail for the ✦ pane, scoped to the open conversation; separate from `askMail`.
    let conversationAskMail: AskMailViewModel
    /// Ask Mail's agent chat over all mail, shown in the iPhone sheet and the Mac and iPad
    /// inspector. It gets its mail services from `attachAgentChat()`.
    let agentChat: AgentChatModel
    /// The agent chat scoped to the open conversation, behind ✦: the iPhone sheet, the iPad
    /// popover and the Mac inspector. It shares `agentChat`'s mail services.
    let conversationChat: AgentChatModel
    /// Where both chats are saved.
    let agentChatStore: AgentChatStore
    /// Set while the conversation chat shows in a sheet or popover: a draft it opens goes here,
    /// so the host closes it before Compose opens. Nil sends drafts straight to Compose.
    private var presentAgentDraftCompose: (@MainActor (ComposeRequest) -> Void)?
    /// The host that set `presentAgentDraftCompose`, so only it clears the route.
    private var agentDraftComposeHost: String?
    /// Builds the agent chat's mail services for this session; called once, on first attach.
    let makeAgentBackend: (MailSession) -> any MailAgentBackend
    private var agentBackend: (any MailAgentBackend)?
    let aiAssistant: ThreadAIAssistantViewModel
    /// The line under the conversation's subject; nil without a store (previews).
    let threadSummaries: ThreadSummaryModel?
    /// Auto Done's host part on this runtime, for its quiet failure line; nil where the store is read only.
    var autoDone: AutoDoneHost?
    let autoDraftCard: AutoDraftCardModel?
    let autoDraftMarkers: AutoDraftMarkers?
    /// The compose writing menu for `composer`, shared by the iPhone sheet and the embedded
    /// (iPad) composer. The runtime connects its AI (`services`) after building the session.
    let composeAIMenu: ComposeAIMenuModel
    let threadTranslation: ThreadTranslationViewModel
    /// The ✦ pane's model, shared by the iPhone sheet, the iPad popover and the Mac inspector.
    let conversationAI: ConversationAIPaneModel
    let aiProviderSettings: AIProviderSettingsViewModel
    let translationSettings: TranslationLanguageSettingsViewModel
    let accountSetup: AccountSetupViewModel
    let approvalQueue: ApprovalQueueViewModel
    /// The changes the core holds for the person's approval (agent-actions #71), beside the send requests; it lists
    /// nothing without a store-first transport.
    let heldChanges: HeldChangesModel
    let messageLabelActions: MessageLabelActions
    let mailRules: MailRulesViewModel
    /// Block Sender and Block Domain from the message menu (their sheet, toast and Undo).
    let blockSender: BlockSenderController
    /// Mute and Mute sender on the Mac (their rules, toast and Undo).
    let mute: MuteController
    /// Unsubscribe on the Mac (its sheet and toast). Its store and send closures come from
    /// the runtime.
    let unsubscribe: UnsubscribeController
    /// The window's one toast slot: Done · Undo, Muted · Undo, Undo Send and every other toast, one at a time.
    let toasts = PlainpostToastPresenter()
    /// Hands `toasts` each feature's newest toast.
    private(set) lazy var toastFeed = MailToastFeed(presenter: toasts)
    let mailLabels: MailLabelsViewModel
    let mailTemplates: SnippetsViewModel
    let maintenance: MailMaintenanceViewModel
    let smartInboxActivity: SmartInboxActivityCoordinator
    let nodeStatus: NodeMailModeStatusModel
    let attachmentState: PlainpostAttachmentState

    let mailSearch: MailSearchViewModel
    let inboxMailActions: InboxMailActionViewModel
    let auditLog: AuditLogViewModel
    let commandCenter: CommandCenterViewModel
    let commandSurfaces: MailboxCommandSurfaceLifecycle
    let storeChangeMonitor: MailStoreChangeMonitor
    let deviceAccount: DeviceAccountModel?
    let nodeSettings: SyncNodeSettingsViewModel?
    let composerActivity: PlainpostComposerActivity?

    let composerPresentationPolicy: ComposerPresentationPolicy
    let humanMessageOpenCoordinator: HumanMessageOpenCoordinator
    let openAttachment: (MailAttachment) async -> Void
    /// The image parts a message's HTML names by `cid:`.
    let loadInlineImages: @MainActor (String) -> [InlineImagePart]
    /// Downloads a message's inline images that wait for it (issue #60); true when they are worth loading again.
    let downloadInlineImages: @MainActor (String) async -> Bool
    /// The bytes of an attachment the reader draws a thumbnail of, or nil.
    let loadAttachmentPreview: @MainActor (MailAttachment) async -> Data?
    /// The account's saved composer drafts, how to reopen one, and how to delete one.
    let localDrafts: LocalDraftActions
    /// Which conversations the list marks "Draft".
    let replyDrafts: ReplyDraftMarkers
    let invalidateInboxSnapshot: () -> Void
    let refreshMailSearchMailboxes: (Bool) async -> Void
    let runSmartInbox: (String, PlainpostSmartInboxRunMode, String?) async throws -> String
    let aiGenerationAvailable: () -> Bool
    /// False while the mailbox is read-only (offline lease, cached read-only runtime): Ask Mail
    /// then hides and refuses replies, drafts and mail actions.
    let allowsMailboxMutations: () -> Bool
    let configureAIAssistant: (ThreadAIAssistantViewModel, String) -> Void
    let configureAskMail: (AskMailViewModel, String) -> Void
    let configureThreadTranslation: (ThreadTranslationViewModel, String) -> Void
    let onAccountSetupConnected: (AccountID) -> Void
    let accountForMessage: (String) -> Account?
    /// A page of one account folder's rows, one per message, newest first, for a folder list:
    /// `limit` rows after the cursor (nil: the first page), read for Unread only when the Bool says so
    /// (`mailboxQuery.unreadOnly`). Throws when the folder can't be read, so the list shows the failure rather than
    /// an empty folder.
    let loadFolderRows: (AccountID, String, Bool, String?, Int) async throws -> MailRowsPage

    /// Opens a composer window for a `.window` answer. The macOS root connects `openWindow`;
    /// a host that only embeds the composer leaves it alone.
    var openComposerWindow: @MainActor (PlainpostComposerWindowRequest) -> Void = { _ in }
    /// Runs before Ask Mail shows a message in the mailbox, so a host can drop view-only list
    /// scoping (the macOS root clears its notification inbox scope).
    var willShowAskMailMessage: @MainActor () -> Void = {}
    /// What other features add to each message's "…" menu (templates, rules, snooze). Entries
    /// whose closure is nil are hidden.
    var messageMenuExtensions = MessageMenuExtensions()
    /// A shown message's stored summary (Direct or Sync Node): its subject, folder, date and
    /// recipients, for Details, the message menu and Send Again. The runtime sets it; previews
    /// have none.
    var messageSummary: (String) -> MessageSummary? = { _ in nil }
    /// The conversation a shown message is in, oldest first, for Mute's root Message-ID. The
    /// runtime sets it; previews have none.
    var conversationMessages: (String) -> [MessageSummary] = { _ in [] }
    /// The conversation a message is in as the reader shows it, without opening it: whether it
    /// can be replied to and what ↩ does, for the tour and the hint strip. Nil where there is
    /// no runtime.
    var conversationThread: (String) -> ThreadDetailModel? = { _ in nil }
    /// Every mailbox a message has a copy in, for whether it is Done. The runtime sets it;
    /// previews have none.
    var messageMailboxPaths: (String) -> [String] = { _ in [] }
    /// A page of the Starred mailbox's rows (`StarredMailbox`), newest first: across accounts
    /// (nil), or of the given account's, paged as `loadDoneRows`. The runtime sets it; previews
    /// have none.
    var loadStarredRows: (AccountID?, String?, Int) async throws -> MailRowsPage = { _, _, _ in .empty }
    /// How many conversations Starred lists, across accounts (nil) or of the given account's: the core's true count,
    /// for the Mailboxes row and the Mac sidebar. The runtime sets it; previews have none.
    var loadStarredCount: (AccountID?) async throws -> Int = { _ in 0 }
    /// A page of the Done view's rows (`DoneMailbox`), newest first: across accounts (nil), or
    /// of the given account's, paged as `loadMutedRows`, read for Unread only when the Bool says so. The runtime sets
    /// it; previews have none.
    var loadDoneRows: (AccountID?, Bool, String?, Int) async throws -> MailRowsPage = { _, _, _, _ in .empty }
    /// A page of the Muted view's rows (the conversations the thread mutes name), across accounts
    /// (nil) or of one: `limit` rows after a page's cursor (nil: the first page), as `MailRowsPage`.
    var loadMutedRows: (AccountID?, String?, Int) async throws -> MailRowsPage = { _, _, _ in .empty }
    /// A page of a label's list (`MailDrawerItem.label`): the label, across accounts (nil) or one
    /// account's, paged as `loadMutedRows`.
    var loadLabelRows: (String, AccountID?, String?, Int) async throws -> MailRowsPage = { _, _, _, _ in .empty }
    /// `LoadOlderMail` for a list's query (scroll past the window): the next page of its older mail, `force` for a
    /// tap. The runtime sets it; previews have none (nil: nothing to load from).
    var loadOlderMail: OlderMailLoad = { _, _ in nil }
    /// The Contact pane's mail from a sender (`ContactActivity`), across accounts (nil) or of
    /// one. The runtime sets it; previews have none.
    var loadContactActivity: (String, AccountID?) async throws -> ContactActivity = { _, _ in .empty }
    /// How many conversations Starred lists; the Mailboxes row and the Mac sidebar reload it.
    let starredCount = StarredCountModel()
    /// True while the iPhone ✦ conversation chat sheet is up. Compose then opens in that sheet,
    /// over the chat, and the shell doesn't also present it over the mail.
    @Published var isConversationChatPresented = false
    /// False while the iPhone app is in the background: mail that lands in the open
    /// conversation then isn't seen, so it stays unread until the app is back.
    @Published var isMailOnScreen = true

    private static let askMailReplyTargetUnavailable = "Couldn't open that message to reply."

    /// Builds the controllers in dependency order (bus, mailbox, actions, compose, search,
    /// activity) around the given view models, and wires them to each other.
    init(
        inbox: InboxViewModel,
        inboxProvider: ((String?) async -> InboxViewModel)?,
        loadMoreInboxProvider: ((String?) async -> InboxViewModel)?,
        threadProvider: ((String) async -> ThreadDetailModel?)? = nil,
        initialDestination: PlainpostDestination,
        initialSelectedMessageID: String?,
        initialNavigation: MailboxWorkspaceNavigationState,
        directory: MailboxDirectoryModel,
        recipientSuggestions: RecipientSuggestionProvider,
        accountSetup: AccountSetupViewModel,
        deviceAccount: DeviceAccountModel?,
        mailSearch: MailSearchViewModel,
        approvalQueue: ApprovalQueueViewModel,
        composer: ComposerViewModel,
        undoSend: UndoSendCoordinator,
        auditLog: AuditLogViewModel,
        commandCenter: CommandCenterViewModel,
        aiAssistant: ThreadAIAssistantViewModel,
        threadSummaries: ThreadSummaryModel? = nil,
        autoDraftCard: AutoDraftCardModel? = nil,
        autoDraftMarkers: AutoDraftMarkers? = nil,
        askMail: AskMailViewModel,
        conversationAskMail: AskMailViewModel,
        conversationActionDetector: any ConversationActionDetecting = NoConversationActionDetector(),
        aiProviderSettings: AIProviderSettingsViewModel,
        translationSettings: TranslationLanguageSettingsViewModel,
        threadTranslation: ThreadTranslationViewModel,
        inboxMailActions: InboxMailActionViewModel,
        nodeSettings: SyncNodeSettingsViewModel?,
        nodeStatus: NodeMailModeStatusModel,
        attachmentState: PlainpostAttachmentState,
        mailRules: MailRulesViewModel,
        mailLabels: MailLabelsViewModel,
        blockRuleOperations: BlockRuleOperations = .unavailable,
        mailTemplates: SnippetsViewModel = .preview(),
        messageLabelActions: MessageLabelActions,
        smartInboxActivity: SmartInboxActivityCoordinator,
        maintenance: MailMaintenanceViewModel,
        composerActivity: PlainpostComposerActivity?,
        composerPresentationPolicy: ComposerPresentationPolicy,
        commitDelay: MailCommitDelay,
        showsComposer: Bool,
        showsSearch: Bool,
        ownAddresses: @escaping @MainActor () -> Set<String>,
        loadForwardAttachments: @escaping (String) async -> (attachments: [DraftAttachment], unavailable: [String]),
        openMessage: @escaping (String) async throws -> Void,
        openAttachment: @escaping (MailAttachment) async -> Void,
        loadInlineImages: @escaping @MainActor (String) -> [InlineImagePart] = { _ in [] },
        downloadInlineImages: @escaping @MainActor (String) async -> Bool = { _ in false },
        loadAttachmentPreview: @escaping @MainActor (MailAttachment) async -> Data? = { _ in nil },
        localDrafts: LocalDraftActions = .none,
        invalidateInboxSnapshot: @escaping () -> Void,
        refreshMailSearchMailboxes: @escaping (Bool) async -> Void,
        runSmartInbox: @escaping (String, PlainpostSmartInboxRunMode, String?) async throws -> String,
        aiGenerationAvailable: @escaping () -> Bool,
        allowsMailboxMutations: @escaping () -> Bool,
        configureAIAssistant: @escaping (ThreadAIAssistantViewModel, String) -> Void,
        configureAskMail: @escaping (AskMailViewModel, String) -> Void,
        configureThreadTranslation: @escaping (ThreadTranslationViewModel, String) -> Void,
        onAccountSetupConnected: @escaping (AccountID) -> Void,
        accountForMessage: @escaping (String) -> Account?,
        loadFolderRows: @escaping (AccountID, String, Bool, String?, Int) async throws -> MailRowsPage,
        makeAgentBackend: @escaping (MailSession) -> any MailAgentBackend = { _ in PreviewMailAgentBackend() },
        agentChatStore: AgentChatStore = .scratch
    ) {
        messageLabelActions.transitionMailboxSurface(
            to: PlainpostRootView.messageLabelSurfaceDestination(for: initialDestination)
        )
        let refreshBus = MailboxRefreshBus()
        let mailbox = MailboxController(
            destination: initialDestination,
            selectedMessageID: initialSelectedMessageID,
            navigation: initialNavigation
        )
        let actions = MessageActionController(
            mailbox: mailbox,
            refreshBus: refreshBus,
            commitDelay: commitDelay,
            performInMailbox: { [inboxMailActions] in await inboxMailActions.perform($0, messageID: $1, shownIn: $2) },
            intents: inboxMailActions.intents,
            source: { [handler = inboxMailActions.handler] in try handler.personActionSource(MessageID($0)) },
            reproject: {},
            reportFailure: { _ in }
        )
        // A large Done goes as one journal call and Node archives of 100 where the backend can.
        if inboxMailActions.archivesInBatches {
            actions.performArchiveBatch = { [inboxMailActions] ids, shownIn, settled in
                await inboxMailActions.performArchiveBatch(ids, shownIn: shownIn, settled: settled) ?? [:]
            }
        }
        if inboxMailActions.removesInBatches {
            actions.performRemovalBatch = { [inboxMailActions] action, ids, settled in
                await inboxMailActions.performRemovalBatch(action, ids, settled: settled) ?? [:]
            }
        }
        let inboxSnapshot = InboxViewModelSnapshotStore(
            initialModel: inbox,
            provider: inboxProvider ?? { _ in inbox },
            loadMoreProvider: loadMoreInboxProvider,
            threadProvider: threadProvider,
            projector: { [overlayState = actions.overlayState] in
                OptimisticMailboxProjection.project(
                    $0,
                    overlays: overlayState.overlays,
                    revealed: overlayState.revealed,
                    projectionRevision: overlayState.revision
                )
            }
        )
        let compose = ComposeCoordinator(
            composer: composer,
            undoSend: undoSend,
            policy: composerPresentationPolicy,
            thread: { nil },
            ownAddresses: ownAddresses,
            loadForwardAttachments: loadForwardAttachments
        )
        compose.isPresented = showsComposer
        let search = SearchController(
            search: mailSearch,
            mailbox: mailbox,
            accounts: { [accountSetup] in Self.mailSearchAccounts(accountSetup) },
            askMail: { _ in },
            canAskMail: { [aiProviderSettings] in aiProviderSettings.selectedRow?.isSelectable == true },
            afterOpen: { _ in }
        )
        search.isPresented = showsSearch
        let storeChangeMonitor = MailStoreChangeMonitor()
        let heldChanges = HeldChangesModel(approvals: inboxMailActions.intents?.actionApprovals)
        let activity = MailActivityCoordinator(
            refreshBus: refreshBus,
            inboxSnapshot: inboxSnapshot,
            approvalQueue: approvalQueue,
            heldChanges: heldChanges,
            nodeStatus: nodeStatus,
            accountSetup: accountSetup,
            storeChanges: storeChangeMonitor,
            smartInbox: smartInboxActivity,
            maintenance: maintenance,
            selectedMessageID: { [mailbox] in mailbox.selectedMessageID },
            invalidateSnapshot: { invalidateInboxSnapshot() },
            refreshSearchMailboxes: { await refreshMailSearchMailboxes($0) },
            refreshSmartInbox: {},
            locale: .current
        )

        self.mailbox = mailbox
        self.refreshBus = refreshBus
        self.actions = actions
        self.compose = compose
        self.composeAIMenu = ComposeAIMenuModel(composer: composer, services: .unavailable)
        self.search = search
        self.activity = activity
        self.inboxSnapshot = inboxSnapshot
        self.directory = directory
        self.recipientSuggestions = recipientSuggestions
        self.composer = composer
        // The session's composer records template use in the same library Settings shows.
        composer.templates = mailTemplates
        self.undoSend = undoSend
        self.askMail = askMail
        self.conversationAskMail = conversationAskMail
        // Both chats are kept on this device; the conversation chat never takes Ask Mail's own.
        self.agentChatStore = agentChatStore
        self.agentChat = AgentChatModel(title: "Ask Mail", store: agentChatStore)
        self.conversationChat = AgentChatModel(title: "This conversation", store: agentChatStore, keepsGlobalChat: false)
        #if os(macOS)
        // On the Mac, a change's messages show in the mail list for review.
        agentChat.reviewsInList = true
        agentChat.extraTools = { MailAgentWriteTools.make(backend: $0, reviewsInList: true) }
        #else
        agentChat.extraTools = { MailAgentWriteTools.make(backend: $0) }
        #endif
        conversationChat.extraTools = { MailAgentWriteTools.make(backend: $0) }
        // Ask Mail's changes are on the session's one undo stack (O2 A): the chat's Undo takes them back there, as the
        // person who pressed it.
        for chat in [agentChat, conversationChat] {
            chat.undoEntry = { [ledger = actions.ledger] entryID in await ledger.undoAndWait(entryID) }
        }
        // An approved held change's run is on the same stack: its card's Undo takes it back there, as the person.
        heldChanges.undoEntry = { [ledger = actions.ledger] entryID in await ledger.undoAndWait(entryID) }
        conversationChat.translationLanguageName = { [weak translationSettings] in
            translationSettings?.selectedOption.englishName ?? "English"
        }
        self.makeAgentBackend = makeAgentBackend
        self.aiAssistant = aiAssistant
        self.threadTranslation = threadTranslation
        self.conversationAI = ConversationAIPaneModel(
            assistant: aiAssistant, translation: threadTranslation,
            askMail: conversationAskMail, detector: conversationActionDetector
        )
        self.aiProviderSettings = aiProviderSettings
        self.translationSettings = translationSettings
        self.accountSetup = accountSetup
        self.approvalQueue = approvalQueue
        self.heldChanges = heldChanges
        self.messageLabelActions = messageLabelActions
        self.mailRules = mailRules
        self.mailLabels = mailLabels
        let blockSender = BlockSenderController(operations: blockRuleOperations)
        blockSender.onRulesChanged = { [mailRules] in mailRules.reload() }
        self.blockSender = blockSender
        let mute = MuteController(operations: blockRuleOperations)
        mute.onRulesChanged = { [mailRules] in mailRules.reload() }
        self.mute = mute
        self.unsubscribe = UnsubscribeController()
        self.mailTemplates = mailTemplates
        self.maintenance = maintenance
        self.smartInboxActivity = smartInboxActivity
        self.nodeStatus = nodeStatus
        self.attachmentState = attachmentState
        self.mailSearch = mailSearch
        self.inboxMailActions = inboxMailActions
        self.auditLog = auditLog
        self.commandCenter = commandCenter
        self.commandSurfaces = MailboxCommandSurfaceLifecycle(
            globalCommandCenter: commandCenter,
            labelCommandCenter: MessageLabelCommandCenterViewModel(),
            quickActionFocus: MailboxRowQuickActionFocusCoordinator()
        )
        self.storeChangeMonitor = storeChangeMonitor
        self.deviceAccount = deviceAccount
        self.nodeSettings = nodeSettings
        self.composerActivity = composerActivity
        self.composerPresentationPolicy = composerPresentationPolicy
        self.humanMessageOpenCoordinator = HumanMessageOpenCoordinator { messageID in
            try await openMessage(messageID.rawValue)
        }
        self.openAttachment = openAttachment
        self.loadInlineImages = loadInlineImages
        self.downloadInlineImages = downloadInlineImages
        self.loadAttachmentPreview = loadAttachmentPreview
        self.localDrafts = localDrafts
        replyDrafts = ReplyDraftMarkers(load: localDrafts.replyThreads)
        self.invalidateInboxSnapshot = invalidateInboxSnapshot
        self.refreshMailSearchMailboxes = refreshMailSearchMailboxes
        self.runSmartInbox = runSmartInbox
        self.aiGenerationAvailable = aiGenerationAvailable
        self.threadSummaries = threadSummaries
        self.autoDraftCard = autoDraftCard
        self.autoDraftMarkers = autoDraftMarkers
        self.allowsMailboxMutations = allowsMailboxMutations
        self.configureAIAssistant = configureAIAssistant
        self.configureAskMail = configureAskMail
        self.configureThreadTranslation = configureThreadTranslation
        self.onAccountSetupConnected = onAccountSetupConnected
        self.accountForMessage = accountForMessage
        self.loadFolderRows = loadFolderRows
        connectControllers()
        connectUndoLedger()
        toastFeed.follow(session: self)
        connectTemplates()
        connectBlocking()
        conversationChat.translateConversation = { [weak self] in
            self?.translateOpenConversation() ?? false
        }
        search.openSyncSettings = { [weak self] accountIDs in
            guard let self else { return }
            let destination: PlainpostSettingsDestination = accountIDs.count == 1
                ? .account(accountIDs[0])
                : .section(.accounts)
            self.openSettingsDestination(destination)
        }
        // A new list or thread, or a store change (a message moved), and the facts are read again.
        messageFactsSubscription = Publishers.Merge3(
            inboxSnapshot.$model.map { _ in () },
            refreshBus.$revision.map { _ in () },
            storeChangeMonitor.$mailboxRevision.map { _ in () }
        )
        .sink { [messageFacts] in messageFacts.forget() }
        connectSplits()
        mailbox.applySmartInboxEnabled(aiProviderSettings.smartInboxEnabled)
        smartInboxPolicySubscription = aiProviderSettings.$smartInboxMode
            .map(\.isEnabled)
            .removeDuplicates()
            .sink { [weak mailbox, weak activity, weak commandCenter] enabled in
                mailbox?.applySmartInboxEnabled(enabled)
                activity?.smartInboxEnabled = enabled
                commandCenter?.smartInboxEnabled = enabled
            }
    }

    /// Wiring between the session's own objects. Everything is captured weakly, so none of
    /// these closures keeps the session alive.
    /// Translates the open conversation's bodies in place, into the app's translation
    /// language. False when no conversation is open or translation is unavailable.
    @discardableResult
    func translateOpenConversation() -> Bool {
        guard let messages = conversationAI.context?.messages, !messages.isEmpty else { return false }
        threadTranslation.refreshAvailability()
        guard threadTranslation.actionAvailability.isAvailable else { return false }
        let option = translationSettings.selectedOption
        let configuration = ThreadTranslationConfiguration(
            targetLanguageID: option.id,
            targetLanguageName: option.localizedName
        )
        Task { [threadTranslation] in
            await threadTranslation.translate(messages: messages, configuration: configuration)
        }
        return true
    }

    /// Connects the split tabs to the runtime's store. After a split or override edit the tabs
    /// reload, the change syncs to the Sync Node at once (`didWrite`), and the mail lists reload.
    func connectSplits(store: SQLiteMailStore, didWrite: @escaping @MainActor () -> Void) {
        splits.connect(store: store) { [weak self] in
            didWrite()
            self?.refreshBus.bump()
        }
        mailbox.supportsSplits = true
        #if os(iOS)
        // The notification extension sorts Sync pushes by these, from the shared keychain.
        splits.publishNotificationFilter = { record in
            let sequence = NotificationMailFilterSequence.next()
            // Every account on this device is in its store: the saved filter keeps no others. Accounts that
            // don't read prune nothing (`liveAddresses`), never everything.
            let live = NotificationMailFilterWriter.liveAddresses { try store.readAccounts().map(\.email.rawValue) }
            Task { await NotificationMailFilterWriter.keychain.publish(record, sequence: sequence, liveAddresses: live) }
            // The Sync Node filters its pushes by the same record (`NotificationFilterRecordConsumer`):
            // sync now, so a changed choice reaches it before the next mail does.
            didWrite()
        }
        #endif
        activity.serviceSyncProgress = { (try? store.accountSyncProgress()) ?? [] }
        activity.serviceSyncHealth = { try? store.accountSyncHealth() }
        activity.syncFailureAlerts = .shared
        activity.coreChanges = CoreChangeSignal.appCenter
        selectInboxOlderThan = { [weak self] cutoff, keepUnread, keepStarred in
            let scope = self?.inboxScope ?? .all
            return try await Task.detached(priority: .userInitiated) {
                try store.inboxMessageIDs(olderThan: cutoff, keepUnread: keepUnread, keepStarred: keepStarred, accountFilter: scope)
            }.value
        }
        applyInboxSplit(mailbox.inboxSplit)
        inboxSnapshot.listKey = Self.listKey(
            split: mailbox.inboxSplit, accounts: inboxAccountFilter(), unreadOnly: mailbox.unreadOnly
        )
        reloadSplits()
    }

    /// The snapshot's key for a split tab's list over `accounts`, under Unread only or not (another query, so another
    /// list's older mail); nil for the whole Inbox.
    static func listKey(split: InboxSplitID?, accounts: MailboxAccountFilter, unreadOnly: Bool = false) -> AnyHashable? {
        split.map { AnyHashable("\($0.rawValue)|\(String(describing: accounts))\(unreadOnly ? "|unread" : "")") }
    }

    /// The accounts the split tabs and Get Me To Zero read: the switcher's account, else the runtime's.
    var inboxScope: MailboxAccountFilter {
        splitAccountScope.map { .accounts([$0]) } ?? inboxAccountFilter()
    }

    /// Whether `accountID` is in `inboxScope`.
    func inboxScopeIncludes(_ accountID: AccountID?) -> Bool {
        guard let accountID else { return false }
        switch inboxScope {
        case .all: return true
        case .accounts(let ids): return ids.contains(accountID)
        }
    }

    /// Reads the split tabs and their counts again, under the current account scope.
    func reloadSplits() {
        guard splits.isConnected else { return }
        splits.reload(accountFilter: inboxScope, overlays: actions.overlayState.overlays)
    }

    /// The tabs follow every mail list refresh, and, like the drawer's counts, a mail change
    /// at once: a refresh bus bump, a store change, or an optimistic overlay (the counts query
    /// is cheap; the newest read wins). A split change reloads the Inbox; a removed selected
    /// split falls back to Important.
    private func connectSplits() {
        Publishers.Merge4(
            inboxSnapshot.$completedRefreshes.dropFirst().removeDuplicates().map { _ in () },
            refreshBus.$revision.dropFirst().map { _ in () },
            storeChangeMonitor.$mailboxRevision.dropFirst().map { _ in () },
            actions.overlayState.$revision.dropFirst().map { _ in () }
        )
        // A large Done's commit changes the store thousands of times: the counts read again
        // at most every half second (the first change at once, the last one always).
        .throttle(for: .milliseconds(500), scheduler: RunLoop.main, latest: true)
        .sink { [weak self] in self?.reloadSplits() }
        .store(in: &splitSubscriptions)
        // Another tab is another list of the same mail: its last rows show at once and only
        // the mailbox reads again. Nothing else (counts, folders, search) changed.
        mailbox.$inboxSplit.dropFirst().removeDuplicates()
            .sink { [weak self] split in
                guard let self else { return }
                applyInboxSplit(split)
                inboxSnapshot.listKey = Self.listKey(split: split, accounts: inboxAccountFilter(), unreadOnly: mailbox.unreadOnly)
                inboxSnapshot.showKeptList()
                activity.refreshSnapshotNow()
            }
            .store(in: &splitSubscriptions)
        // Unread only (the iPhone's filter) is another list for the core: the Inbox and Sent read again with it, so
        // their older mail follows the folders' unread mail. The rows stay while the read runs; the host filters them.
        mailbox.$unreadOnly.dropFirst().removeDuplicates()
            .sink { [weak self] unreadOnly in
                guard let self else { return }
                applyInboxUnreadOnly(unreadOnly)
                inboxSnapshot.listKey = Self.listKey(
                    split: mailbox.inboxSplit, accounts: inboxAccountFilter(), unreadOnly: unreadOnly
                )
                inboxSnapshot.showRefilteredList()
                activity.refreshSnapshotNow()
            }
            .store(in: &splitSubscriptions)
        splits.$splits.dropFirst()
            .sink { [weak mailbox] splits in
                guard let mailbox, !mailbox.selectedSplitID.isBuiltIn,
                      !splits.contains(where: { $0.id == mailbox.selectedSplitID }) else { return }
                mailbox.selectedSplitID = .important
            }
            .store(in: &splitSubscriptions)
        // All turned off while it shows: back to Important.
        splits.$showsAllTab.dropFirst()
            .sink { [weak mailbox] showsAll in
                guard let mailbox, !showsAll, mailbox.selectedSplitID == .all else { return }
                mailbox.selectedSplitID = .important
            }
            .store(in: &splitSubscriptions)
    }

    /// Settings' sync line reads the live gate, which the runtime sets after the session exists.
    private func connectTemplates() {
        // Quick Reply in the message menu: the library's templates, most recently used first,
        // and a reply to the menu's message with the picked one applied. `templates` runs for
        // every message menu built, so it reads the library's in-memory list, never the store.
        messageMenuExtensions.templates = { [weak mailTemplates] in mailTemplates?.summaries ?? [] }
        messageMenuExtensions.quickReply = { [weak self] messageID, templateID in
            self?.quickReply(to: messageID, templateID: templateID)
        }
        mailTemplates.syncAvailability = { [weak self] in
            guard let self else { return .hidden }
            return SnippetsViewModel.syncAvailability(
                accounts: accountSetup.accounts.map(\.id), gate: syncNodeFeatures
            )
        }
    }

    /// Block and Unblock in the message menu. Blocking yourself or your own domain is refused,
    /// against the accounts as they are when the menu is used.
    private func connectBlocking() {
        blockSender.ownAddresses = { [weak self] in self?.menuOwnAddresses ?? [] }
        mute.ownAddresses = { [weak self] in self?.menuOwnAddresses ?? [] }
        unsubscribe.listUnsubscribe = { [weak self] messageID in
            guard let self else { return nil }
            return messageFacts.listUnsubscribe(messageID) { self.messageSummary($0)?.listUnsubscribe }
        }
        unsubscribe.accountID = { [weak self] in self?.menuAccount(forMessageID: $0)?.id }
        messageMenuExtensions.blockRuleID = { [blockSender] sender, accountID in
            blockSender.blockRuleID(sender: sender, accountID: accountID)
        }
        messageMenuExtensions.block = { [blockSender] target, messageID in
            blockSender.begin(target: target, messageID: messageID)
        }
        messageMenuExtensions.unblock = { [blockSender] ruleID in
            blockSender.unblock(ruleID: ruleID)
        }
    }

    /// One undo stack (client-runtime A6): the features still in Swift put their Undo on this session's ledger as host
    /// kinds, so the toasts, ⌘Z and ⌘K's Undo on both apps take the newest entry, whichever feature made it. A reminder
    /// batch joins when reminders are installed (`installSnoozedMail`).
    private func connectUndoLedger() {
        let ledger = actions.ledger
        messageLabelActions.undoLedger = ledger
        splits.undoLedger = ledger
        blockSender.undoLedger = ledger
        mute.undoLedger = ledger
        compose.undoLedger = ledger
        compose.presentUndone = { [weak self] presentation in await self?.presentUndone(presentation) }
        undoSend.undoLedger = ledger
        undoSend.undoPendingSend = { [weak self] in await self?.openCompose(.undoLatestSend) }
        // "Waiting to sync" follows the writer core's ends (`MailIntentEnded`) and the journal's writes, on both apps.
        actions.queued.follow(
            coreChanges: CoreChangeSignal.appCenter,
            operations: storeChangeMonitor.$operationRevision.dropFirst().map { _ in () }
        )
    }

    /// What an Undo brought back to compose: a window on the Mac; on the iPhone, a draft that would open in a window
    /// opens on the page.
    private func presentUndone(_ presentation: ComposePresentation) async {
        guard case let .window(request) = presentation else { return }
        #if os(macOS)
        openComposerWindow(request)
        #else
        if case let .restore(snapshot) = request { _ = await compose.request(.restore(snapshot)) }
        #endif
    }

    private func connectControllers() {
        actions.reproject = { [weak inboxSnapshot] in inboxSnapshot?.reproject() }
        actions.afterListRefresh = { [weak inboxSnapshot] run in
            guard let inboxSnapshot else { return run() }
            inboxSnapshot.afterNextRefresh(run)
        }
        // What an Undo puts back at once: the row as the inbox list shows it, at its place.
        actions.shownRow = { [weak inboxSnapshot] messageID in
            guard let rows = inboxSnapshot?.model.classicRows, let index = rows.firstIndex(where: { $0.id == messageID })
            else { return nil }
            return RevealedMailboxRow(row: rows[index], index: index)
        }
        // A move's toast names its folder ("Moved to Work"), on both apps.
        actions.folderName = { [weak self] messageID, path in
            guard let self, let accountID = menuAccount(forMessageID: messageID)?.id else { return nil }
            return directory.sections.first { $0.id == accountID }?.folders.first { $0.path == path }?.name
        }
        activity.didRefreshSnapshot = { [weak directory] in await directory?.refreshIfLoaded() }
        activity.didInvalidateSnapshot = { [weak directory] in directory?.invalidate() }
        directory.didBecomeVisible = { [weak activity] in activity?.requestDirectoryRefresh() }
        // The unscoped thread the reader shows. The macOS root replaces this with one that
        // applies its notification inbox scope.
        compose.thread = { [weak inboxSnapshot, weak mailbox] in
            guard let inboxSnapshot, let mailbox else { return nil }
            return inboxSnapshot.model.thread(for: mailbox.selectedDestination)
        }
        compose.messageSummary = { [weak self] in self?.messageSummary($0) }
        compose.savedReplyDraft = { [weak self] conversation in self?.savedReplyDraft(conversation) }
        // An alias filed in Sent is the user's own message too.
        // Asked for each message of the open conversation on every redraw of the window: read
        // through the per-message cache, as the message menus are.
        compose.isInSentFolder = { [weak self] messageID in
            guard let self, let accountID = menuAccount(forMessageID: messageID)?.id,
                  let path = messageFacts.mailboxPath(messageID, read: { self.messageSummary($0)?.mailboxPath }) else { return false }
            return directory.role(ofPath: path, forAccount: accountID) == .sent
        }
        // An opened search hit retires the command surfaces' mailbox source and refreshes the
        // inbox around it.
        search.afterOpen = { [weak self] messageID in
            guard let self else { return }
            commandSurfaces.invalidateMailboxSource()
            invalidateInboxSnapshot()
            Task { [inboxSnapshot] in
                await inboxSnapshot.refresh(selectedMessageID: messageID)
            }
        }
    }

    // MARK: - Mailbox

    /// False for a Sync Node runtime: the Node never erases, so a Trash folder
    /// offers no Delete Permanently there (the request would always be refused).
    var offersPermanentDelete = true

    /// Whether a Sync Node-only feature shows for an account (contract §1). The runtime
    /// sets the live gate; previews and Direct-only sessions hide every feature.
    var syncNodeFeatures: any SyncNodeFeatureGating = HiddenSyncNodeFeatureGate()

    /// Send Later, reminders and their mailboxes, when this session reaches a Sync Node.
    /// Nil otherwise.
    @Published public private(set) var scheduledMail: ScheduledMailModel?

    /// Installs Send Later and reminders: the session's composer offers them, a delivered
    /// draft with a reminder schedules it, and Send Now goes out through this session's
    /// ordinary send (with its Undo). That send hands an account on a reachable Sync Node to
    /// the Node's scheduler, so it goes out even if the app closes during its Undo window.
    public func installScheduledMail(_ model: ScheduledMailModel) {
        scheduledMail = model
        undoSend.nodeHandoff = model
        undoSend.onDelivered = { [weak model] draft in
            guard draft.followUpAt != nil, let model else { return }
            Task { await model.followUpAfterSend(draft) }
        }
        model.sendThroughOrdinaryPath = { [weak undoSend] draft, snapshot in
            undoSend?.schedule(draft: draft, restoring: snapshot) ?? false
        }
        // Tells the model how a Send Now ended: undone (back to pending's absence), or uncertain.
        var pendingDraftID: DraftID?
        sendNowOutcomeSubscription = undoSend.$snackbarState.sink { [weak model] state in
            guard let model else { return }
            switch state {
            case let .pending(snapshot, _):
                pendingDraftID = snapshot.draftID.map { DraftID($0) }
            case .sending:
                break
            case nil:
                if let id = pendingDraftID { model.ordinarySendEnded(id, .undone) }
                pendingDraftID = nil
            case .uncertain?:
                if let id = pendingDraftID { model.ordinarySendEnded(id, .uncertain) }
                pendingDraftID = nil
            case .sent?, .queuedForSyncNode?, .undoTooLate?, .sendingLater?, .sentLate?:
                if let id = pendingDraftID { model.ordinarySendEnded(id, .sent) }
                pendingDraftID = nil
            case .undoUnconfirmed?:
                if let id = pendingDraftID { model.ordinarySendEnded(id, .uncertain) }
                pendingDraftID = nil
            case .failed?:
                if let id = pendingDraftID { model.ordinarySendEnded(id, .failed) }
                pendingDraftID = nil
            }
        }
        composer.configureScheduling(gate: syncNodeFeatures, scheduledMail: model)
    }
    private var sendNowOutcomeSubscription: AnyCancellable?

    #if DEBUG
    /// UI tests: installs `model` together with the gate it answers to, replacing the
    /// runtime's, so the two cannot disagree.
    public func installScheduledMail(_ model: ScheduledMailModel, gate: any SyncNodeFeatureGating) {
        syncNodeFeatures = gate
        installScheduledMail(model)
    }
    #endif

    /// Snooze on Sync Node accounts, when this session reaches a Sync Node. Nil otherwise.
    @Published public private(set) var snoozedMail: SnoozedMailModel?

    /// The Sync Node's own ID for a local message: a snooze names the message the Node knows
    /// (a mirror keeps IDs of its own). Nil while the message isn't linked to the Node yet,
    /// which a snooze refuses rather than send an ID the Node doesn't know. The runtime sets
    /// it; until then nothing can be named.
    public internal(set) var nodeMessageID: (MessageID) -> MessageID? = { _ in nil }
    /// The local message a Node message ID names in an account, to open a snoozed
    /// conversation; the same ID where none is linked. The runtime sets it.
    var localMessageID: (MessageID, AccountID) -> MessageID = { id, _ in id }
    /// The conversation of a message the Node names. The runtime sets it.
    var conversationKey: (MessageID, AccountID) -> String? = { _, _ in nil }

    /// Installs reminders. Every entry point goes through `requestRemindMe`.
    public func installSnoozedMail(_ model: SnoozedMailModel) {
        model.undoLedger = actions.ledger
        snoozedMail = model
    }

    #if DEBUG
    /// UI tests: installs `model` with the gate it answers to, as `installScheduledMail` does.
    public func installSnoozedMail(_ model: SnoozedMailModel, gate: any SyncNodeFeatureGating) {
        syncNodeFeatures = gate
        installSnoozedMail(model)
    }
    #endif

    /// The Mac list rows' Remind Me…, one object for the session's life.
    private(set) lazy var snoozeRowActions = MailSnoozeRowActions(session: self)

    /// A list row's Remind Me…, as the message menu decides it: on every account, off only while
    /// read-only. Pressing it is `RemindMeRoute`'s.
    func snoozeRowEntry(for row: MessageRowModel) -> MessageMenuEntry? {
        MessageMenuModel.remindEntry(allowsMutations: allowsMailboxMutations())
    }

    /// A list row's Remind Me…: the picker, a toast or the sheet.
    func requestSnooze(for row: MessageRowModel) {
        requestRemindMe([MessageID(row.id)], anchors: [.row(row.id)])
    }

    /// The sheet for what can't run on this account, and the toasts for what can't run now.
    private(set) lazy var needsPlainpostSync = NeedsPlainpostSyncModel(
        hooks: NeedsPlainpostSyncHooks(
            // Hosted Sync's flows: `connectHostedSync`, below.
            turnOn: nil,
            finishConnecting: nil,
            openOwnServer: { [weak self] in self?.openSettingsDestination(.section(.syncNode)) },
            openAccountSync: { [weak self] in self?.openSettingsDestination(.account($0)) }
        ),
        routeFor: { [weak self] request in
            guard let self else { return .toast(RemindMeRoute.connectingToast) }
            // No conversations: compose's, or the Reminders view's, which name their account.
            return request.messageIDs.isEmpty
                ? remindMeRoute(forAccount: request.accountID, feature: request.feature)
                : remindMeRoute(for: request.messageIDs, feature: request.feature)
        },
        openPicker: { [weak self] in self?.openRemindMePicker($0.messageIDs, anchors: $0.anchors) },
        refreshFacts: { [weak self] in
            guard let self else { return }
            syncNodeFeatures.refresh()
            if let page = deviceAccount?.nodeAccountPage { Task { await page.refresh() } }
        }
    )
    /// Compose's Remind Me and Send Later: the same routes, for its From account.
    private(set) lazy var composeSchedulingRouter = ComposeSchedulingRouter(
        route: { [weak self] feature, accountID in
            self?.remindMeRoute(forAccount: accountID, feature: feature) ?? .toast(RemindMeRoute.connectingToast)
        },
        needsSync: needsPlainpostSync
    )

    // MARK: Hosted Plainpost Sync

    private(set) var isHostedSync: () -> Bool = { false }

    /// Hosted Sync's flows behind the sheet's Turn on and Finish connecting; nil hides a button.
    func connectHostedSync(turnOn: ((RemindMeFeature) -> Void)?, finishConnecting: (() -> Void)?, isHosted: @escaping () -> Bool) {
        isHostedSync = isHosted
        needsPlainpostSync.hooks = NeedsPlainpostSyncHooks(
            turnOn: turnOn, finishConnecting: finishConnecting,
            openOwnServer: needsPlainpostSync.hooks.openOwnServer, openAccountSync: needsPlainpostSync.hooks.openAccountSync
        )
    }

    private var hostedSyncClosing: AnyCancellable?

    /// The sheet's Turn on and Finish connecting open `sync`'s flow; when it closes, the sheet's
    /// request resumes or is dropped. A flow that refuses to open (`present` has its own gate; a
    /// checklist needs its accounts) is over at once, so the request can't wake on a later flow.
    func connectHostedSync(_ sync: PlainpostSyncModel, turnOnOffered: Bool = PlainpostSyncAvailability.isTurnOnOffered()) {
        let needsSync = needsPlainpostSync
        connectHostedSync(
            turnOn: turnOnOffered ? { [weak sync, weak needsSync] feature in
                sync?.present(.needsSyncSheet(feature.plainpostSyncFeature))
                if sync?.presentedEntry == nil { needsSync?.flowDidClose() }
            } : nil,
            finishConnecting: { [weak sync, weak needsSync] in
                sync?.presentChecklist()
                if sync?.presentedEntry == nil { needsSync?.flowDidClose() }
            },
            isHosted: { NodeWording.current.isHosted }
        )
        sync.openSettings = { [weak self] in self?.openSettingsDestination(.section(.syncNode)) }
        // On the next turn: a published value announces itself before it changes, and what closed
        // the flow may still be finishing.
        hostedSyncClosing = sync.$presentedEntry
            .dropFirst()
            .removeDuplicates()
            .filter { $0 == nil }
            .receive(on: DispatchQueue.main)
            .sink { [weak needsSync] _ in
                MainActor.assumeIsolated { needsSync?.flowDidClose() }
            }
    }

    private var reminderRefresher: ReminderListsRefresher?

    /// From the first window on (both apps' roots start it), the Reminders lists follow the core's word that they may
    /// have changed (`RemindersChanged`).
    func startReminderRefresh() {
        guard reminderRefresher == nil, snoozedMail != nil || scheduledMail != nil else { return }
        let refresher = ReminderListsRefresher(reload: { [weak self] in
            await self?.snoozedMail?.reload()
            await self?.scheduledMail?.reload()
        })
        reminderRefresher = refresher
        refresher.start()
    }

    /// Send & Done where the session itself shows it (the iPhone; the Mac's mailbox windows show it through
    /// `MailboxWindowRegistry`): the conversation shows Done at once with the same toast and Undo as the Mac's
    /// (`MessageActionController.performSendAndDone`, the core's undo entry once it made it). The open conversation
    /// that holds the message is the one marked Done (the reader gives way, as its own Done does).
    func showSendAndDone(_ messageID: String, gate: SendAndDoneGate) {
        var shown = messageID
        if case let .reader(openMessageID, _) = mailbox.mailboxNavigation.route,
           openMessageID == messageID || conversationMessages(openMessageID).contains(where: { $0.id.rawValue == messageID }) {
            shown = openMessageID
        }
        gate.reach = .of(scope: .reader)
        guard !actions.isPending(messageID: shown) else { return }
        actions.performSendAndDone(messageID: shown, gate: gate, scope: .reader)
    }

    /// Opens Settings at a page. The window's host sets it; then a waiting sync-failure tap opens.
    var openSettingsDestination: (PlainpostSettingsDestination) -> Void = { _ in } {
        didSet { listenForSyncFailureTaps() }
    }
    private var syncFailureTaps: AnyCancellable?

    /// A tapped "Mail sync failed" opens its account's Settings page (`PlainpostSyncFailureTap`).
    private func listenForSyncFailureTaps() {
        if syncFailureTaps == nil {
            syncFailureTaps = NotificationCenter.default.publisher(for: PlainpostSyncFailureTap.notification)
                .receive(on: DispatchQueue.main)
                .sink { [weak self] _ in MainActor.assumeIsolated { self?.openSyncFailureTap() } }
        }
        openSyncFailureTap()
    }

    func openSyncFailureTap() {
        guard let accountID = PlainpostSyncFailureTap.consume() else { return }
        openSettingsDestination(PlainpostSyncFailureTap.destination(
            for: accountID, accounts: accountSetup.accounts.map(\.id)))
    }

    /// What pressing Remind Me, Send Later or a follow-up does for these conversations, whichever
    /// entry point asked. A selection is routed account by account.
    func remindMeRoute(for messageIDs: [MessageID], feature: RemindMeFeature = .remindMe) -> RemindMeRoute {
        RemindMeRoute.combined(messageIDs.compactMap { menuAccount(forMessageID: $0.rawValue) }.map { remindMeRoute(for: $0, feature: feature) })
    }

    private func remindMeRoute(for account: Account, feature: RemindMeFeature) -> RemindMeRoute {
        remindMeRoute(forAccount: account.id, named: account.email.rawValue, feature: feature)
    }

    private func remindMeRoute(forAccount accountID: AccountID, feature: RemindMeFeature) -> RemindMeRoute {
        remindMeRoute(forAccount: accountID, named: accountEmail(accountID) ?? "", feature: feature)
    }

    private func accountEmail(_ accountID: AccountID) -> String? {
        accountSetup.accounts.first { $0.id == accountID }?.email.rawValue
    }

    private func remindMeRoute(forAccount accountID: AccountID, named accountEmail: String, feature: RemindMeFeature) -> RemindMeRoute {
        // The core's answer already weighs the account's source, its Node's features and this device's membership.
        RemindMeRoute.resolve(
            feature: feature, answer: syncNodeFeatures.answer(of: feature.syncNodeFeature, for: accountID),
            accountEmail: accountEmail, isHosted: isHostedSync()
        )
    }

    /// Whether the Reminders view has anything to list: some account is on a Node, or runs Remind Me on this
    /// device (a Direct account, decision 19). What can't be read yet counts as yes, so an empty list shows rather
    /// than the wrong offer.
    var hasNodeBackedAccount: Bool {
        directory.sections.contains { section in
            let answer = syncNodeFeatures.answer(of: .snooze, for: section.id)
            switch answer.availability {
            case .available, .availableOnDevice, .unavailable: return true
            // On a Node that lacks it or hasn't been read yet, or not known: the list shows, not an offer.
            case .hidden: return [.nodeLacksFeature, .connecting, .checkFailed].contains(answer.reason)
            }
        }
    }

    /// What the Reminders view offers in place of its list, for the first account.
    struct RemindersNeedsSync: Equatable {
        let route: RemindMeRoute
        let request: NeedsPlainpostSyncModel.PendingRequest

        /// What the variant calls the account: its address, as the sheet does.
        static func accountName(_ section: MailboxAccountSection, email: String?) -> String { email ?? section.title }
    }

    var remindersNeedsSyncContent: RemindersNeedsSync? {
        guard !hasNodeBackedAccount, let first = directory.sections.first else { return nil }
        let content = RemindersNeedsSync(
            route: remindMeRoute(forAccount: first.id, named: RemindersNeedsSync.accountName(first, email: accountEmail(first.id)), feature: .remindMe),
            request: .init(feature: .remindMe, messageIDs: [], accountID: first.id)
        )
        // A runtime whose accounts run it reads as a picker: then the list shows, not an empty page.
        return NeedsPlainpostSyncCopy(route: content.route) == nil ? nil : content
    }

    /// Remind Me on these conversations: the picker, a toast or the sheet. Nothing is queued.
    func requestRemindMe(_ messageIDs: [MessageID], anchors: [RemindMeAnchor] = []) {
        let accounts = messageIDs.compactMap { menuAccount(forMessageID: $0.rawValue) }
        guard allowsMailboxMutations() else { return }
        guard let first = accounts.first else {
            if !messageIDs.isEmpty {
                needsPlainpostSync.say(SnoozedMailModel.notSyncedLine(skipped: messageIDs.count, total: messageIDs.count))
            }
            return
        }
        // The sheet speaks of the first account that can't run it.
        let routed = accounts.map { (account: $0, route: remindMeRoute(for: $0, feature: .remindMe)) }
        let blocking = routed.first { !$0.route.canRunNow }
        needsPlainpostSync.present(
            blocking?.route ?? .picker,
            for: .init(feature: .remindMe, messageIDs: messageIDs, accountID: blocking?.account.id ?? first.id, anchors: anchors)
        )
    }

    private func openRemindMePicker(_ messageIDs: [MessageID], anchors: [RemindMeAnchor]) {
        let known = messageIDs.compactMap { messageID in
            menuAccount(forMessageID: messageID.rawValue).map { (id: messageID, accountID: $0.id) }
        }
        snoozedMail?.requestRemind(known, unresolved: messageIDs.count - known.count, anchors: anchors)
    }

    /// The local conversation a Snoozed row opens: its message as this device knows it.
    func snoozedConversationID(_ row: SnoozedRow) -> MessageID {
        localMessageID(row.messageID, row.accountID)
    }

    /// Opens a conversation from the Mac's Reminders view, which stays what the drawer shows.
    func openFromReminders(_ messageID: MessageID) {
        search.open(messageID, closesSearch: false)
        mailbox.readerOrigin = .reminders
    }

    /// Whether the message is flagged, as the store has it now.
    var isMessageFlagged: (String) -> Bool = { _ in false }
    /// The conversation was opened or acted on: a returned reminder on it is seen, on every device.
    var markReminderSeen: (String) -> Void = { _ in }

    /// Flag or Unflag, whichever the message's state calls for.
    func flagAction(forMessageID messageID: String) -> InboxMailAction {
        isMessageFlagged(messageID) ? .unflag : .flag
    }

    /// The folders a message can move to: its own account's, except `currentPath`.
    func moveDestinations(forMessageID messageID: String, excluding currentPath: String?) -> [MailFolderRef] {
        guard let accountID = menuAccount(forMessageID: messageID)?.id,
              let section = directory.sections.first(where: { $0.id == accountID }) else { return [] }
        return section.folders
            .filter { $0.path.caseInsensitiveCompare(currentPath ?? "") != .orderedSame }
            .map { MailFolderRef(accountID: $0.accountID, path: $0.path, name: $0.name, role: $0.role) }
    }

    /// The device's accounts changed: a removed account's open draft and open conversation
    /// close, so nothing is shown or sent for an account that's gone.
    func accountsChanged() {
        messageFacts.forget()
        compose.accountsChanged()
        let accounts = Set(accountSetup.accounts.map(\.id))
        if let selected = mailbox.selectedMessageID,
           let owner = accountForMessage(selected)?.id, !accounts.contains(owner) {
            mailbox.selectedMessageID = nil
        }
    }

    /// An account was removed: both chats start over and every saved chat is deleted, so
    /// nothing the agent read from that account stays on this device.
    func forgetAskMailChats() {
        agentChat.newChat()
        conversationChat.newChat()
        agentChatStore.removeAll()
    }

    /// Whether the account list lost an account (not just reloaded or gained one).
    static func removesAnAccount(from old: [Account], to new: [Account]) -> Bool {
        !Set(old.map(\.id)).isSubset(of: Set(new.map(\.id)))
    }

    /// Archive or Delete for this message's account (Gmail archives).
    func removalAction(forMessageID messageID: String) -> InboxMailAction {
        MailRemovalPolicy.primaryAction(for: menuAccount(forMessageID: messageID))
    }

    #if os(iOS)
    /// Retries a failed sync activity row shown by Mailboxes or the mailbox list: the host's
    /// own sync through `environment`, or this session's own sync otherwise.
    func retry(_ item: MailActivity, environment: MobileMailEnvironment) async {
        if item.id == MailActivity.hostSyncFailureID || item.id.hasPrefix(MailActivity.healthFailureIDPrefix) {
            await environment.retrySync()
        } else {
            await activity.retrySync()
        }
    }
    #endif

    /// The controller's open, after retiring the macOS command surfaces' mailbox source.
    func openMailboxMessage(
        _ messageID: String,
        destination: PlainpostDestination,
        from context: MailboxListContext,
        keepingFolder: Bool = false
    ) {
        commandSurfaces.invalidateMailboxSource()
        // Before the route changes, so a conversation shown moments ago is there on the
        // reader's first frame instead of its loading state.
        inboxSnapshot.showRecentThread(containing: messageID)
        mailbox.openMessage(messageID, destination: destination, from: context, keepingFolder: keepingFolder)
    }

    /// Reply or Forward from a list row: opens the message so its thread loads, then asks
    /// compose, unless the user opened something else meanwhile. Refuses while the mailbox
    /// is read-only, matching the conversation screen's Reply gate.
    func composeFromList(_ request: ComposeRequest, messageID: String, destination: PlainpostDestination) async {
        guard allowsMailboxMutations() else { return }
        // A list row: the open folder, if any, stays.
        openMailboxMessage(messageID, destination: destination, from: mailbox.currentListContext(), keepingFolder: true)
        await inboxSnapshot.refresh(selectedMessageID: messageID)
        guard mailbox.selectedMessageID == messageID else { return }
        _ = await compose.request(request)
    }

    /// Opens Quick Reply's reply. A message outside the open conversation (a Mac list row)
    /// is opened first, as Reply from a row is. Refused while the mailbox is read-only.
    func quickReply(to messageID: String, templateID: String) {
        guard allowsMailboxMutations() else { return }
        let request = ComposeRequest.quickReply(messageID: messageID, templateID: templateID)
        let isInOpenConversation = compose.thread()?.messages.contains { $0.id == messageID } == true
        if isInOpenConversation || composerPresentationPolicy == .runtimeWindow {
            presentCompose(request)
        } else {
            Task { await composeFromList(request, messageID: messageID, destination: mailbox.selectedDestination) }
        }
    }

    /// Runs Smart Inbox, then advances the mailbox; the activity line is refreshed either way.
    func refreshSmartInbox(
        using providerID: String,
        mode: PlainpostSmartInboxRunMode,
        locale: Locale
    ) async {
        guard !Task.isCancelled, aiGenerationAvailable(), aiProviderSettings.smartInboxEnabled else { return }
        defer {
            if !Task.isCancelled { smartInboxActivity.refresh(locale: locale) }
        }
        do {
            _ = try await runSmartInbox(providerID, mode, nil)
            guard !Task.isCancelled else { return }
            refreshBus.bump()
        } catch {
            // The durable activity lookup is the only processing-status
            // surface. A persisted failure supplies its own safe copy.
        }
    }

    // MARK: - Compose

    /// Asks the compose coordinator for `request` and hands a window answer to `openComposerWindow` (also a toast's
    /// button: Undo Send's Undo, a failed send's Open Draft).
    func presentCompose(_ request: ComposeRequest) {
        Task {
            await openCompose(request)
        }
    }

    /// `presentCompose` for callers already in a task, so nothing can change between their
    /// checks and the request. `thread` is the conversation a reply comes from when it isn't
    /// the reader's (the Ask Mail source reader's).
    private func openCompose(_ request: ComposeRequest, in thread: ThreadDetailModel? = nil) async {
        if case let .window(windowRequest) = await compose.request(request, in: thread) {
            openComposerWindow(windowRequest)
        }
    }

    // MARK: - Ask Mail

    /// Opens Compose on a draft the agent chat saved, as it was last saved. Refuses while the
    /// mailbox is read-only, like every other compose entry.
    func openAgentDraft(_ snapshot: ComposerRestoreSnapshot) async {
        guard allowsMailboxMutations() else { return }
        if let presentAgentDraftCompose {
            presentAgentDraftCompose(.restore(snapshot))
            return
        }
        await openCompose(.restore(snapshot))
    }

    /// Reply, Reply All or Forward from the source reader over a chat, once the reader has
    /// closed. Compose opens on the reader's conversation, over the same chat sheet, the way
    /// the chats' drafts open: both iPhone chat sheets host Compose themselves. Refused while
    /// the mailbox is read-only, like every other compose entry.
    func openSourceCompose(_ next: SourceCompose) async {
        guard allowsMailboxMutations() else { return }
        await openCompose(next.request, in: next.thread)
    }

    /// While `host` shows the conversation chat in a sheet or popover, drafts the chats open in
    /// Compose go to `present`, which closes the chat first.
    func routeAgentDrafts(to host: String, _ present: @escaping @MainActor (ComposeRequest) -> Void) {
        agentDraftComposeHost = host
        presentAgentDraftCompose = present
    }

    /// `host` closed its chat: drafts open in Compose directly again, unless another host took over.
    func stopRoutingAgentDrafts(from host: String) {
        guard agentDraftComposeHost == host else { return }
        agentDraftComposeHost = nil
        presentAgentDraftCompose = nil
    }

    /// Gives both agent chats this session's mail services, built on the first call. Safe to
    /// call on every appearance.
    func attachAgentChat() {
        let backend = agentBackend ?? makeAgentBackend(self)
        agentBackend = backend
        agentChat.attach(backend: backend)
        conversationChat.attach(backend: backend)
    }

    /// Wires AskMailHostActions to mailbox, actions and compose. Call once when the Ask Mail view
    /// appears, and again when the account sources change.
    func attachAskMailHost() {
        askMail.setHost(askMailHostActions(for: askMail, beforeOpening: {}, hostCompose: nil))
    }

    /// The ✦ pane's Ask Mail, wired like `attachAskMailHost`. `beforeOpening` runs before it
    /// opens a message or a composer, so the host can close the sheet or popover the pane is in.
    /// `openCompose` is the pane's own compose path, the one Edit in Compose takes: a reply or
    /// draft to a message of the open conversation goes there instead, so Compose opens only
    /// once the pane has closed. Without it, Compose opens as it does for global Ask Mail.
    func attachConversationAskMailHost(
        beforeOpening: @escaping @MainActor () -> Void,
        openCompose: (@MainActor (ComposeRequest) -> Void)? = nil
    ) {
        conversationAskMail.setHost(askMailHostActions(
            for: conversationAskMail, beforeOpening: beforeOpening, hostCompose: openCompose
        ))
    }

    /// `viewModel`'s host: its reply and draft targets resolve against its own answers, and it
    /// reports the problems they hit.
    private func askMailHostActions(
        for viewModel: AskMailViewModel,
        beforeOpening: @escaping @MainActor () -> Void,
        hostCompose: (@MainActor (ComposeRequest) -> Void)?
    ) -> AskMailHostActions {
        AskMailHostActions(
            openMessage: { [weak self] in
                beforeOpening()
                self?.openAskMailSource($0)
            },
            reply: { [weak self, weak viewModel] messageID in
                guard let self, let viewModel else { return }
                replyToAskMailMessage(messageID, for: viewModel, beforeOpening: beforeOpening, hostCompose: hostCompose)
            },
            openDraft: { [weak self, weak viewModel] draft in
                guard let self, let viewModel else { return }
                openAskMailDraft(draft, for: viewModel, beforeOpening: beforeOpening, hostCompose: hostCompose)
            },
            mailAction: { [weak self] action, messageIDs in
                await self?.performAskMailAction(action, messageIDs: messageIDs) ?? 0
            },
            allowsMutations: { [weak self] in self?.allowsMailboxMutations() ?? false }
        )
    }

    func openAskMailSource(_ source: MailKnowledgeSource) {
        showAskMailMessage(source.messageID.rawValue, mailboxPath: source.mailboxPath)
        Task {
            await inboxSnapshot.refresh(selectedMessageID: source.messageID.rawValue)
        }
    }

    /// Opens the Ask Mail target in the mailbox it lives in (`viewModel`'s answer source for it,
    /// or the inbox), then waits for its thread to load. Returns the thread when the message is
    /// still the one selected, so a reply is never attached to a different message.
    private func openAskMailMessageForReply(
        _ messageID: MessageID,
        for viewModel: AskMailViewModel
    ) async -> ThreadDetailModel? {
        showAskMailTarget(messageID, for: viewModel)
        await inboxSnapshot.refresh(selectedMessageID: messageID.rawValue)
        guard mailbox.selectedMessageID == messageID.rawValue else { return nil }
        let thread = inboxSnapshot.model.thread(for: mailbox.selectedDestination)
        guard thread.messages.contains(where: { $0.id == messageID.rawValue }) else { return nil }
        return thread
    }

    private func replyToAskMailMessage(
        _ messageID: MessageID,
        for viewModel: AskMailViewModel,
        beforeOpening: @MainActor () -> Void,
        hostCompose: (@MainActor (ComposeRequest) -> Void)?
    ) {
        composeAskMailReply(
            .reply(messageID: messageID.rawValue),
            to: messageID,
            for: viewModel,
            beforeOpening: beforeOpening,
            hostCompose: hostCompose
        )
    }

    private func openAskMailDraft(
        _ draft: AskMailDraftBlock,
        for viewModel: AskMailViewModel,
        beforeOpening: @MainActor () -> Void,
        hostCompose: (@MainActor (ComposeRequest) -> Void)?
    ) {
        let request = ComposeRequest.aiDraftReply(
            messageID: draft.replyToMessageID.rawValue,
            bodyMarkdown: draft.body,
            recipient: draft.recipientAddress
        )
        composeAskMailReply(
            request,
            to: draft.replyToMessageID,
            for: viewModel,
            beforeOpening: beforeOpening,
            hostCompose: hostCompose
        )
    }

    /// Opens Compose for an Ask Mail reply or draft to `messageID`. A host compose path takes a
    /// message of the open conversation as it is. Otherwise the target opens in the mailbox
    /// first, and Compose follows once it has loaded, or at once in a runtime window. A target
    /// that can't be opened is reported in `viewModel`.
    private func composeAskMailReply(
        _ request: ComposeRequest,
        to messageID: MessageID,
        for viewModel: AskMailViewModel,
        beforeOpening: @MainActor () -> Void,
        hostCompose: (@MainActor (ComposeRequest) -> Void)?
    ) {
        guard allowsMailboxMutations() else { return }
        if let hostCompose, openConversationHolds(messageID) {
            hostCompose(request)
            return
        }
        beforeOpening()
        if composerPresentationPolicy == .runtimeWindow {
            showAskMailTarget(messageID, for: viewModel)
            presentCompose(request)
            Task { await inboxSnapshot.refresh(selectedMessageID: messageID.rawValue) }
            return
        }
        Task {
            guard await openAskMailMessageForReply(messageID, for: viewModel) != nil else {
                viewModel.reportHostProblem(Self.askMailReplyTargetUnavailable)
                return
            }
            await openCompose(request)
        }
    }

    /// The open conversation, the thread Compose replies in, holds `messageID`.
    private func openConversationHolds(_ messageID: MessageID) -> Bool {
        guard mailbox.selectedMessageID != nil, let thread = compose.thread() else { return false }
        return thread.messages.contains { $0.id == messageID.rawValue }
    }

    /// An Ask Mail answer card's button, the person's: one `PerformAction` for the section (agent-actions slice 9).
    /// How many of its messages changed.
    private func performAskMailAction(_ action: InboxMailAction, messageIDs: [MessageID]) async -> Int {
        guard allowsMailboxMutations() else { return 0 }
        let outcomes = await actions.performNamed(action, messageIDs: messageIDs.map(\.rawValue))
        return outcomes.values.filter { if case .succeeded = $0 { true } else { false } }.count
    }

    /// Shows an Ask Mail target in the mailbox `viewModel`'s answer source names, or the inbox.
    private func showAskMailTarget(_ messageID: MessageID, for viewModel: AskMailViewModel) {
        showAskMailMessage(
            messageID.rawValue,
            mailboxPath: viewModel.source(for: messageID)?.mailboxPath ?? "INBOX"
        )
    }

    func showAskMailMessage(_ messageID: String, mailboxPath: String) {
        willShowAskMailMessage()
        let destination: PlainpostDestination
        switch mailboxPath.lowercased() {
        case let path where path.contains("sent"):
            destination = .sent
        case let path where path.contains("archive") || path.contains("all mail"):
            destination = .archive
        default:
            destination = .allInboxes
        }
        openMailboxMessage(messageID, destination: destination, from: .mailbox(destination: destination))
        invalidateInboxSnapshot()
    }

    static func mailSearchAccounts(_ accountSetup: AccountSetupViewModel) -> [MailSearchAccount] {
        accountSetup.accounts.map {
            MailSearchAccount(
                id: $0.id,
                displayName: $0.displayName.isEmpty ? $0.email.rawValue : $0.displayName,
                email: $0.email.rawValue
            )
        }
    }
}

extension MailSession {
    /// Builds a session from a runtime's (or a preview's) parts, resolving the same defaults
    /// and starting mailbox `PlainpostRootView(viewModel:…)` always has. Every default is a
    /// preview value.
    static func make(
        viewModel: InboxViewModel = .placeholder(),
        accountSetup: AccountSetupViewModel = .preview(),
        deviceAccount: DeviceAccountModel? = nil,
        mailSearch: MailSearchViewModel = .designTips(),
        approvalQueue: ApprovalQueueViewModel = .preview(),
        composer: ComposerViewModel = .preview(),
        undoSendCoordinator: UndoSendCoordinator? = nil,
        auditLog: AuditLogViewModel = .preview(),
        commandCenter: CommandCenterViewModel = .preview(),
        aiAssistant: ThreadAIAssistantViewModel = .preview(),
        threadSummaries: ThreadSummaryModel? = nil,
        autoDraftCard: AutoDraftCardModel? = nil,
        autoDraftMarkers: AutoDraftMarkers? = nil,
        askMail: AskMailViewModel = .preview(),
        conversationAskMail: AskMailViewModel = .preview(),
        conversationActionDetector: any ConversationActionDetecting = NoConversationActionDetector(),
        aiProviderSettings: AIProviderSettingsViewModel = .production(),
        translationSettings: TranslationLanguageSettingsViewModel? = nil,
        threadTranslation: ThreadTranslationViewModel? = nil,
        inboxMailActions: InboxMailActionViewModel = .preview(),
        nodeSettings: SyncNodeSettingsViewModel? = nil,
        nodeMailModeStatus: NodeMailModeStatusModel? = nil,
        attachmentState: PlainpostAttachmentState? = nil,
        mailRules: MailRulesViewModel = .preview(),
        mailLabels: MailLabelsViewModel = .preview(),
        blockRuleOperations: BlockRuleOperations = .unavailable,
        mailTemplates: SnippetsViewModel = .preview(),
        messageLabelActions: MessageLabelActions = .preview(),
        openMessage: @escaping (String) async throws -> Void = { _ in },
        openAttachment: @escaping (MailAttachment) async -> Void = { _ in },
        loadForwardAttachments: @escaping (String) async -> (attachments: [DraftAttachment], unavailable: [String]) = { _ in ([], []) },
        loadInlineImages: @escaping @MainActor (String) -> [InlineImagePart] = { _ in [] },
        downloadInlineImages: @escaping @MainActor (String) async -> Bool = { _ in false },
        loadAttachmentPreview: @escaping @MainActor (MailAttachment) async -> Data? = { _ in nil },
        localDrafts: LocalDraftActions = .none,
        initialDestination: PlainpostDestination? = nil,
        initialSelectedMessageID: String? = nil,
        loadMailboxDirectory: @escaping () async -> [MailboxAccountSection] = { [] },
        contactDirectory: ContactDirectoryModel? = nil,
        loadCorrespondents: @escaping () async -> CorrespondentHistory = { .empty },
        onAccountSetupConnected: @escaping (AccountID) -> Void = { _ in },
        showsSearch: Bool = false,
        showsComposer: Bool = false,
        composerPresentationPolicy: ComposerPresentationPolicy = .embedded,
        commitDelay: MailCommitDelay = .zero,
        viewModelProvider: ((String?) async -> InboxViewModel)? = nil,
        loadMoreViewModelProvider: ((String?) async -> InboxViewModel)? = nil,
        threadProvider: ((String) async -> ThreadDetailModel?)? = nil,
        invalidateInboxSnapshot: @escaping () -> Void = {},
        configureAIAssistant: @escaping (ThreadAIAssistantViewModel, String) -> Void = { _, _ in },
        configureAskMail: @escaping (AskMailViewModel, String) -> Void = { _, _ in },
        configureThreadTranslation: @escaping (ThreadTranslationViewModel, String) -> Void = { _, _ in },
        refreshMailSearchMailboxes: @escaping (Bool) async -> Void = { _ in },
        refreshSmartInbox: @escaping (
            String,
            PlainpostSmartInboxRunMode,
            String?
        ) async throws -> String = { _, _, _ in "Up to date" },
        aiGenerationAvailable: (() -> Bool)? = nil,
        allowsMailboxMutations: @escaping () -> Bool = { true },
        // These five only build the preview/test maintenance model; a runtime passes its
        // own `maintenance:` (built by `makeMailMaintenanceViewModel`) and omits them.
        mailSyncCoordinator: MailSyncCoordinator = MailSyncCoordinator(),
        smartInboxActivityJob: @escaping () -> PlainpostDurableJob? = { nil },
        activeSmartInboxRerunJob: (() -> PlainpostDurableJob?)? = nil,
        pauseSmartInboxJob: @escaping (String) throws -> Void = { _ in },
        resumeSmartInboxJob: @escaping (String) async throws -> Void = { _ in },
        composerActivity: PlainpostComposerActivity? = nil,
        accountForMessage: @escaping (String) -> Account? = { _ in nil },
        loadFolderRows: @escaping (AccountID, String, Bool, String?, Int) async throws -> MailRowsPage = { _, _, _, _, _ in
            .empty
        },
        maintenance runtimeMaintenance: MailMaintenanceViewModel? = nil,
        makeAgentBackend: @escaping (MailSession) -> any MailAgentBackend = { _ in PreviewMailAgentBackend() },
        agentChatStore: AgentChatStore = .scratch
    ) -> MailSession {
        let resolvedAIGenerationAvailability = aiGenerationAvailable
            ?? { PlainpostAIGenerationPolicy.allowsRuns() }
        #if os(iOS)
        let requestedInitialDestination = initialDestination
            ?? (viewModel.needsFirstAccount ? .settings : .smartInbox)
        #else
        let requestedInitialDestination = initialDestination ?? .smartInbox
        #endif
        let resolvedInitialDestination = requestedInitialDestination == .smartInbox && !aiProviderSettings.smartInboxEnabled
            ? .allInboxes : requestedInitialDestination
        let initialContext = MailboxListContext.mailbox(destination: resolvedInitialDestination)
        var initialNavigation = MailboxWorkspaceNavigationState(initialContext: initialContext)
        if let initialSelectedMessageID {
            initialNavigation.openReader(messageID: initialSelectedMessageID, from: initialContext)
        }
        // A runtime builds its maintenance model once, through
        // `PlainpostAppRuntime.makeMailMaintenanceViewModel`, so every Settings
        // surface follows the same Low Power gate. Previews build their own.
        let smartInboxActivity = runtimeMaintenance?.smartInboxActivity ?? SmartInboxActivityCoordinator(
            jobProvider: smartInboxActivityJob,
            pause: pauseSmartInboxJob,
            resume: resumeSmartInboxJob
        )
        let maintenance = runtimeMaintenance ?? MailMaintenanceViewModel(
            accountSetup: accountSetup,
            syncCoordinator: mailSyncCoordinator,
            smartInboxActivity: smartInboxActivity,
            activeRerunJob: activeSmartInboxRerunJob ?? {
                smartInboxActivity.isRerunActive
                    ? smartInboxActivity.job
                    : nil
            },
            selectedProviderID: { aiProviderSettings.selectedProviderID },
            aiGenerationAvailable: resolvedAIGenerationAvailability,
            smartInboxSettings: aiProviderSettings,
            rerun: refreshSmartInbox
        )
        let fallbackProviderIdentity = PlainpostRootView.translationProviderIdentity(
            providerID: aiProviderSettings.selectedProviderID
        )
        return MailSession(
            inbox: viewModel,
            inboxProvider: viewModelProvider,
            loadMoreInboxProvider: loadMoreViewModelProvider,
            threadProvider: threadProvider,
            initialDestination: resolvedInitialDestination,
            initialSelectedMessageID: initialSelectedMessageID,
            initialNavigation: initialNavigation,
            directory: MailboxDirectoryModel(load: loadMailboxDirectory),
            recipientSuggestions: RecipientSuggestionProvider(
                // Without one, the host gives it its own (`useContacts`): the Mac's comes from
                // the environment.
                contacts: contactDirectory,
                history: loadCorrespondents
            ),
            accountSetup: accountSetup,
            deviceAccount: deviceAccount,
            mailSearch: mailSearch,
            approvalQueue: approvalQueue,
            composer: composer,
            undoSend: undoSendCoordinator
                ?? UndoSendCoordinator(sender: UnconfiguredDirectComposerSender()),
            auditLog: auditLog,
            commandCenter: commandCenter,
            aiAssistant: aiAssistant,
            threadSummaries: threadSummaries,
            autoDraftCard: autoDraftCard,
            autoDraftMarkers: autoDraftMarkers,
            askMail: askMail,
            conversationAskMail: conversationAskMail,
            conversationActionDetector: conversationActionDetector,
            aiProviderSettings: aiProviderSettings,
            translationSettings: translationSettings
                ?? TranslationLanguageSettingsViewModel(
                    options: [
                        TranslationLanguageOption(
                            id: TranslationLanguageCatalog.defaultLanguageID,
                            localizedName: "English"
                        ),
                    ]
                ),
            threadTranslation: threadTranslation
                ?? ThreadTranslationViewModel(
                    handler: UnconfiguredThreadTranslationHandler(
                        providerID: fallbackProviderIdentity.providerID,
                        modelID: fallbackProviderIdentity.modelID
                    )
                ),
            inboxMailActions: inboxMailActions,
            nodeSettings: nodeSettings,
            nodeStatus: nodeMailModeStatus ?? NodeMailModeStatusModel.inactive(),
            attachmentState: attachmentState ?? PlainpostAttachmentState(accountID: nil),
            mailRules: mailRules,
            mailLabels: mailLabels,
            blockRuleOperations: blockRuleOperations,
            mailTemplates: mailTemplates,
            messageLabelActions: messageLabelActions,
            smartInboxActivity: smartInboxActivity,
            maintenance: maintenance,
            composerActivity: composerActivity,
            composerPresentationPolicy: composerPresentationPolicy,
            commitDelay: commitDelay,
            showsComposer: showsComposer,
            showsSearch: showsSearch,
            ownAddresses: { [accountSetup] in MailSession.ownAddresses(of: accountSetup) },
            loadForwardAttachments: loadForwardAttachments,
            openMessage: openMessage,
            openAttachment: openAttachment,
            loadInlineImages: loadInlineImages,
            downloadInlineImages: downloadInlineImages,
            loadAttachmentPreview: loadAttachmentPreview,
            localDrafts: localDrafts,
            invalidateInboxSnapshot: invalidateInboxSnapshot,
            refreshMailSearchMailboxes: refreshMailSearchMailboxes,
            runSmartInbox: refreshSmartInbox,
            aiGenerationAvailable: resolvedAIGenerationAvailability,
            allowsMailboxMutations: allowsMailboxMutations,
            configureAIAssistant: configureAIAssistant,
            configureAskMail: configureAskMail,
            configureThreadTranslation: configureThreadTranslation,
            onAccountSetupConnected: onAccountSetupConnected,
            accountForMessage: accountForMessage,
            loadFolderRows: loadFolderRows,
            makeAgentBackend: makeAgentBackend,
            agentChatStore: agentChatStore
        )
    }

    /// A session of preview view models and no-op runtime hooks.
    static func preview() -> MailSession {
        make()
    }
}

/// An account's drafts saved in this app's composer, as the Drafts folder shows them.
struct LocalDraftActions {
    let load: @MainActor (AccountID) -> [Draft]
    let snapshot: @MainActor (Draft) -> ComposerRestoreSnapshot
    let discard: @MainActor (Draft) throws -> Void
    /// What the account's drafts' newest Send through the mail intent journal came to, keyed
    /// by draft. `MailSession.draftSendProblems` weighs it against scheduled sends.
    var sendOutcomes: @MainActor (AccountID) -> [DraftID: DraftSendOutcome] = { _ in [:] }
    /// The accounts whose drafts the app shows.
    var accounts: @MainActor () -> [AccountID] = { [] }
    /// The saved drafts that answer a conversation, for the list's "Draft".
    var replyThreads: @Sendable () -> [ReplyDraftRef] = { [] }

    static let none = LocalDraftActions(
        load: { _ in [] },
        snapshot: { ComposerRestoreSnapshot(savedDraft: $0, sourceMessageID: nil) },
        discard: { _ in }
    )
}

/// A draft in Drafts whose Send didn't go out, for the "Not Sent" list.
struct NotSentDraft: Identifiable, Equatable {
    let draft: Draft
    let problem: DraftSendProblem
    var id: DraftID { draft.id }
}

extension MailSession {
    /// The conversation's saved reply as Drafts would reopen it: a draft already on its way out
    /// (a Send within its Undo time) doesn't count. `conversation` names its threads and messages,
    /// and the drafts whose server copies are in it (`ComposeCoordinator.conversationIDs(of:)`).
    func savedReplyDraft(_ conversation: [String]) -> ComposerRestoreSnapshot? {
        let named = Set(conversation)
        let ids = Set(localDrafts.replyThreads().filter {
            (named.contains($0.threadID) || named.contains($0.draftID)) && !replyDrafts.isEnded($0.draftID)
        }.map(\.draftID))
        guard !ids.isEmpty else { return nil }
        return localDrafts.accounts().lazy
            .compactMap { self.localDrafts.load($0).first { ids.contains($0.id.rawValue) } }
            .first.map(localDrafts.snapshot)
    }

    /// The account's drafts whose newest Send didn't go out (or may have): the journal's
    /// outcome and the Node's scheduled sends' (`ScheduledMailModel.sendOutcomes`), the
    /// newer winning (`DraftSendOutcome.newest`).
    func draftSendProblems(_ accountID: AccountID) -> [DraftID: DraftSendProblem] {
        let journal = localDrafts.sendOutcomes(accountID)
        let scheduled = scheduledMail?.sendOutcomes ?? [:]
        var problems: [DraftID: DraftSendProblem] = [:]
        for draftID in Set(journal.keys).union(scheduled.keys) {
            if let problem = DraftSendOutcome.newest(journal[draftID], scheduled[draftID])?.problem { problems[draftID] = problem }
        }
        return problems
    }

    /// Fires when a Send ends (the snackbar moves on) or the Node's scheduled sends are read
    /// again: what `draftSendProblems` says may have changed.
    var draftSendChanges: AnyPublisher<Void, Never> {
        let sends = undoSend.$snackbarState.map { _ in () }.eraseToAnyPublisher()
        guard let scheduledMail else { return sends }
        return sends.merge(with: scheduledMail.$sendOutcomes.map { _ in () }).eraseToAnyPublisher()
    }

    /// Every shown account's drafts whose Send didn't go out, in Drafts order.
    func notSentDrafts() -> [NotSentDraft] {
        savedDrafts().compactMap { entry in entry.problem.map { NotSentDraft(draft: entry.draft, problem: $0) } }
    }

    /// Whether a draft's row offers Send Now, on every app's list. Only on the account's Node: there
    /// a copy another device already sent is refused (its draft is a tombstone), while in fallback
    /// it would go straight to the provider, and a device can't see another's send without the Node.
    func offersSendNow(_ draft: Draft, problem: DraftSendProblem?) -> Bool {
        problem?.offersSendNow == true && allowsSendNow(draft)
    }

    private func allowsSendNow(_ draft: Draft) -> Bool {
        allowsMailboxMutations() && syncNodeFeatures.availability(of: .scheduledSend, for: draft.accountID) == .available
    }

    /// A Not Sent row's Send Now: the ordinary send, with its Undo. False while another send
    /// holds the snackbar, which then shows, or where Send Now isn't offered; the draft stays in Drafts.
    @discardableResult
    func sendDraftNow(_ draft: Draft) -> Bool {
        guard allowsSendNow(draft) else { return false }
        return undoSend.schedule(draft: draft, restoring: localDrafts.snapshot(draft))
    }

    /// Every shown account's drafts saved in this app's composer, with what became of a Send.
    func savedDrafts() -> [(draft: Draft, problem: DraftSendProblem?)] {
        localDrafts.accounts().flatMap { accountID in
            let problems = draftSendProblems(accountID)
            return localDrafts.load(accountID).map { (draft: $0, problem: problems[$0.id]) }
        }
    }
}
