import os
import Combine
import CryptoKit
import Foundation
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostAI
import PlainpostAccounts
import PlainpostCalendarPresentation
import PlainpostCore
import PlainpostDB
import PlainpostLocalServer
import PlainpostProtocolTypes
import PlainpostNodeTransport
import PlainpostNotificationAvatar
import PlainpostOperations
import PlainpostProtocolTypes
#if os(iOS)
import UIKit
#elseif os(macOS)
import AppKit
#endif

/// Timings of a notification tap, from the tap to the reader's body, in the device log.
public let notificationOpenLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "notification-open")
/// Timings of a launch, from the app's start to its first mail on screen, in the device log.
public let launchTimingLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "launch")

/// A notification tap is resolved only against locally authenticated mail.
/// Unknown opaque tokens deliberately land on All Inboxes rather than
/// exposing or guessing a message identifier.
public enum PlainpostNotificationOpenDestination: Equatable, Sendable {
    case message(String)
    case accountInbox(String)
    case allInboxes
    /// The tap named a message this device no longer has (its account was removed, or the
    /// message is gone): All Inboxes, saying so.
    case messageUnavailable
    /// The tap named a message the device couldn't fetch because its Sync Node didn't
    /// answer: All Inboxes, saying so.
    case syncNodeUnreachable
    /// A follow-up alert's tap (#95): the sent message's conversation, opened from Reminders; nil (it isn't in this
    /// device's mail yet, or any more): the Reminders list, where the follow-up is.
    case followUp(messageID: String?)
    /// A missed Send Later alert's tap (#95): the kept draft, opened in Drafts' Not Sent.
    case draft(accountID: String, draftID: String)

    /// Where a tap on one of this device's job alerts opens (`DeviceJobAlertTap`, posted by the Mac service).
    /// `sentMessageID` finds the sent message a follow-up watches.
    public static func resolve(_ tap: DeviceJobAlertTap, sentMessageID: (AccountID, DraftID) -> MessageID?) -> Self {
        switch tap {
        case .followUp(let accountID, let draftID): .followUp(messageID: sentMessageID(accountID, draftID)?.rawValue)
        case .missedSend(let accountID, let draftID): .draft(accountID: accountID.rawValue, draftID: draftID.rawValue)
        }
    }

    /// Resolves through an app-owned mapping persisted when the authenticated
    /// Node projection is materialized.  The notification token is an opaque
    /// digest and must never be compared directly with a message identifier.
    public static func resolve(token: String, deepLinkMapping: [String: String]) -> Self {
        resolve(
            token: token,
            messageMapping: deepLinkMapping,
            accountInboxMapping: [:]
        )
    }

    public static func resolve(
        token: String,
        messageMapping: [String: String],
        accountInboxMapping: [String: String]
    ) -> Self {
        guard !token.isEmpty, token.utf8.count <= 256,
              !token.contains(where: { $0 == "\0" || $0.isNewline }) else {
            return .allInboxes
        }
        if let messageID = messageMapping[token], Self.isSafeIdentifier(messageID) {
            return .message(messageID)
        }
        if let accountID = accountInboxMapping[token], Self.isSafeIdentifier(accountID) {
            return .accountInbox(accountID)
        }
        return .allInboxes
    }

    @available(*, deprecated, message: "Use resolve(token:deepLinkMapping:) with the persisted opaque-token mapping.")
    public static func resolve(token: String, locallyAvailableIDs: Set<String>) -> Self {
        resolve(token: token, deepLinkMapping: Dictionary(uniqueKeysWithValues: locallyAvailableIDs.map { ($0, $0) }))
    }

    private static func isSafeIdentifier(_ value: String) -> Bool {
        !value.isEmpty && value.utf8.count <= 256
            && !value.contains(where: { $0 == "\0" || $0.isNewline })
    }
}

public struct PlainpostNotificationAttentionContext: Equatable, Sendable {
    public let visibleMessageToken: String?
    public let visibleAccountInboxTokens: Set<String>

    public init(
        visibleMessageToken: String?,
        visibleAccountInboxTokens: Set<String>
    ) {
        self.visibleMessageToken = visibleMessageToken
        self.visibleAccountInboxTokens = visibleAccountInboxTokens
    }
}

public struct PlainpostNotificationInboxScope: Equatable, Sendable {
    public let accountID: String
    public let messageIDs: Set<String>
    public let accountIdentity: MailboxAccountIdentity

    public init(
        accountID: String,
        messageIDs: Set<String>,
        accountIdentity: MailboxAccountIdentity
    ) {
        self.accountID = accountID
        self.messageIDs = messageIDs
        self.accountIdentity = accountIdentity
    }

    public func apply(to viewModel: InboxViewModel) -> InboxViewModel {
        let rows = viewModel.classicRows.filter { messageIDs.contains($0.id) }
        return InboxViewModel(
            chrome: viewModel.chrome,
            sidebarItems: viewModel.sidebarItems,
            classicRows: rows,
            selectedThread: viewModel.selectedThread,
            aiIndexStatus: viewModel.aiIndexStatus,
            requiresAccountSetup: viewModel.requiresAccountSetup,
            setupSource: viewModel.setupSource,
            accountIdentity: accountIdentity,
            totalRowCount: messageIDs.count,
            hasMoreRows: rows.count < messageIDs.count,
            mailboxLoadFailure: viewModel.mailboxLoadFailure,
            mailboxRevision: viewModel.mailboxRevision,
            contentRevision: viewModel.contentRevision
        )
    }
}

public enum PlainpostNotificationAttentionUpdate: Sendable {
    case set(sourceID: UUID, context: PlainpostNotificationAttentionContext)
    case remove(sourceID: UUID)

    public func post(center: NotificationCenter = .default) {
        center.post(name: .plainpostNotificationAttentionUpdate, object: self)
    }
}

public extension Notification.Name {
    static let plainpostNotificationAttentionUpdate = Notification.Name(
        "PlainpostNotificationAttentionUpdate"
    )
}

public struct PlainpostNotificationPresentationPolicy: Equatable, Sendable {
    public let showsBanner: Bool
    public let addsToList: Bool
    public let playsSound: Bool
    public let updatesBadge: Bool

    public init(
        showsBanner: Bool,
        addsToList: Bool,
        playsSound: Bool,
        updatesBadge: Bool
    ) {
        self.showsBanner = showsBanner
        self.addsToList = addsToList
        self.playsSound = playsSound
        self.updatesBadge = updatesBadge
    }

    public static func resolve(
        isApplicationActive: Bool,
        openToken: String?,
        contexts: [PlainpostNotificationAttentionContext],
        playsSound: Bool
    ) -> Self {
        let isRelevant = isApplicationActive && openToken.map { token in
            contexts.contains {
                $0.visibleMessageToken == token
                    || $0.visibleAccountInboxTokens.contains(token)
            }
        } == true
        return Self(
            showsBanner: !isRelevant,
            addsToList: true,
            playsSound: !isRelevant && playsSound,
            updatesBadge: false
        )
    }
}

/// The app/runtime seam for the server-derived opaque notification identity.
/// Implementations must only return a locally authenticated message ID.
public protocol PlainpostNotificationDeepLinkResolving: Sendable {
    func messageID(forOpaqueToken token: String) async -> String?
}

public protocol PlainpostNotificationDeepLinkRefreshing: Sendable {
    func refreshForNotification() async
}

import PlainpostOperationRuntime
import PlainpostServiceIPC
import OSLog
import SwiftUI

public struct PlainpostAttachmentArtifact: Equatable, Sendable {
    public let url: URL
    public let filename: String
    public let isShareable: Bool

    public init(url: URL, filename: String, isShareable: Bool = true) {
        self.url = url
        self.filename = filename
        self.isShareable = isShareable
    }

    public func cleanup() throws {
        try FileManager.default.removeItem(at: url.deletingLastPathComponent())
    }
}

struct SmartInboxClassificationResultPresentation {
    static func status(
        providerDisplayName: String,
        updated: Int,
        unchanged: Int,
        failed: Int
    ) -> String {
        guard updated + unchanged + failed > 0 else {
            return "Up to date"
        }
        return "Categorized with \(providerDisplayName): \(updated) updated, "
            + "\(unchanged) unchanged, \(failed) failed."
    }
}

public enum PlainpostSmartInboxMaintenanceError: Error, Equatable, Sendable {
    case rerunAlreadyActive
}

public enum PlainpostRuntimeAccountAccess: Equatable, Sendable {
    case readWrite
    case cachedReadOnly
}

public struct PlainpostAppRuntimeConfiguration: Sendable, Equatable {
    public let databaseURL: URL
    public let selectedAccountID: AccountID?
    public let selectedNodeSource: AccountMailSource?
    let serviceClient: any PlainpostServiceClientProtocol
    var runtimeDependencies:
        (any PlainpostAppRuntimeDependencyProviding)?
    public let mailAuthority: (any PlainpostMailAuthority)?
    private let serviceClientIdentity: UUID?
    private var runtimeDependenciesIdentity: UUID?
    private let mailAuthorityIdentity: UUID?
    #if DEBUG
    public let keychainService: String
#endif
    /// Who may call the Local API (issue #18): Plainpost's signed browser native host. Tests whose client is the
    /// unsigned test process set `.anySameUserPeerForTesting`. Not part of `==`.
    var localAPIPeerPolicy: LocalAPIPeerPolicy = .signedBrowserHost

    public var localAPISocketURL: URL {
        databaseURL.deletingLastPathComponent()
            .appendingPathComponent("LocalAPI-v1.sock")
    }

    public init(
        databaseURL: URL = Self.defaultDatabaseURL(),
        serviceClient: (any PlainpostServiceClientProtocol)? = nil,
        selectedAccountID: AccountID? = nil,
        mailAuthority: (any PlainpostMailAuthority)? = nil,
        selectedNodeSource: AccountMailSource? = nil
    ) {
        let resolvedServiceClient = serviceClient ?? PlainpostServiceClient()
        self.databaseURL = databaseURL
        self.selectedAccountID = selectedAccountID
        self.selectedNodeSource = selectedNodeSource
        self.serviceClient = resolvedServiceClient
        self.runtimeDependencies = nil
        self.mailAuthority = mailAuthority
        self.serviceClientIdentity = serviceClient == nil ? nil : UUID()
        self.runtimeDependenciesIdentity = nil
        self.mailAuthorityIdentity = mailAuthority == nil ? nil : UUID()
        #if DEBUG
        self.keychainService = "Plainpost"
        #endif
    }

    public init(
        databaseURL: URL,
        serviceClient: (any PlainpostServiceClientProtocol)? = nil,
        mailAuthority: (any PlainpostMailAuthority)? = nil,
        runtimeDependencies: any PlainpostAppRuntimeDependencyProviding
    ) {
        self.databaseURL = databaseURL
        self.selectedAccountID = nil
        self.selectedNodeSource = nil
        self.serviceClient = serviceClient ?? PlainpostServiceClient()
        self.runtimeDependencies = runtimeDependencies
        self.mailAuthority = mailAuthority
        self.serviceClientIdentity = serviceClient == nil ? nil : UUID()
        self.runtimeDependenciesIdentity = UUID()
        self.mailAuthorityIdentity = mailAuthority == nil ? nil : UUID()
        #if DEBUG
        self.keychainService = "Plainpost"
        #endif
    }

    #if DEBUG
    public init(
        databaseURL: URL = Self.defaultDatabaseURL(), keychainService: String,
        serviceClient: (any PlainpostServiceClientProtocol)? = nil,
        runtimeDependencies:
            (any PlainpostAppRuntimeDependencyProviding)? = nil,
        mailAuthority: (any PlainpostMailAuthority)? = nil
    ) {
        let resolvedServiceClient = serviceClient ?? PlainpostServiceClient()
        self.databaseURL = databaseURL
        self.selectedAccountID = nil
        self.selectedNodeSource = nil
        self.serviceClient = resolvedServiceClient
        self.runtimeDependencies = runtimeDependencies
        self.mailAuthority = mailAuthority
        self.serviceClientIdentity = serviceClient == nil ? nil : UUID()
        self.runtimeDependenciesIdentity = runtimeDependencies == nil ? nil : UUID()
        self.mailAuthorityIdentity = mailAuthority == nil ? nil : UUID()
        self.keychainService = keychainService
    }
#endif

    public static func == (lhs: Self, rhs: Self) -> Bool {
        let commonFieldsMatch =
            lhs.databaseURL == rhs.databaseURL
            && lhs.selectedAccountID == rhs.selectedAccountID
            && lhs.selectedNodeSource == rhs.selectedNodeSource
            && lhs.serviceClientIdentity == rhs.serviceClientIdentity
            && lhs.runtimeDependenciesIdentity == rhs.runtimeDependenciesIdentity
            && lhs.mailAuthorityIdentity == rhs.mailAuthorityIdentity
        #if DEBUG
        return commonFieldsMatch && lhs.keychainService == rhs.keychainService
        #else
        return commonFieldsMatch
        #endif
    }

    #if DEBUG
    public func withRuntimeDependencies(
        _ runtimeDependencies:
            any PlainpostAppRuntimeDependencyProviding
    ) -> Self {
        var configuration = self
        configuration.runtimeDependencies = runtimeDependencies
        configuration.runtimeDependenciesIdentity = UUID()
        return configuration
    }
    #endif

    public static func defaultDatabaseURL(
        fileManager: FileManager = .default
    ) -> URL {
        let baseDirectory = fileManager.urls(for: .applicationSupportDirectory, in: .userDomainMask).first
            ?? fileManager.temporaryDirectory
        return baseDirectory
            .appendingPathComponent("Plainpost", isDirectory: true)
            .appendingPathComponent("Plainpost.sqlite")
    }
}

@MainActor
public final class PlainpostAppTranslationState {
    public let languageSettings: TranslationLanguageSettingsViewModel

    public init(languageSettings: TranslationLanguageSettingsViewModel) {
        self.languageSettings = languageSettings
    }
}

@MainActor
public final class PlainpostAppRuntime {
    #if os(iOS)
    nonisolated static let splitsStore = true
    #else
    nonisolated static let splitsStore = false
    #endif

    /// A Mac runtime under XCTest has no service to split its database (P4-f0): on one no writer has migrated yet
    /// it splits it itself, as the service would, since the store's message reads go to the core file (P5-r1). A
    /// database a writer already migrated (the startup tests' service stand-ins) keeps the app a reader. Always
    /// false in release builds and on the iPhone, which splits its own.
    nonisolated static func standsInForTheService(databaseAt path: String) -> Bool {
        #if DEBUG && os(macOS)
        return SQLiteMailStore.runsUnderXCTest && !SQLiteMailStore.writerHasMigrated(databaseAt: path)
        #else
        return false
        #endif
    }

    /// The account the mail the user is in belongs to (an account-scoped list, or one account's folder), which a
    /// new message sends from by default (`ComposerFromAccountPreference`); nil for every account's mail. The
    /// shells report it through `MailSession.reportComposeContext`: the iPhone's list, the Mac's last window
    /// to change or come to the front.
    var composeContextAccountID: AccountID?

    /// What the storage update asks the mail window to show (`MailStoreUpdateNoticeStrip`), on both apps.
    public var mailStoreUpdateNotice: MailStoreUpdateNotice? { MailStoreUpdateNotice.current(for: store) }

    /// The user closed the strip: a notice that can be closed (a rebuilt store, sends that may have
    /// been sent) doesn't come back. Returns the notice to show now.
    @discardableResult
    public func dismissMailStoreUpdateNotice() -> MailStoreUpdateNotice? {
        if let notice = mailStoreUpdateNotice { MailStoreUpdateNotice.acknowledge(notice, in: store) }
        return mailStoreUpdateNotice
    }

    static let guiMailOperationJobKinds: Set<PlainpostOperationKind> = [.approvedDelivery, .denySend]

    public let configuration: PlainpostAppRuntimeConfiguration
    public let store: SQLiteMailStore
    /// The template library every surface of this runtime shares: Settings, every composer
    /// (embedded and Mac windows) and Quick Reply.
    public private(set) lazy var mailTemplates = SnippetsViewModel(store: store)
    public private(set) lazy var signatures = SignaturesViewModel(
        store: store,
        accounts: { [store] in store.accounts.map { (id: $0.id, address: $0.email.rawValue, title: $0.displayName) } },
        hasNodeAccount: { [weak self] in !(self?.nodeMailSources().isEmpty ?? true) }
    )
    private var hasRegisteredTemplateRecordSync = false
    private var hasRegisteredWritingStyleRecordSync = false
    private var hasRegisteredSplitRecordSync = false
    #if os(macOS)
    private var reminderReturnNotifier: ReminderReturnNotifier?
    #endif
    /// A Direct account's Remind Me on this device and its alerts (decision 19, P6-d1s; `installDirectReminders`).
    var directReminderJobs: (any DirectReminderJobs)?
    var localReminderNotifier: LocalReminderNotifier?
    private var hasRegisteredCalendarRecordSync = false
    private var hasRegisteredNotificationFilterRecordSync = false
    /// The writing style Settings shows and every AI reply draft is written in (spec §3).
    private(set) lazy var writingStyle: WritingStyleCoordinator = makeWritingStyleCoordinator()
    /// The newest session: its gate and accounts say whether a record kind syncs with the
    /// Sync Node (`userRecordKindSyncs`).
    weak var userRecordSession: MailSession?
    /// The last answer per feature, kept while no session is alive.
    private var lastUserRecordKindAnswer: [SyncNodeFeature: Bool] = [:]
    public let mailSearchService: any MailSearchService
    /// The search field's grammar (suggestion context, chips): the core's, whichever service searches.
    let mailSearchQueryParser: any MailSearchQueryParsing
    /// Remind Me's typed-time grammar: the core's, on the store's reader (both apps; P5-S2b).
    public let reminderDateParser: any ReminderDateParsing
    /// The authority is resolved once when the runtime is assembled. Every
    /// native mail capability exposed by this runtime comes from this same
    /// instance; local fixtures may intentionally leave it nil.
    public let mailAuthority: (any PlainpostMailAuthority)?
    /// Capability handles are retained from the same authority instance. They
    /// make it impossible for a product surface to silently select a second
    /// local/provider data path once Node mail is configured.
    public let mailSnapshotService: (any MailSnapshotServing)?
    public let mailMessageService: (any MailMessageServing)?
    public let mailMutationService: (any MailMutationServing)?
    public let mailAttachmentService: (any MailAttachmentServing)?
    public let attachmentState: PlainpostAttachmentState
    /// Downloads the attachments a Direct account's sync left for later (issue #60), through the core.
    lazy var attachmentDownloads = AttachmentDownloads(store: store)
    public let browserRegistrationStatus: BrowserNativeHostRegistrationStatus
    public let translationState: PlainpostAppTranslationState
    private let undoSendCoordinator: UndoSendCoordinator
    /// Whether this runtime's embedded composer is open with unsaved changes.
    public let composerActivity = PlainpostComposerActivity()
    /// The scoped account `account(forMessageID:)` answers with.
    private let scopedAccountCache = ScopedAccountCache()
    private let notificationScheduler: any LocalNotificationScheduling
    let macNewMailDelivery: (any MacNewMailDelivering)?
    /// The Mac app's follower of its service's change log (P4-f2): reloads in process, wakes the alerts, and
    /// reattaches after a store reset. Nil without the app's reader core.
    let macCoreChangeFollower: MacCoreChangeFollower?
    /// The logical mailboxes (base64url) whose new mail a Sync Node pushes to this device;
    /// their accounts' alerts are left to the push (`setNewMailPushedMailboxes`).
    private let newMailPushedMailboxes = LockedStringSet()

    /// Names the logical mailboxes a Sync Node pushes this device's new-mail alerts for (the
    /// iPhone, once registered for the Node's pushes). This runtime posts no alert of its own
    /// for their Node-backed accounts, whether they sync through the Node or directly.
    public func setNewMailPushedMailboxes(_ logicalMailboxIDs: Set<String>) {
        newMailPushedMailboxes.value = logicalMailboxIDs
    }

    /// `setNewMailPushedMailboxes` with the Node-backed accounts' mailboxes as the store has them now, while
    /// `pushActive` (`pushedMailboxes`).
    public func refreshNewMailPushedMailboxes(pushActive: Bool) {
        let store = store
        setNewMailPushedMailboxes(Self.pushedMailboxes(pushActive: pushActive, current: newMailPushedMailboxes.value) {
            try store.mailSources()
        })
    }

    /// The logical mailboxes of the Node-backed accounts, which a Sync Node pushes this device's new-mail alerts for
    /// while `pushActive`; none otherwise. Sources that don't read keep `current`, logged: an empty answer would post
    /// a local alert for every new mail the Node pushes too.
    nonisolated static func pushedMailboxes(
        pushActive: Bool, current: Set<String>, sources: () throws -> [AccountMailSource]
    ) -> Set<String> {
        guard pushActive else { return [] }
        do {
            return Set(try sources().filter { $0.kind == .nodeBacked }.compactMap(\.logicalMailboxID))
        } catch {
            newMailPushLogger.error("pushed_mailboxes_unreadable error=\(String(reflecting: error), privacy: .public)")
            return current
        }
    }

    /// The Node-backed accounts of `logicalMailboxIDs`, read when an alert is due, so an
    /// account's move to or from its Node counts at once.
    nonisolated static func accounts(pushedBy logicalMailboxIDs: Set<String>, in store: SQLiteMailStore) -> Set<AccountID> {
        NewMailPushedAccounts().accounts(pushedBy: logicalMailboxIDs) { try store.mailSources() }
    }

    nonisolated static func accounts(pushedBy logicalMailboxIDs: Set<String>, among sources: [AccountMailSource]) -> Set<AccountID> {
        Set(sources.filter { source in
            source.kind == .nodeBacked && source.logicalMailboxID.map(logicalMailboxIDs.contains) == true
        }.map(\.accountID))
    }
    private let mailOperationClient: any PlainpostOperationClientProtocol
    private let aiOperationClient: any PlainpostOperationClientProtocol
    private let smartInboxPowerGate: SmartInboxPowerGate
    private var smartInboxLowPowerRerunPolicy: SmartInboxLowPowerRerunPolicy?
    private let inboxSyncer: any AccountInboxSyncOrchestrating
    /// The device's mail engine (P4-f1: the iPhone's writer core), for the read-write
    /// device-wide runtime: it syncs every account the device syncs itself, in place of the
    /// Swift inbox-sync jobs. Nil on the Mac (P4-f2) and for every other runtime.
    let deviceMailEngine: (any DeviceMailEngine)?
    private let syncCompletionHandler: @Sendable () async -> Void
    private let requestSmartInboxOrganization: @Sendable () async -> Void
    let backgroundWork: RuntimeBackgroundWork
    private let localAPIOwnership: LocalAPIServerOwnershipCoordinator?
    private let localAPIOwnershipMaintenance: Task<Void, Never>?
    private let messageOpening: MessageOpeningService
    private let inboxProjectionRepository: InboxProjectionRepository
    private let operationWorkerSignal: (any OperationWorkerSignaling)?
    private let aiProviderPreferences: UserDefaultsAIProviderPreferenceStore
    private var aiProviderSettingsModel: AIProviderSettingsViewModel?
    /// The Sync Node Settings model, shared across every caller of `makeNodeSettingsViewModel`
    /// (the main window's session and the ⌘, window), so both windows observe the same status.
    private var nodeSettingsModel: SyncNodeSettingsViewModel?
    /// The app's part of Auto Done, which runs in the core (`AutoDoneHost`).
    private(set) var autoDoneHost: AutoDoneHost?
    private var autoDraftCoordinator: AutoDraftCoordinator?
    private var autoDraftStoreChanges: MailStoreChangeMonitor?
    private var autoDraftSubscriptions: Set<AnyCancellable> = []
    private var nodeBulkMail: NodeBulkMailCoordinator?
    private var nodeBulkMailSubscriptions: Set<AnyCancellable> = []
    private var autoDraftPowerState: SmartInboxPowerGate?
    private var autoDoneStoreChanges: MailStoreChangeMonitor?
    private var autoDoneSubscription: AnyCancellable?
    /// The session's Send Later model and gate, for composers made after the session.
    private weak var scheduledMailForComposers: ScheduledMailModel?
    private weak var schedulingGateForComposers: (any SyncNodeFeatureGating)?
    private var schedulingRouterForComposers: ComposeSchedulingRouter?
    /// The newest session, whose gate decides where the Snoozed folder is hidden.
    private weak var snoozeSession: MailSession?

    /// Swift's synced record kinds (templates, the writing style, labels, signatures …): feature modules register
    /// their consumer here at session assembly (contract section 2). The core runs the sync with the Node; the pump
    /// hands each consumer what the core's inbox says and the core each consumer's changes (P6-u4). One per runtime,
    /// on iPhone and Mac.
    private(set) lazy var userRecordPump = CoreUserRecordPump(
        store: store, legacy: LegacyNodeUserRecordSyncState(defaults: userRecordLegacyDefaults)
    )
    /// Where Swift's own sync kept its state before P6-u4 (merged into the core's once). Test seam.
    var userRecordLegacyDefaults: UserDefaults = .standard
    private var userRecordInboxObserver: NSObjectProtocol?
    /// Send Later, follow-ups and Remind Me as the core routes them (CR-8): `ScheduleMail` and its update, cancel and
    /// read on the store's writer core (the iPhone's own; the Mac app's through the service), which picks this
    /// device's job runner or the account's Sync Node. Both apps.
    public private(set) lazy var scheduledMail: any ScheduledMailClient = CoreScheduledMailClient(store: store)
    /// The Node's `bulk_mail` jobs (Smart Inbox bulk actions), which aren't routed scheduling: signed scheduler
    /// operations through the app's Node sender until a core intent takes them (#46).
    public private(set) lazy var nodeBulkMailJobs: any NodeBulkMailScheduling = {
        let (store, authority, selected, selectedAccountID) = (store, mailAuthority, configuration.selectedNodeSource, configuration.selectedAccountID)
        return BrokeredNodeBulkMailJobs(
            sources: { Self.nodeMailSources(store: store, authority: authority, selectedNodeSource: selected, selectedAccountID: selectedAccountID) },
            sender: nodeAppSender(), senderForNode: nodeAppSenderForNode()
        )
    }()
    /// Held scheduled drafts, so any device can edit a scheduled message.
    public private(set) lazy var nodeHeldDrafts: any NodeHeldDraftReading = {
        let (store, authority, selected, selectedAccountID) = (store, mailAuthority, configuration.selectedNodeSource, configuration.selectedAccountID)
        return BrokeredNodeHeldDraftReader(
            sources: { Self.nodeMailSources(store: store, authority: authority, selectedNodeSource: selected, selectedAccountID: selectedAccountID) },
            sender: nodeAppSender(), senderForNode: nodeAppSenderForNode()
        )
    }()
    private var userRecordSyncTask: Task<Void, Never>?
    /// The iPhone's Sync Node page's feature list (the device-wide runtime has no Node settings model to read it
    /// from). Display only: the feature gate asks the core, which keeps the Node's list itself (CR-8).
    public private(set) lazy var deviceNodeFeatureSource = DeviceNodeFeatureSource { [weak self] in
        await self?.readNodeCapabilities()
    }
    /// The Sync Node page's account list: each of the Node's mail accounts and how it's doing.
    /// The Mailboxes sections read it too, so a Node account's problem shows in both.
    public private(set) lazy var syncNodeAccountsModel: SyncNodeAccountsModel = {
        let model = SyncNodeAccountsModel { [weak self] in
            await self?.readNodeAccounts()
        }
        // The directory reloads on the change, so a section's status line follows.
        model.rowsDidChange = { MailStoreChangeSignal.post(scope: .mailbox) }
        // Sign In Again for an Outlook account: the Node lists it as generic; this device's own
        // account says it is Outlook.
        model.outlookAddresses = { [weak self] in
            Set((self?.store.accounts ?? []).filter { $0.imapHost.lowercased() == MailProviderProfile.microsoft.imapHost }
                .map { SyncNodeSignInAgainModel.key($0.email.rawValue) })
        }
        return model
    }()
    /// How long the Mailboxes sections go before they read the Node's account list again.
    static let nodeAccountHealthMaxAge: Duration = .seconds(60)
    #if os(macOS)
    /// The Mac's moves and switches to the Sync Node, run by the service. Nil for a runtime
    /// with its own Direct dependencies (tests, the iPhone path).
    private(set) lazy var macSyncNodeAccounts: MacSyncNodeAccounts? = runtimeDependencies == nil
        ? MacSyncNodeAccounts(serviceClient: serviceClient, store: store) : nil
    /// The Sync Node page's Move All and an account page's Use Sync Node, on the Mac.
    public var syncNodeAccountMove: SyncNodeAccountMoveModel? { macSyncNodeAccounts?.model }
    /// Sign In Again for a Gmail account the Sync Node can't sign in to, on the Mac.
    public var syncNodeSignInAgain: SyncNodeSignInAgainModel? { macSyncNodeAccounts?.signInAgain }
    #endif
    private let runtimeDependencies: (any PlainpostAppRuntimeDependencyProviding)?
    private let accountAccess: PlainpostRuntimeAccountAccess
    private let serviceClient: any PlainpostServiceClientProtocol
    /// The mailbox header's Sync Node status model (see `makeNodeMailModeStatusModel`).
    private var nodeMailModeStatusModel: NodeMailModeStatusModel?
    #if os(macOS)
    /// Settings › Privacy › Connected clients (see `makeMCPClientsModel`).
    private var mcpClientsModel: MCPClientsModel?
    #endif
    private let serviceFailureMonitor: PlainpostRuntimeServiceFailureMonitor?
    var hasServiceFailureMonitor: Bool { serviceFailureMonitor != nil }
    /// The Mac's Sync Node mirror, which its service runs (nil where the runtime has its own,
    /// or runs one account's mail).
    private let serviceNodeMirror: (any DeviceNodeMirrorObserving)?
    private let notificationDeepLinkResolver: (any PlainpostNotificationDeepLinkResolving)?
    private let smartInboxResumeSignalRetryDelay: @Sendable () async -> Void
    private let mailSyncCoordinator = MailSyncCoordinator()
    private var inboxMailboxSnapshot: InboxMailboxSnapshot?
    /// Full Node messages are retained only as the current UI projection's
    /// source context. They are never replaced with the local SQLite store.
    private var nodeMessagesByID: [String: MessageSummary] = [:]
    /// The latest Node snapshot page, the messages the Node inbox shows. The mailbox
    /// directory counts a Node account's unread mail from it.
    private var nodeSnapshotMessages: [MessageSummary] = []
    /// The last Sync Node history read, by the snapshot revision it was read at.
    private var nodeHistoryCache: NodeHistoryCache?
    private var inboxProjectionNeedsReload = true
    private var metadataReadGeneration: UInt64 = 0
    private var inboxRequestGeneration: UInt64 = 0
    /// The Inbox rows the list shows, as the projection last answered (`InboxMailboxPage.window`): the synchronous
    /// selection shell reads Sent's page to match it.
    private var inboxWindow = InboxProjectionRepository.pageSize
    /// The split tab the Inbox reads (`MailboxController.inboxSplit`); nil reads it whole.
    private(set) var inboxSplit: InboxSplitID?
    /// Whether the Inbox and Sent are read for Unread only (`MailboxController.unreadOnly`, the iPhone's filter): their
    /// queries say so, so the core pages them by their folders' unread mail. The Mac leaves it off.
    private(set) var inboxUnreadOnly = false
    private var isSmartInboxMaintenanceRerunInFlight = false

    var notificationScope: RuntimeNotificationScope {
        RuntimeNotificationScope(
            store: store,
            selectedAccountID: configuration.selectedAccountID,
            scopesLocalNotifications: runtimeDependencies != nil || configuration.selectedAccountID != nil,
            hasNodeAuthority: mailAuthority != nil,
            isDeviceWideDirect: isDeviceWideDirect
        )
    }

    /// The accounts whose inbox notifications this runtime resolves.
    func notificationAccountIDs() -> [AccountID] {
        if isDeviceWideDirect {
            let direct = DeviceMailScope.current(in: store).accountIDs
            return store.accounts.map(\.id).filter(direct.contains)
        }
        return store.accounts.map(\.id).filter {
            configuration.selectedAccountID == nil || $0 == configuration.selectedAccountID
        }
    }

    func notificationMessageToken(for messageID: String) -> String? {
        notificationScope.messageToken(for: messageID)
    }

    func notificationInboxScope(for rawAccountID: String) -> PlainpostNotificationInboxScope? {
        notificationScope.inboxScope(for: rawAccountID)
    }

    /// The iPhone runtime: Direct dependencies, no selected account and no Node authority.
    /// It serves every Direct account on the device, and every action checks the message's
    /// own account instead of a selection.
    var isDeviceWideDirect: Bool {
        runtimeDependencies != nil && configuration.selectedAccountID == nil && configuration.mailAuthority == nil
    }

    /// The device-wide runtime's Direct accounts and generations as of its latest inbox read:
    /// an action on a listed row is accepted only while its account is still at the generation
    /// the row was read with.
    var latestDeviceMailSources: DeviceMailSources? { deviceDirectReadState.value }

    /// The source generation `messageID` was listed at, under `owner`.
    nonisolated func deviceDirectReadGeneration(for messageID: MessageID, owner: AccountID) -> Int64? {
        deviceDirectReadState.generation(for: messageID, owner: owner)
    }

    /// The account a listed message belongs to, as its list read it.
    nonisolated func deviceDirectReadOwner(of messageID: MessageID) -> AccountID? {
        deviceDirectReadState.owner(of: messageID)
    }

    /// Whether this runtime's lists record the source generation they read each message's account at, which a
    /// person's `PerformAction` carries for the core to check (#75): the device-wide iPhone runtime, and the Mac
    /// app over its service (#79), which reads every account.
    var recordsReadGenerations: Bool { isDeviceWideDirect || readsThroughService }

    /// The Mac app: no runtime dependencies of its own and no Node authority; its mail and its changes go through
    /// the service.
    private var readsThroughService: Bool { runtimeDependencies == nil && mailAuthority == nil }

    /// The sources a list read is fenced by, read before and after it: the device-wide runtime's served accounts,
    /// or on the Mac every account's source.
    private func listReadSources() -> DeviceMailSources {
        isDeviceWideDirect ? DeviceMailScope.current(in: store) : Self.everySourceGeneration(in: store)
    }

    /// `listReadSources` for an async read: the Mac's every-source read runs off the main actor, so a list read holds
    /// no SQL on it (the device-wide runtime's scope is its own, as before #79).
    private func listReadSourcesAsync() async -> DeviceMailSources {
        guard !isDeviceWideDirect else { return DeviceMailScope.current(in: store) }
        let store = store
        return await Task.detached(priority: .userInitiated) { Self.everySourceGeneration(in: store) }.value
    }

    /// Every account's source generation (the Mac's lists read every account). A store whose sources can't be read
    /// has none, so nothing is recorded and the actions go as they did before #79.
    nonisolated static func everySourceGeneration(in store: SQLiteMailStore) -> DeviceMailSources {
        guard let sources = try? store.mailSources() else { return DeviceMailSources(generations: [:]) }
        return DeviceMailSources(generations: Dictionary(
            sources.map { ($0.accountID, $0.generation) }, uniquingKeysWith: { first, _ in first }))
    }

    /// When mail last synced without error: the selected account's, every account's on the
    /// Mac, or the newest of the device-wide runtime's Direct accounts.
    func lastSuccessfulDirectSync() -> Date? {
        guard isDeviceWideDirect else {
            return (try? store.lastSuccessfulMailboxSyncAt(accountID: configuration.selectedAccountID)) ?? nil
        }
        return DeviceMailScope.current(in: store).directSyncAccountIDs.compactMap {
            (try? store.lastSuccessfulMailboxSyncAt(accountID: $0)) ?? nil
        }.max()
    }

    /// The Direct account whose complete history is still downloading, so a relaunched app
    /// shows its progress again; the first by id when there are several.
    public func directAccountWithHistoryInProgress() -> AccountID? {
        guard isDeviceWideDirect else { return nil }
        return DeviceMailScope.current(in: store).directAccountIDs.sorted { $0.rawValue < $1.rawValue }.first { id in
            (try? store.syncPreferences(accountID: id).downloadCompleteHistory) == true
                && ((try? store.mailboxSyncStatuses(accountID: id)) ?? []).contains {
                    $0.phase.rawValue == "backfill" && !$0.complete
                }
        }
    }

    /// Accounts whose last Direct sync failed, until one succeeds.
    private var directSyncFailures: Set<AccountID> = []

    /// The device-wide monitor's report after each pass: the first failing account's failure,
    /// or nil when every account synced. The monitor keeps running either way.
    public var directSyncFailureHandler: (@MainActor (DirectSyncFailure?) -> Void)?
    nonisolated private let deviceDirectReadState = DeviceDirectReadState()

    private func staleDirectInboxViewModel() -> InboxViewModel {
        InboxViewModel.loading(requiresAccountSetup: false, setupSource: .localAccount)
            .withMailboxLoadFailure("Mail source changed. Reopen this account.")
    }

    public convenience init(
        configuration: PlainpostAppRuntimeConfiguration = PlainpostAppRuntimeConfiguration(),
        notificationScheduler: (any LocalNotificationScheduling)? = nil,
        accountAccess: PlainpostRuntimeAccountAccess = .readWrite,
        notificationDeepLinkResolver: (any PlainpostNotificationDeepLinkResolving)? = nil
    ) throws {
        try self.init(
            configuration: configuration,
            notificationScheduler: notificationScheduler,
            aiOperationClientFactory: nil,
            operationWorkerSignal: nil,
            undoSendSleep: { try await Task.sleep(for: $0) },
            accountAccess: accountAccess,
            notificationDeepLinkResolver: notificationDeepLinkResolver
        )
    }

    convenience init(
        configuration: PlainpostAppRuntimeConfiguration,
        notificationScheduler: (any LocalNotificationScheduling)? = nil,
        undoSendSleep: @escaping @Sendable (Duration) async throws -> Void
    ) throws {
        try self.init(
            configuration: configuration,
            notificationScheduler: notificationScheduler,
            aiOperationClientFactory: nil,
            operationWorkerSignal: nil,
            undoSendSleep: undoSendSleep
        )
    }

    convenience init(
        configuration: PlainpostAppRuntimeConfiguration,
        notificationScheduler: (any LocalNotificationScheduling)? = nil,
        accountAccess: PlainpostRuntimeAccountAccess = .readWrite,
        macNewMailDeliveryFactory: @escaping (SQLiteMailStore) -> any MacNewMailDelivering
    ) throws {
        try self.init(
            configuration: configuration,
            notificationScheduler: notificationScheduler,
            aiOperationClientFactory: nil,
            operationWorkerSignal: nil,
            undoSendSleep: { try await Task.sleep(for: $0) },
            accountAccess: accountAccess,
            macNewMailDeliveryFactory: macNewMailDeliveryFactory
        )
    }

    convenience init(
        configuration: PlainpostAppRuntimeConfiguration,
        notificationScheduler: (any LocalNotificationScheduling)? = nil,
        packagedOperationWorkerSignalFactory: @escaping () -> (any OperationWorkerSignaling)?,
        browserNativeHostStartup: @escaping @MainActor (BrowserNativeHostRegistrationStatus) -> Void,
        accountAccess: PlainpostRuntimeAccountAccess = .readWrite,
        aiProviderPreferences: UserDefaultsAIProviderPreferenceStore = UserDefaultsAIProviderPreferenceStore()
    ) throws {
        try self.init(
            configuration: configuration,
            notificationScheduler: notificationScheduler,
            aiOperationClientFactory: nil,
            operationWorkerSignal: nil,
            undoSendSleep: { try await Task.sleep(for: $0) },
            aiProviderPreferences: aiProviderPreferences,
            packagedOperationWorkerSignalFactory: packagedOperationWorkerSignalFactory,
            browserNativeHostStartup: browserNativeHostStartup,
            accountAccess: accountAccess
        )
    }

    convenience init(
        configuration: PlainpostAppRuntimeConfiguration,
        notificationScheduler: (any LocalNotificationScheduling)? = nil,
        aiOperationClientFactory: @escaping (SQLiteMailStore) -> any PlainpostOperationClientProtocol,
        aiProviderPreferences: UserDefaultsAIProviderPreferenceStore = UserDefaultsAIProviderPreferenceStore(),
        smartInboxPowerGate: SmartInboxPowerGate? = nil
    ) throws {
        try self.init(
            configuration: configuration,
            notificationScheduler: notificationScheduler,
            aiOperationClientFactory: Optional(aiOperationClientFactory),
            operationWorkerSignal: nil,
            undoSendSleep: { try await Task.sleep(for: $0) },
            aiProviderPreferences: aiProviderPreferences,
            smartInboxPowerGate: smartInboxPowerGate
        )
    }

    convenience init(
        configuration: PlainpostAppRuntimeConfiguration,
        notificationScheduler: (any LocalNotificationScheduling)? = nil,
        operationWorkerSignal: any OperationWorkerSignaling,
        smartInboxResumeSignalRetryDelay: @escaping @Sendable () async -> Void = {
            try? await Task.sleep(for: .milliseconds(500))
        },
        mailSearchMaintenanceService: (any MailSearchService)? = nil
    ) throws {
        try self.init(
            configuration: configuration,
            notificationScheduler: notificationScheduler,
            aiOperationClientFactory: nil,
            operationWorkerSignal: operationWorkerSignal,
            undoSendSleep: { try await Task.sleep(for: $0) },
            smartInboxResumeSignalRetryDelay: smartInboxResumeSignalRetryDelay,
            mailSearchMaintenanceService: mailSearchMaintenanceService
        )
    }

    private init(
        configuration: PlainpostAppRuntimeConfiguration,
        notificationScheduler: (any LocalNotificationScheduling)?,
        aiOperationClientFactory: ((SQLiteMailStore) -> any PlainpostOperationClientProtocol)?,
        operationWorkerSignal: (any OperationWorkerSignaling)?,
        undoSendSleep: @escaping @Sendable (Duration) async throws -> Void,
        smartInboxResumeSignalRetryDelay: @escaping @Sendable () async -> Void = {
            try? await Task.sleep(for: .milliseconds(500))
        },
        aiProviderPreferences: UserDefaultsAIProviderPreferenceStore = UserDefaultsAIProviderPreferenceStore(),
        packagedOperationWorkerSignalFactory: () -> (any OperationWorkerSignaling)? = {
            PackagedOperationWorkerSignal()
        },
        browserNativeHostStartup: @escaping @MainActor (BrowserNativeHostRegistrationStatus) -> Void = {
            PlainpostBrowserNativeHostStartup.startIfPackaged(status: $0)
        },
        accountAccess: PlainpostRuntimeAccountAccess = .readWrite,
        notificationDeepLinkResolver: (any PlainpostNotificationDeepLinkResolving)? = nil,
        mailSearchMaintenanceService: (any MailSearchService)? = nil,
        macNewMailDeliveryFactory: ((SQLiteMailStore) -> any MacNewMailDelivering)? = nil,
        smartInboxPowerGate injectedSmartInboxPowerGate: SmartInboxPowerGate? = nil
    ) throws {
        self.configuration = configuration
        self.accountAccess = accountAccess
        let backgroundWork = RuntimeBackgroundWork()
        self.backgroundWork = backgroundWork
        let runtimeDependencies = configuration.runtimeDependencies
        self.runtimeDependencies = runtimeDependencies
        let serviceFailureMonitor =
            runtimeDependencies == nil ? PlainpostRuntimeServiceFailureMonitor() : nil
        let resolvedServiceClient: any PlainpostServiceClientProtocol
        if let serviceFailureMonitor {
            resolvedServiceClient = PlainpostRuntimeServiceClient(
                base: configuration.serviceClient,
                failureMonitor: serviceFailureMonitor
            )
        } else {
            resolvedServiceClient = configuration.serviceClient
        }
        self.serviceClient = resolvedServiceClient
        self.serviceFailureMonitor = serviceFailureMonitor
        self.translationState = PlainpostAppTranslationState(
            languageSettings: TranslationLanguageSettingsViewModel(
                options: TranslationLanguageCatalog.options(),
                preferenceStore:
                    UserDefaultsTranslationLanguagePreferenceStore()
            )
        )
        if accountAccess == .readWrite {
            try FileManager.default.createDirectory(
                at: configuration.databaseURL.deletingLastPathComponent(),
                withIntermediateDirectories: true
            )
        } else if !FileManager.default.fileExists(atPath: configuration.databaseURL.path) {
            throw CocoaError(.fileNoSuchFile)
        }
        let store = try SQLiteMailStore(
            path: configuration.databaseURL.path,
            readOnly: accountAccess == .cachedReadOnly
        )
        // The Mac's view of its service's mirror: the core's Node client over XPC once the factory's flag is on and
        // the Mac shell installed it (P6-h0; P6-h2 switches), else the old XPC proxy.
        self.serviceNodeMirror = runtimeDependencies == nil && configuration.selectedAccountID == nil
            && configuration.mailAuthority == nil
            ? Self.serviceNodeMirror(client: resolvedServiceClient, store: store) : nil
        self.aiProviderPreferences = aiProviderPreferences
        if accountAccess == .readWrite {
            // The writer splits the store (ImportPending + v109, P4-f0): the iPhone app is its own
            // writer; on the Mac the service is, and the app reads what it found (its startup report).
            let splitsStore = Self.splitsStore || Self.standsInForTheService(databaseAt: configuration.databaseURL.path)
            try store.migrate(splitsStore: splitsStore)
            // A blocked split, or the Mac service's core that didn't open, stops the runtime here
            // (R4 B1, M1, M4): no engine prepares, no account registers, nothing syncs or sends; the
            // app shows the blocking screen with Try Again.
            try MailStoreStartupGate.check(store, writerIsThisProcess: splitsStore)
            // Mirror this installation's choice before any worker/client/organizer is constructed.
            try store.setSmartInboxMode(aiProviderPreferences.smartInboxMode())
        }
        if let expectedNodeSource = configuration.selectedNodeSource,
           (configuration.selectedAccountID != expectedNodeSource.accountID
                || configuration.mailAuthority == nil) {
            throw PlainpostError.permissionDenied("Selected \(NodeWording.current.productName) source has no matching authority.")
        }
        if let selectedAccountID = configuration.selectedAccountID,
           let mailAuthority = configuration.mailAuthority {
            guard mailAuthority.accountID == selectedAccountID,
                  store.accounts.contains(where: { $0.id == selectedAccountID }) else {
                throw PlainpostError.permissionDenied("Selected \(NodeWording.current.productName) account does not match its authority.")
            }
            let source = try store.mailSource(accountID: selectedAccountID)
            guard source.kind == .nodeBacked, source.mode == .node else {
                throw PlainpostError.permissionDenied("Selected \(NodeWording.current.productName) source is unavailable.")
            }
            if let expectedNodeSource = configuration.selectedNodeSource,
               source != expectedNodeSource {
                throw PlainpostError.permissionDenied("Selected \(NodeWording.current.productName) source changed during runtime construction.")
            }
        }
        // Direct runtime dependencies make the device-wide runtime: every Direct account, no selected
        // account and no Node authority (the iPhone's only runtime with dependencies). A selected Direct
        // account's runtime was never built in production (R4-F4); the combination is refused.
        if runtimeDependencies != nil,
           configuration.selectedAccountID != nil || configuration.mailAuthority != nil {
            throw PlainpostError.permissionDenied(
                "This runtime serves every mail account on the device; it takes no selected account or authority.")
        }
        self.store = store
        // The Mac delivers new-mail alerts, and so does the iPhone's device-wide Direct
        // runtime (its own Direct sync and background refresh). A selected-account or
        // read-only runtime never does.
        let deliversNewMailAlerts = runtimeDependencies == nil
            || (configuration.selectedAccountID == nil && configuration.mailAuthority == nil)
        if accountAccess == .readWrite, deliversNewMailAlerts {
            let pushedMailboxes = newMailPushedMailboxes
            let pushedAccounts = NewMailPushedAccounts()
            self.macNewMailDelivery = macNewMailDeliveryFactory?(store)
                ?? MacNewMailDelivery(
                    store: store,
                    center: SystemUserNotificationCenterAdapter(),
                    pushedAccounts: { pushedAccounts.accounts(pushedBy: pushedMailboxes.value) { try store.mailSources() } },
                    senderAvatar: MacNewMailDelivery.appSenderAvatar
                )
        } else {
            self.macNewMailDelivery = nil
        }
        // Both apps search through the core (phase 5, P5-S2a): the store's reader core (the iPhone's writer
        // core, the Mac app's reader core) runs the engine; the search field's grammar is the core's too.
        let localMailSearchService = CoreMailSearchService(store: store, selectedAccountID: configuration.selectedAccountID)
        self.mailSearchQueryParser = localMailSearchService
        self.reminderDateParser = CoreReminderDateParser(store: store)
        // The calendar's twinned rules are the core's too (phase 7 decision 11): the editor's validation and the one
        // date rule the week, the day, the agenda and the cards draw by, on this store's core.
        CalendarRulesHost.install(CoreCalendarRules(callRaw: { try store.coreReads("CoreCalendarRules").reader.callRaw($0) }))
        let resolvedMailAuthority: (any PlainpostMailAuthority)?
        if let mailAuthority = configuration.mailAuthority {
            resolvedMailAuthority = mailAuthority
        } else {
            resolvedMailAuthority = nil
        }
        self.mailAuthority = resolvedMailAuthority
        self.notificationDeepLinkResolver = notificationDeepLinkResolver
            ?? resolvedMailAuthority.map(AuthorityNotificationDeepLinkResolver.init)
        self.mailSnapshotService = resolvedMailAuthority?.snapshots
        self.mailMessageService = resolvedMailAuthority?.messages
        self.mailMutationService = resolvedMailAuthority?.mutations
        self.mailAttachmentService = resolvedMailAuthority?.attachments
        self.attachmentState = PlainpostAttachmentState(
            accountID: resolvedMailAuthority?.accountID?.rawValue
        )
        let baseMailSearchService: any MailSearchService =
            mailSearchMaintenanceService ?? resolvedMailAuthority?.search ?? localMailSearchService
        let mailSearchService: any MailSearchService
        if runtimeDependencies != nil {
            mailSearchService = DirectSourceBoundMailSearchService(
                base: localMailSearchService, store: store,
                readState: deviceDirectReadState
            )
        } else {
            mailSearchService = baseMailSearchService
        }
        self.mailSearchService = mailSearchService
        let deviceWideDirect = runtimeDependencies != nil
        let deviceMailEngine = deviceWideDirect && accountAccess == .readWrite ? runtimeDependencies?.deviceMailEngine : nil
        self.deviceMailEngine = deviceMailEngine
        // The Mac's device-wide runtime reads through the app's reader core (P4-f2: `PlainpostAppCore` installs its
        // transport for the service's core file), as the iPhone does through its writer core.
        let macCoreReadTransport = runtimeDependencies == nil && configuration.selectedAccountID == nil
            && configuration.mailAuthority == nil ? store.coreReadTransport : nil
        // Every list, count and conversation through the core (P4-e1, P5-r2): the host's reader when it installed
        // one, else the store's own (`coreReads()`, which refuses without a reader).
        self.inboxProjectionRepository = InboxProjectionRepository(
            source: deviceWideDirect
                ? CoreInboxProjectionSource(
                    store: store, scope: .deviceDirect,
                    core: deviceMailEngine.map { CoreReadClient(transport: $0.readTransport) })
                : CoreInboxProjectionSource(
                    store: store,
                    accountID: configuration.selectedAccountID,
                    core: macCoreReadTransport.map { CoreReadClient(transport: $0) })
        )
        if let macCoreReadTransport, accountAccess == .readWrite {
            let delivery = macNewMailDelivery
            #if DEBUG
            // The seeded-store app's store is its own: an installed service's events aren't its news.
            let center = MailStoreChangeSignal.debugKeepsChangesInProcess ? NotificationCenter.default : CoreChangeSignal.defaultCenter
            #else
            let center = CoreChangeSignal.defaultCenter
            #endif
            self.macCoreChangeFollower = MacCoreChangeFollower(
                store: store, log: CoreReadClient(transport: macCoreReadTransport), center: center,
                newMailLogged: { await delivery?.newMailLogged() }
            )
        } else {
            self.macCoreChangeFollower = nil
        }
        let browserRegistrationStatus =
            BrowserNativeHostRegistrationStatus()
        self.browserRegistrationStatus = browserRegistrationStatus
        let directComposerSender: any DirectComposerSending
        if let authority = resolvedMailAuthority {
            directComposerSender = NodeAuthorityDirectComposerSender(mutations: authority.mutations)
        } else if accountAccess == .cachedReadOnly {
            directComposerSender = UnconfiguredDirectComposerSender()
        } else {
            directComposerSender = try runtimeDependencies?.makeDirectComposerSender(store: store)
                ?? PlainpostServiceDirectComposerSender(serviceClient: resolvedServiceClient)
        }
        // The device-wide runtime sends a Sync Node account's draft through the device's Node.
        let composerSender: any DirectComposerSending = deviceWideDirect
            ? DeviceMailComposerSender(store: store, direct: directComposerSender, nodeMail: runtimeDependencies?.deviceNodeMail)
            : directComposerSender
        // The Mac sends from any account, so it surfaces any account's uncertain send.
        let uncertainAccountIDs: [AccountID] = configuration.selectedAccountID.map { [$0] }
            ?? (runtimeDependencies == nil
                ? store.accounts.map(\.id)
                : DeviceMailScope.current(in: store).accountIDs.sorted { $0.rawValue < $1.rawValue })
        let uncertainIntents = try uncertainAccountIDs.flatMap { try store.uncertainDirectSendIntents(accountID: $0) }
        // Both apps capture the From account's source generation when Send is tapped (decision 13, P6-j2): a
        // Direct account's Undo Send job is fenced at it in the core, and a send the app makes itself when the
        // window ends is re-checked against it. The device-wide runtime also remembers the account as the
        // default for the next new message.
        let sourceAtSchedule: @MainActor (Draft) -> Int64?
        let validateBeforeSend: @Sendable (Draft, Int64?) throws -> Void
        let didSend: @MainActor (Draft) -> Void
        if deviceWideDirect {
            sourceAtSchedule = { [store] draft in
                try? DeviceMailScope.requireCurrentOwner(draft.accountID, expected: nil, in: store)
            }
            validateBeforeSend = { [store] draft, scheduled in
                // No source at Send means the account already wasn't Direct: refuse.
                guard let scheduled else { throw NodeMailModeStoreError.generationConflict }
                try DeviceMailScope.requireCurrentOwner(draft.accountID, expected: scheduled, in: store)
            }
            didSend = { draft in ComposerFromAccountPreference().recordSent(from: draft.accountID) }
        } else {
            // The Mac: the account's source as the store reads it (Direct at 0 without a row); a send whose
            // account changed source since Send doesn't go.
            sourceAtSchedule = { [store] draft in try? store.mailSource(accountID: draft.accountID).generation }
            validateBeforeSend = { [store] draft, scheduled in
                guard let scheduled else { return }
                guard try store.mailSource(accountID: draft.accountID).generation == scheduled else {
                    throw NodeMailModeStoreError.generationConflict
                }
            }
            // The Mac remembers the last account sent from too; a selected-account runtime has
            // only one to choose.
            if runtimeDependencies == nil, configuration.selectedAccountID == nil, configuration.mailAuthority == nil {
                didSend = { draft in ComposerFromAccountPreference().recordSent(from: draft.accountID) }
            } else {
                didSend = { _ in }
            }
        }
        // A send an earlier runtime left `submitting` moments ago is followed, not called uncertain.
        self.undoSendCoordinator = UndoSendCoordinator(
            sender: composerSender, uncertainIntents: uncertainIntents,
            sleep: undoSendSleep, sourceAtSchedule: sourceAtSchedule,
            validateBeforeSend: validateBeforeSend, didSend: didSend,
            intentState: { [store] intent in
                do { return try store.directSendState(draftID: intent.draftID, contentHash: intent.contentHash) }
                catch { return .submitting } // unread now: still going, until the window says otherwise
            })
        // Decision 13 (P6-j2), both apps: a Direct account's Undo Send is a job in the device's core (the iPhone's
        // own, the Mac service's), so quitting during the window no longer drops it; the late and failed ones
        // are reported through `CoreChangeSignal.jobsChanged`. A Node authority's runtime sends through the Node.
        if resolvedMailAuthority == nil, accountAccess != .cachedReadOnly {
            undoSendCoordinator.directJobs = CoreUndoSendJobs(store: store)
            #if DEBUG && os(macOS)
            undoSendCoordinator.observeJobsChanged(
                on: MailStoreChangeSignal.debugKeepsChangesInProcess ? NotificationCenter.default : CoreChangeSignal.defaultCenter)
            #else
            undoSendCoordinator.observeJobsChanged(on: CoreChangeSignal.defaultCenter)
            #endif
            // A send that went out after its window: its draft leaves Drafts (client-runtime B4h).
            undoSendCoordinator.observeDraftChanges(MailStoreChangeMonitor())
        }
        let resolvedNotificationScheduler: any LocalNotificationScheduling = accountAccess == .cachedReadOnly
            ? NoopLocalNotificationScheduler()
            : (notificationScheduler ?? makeNotificationScheduler())
        self.notificationScheduler = resolvedNotificationScheduler
        let packagedWorkerSignal: (any OperationWorkerSignaling)?
        if accountAccess == .cachedReadOnly {
            packagedWorkerSignal = nil
        } else if let operationWorkerSignal {
            packagedWorkerSignal = operationWorkerSignal
        } else {
#if DEBUG
            packagedWorkerSignal = packagedOperationWorkerSignalFactory()
#else
            packagedWorkerSignal = packagedOperationWorkerSignalFactory()
#endif
        }
        self.operationWorkerSignal = packagedWorkerSignal
        self.smartInboxResumeSignalRetryDelay =
            smartInboxResumeSignalRetryDelay
        let selectedAIProviderID: @Sendable () -> String = {
            AIProviderSelection.resolvedProviderID(
                from: aiProviderPreferences
            )
        }
        let mailRuntime = accountAccess == .cachedReadOnly ? nil : runtimeDependencies?.makeOperationRuntime(
            store: store, allowedJobKinds: Self.guiMailOperationJobKinds)
        let mailOperationClient: any PlainpostOperationClientProtocol
        if accountAccess == .cachedReadOnly {
            mailOperationClient = AccountReadOnlyOperationClient()
        } else if runtimeDependencies == nil {
            mailOperationClient = PlainpostServiceOperationAdapter(
                serviceClient: resolvedServiceClient)
        } else if let workerSignal = packagedWorkerSignal {
            mailOperationClient = QueuedOperationClient(store: store, workerSignal: workerSignal)
        } else {
            mailOperationClient = LocalOperationClient(runtime: mailRuntime!)
        }
        self.mailOperationClient = mailOperationClient
        let aiOperationClient:
            any PlainpostOperationClientProtocol
        if accountAccess == .cachedReadOnly {
            aiOperationClient = AccountReadOnlyOperationClient()
        } else if let aiOperationClientFactory {
            aiOperationClient = aiOperationClientFactory(store)
        } else if runtimeDependencies == nil {
            aiOperationClient = PlainpostServiceOperationAdapter(
                serviceClient: resolvedServiceClient)
        } else if let workerSignal = packagedWorkerSignal {
            aiOperationClient = QueuedOperationClient(
                store: store,
                workerSignal: workerSignal
            )
        } else {
            aiOperationClient = LocalOperationClient(
                runtime: runtimeDependencies!.makeOperationRuntime(
                    store: store, allowedJobKinds: [.aiOperation]))
        }
        self.aiOperationClient = aiOperationClient
        let smartInboxPowerGate = injectedSmartInboxPowerGate ?? SmartInboxPowerGate()
        self.smartInboxPowerGate = smartInboxPowerGate
        // The device-wide runtime organizes every account's inbox, unscoped, as on the Mac.
        let smartInboxSyncCompletionOrganizer = SmartInboxSyncCompletionOrganizer(
            client: aiOperationClient,
            selectedAIProviderID: selectedAIProviderID,
            aiGenerationAvailable: { PlainpostAIGenerationPolicy.allowsRuns(preferences: aiProviderPreferences) },
            smartInboxEnabled: { aiProviderPreferences.smartInboxEnabled() && smartInboxPowerGate.allowsWork },
            scopeProvider: { .allAccounts }
        )
        // The core pushes flags and runs rule moves from its journal, and writes the search
        // projection with the mail (P4-f1b, P4-f2): there is no Swift write-back or search upkeep.
        if packagedWorkerSignal == nil, accountAccess != .cachedReadOnly, runtimeDependencies != nil {
            // Only the screen that asked runs a question or translation here; one left by an
            // earlier launch has no one waiting and would stay queued.
            try? LocalOperationRuntime.cancelAbandonedInteractiveAIJobs(in: store)
        }
        let syncCompletionHandler: @Sendable () async -> Void = {
            await smartInboxSyncCompletionOrganizer.requestIncrementalOrganization()
        }
        self.syncCompletionHandler = syncCompletionHandler
        self.requestSmartInboxOrganization = {
            await smartInboxSyncCompletionOrganizer.requestIncrementalOrganization()
        }
        smartInboxPowerGate.observe { allowsWork in
            Task { @MainActor in
                backgroundWork.start {
                    if allowsWork {
                        await smartInboxSyncCompletionOrganizer.requestIncrementalOrganization()
                    } else if let client = aiOperationClient as? LocalOperationClient {
                        _ = await client.cancelAndWaitForIncrementalSmartInbox()
                    }
                }
            }
        }
        let accountGenerationProvider: (@Sendable (Account) throws -> Int64?)?
        if deviceWideDirect {
            accountGenerationProvider = { [store] account in
                try DeviceMailScope.requireCurrentDirectOwner(account.id, expected: nil, in: store)
            }
        } else {
            accountGenerationProvider = nil
        }
        let localInboxSyncer = LocalOperationAccountInboxSyncer(
            client: mailOperationClient,
            notificationScheduler: resolvedNotificationScheduler,
            didCompleteSync: syncCompletionHandler,
            accountGenerationProvider: accountGenerationProvider
        )
        if let deviceMailEngine {
            self.inboxSyncer = DeviceMailEngineInboxSyncer(
                engine: deviceMailEngine, notificationScheduler: resolvedNotificationScheduler,
                didCompleteSync: syncCompletionHandler)
            backgroundWork.start { [store] in await deviceMailEngine.prepare(store: store) }
        } else {
            self.inboxSyncer = localInboxSyncer
        }
        let messageOpening = MessageOpeningService(
            open: runtimeDependencies == nil && accountAccess == .readWrite
                ? Self.serviceCoreOpen(store: store, serviceClient: resolvedServiceClient)
                : Self.readOnlyOpen(store: store)
        )
        self.messageOpening = messageOpening
        #if os(macOS)
        if accountAccess == .readWrite,
           !(runtimeDependencies != nil && configuration.selectedAccountID != nil) {
            // The browser extension's requests run only under its grant (agent-actions design, section 16), read on
            // this app's reader core at every request; its `mail.open` only reads (the native host sends the read state
            // as its own signed PerformAction).
            let localAPIServer = try PlainpostLocalServerFactory.make(
                socketURL: configuration.localAPISocketURL, store: store,
                lastSync: Self.localAPILastSync(store: store),
                messageReading: MessageOpeningService(open: Self.readOnlyOpen(store: store)),
                inboxSyncer: mailOperationClient, aiClient: aiOperationClient,
                selectedProviderID: selectedAIProviderID,
                deliveryService: Self.localAPIDeliveryService(
                    store: store, runtime: mailRuntime, serviceClient: resolvedServiceClient),
                grants: Self.localAPIGrants(store: store),
                peerPolicy: configuration.localAPIPeerPolicy)
            let localAPIOwnership = LocalAPIServerOwnershipCoordinator(
                server: localAPIServer
            )
            try localAPIOwnership.activate()
            self.localAPIOwnership = localAPIOwnership
            self.localAPIOwnershipMaintenance = Task {
                await localAPIOwnership.maintainOwnership()
            }
        } else {
            self.localAPIOwnership = nil
            self.localAPIOwnershipMaintenance = nil
        }
        #else
        self.localAPIOwnership = nil
        self.localAPIOwnershipMaintenance = nil
        #endif
        if let packagedWorkerSignal {
            backgroundWork.start {
                try? await packagedWorkerSignal.signalWork()
            }
        }
        if accountAccess == .readWrite, let runtimeDependencies {
            backgroundWork.start { [store] in
                // A failure keeps the deletion's intent: the next launch tries again.
                do { try await runtimeDependencies.recoverPendingLocalAccountDeletions(store: store) } catch {
                    Logger(subsystem: "com.marynavdovenko.Plainpost", category: "account-deletion").error(
                        "Finishing an interrupted account deletion failed, trying again at the next launch: \(String(describing: error), privacy: .public)")
                }
            }
        }
        #if os(macOS)
        if accountAccess == .readWrite {
            browserNativeHostStartup(browserRegistrationStatus)
        }
        #endif
        let rerunPolicy = SmartInboxLowPowerRerunPolicy(
            activeRerunJob: { [weak self] in try? self?.activeSmartInboxRerunJob() },
            pause: { [weak self] jobID in try self?.pauseSmartInboxJob(id: jobID, reason: .lowPower) },
            liftLowPowerPauses: { [weak self] in try await self?.liftLowPowerSmartInboxPauses() }
        )
        smartInboxLowPowerRerunPolicy = rerunPolicy
        smartInboxPowerGate.observe { allowsWork in
            Task { @MainActor in rerunPolicy.schedule(allowsWork: allowsWork) }
        }
        // At launch: pause in Low Power Mode, or lift a pause an earlier run left.
        rerunPolicy.schedule(allowsWork: smartInboxPowerGate.allowsWork)
    }

    deinit {
        localAPIOwnershipMaintenance?.cancel()
        localAPIOwnership?.stop()
        Task {
        }
    }

    /// True while an undoable send waits out its undo window or is being
    /// delivered. Releasing the runtime in that window cancels the delivery.
    public var isSendPending: Bool {
        undoSendCoordinator.isSendPending
    }

    /// Publishes `isSendPending` changes, starting with the current value.
    public var sendPendingPublisher: AnyPublisher<Bool, Never> {
        undoSendCoordinator.sendPendingPublisher
    }

    /// True while a failed send's notice, and its draft restore, is showing.
    public var hasFailedSend: Bool {
        undoSendCoordinator.hasFailedSend
    }

    public var hasUncertainSend: Bool {
        undoSendCoordinator.hasUncertainSend
    }

    /// Acknowledges a failed send without reopening its draft.
    public func dismissFailedSend() {
        undoSendCoordinator.dismissFailedSend()
    }

    /// True while this runtime's embedded composer is open with unsaved changes.
    public var hasUnsavedOpenComposer: Bool {
        composerActivity.hasUnsavedOpenComposer
    }

    /// Publishes `hasUnsavedOpenComposer` changes, starting with the current value.
    public var unsavedOpenComposerPublisher: AnyPublisher<Bool, Never> {
        composerActivity.unsavedOpenComposerPublisher
    }

    public func shutdown() async {
        stopUserRecordSync()
        metadataReadGeneration &+= 1
        inboxRequestGeneration &+= 1
        macCoreChangeFollower?.stop()
        await macNewMailDelivery?.stop()
        localAPIOwnershipMaintenance?.cancel()
        await localAPIOwnershipMaintenance?.value
        localAPIOwnership?.stop()
        let drain = backgroundWork.beginShutdown()
        await drain.value
        attachmentState.clear()
    }

    /// The mailbox header's Sync Node status line and send notices. The
    /// status is the core's `NodeClientStatus`, read through this app's reader core (P6-h2: the service's Node
    /// client persists it); the app holds no Node session for mail. Send outcomes are read from the shared store's journal.
    /// Created once per runtime: every `makeRootView` (a parent re-render)
    /// shares it, so its status line and notice survive and only one model
    /// polls.
    func makeNodeMailModeStatusModel() -> NodeMailModeStatusModel {
        if let nodeMailModeStatusModel { return nodeMailModeStatusModel }
        let store = self.store
        let model = NodeMailModeStatusModel(
            fetchStatus: { try PlainpostNodeMailModeStatus.read(from: store) },
            store: store
        )
        nodeMailModeStatusModel = model
        return model
    }

    var localAPIOwnershipState:
        LocalAPIServerOwnershipCoordinator.State?
    {
        localAPIOwnership?.state
    }

    func didCompleteSync() async {
        await syncCompletionHandler()
    }

    /// A pull brought another device's writer profile; sent on the main actor.
    let writerProfileRemoteChanges = PassthroughSubject<Void, Never>()
    let calendarRecordRemoteChanges = PassthroughSubject<Void, Never>()
    var calendarRecordStores: CalendarRecordStores {
        let records = SQLiteCalendarRecordStore(store: store)
        return CalendarRecordStores(preferences: records, links: records, remoteChanges: calendarRecordRemoteChanges.eraseToAnyPublisher(), identity: ObjectIdentifier(store))
    }

    /// Where Ask Mail adds events: the device's calendar (the merged calendar over every account with one, Direct
    /// accounts included, P7-u3) when it has a writable calendar, else Apple Calendar. Membership only tells a
    /// device with no calendar yet whether it is still connecting.
    private func askMailCalendarWriter(deviceAccount: DeviceAccountModel?) -> any AskMailCalendarWriting {
        let stores = calendarRecordStores
        let appDataRoot = configuration.databaseURL.deletingLastPathComponent()
        return RoutingAskMailCalendarWriter(
            plainpost: { [weak deviceAccount] in
                deviceAccount?.calendarAuthority.map {
                    PlainpostCalendarAskMailWriter(service: $0, coordinator: .shared(
                        authority: $0, stores: stores, files: CalendarDeviceFiles(appDataRoot: appDataRoot)
                    ))
                }
            },
            isMember: { [weak deviceAccount] in deviceAccount?.isNodeAccount ?? false },
            eventKit: EventKitAskMailCalendarWriter(),
            prepare: { [weak deviceAccount] in await deviceAccount?.prepareCalendarAuthority() }
        )
    }

    /// Saves who the user writes as and sends it to the Sync Node now.
    func saveWriterProfile(_ profile: WriterProfile) throws {
        try store.saveWriterProfile(profile)
        requestUserRecordSyncSoon()
    }

    /// The onboarding AI step's runtime: Apple Intelligence's availability, the writer profile
    /// and the live demo. The demo builds the chosen provider here and sends it only the canned
    /// sample, never the user's mail.
    public func makeOnboardingAIServices() -> OnboardingAIModel.Services {
        OnboardingAIModel.Services(
            foundationAvailability: { FoundationModelsAvailability.current() },
            loadProfile: { [store] in (try? store.writerProfile()) ?? nil },
            saveProfile: { [weak self] profile in try self?.saveWriterProfile(profile) },
            draftDemo: { [store] providerID, profile, tone in
                let id = Self.uiTestAIProviderID(providerID)
                try AIProviderSelection.requireEnabled(id)
                let provider = try LocalAIProviderResolver.resolve(LocalAIProviderSelection(providerID: id))
                return try await WriteWithAIDemo.draft(
                    provider: provider, profile: profile, tone: tone, writingStyle: (try? store.writingStyle())?.text
                )
            },
            remoteProfileChanges: writerProfileRemoteChanges.eraseToAnyPublisher()
        )
    }

    public func makeAIProviderSettingsViewModel() -> AIProviderSettingsViewModel {
        if let aiProviderSettingsModel { return aiProviderSettingsModel }
        let model = AIProviderSettingsViewModel.production(
            preferenceStore: aiProviderPreferences,
            persistSmartInboxPolicy: { [weak self] mode in
                guard let self else { throw SmartInboxPolicyError.disabled }
                guard self.accountAccess == .readWrite else { return }
                try self.store.setSmartInboxMode(mode)
                self.aiProviderPreferences.saveSmartInboxMode(mode)
                guard mode.isEnabled else { return }
                self.backgroundWork.start { [weak self, signal = self.operationWorkerSignal] in
                    try? await signal?.signalWork()
                    await self?.requestSmartInboxOrganization()
                }
            }
        )
        if accountAccess == .readWrite {
            model.didTurnAIOff = { [weak self] in
                // No AI job queued or paused before now runs; the service refuses any that slip by.
                _ = try? self?.store.cancelUnfinishedAIJobs()
                try? self?.store.deleteAllAutoDrafts()
            }
            model.didChangeProvider = { [weak self] in self?.autoDraftProviderDidChange() }
            if hasComposeParity { model.autoDrafts = AutoDraftSettingsModel(
                usedToday: { [store] in
                    (try? store.autoDraftUsage(day: AutoDraftBudget.day(for: Date(), calendar: .current))) ?? 0
                },
                didChange: { [weak self] in self?.autoDraftsSettingDidChange() }
            ) }
            model.writingStyle = writingStyle
            model.writerProfile = WriterProfileEditorModel(
                load: { [store] in (try? store.writerProfile()) ?? nil },
                save: { [weak self] profile in try self?.saveWriterProfile(profile) }
            )
        }
        aiProviderSettingsModel = model
        return model
    }

    public func makeMailMaintenanceViewModel(
        accountSetup: AccountSetupViewModel,
        aiProviderSettings: AIProviderSettingsViewModel
    ) -> MailMaintenanceViewModel {
        let activity = SmartInboxActivityCoordinator(
            jobProvider: { [weak self] in
                guard let self else { return nil }
                return try? self.smartInboxActivityJob()
            },
            pause: { [weak self] jobID in
                guard let self else { return }
                try self.pauseSmartInboxJob(id: jobID)
            },
            resume: { [weak self] jobID in
                guard let self else { return }
                try await self.resumeSmartInboxJob(id: jobID)
            },
            lowPowerAllowsWork: { [smartInboxPowerGate] in smartInboxPowerGate.allowsWork }
        )
        return MailMaintenanceViewModel(
            accountSetup: accountSetup,
            syncCoordinator: mailSyncCoordinator,
            smartInboxActivity: activity,
            activeRerunJob: { [weak self] in
                guard let self else { return nil }
                return try? self.activeSmartInboxRerunJob()
            },
            selectedProviderID: { aiProviderSettings.selectedProviderID },
            aiGenerationAvailable: { [aiProviderPreferences] in
                PlainpostAIGenerationPolicy.allowsRuns(preferences: aiProviderPreferences)
            },
            smartInboxSettings: aiProviderSettings,
            rerun: { [weak self] providerID, mode, requestID in
                guard let self else { return "Up to date" }
                return try await self.runSmartInboxMaintenance(
                    providerID: providerID,
                    mode: mode,
                    requestID: requestID
                )
            },
            didCompleteSuccessfully: { [weak self] in
                guard let self else { return }
                MailMaintenanceSuccessPolicy.perform(
                    advanceMailbox: self.invalidateInboxSnapshot,
                    refreshActivity: {}
                )
            },
            lowPowerModeActive: { [smartInboxPowerGate] in !smartInboxPowerGate.allowsWork },
            lowPowerModeChanges: smartInboxPowerGate.allowsWorkChanges.map { !$0 }.eraseToAnyPublisher(),
            // The selected account's newest error-free mailbox sync, or every cached
            // account's when the runtime has no selected account. One query per poll.
            lastSuccessfulSync: { [weak self] in self?.lastSuccessfulDirectSync() },
            nodeSync: MailMaintenanceNodeSync(
                run: { [weak self] in await self?.syncDeviceNodeMailNow() },
                lastSucceededAt: { [weak self] in await self?.syncNodeMirrorLastSucceededAt() },
                syncsThroughNode: { [weak self] accountID in self?.nodeModeAccountIDs().contains(accountID) ?? false }
            )
        )
    }

    public func makeRootView(
        composerPresentationPolicy: ComposerPresentationPolicy = .inlineReplies,
        deviceAccount: DeviceAccountModel? = nil,
        initialDestination: PlainpostDestination? = nil,
        initialSelectedMessageID: String? = nil,
        notificationOpenRequest: PlainpostNotificationOpenRequest? = nil,
        notificationOpenHandled: @escaping (UUID) -> Void = { _ in },
        onAccountSetupConnected: @escaping @MainActor @Sendable (AccountID) -> Void = { _ in },
        onboarding: OnboardingModel? = nil
    ) -> PlainpostRootView {
        var inputs = PlainpostRootView.Inputs(
            settingsSection: nil,
            destination: initialDestination,
            viewModel: initialInboxViewModel(),
            calendarAuthority: deviceAccount?.calendarAuthority,
            calendarAppDataRoot: configuration.databaseURL.deletingLastPathComponent(),
            notificationAccountInboxTokens: Set(notificationAccountIDs().map {
                NotificationOpaqueIdentities.accountInboxToken(for: $0.rawValue)
            }),
            notificationMessageToken: { [scope = notificationScope] messageID in
                scope.messageToken(for: messageID)
            },
            notificationInboxScope: { [scope = notificationScope] rawAccountID in
                scope.inboxScope(for: rawAccountID)
            }
        )
        #if os(macOS)
        inputs.onboarding = onboarding
        if onboarding != nil { inputs.onboardingAIServices = makeOnboardingAIServices() }
        #endif
        return PlainpostRootView(
            // Evaluated once, when SwiftUI first installs the root: a parent re-render that
            // calls this again builds no second session. Until then the root's value holds this
            // runtime, which is also what the root shows.
            session: self.makeMailSession(
                composerPresentationPolicy: composerPresentationPolicy,
                commitDelayRule: MessageActionController.rootCommitDelay,
                deviceAccount: deviceAccount,
                initialDestination: initialDestination,
                initialSelectedMessageID: initialSelectedMessageID,
                onAccountSetupConnected: onAccountSetupConnected,
                // The root's composer reads Contacts from the environment and never asks
                // this session for recipient suggestions.
                contactDirectory: nil
            ),
            notificationOpenRequest: notificationOpenRequest,
            notificationOpenHandled: notificationOpenHandled,
            inputs: inputs
        )
    }

    /// The mail UI's session: every controller and view model a mail screen needs, wired to this
    /// runtime. `makeRootView` hosts one in the macOS root; an iPhone UI can host one directly.
    /// `contactDirectory` is the app's Contacts directory, which recipient suggestions list
    /// first; without one they come from recent correspondents only.
    public func makeMailSession(
        composerPresentationPolicy: ComposerPresentationPolicy,
        commitDelay: Duration,
        deviceAccount: DeviceAccountModel?,
        initialDestination: PlainpostDestination?,
        initialSelectedMessageID: String?,
        onAccountSetupConnected: @escaping @MainActor @Sendable (AccountID) -> Void,
        contactDirectory: ContactDirectoryModel?,
        prefetchesFirstRead: Bool = false
    ) -> MailSession {
        makeMailSession(
            composerPresentationPolicy: composerPresentationPolicy, commitDelayRule: .fixed(commitDelay),
            deviceAccount: deviceAccount,
            initialDestination: initialDestination, initialSelectedMessageID: initialSelectedMessageID,
            onAccountSetupConnected: onAccountSetupConnected, contactDirectory: contactDirectory,
            prefetchesFirstRead: prefetchesFirstRead
        )
    }

    /// The same, with a grace period read as each action starts (the Mac root's).
    func makeMailSession(
        composerPresentationPolicy: ComposerPresentationPolicy,
        commitDelayRule commitDelay: MailCommitDelay,
        deviceAccount: DeviceAccountModel?,
        initialDestination: PlainpostDestination?,
        initialSelectedMessageID: String?,
        onAccountSetupConnected: @escaping @MainActor @Sendable (AccountID) -> Void,
        contactDirectory: ContactDirectoryModel?,
        prefetchesFirstRead: Bool = false
    ) -> MailSession {
        launchTimingLogger.info("mail_session_made")
        installAutoDoneHost()
        installAutoDrafts()
        installSendAndDone()
        let mailSearch = makeMailSearchViewModel()
        let accountSetup = makeAccountSetupViewModel(onCompletedAdd: onAccountSetupConnected)
        let aiProviderSettings = makeAIProviderSettingsViewModel()
        let session = MailSession.make(
            viewModel: initialInboxViewModel(),
            accountSetup: accountSetup,
            deviceAccount: deviceAccount,
            mailSearch: mailSearch,
            approvalQueue: makeApprovalQueueViewModel(),
            composer: makeComposerViewModel(),
            undoSendCoordinator: undoSendCoordinator,
            auditLog: makeAuditLogViewModel(),
            commandCenter: .preview(),
            aiAssistant: makeThreadAIAssistantViewModel(),
            threadSummaries: makeThreadSummaryModel(),
            autoDraftCard: AutoDraftCardModel(store: store),
            autoDraftMarkers: AutoDraftMarkers(load: { [store] in (try? store.autoDraftThreadKeys(accountFilter: .all)) ?? [] }),
            askMail: makeAskMailViewModel(),
            conversationAskMail: makeAskMailViewModel(),
            conversationActionDetector: makeConversationActionDetector(),
            aiProviderSettings: aiProviderSettings,
            translationSettings: translationState.languageSettings,
            threadTranslation: makeThreadTranslationViewModel(),
            inboxMailActions: makeInboxMailActionViewModel(),
            nodeSettings: makeNodeSettingsViewModel(),
            nodeMailModeStatus: makeNodeMailModeStatusModel(),
            attachmentState: attachmentState,
            mailRules: makeMailRulesViewModel(),
            mailLabels: makeMailLabelsViewModel(),
            // A read-only cached mailbox offers no Block.
            blockRuleOperations: accountAccess == .readWrite ? makeBlockRuleOperations() : .unavailable,
            mailTemplates: mailTemplates,
            messageLabelActions: makeMessageLabelActions(),
            openMessage: { [weak self] messageID in
                guard let self else { return }
                guard self.accountAccess == .readWrite else { return }
                let changed: Bool
                if let authority = self.mailAuthority {
                    _ = try await authority.mutations.perform(
                        .setRead(messageIDs: [MessageID(messageID)], read: true)
                    )
                    changed = true
                } else if self.isDeviceWideDirect {
                    changed = try await self.openConversation(MessageID(messageID), opening: self.openOwnedDirectMessage)
                } else {
                    _ = try await self.messageOpening.open(MessageID(messageID))
                    changed = true
                }
                // Opening an already-read message changes nothing the list shows. Keeping
                // the projection makes the refresh after it a cached read, not a rebuild.
                if changed { self.invalidateInboxSnapshot() }
            },
            openAttachment: { [weak self] attachment in
                guard let self else { return }
                let operationToken = self.attachmentState.begin(attachmentID: attachment.id)
                let eventAccountID = self.attachmentState.accountID
                do {
                    let artifact: PlainpostAttachmentArtifact
                    if self.mailAuthority == nil {
                        artifact = try await self.saveDownloadedDirectAttachmentArtifact(attachment)
                    } else {
                        artifact = try await self.saveNodeAttachmentArtifact(attachment)
                    }
                    self.attachmentState.publish(PlainpostAttachmentEvent(accountID: eventAccountID, attachmentID: attachment.id, operationToken: operationToken, outcome: .saved(artifact)))
                } catch {
                    self.attachmentState.publish(PlainpostAttachmentEvent(accountID: eventAccountID, attachmentID: attachment.id, operationToken: operationToken, outcome: .failed(PlainpostAttachmentFailure(opening: attachment, error: error))))
                }
            },
            loadForwardAttachments: { [weak self] messageID in
                await self?.forwardAttachments(for: messageID) ?? ([], [])
            },
            loadInlineImages: { [weak self] messageID in
                self?.inlineImageParts(for: messageID) ?? []
            },
            downloadInlineImages: { [weak self] messageID in
                await self?.downloadInlineImages(for: messageID) ?? false
            },
            loadAttachmentPreview: { [weak self] attachment in
                await self?.attachmentPreviewData(attachment)
            },
            localDrafts: LocalDraftActions(
                load: { [weak self] accountID in self?.localDrafts(accountID: accountID) ?? [] },
                snapshot: { [weak self] draft in
                    self?.restoreSnapshot(forLocalDraft: draft)
                        ?? ComposerRestoreSnapshot(savedDraft: draft, sourceMessageID: nil)
                },
                discard: { [weak self] draft in
                    try self?.discardLocalDraft(draft)
                    // A reply parked or open inline on it lets it go.
                    ComposeDraftEvents.postEnded(draft.id.rawValue, by: nil)
                },
                sendOutcomes: { [weak self] accountID in self?.localDraftSendOutcomes(accountID: accountID) ?? [:] },
                accounts: { [weak self] in self?.localDraftAccounts() ?? [] },
                replyThreads: { [store] in Self.localReplyDraftThreads(store) }
            ),
            initialDestination: initialDestination,
            initialSelectedMessageID: initialSelectedMessageID,
            loadMailboxDirectory: { [weak self] in
                await self?.mailboxDirectorySections() ?? []
            },
            contactDirectory: contactDirectory,
            loadCorrespondents: { [weak self] in
                await self?.correspondentHistory() ?? .empty
            },
            onAccountSetupConnected: onAccountSetupConnected,
            composerPresentationPolicy: composerPresentationPolicy,
            commitDelay: commitDelay,
            viewModelProvider: { [weak self] messageID in
                guard let self else {
                    return InboxViewModel.loading(requiresAccountSetup: false)
                }
                return await self.makeInboxSelectionViewModelAsync(selectedMessageID: messageID)
            },
            loadMoreViewModelProvider: { [weak self] messageID in
                guard let self else { return InboxViewModel.loading(requiresAccountSetup: false) }
                return await self.loadMoreInboxSelectionViewModelAsync(selectedMessageID: messageID)
            },
            threadProvider: { [weak self] messageID in
                await self?.selectedThreadDetailAsync(messageID: messageID)
            },
            invalidateInboxSnapshot: { [weak self] in
                self?.invalidateInboxSnapshot()
            },
            configureAIAssistant: { [weak self] viewModel, providerID in
                self?.configureThreadAIAssistant(viewModel, providerID: providerID)
            },
            configureAskMail: { [weak self] viewModel, providerID in
                self?.configureAskMail(viewModel, providerID: providerID)
            },
            configureThreadTranslation: { [weak self] viewModel, providerID in
                self?.configureThreadTranslation(viewModel, providerID: providerID)
            },
            refreshMailSearchMailboxes: { [weak self, weak mailSearch] forceReload in
                guard let self, let mailSearch else { return }
                guard self.accountAccess == .readWrite else { return }
                await self.refreshMailSearchMailboxes(
                    in: mailSearch,
                    forceReload: forceReload
                )
            },
            refreshSmartInbox: { [weak self] providerID, mode, requestID in
                guard let self else {
                    return "Up to date"
                }
                return try await self.runSmartInboxMaintenance(
                    providerID: providerID,
                    mode: mode,
                    requestID: requestID
                )
            },
            allowsMailboxMutations: { [weak self] in
                // Cached read-only runtimes never mutate; every other runtime's mail does.
                self?.accountAccess == .readWrite
            },
            composerActivity: composerActivity,
            accountForMessage: { [weak self] in self?.account(forMessageID: $0) },
            loadFolderRows: { [weak self] in
                try await self?.folderRows(accountID: $0, path: $1, unreadOnly: $2, after: $3, limit: $4) ?? .empty
            },
            maintenance: makeMailMaintenanceViewModel(
                accountSetup: accountSetup,
                aiProviderSettings: aiProviderSettings
            ),
            // Built on Ask Mail's first appearance. The backend then holds the runtime, so the
            // chat keeps working while the session lives; a session outliving its runtime
            // (an account switch in flight) gets an empty backend instead of a crash.
            makeAgentBackend: { [weak self] session in
                guard let self else { return PreviewMailAgentBackend() }
                return RuntimeMailAgentBackend(runtime: self, session: session, calendarWriter: self.askMailCalendarWriter(deviceAccount: deviceAccount))
            },
            // The device's saved Ask Mail chats; sessions built without a runtime save nowhere real.
            agentChatStore: .default
        )
        // A Sync Node runtime never erases, so its Trash offers no Delete Permanently.
        session.offersPermanentDelete = mailAuthority == nil
        session.calendarRecordStores = calendarRecordStores
        session.calendarAppDataRoot = configuration.databaseURL.deletingLastPathComponent()
        deviceAccount?.calendarCacheRoot = session.calendarAppDataRoot
        session.mailAccountsExist = { [weak self] in
            guard let self else { throw AccountRuntimeError.secretUnavailable }
            return try self.mailAccountsExist()
        }
        session.firstSyncFinished = { [store] in
            #if DEBUG
            if ProcessInfo.processInfo.environment["PLAINPOST_UI_TEST_FIRST_SYNC_PENDING"] == "1" { return false }
            // The realistic fixture has no server: its seeded mail is all there is.
            if ProcessInfo.processInfo.environment["PLAINPOST_REALISTIC_MAIL_UI_ACCEPTANCE"] != nil { return true }
            #endif
            return await Task.detached(priority: .utility) {
                (try? store.everyAccountFinishedFirstSync()) ?? false
            }.value
        }
        session.makeOnboardingAIServices = { [weak self] in self?.makeOnboardingAIServices() ?? .unavailable }
        session.askMail.calendarWriter = askMailCalendarWriter(deviceAccount: deviceAccount)
        session.conversationAskMail.calendarWriter = askMailCalendarWriter(deviceAccount: deviceAccount)
        session.isMessageFlagged = { [store] id in (try? store.messageSummary(id: MessageID(id)))??.isFlagged == true }
        session.markReminderSeen = { [weak self] id in self?.markReminderSeen(MessageID(id)) }
        session.mailbox.didOpenMessage = { [weak self] id in self?.markReminderSeen(MessageID(id)) }
        session.actions.sessionDidCommit = { [weak self] id, action in
            switch action {
            case .archive, .delete, .deletePermanently, .markAsJunk: self?.markReminderSeen(MessageID(id))
            default: break
            }
        }
        session.messageSummary = { [weak self] in self?.messageMenuSummary(id: $0) }
        session.conversationMessages = { [weak self] in self?.conversationMessages(forMessageID: $0) ?? [] }
        session.messageMailboxPaths = { [store] id in (try? store.mailboxPaths(forMessage: MessageID(id))) ?? [] }
        session.actions.conversationSiblings = { [weak self] ids, reach in
            self?.readConversationSiblings(of: ids, reach: reach) ?? Task { [:] }
        }
        session.conversationThread = { [weak self] id in
            self.map { Self.threadDetail(from: $0.conversationMessages(forMessageID: id)) }
        }
        session.loadStarredRows = { [weak self] in
            try await self?.starredRows(accountID: $0, after: $1, limit: $2) ?? .empty
        }
        session.loadStarredCount = { [weak self] in try await self?.starredCount(accountID: $0) ?? 0 }
        session.reportComposeContext = { [weak self] in self?.composeContextAccountID = $0 }
        session.loadDoneRows = { [weak self] in
            try await self?.doneRows(accountID: $0, unreadOnly: $1, after: $2, limit: $3) ?? .empty
        }
        session.loadMutedRows = { [weak self] in try await self?.mutedRows(accountID: $0, after: $1, limit: $2) ?? .empty }
        session.loadLabelRows = { [weak self] in
            try await self?.labelRows(labelID: $0, accountID: $1, after: $2, limit: $3) ?? .empty
        }
        session.inboxSnapshot.messageBodyProvider = { [weak self] in await self?.messageWithBody($0) }
        session.loadOlderMail = { [weak self] in try await self?.loadOlderMail(query: $0, force: $1) }
        session.inboxSnapshot.olderMailProvider = { [weak self] older, force, selectedMessageID in
            guard let self else { return (InboxViewModel.loading(requiresAccountSetup: false), nil) }
            return await loadOlderInboxMail(older, force: force, selectedMessageID: selectedMessageID)
        }
        session.applyInboxUnreadOnly = { [weak self] in self?.setInboxUnreadOnly($0) }
        setInboxUnreadOnly(session.mailbox.unreadOnly)
        session.loadContactActivity = { [weak self] in try await self?.contactActivity(address: $0, accountID: $1) ?? .empty }
        connectInboxSplits(in: session)
        connectNodeBulkMail(in: session)
        session.unsubscribe.isUnsubscribed = { [store] in (try? store.isUnsubscribed(address: $0)) ?? false }
        session.unsubscribe.markUnsubscribed = { [store] in
            try store.markUnsubscribed(address: $0, method: $1, at: $2)
            // Every window's offer goes.
            MailStoreChangeSignal.post(scope: .all)
        }
        session.unsubscribe.sendEmail = { [weak self] email, accountID in
            guard let self else { throw PlainpostError.validationFailed("This account can't send the unsubscribe email.") }
            return try await self.sendUnsubscribeEmail(email, accountID: accountID)
        }
        session.unsubscribe.existingInboxMessageIDs = { [weak self] in self?.unsubscribeInboxMessageIDs(from: $0) ?? [] }
        if let deviceAccount = session.deviceAccount { featureMembershipSource = deviceAccount }
        session.syncNodeFeatures = syncNodeFeatureGate
        installScheduledMail(in: session)
        installSnoozedMail(in: session)
        session.composeAIMenu.services = makeComposeAIServices()
        userRecordSession = session
        showSendAndDone(in: session)
        settingsInboxSplitsSource.model = session.splits
        registerTemplateRecordSync()
        registerWritingStyleRecordSync()
        registerSplitRecordSync()
        registerCalendarRecordSync()
        registerNotificationFilterRecordSync()
        startUserRecordSync()
        considerAutomaticWritingStyleLearning()
        // The mailbox's first rows are read while the views that show them are built (the
        // iPhone shell, whose activity coordinator adopts the read).
        if prefetchesFirstRead { session.activity.prefetchSnapshot() }
        autoDoneHost?.watch(session)
        session.autoDone = autoDoneHost
        return session
    }

    /// Registers template sync with the Sync Node's user records, once per runtime.
    private func registerTemplateRecordSync() {
        guard !hasRegisteredTemplateRecordSync else { return }
        hasRegisteredTemplateRecordSync = true
        let templates = mailTemplates
        userRecordPump.register(SnippetRecordConsumer(
            store: store,
            // Inactive only when it is certain that no account's Node offers templates. A Node
            // that is briefly unreachable, or whose feature list hasn't been read yet (an
            // offline launch), stays active: the pull fails and retries with the cursor kept,
            // and nothing starts over.
            isEnabled: { [weak self] in
                await MainActor.run { self?.userRecordKindSyncs(.templates) ?? false }
            },
            onRemoteChange: { [weak templates] in
                Task { @MainActor in templates?.reload() }
            }
        ))
    }

    /// Registers writing-style sync with the Sync Node's user records, once per runtime. It
    /// rides on any Node that takes user records (rules or templates): no capability of its own.
    private func registerWritingStyleRecordSync() {
        guard !hasRegisteredWritingStyleRecordSync else { return }
        hasRegisteredWritingStyleRecordSync = true
        userRecordPump.register(WritingStyleRecordConsumer(
            store: store,
            isEnabled: { [weak self] in
                await MainActor.run { (self?.userRecordKindSyncs(.rules) ?? false) || (self?.userRecordKindSyncs(.templates) ?? false) }
            },
            onRemoteChange: { [weak self] in
                Task { @MainActor in self?.writingStyleDidChangeRemotely() }
            }
        ))
    }

    /// Registers split, sender-override, Smart Inbox label, writer-profile and signature sync with
    /// the Sync Node's user records, once per runtime. No capability gate: they sync whenever this runtime has a
    /// Node-backed account. A Direct-only user has no Node, so nothing syncs.
    private func registerSplitRecordSync() {
        guard !hasRegisteredSplitRecordSync else { return }
        hasRegisteredSplitRecordSync = true
        let isEnabled: @Sendable () async -> Bool = { [weak self] in
            await MainActor.run { !(self?.nodeMailSources().isEmpty ?? true) }
        }
        // The splits, sender overrides and returned reminders are the core's sync (P6-u3); its
        // `definitionsChanged` reloads the Inbox, and the Mac alerts returns (`ReminderReturnNotifier`).
        userRecordPump.register(StoreUserRecordConsumer(
            kind: MailLabelRecordV1.kind, store: store, isEnabled: isEnabled,
            onRemoteChange: { MailStoreChangeSignal.post(scope: .all) }
        ))
        startReminderReturnNotifier()
        // The writer profile: prompts read it from the store on each use; the Settings
        // section reloads when it opens, and onboarding's AI step until the user types.
        userRecordPump.register(StoreUserRecordConsumer(
            kind: WriterProfile.recordKind, store: store, isEnabled: isEnabled,
            onRemoteChange: { [weak self] in
                Task { @MainActor in self?.writerProfileRemoteChanges.send() }
            }
        ))
        for kind in [MailSignatureRecordV1.kind, SignatureDefaultsRecordV1.kind] {
            userRecordPump.register(StoreUserRecordConsumer(
                kind: kind, store: store, isEnabled: isEnabled,
                onRemoteChange: { [weak self] in
                    Task { @MainActor in self?.signatures.reload() }
                }
            ))
        }
    }

    /// Starts the Mac's alerts for returned reminders, on a runtime that may alert.
    private func startReminderReturnNotifier() {
        #if os(macOS)
        guard accountAccess == .readWrite, reminderReturnNotifier == nil else { return }
        let notifier = ReminderReturnNotifier(
            scheduler: notificationScheduler,
            policy: { [store] in (try? store.inboxNotificationPolicy(accountID: $0)) ?? .default },
            // A Direct account's return alerts through its own local notification (`LocalReminderNotifier`).
            isSilenced: { [weak self, store] in
                self?.directReminderJobs?.runsOnDevice($0.accountID) == true
                    || ReminderReturnNotifier.rulesSilence($0.messageID, accountID: $0.accountID, in: store)
            },
            userInfo: { [store] in MacNewMailDelivery.individualUserInfo(for: $0, in: store) }
        )
        reminderReturnNotifier = notifier
        notifier.start(store: store)
        #endif
    }

    /// A conversation opened or acted on here: its returned reminders go on every device.
    func markReminderSeen(_ messageID: MessageID) {
        guard accountAccess == .readWrite,
              let jobs = try? store.markReminderSeen(forMessageID: messageID, at: Date()), !jobs.isEmpty else { return }
        requestUserRecordSyncSoon()
    }

    /// Registers calendar preferences and event links with the Sync Node's user records, once
    /// per runtime. No capability gate: they sync whenever this runtime has a Node-backed account.
    private func registerCalendarRecordSync() {
        guard !hasRegisteredCalendarRecordSync else { return }
        hasRegisteredCalendarRecordSync = true
        let isEnabled: @Sendable () async -> Bool = { [weak self] in
            await MainActor.run { !(self?.nodeMailSources().isEmpty ?? true) }
        }
        for kind in [CalendarPreferences.recordKind, CalendarEventLink.recordKind] {
            userRecordPump.register(StoreUserRecordConsumer(
                kind: kind, store: store, isEnabled: isEnabled,
                onRemoteChange: { [weak self] in
                    Task { @MainActor in self?.calendarRecordRemoteChanges.send() }
                }
            ))
        }
    }

    /// Registers the upload of this iPhone's new-mail alert filter to its Sync Node, once per
    /// runtime, so the Node doesn't push what the phone wouldn't alert on. Only an iPhone gets
    /// Node pushes: the Mac posts its own alerts with its own filter, so it never uploads one.
    private func registerNotificationFilterRecordSync() {
        #if os(iOS)
        guard !hasRegisteredNotificationFilterRecordSync else { return }
        hasRegisteredNotificationFilterRecordSync = true
        let store = store
        userRecordPump.register(NotificationFilterRecordConsumer(
            isEnabled: { [weak self] in
                await MainActor.run { !(self?.nodeMailSources().isEmpty ?? true) }
            },
            recipientDeviceID: { NotificationFilterRecordConsumer.nodePushRecipientDeviceID() },
            payload: { try NotificationFilterRecordConsumer.payload(store: store) }
        ))
        #endif
    }

    /// A pull changed the style, or the first pull from a Node finished: show it, and decide
    /// again whether to learn on its own (a Node user waits for that first pull).
    func writingStyleDidChangeRemotely() {
        writingStyle.reload()
        considerAutomaticWritingStyleLearning()
    }

    func considerAutomaticWritingStyleLearning() {
        guard accountAccess == .readWrite else { return }
        writingStyle.considerAutomaticLearning()
    }

    private func makeWritingStyleCoordinator() -> WritingStyleCoordinator {
        let store = store
        let client = aiOperationClient
        return WritingStyleCoordinator(dependencies: .init(
            loadStyle: { try? store.writingStyle() },
            loadState: {
                (try? store.writingStyleState())
                    ?? WritingStyleState(autoLearnDisabled: false, lastAutomaticAttemptAt: nil, nodeChecked: false, lastFailure: nil)
            },
            saveStyle: { try store.saveWritingStyle($0) },
            clearStyle: { try store.clearWritingStyle() },
            recordAutomaticAttempt: { try? store.recordWritingStyleAutomaticAttempt(at: $0) },
            recordFailure: { try? store.recordWritingStyleFailure($0) },
            enqueue: {
                try await client.enqueueWritingStyleLearning(PlainpostAIOperationInput(
                    operation: .learnWritingStyle, recordID: WritingStyle.recordID,
                    providerID: Self.composeAIProvider().id, enqueueOnly: true
                ))
            },
            activeJob: { try? store.activeWritingStyleLearningJob() },
            job: { try? store.job(id: $0) },
            cancelJob: { try? store.requestJobCancellation(id: $0) },
            providerID: { Self.composeAIProvider().id },
            providerName: { Self.composeAIProvider().provider.displayName },
            isNodeUser: { [weak self] in !(self?.nodeMailSources().isEmpty ?? true) },
            platform: .current,
            now: Date.init,
            backgroundTask: .system,
            pollInterval: .milliseconds(500),
            didChangeStyle: { [weak self] in
                guard let self else { return }
                Task { await self.requestUserRecordSync() }
            }
        ))
    }

    /// Whether a feature's user records sync now: this runtime has a Node account, and some
    /// account's Node may offer the feature. Only a certain "no" takes a kind out of sync
    /// (`isDefinitelyHidden`): a Node that is down, or whose feature list hasn't been read yet,
    /// keeps it in, so neither an outage nor an offline launch makes the kind start over. With
    /// no session alive the last answer stands. A Direct-only user has no Node: never.
    func userRecordKindSyncs(_ feature: SyncNodeFeature) -> Bool {
        if let session = userRecordSession {
            let answer = !nodeMailSources().isEmpty
                && Self.recordKindSyncs(feature, accounts: session.accountSetup.accounts.map(\.id), gate: session.syncNodeFeatures)
            lastUserRecordKindAnswer[feature] = answer
            return answer
        }
        return lastUserRecordKindAnswer[feature] ?? false
    }

    static func recordKindSyncs(_ feature: SyncNodeFeature, accounts: [AccountID], gate: any SyncNodeFeatureGating) -> Bool {
        accounts.contains { !gate.isDefinitelyHidden(feature, for: $0) }
    }

    /// The feature gate, one per runtime and so the same answers in every window, on iPhone and Mac: the core's
    /// `FeatureAvailability` from the store's reader core (CR-8; the Mac app's reads the service's store), asked again
    /// when the Node client's state or mirror moves (a Node's new feature list emits no event of its own) and when
    /// the accounts change. The membership (from the newest session's device account) picks a Direct account's offer.
    public private(set) lazy var syncNodeFeatureGate: SyncNodeFeatureGate = {
        let gate = SyncNodeFeatureGate(
            answers: SyncNodeFeatureGate.coreAnswers(store: store),
            membership: { [weak self] in Self.featureMembership(self?.featureMembershipSource) }
        )
        gate.reloadOnCoreSignals(center: CoreChangeSignal.appCenter)
        gate.reloadOnAccountChanges()
        return gate
    }()
    /// The device account whose membership the gate passes (the newest session's).
    private weak var featureMembershipSource: DeviceAccountModel?

    /// This device's Node membership as the core reads it: unknown while it can't be read; nil without a device
    /// account (the core then infers it from the accounts' sources).
    static func featureMembership(_ deviceAccount: DeviceAccountModel?) -> CoreAPIV1.FeatureMembership? {
        guard let deviceAccount else { return nil }
        guard deviceAccount.isMembershipKnown else { return .unknown }
        return deviceAccount.isNodeAccount ? .member : .none
    }

    /// The Node-backed accounts of this runtime, for every Node-only feature (the feature
    /// gate, synced records, scheduling).
    ///
    /// The iPhone's bridge writes `.nodeBacked` rows into the store, and those are what it
    /// reads. A Mac that runs on a Sync Node authority writes none: its Node account is the
    /// authority's own (`selectedNodeSource`, or the authority's mailbox), and it counts
    /// as following its Node.
    func nodeMailSources() -> [AccountMailSource] {
        Self.nodeMailSources(store: store, authority: mailAuthority, selectedNodeSource: configuration.selectedNodeSource, selectedAccountID: configuration.selectedAccountID)
    }

    nonisolated static func nodeMailSources(
        store: SQLiteMailStore, authority: (any PlainpostMailAuthority)?, selectedNodeSource: AccountMailSource?, selectedAccountID: AccountID?
    ) -> [AccountMailSource] {
        var sources = ((try? store.mailSources()) ?? []).filter { $0.kind == .nodeBacked }
        if let selectedNodeSource, selectedNodeSource.kind == .nodeBacked,
           !sources.contains(where: { $0.accountID == selectedNodeSource.accountID }) {
            sources.append(selectedNodeSource)
        }
        #if os(macOS)
        if let source = authoritySource(authority, selectedAccountID: selectedAccountID),
           !sources.contains(where: { $0.accountID == source.accountID }) {
            sources.append(source)
        }
        #endif
        return sources
    }

    #if os(macOS)
    /// The Node account behind a Sync Node authority. The authority names no Node device, so
    /// the source's `nodeID` is a stable UUID taken from the logical mailbox ID; it only has
    /// to tell one Node account's synced-record state from another's.
    private nonisolated static func authoritySource(_ authority: (any PlainpostMailAuthority)?, selectedAccountID: AccountID?) -> AccountMailSource? {
        guard let authority = authority as? any NodeScopedMailAuthority,
              let accountID = authority.accountID ?? selectedAccountID,
              let account = authority.mailAccount,
              let logical = try? NodeSyncCodec.encodeLogicalMailboxID(account.logicalMailboxID) else { return nil }
        let bytes = [UInt8](account.logicalMailboxID.rawValue.prefix(16))
        guard bytes.count == 16 else { return nil }
        let nodeID = UUID(uuid: (bytes[0], bytes[1], bytes[2], bytes[3], bytes[4], bytes[5], bytes[6], bytes[7], bytes[8], bytes[9], bytes[10], bytes[11], bytes[12], bytes[13], bytes[14], bytes[15])).uuidString.lowercased()
        return AccountMailSource.direct(accountID).nodeBacked(nodeID: nodeID, logicalMailboxID: logical, providerIdentity: account.providerIdentity)
    }
    #endif

    /// The app's Node sender: the iPhone's in-process broker, or the Mac service's broker. Both apply the broker's
    /// app allowlist. With `NodeClientBridgeFactory`'s flag on (P6-h0) it is the core's lane instead
    /// (`NodeProxyRequest`, caller `app`, the same `appRoutes`), in process or through the service.
    func nodeAppSender() -> any NodeSessionRequestSending {
        NodeClientBridgeFactory.appSender(core: runtimeDependencies?.nodeClient ?? (runtimeDependencies == nil ? NodeClientBridgeFactory.serviceNodeClient : nil)) {
            runtimeDependencies?.nodeAppSender ?? ServiceBrokeredNodeSender(serviceClient: serviceClient)
        }
    }

    /// The app's sender to one Node (#76: an account another membership's Node serves); nil: `nodeAppSender` only.
    func nodeAppSenderForNode() -> (@Sendable (_ nodeID: String) -> (any NodeSessionRequestSending)?)? {
        NodeClientBridgeFactory.appSenderForNode(core: runtimeDependencies?.nodeClient ?? (runtimeDependencies == nil ? NodeClientBridgeFactory.serviceNodeClient : nil))
    }

    /// The Mac's service mirror proxy (see `serviceNodeMirror`): the account rows come from the runtime's store.
    private static func serviceNodeMirror(
        client: any PlainpostServiceClientProtocol, store: SQLiteMailStore
    ) -> any DeviceNodeMirrorObserving {
        NodeClientBridgeFactory.serviceMirror(core: NodeClientBridgeFactory.serviceNodeClient, store: store) {
            PlainpostServiceNodeMirror(client: client, notificationCenter: Self.nodeMirrorSignalCenter)
        }
    }

    /// The Node's feature list over the app's session. A Node without the route answers
    /// `[]`; any other failure answers nil, so the last known list stays.
    private func readNodeCapabilities() async -> [String]? {
        do {
            return try await NodeSyncClient(sender: nodeAppSender()).capabilities().features
        } catch NodeSyncClientError.notFound {
            return []
        } catch {
            return nil
        }
    }

    /// Test seam: replaces the Node's account list read.
    var nodeAccountsReadOverride: (@Sendable () async -> [NodeMailAccount]?)?

    /// The Node's mail accounts with their states: the Sync Node page's chosen membership's Node (#76,
    /// `pageNodeSender`), else the active one's over the app's session. Nil when they can't be read, which keeps the
    /// last list.
    private func readNodeAccounts() async -> [NodeMailAccount]? {
        if let nodeAccountsReadOverride { return await nodeAccountsReadOverride() }
        let sender = await pageNodeSender() ?? nodeAppSender()
        return try? await NodeMailAccountCatalog.load(NodeSyncClient(sender: sender)).accounts
    }

    /// The Node the Sync Node page shows (#76: the membership the person chose on its list), nil while the active one
    /// shows. The page's status and mail-account catalog follow it, on both apps.
    public private(set) var pageNodeID: String?
    /// Test seam: replaces the core's `NodeOverview` for the page's Node.
    var nodeOverviewOverride: (@Sendable (_ nodeID: String) async throws -> CoreAPIV1.NodeOverviewResult)?

    /// Follows the Node `page` shows (`NodeAccountPageModel.onShownNodeChanged`); both hosts call it where they build
    /// the Settings host.
    public func followPageMembership(_ page: NodeAccountPageModel?) {
        guard let page else { return }
        page.onShownNodeChanged = { [weak self] nodeID in
            Task { @MainActor [weak self] in await self?.showPageNode(nodeID) }
        }
    }

    /// Shows `nodeID`'s Node on the Sync Node page (nil: the active one's): its catalog and status are read again.
    public func showPageNode(_ nodeID: String?) async {
        let next = nodeID?.lowercased()
        guard next != pageNodeID else { return }
        pageNodeID = next
        await syncNodeAccountsModel.refresh()
        await nodeSettingsModel?.refresh()
    }

    /// The page's reads of its chosen Node (`NodeOverviewSender` over the core's `NodeOverview`), nil while the active
    /// one shows or this runtime has no core Node client (the page then reads the active one's).
    func pageNodeSender() async -> (any NodeSessionRequestSending)? {
        guard let nodeID = pageNodeID else { return nil }
        let handle = runtimeDependencies?.nodeClient ?? (runtimeDependencies == nil ? NodeClientBridgeFactory.serviceNodeClient : nil)
        guard let overview = nodeOverviewOverride ?? handle?.nodeOverview else { return nil }
        return await NodeOverviewSender.load(nodeID: nodeID, overview: overview)
    }

    /// One round of the user-record sync: Swift's kinds into the core (`CoreUserRecordPump`), the core's pass with the
    /// Node, then what the pass brought back to Swift's consumers. Nothing without a Node account or a writer.
    public func syncUserRecordsIfDue() async {
        await syncUserRecords(force: false)
    }

    private func syncUserRecords(force: Bool) async {
        guard accountAccess == .readWrite, !nodeMailSources().isEmpty else { return }
        await userRecordPump.run()
        await syncCoreUserRecords(force: force)
        await userRecordPump.run()
    }

    /// The core's user-record sync pass (P6-u3; P6-h0's client also runs it on its own tick): every kind, the core's
    /// definitions and Swift's (P6-u4), through the writer core's Node lane. The rules follow the `.rules` capability as
    /// the Swift consumers did. Nothing without a Node or a writer.
    func syncCoreUserRecords(force: Bool) async {
        guard accountAccess == .readWrite, !nodeMailSources().isEmpty else { return }
        let rulesActive = userRecordKindSyncs(.rules)
        let store = store
        try? await store.setCoreUserRecordKinds([MailRuleRecordV1.kind: rulesActive, MailRuleNodeStatusV1.kind: rulesActive])
        // As the device's Node account (the Node client's: the iPhone's in-process client, the Mac service's over XPC,
        // which stamps its own); a mail account names no custody record (P6-u4).
        try? await userRecordNodeClient?.userRecordSync?(force)
    }

    /// The Node client whose account the user-record pass runs as (as `makeNodeSearchPhase` picks it).
    private var userRecordNodeClient: NodeClientHandle? {
        if isDeviceWideDirect { return runtimeDependencies?.nodeClient }
        if runtimeDependencies == nil, configuration.selectedAccountID == nil, configuration.mailAuthority == nil {
            return NodeClientBridgeFactory.serviceNodeClient
        }
        return nil
    }

    /// A local edit or the app coming forward: sync now, not at the next interval.
    public func requestUserRecordSync() async {
        await syncUserRecords(force: true)
    }

    /// Syncs user records now, in the background. Nothing without a Sync Node. (A held change, such as Block's
    /// existing-mail request, is the core's to send when its window ends: #82.)
    func requestUserRecordSyncSoon() {
        guard !nodeMailSources().isEmpty else { return }
        Task { [weak self] in await self?.requestUserRecordSync() }
    }

    /// Re-reads the Node's features when this device-wide runtime's accounts need it.
    func refreshDeviceNodeFeatures() async {
        guard isDeviceWideDirect else { return }
        await deviceNodeFeatureSource.observe((try? store.mailSources()) ?? [])
    }

    public func startUserRecordSync(interval: Duration = .seconds(30)) {
        guard userRecordSyncTask == nil, accountAccess == .readWrite else { return }
        // The core's inbox for Swift's kinds grew (`userRecordsChanged`, read by this process's change replay): hand it
        // to the consumers now rather than at the next tick.
        userRecordInboxObserver = NotificationCenter.default.addObserver(
            forName: CoreChangeKind.userRecordsChangedNotification, object: nil, queue: nil
        ) { [weak self] _ in
            Task { @MainActor [weak self] in
                guard let self, self.accountAccess == .readWrite, !self.nodeMailSources().isEmpty else { return }
                await self.userRecordPump.run()
            }
        }
        userRecordSyncTask = Task { [weak self] in
            while !Task.isCancelled {
                await self?.refreshDeviceNodeFeatures()
                await self?.syncUserRecordsIfDue()
                self?.considerAutomaticWritingStyleLearning()
                try? await Task.sleep(for: interval)
            }
        }
    }

    public func stopUserRecordSync() {
        userRecordSyncTask?.cancel()
        userRecordSyncTask = nil
        if let userRecordInboxObserver { NotificationCenter.default.removeObserver(userRecordInboxObserver) }
        userRecordInboxObserver = nil
    }

    /// Whether this device has any mail account: a local one, or a Sync Node's.
    /// Throws when the accounts can't be read, which is never "no accounts".
    public func mailAccountsExist() throws -> Bool {
        if mailAuthority != nil { return true }
        return try !store.readAccounts().isEmpty
    }

    /// `mailAccountsExist`, with the store read off the main thread.
    public func mailAccountsExistOffMain() async throws -> Bool {
        if mailAuthority != nil { return true }
        let store = store
        return try await Task.detached(priority: .userInitiated) { try !store.readAccounts().isEmpty }.value
    }

    /// The mailbox a new root shows until its first snapshot loads.
    private func initialInboxViewModel() -> InboxViewModel {
        .loading(
            requiresAccountSetup: (try? mailAccountsExist()) == false,
            setupSource: mailAuthority == nil ? .localAccount : .syncNode
        )
    }

    /// Resolves an opaque notification token without logging or returning any
    /// identifier that the local mail authority cannot prove exists.
    /// - Parameter logicalMailboxHint: a push envelope's logical mailbox (base64url), an
    ///   unauthenticated hint naming which Sync Node account to look in first.
    /// - Parameter deadline: when a wait on the device's mirror ends whatever happens (`notificationMirrorCap` from
    ///   now when nil): an open looked for again on a runtime that replaced this one keeps the first one's.
    public func resolveNotificationOpen(
        _ token: String, logicalMailboxHint: String? = nil, waitingUntil deadline: ContinuousClock.Instant? = nil
    ) async -> PlainpostNotificationOpenDestination {
        let signposter = OSSignposter(subsystem: "com.plainpost.performance", category: "runtime")
        let interval = signposter.beginInterval("NotificationOpen", id: signposter.makeSignpostID())
        defer { signposter.endInterval("NotificationOpen", interval) }
        guard !token.isEmpty, token.utf8.count <= 256,
              !token.contains(where: { $0 == "\0" || $0.isNewline }) else { return .allInboxes }
        guard !Task.isCancelled else { return .allInboxes }
        // A tap on a device job alert the Mac service posted (#95): it names a draft, not a message digest.
        if let tap = DeviceJobAlertTap(openToken: token) {
            return .resolve(tap) { [store] accountID, draftID in Self.sentMessageID(accountID: accountID, draftID: draftID, in: store) }
        }
        // A Sync Node push (it names its logical mailbox) names a Node message ID, which no
        // local identity hashes to: skip the scan of every local message and go straight to
        // the mirror. Only a local alert, which names no mailbox, needs the scan.
        if isDeviceWideDirect, logicalMailboxHint != nil {
            return await resolveMirroredNotificationOpen(token, logicalMailboxHint: logicalMailboxHint, deadline: deadline)
        }
        var generation = metadataReadGeneration
        var identity = try? await inboxProjectionRepository.notificationIdentity(token)
        var verified = await notificationIdentityIsVerified(identity)
        // The inbox snapshot moved on mid-read (a mirror or sync pass landing): read again
        // rather than dropping the tap into All Inboxes, which a busy phone hit often.
        for _ in 0..<Self.notificationIdentityRereads
        where generation != metadataReadGeneration && !Task.isCancelled {
            generation = metadataReadGeneration
            identity = try? await inboxProjectionRepository.notificationIdentity(token)
            verified = await notificationIdentityIsVerified(identity)
        }
        guard let read = identity, verified,
              generation == metadataReadGeneration, !Task.isCancelled,
              acceptsReadAuthority(read.authority) else {
            // Still no settled read: the phone's mirror, which checks its own currency, may
            // have the message, as it would for a read that settled with no local match.
            if isDeviceWideDirect, !Task.isCancelled {
                return await resolveMirroredNotificationOpen(token, logicalMailboxHint: logicalMailboxHint, deadline: deadline)
            }
            return .allInboxes
        }
        if let destination = read.destination { return destination }
        if isDeviceWideDirect {
            return await resolveMirroredNotificationOpen(token, logicalMailboxHint: logicalMailboxHint, deadline: deadline)
        }
        let selectedAccountID = configuration.selectedAccountID
        let selectedSource = read.authority.source
        if runtimeDependencies != nil { return .allInboxes }
        if let selectedAccountID {
            guard let nodeAuthority = mailAuthority as? any NodeScopedMailAuthority,
                  nodeAuthority.accountID == selectedAccountID,
                  let nodeAccount = nodeAuthority.mailAccount,
                  selectedSource?.kind == .nodeBacked,
                  selectedSource?.mode == .node,
                  selectedSource?.providerIdentity == nodeAccount.providerIdentity else {
                return .allInboxes
            }
        }
        if let resolver = notificationDeepLinkResolver {
            if let messageID = await resolver.messageID(forOpaqueToken: token) {
                if (try? await inboxProjectionRepository.notificationMappingIsCurrent(
                    messageID: messageID, authority: read.authority
                )) == true, generation == metadataReadGeneration, !Task.isCancelled,
                   acceptsReadAuthority(read.authority) {
                    return .resolve(token: token, deepLinkMapping: [token: messageID])
                }
            }
            if let refresher = resolver as? any PlainpostNotificationDeepLinkRefreshing {
                guard generation == metadataReadGeneration, !Task.isCancelled else { return .allInboxes }
                await refresher.refreshForNotification()
                if let messageID = await resolver.messageID(forOpaqueToken: token) {
                    if (try? await inboxProjectionRepository.notificationMappingIsCurrent(
                        messageID: messageID, authority: read.authority
                    )) == true, generation == metadataReadGeneration, !Task.isCancelled,
                       acceptsReadAuthority(read.authority) {
                        return .resolve(token: token, deepLinkMapping: [token: messageID])
                    }
                }
            }
        }
        return .allInboxes
    }

    /// A Sync Node's push names the Node's own message ID: the device-wide runtime finds the
    /// message it mirrored from it, in place, with no account switch. A served account's
    /// message opens; anything else (its account removed, the message gone) is unavailable.
    /// The mirror writes while this waits, so the result is checked against the owner's
    /// current source rather than one read generation.
    private func resolveMirroredNotificationOpen(
        _ token: String, logicalMailboxHint: String?, deadline: ContinuousClock.Instant?
    ) async -> PlainpostNotificationOpenDestination {
        let store = store
        var checked = Set<String>()
        let lookup = { (skipping: Set<String>) in
            await Task.detached(priority: .userInitiated) {
                DeviceMailScope.mirroredMessage(
                    notificationToken: token, logicalMailboxHint: logicalMailboxHint,
                    skipping: skipping, in: store)
            }.value
        }
        let started = ContinuousClock.now
        let first = await lookup(checked)
        var found = first.found
        checked = first.checked
        notificationOpenLogger.error("notification_open_lookup mirrored=\(found != nil, privacy: .public)")
        // A push can arrive (or launch the app) before the mirror has its message: mirror
        // now and look again for a moment before saying it's gone.
        // The push's account, from the mailbox it names; every Node account when it names none. A cold store may
        // not know it yet (the device is still reading its Node accounts): read again as the wait goes on.
        var tappedAccounts = Self.nodeAccounts(forPushMailbox: logicalMailboxHint, in: store)
        var pushAccountKnown = Self.knowsPushAccount(logicalMailboxHint, in: store)
        if found == nil, let nodeMail = runtimeDependencies?.deviceNodeMail {
            // "Unreachable" counts only from a pass that ended after the tap (after the first live reading: a stopped
            // client's count carries on from before its stop): the flag from before it may be stale, and the pass
            // running now may still bring the message.
            let atTap = await nodeMail.observedMirrorPasses
            var passesAtTap = atTap?.finished
            await nodeMail.wakeMirror()
            // Never "gone" before a pass that could have brought the message has ended (NotificationMirrorWait):
            // past the base wait only the pass running then is waited out, and the cap (a pass that never ends) ends
            // it whatever happens. Back (or Cancel on iPad) leaves the open at any time.
            var wait = NotificationMirrorWait(
                now: .now, wait: notificationMirrorWait, cap: deadline, accountKnown: pushAccountKnown, passes: atTap)
            var attempts = 0
            while found == nil, !Task.isCancelled {
                // The account list, read once a second (not on every look) while it doesn't have the push's account.
                if !pushAccountKnown, attempts.isMultiple(of: 10), attempts > 0 {
                    pushAccountKnown = Self.knowsPushAccount(logicalMailboxHint, in: store)
                    tappedAccounts = Self.nodeAccounts(forPushMailbox: logicalMailboxHint, in: store)
                }
                let passes = await nodeMail.observedMirrorPasses
                if passesAtTap == nil { passesAtTap = passes?.finished }
                if wait.decide(now: .now, accountKnown: pushAccountKnown, passes: passes) == .stop { break }
                // The pass commits the message part way through: look often, so the open
                // follows it closely.
                try? await Task.sleep(for: .milliseconds(100))
                attempts += 1
                if attempts.isMultiple(of: 5), let passes, let passesAtTap, passes.finished > passesAtTap,
                   Self.isUnreachable(tappedAccounts, in: await nodeMail.accountStates()) { break }
                // A pass that failed (a dropped connection) backs off before the next, and a mirror still reading its
                // accounts hasn't run one: ask for another once a second while one is wanted.
                if attempts.isMultiple(of: 10), wait.asksForPasses(now: .now, passes: passes) { await nodeMail.wakeMirror() }
                (found, checked) = await lookup(checked)
            }
            let conclusive = wait.couldHaveArrived(await nodeMail.observedMirrorPasses)
            notificationOpenLogger.error("notification_open_mirror_wait found=\(found != nil, privacy: .public) attempts=\(attempts, privacy: .public) conclusive=\(conclusive, privacy: .public) elapsed=\(started.duration(to: .now).formatted(.units(allowed: [.milliseconds])), privacy: .public)")
        }
        guard !Task.isCancelled else { return .allInboxes }
        if found == nil, let nodeMail = runtimeDependencies?.deviceNodeMail,
           Self.isUnreachable(tappedAccounts, in: await nodeMail.accountStates()) {
            return .syncNodeUnreachable
        }
        guard let found,
              let generationNow = try? DeviceMailScope.requireCurrentOwner(found.owner, expected: nil, in: store),
              store.accountID(forMessageID: found.messageID) == found.owner,
              (try? store.messageSummary(id: found.messageID))??.isDeleted == false else {
            return .messageUnavailable
        }
        let sources = DeviceMailScope.current(in: store)
        guard sources.generations[found.owner] == generationNow else { return .messageUnavailable }
        deviceDirectReadState.record([(found.messageID, found.owner)], sources: sources)
        return .message(found.messageID.rawValue)
    }

    /// The Node accounts a push may be for: the one whose mailbox it names, or every Node
    /// account when it names none (or one this device doesn't know).
    nonisolated static func nodeAccounts(forPushMailbox mailbox: String?, in store: SQLiteMailStore) -> Set<AccountID> {
        let node = ((try? store.mailSources()) ?? []).filter { $0.kind == .nodeBacked }
        let named = Set(node.filter { mailbox != nil && $0.logicalMailboxID == mailbox }.map(\.accountID))
        return named.isEmpty ? Set(node.map(\.accountID)) : named
    }

    /// Whether this device has the Node account a push is for: the one whose mailbox it names, or any Node account
    /// when it names none.
    nonisolated static func knowsPushAccount(_ mailbox: String?, in store: SQLiteMailStore) -> Bool {
        let node = ((try? store.mailSources()) ?? []).filter { $0.kind == .nodeBacked }
        guard let mailbox else { return !node.isEmpty }
        return node.contains { $0.logicalMailboxID == mailbox }
    }

    /// The push's accounts can't be reached: every one of them the bridge reports on is unreachable.
    nonisolated static func isUnreachable(_ accounts: Set<AccountID>, in states: [AccountID: DeviceNodeAccountState]) -> Bool {
        let known = accounts.compactMap { states[$0] }
        return !known.isEmpty && known.allSatisfy { $0 == .unreachable }
    }

    /// How many times a notification's identity is read again when the inbox snapshot changes
    /// during the read.
    static let notificationIdentityRereads = 5

    private func notificationIdentityIsVerified(_ identity: NotificationIdentityRead?) async -> Bool {
        guard let identity else { return false }
        return (try? await inboxProjectionRepository.verifyAuthority(identity.authority)) != nil
    }

    /// How long a Sync Node push's message is looked for, a tenth of a second apart, after
    /// waking the mirror: long enough for a pass that has to retry. "Opening message…"
    /// shows meanwhile.
    var notificationMirrorWait: Duration = .seconds(10)

    /// When a Sync Node push's open stops waiting on the mirror whatever happens, from the tap.
    public var notificationMirrorCap: Duration { notificationMirrorWait * 12 }

    /// The actor re-reads database authority; this final synchronous check fences
    /// the selected runtime identity without waiting for SQLite on MainActor.
    private func acceptsReadAuthority(_ authority: InboxReadAuthority) -> Bool {
        if isDeviceWideDirect {
            guard authority.accountID == nil, let sources = authority.deviceDirect else { return false }
            deviceDirectReadState.value = sources
            return true
        }
        guard authority.accountID == configuration.selectedAccountID else { return false }
        if let expected = configuration.selectedNodeSource, authority.source != expected { return false }
        return true
    }

    /// Consumes the authority-owned one-shot attachment stream. The reader
    /// never reaches into a provider or local mailbox implementation.
    public func readNodeAttachment(_ attachment: MailAttachment) async throws -> Data {
        guard let mailAttachmentService else {
            throw PlainpostError.notFound("Attachment service is unavailable.")
        }
        return try await mailAttachmentService.attachment(id: attachment.id).readAll()
    }

    /// Saves one verified Node attachment as an observable local artifact.
    /// MailAttachmentStream.readAll validates declared size and SHA-256 before
    /// any bytes are written, and consuming the stream closes its producer.
    public func saveNodeAttachment(_ attachment: MailAttachment) async throws -> URL {
        let artifact = try await saveNodeAttachmentArtifact(attachment)
        return artifact.url
    }

    /// Writes a verified attachment into a unique mode-0700 temporary
    /// directory. The typed artifact owns cleanup and can be handed to a
    /// share/open surface without exposing a provider or mutable string event.
    public func saveNodeAttachmentArtifact(_ attachment: MailAttachment) async throws -> PlainpostAttachmentArtifact {
        let bytes = try await readNodeAttachment(attachment)
        let safeName = attachment.filename
            .replacingOccurrences(of: "/", with: "_")
            .replacingOccurrences(of: "\\", with: "_")
        let filename = safeName.isEmpty ? attachment.id : safeName
        return try writeNodeAttachmentArtifact(
            bytes: bytes,
            filename: filename,
            temporaryRoot: FileManager.default.temporaryDirectory,
            write: { bytes, url in try bytes.write(to: url, options: .atomic) },
            setFilePermissions: { url in
                try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: url.path)
            }
        )
    }

    /// The image parts a shown message's HTML names by `cid:`, read from this
    /// device's store. A message outside the runtime's account gets none.
    public func inlineImageParts(for messageID: String) -> [InlineImagePart] {
        let id = MessageID(messageID)
        guard let accountID = store.accountID(forMessageID: id),
              configuration.selectedAccountID == nil || configuration.selectedAccountID == accountID
        else { return [] }
        return (try? store.inlineImageParts(messageID: id)) ?? []
    }

    /// Downloads the inline images of a shown message that its account's sync left for later (issue #60). True
    /// when `inlineImageParts(for:)` is worth reading again.
    public func downloadInlineImages(for messageID: String) async -> Bool {
        let id = MessageID(messageID)
        guard let accountID = store.accountID(forMessageID: id),
              configuration.selectedAccountID == nil || configuration.selectedAccountID == accountID
        else { return false }
        return await attachmentDownloads.downloadInlineImages(of: id, accountID: accountID)
    }

    /// The drafts the person saved in this app's composer for an account, which
    /// the account's Drafts folder lists above the server's own drafts. A draft held for
    /// Send Later is listed in Scheduled instead.
    public func localDrafts(accountID: AccountID) -> [Draft] {
        guard configuration.selectedAccountID == nil || configuration.selectedAccountID == accountID else { return [] }
        return ((try? store.drafts(
            requiredIDPrefix: Self.localDraftIDPrefix, requiredCreatorID: Self.localDraftActor.id,
            accountID: accountID, limit: 200
        )) ?? []).filter { $0.scheduledSendAt == nil }
    }

    /// What the account's drafts' newest Send through the mail intent journal came to
    /// (`DraftSendProblem.outcome`). A Direct account's Send has no journal row: none.
    func localDraftSendOutcomes(accountID: AccountID) -> [DraftID: DraftSendOutcome] {
        guard let sends = try? store.latestSendIntents(accountID: accountID) else { return [:] }
        return sends.compactMapValues(DraftSendProblem.outcome(of:))
    }

    /// The accounts whose local drafts this runtime shows.
    /// The drafts saved in this app's composer that answer a conversation.
    nonisolated static func localReplyDraftThreads(_ store: SQLiteMailStore) -> [ReplyDraftRef] {
        ((try? store.replyDraftThreads(
            requiredIDPrefix: Self.localDraftIDPrefix, requiredCreatorID: Self.localDraftActor.id
        )) ?? []).map { ReplyDraftRef(draftID: $0.draftID, threadID: $0.threadID) }
    }

    func localDraftAccounts() -> [AccountID] {
        store.accounts.map(\.id).filter { configuration.selectedAccountID == nil || configuration.selectedAccountID == $0 }
    }

    // MARK: Send Later and reminders

    /// The sent message of a draft this app sent (its Message-ID is `<draftID@plainpost.local>`), if this device has it.
    nonisolated static func sentMessageID(accountID: AccountID, draftID: DraftID, in store: SQLiteMailStore) -> MessageID? {
        (try? store.messageID(accountID: accountID, rfcMessageID: "<\(draftID.rawValue)@plainpost.local>")) ?? nil
    }

    /// Gives a session Send Later and reminders when this runtime can reach a Sync Node and
    /// upload drafts there: the iPhone through its Node mail bridge, the Mac through its
    /// service. Composers made afterwards are configured with the same model.
    private func installScheduledMail(in session: MailSession) {
        // Before the guard: a device that can't schedule still answers with the sheet.
        schedulingRouterForComposers = session.composeSchedulingRouter
        session.composer.schedulingRouter = session.composeSchedulingRouter
        guard accountAccess == .readWrite, let uploader = nodeDraftUploader else { return }
        let store = store
        let model = ScheduledMailModel(
            service: ScheduledSendService(scheduling: scheduledMail, uploader: uploader, heldDrafts: nodeHeldDrafts),
            gate: session.syncNodeFeatures,
            accounts: { [weak session] in session?.accountSetup.accounts.map(\.id) ?? [] },
            localDrafts: heldLocalDraftActions(),
            sentMessageID: { accountID, draftID in Self.sentMessageID(accountID: accountID, draftID: draftID, in: store) }
        )
        model.reminderDateParser = reminderDateParser
        session.installScheduledMail(model)
        scheduledMailForComposers = model
        schedulingGateForComposers = session.syncNodeFeatures
    }

    // MARK: Snooze

    /// Gives a session snooze. It needs only the Node's scheduler, so it is offered wherever
    /// this runtime can change mail, Sync Node authority runtimes included; the gate keeps it
    /// hidden on Direct accounts and on a Node that doesn't offer it.
    private func installSnoozedMail(in session: MailSession) {
        snoozeSession = session
        // A snooze names the Node's message; a mirror links its own IDs to it.
        session.nodeMessageID = { [weak self] id in self?.snoozeNodeMessageID(id) }
        session.localMessageID = { [weak self] id, accountID in self?.snoozeLocalMessageID(id, accountID: accountID) ?? id }
        session.conversationKey = { [weak self] id, accountID in self?.snoozeConversationKey(id, accountID: accountID) }
        guard accountAccess == .readWrite else { return }
        // A Direct account's Remind Me on this device (P6-d1s), where Undo Send's jobs run too.
        if mailAuthority == nil { installDirectReminders() }
        let snoozedMail = SnoozedMailModel(
            scheduling: scheduledMail,
            gate: session.syncNodeFeatures,
            accounts: { [weak session] in session?.accountSetup.accounts.map(\.id) ?? [] },
            target: { [weak self] messageID, accountID in self?.snoozeTarget(messageID: messageID, accountID: accountID) },
            // A failure is shown once on this device, not again on every launch.
            seenFailures: UserDefaultsSnoozeFailureSeenStore(),
            // A new reminder on a returned conversation: the return is seen.
            reminderSet: { [weak self, weak session] target in
                guard let session else { return }
                self?.markReminderSeen(session.localMessageID(target.messageID, target.accountID))
            },
            newestIsMine: { [weak self, weak session] target in
                guard let self, let session else { return false }
                return (try? self.store.newestLiveMessageIsFromAccount(session.localMessageID(target.messageID, target.accountID))) ?? false
            },
            conversationKey: { [weak self] in self?.snoozeConversationKey($0, accountID: $1) },
            direct: directReminderJobs, notifier: localReminderNotifier
        )
        snoozedMail.reminderDateParser = reminderDateParser
        session.installSnoozedMail(snoozedMail)
    }

    /// The Node's own ID for a local message, which a snooze names. A Sync Node authority's
    /// messages already carry it. Elsewhere a mirror links its local IDs to the Node's; with
    /// no link yet the message can't be named, and nil makes the snooze say so, not send.
    func snoozeNodeMessageID(_ messageID: MessageID) -> MessageID? {
        if mailAuthority != nil { return messageID }
        return ((try? store.nodeMessageID(for: messageID)) ?? nil).map { MessageID($0) }
    }

    /// The local message a Node message ID names, to open a snoozed conversation.
    func snoozeLocalMessageID(_ messageID: MessageID, accountID: AccountID) -> MessageID {
        if mailAuthority != nil { return messageID }
        return ((try? store.messageID(forNodeMessageID: messageID.rawValue, accountID: accountID)) ?? nil) ?? messageID
    }

    /// The conversation of a message the Node names; nil while it isn't stored here.
    func snoozeConversationKey(_ messageID: MessageID, accountID: AccountID) -> String? {
        (try? store.conversationKey(forMessageID: snoozeLocalMessageID(messageID, accountID: accountID))) ?? nil
    }

    /// The message menu's snooze target: nil, so nothing is sent, when the message isn't
    /// known here or isn't linked to the Node yet.
    func snoozeTarget(messageID: MessageID, accountID: AccountID) -> SnoozeTarget? {
        // A Direct account's reminder on this device names the core's own message (P6-d1s).
        let onDevice = directReminderJobs?.runsOnDevice(accountID) == true
        guard let message = messageMenuSummary(id: messageID.rawValue),
              let nodeID = onDevice ? messageID : snoozeNodeMessageID(messageID) else { return nil }
        let name = message.fromDisplayName?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        return SnoozeTarget(messageID: nodeID, accountID: accountID, subject: message.subject,
                            sender: name.isEmpty ? message.from.rawValue : name,
                            conversationKey: snoozeConversationKey(nodeID, accountID: accountID))
    }

    /// Where a Send Later draft is uploaded: the iPhone's Node mail bridge, or the Mac's
    /// service. Nil where neither runs (a Sync Node authority runtime, a selected account).
    private var nodeDraftUploader: (any NodeDraftUploading)? {
        if let bridge = runtimeDependencies?.deviceNodeMail { return DeviceNodeDraftUploader(bridge: bridge) }
        if runtimeDependencies == nil, mailAuthority == nil, configuration.selectedAccountID == nil {
            return ServiceNodeDraftUploader(serviceClient: serviceClient)
        }
        return nil
    }

    /// Configures a composer this runtime made with the session's Send Later model.
    private func configureScheduling(_ composer: ComposerViewModel) {
        composer.schedulingRouter = schedulingRouterForComposers
        guard let scheduledMail = scheduledMailForComposers, let gate = schedulingGateForComposers else { return }
        composer.configureScheduling(gate: gate, scheduledMail: scheduledMail)
    }

    /// This device's drafts held for Send Later, for `ScheduledMailModel`.
    public func heldLocalDraftActions() -> HeldLocalDrafts {
        HeldLocalDrafts(
            draft: { [weak self] id in
                guard let self, let draft = try? self.store.draft(id: id), self.isLocalDraft(draft) else { return nil }
                return draft
            },
            held: { [weak self] in self?.heldLocalDrafts() ?? [] },
            save: { [weak self] draft in try self?.saveLocalDraft(draft) },
            discard: { [weak self] draft in try self?.discardLocalDraft(draft) },
            snapshot: { [weak self] draft in
                self?.restoreSnapshot(forLocalDraft: draft) ?? ComposerRestoreSnapshot(savedDraft: draft, sourceMessageID: nil)
            }
        )
    }

    func isLocalDraft(_ draft: Draft) -> Bool {
        draft.id.rawValue.hasPrefix(Self.localDraftIDPrefix) && draft.createdBy == Self.localDraftActor.id
    }

    /// The local drafts held for Send Later, on every account this runtime shows.
    func heldLocalDrafts() -> [Draft] {
        store.accounts.filter { configuration.selectedAccountID == nil || configuration.selectedAccountID == $0.id }.flatMap { account in
            (try? store.drafts(requiredIDPrefix: Self.localDraftIDPrefix, requiredCreatorID: Self.localDraftActor.id,
                               accountID: account.id, limit: 200)) ?? []
        }.filter { $0.scheduledSendAt != nil }
    }

    /// Saves a local draft as given (held or not); never another kind of draft.
    func saveLocalDraft(_ draft: Draft) throws {
        guard isLocalDraft(draft) else { return }
        _ = try store.createDraft(draft, actor: Self.localDraftActor)
    }

    /// Deletes a draft the person saved in this app's composer.
    public func discardLocalDraft(_ draft: Draft) throws {
        guard configuration.selectedAccountID == nil || configuration.selectedAccountID == draft.accountID else {
            throw PlainpostError.permissionDenied("This draft belongs to another account.")
        }
        try store.deleteDraft(
            id: draft.id, expectedHash: draft.contentHash, actor: Self.localDraftActor,
            requiredIDPrefix: Self.localDraftIDPrefix, requiredCreatorID: Self.localDraftActor.id
        )
    }

    /// What the composer needs to reopen a saved draft: the saved body already
    /// holds any quote, and a reply keeps its threading headers.
    public func restoreSnapshot(forLocalDraft draft: Draft) -> ComposerRestoreSnapshot {
        let source = draft.inReplyTo.flatMap { try? store.messageID(accountID: draft.accountID, rfcMessageID: $0) }
        return ComposerRestoreSnapshot(savedDraft: draft, sourceMessageID: source)
    }

    /// Where the service's Node mirror commit signal is heard: the distributed center (nil),
    /// except in the seeded-store Debug app, whose store is its own, so the installed service's
    /// commits aren't its news (as `MailStoreChangeSignal.debugKeepsChangesInProcess` keeps
    /// store changes in-process).
    nonisolated static var nodeMirrorSignalCenter: NotificationCenter? {
#if DEBUG
        if MailStoreChangeSignal.debugKeepsChangesInProcess { return NotificationCenter() }
#endif
        return nil
    }

    private nonisolated static let localDraftIDPrefix = "drf_"
    private nonisolated static let localDraftActor = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)

    /// The largest attachment the reader fetches only to draw its thumbnail.
    nonisolated static let attachmentPreviewByteLimit = 20 * 1_048_576

    /// The bytes of an image or PDF attachment the reader draws a thumbnail of, read off the
    /// main actor: a Direct account's persisted copy, or the Node's. Nil when it is unavailable.
    public func attachmentPreviewData(_ attachment: MailAttachment) async -> Data? {
        guard attachment.byteCount > 0, attachment.byteCount <= Self.attachmentPreviewByteLimit else { return nil }
        if mailAuthority == nil {
            // A part that waits for its download has no thumbnail: only opening it downloads it.
            guard let (identity, metadata) = try? directAttachmentSource(attachment), !metadata.isPending else { return nil }
            let store = store
            return await Task.detached(priority: .utility) {
                try? Self.readDirectAttachmentBytes(store: store, identity: identity, metadata: metadata)
            }.value
        }
        guard let mailAttachmentService,
              let stream = try? await mailAttachmentService.attachment(id: attachment.id) else { return nil }
        return await Task.detached(priority: .utility) {
            try? await stream.readAll(maxBytes: Self.attachmentPreviewByteLimit)
        }.value
    }

    /// The persisted row a Direct attachment identity names, checked against this runtime's
    /// accounts, the account's current source generation, and the shown metadata.
    private func directAttachmentSource(
        _ attachment: MailAttachment
    ) throws -> (DirectIncomingAttachmentID, SQLiteIncomingAttachmentMetadata) {
        guard mailAuthority == nil,
              let identity = DirectIncomingAttachmentID.decode(attachment.id),
              // The device-wide runtime opens the attachment of any account it serves.
              runtimeDependencies == nil || DeviceMailScope.current(in: store).accountIDs.contains(identity.accountID),
              store.accountID(forMessageID: identity.messageID) == identity.accountID else {
            throw PlainpostError.permissionDenied("Attachment is unavailable for this account.")
        }
        try Self.requireCurrentDirectSource(store: store, identity: identity)
        guard let metadata = try store.incomingMessageAttachmentMetadata(messageID: identity.messageID)
            .first(where: { $0.partPath == identity.partPath }),
              Self.shows(attachment, metadata, identity: identity) else {
            throw PlainpostError.validationFailed("Attachment metadata has changed.")
        }
        return (identity, metadata)
    }

    /// Whether `attachment` is the stored part as the reader shows it. A part shown while it waited for its
    /// download (no digest yet, the size the server declared) is still that part once its bytes arrived: the
    /// download fills in the size and the digest, and the reader may not have redrawn.
    nonisolated static func shows(
        _ attachment: MailAttachment, _ metadata: SQLiteIncomingAttachmentMetadata, identity: DirectIncomingAttachmentID
    ) -> Bool {
        let stored = identity.attachment(for: metadata)
        if stored == attachment { return true }
        return (attachment.contentDigest ?? "").isEmpty && !metadata.isPending
            && stored.id == attachment.id && stored.filename == attachment.filename
            && stored.mimeType == attachment.mimeType && stored.disposition == attachment.disposition
    }

    /// `directAttachmentSource`, after downloading a part the account's sync left for later (issue #60). Throws
    /// `AttachmentDownloads.Failure` when it can't be downloaded.
    private func downloadedDirectAttachmentSource(
        _ attachment: MailAttachment
    ) async throws -> (DirectIncomingAttachmentID, SQLiteIncomingAttachmentMetadata) {
        let (identity, metadata) = try directAttachmentSource(attachment)
        guard metadata.isPending else { return (identity, metadata) }
        try await attachmentDownloads.download(
            partPath: identity.partPath, of: identity.messageID, accountID: identity.accountID)
        try Self.requireCurrentDirectSource(store: store, identity: identity)
        guard let downloaded = try store.incomingMessageAttachmentMetadata(messageID: identity.messageID)
            .first(where: { $0.partPath == identity.partPath }), !downloaded.isPending else {
            throw AttachmentDownloads.Failure.unavailable
        }
        return (identity, downloaded)
    }

    private nonisolated static func requireCurrentDirectSource(
        store: SQLiteMailStore, identity: DirectIncomingAttachmentID
    ) throws {
        let source = try store.mailSource(accountID: identity.accountID)
        guard source.generation == identity.sourceGeneration else {
            throw PlainpostError.permissionDenied("Attachment source has changed.")
        }
    }

    /// Reads a persisted attachment and verifies its size and SHA-256: the core writes it to a file of its own
    /// (`writeDirectAttachment`), which is read and removed.
    private nonisolated static func readDirectAttachmentBytes(
        store: SQLiteMailStore,
        identity: DirectIncomingAttachmentID,
        metadata: SQLiteIncomingAttachmentMetadata
    ) throws -> Data {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("Plainpost-AttachmentRead-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: false,
                                                attributes: [.posixPermissions: 0o700])
        defer { try? FileManager.default.removeItem(at: directory) }
        let url = directory.appendingPathComponent("attachment")
        try writeDirectAttachment(store: store, identity: identity, metadata: metadata, to: url)
        return try Data(contentsOf: url)
    }

    /// Has the core write a persisted attachment to `url` in one read (`AttachmentBytes` with a destination,
    /// client-runtime C2: no bytes cross the bridge, and SQLite loads the payload once instead of once per 512 KiB
    /// chunk), then verifies the file's size and SHA-256 and that the account's source is still the one shown.
    private nonisolated static func writeDirectAttachment(
        store: SQLiteMailStore,
        identity: DirectIncomingAttachmentID,
        metadata: SQLiteIncomingAttachmentMetadata,
        to url: URL
    ) throws {
        try requireCurrentDirectSource(store: store, identity: identity)
        guard try store.coreReads().writeAttachment(
            messageID: identity.messageID, partPath: identity.partPath, byteCount: metadata.byteCount, to: url
        ) == metadata.byteCount else {
            throw PlainpostError.validationFailed("Attachment payload has changed.")
        }
        let handle = try FileHandle(forReadingFrom: url)
        defer { try? handle.close() }
        var hasher = SHA256()
        var count = 0
        while let chunk = try handle.read(upToCount: 1_048_576), !chunk.isEmpty {
            hasher.update(data: chunk)
            count += chunk.count
        }
        guard count == metadata.byteCount,
              hasher.finalize().map({ String(format: "%02x", $0) }).joined() == metadata.sha256 else {
            throw PlainpostError.validationFailed("Attachment payload did not match its digest.")
        }
        try requireCurrentDirectSource(store: store, identity: identity)
    }

    /// Resolves a served account's persisted incoming attachment: a Direct account's own, or
    /// the copy mirrored from its Sync Node. The source generation in the row identity fences
    /// old reader buttons after a Direct/Node transition, including a later return to Direct.
    func saveDirectAttachmentArtifact(_ attachment: MailAttachment) throws -> PlainpostAttachmentArtifact {
        let (identity, metadata) = try directAttachmentSource(attachment)
        return try saveDirectAttachmentArtifact(identity: identity, metadata: metadata)
    }

    /// `saveDirectAttachmentArtifact`, downloading the attachment first when the account's sync left it for later.
    func saveDownloadedDirectAttachmentArtifact(_ attachment: MailAttachment) async throws -> PlainpostAttachmentArtifact {
        let (identity, metadata) = try await downloadedDirectAttachmentSource(attachment)
        return try saveDirectAttachmentArtifact(identity: identity, metadata: metadata)
    }

    private func saveDirectAttachmentArtifact(
        identity: DirectIncomingAttachmentID, metadata: SQLiteIncomingAttachmentMetadata
    ) throws -> PlainpostAttachmentArtifact {
        let store = store
        let artifact = try writeAttachmentArtifact(
            filename: metadata.filename,
            temporaryRoot: FileManager.default.temporaryDirectory,
            writeFile: { url in try Self.writeDirectAttachment(store: store, identity: identity, metadata: metadata, to: url) },
            setFilePermissions: { url in
                try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: url.path)
            }
        )
        do {
            try Self.requireCurrentDirectSource(store: store, identity: identity)
            return artifact
        } catch {
            try? artifact.cleanup()
            throw error
        }
    }

    func smartInboxActivityJob() throws -> PlainpostDurableJob? {
        try store.smartInboxActivityJob()
    }

    func activeSmartInboxRerunJob() throws -> PlainpostDurableJob? {
        try store.activeSmartInboxRerunJob()
    }

    func pauseSmartInboxJob(id: String, reason: PlainpostJobPauseRequestReason = .userRequested) throws {
        guard accountAccess == .readWrite else {
            throw PlainpostError.validationFailed(
                "This cached mailbox is read-only while the account is offline."
            )
        }
        try store.requestJobPause(id: id, reason: reason)
    }

    /// Lifts every Low Power pause once Low Power Mode is off, then wakes the worker.
    func liftLowPowerSmartInboxPauses() async throws {
        guard accountAccess == .readWrite, smartInboxPowerGate.allowsWork,
              !AIProviderSelection.isOff(aiProviderPreferences) else { return }
        guard try store.resumeLowPowerPausedJobs(now: Date()) > 0 else { return }
        try? await (operationWorkerSignal ?? NoopOperationWorkerSignal()).signalWork()
    }

    /// Waits for the Low Power policy to apply every power change seen so far.
    func settleSmartInboxLowPowerPolicy() async {
        await smartInboxLowPowerRerunPolicy?.settle()
    }

    func resumeSmartInboxJob(id: String) async throws {
        guard accountAccess == .readWrite else {
            throw PlainpostError.validationFailed(
                "This cached mailbox is read-only while the account is offline."
            )
        }
        guard smartInboxPowerGate.allowsWork else { throw SmartInboxPowerGateError.lowPowerMode }
        try AIProviderSelection.requireEnabled(AIProviderSelection.resolvedProviderID(from: aiProviderPreferences))
        try store.resumeUserPausedJob(id: id, now: Date())
        let signal = operationWorkerSignal ?? NoopOperationWorkerSignal()
        do {
            try await signal.signalWork()
        } catch {
            let retryDelay = smartInboxResumeSignalRetryDelay
            Task {
                await retryDelay()
                try? await signal.signalWork()
            }
            throw SmartInboxActivityActionError(didCommitResume: true)
        }
    }

    public func makeMailRulesViewModel() -> MailRulesViewModel {
        MailRulesViewModel(
            store: store,
            processor: MailRuleProcessor(store: store),
            accounts: ruleAccounts,
            accountsSource: { [store] in store.accounts },
            selectedDirectAccountID: configuration.selectedAccountID
        )
    }

    /// The block flow's view of this runtime's rules: the same store and processor as Rules & Labels. The core runs
    /// the existing-mail moves and sends a Node's held request when Undo's window ends (#82).
    public func makeBlockRuleOperations() -> BlockRuleOperations {
        let store = store
        let processor = MailRuleProcessor(store: store)
        return BlockRuleOperations(
            rules: { try BlockRuleOperations.blockableRules(in: store) },
            save: { try store.saveMailRule($0) },
            delete: { try store.deleteMailRule(id: $0) },
            // A Sync Node account's mail counts when its Node runs rules: the Node moves it (the core routes, CR-9).
            previewExisting: { rule in try processor.previewExisting(rule: rule, includingNodeAccounts: true) },
            applyExisting: { rule, availableAt in
                try processor.applyExisting(rule: rule, includingNodeAccounts: true, availableAt: availableAt)
            },
            cancelExisting: { runID in try store.cancelMailRuleRun(runID: runID) },
            policy: CoreMailRulePolicy(store: store)
        )
    }

    /// The accounts Rules & Labels offer: every account, read again as the accounts change
    /// (`accountsSource`, #104). A Sync Node account's rules run on its Node (spec §4.2), and
    /// the list says so.
    private var ruleAccounts: [Account] {
        store.accounts
    }

    public func makeMailLabelsViewModel() -> MailLabelsViewModel {
        MailLabelsViewModel(
            definitions: store,
            accounts: ruleAccounts,
            accountsSource: { [store] in store.accounts },
            selectedDirectAccountID: configuration.selectedAccountID,
            offersAutoDone: Self.offersAutoDone(canWrite: accountAccess == .readWrite),
            runReclassification: { [weak self] request in
                guard let self else {
                    throw PlainpostError.notFound("Plainpost isn’t running.")
                }
                return try await self.reclassifyMailLabel(request)
            }
        )
    }

    /// The mail window's split tabs, for the Settings window's Inbox page; nil before a mail
    /// window opens.
    public var settingsInboxSplits: InboxSplitsModel? {
        userRecordSession?.splits
    }

    /// `settingsInboxSplits`, published for a Settings window opened before the mail window.
    public let settingsInboxSplitsSource = InboxSplitsSource()

    /// The Node mail accounts Settings lists, resolved from the active Sync Node authority.
    /// There is never more than one, because a runtime has at most one mail authority.
    public var settingsNodeMailAccounts: [NodeMailAccount] {
        guard let authority = mailAuthority as? any NodeScopedMailAuthority else { return [] }
        return [authority.mailAccount].compactMap { $0 }
    }

    public func makeInboxViewModel() -> InboxViewModel {
        let selectedMessageID: String?
        if let accountID = configuration.selectedAccountID {
            selectedMessageID = try? store.mailboxListMessages(
                inMailboxPath: "INBOX", accountID: accountID, limit: 1, query: ""
            ).first?.id.rawValue
        } else {
            selectedMessageID = store.messagesWithoutBodies.first?.id.rawValue
        }
        return makeInboxViewModel(selectedMessageID: selectedMessageID)
    }

    public func makeAIIndexStatusModel() -> AIIndexStatusModel {
        let indexedMessageCount: Int
        if isDeviceWideDirect {
            indexedMessageCount = DeviceMailScope.current(in: store).accountIDs.reduce(0) {
                $0 + ((try? store.activeMessageCount(accountID: $1)) ?? 0)
            }
        } else {
            #if os(iOS)
            indexedMessageCount = configuration.selectedAccountID.flatMap {
                try? store.activeMessageCount(accountID: $0)
            } ?? 0
            #else
            indexedMessageCount = (try? store.activeMessageCount()) ?? 0
            #endif
        }
        return AIIndexStatusModel(
            snapshot: AIIndexStatusSnapshot(
                state: .ready,
                indexedMessageCount: indexedMessageCount,
                providerID: "local-search",
                modelID: "built-in-local-embeddings",
                isStale: false,
                localOnly: true
            )
        )
    }

    public func makeMailSearchViewModel() -> MailSearchViewModel {
        let deviceDirectAccounts = isDeviceWideDirect ? DeviceMailScope.current(in: store).accountIDs : nil
        let store = store
        return MailSearchViewModel(
            accounts: store.accounts.filter {
                if let deviceDirectAccounts { return deviceDirectAccounts.contains($0.id) }
                return configuration.selectedAccountID == nil || $0.id == configuration.selectedAccountID
            }.map {
                MailSearchAccount(
                    id: $0.id,
                    displayName: $0.displayName.isEmpty ? $0.email.rawValue : $0.displayName,
                    email: $0.email.rawValue
                )
            },
            service: mailSearchService,
            queryParser: mailSearchQueryParser,
            providerPhase: makeNodeSearchPhase(),
            providerName: { accountID in
                guard let account = store.accounts.first(where: { $0.id == accountID }) else { return nil }
                let name = SettingsAccountRow.providerName(account, method: nil)
                return name == "IMAP" ? nil : name
            }
        )
    }

    /// The provider phase of search on both apps, after the device's index (P6-n2, decision 11): the core's
    /// `NodeSearch` through the shell's Node client. The iPhone's device-wide runtime asks its in-process writer core;
    /// the Mac's device-wide runtime asks its service's (`NodeClientBridgeFactory.serviceNodeClient`, over XPC). A
    /// selected-account or authority runtime has none.
    func makeNodeSearchPhase() -> CoreNodeSearchPhase? {
        let handle: NodeClientHandle?
        if isDeviceWideDirect {
            handle = runtimeDependencies?.nodeClient
        } else if runtimeDependencies == nil, configuration.selectedAccountID == nil, configuration.mailAuthority == nil {
            handle = NodeClientBridgeFactory.serviceNodeClient
        } else {
            handle = nil
        }
        if let page = handle?.nodeSearch {
            return CoreNodeSearchPhase(store: store, page: page)
        }
        // Direct-only device-wide runtimes without a Node client handle still search windowed Direct accounts
        // through the store's own writer core.
        if store.coreMailWriter != nil, configuration.selectedAccountID == nil, configuration.mailAuthority == nil {
            return CoreNodeSearchPhase(store: store)
        }
        return nil
    }

    func refreshMailSearchMailboxes(
        in viewModel: MailSearchViewModel,
        forceReload: Bool
    ) async {
        await refreshMailSearchMailboxes(in: viewModel, forceReload: forceReload) { forceReload in
            try await self.inboxProjectionRepository.mailSearchMailboxes(
                forceReload: forceReload, hidingSnoozeFolderFor: self.snoozeFolderAccounts()
            )
        }
    }

    /// Shares admission and publication checks around the asynchronous metadata read.
    func refreshMailSearchMailboxes(
        in viewModel: MailSearchViewModel,
        forceReload: Bool,
        load: @MainActor (Bool) async throws -> [MailSearchMailbox]
    ) async {
        guard !Task.isCancelled else { return }
        guard let mailboxes = try? await load(forceReload), !Task.isCancelled else { return }
        let deviceDirectAccounts = isDeviceWideDirect ? DeviceMailScope.current(in: store).accountIDs : nil
        // A search scoped to some accounts offers only their mailboxes.
        let scopedAccounts = Set(viewModel.scope.accountIDs)
        viewModel.updateMailboxes(mailboxes.filter {
            if !scopedAccounts.isEmpty, !scopedAccounts.contains($0.accountID) { return false }
            if let deviceDirectAccounts { return deviceDirectAccounts.contains($0.accountID) }
            return configuration.selectedAccountID == nil || $0.accountID == configuration.selectedAccountID
        })
    }

    /// Each account's folders with unread counts, for the mailbox directory. The local store
    /// answers for Direct and mirrored accounts. A Sync Node authority's mail isn't in the
    /// store, and the Node serves no folder list or counts, so its account lists its stored
    /// mailboxes plus the paths in the latest snapshot page, counted from that page (the
    /// same messages its inbox and sidebar count).
    func mailboxDirectorySections() async -> [MailboxAccountSection] {
        MailboxDirectoryModel.hidingSnoozeFolders(in: await unhiddenMailboxDirectorySections(), for: snoozeFolderAccounts())
    }

    /// The Sync Node accounts whose `Plainpost/Snoozed` folder the Snoozed mailbox replaces:
    /// Node-backed, with snooze not definitely hidden by the session's gate. Never a Direct one,
    /// and none while the session has no Snoozed mailbox to show that mail in.
    func snoozeFolderAccounts() -> Set<AccountID> {
        guard let session = snoozeSession, session.snoozedMail != nil else { return [] }
        let gate = session.syncNodeFeatures
        return Set(nodeMailSources().map(\.accountID).filter { !gate.isDefinitelyHidden(.snooze, for: $0) })
    }

    /// The app icon's number (the Mac's Dock badge, `PlainpostDockBadge`): unread inbox conversations, as the
    /// Mailboxes list and the Inbox's All tab count them. Nil when the directory can't be read.
    public func inboxBadgeCount() async -> Int? {
        guard let sections = try? await inboxProjectionRepository.mailboxDirectory() else { return nil }
        return MailboxDirectoryModel.inboxUnreadCount(in: sections)
    }

    private func unhiddenMailboxDirectorySections() async -> [MailboxAccountSection] {
        if let mailAuthority {
            guard let accountID = mailAuthority.accountID,
                  configuration.selectedAccountID == nil || configuration.selectedAccountID == accountID,
                  let account = store.accounts.first(where: { $0.id == accountID }) else { return [] }
            // Counts come from the newest snapshot page (up to 200 messages), so a large Node mailbox undercounts.
            let statuses = nodeReportedAccountStatuses()
            return MailboxDirectoryModel.sections(
                accounts: [account],
                mailboxes: (try? store.mailboxes(
                    limit: MailboxDirectoryModel.mailboxLimit,
                    accountID: accountID
                )) ?? [],
                unreadCounts: [accountID: MailboxDirectoryModel.unreadCounts(messages: nodeSnapshotMessages)]
            ).map { section in
                var section = section
                section.status = statuses[section.id] ?? .ok
                return section
            }
        }
        guard let sections = try? await inboxProjectionRepository.mailboxDirectory() else { return [] }
        let statuses = await accountSyncStatuses()
        return sections.map { section in
            var section = section
            section.status = statuses[section.id] ?? .ok
            return section
        }
    }

    /// Each account that isn't syncing, and why: a sign-in to renew, an unreachable Sync
    /// Node, or a failed last sync. One account's problem never marks another.
    func accountSyncStatuses() async -> [AccountID: AccountSyncStatus] {
        var statuses: [AccountID: AccountSyncStatus] = [:]
        // Only accounts this device still syncs itself: one its Sync Node took back after a
        // fallback keeps its last failure here, but the Node's word on it is the current one.
        let directSync = DeviceMailScope.current(in: store).directSyncAccountIDs
        // The core's sync health decides (docs/plans/2026-11-20-sync-priority-and-health.md): a
        // failure it is still retrying quietly isn't one, and a core retry that succeeds clears it.
        // For an account it keeps no health for (a pass that failed before the core ran it, as when
        // mail can't start), or without a health read, the host's own record of its last passes stands in.
        let healths = Dictionary(((try? store.accountSyncHealth()) ?? []).map { ($0.accountID, $0.state) },
                                 uniquingKeysWith: { first, _ in first })
        for accountID in directSync {
            let failing = healths[accountID].map { $0 == .failing } ?? directSyncFailures.contains(accountID)
            if failing { statuses[accountID] = .failed }
        }
        if let mirror = deviceNodeMirror,
           ((try? store.mailSources()) ?? []).contains(where: { $0.kind == .nodeBacked }) {
            for (accountID, state) in await mirror.accountStates() {
                switch state {
                case .ready: break
                case .unreachable: statuses[accountID] = .syncNodeUnreachable
                case .noLongerOnSyncNode: statuses[accountID] = .noLongerOnSyncNode
                // The Node holds it and can't serve it: the account gets no new mail (issue #68).
                case .unavailableOnSyncNode: statuses[accountID] = .syncNodeProblem
                }
            }
        }
        // What the Node says of an account it can reach; an unreachable Node's last word may be stale.
        for (accountID, status) in nodeReportedAccountStatuses() where statuses[accountID] == nil {
            statuses[accountID] = status
        }
        for accountID in (try? store.reauthorizationRequiredAccountIDs()) ?? [] {
            statuses[accountID] = .needsSignIn
        }
        return statuses
    }

    /// Each Sync Node account the Node reports a problem for (a sign-in it can't make), from
    /// the account list the Sync Node page shows. Starts a read when the last one is old; its
    /// rows changing reload the directory (`syncNodeAccountsModel`).
    private func nodeReportedAccountStatuses() -> [AccountID: AccountSyncStatus] {
        let sources = nodeMailSources()
        guard !sources.isEmpty else { return [:] }
        let model = syncNodeAccountsModel
        Task { await model.refresh(ifOlderThan: Self.nodeAccountHealthMaxAge) }
        return AccountSyncStatus.syncNodeStatuses(rows: model.rows ?? [], sources: sources)
    }

    /// Records which accounts' last sync failed; a section's status line follows.
    private func recordDirectSync(failed: Set<AccountID>, synced: Set<AccountID>) {
        let updated = directSyncFailures.subtracting(synced).union(failed)
        guard updated != directSyncFailures else { return }
        directSyncFailures = updated
        // The directory reloads on the change, so the section's status line follows.
        MailStoreChangeSignal.post(scope: .mailbox)
    }

    /// One page of an account folder's rows for a folder list, one per message (#97), the Inbox's one per
    /// conversation (#120, `MailRowsPage.groupsConversations`): `limit` rows
    /// after `cursor` (nil: the first page). A Sync Node account's come from the latest snapshot
    /// page, the only Node mail held locally, paged by offset, so a Node folder never shows more
    /// than that page holds (a known limit: the Node has no folder query yet).
    /// `unreadOnly`: the iPhone shows only the folder's unread rows, so the core pages it by its unread mail
    /// (`InboxProjectionSource`); a Sync Node snapshot's rows are whole as they are.
    func folderRows(
        accountID: AccountID, path: String, unreadOnly: Bool = false, after cursor: String?, limit: Int
    ) async throws -> MailRowsPage {
        if mailAuthority != nil {
            let messages = nodeSnapshotMessages
                .filter { !$0.isDeleted && $0.mailboxPath.caseInsensitiveCompare(path) == .orderedSame }
            // The Inbox lists conversations, as the core's read does (#120).
            let rows = MailRowsPage.groupsConversations(folder: path)
                ? MessageRowModel.threadedRows(from: messages)
                : messages.sorted { ($0.sentAt ?? .distantPast) > ($1.sentAt ?? .distantPast) }.map(MessageRowModel.init(message:))
            return MailRowsPage.offset(after: cursor, limit: limit) { Array(rows.prefix($0)) }
        }
        guard recordsReadGenerations else {
            return try await inboxProjectionRepository.folderRows(
                accountID: accountID, path: path, unreadOnly: unreadOnly, after: cursor, limit: limit
            )
        }
        // A folder list is its own read: its rows are acted on against the sources it was read at.
        let sources = await listReadSourcesAsync()
        let page = try await inboxProjectionRepository.folderRows(
            accountID: accountID, path: path, unreadOnly: unreadOnly, after: cursor, limit: limit
        )
        guard await listReadSourcesAsync() == sources else { return .empty }
        deviceDirectReadState.record(page.rows.map { (MessageID($0.id), $0.accountID ?? accountID) }, sources: sources)
        return page
    }

    /// `LoadOlderMail` (scroll past the window) on the store's writer core: the iPhone's in process, the Mac's
    /// service's over XPC. The next page of older mail of the list `query` names; `force` for a tap. Nil without a
    /// writer.
    func loadOlderMail(query: CoreAPIV1.MailboxQuery, force: Bool) async throws -> CoreAPIV1.LoadOlderMailResult? {
        try await store.loadOlderMail(query: query, force: force)
    }

    /// `loadOlderMail` for the Inbox or Sent the mailbox model shows, then the mailbox read again from page 1 with its
    /// window grown by a page (the load committed mail, so the window's cursor is stale). `loaded` is the core's
    /// answer (`LoadOlderMailResult.loaded`), nil when the call got none.
    func loadOlderInboxMail(
        _ older: ListOlderMail, force: Bool, selectedMessageID: String?
    ) async -> (model: InboxViewModel, answer: CoreAPIV1.LoadOlderMailResult?) {
        let answer = (try? await loadOlderMail(query: older.query, force: force)) ?? nil
        inboxProjectionNeedsReload = true
        return (await loadMoreInboxSelectionViewModelAsync(selectedMessageID: selectedMessageID), answer)
    }

    /// An account folder's first `limit` rows.
    func folderRows(accountID: AccountID, path: String, limit: Int) async throws -> [MessageRowModel] {
        try await MailRowsPage.first(window: limit) {
            try await self.folderRows(accountID: accountID, path: path, after: $0, limit: $1)
        }.rows
    }

    /// One page of the Starred mailbox's rows across the session's accounts, or of `accountID`'s:
    /// from the Sync Node's snapshot for a Node account (paged by offset), else from the store.
    func starredRows(accountID: AccountID? = nil, after cursor: String?, limit: Int) async throws -> MailRowsPage {
        try await crossFolderPage(
            accountID: accountID, after: cursor, limit: limit, fromSnapshot: { StarredMailbox.rows(from: $0, limit: $1) }
        ) {
            try await self.inboxProjectionRepository.starredRows(accountID: accountID, after: cursor, limit: limit)
        }
    }

    /// How many conversations Starred lists: the core's count for the store's accounts (never a page walk), the
    /// snapshot's rows for a Node account (in memory already).
    func starredCount(accountID: AccountID? = nil) async throws -> Int {
        if let mailAuthority {
            if let accountID, let owner = mailAuthority.accountID, owner != accountID { return 0 }
            return StarredMailbox.rows(from: nodeSnapshotMessages, limit: .max).count
        }
        return try await inboxProjectionRepository.starredCount(accountID: accountID)
    }

    /// Starred's first `limit` rows.
    func starredRows(accountID: AccountID? = nil, limit: Int) async throws -> [MessageRowModel] {
        try await MailRowsPage.first(window: limit) {
            try await self.starredRows(accountID: accountID, after: $0, limit: $1)
        }.rows
    }

    /// A page of the Done view's rows across the session's accounts, or of `accountID`'s, paged
    /// as `mutedRows` (#32): `limit` rows after `cursor` (nil: the first page). `unreadOnly` as `folderRows`.
    func doneRows(
        accountID: AccountID? = nil, unreadOnly: Bool = false, after cursor: String?, limit: Int
    ) async throws -> MailRowsPage {
        try await crossFolderPage(
            accountID: accountID, after: cursor, limit: limit, fromSnapshot: { DoneMailbox.rows(from: $0, limit: $1) }
        ) {
            try await self.inboxProjectionRepository.doneRows(
                accountID: accountID, unreadOnly: unreadOnly, after: cursor, limit: limit
            )
        }
    }

    /// The Muted view's rows: the conversations the thread mutes name, across the session's
    /// accounts or of `accountID`'s. A Node account's come from the Node's snapshot, matched by
    /// the same root Message-IDs.
    /// One page: `limit` rows after `cursor` (nil: the first page), with the next page's cursor.
    func mutedRows(accountID: AccountID? = nil, after cursor: String?, limit: Int) async throws -> MailRowsPage {
        let roots = try store.mutedThreadRoots()
        let fromSnapshot: ([MessageSummary], Int) -> [MessageRowModel] = { [mailAuthority] in
            guard let owner = mailAuthority?.accountID else { return [] }
            return MutedMailbox.rows(from: $0, roots: Set(roots[owner] ?? []), limit: $1)
        }
        return try await crossFolderPage(accountID: accountID, after: cursor, limit: limit, fromSnapshot: fromSnapshot) {
            try await self.inboxProjectionRepository.mutedRows(accountID: accountID, after: cursor, limit: limit)
        }
    }

    /// A page of a label's list across the session's accounts, or of `accountID`'s, paged as
    /// `mutedRows`. A Node account's mail comes from the Node's snapshot, which names labels by title.
    func labelRows(labelID: String, accountID: AccountID? = nil, after cursor: String?, limit: Int) async throws -> MailRowsPage {
        let title = (try? store.mailLabel(id: labelID))?.title
        return try await crossFolderPage(
            accountID: accountID, after: cursor, limit: limit,
            fromSnapshot: { LabelMailbox.rows(from: $0, title: title, limit: $1) }
        ) {
            try await self.inboxProjectionRepository.labelRows(labelID: labelID, accountID: accountID, after: cursor, limit: limit)
        }
    }

    /// `message` with the large body its open left unread, once it expands (client-runtime C3, P4). Nil for a Sync
    /// Node runtime (its snapshot carries whole messages) and for a read that failed: the message keeps waiting.
    func messageWithBody(_ message: ThreadMessageModel) async -> ThreadMessageModel? {
        guard mailAuthority == nil else { return nil }
        return try? await inboxProjectionRepository.messageWithBody(message)
    }

    /// The Contact pane's mail for `address` (`ContactActivity`), across the session's
    /// accounts or of `accountID`'s: from the Sync Node's snapshot for a Node account (matched
    /// off the main actor), else from the store, read as Starred's rows are (`crossFolderPage`).
    /// Mail the user wrote to them counts, from any of the session's account addresses.
    func contactActivity(address: String, accountID: AccountID? = nil) async throws -> ContactActivity {
        let ownAddresses = Set(store.accounts.map { $0.email.rawValue })
        if let mailAuthority {
            if let accountID, let owner = mailAuthority.accountID, owner != accountID { return .empty }
            let messages = nodeSnapshotMessages
            return await Task.detached(priority: .userInitiated) {
                ContactActivity.fromSnapshot(messages, address: address, ownAddresses: ownAddresses)
            }.value
        }
        let read = { [inboxProjectionRepository] in
            try await inboxProjectionRepository.contactActivity(address: address, ownAddresses: ownAddresses, accountID: accountID)
        }
        guard recordsReadGenerations else { return try await read() }
        let sources = await listReadSourcesAsync()
        let activity = try await read()
        guard await listReadSourcesAsync() == sources else { return .empty }
        deviceDirectReadState.record(
            activity.conversations.compactMap { row in row.accountID.map { (MessageID(row.id), $0) } }, sources: sources
        )
        return activity
    }

    /// A view that spans folders (Starred, Done, Muted, a label), one page: from the Sync Node's
    /// snapshot for a Node account (its rows paged by offset), else `read` from the store. A
    /// device-wide read is acted on against the sources it was read at.
    private func crossFolderPage(
        accountID: AccountID?, after cursor: String?, limit: Int,
        fromSnapshot: ([MessageSummary], Int) -> [MessageRowModel],
        read: () async throws -> MailRowsPage
    ) async throws -> MailRowsPage {
        if let mailAuthority {
            // The snapshot is the Node account's mail only.
            if let accountID, let owner = mailAuthority.accountID, owner != accountID { return .empty }
            let messages = nodeSnapshotMessages
            return MailRowsPage.offset(after: cursor, limit: limit) { fromSnapshot(messages, $0) }
        }
        guard recordsReadGenerations else { return try await read() }
        let sources = await listReadSourcesAsync()
        let page = try await read()
        guard await listReadSourcesAsync() == sources else { return .empty }
        deviceDirectReadState.record(page.rows.compactMap { row in row.accountID.map { (MessageID(row.id), $0) } }, sources: sources)
        return page
    }

    /// The people this session's accounts have mailed with, newest first, for recipient
    /// suggestions; no address the user sends from appears. The local store answers for
    /// Direct and mirrored accounts, across every account the session shows (one when an
    /// account is selected). A Sync Node authority's mail isn't in the store, so its account's
    /// come from the latest snapshot page, which carries senders, To and Cc.
    ///
    /// The groups of people the same mail went between come along, so the composer can tell
    /// whether a group of recipients has mailed together.
    func correspondentHistory() async -> CorrespondentHistory {
        let ownAddresses = Set(store.accounts.map { $0.email.rawValue })
        if let mailAuthority {
            guard let accountID = mailAuthority.accountID,
                  configuration.selectedAccountID == nil || configuration.selectedAccountID == accountID else {
                return .empty
            }
            return await nodeCorrespondentHistory(mailAuthority, ownAddresses: ownAddresses)
        }
        guard let history = try? await inboxProjectionRepository.correspondentHistory(
            ownAddresses: ownAddresses
        ) else { return .unknown }
        return history
    }

    /// `correspondentHistory`, for a composer window's recipient suggestions and checks.
    public func loadCorrespondentHistory() async -> CorrespondentHistory {
        await correspondentHistory()
    }

    /// How much of a Sync Node account's mail its history reads: the store reads an account's
    /// newest 2,000 messages (`SQLiteMailStore.correspondentHistory`), and so does this.
    static let nodeHistoryScanLimit = 2_000
    static let nodeHistoryPageSize = 200

    /// How long a Sync Node history read is used as it is, without asking the Node at all.
    var nodeHistoryFreshness: TimeInterval = 60
    /// How long incremental reads build on a full one before the next full read.
    var nodeHistoryFullReadInterval: TimeInterval = 15 * 60

    /// A Sync Node account's history. Its mail isn't in the store, and the inbox list holds one
    /// snapshot page (the newest ≤200 messages), too few to say a group has never mailed
    /// together. So the snapshot is paged, newest first, up to the same 2,000 messages the
    /// store reads, once; after that only what's newer than the newest message already read is
    /// paged in (a page or two), and a read under a minute old is used as it is. Not finding
    /// the old newest message within the scan (a gap) makes it a full read. A page that can't
    /// be read, or a read cancelled midway, leaves the groups unknown (no several-people
    /// banner), suggests from what was read, and isn't kept, so the next open reads again.
    private func nodeCorrespondentHistory(
        _ authority: any PlainpostMailAuthority, ownAddresses: Set<String>
    ) async -> CorrespondentHistory {
        let cache = nodeHistoryCache?.ownAddresses == ownAddresses ? nodeHistoryCache : nil
        if let cache, Date().timeIntervalSince(cache.readAt) < nodeHistoryFreshness {
            return cache.history
        }
        // Reading only what's newer never sees mail below the cached head change or go: a full
        // read now and then (and whenever a page's order doesn't hold) starts over.
        let incremental = cache.flatMap { Date().timeIntervalSince($0.fullReadAt) < nodeHistoryFullReadInterval ? $0 : nil }
        if let incremental {
            if let history = await nodeHistoryRead(authority, ownAddresses: ownAddresses, on: incremental) {
                return history
            }
        }
        return await nodeHistoryRead(authority, ownAddresses: ownAddresses, on: nil)
            ?? Self.unknownHistory(from: nodeSnapshotMessages, ownAddresses: ownAddresses)
    }

    /// One read of the Node's history, on top of `cache` (only what's newer) or in full.
    /// Nil when a page on top of `cache` came back out of order: the caller reads in full.
    private func nodeHistoryRead(
        _ authority: any PlainpostMailAuthority, ownAddresses: Set<String>, on cache: NodeHistoryCache?
    ) async -> CorrespondentHistory? {
        var fetched: [MessageSummary] = []
        var merged: [MessageSummary]?
        var cursor: MailSearchCursor?
        var revision: String?
        do {
            repeat {
                let page = try await authority.snapshots.snapshot(after: cursor, limit: Self.nodeHistoryPageSize)
                if revision == nil {
                    revision = page.revision
                    if let cache, cache.revision == page.revision {
                        nodeHistoryCache?.readAt = Date()
                        return cache.history
                    }
                }
                if cache != nil, !Self.isNewestFirst(page.messages) { return nil }
                if let cache, let head = cache.messages.first?.id,
                   let index = page.messages.firstIndex(where: { $0.id == head }) {
                    fetched += page.messages[..<index]
                    merged = Array((fetched + cache.messages).prefix(Self.nodeHistoryScanLimit))
                    break
                }
                fetched += page.messages
                cursor = page.nextCursor
            } while cursor != nil && fetched.count < Self.nodeHistoryScanLimit && !Task.isCancelled
        } catch {
            return Self.unknownHistory(from: fetched.isEmpty ? nodeSnapshotMessages : fetched, ownAddresses: ownAddresses)
        }
        guard !Task.isCancelled else {
            return Self.unknownHistory(from: fetched, ownAddresses: ownAddresses)
        }
        let messages = merged ?? fetched
        let history = CorrespondentHistory.recent(in: messages, ownAddresses: ownAddresses)
        if let revision {
            let now = Date()
            nodeHistoryCache = NodeHistoryCache(revision: revision, ownAddresses: ownAddresses, readAt: now,
                                                fullReadAt: merged == nil ? now : (cache?.fullReadAt ?? now),
                                                messages: messages.map(Self.historyOnly), history: history)
        }
        return history
    }

    /// Whether `messages` run newest first, as a snapshot page should.
    private static func isNewestFirst(_ messages: [MessageSummary]) -> Bool {
        zip(messages, messages.dropFirst()).allSatisfy { newer, older in
            guard let newer = newer.sentAt, let older = older.sentAt else { return true }
            return newer >= older
        }
    }

    private static func unknownHistory(from messages: [MessageSummary], ownAddresses: Set<String>) -> CorrespondentHistory {
        var partial = CorrespondentHistory.recent(in: messages, ownAddresses: ownAddresses)
        partial.knowsParticipantSets = false
        return partial
    }

    /// What history keeps of a message: who it was between and when, not its text.
    private static func historyOnly(_ message: MessageSummary) -> MessageSummary {
        MessageSummary(
            id: message.id, threadID: message.threadID, from: message.from, fromDisplayName: message.fromDisplayName,
            subject: "", preview: "", smartCategory: message.smartCategory, labels: [], isSeen: true,
            mailboxPath: message.mailboxPath, isDeleted: message.isDeleted, body: "", sentAt: message.sentAt,
            to: message.to, cc: message.cc
        )
    }

    /// The last Sync Node history read: the messages it was read from (newest first, text
    /// dropped) and the snapshot revision it was read at.
    struct NodeHistoryCache {
        let revision: String
        let ownAddresses: Set<String>
        var readAt: Date
        /// When the Node's history was last read in full (not just what was newer).
        let fullReadAt: Date
        let messages: [MessageSummary]
        let history: CorrespondentHistory
    }

    /// The account a message belongs to, for per-account choices such as Archive vs Delete.
    /// Lists ask per row, so this avoids the store: a runtime scoped to one account answers
    /// from a cache read once per account change, and the device-wide iPhone runtime from what
    /// its lists recorded when they read the row.
    func account(forMessageID messageID: String) -> Account? {
        if let scopedAccountID = mailAuthority?.accountID ?? configuration.selectedAccountID {
            return scopedAccountCache.account(scopedAccountID) { [store] in
                store.accounts.first { $0.id == scopedAccountID }
            }
        }
        if isDeviceWideDirect, let owner = deviceDirectReadState.owner(of: MessageID(messageID)),
           let account = deviceDirectReadState.account(owner) {
            return account
        }
        guard let accountID = store.accountID(forMessageID: MessageID(messageID)) else { return nil }
        return store.accounts.first { $0.id == accountID }
    }

    public func makeInboxViewModel(selectedMessageID: String?) -> InboxViewModel {
        // Public callers use this as a fresh database projection. The app's
        // selection path below is intentionally narrower and reuses the shell.
        invalidateInboxSnapshot()
        return makeInboxSelectionViewModel(selectedMessageID: selectedMessageID)
    }

    func makeInboxSelectionViewModel(selectedMessageID: String?) -> InboxViewModel {
        // Selection changes are much more frequent than mailbox mutations. Keep
        // the database-backed shell stable while the user moves between rows so
        // a click only resolves the selected conversation instead of querying,
        // grouping, and classifying the complete mailbox again on the main actor.
        let snapshot = currentInboxMailboxSnapshot()
        return Self.makeInboxSelectionViewModel(
            snapshot: snapshot,
            selectedMessageID: selectedMessageID,
            selectedAccountID: configuration.selectedAccountID
        )
    }

    /// `messageID`'s conversation alone, read without rebuilding the mailbox projection, so
    /// an opened message shows before the list refresh. Nil for a Sync Node runtime, whose
    /// thread arrives with its snapshot, and for a read the source changed under.
    func selectedThreadDetailAsync(messageID: String) async -> ThreadDetailModel? {
        guard mailAuthority == nil, !Task.isCancelled else { return nil }
        let signposter = OSSignposter(subsystem: "com.plainpost.performance", category: "runtime")
        let interval = signposter.beginInterval("SelectedThread", id: signposter.makeSignpostID())
        defer { signposter.endInterval("SelectedThread", interval) }
        let generation = metadataReadGeneration
        do {
            let authority = try await inboxProjectionRepository.readAuthority()
            guard acceptsReadAuthority(authority) else { return nil }
            let detail = try await inboxProjectionRepository.threadDetail(messageID: messageID)
            try await inboxProjectionRepository.verifyAuthority(authority)
            guard generation == metadataReadGeneration, !Task.isCancelled,
                  acceptsReadAuthority(authority) else { return nil }
            return detail
        } catch {
            return nil
        }
    }

    /// Points the Inbox reads at a split tab; another tab starts from its first page.
    func setInboxSplit(_ split: InboxSplitID?) {
        guard split != inboxSplit else { return }
        inboxSplit = split
    }

    /// The iPhone's Unread only, for the Inbox's and Sent's reads (`MailboxController.unreadOnly`).
    func setInboxUnreadOnly(_ unreadOnly: Bool) {
        guard unreadOnly != inboxUnreadOnly else { return }
        inboxUnreadOnly = unreadOnly
    }

    /// The accounts the split tabs count without an account scope: the same accounts the
    /// Inbox reads.
    func inboxSplitAccountFilter() -> MailboxAccountFilter {
        if isDeviceWideDirect, !store.accounts.isEmpty {
            return .accounts(DeviceMailScope.current(in: store).accountIDs)
        }
        return MailboxAccountFilter(configuration.selectedAccountID)
    }

    /// The runtime's own Node mail writes (seen intents, Node bulk jobs): the iPhone's core writer
    /// (its dependencies), the Mac app's channel to the service's core (`CoreNodeHostMailWriters`),
    /// else `RefusingNodeHostMailWriter`. Never the store's DEBUG-only Swift writer (R4-F4).
    private var nodeMirrorWriter: any NodeHostMailWriting {
        if let runtimeDependencies { return runtimeDependencies.nodeMailStoreWriter(store: store) }
        return store.coreNodeHostMailWriter ?? RefusingNodeHostMailWriter()
    }

    /// Get Me To Zero's sweep on Sync Node accounts goes to the Node as a `bulk_mail` job carrying
    /// its settings where the session's backend has no store-first route, and its rows stay
    /// hidden until the Node finished (a selection's Done, Trash or Move is a `PerformAction`,
    /// which the core sends to the Node as one bulk intent, #46). Like the split tabs, only where
    /// the lists read the store (no single Sync Node authority) and the runtime may write it: the
    /// iPhone and iPad, and the Mac, whose app shares the service's store and schedules through
    /// the service's Node session. The coordinator also settles jobs left from before.
    private func connectNodeBulkMail(in session: MailSession) {
        guard mailAuthority == nil, accountAccess == .readWrite else { return }
        let coordinator = nodeBulkMail ?? {
            let store = store
            let coordinator = NodeBulkMailCoordinator(
                // The Mac app hides through the service's writer core (P4-f2, `CoreNodeHostMailWriters`);
                // without a writer every hide refuses (R4-F4).
                store: store, writer: nodeMirrorWriter,
                scheduling: nodeBulkMailJobs,
                nodeAccounts: {
                    Set(((try? store.mailSources()) ?? []).filter { $0.kind == .nodeBacked && $0.mode != .fallback }.map(\.accountID))
                }
            )
            coordinator.didChange = { MailStoreChangeSignal.post(scope: .all) }
            coordinator.wakeMirror = { [weak self] in await self?.runtimeDependencies?.deviceNodeMail?.wakeMirror() }
            nodeBulkMail = coordinator
            #if os(iOS)
            NotificationCenter.default.publisher(for: UIApplication.didBecomeActiveNotification)
                .sink { [weak coordinator] _ in Task { @MainActor in coordinator?.appBecameActive(); await coordinator?.reconcile(); coordinator?.resume() } }
                .store(in: &nodeBulkMailSubscriptions)
            #elseif os(macOS)
            // The Mac's mirror runs in the service, which long-polls the Node: no wake is needed.
            NotificationCenter.default.publisher(for: NSApplication.didBecomeActiveNotification)
                .sink { [weak coordinator] _ in Task { @MainActor in coordinator?.appBecameActive(); await coordinator?.reconcile(); coordinator?.resume() } }
                .store(in: &nodeBulkMailSubscriptions)
            #endif
            coordinator.resume()
            return coordinator
        }()
        // The newest session reports what the Node couldn't move.
        coordinator.reportFailure = { [weak session] in session?.actions.reportFailure($0) }
        session.actions.performNodeBulk = { [coordinator] ids, shownIn, sweep, keys in
            await coordinator.take(messageIDs: ids, shownIn: shownIn, sweep: sweep, conversationKeys: keys)
        }
    }

    /// Split tabs read the store, so a Sync Node authority's runtime (whose mail is its
    /// snapshot) shows the Inbox whole. A split or override edit syncs to the Node at once.
    private func connectInboxSplits(in session: MailSession) {
        guard mailAuthority == nil else { return }
        session.inboxAccountFilter = { [weak self] in self?.inboxSplitAccountFilter() ?? .all }
        session.offersAccountScope = true
        session.loadInboxSplitRows = { [weak self] in
            try await self?.inboxSplitFolderRows(accountID: $0, split: $1, unreadOnly: $2, after: $3, limit: $4) ?? .empty
        }
        session.loadInboxSplitPreviewRows = { [weak self] split, account, unreadOnly, limit in
            guard let self else { return [] }
            if let account {
                return try await inboxSplitFolderRows(
                    accountID: account, split: split, unreadOnly: unreadOnly, after: nil, limit: limit
                ).rows
            }
            return try await inboxProjectionRepository.splitPreviewRows(split: split, unreadOnly: unreadOnly, limit: limit)
        }
        session.applyInboxSplit = { [weak self] in self?.setInboxSplit($0) }
        session.connectSplits(store: store) { [weak self] in
            self?.requestUserRecordSyncSoon()
        }
    }

    /// One page of an account's Inbox narrowed to a split tab, for the Mac list under an account
    /// scope: `limit` rows after `cursor` (nil: the first page). A Sync Node runtime has none.
    func inboxSplitFolderRows(
        accountID: AccountID, split: InboxSplitID, unreadOnly: Bool = false, after cursor: String?, limit: Int
    ) async throws -> MailRowsPage {
        guard mailAuthority == nil else { return .empty }
        return try await inboxProjectionRepository.inboxSplitRows(
            accountID: accountID, split: split, unreadOnly: unreadOnly, after: cursor, limit: limit
        )
    }

    func makeInboxSelectionViewModelAsync(selectedMessageID: String?) async -> InboxViewModel {
        await makeInboxSelectionViewModelAsync(selectedMessageID: selectedMessageID, loadingMore: false)
    }

    /// "Load more": the projection reads the page after the Inbox's loaded rows (their `MailboxRows` cursor), not the
    /// whole longer list again; a Sync Node authority's snapshot grows by a page.
    func loadMoreInboxSelectionViewModelAsync(selectedMessageID: String?) async -> InboxViewModel {
        await makeInboxSelectionViewModelAsync(selectedMessageID: selectedMessageID, loadingMore: true)
    }

    private func makeInboxSelectionViewModelAsync(
        selectedMessageID: String?,
        loadingMore: Bool
    ) async -> InboxViewModel {
        let signposter = OSSignposter(subsystem: "com.plainpost.performance", category: "runtime")
        let interval = signposter.beginInterval("InboxSelection", id: signposter.makeSignpostID())
        defer { signposter.endInterval("InboxSelection", interval) }
        guard !Task.isCancelled else { return staleDirectInboxViewModel() }
        inboxRequestGeneration &+= 1
        let requestGeneration = inboxRequestGeneration
        let generation = metadataReadGeneration
        if let mailAuthority {
            do {
                let authority = try await inboxProjectionRepository.readAuthority()
                guard acceptsReadAuthority(authority) else { return staleDirectInboxViewModel() }
                let page = try await mailAuthority.snapshots.snapshot(after: nil, limit: InboxProjectionRepository.pageSize)
                let selectedMessages: [MessageSummary]
                if let selectedMessageID {
                    selectedMessages = [try await mailAuthority.messages.message(id: MessageID(selectedMessageID))]
                } else {
                    selectedMessages = []
                }
                let account = try await inboxProjectionRepository.account(id: mailAuthority.accountID)
                try await inboxProjectionRepository.verifyAuthority(authority)
                guard generation == metadataReadGeneration, requestGeneration == inboxRequestGeneration,
                      !Task.isCancelled, acceptsReadAuthority(authority) else { return staleDirectInboxViewModel() }
                nodeMessagesByID = Dictionary(
                    (page.messages + selectedMessages).map { ($0.id.rawValue, $0) },
                    uniquingKeysWith: { _, latest in latest }
                )
                nodeSnapshotMessages = page.messages
                signposter.emitEvent("InboxProjectionReady", "rows=\(page.messages.count, privacy: .public)")
                return Self.makeNodeInboxViewModel(
                    messages: page.messages,
                    selectedMessages: selectedMessages,
                    revision: page.revision,
                    account: account,
                    hasAuthorityIdentity: mailAuthority.accountID != nil
                )
            } catch {
                return InboxViewModel.loading(requiresAccountSetup: false, setupSource: .syncNode)
                    .withMailboxLoadFailure("Mail could not be loaded from \(NodeWording.current.theName). Retry.")
            }
        }
        do {
            let forceReload = inboxProjectionNeedsReload
            inboxProjectionNeedsReload = false
            // The Mac's inbox read records the generations it read at, as the device-wide runtime's does through its
            // read authority (#79).
            let serviceSources = readsThroughService ? await listReadSourcesAsync() : nil
            let page = try await inboxProjectionRepository.mailboxPage(
                query: "",
                split: inboxSplit,
                unreadOnly: inboxUnreadOnly,
                forceReload: forceReload,
                loadingMore: loadingMore
            )
            inboxWindow = page.window
            let detail: ThreadDetailModel
            if let selectedMessageID {
                detail = try await inboxProjectionRepository.threadDetail(messageID: selectedMessageID)
            } else {
                detail = Self.emptyInboxThread
            }
            try await inboxProjectionRepository.verifyAuthority(page.authority)
            guard generation == metadataReadGeneration, requestGeneration == inboxRequestGeneration,
                  !Task.isCancelled, acceptsReadAuthority(page.authority) else { return staleDirectInboxViewModel() }
            if isDeviceWideDirect, let sources = page.authority.deviceDirect {
                deviceDirectReadState.record(
                    (page.rows + page.sentRows).map { (MessageID($0.id), $0.accountID) },
                    sources: sources, accounts: page.accounts
                )
            } else if let serviceSources, await listReadSourcesAsync() == serviceSources {
                deviceDirectReadState.value = serviceSources
                deviceDirectReadState.record(
                    (page.rows + page.sentRows).map { (MessageID($0.id), $0.accountID) },
                    sources: serviceSources, accounts: page.accounts
                )
            }
            signposter.emitEvent("InboxProjectionReady", "rows=\(page.rows.count, privacy: .public)")
            return Self.makeInboxViewModel(
                page: page, selectedThread: detail,
                selectedAccountID: configuration.selectedAccountID,
                waiting: page.waitingMessageIDs
            )
        } catch {
            inboxProjectionNeedsReload = true
            return InboxViewModel.loading(requiresAccountSetup: false, setupSource: .localAccount)
                .withMailboxLoadFailure("Mail could not be loaded from this device. Retry.")
        }
    }

    /// The "Waiting for Sync Node" projection: row message IDs with an
    /// `admitted` or `uncertain` Node intent in the shared store. The app
    /// only reads the service's journal; it never routes a change. A read
    /// error shows no badge (the next store signal retries).
    /// A deleted mail account's seen snooze failures go with it (also when only the local
    /// audit cleanup is still pending: the account itself is gone).
    nonisolated static func forgettingSnoozeFailures(
        after delete: @escaping @Sendable (AccountID) async throws -> Void,
        defaults: UserDefaults = .standard
    ) -> @Sendable (AccountID) async throws -> Void {
        // UserDefaults is thread-safe; the SDK doesn't mark it Sendable.
        nonisolated(unsafe) let defaults = defaults
        return { accountID in
            do {
                try await delete(accountID)
            } catch where AccountDeletionOutcome.isCleanupPending(error) {
                // The Mac's service error or the iPhone store's own: the account is gone either way.
                UserDefaultsSnoozeFailureSeenStore.forget(accountID, in: defaults)
                throw error
            }
            UserDefaultsSnoozeFailureSeenStore.forget(accountID, in: defaults)
        }
    }

    nonisolated static func waitingForNode(rows: [MessageRowModel], store: SQLiteMailStore) -> Set<String> {
        guard !rows.isEmpty,
              let waiting = try? store.mailIntentsWaitingForNode(messageIDs: rows.map { MessageID($0.id) })
        else { return [] }
        return Set(waiting.map(\.rawValue))
    }

    /// Folds the waiting set into the content revision, so a journal move
    /// that changes no message still refreshes the list.
    nonisolated static func waitingRevision(_ waiting: Set<String>) -> UInt64 {
        var hash: UInt64 = 0xcbf2_9ce4_8422_2325
        for byte in waiting.sorted().joined(separator: "\u{0}").utf8 {
            hash = (hash ^ UInt64(byte)) &* 0x0000_0100_0000_01b3
        }
        return waiting.isEmpty ? 0 : hash
    }

    nonisolated private static func makeInboxViewModel(
        page: InboxMailboxPage,
        selectedThread: ThreadDetailModel,
        selectedAccountID: AccountID?,
        waiting: Set<String> = []
    ) -> InboxViewModel {
        let account = projectedAccount(in: page.accounts, selectedAccountID: selectedAccountID)
        var model = InboxViewModel(
            chrome: .default,
            sidebarItems: page.sidebarItems,
            classicRows: waiting.isEmpty ? page.rows : page.rows.map { $0.withWaitingForNode(waiting.contains($0.id)) },
            sentRows: page.sentRows,
            selectedThread: selectedThread,
            aiIndexStatus: page.aiIndexStatus,
            requiresAccountSetup: page.accounts.isEmpty,
            accountIdentity: account.map {
                MailboxAccountIdentity(
                    displayName: $0.displayName.isEmpty ? $0.email.rawValue : $0.displayName,
                    email: $0.email.rawValue
                )
            },
            totalRowCount: page.totalRowCount,
            hasMoreRows: page.hasMoreRows,
            hasMoreSentRows: page.hasMoreSentRows,
            mailboxRevision: page.revision,
            contentRevision: page.revision &+ waitingRevision(waiting)
        )
        model.olderMail = page.olderMail
        model.sentOlderMail = page.sentOlderMail
        return model
    }

    nonisolated static func projectedAccount(
        in accounts: [Account], selectedAccountID: AccountID?
    ) -> Account? {
        guard let selectedAccountID else { return accounts.first }
        return accounts.first { $0.id == selectedAccountID }
    }

    private static func makeNodeInboxViewModel(
        messages: [MessageSummary],
        selectedMessages: [MessageSummary],
        revision: String,
        account: Account?,
        hasAuthorityIdentity: Bool
    ) -> InboxViewModel {
        let rows = MessageRowModel.threadedRows(from: messages)
        let indexStatus = AIIndexStatusModel(
            snapshot: AIIndexStatusSnapshot(
                state: .ready,
                indexedMessageCount: messages.count,
                providerID: "sync-node",
                modelID: "node-search",
                isStale: false,
                localOnly: false
            )
        )
        let detail = threadDetail(from: selectedMessages)
        let sidebar = SidebarItemModel.defaultItems(
            unreadCounts: SidebarUnreadCounts(messages: messages),
            pendingApprovalCount: 0,
            aiIndexWarningCount: nil
        )
        return InboxViewModel(
            chrome: .default,
            sidebarItems: sidebar,
            classicRows: rows,
            selectedThread: detail,
            aiIndexStatus: indexStatus,
            requiresAccountSetup: false,
            setupSource: .syncNode,
            accountIdentity: account.map {
                MailboxAccountIdentity(
                    displayName: $0.displayName.isEmpty ? $0.email.rawValue : $0.displayName,
                    email: $0.email.rawValue
                )
            },
            totalRowCount: rows.count,
            hasMoreRows: false,
            mailboxRevision: UInt64(revision) ?? 0
        )
    }

    /// Messages as the reader shows them: oldest first, with their participants. A Sync Node's
    /// selected conversation and the Ask Mail source reader both build a thread this way.
    static func threadDetail(from messages: [MessageSummary]) -> ThreadDetailModel {
        // A draft (filed in Drafts) is never one of the conversation's messages, as the core's
        // conversation leaves it out; a conversation of nothing else (the draft opened) shows it.
        let mail = messages.filter { MailboxDirectoryModel.role(path: $0.mailboxPath, specialUse: nil) != .drafts }
        let threadMessages = (mail.isEmpty ? messages : mail).sorted {
            let lhs = $0.sentAt ?? .distantPast
            let rhs = $1.sentAt ?? .distantPast
            return lhs == rhs ? $0.id.rawValue < $1.id.rawValue : lhs < rhs
        }
        let participants = Array(Set(
            threadMessages.flatMap { [$0.from.rawValue] + $0.to.map(\.rawValue) }
        )).sorted()
        return ThreadDetailModel(
            subject: threadMessages.first?.subject ?? "No conversation selected",
            participants: participants,
            summaryStatus: "Not summarized",
            actionItems: [],
            availableActions: threadMessages.isEmpty ? [] : ["Reply", "Reply all", "Forward", "Archive", "Delete"],
            messages: threadMessages.map { message in
                ThreadMessageModel(
                    id: message.id.rawValue,
                    sender: message.from.rawValue,
                    senderDisplayName: message.fromDisplayName,
                    replyTo: message.replyTo?.rawValue,
                    dateLabel: MailTimestampFormatter.readerLabel(for: message.sentAt),
                    sentAt: message.sentAt,
                    deferredBody: message.bodyHTML.map(EmailBodyInput.html) ?? .plainText(message.body),
                    fallbackText: message.body,
                    blockedRemoteImageURLs: message.bodyHTML.map(EmailBodyRenderer.remoteImageURLs(inHTML:)) ?? [],
                    translationSourceFingerprint: MailTranslationFingerprint.message(message),
                    sourceThreadID: message.threadID,
                    rfcMessageID: message.rfcMessageID,
                    inReplyTo: message.inReplyTo,
                    references: message.references,
                    attachments: message.attachments,
                    to: message.to.map(\.rawValue),
                    cc: message.cc.map(\.rawValue),
                    isUnread: !message.isSeen
                )
            },
            categoryLabel: ThreadDetailModel.categoryLabel(selected: nil, messages: threadMessages)
        )
    }

    nonisolated private static let emptyInboxThread = ThreadDetailModel(
        subject: "No conversation selected",
        participants: [],
        summaryStatus: "Not summarized",
        actionItems: [],
        availableActions: []
    )

    nonisolated private static func makeInboxSelectionViewModel(
        snapshot: InboxMailboxSnapshot,
        selectedMessageID: String?,
        selectedAccountID: AccountID?
    ) -> InboxViewModel {
        let account = projectedAccount(in: snapshot.accounts, selectedAccountID: selectedAccountID)
        let messages = snapshot.messages
        let selectedMessage = selectedMessageID.flatMap { selectedID in
            messages.first { $0.id.rawValue == selectedID }
        }
        let selectedThreadID = selectedMessage?.threadID
        let selectedThread = snapshot.threads.first { $0.id == selectedThreadID }
        let selectedThreadKey = selectedMessage.map { MessageRowModel.threadGroupingKey(for: $0) }
        let selectedThreadHeaders = selectedThreadKey.flatMap {
            snapshot.messagesByThreadKey[$0]
        } ?? []
        // The shown conversation's bodies, read by id in the headers' order (a message gone meanwhile keeps its header).
        let wholeByID = Dictionary(
            snapshot.readWhole(selectedThreadHeaders.map(\.id)).map { ($0.id, $0) }, uniquingKeysWith: { first, _ in first }
        )
        let selectedThreadMessages = selectedThreadHeaders.map { wholeByID[$0.id] ?? $0 }
        let threadParticipants = selectedThread?.participantEmails.map(\.rawValue) ?? []
        let senderParticipants = selectedThreadMessages.map(\.from.rawValue)
        let accountParticipants = [account?.email.rawValue].compactMap { $0 }
        let selectedParticipants = Array(
            Set(threadParticipants + senderParticipants + accountParticipants)
        ).sorted()
        return InboxViewModel(
            chrome: .default,
            sidebarItems: snapshot.sidebarItems,
            classicRows: snapshot.rows,
            sentRows: snapshot.sentRows,
            selectedThread: ThreadDetailModel(
                subject: selectedThreadMessages.first?.subject ?? selectedMessage?.subject ?? "No Thread",
                participants: selectedParticipants,
                summaryStatus: "Not summarized",
                actionItems: [],
                availableActions: selectedMessage == nil
                    ? []
                    : ["Reply", "Reply all", "Forward", "Archive", "Delete"],
                messages: selectedThreadMessages.map { message in
                    let bodyInput = message.bodyHTML.map(EmailBodyInput.html) ?? .plainText(message.body)
                    return ThreadMessageModel(
                        id: message.id.rawValue,
                        sender: message.from.rawValue,
                        senderDisplayName: message.fromDisplayName,
                        replyTo: message.replyTo?.rawValue,
                        dateLabel: MailTimestampFormatter.readerLabel(for: message.sentAt),
                        sentAt: message.sentAt,
                        deferredBody: bodyInput,
                        fallbackText: message.body,
                        blockedRemoteImageURLs: message.bodyHTML.map(EmailBodyRenderer.remoteImageURLs(inHTML:)) ?? [],
                        translationSourceFingerprint: MailTranslationFingerprint.message(message),
                        sourceThreadID: message.threadID,
                        rfcMessageID: message.rfcMessageID,
                        inReplyTo: message.inReplyTo,
                        references: message.references,
                        attachments: message.attachments,
                        to: message.to.map(\.rawValue),
                        cc: message.cc.map(\.rawValue)
                    )
                },
                categoryLabel: ThreadDetailModel.categoryLabel(selected: selectedMessage, messages: selectedThreadMessages)
            ),
            aiIndexStatus: snapshot.aiIndexStatus,
            requiresAccountSetup: snapshot.accounts.isEmpty,
            accountIdentity: account.map {
                MailboxAccountIdentity(
                    displayName: $0.displayName.isEmpty ? $0.email.rawValue : $0.displayName,
                    email: $0.email.rawValue
                )
            }
        )
    }

    func invalidateInboxSnapshot() {
        metadataReadGeneration &+= 1
        inboxRequestGeneration &+= 1
        inboxMailboxSnapshot = nil
        inboxProjectionNeedsReload = true
    }

    private func currentInboxMailboxSnapshot() -> InboxMailboxSnapshot {
        if let inboxMailboxSnapshot {
            return inboxMailboxSnapshot
        }

        let selectedAccountID = configuration.selectedAccountID
        // The device-wide runtime reads every Direct account, never a Sync Node one's rows.
        let deviceDirect = isDeviceWideDirect && !store.accounts.isEmpty
            ? DeviceMailScope.current(in: store).accountIDs : nil
        let covers: (AccountID?) -> Bool = { owner in
            guard let deviceDirect else { return selectedAccountID == nil || owner == selectedAccountID }
            return owner.map(deviceDirect.contains) ?? false
        }
        // Headers only: the rows show the preview, and the selected conversation's bodies are read by id when it is
        // shown (`readWhole`). Every body of the mailbox was one core reply over its bound on a large store.
        var inboxMessages = store.messagesWithoutBodies(inMailboxPath: "INBOX", accountID: selectedAccountID)
        var conversationMessages = ((try? store.messagesWithoutBodies(accountID: selectedAccountID)) ?? [])
            .filter { !$0.isDeleted }
        if deviceDirect != nil {
            inboxMessages = inboxMessages.filter { covers(store.accountID(forMessageID: $0.id)) }
            conversationMessages = conversationMessages.filter { covers(store.accountID(forMessageID: $0.id)) }
        }
        let threads = store.threads.filter { covers($0.accountID) }
        let accounts = store.accounts.filter { covers($0.id) }
        let threadedRows = MessageRowModel.threadedRows(from: inboxMessages)
        let waiting = Self.waitingForNode(rows: threadedRows, store: store)
        let rows = waiting.isEmpty ? threadedRows : threadedRows.map { $0.withWaitingForNode(waiting.contains($0.id)) }
        let sentMessages = (try? store.sentMailboxListMessages(
            accountID: selectedAccountID,
            limit: inboxWindow,
            query: ""
        )) ?? []
        let aiIndexStatus = AIIndexStatusModel(
            snapshot: AIIndexStatusSnapshot(
                state: .ready,
                indexedMessageCount: conversationMessages.count,
                providerID: "local-search",
                modelID: "built-in-local-embeddings",
                isStale: false,
                localOnly: true
            )
        )
        let snapshot = InboxMailboxSnapshot(
            readWhole: { [store] ids in (try? store.wholeMessages(ids: ids)) ?? [] },
            messages: conversationMessages,
            messagesByThreadKey: Dictionary(grouping: conversationMessages) {
                MessageRowModel.threadGroupingKey(for: $0)
            }.mapValues { messages in
                messages.sorted { ($0.sentAt ?? .distantPast) < ($1.sentAt ?? .distantPast) }
            },
            threads: threads,
            accounts: accounts,
            rows: rows,
            sentRows: sentMessages.map(MessageRowModel.init(message:)),
            sidebarItems: SidebarItemModel.defaultItems(
                unreadCounts: SidebarUnreadCounts(messages: inboxMessages),
                pendingApprovalCount: runtimeDependencies != nil && selectedAccountID == nil && deviceDirect == nil ? 0 :
                    ((try? store.approvalQueueRequests.filter { request in
                        guard request.status == .pending else { return false }
                        let draft = try store.draft(id: request.draftID)
                        return covers(draft.accountID)
                    }.count) ?? 0),
                aiIndexWarningCount: aiIndexStatus.needsAttention ? 1 : nil
            ),
            aiIndexStatus: aiIndexStatus
        )
        inboxMailboxSnapshot = snapshot
        return snapshot
    }

    /// The Google sign-in Connect Google Calendar opens (SPEC-H 8.1: the calendar's own, for the calendar scopes
    /// only), on both apps: the iPhone's native session, the Mac's browser loopback with the packaged Desktop client
    /// (the service's writer core redeems the code with the same client). Nil: this build can't ask Google.
    public func makeGoogleCalendarAuthorization()
        -> (@MainActor @Sendable (String, GoogleOAuthConsent) async throws -> GmailAuthorizationCode)?
    {
        if let runtimeDependencies { return runtimeDependencies.makeGoogleAuthorization() }
        return PlainpostGoogleSignIn.production()?.authorize
    }

    public func makeAccountSetupViewModel(
        onCompletedAdd: @escaping @MainActor @Sendable (AccountID) -> Void = { _ in }
    ) -> AccountSetupViewModel {
        let scopesDirectSettings = runtimeDependencies != nil || configuration.selectedAccountID != nil
        let selectedSettingsAccountID = configuration.selectedAccountID
        // The device-wide runtime's settings cover every Direct account on the device.
        let deviceWide = isDeviceWideDirect
        let requireSettingsAccount: @Sendable (AccountID) throws -> Void = { [store] accountID in
            guard scopesDirectSettings else { return }
            guard deviceWide || accountID == selectedSettingsAccountID else {
                throw PlainpostError.permissionDenied("The account does not match the selected Direct account.")
            }
            if deviceWide {
                try DeviceMailScope.requireCurrentOwner(accountID, expected: nil, in: store)
            } else {
                try store.requireDirectMailSource(accountID: accountID)
            }
        }
        let scopedAccounts: @Sendable () -> [Account] = { [store] in
            if deviceWide {
                let direct = DeviceMailScope.current(in: store).accountIDs
                return store.accounts.filter { direct.contains($0.id) }
            }
            return store.accounts.filter { !scopesDirectSettings || $0.id == selectedSettingsAccountID }
        }
        let accounts = scopedAccounts()
        let existingAccount = configuration.selectedAccountID.flatMap { selected in
            accounts.first { $0.id == selected }
        } ?? (runtimeDependencies == nil ? accounts.first : nil)
        let syncPreferences = existingAccount.flatMap {
            try? store.syncPreferences(accountID: $0.id)
        }
        let mailboxPreferences =
            existingAccount.flatMap { try? store.mailboxSyncPreferences(accountID: $0.id) } ?? []
        let mailboxStatuses =
            existingAccount.flatMap { try? store.mailboxSyncStatuses(accountID: $0.id) } ?? []
        let mailboxPaths =
            existingAccount.map { account in (try? store.mailboxPaths(accountID: account.id)) ?? []
            } ?? ["INBOX"]
        let setup: any AccountSetupHandling
        let credentialSaver: @Sendable (AccountID, String, String) async throws -> Void
        var googleSignIn: PlainpostGoogleSignIn?
        var microsoftSignIn: PlainpostMicrosoftSignIn?
        if mailAuthority != nil {
            // A Node-backed runtime is already account/session-authorized.
            // Do not construct the legacy IMAP/SMTP setup adapter or expose a
            // credential-saving path merely because its SQLite projection is
            // empty. Provider onboarding belongs to Node settings.
            setup = NodeAccountSetupUnavailable()
            credentialSaver = { _, _, _ in
                throw PlainpostError.permissionDenied("Node-backed mail does not accept local provider credentials.")
            }
        } else if let runtimeDependencies {
            // The first pass is the device engine's (`SyncNow`; the engine registers the account).
            let directSetup = runtimeDependencies.makeAccountSetupHandler(
                store: store, inboxSyncOrchestrator: inboxSyncer)
            setup = scopesDirectSettings
                ? SelectedDirectAccountSetupHandler(
                    base: directSetup, store: store, requireSelectedAccount: requireSettingsAccount
                )
                : directSetup
            credentialSaver = { [store] accountID, imapPassword, smtpPassword in
                try requireSettingsAccount(accountID)
                try await runtimeDependencies.saveAccountCredentials(
                    accountID: accountID, imapPassword: imapPassword, smtpPassword: smtpPassword, store: store)
            }
        } else {
            googleSignIn = PlainpostGoogleSignIn.production()
            microsoftSignIn = PlainpostMicrosoftSignIn.production()
            setup = PlainpostServiceAccountSetupAdapter(
                serviceClient: serviceClient, googleOAuthTokens: googleSignIn?.tokens)
            credentialSaver = plainpostServiceAccountCredentialSaver(
                serviceClient: serviceClient)
        }
        let deleteMailAccount: @Sendable (AccountID) async throws -> Void
        if let runtimeDependencies {
            deleteMailAccount = { [store] accountID in
                try requireSettingsAccount(accountID)
                try await runtimeDependencies.deleteLocalAccount(accountID: accountID, store: store)
            }
        } else {
            deleteMailAccount = plainpostServiceAccountDeleter(serviceClient: serviceClient)
        }
        let accountDeleter = Self.forgettingSnoozeFailures(after: deleteMailAccount)
        // The device-wide runtime's Sync Node accounts: whether the phone can keep each one
        // syncing while its Node is away.
        var syncNodeSignInProvider: (@Sendable (AccountID) async -> SyncNodeSignIn?)?
        if deviceWide, let runtimeDependencies {
            syncNodeSignInProvider = { [store] accountID in
                guard (try? requireSettingsAccount(accountID)) != nil,
                      let source = try? store.mailSource(accountID: accountID), source.kind == .nodeBacked,
                      store.accounts.contains(where: { $0.id == accountID }) else { return nil }
                if await runtimeDependencies.hasProviderSignIn(accountID: accountID, store: store) {
                    return SyncNodeSignIn.signedIn
                }
                // No backup Google sign-in on the phone: Gmail mail doesn't sign in with Google (SPEC-H §8.1).
                return SyncNodeSignIn.unavailable
            }
        }
        #if os(macOS)
        // The Mac's switched accounts: the service holds the sign-ins, so it says which are here.
        if runtimeDependencies == nil, let mac = macSyncNodeAccounts {
            syncNodeSignInProvider = { [weak mac, store] accountID in
                guard let source = try? store.mailSource(accountID: accountID), source.kind == .nodeBacked else { return nil }
                return await mac?.providerSignInIsHere(accountID) == true ? SyncNodeSignIn.signedIn : SyncNodeSignIn.unavailable
            }
        }
        #endif
        // A saved sync preference starts the sync it asks for (P4-f2): not on a Node-backed runtime.
        var preferenceSyncStarter: (@Sendable (AccountID, SyncPreferenceSync) async throws -> Void)?
        if mailAuthority == nil {
            preferenceSyncStarter = { [weak self] accountID, sync in
                try requireSettingsAccount(accountID)
                try await self?.startSync(sync, afterPreferenceChangeOf: accountID)
            }
        }
        let accountSetup = AccountSetupViewModel(
            setup: setup, displayName: existingAccount?.displayName ?? "",
            email: existingAccount?.email.rawValue ?? "", imapHost: existingAccount?.imapHost ?? "",
            imapPort: existingAccount.map { "\($0.imapPort)" } ?? "993",
            smtpHost: existingAccount?.smtpHost ?? "",
            smtpPort: existingAccount.map { "\($0.smtpPort)" } ?? "587",
            username: existingAccount?.username ?? existingAccount?.email.rawValue ?? "",
            status: existingAccount.map { .connected(accountID: $0.id.rawValue) } ?? .idle,
            lastConnectedEmail: existingAccount?.email.rawValue, account: existingAccount,
            accounts: accounts, accountsProvider: scopedAccounts,
            // The settings' edits are the core's `UpdateAccount` (CR-6): in process on the iPhone, through the
            // service's writer core on the Mac.
            accountSaver: { [store] account in
                try requireSettingsAccount(account.id)
                try await AccountSetupService.updateAccountSettings(account, store: store)
            },
            accountCredentialSaver: credentialSaver,
            accountDeleter: accountDeleter,
            syncPreferences: syncPreferences,
            syncPreferencesProvider: { [store] accountID in
                try requireSettingsAccount(accountID)
                return try store.syncPreferences(accountID: accountID)
            },
            syncPreferencesSaver: { [store] preferences in
                try requireSettingsAccount(preferences.accountID)
                try store.saveSyncPreferences(preferences)
            },
            mailboxPreferences: mailboxPreferences,
            availableMailboxPaths: mailboxPaths,
            mailboxPreferencesProvider: { [store] accountID in
                try requireSettingsAccount(accountID)
                return try store.mailboxSyncPreferences(accountID: accountID)
            },
            mailboxPathsProvider: { [store] accountID in
                try requireSettingsAccount(accountID)
                return try store.mailboxPaths(accountID: accountID)
            },
            mailboxPreferenceSaver: { [store] preference in
                try requireSettingsAccount(preference.accountID)
                try store.saveMailboxSyncPreference(preference)
            },
            preferenceSyncStarter: preferenceSyncStarter,
            mailboxSyncStatuses: mailboxStatuses,
            mailboxStatusProvider: { [store, existingAccount] in
                guard let account = existingAccount else { return [] }
                return try store.mailboxSyncStatuses(accountID: account.id)
            },
            accountMailboxStatusProvider: { [store] accountID in
                try requireSettingsAccount(accountID)
                return try store.mailboxSyncStatuses(accountID: accountID)
            },
            // The core's sync health (the one the mailbox rows and alerts read), not the host's
            // last pass, says whether the account's Status is a failure.
            accountSyncHealthProvider: { [store] accountID in
                (try? store.accountSyncHealth())?.first { $0.accountID == accountID }
            },
            googleAuthorization: googleSignIn?.authorize ?? runtimeDependencies?.makeGoogleAuthorization(),
            microsoftAuthorization: microsoftSignIn?.authorize ?? runtimeDependencies?.makeMicrosoftAuthorization(),
            accountAuthenticationProvider: { [store] accountID in
                try requireSettingsAccount(accountID)
                let authentication = try store.accountAuthentication(accountID: accountID)
                return AccountAuthenticationSummary(method: authentication.method, state: authentication.state)
            },
            syncNodeSignInProvider: syncNodeSignInProvider,
            onCompletedAdd: onCompletedAdd
        )
        // The last account gone: the sender photos kept for its notifications go too (both
        // apps; the iPhone's are in the App Group the notification extension reads).
        accountSetup.lastAccountRemoved = { NotificationAvatarCache.app().removeAll() }
        return accountSetup
    }

    public func makeApprovalQueueViewModel() -> ApprovalQueueViewModel {
        ApprovalQueueViewModel(
            queue: RuntimeApprovalQueueService(
                store: store,
                operationClient: mailOperationClient,
                selectedAccountID: configuration.selectedAccountID,
                requiresAccountScope: runtimeDependencies != nil || configuration.selectedAccountID != nil,
                isDeviceWideDirect: isDeviceWideDirect
            )
        )
    }

    public static let mailMonitorFallbackInterval: Duration = MailMonitorSchedule.periodicInterval

    /// The reader can retain a message identifier across account and source
    /// changes. Check ownership at the action boundary before flagging mail.
    /// Opens a message in the device-wide runtime: marks it read through its own account,
    /// while that account is still Direct at the generation the list was read with.
    /// Starts sending queued read-state and archive changes now. The core pushes them from its
    /// journal (P4-f1b); this resumes its device engine. iOS calls it whenever the app becomes active.
    public func resumeQueuedMailboxWriteBack() async {
        guard accountAccess == .readWrite else { return }
        deviceMailEngine?.lifecycle(.foreground)
    }

    /// Marks the opened message read, then the rest of its conversation: its list row stays
    /// unread while any message in it is. True when that changed any read state. Only the
    /// opened message's refusal fails the open.
    func openConversation(
        _ messageID: MessageID,
        opening open: (MessageID) async throws -> Bool
    ) async throws -> Bool {
        var changed = try await open(messageID)
        let unread = (try? await inboxProjectionRepository.unreadConversationMessageIDs(containing: messageID)) ?? []
        for id in unread where id != messageID {
            if (try? await open(id)) == true { changed = true }
        }
        return changed
    }

    /// Marks the opened message read; true when that changed its read state.
    ///
    /// The person's `mail.mark_read` on the writer core, as on the Mac (`markOpenedMessageRead`), fenced at the
    /// generation the list read the account at (#75): the core journals it and shows it read whatever the account's
    /// source, so a Sync Node read waiting on its Node (away, or no session for it on this device) is the journal's to
    /// retry, never a failure. Without a core (`intents` nil: in-process doubles) the handlers below act on it.
    @discardableResult
    func openOwnedDirectMessage(_ messageID: MessageID) async throws -> Bool {
        guard accountAccess == .readWrite, isDeviceWideDirect,
              let owner = store.accountID(forMessageID: messageID),
              let expected = deviceDirectReadState.generation(for: messageID, owner: owner) else {
            throw PlainpostError.permissionDenied("The message's account is not a Direct account on this device.")
        }
        let generation = try DeviceMailScope.requireCurrentOwner(owner, expected: expected, in: store)
        if let intents = runtimeDependencies?.makeInboxMailActionHandler(store: store).intents {
            guard try store.messageSummary(id: messageID)?.isSeen != true else { return false }
            let source = PersonActionSource(accountID: owner.rawValue, generation: generation)
            try await Self.markOpenedMessageRead(
                messageID, actions: PersonMailActions(actions: intents.mailActions, source: { _ in source })
            )
            return true
        }
        if DeviceMailScope.isNodeOwner(owner, in: store) {
            // Already read, as the mirror last saw it: nothing to send.
            guard try store.messageSummary(id: messageID)?.isSeen != true else { return false }
            let node = DeviceNodeInboxMailActionHandler(
                bridge: runtimeDependencies?.deviceNodeMail, store: store, writer: nodeMirrorWriter
            )
            _ = try await node.perform(.markRead, messageID: messageID)
            return true
        }
        _ = generation
        // The core writes the read state and pushes the flag (its seen job), P4-f1.
        guard let runtimeDependencies else { throw LocalOperationRuntime.mailRunsInCore }
        guard try store.messageSummary(id: messageID)?.isSeen != true else { return false }
        _ = try await runtimeDependencies.makeInboxMailActionHandler(store: store)
            .perform(.markRead, messageID: messageID)
        return true
    }

    /// Starts the device's Sync Node mail (mirror and pending changes) while the app is in
    /// the foreground. Without a Sync Node it does nothing.
    public func startDeviceNodeMail() async {
        guard isDeviceWideDirect, accountAccess == .readWrite else { return }
        if let nodeMail = runtimeDependencies?.deviceNodeMail { await attachNodeMirrorPostSyncWork(to: nodeMail) }
        await runtimeDependencies?.deviceNodeMail?.start()
        await refreshDeviceNodeFeatures()
        await requestUserRecordSync()
    }

    /// A new-mail push arrived: the running Sync Node mirror passes now instead of at its
    /// next tick. Without a running mirror it does nothing.
    public func wakeDeviceNodeMail() async {
        guard isDeviceWideDirect, accountAccess == .readWrite else { return }
        await runtimeDependencies?.deviceNodeMail?.wake()
    }

    /// Sync now for the device's Sync Node accounts: asks the mirror for a pass and waits (up to
    /// a minute) for one to end. Nil when no account here syncs through the Node; else whether
    /// the pass reached the Node.
    /// When this device's Sync Node mirror last finished a pass without a failure; nil before
    /// the first one, or where this runtime doesn't mirror the Node.
    public func syncNodeMirrorLastSucceededAt() async -> Date? {
        guard let mirror = deviceNodeMirror, !nodeModeAccountIDs().isEmpty else { return nil }
        return await mirror.mirrorPasses.lastSucceededAt
    }

    /// When this device last mirrored the Node `accountID` syncs through: the stored pass
    /// time (the Mac's service mirrors, the app reads it), or this runtime's own mirror when
    /// it is newer than the throttled stored one.
    public func syncNodeLastSyncedAt(accountID: AccountID) async -> Date? {
        let stored = try? store.nodeMirrorLastPassSucceededAt(accountID: accountID)
        guard let stored else { return nil }
        return [stored, await syncNodeMirrorLastSucceededAt()].compactMap { $0 }.max()
    }

    func syncDeviceNodeMailNow() async -> Bool? {
        guard let mirror = deviceNodeMirror, !nodeModeAccountIDs().isEmpty else { return nil }
        return await mirror.syncNow()
    }

    /// The accounts that sync through the Sync Node now (not in fallback).
    func nodeModeAccountIDs() -> Set<AccountID> {
        Set(((try? store.mailSources()) ?? []).filter { $0.kind == .nodeBacked && $0.mode == .node }.map(\.accountID))
    }

    /// The device's Sync Node mirror: the iPhone's in-app one (the device-wide runtime's), or
    /// the Mac's, which its service runs. Nil for a runtime of one account's mail.
    var deviceNodeMirror: (any DeviceNodeMirrorObserving)? {
        if let bridge = runtimeDependencies?.deviceNodeMail { return isDeviceWideDirect ? bridge : nil }
        return serviceNodeMirror
    }

    /// Mail the mirror brings in gets the same follow-up as a Direct sync's: Smart Inbox,
    /// search upkeep, write-back retries. An organization a suspended or earlier launch left
    /// queued has no runner until asked again, so it's asked once now.
    func attachNodeMirrorPostSyncWork(to mirror: any DeviceNodeMirrorObserving, organizesNow: Bool = true) async {
        await mirror.setAfterMirroring { [weak self] _ in await self?.didCompleteSync() }
        guard organizesNow else { return }
        backgroundWork.start { [weak self] in await self?.requestSmartInboxOrganization() }
    }

    /// Stops the device's Sync Node mail when the app leaves the foreground.
    public func stopDeviceNodeMail() async {
        await runtimeDependencies?.deviceNodeMail?.stop()
    }

    /// One foreground pass for every Direct account on the device, side by side: one
    /// account's failure, or its retries, never holds up the others.
    public func syncAllDirectMailNow() async -> [AccountID: Result<IMAPSyncResult, Error>] {
        guard isDeviceWideDirect else { return [:] }
        // Sync Node accounts catch up through the Node, alongside.
        let nodeMail = runtimeDependencies?.deviceNodeMail
        let nodeWake = Task { await nodeMail?.wake() }
        let scope = DeviceMailScope.current(in: store)
        let targets = scope.generations.filter { scope.directSyncAccountIDs.contains($0.key) }.compactMap { accountID, generation in
            store.accounts.first(where: { $0.id == accountID }).map { ($0, generation) }
        }
        let passes = targets.map { account, generation in
            (account.id, Task { @MainActor () -> Result<IMAPSyncResult, Error> in
                do { return .success(try await self.syncDirectMail(account: account, generation: generation)) }
                catch { return .failure(error) }
            })
        }
        let results = await withTaskCancellationHandler {
            var results: [AccountID: Result<IMAPSyncResult, Error>] = [:]
            for (accountID, pass) in passes { results[accountID] = await pass.value }
            return results
        } onCancel: {
            for (_, pass) in passes { pass.cancel() }
            nodeWake.cancel()
        }
        await nodeWake.value
        var failed: Set<AccountID> = []
        var synced: Set<AccountID> = []
        for (accountID, result) in results {
            switch result {
            case .success: synced.insert(accountID)
            case let .failure(error) where !(error is CancellationError): failed.insert(accountID)
            case .failure: break
            }
        }
        recordDirectSync(failed: failed, synced: synced)
        return results
    }

    private func syncDirectMail(account: Account, generation: Int64) async throws -> IMAPSyncResult {
        let accountID = account.id
        try store.requireDirectSyncSource(accountID: accountID)
        guard try store.mailSource(accountID: accountID).generation == generation else {
            throw NodeMailModeStoreError.generationConflict
        }
        let result = try await inboxSyncer.syncInbox(for: account, reason: .manual)
        try store.requireDirectSyncSource(accountID: accountID)
        guard try store.mailSource(accountID: accountID).generation == generation else {
            throw NodeMailModeStoreError.generationConflict
        }
        return result
    }

    /// Enables a persistent backfill for one of the device-wide runtime's accounts. A Sync
    /// Node account's mirror then keeps its whole history too.
    public func enableCompleteHistory(for accountID: AccountID) throws {
        guard isDeviceWideDirect else {
            throw PlainpostError.permissionDenied("A Direct mail account must be selected.")
        }
        if DeviceMailScope.isNodeOwner(accountID, in: store) {
            // The mirror, and a fallback's own sync, both follow the preference.
            var preferences = try store.syncPreferences(accountID: accountID)
            preferences.downloadCompleteHistory = true
            try store.saveSyncPreferences(preferences)
            return
        }
        try enableCompleteHistory(
            for: accountID, generation: DeviceMailScope.requireCurrentOwner(accountID, expected: nil, in: store)
        )
    }

    private func enableCompleteHistory(for accountID: AccountID, generation: Int64) throws {
        try store.requireDirectMailSource(accountID: accountID)
        guard try store.mailSource(accountID: accountID).generation == generation else {
            throw NodeMailModeStoreError.generationConflict
        }
        var preferences = try store.syncPreferences(accountID: accountID)
        preferences.downloadCompleteHistory = true
        try store.saveSyncPreferences(preferences)
    }

    /// A durable historical pass for one of the device-wide runtime's Direct accounts, distinct
    /// from the recent-mail sync, so a running one cannot swallow the user's request.
    public func syncDirectMailHistoryNow(for accountID: AccountID) async throws {
        guard isDeviceWideDirect else {
            throw PlainpostError.permissionDenied("A Direct mail account must be selected.")
        }
        let scope = DeviceMailScope.current(in: store)
        if scope.nodeAccountIDs.subtracting(scope.fallbackAccountIDs).contains(accountID) {
            guard let nodeMail = runtimeDependencies?.deviceNodeMail else {
                throw PlainpostError.validationFailed(DeviceNodeInboxMailActionHandler.unavailableMessage)
            }
            try await nodeMail.downloadCompleteHistory(for: accountID)
            return
        }
        try await syncDirectMailHistory(
            accountID: accountID,
            generation: DeviceMailScope.requireCurrentOwner(accountID, expected: nil, in: store)
        )
    }

    /// The sync a saved sync preference asks for (`SyncPreferenceSync`, P4-f2), for an account
    /// this device syncs with its provider itself: the iPhone's device engine (`SyncNow`,
    /// `HistoricalSync`), otherwise the operation client, which on the Mac is the service's
    /// foreground `.inboxSync` (recent or complete history). A Sync Node account's mirror follows
    /// the preference on its own.
    func startSync(_ sync: SyncPreferenceSync, afterPreferenceChangeOf accountID: AccountID) async throws {
        guard accountAccess == .readWrite, mailAuthority == nil,
              DeviceMailScope.current(in: store).directSyncAccountIDs.contains(accountID) else { return }
        if let deviceMailEngine {
            switch sync {
            case .syncNow: try await deviceMailEngine.syncNow(accountID: accountID, background: false)
            case .historicalSync: try await deviceMailEngine.historicalSync(accountID: accountID)
            }
            await syncCompletionHandler()
            return
        }
        let input = PlainpostInboxSyncInput(
            accountID: accountID, trigger: .manual, scope: sync == .historicalSync ? .completeHistory : .recent
        )
        _ = try await mailOperationClient.executeInboxSync(input)
        await syncCompletionHandler()
    }

    private func syncDirectMailHistory(accountID: AccountID, generation: Int64) async throws {
        try store.requireDirectSyncSource(accountID: accountID)
        guard try store.mailSource(accountID: accountID).generation == generation else {
            throw NodeMailModeStoreError.generationConflict
        }
        if let deviceMailEngine {
            try await deviceMailEngine.historicalSync(accountID: accountID)
            await syncCompletionHandler()
            return
        }
        let input = PlainpostInboxSyncInput(
            accountID: accountID, trigger: .manual, scope: .completeHistory,
            expectedDirectSourceGeneration: generation
        )
        _ = try await mailOperationClient.executeInboxSync(input)
        await syncCompletionHandler()
    }

    public func monitorMail(
        interval: Duration = PlainpostAppRuntime.mailMonitorFallbackInterval
    ) async throws {
        guard let serviceFailureMonitor else {
            try await runMailMonitor(interval: interval)
            return
        }
        // The Mac: its service mirrors the Sync Node, and mail it brings in gets the post-sync
        // work here, while this runtime monitors.
        if let serviceNodeMirror, accountAccess == .readWrite {
            await attachNodeMirrorPostSyncWork(to: serviceNodeMirror, organizesNow: !nodeModeAccountIDs().isEmpty)
        }
        let failure = await serviceFailureMonitor.nextFailure()
        await serviceNodeMirror?.setAfterMirroring(nil)
        if let error = failure {
            throw error
        }
    }

    /// The iPhone's background refresh: one incremental Inbox pass for every Direct account,
    /// then the new-mail alerts it found. True when every account synced. Cancelling it
    /// (the system's expiration) stops both; a pass already queued resumes next time.
    public func refreshDirectMailInBackground(
        alertWait: Duration = .seconds(5)
    ) async -> Bool {
        guard isDeviceWideDirect, accountAccess == .readWrite else { return false }
        if let deviceMailEngine {
            // A BGTask: every account's pass within the window (RunFor), then the alerts. The
            // window's end checkpoints the core, and waits for it, only if the app is still away
            // (R4 M1); the task completes after that.
            deviceMailEngine.beginBackgroundWindow()
            let synced: Bool
            do {
                try await deviceMailEngine.runFor(deadline: Self.backgroundRefreshWindow)
                synced = true
            } catch {
                synced = false
            }
            await syncCompletionHandler()
            await macNewMailDelivery?.deliverPending(maxWait: alertWait)
            await reconcileSyncFailureAlerts()
            await deviceMailEngine.endBackgroundWindow()
            return synced && !Task.isCancelled
        }
        guard let failures = await runDeviceWideDirectBackgroundPass() else { return false }
        await macNewMailDelivery?.deliverPending(maxWait: alertWait)
        await reconcileSyncFailureAlerts()
        return failures.isEmpty && !Task.isCancelled
    }

    /// A background refresh's sync-failure alerts, from the core's health, so a failure the user
    /// has to fix is announced (once) and a recovered one withdrawn while the app is away. A failed
    /// health read changes nothing.
    private func reconcileSyncFailureAlerts() async {
        guard let healths = try? store.accountSyncHealth() else { return }
        let titles = Dictionary(store.accounts.map { ($0.id, $0.email.rawValue) }, uniquingKeysWith: { first, _ in first })
        await SyncFailureAlerts.shared.reconcile(healths, titles: titles)
    }

    /// How long a BGTask's sync window runs (`RunFor`): iOS gives a refresh about 30 seconds,
    /// and the alerts and the badge need the rest.
    static let backgroundRefreshWindow: Duration = .seconds(20)

    /// The Direct accounts this device syncs with their providers itself.
    public var deviceDirectAccounts: [Account] {
        guard isDeviceWideDirect else { return [] }
        let scope = DeviceMailScope.current(in: store)
        return store.accounts.filter { scope.directSyncAccountIDs.contains($0.id) }
    }

    /// Starts new-mail alerts while the app is in the foreground; the iPhone stops them
    /// when it leaves.
    public func startNewMailAlerts() async {
        // The Mac follows its service's change log first: a launch catches up from where the app left it.
        macCoreChangeFollower?.start()
        await macNewMailDelivery?.start()
    }

    public func stopNewMailAlerts() async {
        await macNewMailDelivery?.stop()
    }

    /// Every Direct account side by side, as a real-time pass: one account's failure or
    /// retries never hold up the others; the pass reports it by account and goes on.
    /// Nil when cancelled.
    private func runDeviceWideDirectBackgroundPass() async -> [DirectSyncFailure]? {
        // The periodic pass's accounts: the one rule both apps follow (`MailMonitorSchedule`).
        let accounts = MailMonitorSchedule.periodicPassAccountIDs(
            DeviceMailScope.current(in: store).directSyncAccountIDs, preferences: store
        ).compactMap { accountID in store.accounts.first(where: { $0.id == accountID }) }
        let passes = accounts.map { account in
            Task { @MainActor () -> DirectSyncFailure? in
                do {
                    try self.store.requireDirectSyncSource(accountID: account.id)
                    _ = try await self.inboxSyncer.syncInbox(for: account, reason: .background)
                    return nil
                } catch {
                    return error is CancellationError
                        ? nil : DirectSyncFailure(accountID: account.id, underlying: error)
                }
            }
        }
        let failures = await withTaskCancellationHandler {
            var failures: [DirectSyncFailure] = []
            for pass in passes { if let failure = await pass.value { failures.append(failure) } }
            return failures
        } onCancel: {
            for pass in passes { pass.cancel() }
        }
        guard !Task.isCancelled else { return nil }
        let failed = Set(failures.map(\.accountID))
        recordDirectSync(failed: failed, synced: Set(accounts.map(\.id)).subtracting(failed))
        return failures
    }

    private func runMailMonitor(interval: Duration) async throws {
        if runtimeDependencies != nil {
            // The apps build a runtime with dependencies only device-wide (the iPhone's
            // `makeLocalRuntime`, R4 m5): a selected-account one has no monitor (its Swift inbox
            // sync is gone; mail runs in the core).
            guard isDeviceWideDirect else {
                throw PlainpostError.permissionDenied("A Direct mail account must be selected for background sync.")
            }
            // Foreground entry requests one explicit pass. The periodic
            // monitor begins after that pass so it does not duplicate it.
            do { try await Task.sleep(for: interval) } catch { return }
        }
        while !Task.isCancelled {
            if isDeviceWideDirect {
                // This periodic pass is each Direct account's fallback sync, Instant updates on
                // or off (`MailMonitorSchedule`, as the Mac service's monitor).
                guard let failures = await runDeviceWideDirectBackgroundPass() else { return }
                directSyncFailureHandler?(failures.min(by: { $0.accountID.rawValue < $1.accountID.rawValue }))
                do { try await Task.sleep(for: interval) } catch { return }
                continue
            }
            let periodic = MailMonitorSchedule.periodicPassAccountIDs(store.directSyncAccounts.map(\.id), preferences: store)
            for account in store.directSyncAccounts where periodic.contains(account.id) {
                guard !Task.isCancelled else { return }
                _ = try? await inboxSyncer.syncInbox(for: account, reason: .background)
            }
            do {
                try await Task.sleep(for: interval)
            } catch {
                return
            }
        }
    }

    public func makeComposerViewModel(sourceMessageID: String? = nil) -> ComposerViewModel {
        if isDeviceWideDirect { return makeDeviceWideComposerViewModel(sourceMessageID: sourceMessageID) }
        if runtimeDependencies == nil, mailAuthority == nil, configuration.selectedAccountID == nil {
            return makeMacComposerViewModel(sourceMessageID: sourceMessageID)
        }
        let sourceAccountID = sourceMessageID.flatMap { store.accountID(forMessageID: MessageID($0)) }
        let account: Account?
        if runtimeDependencies != nil {
            account = configuration.selectedAccountID.flatMap { selected in
                store.accounts.first { $0.id == selected }
            }
        } else {
            account = sourceAccountID.flatMap { accountID in
                store.accounts.first { $0.id == accountID }
            } ?? store.accounts.first
        }
        let authorityAccount = mailAuthority?.accountID.flatMap { accountID in
            store.accounts.first { $0.id == accountID }
        }
        let composerAccount = authorityAccount ?? account
        let authoritySender = mailAuthority?.senderAddress
        let localComposer: any ComposerHandling
        if mailAuthority != nil {
            // Node accounts never fall back to the local/provider composer.
            // The Node handler below resolves the current sender at submit
            // time, after a retained authority may have refreshed its status.
            localComposer = UnavailableComposerDraftHandler()
        } else if let from = composerAccount?.email ?? authoritySender {
            let actor = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)
            localComposer = ComposerDraftService(
                store: store,
                accountID: composerAccount?.id ?? AccountID("acc_local"),
                from: from, actor: actor
            )
        } else {
            localComposer = UnavailableComposerDraftHandler()
        }
        let nodeComposer = mailAuthority.map { authority in
            NodeAuthorityComposerDraftHandler(
                accountID: composerAccount?.id ?? authority.accountID ?? AccountID("acc_local"),
                actor: Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser),
                mutations: authority.mutations,
                senderProvider: { authority.senderAddress }
            )
        }
        let composer = ComposerViewModel(
            composer: localComposer,
            asyncComposer: nodeComposer,
            sendScheduler: undoSendCoordinator
        )
        composer.templates = mailTemplates
        // The iPad has no signature row, so its mail goes without one rather than with an unseen one.
        if hasComposeParity { composer.signatures = signatures }
        let senderDisplayName = composerAccount?.displayName
        composer.fixedSenderDisplayName = { senderDisplayName }
        let senderAddress = composerAccount?.email ?? authoritySender
        composer.fixedSenderAddress = { [mailAuthority] in (senderAddress ?? mailAuthority?.senderAddress)?.rawValue }
        return composer
    }

    /// The device-wide runtime's composer: it sends through one Direct account at a time,
    /// chosen per draft. A new message defaults to the account the user is in
    /// (`composeContextAccountID`), else the last account sent from; a reply or forward to the
    /// account its original was sent to.
    private func makeDeviceWideComposerViewModel(sourceMessageID: String?) -> ComposerViewModel {
        let actor = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)
        let accounts: () -> [Account] = { [store] in
            let direct = DeviceMailScope.current(in: store).accountIDs
            return store.accounts.filter { direct.contains($0.id) }
        }
        let fromAccounts = ComposerFromAccounts(
            accounts: accounts,
            defaultAccountID: { [weak self] in
                ComposerFromAccountPreference().defaultAccount(among: accounts(), scopedTo: self?.composeContextAccountID)?.id
            },
            owner: { [store] in store.accountID(forMessageID: $0) },
            makeComposer: { [store] account in
                Self.deviceWideDraftHandler(store: store, account: account, actor: actor)
            }
        )
        let composer = ComposerViewModel(
            composer: UnavailableComposerDraftHandler(),
            sendScheduler: undoSendCoordinator,
            fromAccounts: fromAccounts
        )
        composer.templates = mailTemplates
        // The iPad has no signature row, so its mail goes without one rather than with an unseen one.
        if hasComposeParity { composer.signatures = signatures }
        configureScheduling(composer)
        composer.draftRevisionReader = { [store] in store.draftRevision(id: DraftID($0)) }
        if let sourceMessageID, let context = makeComposerReplyContext(sourceMessageID: sourceMessageID) {
            composer.prepareReply(context: context)
        }
        return composer
    }

    /// One account's drafts in the device-wide runtime. Each save checks the account's current
    /// source; one that's gone or has moved between Direct and Sync Node refuses the save
    /// instead of misfiling it.
    private static func deviceWideDraftHandler(
        store: SQLiteMailStore, account: Account, actor: Actor
    ) -> any ComposerDraftSessionHandling {
        if DeviceMailScope.isNodeOwner(account.id, in: store) {
            // A Sync Node account's draft stays on the device until it is sent; the
            // send carries it to the Node.
            return AccountComposerDraftHandler(
                store: store, accountID: account.id, from: account.email, actor: actor,
                requireCurrentSource: {
                    guard DeviceMailScope.isNodeOwner(account.id, in: store) else {
                        throw NodeMailModeStoreError.generationConflict
                    }
                }
            )
        }
        return SelectedDirectComposerDraftHandler(
            store: store, accountID: account.id,
            currentGeneration: { try DeviceMailScope.requireCurrentDirectOwner(account.id, expected: nil, in: store) },
            from: account.email, actor: actor
        )
    }

    /// Unsubscribe's email: saved as a draft of `accountID`, from its own address, and sent at
    /// once (no Undo window) through the account's normal send path, a Sync Node account's
    /// through its Node. Only the runtimes whose composer sends from any account (the Mac's
    /// and the device-wide one) send it; the others refuse. A send that failed or was refused
    /// takes its draft away again; one whose delivery is uncertain counts as sent.
    func sendUnsubscribeEmail(_ email: UnsubscribeEmail, accountID: AccountID) async throws -> UnsubscribeEmailOutcome {
        guard accountAccess == .readWrite, let account = store.accounts.first(where: { $0.id == accountID }) else {
            throw PlainpostError.validationFailed("This account can't send the unsubscribe email.")
        }
        let actor = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)
        let handler: any ComposerDraftSessionHandling
        if isDeviceWideDirect {
            handler = Self.deviceWideDraftHandler(store: store, account: account, actor: actor)
        } else if runtimeDependencies == nil, mailAuthority == nil, configuration.selectedAccountID == nil {
            handler = AccountComposerDraftHandler(store: store, accountID: account.id, from: account.email, actor: actor)
        } else {
            throw PlainpostError.validationFailed("This account can't send the unsubscribe email.")
        }
        let draft = try handler.saveDraft(input: ComposerDraftInput(
            to: email.to, cc: "", bcc: "", subject: email.subject, bodyPlain: email.body
        ))
        do {
            let result = try await undoSendCoordinator.sendNow(draft)
            // Handed to a Sync Node that hasn't confirmed it yet: on its way, not yet sent.
            return result.isQueuedForSyncNode ? .uncertain : .sent
        } catch DirectSendIntentError.alreadySubmitted(.uncertain), DirectSendIntentError.alreadySubmitted(.submitting) {
            return .uncertain
        } catch {
            try? handler.discardDraft(draftID: draft.id.rawValue)
            throw error
        }
    }

    /// The sender's Inbox messages across the session's accounts, for Unsubscribe's "Also mark
    /// their existing mail Done": a Sync Node runtime's from its snapshot, every other's from
    /// the store (a device-wide runtime's Sync Node accounts' mirrored mail too).
    func unsubscribeInboxMessageIDs(from address: String) -> [String] {
        let sender = EmailAddress.normalized(address)
        guard accountAccess == .readWrite, !sender.isEmpty else { return [] }
        if mailAuthority != nil {
            return nodeSnapshotMessages
                .filter { !$0.isDeleted && $0.mailboxPath.caseInsensitiveCompare("INBOX") == .orderedSame
                    && EmailAddress.normalized($0.from.rawValue) == sender }
                .map(\.id.rawValue)
        }
        if isDeviceWideDirect {
            let sources = DeviceMailScope.current(in: store)
            let found = (try? store.inboxMessages(fromAddress: sender, accountIDs: sources.accountIDs)) ?? []
            // Actions on them check the generation they were read at, as for a listed row.
            deviceDirectReadState.record(found.map { ($0.messageID, Optional($0.accountID)) }, sources: sources)
            return found.map(\.messageID.rawValue)
        }
        let accounts = configuration.selectedAccountID.map { Set([$0]) } ?? Set(store.accounts.map(\.id))
        let sources = readsThroughService ? listReadSources() : nil
        let found = (try? store.inboxMessages(fromAddress: sender, accountIDs: accounts)) ?? []
        if let sources {
            deviceDirectReadState.record(found.map { ($0.messageID, Optional($0.accountID)) }, sources: sources)
        }
        return found.map(\.messageID.rawValue)
    }

    /// The Mac composer: every account can send (the service delivers each draft through its
    /// own account, Direct or Sync Node). A new message defaults to the account the user is in
    /// (`composeContextAccountID`), else the last account sent from; a reply or forward to the
    /// account its original was sent to.
    private func makeMacComposerViewModel(sourceMessageID: String?) -> ComposerViewModel {
        let actor = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)
        let accounts: () -> [Account] = { [store] in store.accounts }
        let composer = ComposerViewModel(
            composer: UnavailableComposerDraftHandler(),
            sendScheduler: undoSendCoordinator,
            fromAccounts: ComposerFromAccounts(
                accounts: accounts,
                defaultAccountID: { [weak self] in
                    ComposerFromAccountPreference().defaultAccount(among: accounts(), scopedTo: self?.composeContextAccountID)?.id
                },
                owner: { [store] in store.accountID(forMessageID: $0) },
                makeComposer: { [store] account in
                    AccountComposerDraftHandler(store: store, accountID: account.id, from: account.email, actor: actor)
                }
            )
        )
        composer.templates = mailTemplates
        // The iPad has no signature row, so its mail goes without one rather than with an unseen one.
        if hasComposeParity { composer.signatures = signatures }
        configureScheduling(composer)
        composer.draftRevisionReader = { [store] in store.draftRevision(id: DraftID($0)) }
        if let sourceMessageID, let context = makeComposerReplyContext(sourceMessageID: sourceMessageID) {
            composer.prepareReply(context: context)
        }
        return composer
    }

    /// The message a reply/reply-all window request answers, subject to the same
    /// Node-authority and stale-generation guards as every other selected-message read.
    private func resolveReplySourceMessage(sourceMessageID: String) -> MessageSummary? {
        composerSourceReader(for: sourceMessageID).message(sourceMessageID)
    }

    /// What reading a reply's source needs, as a value that can read off the main actor: the
    /// Node's copy of the message (read on the main actor, from memory) or the store and the
    /// guards a Direct read goes through.
    private func composerSourceReader(for sourceMessageID: String) -> ComposerSourceReader {
        ComposerSourceReader(
            store: store,
            nodeMessage: mailAuthority != nil ? .some(nodeMessagesByID[sourceMessageID]) : nil,
            isDeviceWideDirect: isDeviceWideDirect,
            selectedAccountID: configuration.selectedAccountID,
            isNode: mailAuthority != nil
        )
    }

    /// A message's stored summary for the message menu and Details, under the same Node-authority
    /// and generation guards as a reply's source.
    func messageMenuSummary(id: String) -> MessageSummary? {
        resolveReplySourceMessage(sourceMessageID: id)
    }

    /// Starts reading the other messages `reach` names of each message's conversation, for a
    /// removal, off the main thread. A Sync Node runtime has only the messages it has read, so
    /// they are those.
    func readConversationSiblings(of ids: [String], reach: MailConversationReach) -> Task<[String: [MailSibling]], Never> {
        if mailAuthority != nil {
            let ownAddresses = reach.leavesOutOwnMail ? Set(store.accounts.map { $0.email.rawValue }) : []
            let found = Self.nodeConversationSiblings(of: ids, reach: reach, ownAddresses: ownAddresses, in: nodeSnapshotMessages)
            return Task { found }
        }
        let recordsGenerations = recordsReadGenerations
        let deviceWideDirect = isDeviceWideDirect
        let read = Task.detached(priority: .userInitiated) { [store, inboxProjectionRepository] () -> (
            found: [MessageID: [ConversationSibling]],
            siblingAccounts: [(MessageID, AccountID?)],
            sources: DeviceMailSources?
        ) in
            let sources: DeviceMailSources? = recordsGenerations
                ? (deviceWideDirect ? DeviceMailScope.current(in: store) : Self.everySourceGeneration(in: store))
                : nil
            let ownAddresses = reach.leavesOutOwnMail ? Set(store.accounts.map { $0.email.rawValue }) : []
            let copies: ConversationCopies
            switch reach.copies {
            case let .mailbox(path, requireMember): copies = .mailbox(path, requireMember: requireMember)
            case .ownMailbox: copies = .ownMailbox
            case let .done(includingSent):
                guard let paths = try? await inboxProjectionRepository.donePaths() else { return ([:], [], sources) }
                copies = .done(paths, includingSent: includingSent)
            case .notOwnMail: return ([:], [], sources)
            }
            // Without the folders to leave out, nothing is taken along rather than too much.
            guard let folders = try? await inboxProjectionRepository.foldersLeftOut(includingSent: reach.leavesOutOwnMail) else {
                return ([:], [], sources)
            }
            let leftOut = ConversationLeftOut(folders: folders, ownAddresses: ownAddresses)
            let found = (try? store.conversationSiblings(of: ids.map { MessageID($0) }, in: copies, leavingOut: leftOut)) ?? [:]
            let siblingAccounts: [(MessageID, AccountID?)] = sources == nil ? [] : found.values.flatMap { $0 }.map {
                ($0.id, store.accountID(forMessageID: $0.id))
            }
            return (found, siblingAccounts, sources)
        }
        return Task { @MainActor [weak self] in
            let result = await read.value
            // Actions on them check the generation they were read at, as for a listed row.
            if let self, let sources = result.sources, !result.siblingAccounts.isEmpty {
                self.deviceDirectReadState.record(result.siblingAccounts, sources: sources)
            }
            return Dictionary(uniqueKeysWithValues: result.found.map { row, siblings in
                (row.rawValue, siblings.map { MailSibling(id: $0.id.rawValue, mailboxPath: $0.mailboxPath) })
            })
        }
    }

    /// The store's rule over a Sync Node runtime's messages.
    static func nodeConversationSiblings(
        of ids: [String], reach: MailConversationReach, ownAddresses: Set<String> = [], in messages: [MessageSummary]
    ) -> [String: [MailSibling]] {
        let live = messages.filter { !$0.isDeleted }
        var copyPaths: [MessageID: [String]] = [:]
        var copyRoles: [MessageID: Set<MailboxFolder.Role>] = [:]
        for message in live {
            copyPaths[message.id, default: []].append(message.mailboxPath)
            copyRoles[message.id, default: []].insert(MailboxDirectoryModel.role(path: message.mailboxPath, specialUse: nil))
        }
        let same: (String, String) -> Bool = { $0.caseInsensitiveCompare($1) == .orderedSame }
        // The Node's mutations name a message, not a copy: the one it acts on is the store's
        // `membership(for:)`. Another copy can't be taken along: its Inbox copy could go instead.
        let actedCopy: (MessageID) -> String? = { id in
            let paths = copyPaths[id] ?? []
            return paths.first { same($0, "INBOX") } ?? paths.min()
        }
        let own = Set(ownAddresses.map { $0.lowercased() })
        var result: [String: [MailSibling]] = [:]
        for id in ids {
            let copies = messages.filter { $0.id.rawValue == id }
            guard let thread = copies.first?.threadID else { continue }
            let taken: (MessageSummary) -> Bool
            switch reach.copies {
            case let .mailbox(path, requireMember):
                guard !requireMember || copies.contains(where: { !$0.isDeleted && same($0.mailboxPath, path) }) else { continue }
                taken = { same($0.mailboxPath, path) }
            case .ownMailbox:
                let shown = copies.first { same($0.mailboxPath, "INBOX") } ?? copies[0]
                taken = { same($0.mailboxPath, shown.mailboxPath) }
            case let .done(includingSent):
                let left: Set<MailboxFolder.Role> = includingSent ? [.inbox, .junk, .trash] : [.inbox, .junk, .trash, .sent]
                taken = {
                    (copyRoles[$0.id] ?? []).isDisjoint(with: left)
                        && MailboxDirectoryModel.role(path: $0.mailboxPath, specialUse: nil) == .archive
                }
            case .notOwnMail:
                continue
            }
            let neverTaken: Set<MailboxFolder.Role> = reach.leavesOutOwnMail ? [.drafts, .sent] : [.drafts]
            var seen = Set([id])
            let others = live.filter { message in
                message.threadID == thread && taken(message)
                    && (copyRoles[message.id] ?? []).isDisjoint(with: neverTaken)
                    && !own.contains(message.from.rawValue.lowercased())
                    && actedCopy(message.id).map { same($0, message.mailboxPath) } == true
                    && seen.insert(message.id.rawValue).inserted
            }
            if !others.isEmpty { result[id] = others.map { MailSibling(id: $0.id.rawValue, mailboxPath: $0.mailboxPath) } }
        }
        return result
    }

    /// The conversation a message is in, oldest first: Mute's root Message-ID is read from it.
    /// A Sync Node runtime has only the messages it has read, so the conversation is those.
    func conversationMessages(forMessageID id: String) -> [MessageSummary] {
        let oldestFirst: (MessageSummary, MessageSummary) -> Bool = {
            ($0.sentAt ?? .distantPast, $0.id.rawValue) < ($1.sentAt ?? .distantPast, $1.id.rawValue)
        }
        if mailAuthority != nil {
            guard let message = nodeMessagesByID[id] else { return [] }
            guard let threadID = message.threadID else { return [message] }
            let thread = nodeSnapshotMessages.filter { $0.threadID == threadID }
            return (thread.isEmpty ? [message] : thread).sorted(by: oldestFirst)
        }
        guard let message = (try? store.messageSummary(id: MessageID(id))) ?? nil else { return [] }
        guard let threadID = message.threadID, let accountID = account(forMessageID: id)?.id,
              let thread = try? store.messageSummaries(threadID: threadID, accountID: accountID),
              !thread.isEmpty else { return [message] }
        return thread
    }

    public func makeComposerReplyContext(sourceMessageID: String, recipient: String? = nil) -> ComposerReplyContext? {
        composerSourceReader(for: sourceMessageID).replyContext(sourceMessageID, recipient: recipient)
    }

    /// Reply-all's composer context for the macOS runtime window path: the same fields as
    /// `makeComposerReplyContext`, but with `to`/`cc` (minus the sender, the primary recipient,
    /// and every configured account's address) reduced through `ComposeCoordinator`'s shared
    /// reply-all address algorithm so the two presentation paths never disagree on Cc.
    public func makeComposerReplyAllContext(sourceMessageID: String) -> ComposerReplyContext? {
        composerSourceReader(for: sourceMessageID).replyAllContext(sourceMessageID)
    }

    /// Forward's composer context for the macOS runtime window path, built through
    /// `ComposeCoordinator`'s shared forward context so both presentation paths quote alike.
    public func makeComposerForwardContext(sourceMessageID: String) -> ComposerForwardContext? {
        composerSourceReader(for: sourceMessageID).forwardContext(sourceMessageID)
    }

    /// Send Again's composer context for the macOS runtime window path, from the stored sent
    /// message, under the same guards as every other selected-message read. Bcc comes along
    /// only for the user's own message, by the rule replies and Details use.
    public func makeComposerSendAgainContext(sourceMessageID: String) -> ComposerSendAgainContext? {
        composerSourceReader(for: sourceMessageID).sendAgainContext(sourceMessageID)
    }

    /// The source message's files, from the Sync Node or from the selected Direct account's
    /// stored copy, subject to the same guards as every other selected-message read.
    public func forwardAttachmentSources(for messageID: String) -> [MailAttachment] {
        composerSourceReader(for: messageID).attachmentSources(messageID)
    }

    /// A composer window's draft context for `request`, read off the main actor: the store
    /// read and the quote's rendering happen on a background task.
    public func composerSceneContext(for request: PlainpostComposerWindowRequest) async -> ComposerSceneContext {
        guard let sourceMessageID = ComposerSceneContext.sourceMessageID(of: request) else { return .none }
        let reader = composerSourceReader(for: sourceMessageID)
        return await Task.detached(priority: .userInitiated) {
            reader.sceneContext(for: request, sourceMessageID: sourceMessageID)
        }.value
    }

    /// The source message's files as draft attachments. Files that can't be read, or that a
    /// draft can't carry, are named in `unavailable`.
    public func forwardAttachments(for messageID: String) async -> (attachments: [DraftAttachment], unavailable: [String]) {
        await forwardAttachments(from: forwardAttachmentSources(for: messageID))
    }

    /// Reads `sources` (from `forwardAttachmentSources`) into draft attachments. Every source
    /// ends up in exactly one of `attachments` or `unavailable`.
    public func forwardAttachments(from sources: [MailAttachment]) async -> (attachments: [DraftAttachment], unavailable: [String]) {
        if mailAuthority != nil {
            return await Self.forwardDraftAttachments(from: sources) { [weak self] attachment in
                guard let self else { throw PlainpostError.notFound("Attachment service is unavailable.") }
                return try await self.readNodeAttachment(attachment)
            }
        }
        return await Self.forwardDraftAttachments(from: sources) { [weak self] attachment in
            guard let self else { throw PlainpostError.notFound("Attachment is unavailable.") }
            // An attachment the sync left for later is downloaded first; one that can't be is named in
            // `unavailable`, and the forward goes without it (issue #60).
            let artifact = try await self.saveDownloadedDirectAttachmentArtifact(attachment)
            defer { try? artifact.cleanup() }
            return try Data(contentsOf: artifact.url)
        }
    }

    /// Reads `sources` into draft attachments that together satisfy `DraftAttachmentContract`.
    /// A file that is too large, one past the count or size limit, or one whose read throws
    /// is named in `unavailable`; oversized files are never read.
    static func forwardDraftAttachments(
        from sources: [MailAttachment],
        read: (MailAttachment) async throws -> Data
    ) async -> (attachments: [DraftAttachment], unavailable: [String]) {
        var attachments: [DraftAttachment] = []
        var unavailable: [String] = []
        var aggregateBytes = 0
        for source in sources {
            guard attachments.count < DraftAttachmentContract.maximumCount,
                  source.byteCount <= DraftAttachmentContract.maximumBytesPerAttachment,
                  aggregateBytes + source.byteCount <= DraftAttachmentContract.maximumAggregateBytes,
                  let data = try? await read(source)
            else {
                unavailable.append(source.filename)
                continue
            }
            let candidate = DraftAttachment(
                id: "fwd_\(UUID().uuidString.lowercased())",
                filename: source.filename,
                mimeType: source.mimeType,
                data: data
            )
            guard (try? DraftAttachmentContract.validate(attachments + [candidate])) != nil else {
                unavailable.append(source.filename)
                continue
            }
            attachments.append(candidate)
            aggregateBytes += data.count
        }
        return (attachments, unavailable)
    }

    public func makeAuditLogViewModel() -> AuditLogViewModel {
        let selectedNodeAccountID = runtimeDependencies == nil && mailAuthority != nil
            ? configuration.selectedAccountID : nil
        let selectedEntries: (@Sendable (Int) throws -> [AuditEntry])?
        let selectedOperations: OperationDiagnosticsSource?
        let exportAuditLog: (() throws -> URL)?
        if isDeviceWideDirect {
            // Every Direct account's own entries, merged newest first. A Sync Node account's
            // history is the Node's, so the raw combined file stays hidden here too.
            let entries: @Sendable (Int) throws -> [TimestampedAuditEntry] = { [store] limit in
                let sources = DeviceMailScope.current(in: store)
                return try sources.generations.filter { sources.directAccountIDs.contains($0.key) }.flatMap { accountID, generation in
                    try store.recentTimestampedAuditEntries(
                        limit: limit, accountID: accountID, sourceGeneration: generation
                    )
                }
                .sorted { ($0.occurredAt ?? .distantPast) > ($1.occurredAt ?? .distantPast) }
                .prefix(limit).map { $0 }
            }
            selectedEntries = { limit in try entries(limit).map(\.entry) }
            exportAuditLog = { try AuditLogExport.write(entries(1_000)) }
            selectedOperations = nil
        } else if selectedNodeAccountID != nil {
            // Node-owned audit and diagnostics need a Node source-aware DB
            // query before this combined local log can safely be displayed.
            selectedEntries = { _ in [] }
            selectedOperations = nil
            exportAuditLog = nil
        } else {
            selectedEntries = nil
            selectedOperations = nil
            exportAuditLog = nil
        }
        return AuditLogViewModel(
            log: AuditLogService(repository: store, selectedEntries: selectedEntries),
            jobs: selectedNodeAccountID == nil ? store : nil,
            operationSource: selectedOperations,
            auditLogURL: runtimeDependencies == nil && selectedNodeAccountID == nil
                ? store.auditLogURL : nil,
            exportAuditLog: exportAuditLog,
            browserRegistrationStatus: browserRegistrationStatus
        )
    }

    /// The AI provider every AI action uses for `providerID`. DEBUG builds launched by UI tests
    /// with `PLAINPOST_UI_TEST_AI_PROVIDER=deterministic` use the deterministic local provider
    /// instead, since simulators have no on-device model.
    nonisolated static func uiTestAIProviderID(
        _ providerID: String,
        environment: [String: String] = ProcessInfo.processInfo.environment
    ) -> String {
        #if DEBUG
        if environment["PLAINPOST_UI_TEST_AI_PROVIDER"] == "deterministic" {
            return "deterministic"
        }
        #endif
        return providerID
    }

    public func makeThreadAIAssistantViewModel() -> ThreadAIAssistantViewModel {
        let preferenceStore = UserDefaultsAIProviderPreferenceStore()
        let providerID = AIProviderSelection.resolvedProviderID(preferenceStore.selectedProviderID())
        if preferenceStore.selectedProviderID() != providerID {
            preferenceStore.saveSelectedProviderID(providerID)
        }
        return makeThreadAIAssistantViewModel(providerID: Self.uiTestAIProviderID(providerID))
    }

    /// The compose writing menu's services for the saved AI provider. The provider is resolved
    /// on each use, as the conversation action detector does, so a Settings change applies to
    /// the next compose. Rewrites run in this process: no job records the body text.
    public func makeComposeAIServices() -> ComposeAIServices {
        let languageSettings = translationState.languageSettings
        return ComposeAIServices(
            status: {
                let (providerID, provider) = Self.composeAIProvider()
                return Self.composeAIStatus(provider: provider, requestedProviderID: providerID)
            },
            rewrite: { [store] text, action in
                let (_, provider) = Self.composeAIProvider()
                return try await ComposeAIRewriter(provider: provider, profile: (try? store.writerProfile()) ?? nil)
                    .rewriteText(text, action: action, actor: Self.composeAIActor)
            },
            translationLanguages: {
                ComposeAITranslationLanguages.options(
                    preferred: languageSettings.selectedOption,
                    catalog: languageSettings.options
                )
            },
            // The reader's draft path, the same on iPhone and in the Mac composer window. A
            // fresh assistant per draft picks up the current provider and its availability.
            draftReply: { [weak self] messageID in
                guard let self else {
                    throw ComposerAIDraftFailure(message: ComposeAIMenuModel.draftFailureFallback)
                }
                return try await ComposeAIServices.draftReplyBody(
                    from: self.makeThreadAIAssistantViewModel(),
                    for: messageID
                )
            }
        )
    }

    nonisolated private static let composeAIActor = Actor(
        id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser
    )

    /// The saved provider, or the deterministic one when UI tests ask for it.
    nonisolated private static func composeAIProvider() -> (id: String, provider: any AIProvider) {
        let providerID = uiTestAIProviderID(
            AIProviderSelection.resolvedProviderID(UserDefaultsAIProviderPreferenceStore().selectedProviderID())
        )
        let provider = (try? LocalAIProviderResolver.resolve(LocalAIProviderSelection(providerID: providerID)))
            ?? DisabledAIProvider()
        return (providerID, provider)
    }

    public func makeAskMailViewModel() -> AskMailViewModel {
        let preferenceStore = UserDefaultsAIProviderPreferenceStore()
        var providerID = AIProviderSelection.resolvedProviderID(preferenceStore.selectedProviderID())
        #if DEBUG && os(iOS)
        // The Ask Mail UI acceptance fixture answers with the deterministic
        // local provider, since simulators have no on-device model. Only Ask
        // Mail uses it; Smart Inbox would reclassify the seeded categories.
        if ProcessInfo.processInfo.environment["PLAINPOST_ASK_MAIL_UI_ACCEPTANCE"] != nil {
            providerID = "deterministic"
        }
        #endif
        providerID = Self.uiTestAIProviderID(providerID)
        let provider = (try? LocalAIProviderResolver.resolve(LocalAIProviderSelection(providerID: providerID)))
            ?? DisabledAIProvider()
        let viewModel = AskMailViewModel(
            handler: makeAskMailHandler(providerID: providerID, provider: provider),
            providerName: provider.displayName,
            availability: {
                Self.aiActionAvailability(provider: provider, requestedProviderID: providerID, operation: .askMail)
            }
        )
        let requiresAccountScope = runtimeDependencies != nil || configuration.selectedAccountID != nil
        viewModel.setStarterSource { [store, selectedAccountID = configuration.selectedAccountID] in
            AskMailStarterBuilder.starters(
                requiresAccountScope: requiresAccountScope,
                accountID: selectedAccountID
            ) { filter, accountID in
                (try? store.filteredMailMessages(filter, accountID: accountID, limit: 0).totalCount) ?? 0
            }
        }
        return viewModel
    }

    /// The ✦ pane's detected actions: Ask Mail's card extractor on the newest message, with the
    /// AI provider resolved per call (as the operation runtime does), so Settings changes apply.
    func makeConversationActionDetector() -> any ConversationActionDetecting {
        LocalConversationActionDetector(
            store: store,
            selectedAccountID: configuration.selectedAccountID,
            provider: {
                let environment = ProcessInfo.processInfo.environment
                let providerID = Self.uiTestAIProviderID(AIProviderSelection.resolvedProviderID(
                    UserDefaultsAIProviderPreferenceStore().selectedProviderID()
                ))
                return try? LocalAIProviderResolver.resolve(LocalAIProviderSelection(
                    providerID: providerID,
                    ollamaBaseURL: environment["PLAINPOST_OLLAMA_URL"].flatMap(URL.init(string:)),
                    ollamaChatModelID: environment["PLAINPOST_OLLAMA_CHAT_MODEL"] ?? "qwen3:8b"
                ))
            }
        )
    }

    public func makeThreadTranslationViewModel() -> ThreadTranslationViewModel {
        let preferenceStore = UserDefaultsAIProviderPreferenceStore()
        let providerID = AIProviderSelection.resolvedProviderID(
            preferenceStore.selectedProviderID()
        )
        if preferenceStore.selectedProviderID() != providerID {
            preferenceStore.saveSelectedProviderID(providerID)
        }
        return Self.makeThreadTranslationViewModel(
            aiOperationClient: aiOperationClient,
            store: store,
            providerID: providerID,
            selectedAccountID: configuration.selectedAccountID,
            requiresAccountScope: runtimeDependencies != nil || configuration.selectedAccountID != nil,
            isDeviceWide: isDeviceWideDirect
        )
    }

    /// The translation handler the thread translation pane uses, for the saved AI provider.
    func makeThreadTranslationService() -> any ThreadTranslationHandling {
        Self.makeThreadTranslationHandler(
            aiOperationClient: aiOperationClient,
            store: store,
            providerID: AIProviderSelection.resolvedProviderID(
                UserDefaultsAIProviderPreferenceStore().selectedProviderID()
            ),
            selectedAccountID: configuration.selectedAccountID,
            requiresAccountScope: runtimeDependencies != nil || configuration.selectedAccountID != nil,
            isDeviceWide: isDeviceWideDirect
        )
    }

    public func configureThreadTranslation(
        _ viewModel: ThreadTranslationViewModel,
        providerID: String
    ) {
        Self.configureThreadTranslation(
            viewModel,
            aiOperationClient: aiOperationClient,
            store: store,
            providerID: providerID,
            selectedAccountID: configuration.selectedAccountID,
            requiresAccountScope: runtimeDependencies != nil || configuration.selectedAccountID != nil,
            isDeviceWide: isDeviceWideDirect
        )
    }

    static func makeThreadTranslationViewModel(
        aiOperationClient: any PlainpostOperationClientProtocol,
        store: SQLiteMailStore,
        providerID: String,
        selectedAccountID: AccountID? = nil,
        requiresAccountScope: Bool = false,
        isDeviceWide: Bool = false
    ) -> ThreadTranslationViewModel {
        let handler = makeThreadTranslationHandler(
            aiOperationClient: aiOperationClient,
            store: store,
            providerID: providerID,
            selectedAccountID: selectedAccountID,
            requiresAccountScope: requiresAccountScope,
            isDeviceWide: isDeviceWide
        )
        #if os(iOS)
        return ThreadTranslationViewModel(
            handler: handler,
            availability: translationAvailability(providerID: providerID)
        )
        #else
        return ThreadTranslationViewModel(handler: handler)
        #endif
    }

    static func configureThreadTranslation(
        _ viewModel: ThreadTranslationViewModel,
        aiOperationClient: any PlainpostOperationClientProtocol,
        store: SQLiteMailStore,
        providerID: String,
        selectedAccountID: AccountID? = nil,
        requiresAccountScope: Bool = false,
        isDeviceWide: Bool = false
    ) {
        let handler = makeThreadTranslationHandler(
            aiOperationClient: aiOperationClient,
            store: store,
            providerID: providerID,
            selectedAccountID: selectedAccountID,
            requiresAccountScope: requiresAccountScope,
            isDeviceWide: isDeviceWide
        )
        #if os(iOS)
        viewModel.configure(
            handler: handler,
            availability: translationAvailability(providerID: providerID)
        )
        #else
        viewModel.configure(handler: handler)
        #endif
    }

    nonisolated private static func translationAvailability(
        providerID: String
    ) -> () -> AIActionAvailability {
        let resolvedProviderID = uiTestAIProviderID(AIProviderSelection.resolvedProviderID(providerID))
        let provider = (
            try? LocalAIProviderResolver.resolve(
                LocalAIProviderSelection(providerID: resolvedProviderID)
            )
        ) ?? DisabledAIProvider()
        return {
            aiActionAvailability(
                provider: provider,
                requestedProviderID: resolvedProviderID,
                operation: .translation
            )
        }
    }

    private static func makeThreadTranslationHandler(
        aiOperationClient: any PlainpostOperationClientProtocol,
        store: SQLiteMailStore,
        providerID: String,
        selectedAccountID: AccountID?,
        requiresAccountScope: Bool,
        isDeviceWide: Bool
    ) -> any ThreadTranslationHandling {
        let resolvedProviderID = uiTestAIProviderID(AIProviderSelection.resolvedProviderID(providerID))
        let provider = (
            try? LocalAIProviderResolver.resolve(
                LocalAIProviderSelection(providerID: resolvedProviderID)
            )
        ) ?? DisabledAIProvider()
        return LocalOperationThreadTranslationService(
            client: aiOperationClient,
            store: store,
            provider: provider,
            selectedAccountID: selectedAccountID,
            requiresAccountScope: requiresAccountScope,
            isDeviceWide: isDeviceWide
        )
    }

    public func configureAskMail(_ viewModel: AskMailViewModel, providerID: String) {
        let resolvedProviderID = Self.uiTestAIProviderID(AIProviderSelection.resolvedProviderID(providerID))
        let provider = (try? LocalAIProviderResolver.resolve(LocalAIProviderSelection(providerID: resolvedProviderID)))
            ?? DisabledAIProvider()
        viewModel.configure(
            handler: makeAskMailHandler(providerID: resolvedProviderID, provider: provider),
            providerName: provider.displayName,
            localOnly: provider.capabilities.runsLocally,
            availability: {
                Self.aiActionAvailability(provider: provider, requestedProviderID: resolvedProviderID, operation: .askMail)
            }
        )
    }

    func makeAskMailHandler(
        providerID: String,
        provider: any AIProvider
    ) -> any AskMailHandling {
        if accountAccess == .cachedReadOnly {
            return CachedMailAskMailService(
                provider: provider,
                store: store,
                selectedAccountID: configuration.selectedAccountID,
                requiresAccountScope: runtimeDependencies != nil || configuration.selectedAccountID != nil,
                isDeviceWide: isDeviceWideDirect
            )
        }
        return LocalOperationAskMailService(
            client: aiOperationClient,
            store: store,
            providerID: providerID,
            providerName: provider.displayName,
            selectedAccountID: configuration.selectedAccountID,
            requiresAccountScope: runtimeDependencies != nil || configuration.selectedAccountID != nil,
            isDeviceWide: isDeviceWideDirect
        )
    }

    public func configureThreadAIAssistant(
        _ viewModel: ThreadAIAssistantViewModel,
        providerID: String
    ) {
        let providerID = Self.uiTestAIProviderID(providerID)
        let provider = (try? LocalAIProviderResolver.resolve(LocalAIProviderSelection(providerID: providerID)))
            ?? DisabledAIProvider()
        viewModel.configure(
            assistant: makeThreadAIAssistant(providerID: providerID, provider: provider),
            providerID: providerID,
            availability: { operation in
                Self.aiActionAvailability(provider: provider, requestedProviderID: providerID, operation: operation)
            }
        )
    }

    private func makeThreadAIAssistantViewModel(providerID: String) -> ThreadAIAssistantViewModel {
        let provider = (try? LocalAIProviderResolver.resolve(LocalAIProviderSelection(providerID: providerID)))
            ?? DisabledAIProvider()
        return ThreadAIAssistantViewModel(
            assistant: makeThreadAIAssistant(providerID: providerID, provider: provider),
            providerID: providerID,
            availability: { operation in
                Self.aiActionAvailability(provider: provider, requestedProviderID: providerID, operation: operation)
            }
        )
    }

    /// The compose writing menu, ⌘J and Draft reply: hidden whenever drafting isn't available,
    /// AI Off included.
    nonisolated static func composeAIStatus(provider: any AIProvider, requestedProviderID: String) -> ComposeAIStatus {
        let availability = aiActionAvailability(
            provider: provider, requestedProviderID: requestedProviderID, operation: .draftReply
        )
        guard availability.isAvailable else { return .hidden }
        return .available(runsLocally: provider.capabilities.runsLocally, providerName: provider.displayName)
    }

    /// Whether an AI action can run with `provider`. With AI off nothing can, and every reader,
    /// compose and translation entry point that asks says so or hides.
    nonisolated static func aiActionAvailability(
        provider: any AIProvider,
        requestedProviderID: String,
        operation: AIActionOperation
    ) -> AIActionAvailability {
        if requestedProviderID == AIProviderSelection.offProviderID {
            return AIActionAvailability(isAvailable: false, reason: AIProviderSelection.offReason)
        }
        #if os(iOS)
        let platformAvailability: FoundationModelsAvailability? =
            FoundationModelsAvailability.current()
        #else
        let platformAvailability: FoundationModelsAvailability? = nil
        #endif
        let status: AIProviderStatusSnapshot
        switch provider.id {
        case "foundation":
            status = AIProviderStatusService.foundation()
        case "disabled":
            if requestedProviderID == "ollama",
               platformAvailability != .requiresNewerOS {
                return AIActionAvailability(
                    isAvailable: false,
                    reason: "Ollama is not configured. Choose an available provider in AI Providers."
                )
            }
            if let vendor = AIProviderSelection.remoteVendor(requestedProviderID) {
                return AIActionAvailability(
                    isAvailable: false,
                    reason: AIProviderSelection.notSetUpReason(vendor)
                )
            }
            status = AIProviderStatusService.disabled()
        default:
            // Configured local providers may fail at request time. Their
            // capability flag is authoritative for which actions to show.
            status = AIProviderStatusSnapshot(
                providerID: provider.id, displayName: provider.displayName, state: .ready,
                chatModelID: provider.chatModelID, embeddingModelID: nil,
                localOnly: provider.capabilities.runsLocally, detail: "Provider is configured."
            )
        }
        return AIActionAvailability.resolve(
            provider: provider, status: status, operation: operation,
            platformAvailability: platformAvailability
        )
    }

    private static func requireAIGenerationPlatform() throws {
        #if os(iOS)
        guard FoundationModelsAvailability.current() != .requiresNewerOS else {
            throw PlainpostError.validationFailed("AI actions require iOS 26 or later on this device.")
        }
        #endif
    }

    /// The line under the subject. With AI off or the setting off nothing shows or is asked.
    func makeThreadSummaryModel() -> ThreadSummaryModel {
        let aiProviderID: @Sendable () -> String = {
            Self.uiTestAIProviderID(AIProviderSelection.resolvedProviderID(UserDefaultsAIProviderPreferenceStore().selectedProviderID()))
        }
        return ThreadSummaryModel(
            store: store,
            isEnabled: { aiProviderID() != AIProviderSelection.offProviderID && ThreadSummarySetting.isOn() },
            summarize: { [weak self] _, messageID in
                let providerID = aiProviderID()
                try AIProviderSelection.requireEnabled(providerID)
                let provider = try LocalAIProviderResolver.resolve(LocalAIProviderSelection(providerID: providerID))
                guard Self.aiActionAvailability(provider: provider, requestedProviderID: providerID, operation: .summary).isAvailable,
                      let assistant = await self?.makeLocalThreadAIAssistant(providerID: providerID, provider: provider) else {
                    throw AIUnavailableError.off
                }
                let summary = try await assistant.summarize(messageID: messageID, style: .oneLine)
                return (text: summary.summaryText, providerID: providerID, modelID: summary.modelID)
            }
        )
    }

    func makeThreadAIAssistant(
        providerID: String,
        provider: any AIProvider
    ) -> any ThreadAIAssistantHandling {
        makeLocalThreadAIAssistant(providerID: providerID, provider: provider)
    }

    private func makeLocalThreadAIAssistant(
        providerID: String,
        provider: any AIProvider
    ) -> LocalOperationThreadAIAssistantService {
        LocalOperationThreadAIAssistantService(
            client: aiOperationClient,
            store: store,
            providerID: providerID,
            providerName: provider.displayName,
            selectedAccountID: configuration.selectedAccountID,
            requiresAccountScope: runtimeDependencies != nil || configuration.selectedAccountID != nil,
            isDeviceWide: isDeviceWideDirect
        )
    }

    /// Send & Done, both apps: the core marks the conversation Done once the send went out (`CoreSendAndDone`;
    /// docs/plans/2026-11-29-parity-core-design.md), with the app closed too. On the Mac a mailbox window shows it Done
    /// at once and commits it, with its toast and the core's Undo, once the core made it (`MailboxWindowRegistry`);
    /// with none open the list follows the core's change. The iPhone's session shows it the same way
    /// (`showSendAndDone(in:)`).
    private func installSendAndDone() {
        guard undoSendCoordinator.sendAndDone == nil, accountAccess == .readWrite, store.coreMailWriter != nil else { return }
        // The folders the Done leaves out, as the window's sibling read leaves them out (`readConversationSiblings`).
        undoSendCoordinator.sendAndDone = CoreSendAndDone(store: store, leftOut: { [inboxProjectionRepository] in
            guard let folders = try? await inboxProjectionRepository.foldersLeftOut(includingSent: false) else { return nil }
            return CoreAPIV1.ConversationLeftOut(
                folders: folders.sorted { $0.key.rawValue < $1.key.rawValue }.map { .init(accountID: $0.key.rawValue, paths: $0.value) },
                ownAddresses: []
            )
        })
        #if os(macOS)
        undoSendCoordinator.onSendAndDone = { target, gate in
            MailboxWindowRegistry.shared.markDone(target, gate: gate)
        }
        #endif
    }

    /// The iPhone shows a Send & Done in its session (one window): Done at once, with the Mac's toast and Undo.
    private func showSendAndDone(in session: MailSession) {
        #if os(iOS)
        guard undoSendCoordinator.sendAndDone != nil else { return }
        undoSendCoordinator.onSendAndDone = { [weak session] target, gate in
            session?.showSendAndDone(target.messageID, gate: gate)
        }
        #endif
    }

    public func makeInboxMailActionViewModel() -> InboxMailActionViewModel {
        InboxMailActionViewModel(handler: makeInboxMailActionHandler())
    }

    /// Where the Auto Done switch is offered: wherever the store is writable, on both apps. Auto Done itself runs in
    /// the core on every device's writer (docs/plans/2026-11-29-auto-done-in-core-design.md).
    nonisolated static func offersAutoDone(canWrite: Bool) -> Bool { canWrite }

    /// Auto Done's host part, once: the AI switch and the open conversations for the core, renewed while the app
    /// runs, and the core's failure line read as the store changes.
    private func installAutoDoneHost() {
        guard autoDoneHost == nil, accountAccess == .readWrite else { return }
        let host = AutoDoneHost(store: store, isAIEnabled: { !AIProviderSelection.isOff(UserDefaultsAIProviderPreferenceStore()) })
        autoDoneHost = host
        let monitor = MailStoreChangeMonitor()
        autoDoneStoreChanges = monitor
        autoDoneSubscription = monitor.$mailboxRevision.sink { _ in
            host.storeChanged()
        }
    }

    /// Auto Drafts, each device writing its own: after each store change the app hears of (a Smart
    /// Inbox pass committing is one), at launch, and when Low Power Mode ends. The iPhone writes
    /// them only while the app is open, and catches up when it comes back.
    private func installAutoDrafts() {
        guard autoDraftCoordinator == nil, accountAccess == .readWrite, hasComposeParity else { return }
        let client = aiOperationClient
        let power = SmartInboxPowerGate(appliesLowPowerMode: true)
        let coordinator = AutoDraftCoordinator(
            store: store,
            settings: { AutoDraftSettings.load(from: .standard) },
            provider: {
                let (id, provider) = Self.composeAIProvider()
                let isAvailable = Self.aiActionAvailability(provider: provider, requestedProviderID: id, operation: .draftReply).isAvailable
                return (id: id, isAvailable: isAvailable)
            },
            isLowPowerMode: { !power.allowsWork },
            isAway: Self.isAppAway,
            enqueue: { ids, providerID in try await client.enqueueAutoDrafts(messageIDs: ids, providerID: providerID) }
        )
        autoDraftCoordinator = coordinator
        autoDraftPowerState = power
        let monitor = MailStoreChangeMonitor()
        autoDraftStoreChanges = monitor
        monitor.$mailboxRevision.sink { _ in coordinator.requestRun() }.store(in: &autoDraftSubscriptions)
        power.allowsWorkChanges.sink { _ in coordinator.requestRun() }.store(in: &autoDraftSubscriptions)
        #if os(iOS)
        NotificationCenter.default.publisher(for: UIApplication.didBecomeActiveNotification)
            .sink { _ in coordinator.requestRun() }
            .store(in: &autoDraftSubscriptions)
        NotificationCenter.default.publisher(for: UIApplication.didEnterBackgroundNotification)
            .sink { _ in coordinator.appWentAway() }
            .store(in: &autoDraftSubscriptions)
        #endif
    }

    /// Auto Drafts and signatures run where compose shows them: the Mac and the iPhone, not the
    /// iPad, whose compose has neither the card nor the signature row.
    nonisolated static func hasComposeParity(isMac: Bool, isPhone: Bool) -> Bool { isMac || isPhone }

    private var hasComposeParity: Bool {
        #if os(iOS)
        Self.hasComposeParity(isMac: false, isPhone: UIDevice.current.userInterfaceIdiom == .phone)
        #else
        true
        #endif
    }

    /// The iPhone app is in the background: no AI runs there.
    private static func isAppAway() -> Bool {
        #if os(iOS)
        UIApplication.shared.applicationState == .background
        #else
        false
        #endif
    }

    /// The toggle changed. On: the same run a pass makes, once. Off: nothing queued runs and what
    /// was written goes.
    func autoDraftsSettingDidChange() {
        if AutoDraftSettings.load(from: .standard).isEnabled {
            autoDraftCoordinator?.requestRun()
        } else {
            _ = try? store.cancelUnfinishedAutoDraftJobs()
            try? store.deleteAllAutoDrafts()
        }
    }

    /// Queued jobs name the provider they were queued with, and mail must not go to one the
    /// user just left.
    private func autoDraftProviderDidChange() {
        _ = try? store.cancelUnfinishedAutoDraftJobs()
        autoDraftCoordinator?.requestRun()
    }

    private func makeInboxMailActionHandler() -> any InboxMailActionHandling {
        let handler: any InboxMailActionHandling
        if let mailAuthority {
            handler = NodeAuthorityInboxMailActionHandler(mutations: mailAuthority.mutations)
        } else if accountAccess == .cachedReadOnly {
            handler = AccountReadOnlyInboxMailActionHandler()
        } else if let runtimeDependencies, isDeviceWideDirect {
            handler = OwnerBoundInboxMailActionHandler(
                store: store,
                readGeneration: { [deviceDirectReadState] in deviceDirectReadState.generation(for: $0, owner: $1) },
                underlying: runtimeDependencies.makeInboxMailActionHandler(store: store),
                nodeMail: runtimeDependencies.deviceNodeMail,
                nodeMailWriter: runtimeDependencies.nodeMailStoreWriter(store: store)
            )
        } else if runtimeDependencies != nil {
            handler = AccountReadOnlyInboxMailActionHandler()
        } else {
            // A person's actions go to the service's writer core over the core channel as PerformActions, their undo
            // stack read on this app's reader core (client-runtime A5, O4; agent-actions slice 9).
            let store = store
            handler = PlainpostServiceInboxMailActionAdapter(
                serviceClient: serviceClient, intentTransport: serviceMailIntentTransport(),
                accountOf: { store.accountID(forMessageID: $0) },
                readGeneration: { [deviceDirectReadState] in deviceDirectReadState.generation(for: $0, owner: $1) })
        }
        return handler
    }

    /// The Mac service's writer core over the core channel, with this app's reader core; nil without a channel.
    private func serviceMailIntentTransport() -> ServiceMailIntentTransport? {
        Self.serviceMailIntentTransport(serviceClient: serviceClient, store: store)
    }

    /// `serviceClient`'s core channel to the service's writer core, with `store`'s reader core; nil without a channel.
    nonisolated static func serviceMailIntentTransport(
        serviceClient: any PlainpostServiceClientProtocol, store: SQLiteMailStore
    ) -> ServiceMailIntentTransport? {
        // The runtime's wrapper forwards the channel (and reports its failures) when its base has one.
        let channel: (any PlainpostCoreRequestChannel)? = if let wrapped = serviceClient as? PlainpostRuntimeServiceClient {
            wrapped.coreChannel == nil ? nil : wrapped
        } else {
            serviceClient as? any PlainpostCoreRequestChannel
        }
        return channel.map { channel in
            ServiceMailIntentTransport(channel: channel, reader: { try store.coreReads().call($0) })
        }
    }

    #if os(macOS)
    /// Settings › Privacy › Connected clients (agent-actions slice 7): the agent grants on this app's reader core, issued
    /// and revoked on the service's writer core over the core channel (which admits them from the app alone); nil
    /// without a channel. Kept for the runtime's life.
    @MainActor
    public func makeMCPClientsModel() -> MCPClientsModel? {
        if let mcpClientsModel { return mcpClientsModel }
        guard let transport = serviceMailIntentTransport() else { return nil }
        let store = store
        let model = MCPClientsModel(
            client: CoreAgentGrants(submit: { try await transport.submit($0) }, read: { try transport.read($0) }),
            accounts: { store.accounts.map { MCPClientAccount(id: $0.id.rawValue, name: $0.email.rawValue) } })
        mcpClientsModel = model
        return model
    }
    #endif

    @MainActor
    public func makeNodeSettingsViewModel() -> SyncNodeSettingsViewModel? {
        if let nodeSettingsModel { return nodeSettingsModel }
        guard let authority = mailAuthority as? any SyncNodeStatusProviding else { return nil }
        let model = SyncNodeSettingsViewModel(refresh: { [weak self] in
            do {
                // The page's chosen membership's Node (#76), else the authority's (the active one's).
                let current: SyncNodeStatus
                if let sender = await self?.pageNodeSender() {
                    current = try await NodeSyncClient(sender: sender).status().syncNodeStatus()
                } else {
                    current = try await authority.status()
                }
                return Self.nodeSettingsSnapshot(from: current)
            } catch {
                return SyncNodeSettingsSnapshot(
                    version: "Unavailable", reachability: "Unavailable", syncLag: "Unavailable",
                    storage: "Unavailable", provider: "Unavailable", mailboxAssignments: [],
                    backup: "Unavailable", endpoint: "Unavailable", updateStatus: "Unavailable"
                )
            }
        },
        // P6-h1: the Node authority's operations controller went with its route (decision 22); P6-n2: so did its
        // capability read and status pushes (`PlainpostNodeMailAuthority`).
        operationsController: nil,
        refreshFeatures: { nil })
        nodeSettingsModel = model
        Task { @MainActor [weak model] in await model?.refreshFeatures() }
        return model
    }

    nonisolated private static func nodeSettingsSnapshot(from status: SyncNodeStatus) -> SyncNodeSettingsSnapshot {
        SyncNodeSettingsSnapshot(
            version: status.version,
            reachability: status.reachability,
            syncLag: status.syncLag,
            storage: status.storage,
            provider: status.providerIdentity ?? "Not configured",
            mailboxAssignments: status.assignments.map(\.displayName),
            backup: status.backup,
            endpoint: status.endpoint,
            updateStatus: status.updateStatus
        )
    }

    @MainActor
    func makeMessageLabelActions() -> MessageLabelActions {
        if accountAccess == .cachedReadOnly { return .preview() }
        if let authority = mailAuthority {
            return MessageLabelActions(loadItems: { _ in [] }, mutate: Self.authorityLabelMutation(authority))
        }
        if isDeviceWideDirect {
            return OwnerBoundMessageLabelActionsFactory.make(
                store: store,
                readGeneration: { [deviceDirectReadState] in deviceDirectReadState.generation(for: $0, owner: $1) }
            )
        }
        return ProductionMessageLabelActionsFactory.make(store: store, service: .some(serviceMailIntentTransport()))
    }

    /// Adds (`selected`) or removes one label on one message, the way the label menu does in
    /// this account mode. For callers without a label menu, such as the agent.
    @MainActor
    func applyLabel(_ labelID: String, to messageID: MessageID, selected: Bool) async throws {
        try await messageLabelMutation()(labelID, messageID, selected)
    }

    /// A Sync Node label write: one `setLabels` mutation through the node authority.
    private static func authorityLabelMutation(_ authority: any PlainpostMailAuthority) -> MessageLabelActions.Mutation {
        { labelID, messageID, selected in
            _ = try await authority.mutations.perform(
                .setLabels(
                    messageIDs: [messageID],
                    addLabelIDs: selected ? [labelID] : [],
                    removeLabelIDs: selected ? [] : [labelID]
                )
            )
        }
    }

    /// The label write `makeMessageLabelActions` gives its menu, chosen by account mode.
    @MainActor
    private func messageLabelMutation() throws -> MessageLabelActions.Mutation {
        if accountAccess == .cachedReadOnly {
            throw PlainpostError.validationFailed("This cached mailbox is read-only while the account is offline.")
        }
        if let authority = mailAuthority { return Self.authorityLabelMutation(authority) }
        if isDeviceWideDirect {
            return OwnerBoundMessageLabelActionsFactory.mutation(
                store: store,
                readGeneration: { [deviceDirectReadState] in deviceDirectReadState.generation(for: $0, owner: $1) }
            )
        }
        return ProductionMessageLabelActionsFactory.mutation(store: store, service: .some(serviceMailIntentTransport()))
    }

    public func runSmartInboxMaintenance(
        providerID: String,
        mode: PlainpostSmartInboxRunMode,
        requestID: String?
    ) async throws -> String {
        guard aiProviderPreferences.smartInboxEnabled() else { throw SmartInboxPolicyError.disabled }
        guard try store.smartInboxEnabled() else { throw SmartInboxPolicyError.disabled }
        try Self.requireAIGenerationPlatform()
        guard accountAccess == .readWrite else {
            throw PlainpostError.validationFailed(
                "This cached mailbox is read-only while the account is offline."
            )
        }
        guard mode == .rerunAll else {
            return try await organizeSmartInbox(
                using: providerID,
                mode: mode,
                requestID: requestID
            )
        }
        guard smartInboxPowerGate.allowsWork else { throw SmartInboxPowerGateError.lowPowerMode }
        guard !isSmartInboxMaintenanceRerunInFlight else {
            throw PlainpostSmartInboxMaintenanceError.rerunAlreadyActive
        }
        guard try activeSmartInboxRerunJob() == nil else {
            throw PlainpostSmartInboxMaintenanceError.rerunAlreadyActive
        }

        isSmartInboxMaintenanceRerunInFlight = true
        defer { isSmartInboxMaintenanceRerunInFlight = false }
        return try await organizeSmartInbox(
            using: providerID,
            mode: mode,
            requestID: requestID
        )
    }

    func organizeSmartInbox(
        using providerID: String,
        mode: PlainpostSmartInboxRunMode,
        requestID: String? = nil
    ) async throws -> String {
        guard aiProviderPreferences.smartInboxEnabled() else { throw SmartInboxPolicyError.disabled }
        guard try store.smartInboxEnabled() else { throw SmartInboxPolicyError.disabled }
        try Self.requireAIGenerationPlatform()
        let scope = PlainpostSmartInboxRunScope.allAccounts
        let resolvedProviderID = AIProviderSelection.resolvedProviderID(providerID)
        // AI off: the Smart Inbox AI pass doesn't run; rules sort new mail on their own.
        try AIProviderSelection.requireEnabled(resolvedProviderID)
        let classifierIdentity = SmartInboxClassifierIdentity.resolve(
            providerID: resolvedProviderID,
            modelID: AIProviderSelection.classifierModelID(providerID: resolvedProviderID)
        )

        let operation = try await aiOperationClient.executeAI(
            PlainpostAIOperationInput(
                operation: .recategorizeInbox,
                recordID: "",
                accountID: nil,
                providerID: resolvedProviderID,
                modelID: classifierIdentity.modelID,
                smartInboxRunRequest: PlainpostSmartInboxRunRequest(
                    mode: mode, scope: scope, requestedLabelID: nil
                ),
                smartInboxRequestID: requestID,
                smartInboxClassifierIdentity: classifierIdentity
            )
        )
        if mode == .incremental {
            return "Up to date"
        }
        let artifact = try store.durableOperationArtifact(id: operation.artifactID)
        let payload = try JSONDecoder().decode(
            PlainpostLocalAIArtifactPayload.self,
            from: Data(artifact.payloadJSON.utf8)
        )
        let categorized = payload.categorizedMessageCount ?? 0
        let unchanged = payload.unchangedMessageCount ?? 0
        let failed = payload.failedMessageCount ?? 0
        guard categorized + unchanged + failed > 0 else {
            return "Up to date"
        }
        let provider = try LocalAIProviderResolver.resolve(
            LocalAIProviderSelection(providerID: resolvedProviderID)
        )
        return SmartInboxClassificationResultPresentation.status(
            providerDisplayName: provider.displayName,
            updated: categorized,
            unchanged: unchanged,
            failed: failed
        )
    }

    private func reclassifyMailLabel(
        _ request: PlainpostSmartInboxRunRequest
    ) async throws -> MailLabelRunProgress {
        guard aiProviderPreferences.smartInboxEnabled() else { throw SmartInboxPolicyError.disabled }
        guard try store.smartInboxEnabled() else { throw SmartInboxPolicyError.disabled }
        try Self.requireAIGenerationPlatform()
        let preferenceStore = UserDefaultsAIProviderPreferenceStore()
        let providerID = AIProviderSelection.resolvedProviderID(
            preferenceStore.selectedProviderID()
        )
        try AIProviderSelection.requireEnabled(providerID)
        let classifierIdentity = SmartInboxClassifierIdentity.resolve(
            providerID: providerID,
            modelID: AIProviderSelection.classifierModelID(providerID: providerID)
        )
        let operation = try await aiOperationClient.executeAI(
            PlainpostAIOperationInput(
                operation: .recategorizeInbox,
                recordID: "",
                accountID: nil,
                providerID: providerID,
                modelID: classifierIdentity.modelID,
                smartInboxRunRequest: request,
                smartInboxRequestID: "label-reclassify-\(UUID().uuidString.lowercased())",
                smartInboxClassifierIdentity: classifierIdentity
            )
        )
        let artifact = try store.durableOperationArtifact(id: operation.artifactID)
        let payload = try JSONDecoder().decode(
            PlainpostLocalAIArtifactPayload.self,
            from: Data(artifact.payloadJSON.utf8)
        )
        return MailLabelRunProgress(
            updated: payload.categorizedMessageCount ?? 0,
            unchanged: payload.unchangedMessageCount ?? 0,
            failed: payload.failedMessageCount ?? 0
        )
    }
}

/// Resolves notification identities only through the currently authenticated
/// Node projection. Refreshing the snapshot is the app-level sync request;
/// no provider identifiers or notification payload fields are consulted.
private struct AuthorityNotificationDeepLinkResolver: PlainpostNotificationDeepLinkResolving, PlainpostNotificationDeepLinkRefreshing {
    let authority: any PlainpostMailAuthority

    func messageID(forOpaqueToken token: String) async -> String? {
        var cursor: MailSearchCursor?
        for _ in 0..<32 {
            guard let page = try? await authority.snapshots.snapshot(after: cursor, limit: 200) else { return nil }
            if let match = page.messages.first(where: {
                NotificationOpaqueIdentities.messageToken(for: $0.id.rawValue) == token
            }) {
                return match.id.rawValue
            }
            guard let next = page.nextCursor else { return nil }
            cursor = next
        }
        return nil
    }

    func refreshForNotification() async {
        _ = try? await authority.snapshots.snapshot(after: nil, limit: 200)
    }
}

/// Keeps existing-account setup operations on the selected Direct account.
/// Adding a new account remains available and publishes its own Direct source
/// before the iOS root switches to a new runtime for that account.
private struct SelectedDirectAccountSetupHandler: AccountSetupHandling {
    let base: any AccountSetupHandling
    let store: SQLiteMailStore
    let requireSelectedAccount: @Sendable (AccountID) throws -> Void
    private let addedAccounts = AddedDirectAccountCleanupScope()

    private func requireNewAccount(email: EmailAddress) throws -> AccountID {
        let accountID = AccountID.stableAccountID(email: email, scope: .personal)
        let normalizedEmail = email.rawValue.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        guard !store.accounts.contains(where: {
            $0.id == accountID
                || $0.email.rawValue.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() == normalizedEmail
        }) else {
            throw PlainpostError.permissionDenied("This mail account is already connected.")
        }
        return accountID
    }

    func addAccount(
        _ request: AccountSetupRequest,
        progress: @escaping @Sendable (AccountSetupProgress) async -> Void
    ) async throws -> AccountSetupResult {
        let expectedID = try requireNewAccount(email: request.email)
        let result = try await base.addAccount(request, progress: progress)
        guard result.account.id == expectedID else {
            throw PlainpostError.permissionDenied("The added account identity changed.")
        }
        try store.requireDirectMailSource(accountID: expectedID)
        return result
    }

    func syncInbox(
        for account: Account,
        progress: @escaping @Sendable (IMAPSyncProgress) async -> Void
    ) async throws -> IMAPSyncResult {
        try requireSelectedAccount(account.id)
        return try await base.syncInbox(for: account, progress: progress)
    }

    func addGoogleAccount(
        displayName: String, email: EmailAddress, authorization: GmailAuthorizationCode,
        progress: @escaping @Sendable (AccountSetupProgress) async -> Void
    ) async throws -> AccountSetupResult {
        let expectedID = try requireNewAccount(email: email)
        let result = try await base.addGoogleAccount(
            displayName: displayName, email: email, authorization: authorization, progress: progress
        )
        guard result.account.id == expectedID else {
            throw PlainpostError.permissionDenied("The added account identity changed.")
        }
        try store.requireDirectMailSource(accountID: expectedID)
        await addedAccounts.record(expectedID)
        return result
    }

    func reauthorizeGoogleAccount(
        accountID: AccountID, email: EmailAddress, authorization: GmailAuthorizationCode
    ) async throws {
        try requireSelectedAccount(accountID)
        try await base.reauthorizeGoogleAccount(accountID: accountID, email: email, authorization: authorization)
    }

    func switchGoogleAccountToAppPassword(accountID: AccountID, appPassword: String) async throws {
        try requireSelectedAccount(accountID)
        try await base.switchGoogleAccountToAppPassword(accountID: accountID, appPassword: appPassword)
    }

    func discardAddedGoogleAccount(accountID: AccountID) async throws {
        try store.requireDirectMailSource(accountID: accountID)
        guard await addedAccounts.claim(accountID) else {
            throw PlainpostError.permissionDenied("This account was not added by the current setup attempt.")
        }
        do {
            try await base.discardAddedGoogleAccount(accountID: accountID)
        } catch {
            await addedAccounts.record(accountID)
            throw error
        }
    }

    func addMicrosoftAccount(
        displayName: String, email: EmailAddress, authorization: MicrosoftAuthorizationCode,
        progress: @escaping @Sendable (AccountSetupProgress) async -> Void
    ) async throws -> AccountSetupResult {
        let expectedID = try requireNewAccount(email: email)
        let result = try await base.addMicrosoftAccount(
            displayName: displayName, email: email, authorization: authorization, progress: progress
        )
        guard result.account.id == expectedID else {
            throw PlainpostError.permissionDenied("The added account identity changed.")
        }
        try store.requireDirectMailSource(accountID: expectedID)
        await addedAccounts.record(expectedID)
        return result
    }

    func discardAddedMicrosoftAccount(accountID: AccountID) async throws {
        try store.requireDirectMailSource(accountID: accountID)
        guard await addedAccounts.claim(accountID) else {
            throw PlainpostError.permissionDenied("This account was not added by the current setup attempt.")
        }
        do {
            try await base.discardAddedMicrosoftAccount(accountID: accountID)
        } catch {
            await addedAccounts.record(accountID)
            throw error
        }
    }

    func reauthorizeMicrosoftAccount(
        accountID: AccountID, email: EmailAddress, authorization: MicrosoftAuthorizationCode
    ) async throws {
        try requireSelectedAccount(accountID)
        try await base.reauthorizeMicrosoftAccount(accountID: accountID, email: email, authorization: authorization)
    }
}

private actor AddedDirectAccountCleanupScope {
    private var accountIDs: Set<AccountID> = []

    func record(_ accountID: AccountID) { accountIDs.insert(accountID) }
    func claim(_ accountID: AccountID) -> Bool { accountIDs.remove(accountID) != nil }
}

private struct NodeAccountSetupUnavailable: AccountSetupHandling {
    func addAccount(
        _ request: AccountSetupRequest,
        progress: @escaping @Sendable (AccountSetupProgress) async -> Void
    ) async throws -> AccountSetupResult {
        _ = request
        _ = progress
        throw PlainpostError.permissionDenied("Node-backed mail is configured through Node settings.")
    }

    func syncInbox(
        for account: Account,
        progress: @escaping @Sendable (IMAPSyncProgress) async -> Void
    ) async throws -> IMAPSyncResult {
        _ = account
        _ = progress
        throw PlainpostError.permissionDenied("Node-backed mail does not use local IMAP credentials.")
    }
}

private struct AccountReadOnlyInboxMailActionHandler: InboxMailActionHandling {
    func perform(
        _ action: InboxMailAction,
        messageID: MessageID
    ) async throws -> InboxMailActionResult {
        throw PlainpostError.validationFailed(
            "This cached mailbox is read-only while the account is offline."
        )
    }
}

private struct InboxMailboxSnapshot: Sendable {
    /// The whole messages among the ids (`messages` and `messagesByThreadKey` hold headers without bodies).
    let readWhole: @Sendable ([MessageID]) -> [MessageSummary]
    let messages: [MessageSummary]
    let messagesByThreadKey: [String: [MessageSummary]]
    let threads: [MailThread]
    let accounts: [Account]
    let rows: [MessageRowModel]
    let sentRows: [MessageRowModel]
    let sidebarItems: [SidebarItemModel]
    let aiIndexStatus: AIIndexStatusModel
}

private final class RuntimeApprovalQueueService: ApprovalQueueHandling, @unchecked Sendable {
    private let store: SQLiteMailStore
    private let guiUser: Actor
    private let authenticator: LocalApprovalAuthenticating
    private let operationClient: any PlainpostOperationClientProtocol
    private let selectedAccountID: AccountID?
    private let requiresAccountScope: Bool
    /// Every Direct account's approvals, each reviewed through its own account.
    private let isDeviceWideDirect: Bool

    init(
        store: SQLiteMailStore,
        operationClient: any PlainpostOperationClientProtocol,
        selectedAccountID: AccountID?,
        requiresAccountScope: Bool,
        isDeviceWideDirect: Bool = false,
        authenticator: LocalApprovalAuthenticating = LocalApprovalAuthenticatorFactory.defaultAuthenticator(),
        guiUser: Actor = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)
    ) {
        self.store = store
        self.operationClient = operationClient
        self.selectedAccountID = selectedAccountID
        self.requiresAccountScope = requiresAccountScope
        self.isDeviceWideDirect = isDeviceWideDirect
        self.authenticator = authenticator
        self.guiUser = guiUser
    }

    func items() throws -> [ApprovalQueueItemModel] {
        let deviceDirect = isDeviceWideDirect ? DeviceMailScope.current(in: store).accountIDs : nil
        guard !requiresAccountScope || selectedAccountID != nil || deviceDirect != nil else { return [] }
        return try store.approvalQueueRequests.compactMap { request in
            let draft = try store.draft(id: request.draftID)
            if let deviceDirect {
                guard deviceDirect.contains(draft.accountID) else { return nil }
            } else {
                guard !requiresAccountScope || draft.accountID == selectedAccountID else { return nil }
            }
            return ApprovalQueueItemModel.make(
                request: request, draft: draft, requiresAuthentication: requiresAuthentication(for: request)
            )
        }
    }

    func approve(requestID: String, username: String, password: String) async throws {
        let request = try store.sendRequest(id: SendRequestID(requestID))
        let draft = try store.draft(id: request.draftID)
        try requireSelectedAccount(for: draft)
        try ApprovalExpiry.requireUnexpired(request)
        try await ApprovalQueueAuthentication.authorizeApproval(
            of: request, draftSubject: draft.subject, authenticator: authenticator)

        if let writer = store.coreMailWriter, !DeviceMailScope.isNodeOwner(draft.accountID, in: store) {
            // The device's writer core approves and delivers it (`DeliverApprovedSend`, P4-f1b).
            let sentMailbox = store.accounts.first { $0.id == draft.accountID }?.sentMailbox
            _ = try await writer.deliverApprovedSend(requestID: request.id, actorID: guiUser.id, sentMailbox: sentMailbox)
            MailStoreChangeSignal.post(scope: .mailbox)
            return
        }
        try await operationClient.approveSend(requestID: request.id, approvedBy: guiUser.id)
    }

    func deny(requestID: String, reason: String?) async throws {
        let request = try store.sendRequest(id: SendRequestID(requestID))
        let draft = try store.draft(id: request.draftID)
        try requireSelectedAccount(for: draft)
        if store.coreMailWriter != nil, !DeviceMailScope.isNodeOwner(draft.accountID, in: store) {
            // `DenySend` in the device's writer core (the store routes it), without a job.
            _ = try store.updateSendRequest(id: request.id, status: .denied, approvedBy: guiUser.id, approvedDraftHash: nil)
            MailStoreChangeSignal.post(scope: .mailbox)
            return
        }
        try await operationClient.denySend(requestID: request.id, deniedBy: guiUser.id)
    }

    private func requireSelectedAccount(for draft: Draft) throws {
        if isDeviceWideDirect {
            try DeviceMailScope.requireCurrentOwner(draft.accountID, expected: nil, in: store)
            return
        }
        guard requiresAccountScope else { return }
        guard let selectedAccountID, draft.accountID == selectedAccountID else {
            throw PlainpostError.permissionDenied("This approval belongs to another mail account.")
        }
        try store.requireDirectMailSource(accountID: selectedAccountID)
    }

    private func account(for draft: Draft) throws -> Account {
        if let account = store.accounts.first(where: { $0.id == draft.accountID }) {
            return account
        }
        if let account = store.accounts.first(where: { $0.email == draft.from }) {
            return account
        }
        throw PlainpostError.validationFailed("No configured account matches this draft.")
    }

    private func requiresAuthentication(for request: SendRequest) -> Bool {
        ApprovalQueueAuthentication.requiresAuthentication(request)
    }
}

enum DefaultNotificationSchedulerSelection: Equatable {
    case userNotifications
    case noop
}

func defaultNotificationSchedulerSelection(bundleURL: URL = Bundle.main.bundleURL) -> DefaultNotificationSchedulerSelection {
    bundleURL.pathExtension.lowercased() == "app" ? .userNotifications : .noop
}

private func makeNotificationScheduler() -> any LocalNotificationScheduling {
    guard defaultNotificationSchedulerSelection() == .userNotifications else {
        return NoopLocalNotificationScheduler()
    }

    #if canImport(UserNotifications)
    return UserNotificationsLocalScheduler()
    #else
    return NoopLocalNotificationScheduler()
    #endif
}

private struct UnconfiguredRuntimeSMTPClient: SMTPClientProtocol {
    func send(
        username: String,
        password: String,
        from: EmailAddress,
        to: [EmailAddress],
        data: String
    ) async throws {
        throw PlainpostError.validationFailed("SMTP delivery is not configured for this approval session.")
    }
}

private final class SelectedDirectComposerDraftHandler: ComposerDraftSessionHandling, @unchecked Sendable {
    let store: SQLiteMailStore
    let accountID: AccountID
    /// The Direct generation a save is checked against: the account's own current one, read at each save.
    private let generation: @Sendable () throws -> Int64
    let from: EmailAddress
    let actor: Actor
    private let draftIdentity = ComposerDraftIdentity()
    /// It reads and writes the store only: the composer saves off the main actor (R4 M3).
    var writesOffMainActor: Bool { true }

    init(
        store: SQLiteMailStore, accountID: AccountID, currentGeneration: @escaping @Sendable () throws -> Int64,
        from: EmailAddress, actor: Actor
    ) {
        self.store = store
        self.accountID = accountID
        self.generation = currentGeneration
        self.from = from
        self.actor = actor
    }

    func saveDraft(input: ComposerDraftInput) throws -> Draft {
        let session = draftIdentity.currentForSave(orCreate: { DraftID("drf_\(UUID().uuidString.lowercased())") })
        let draft = try ComposerDraftBuilder.makeDraft(
            input: input, id: session.id, accountID: accountID, from: from, actor: actor
        )
        _ = try draft.validated()
        // Against the revision this session last saved (#37): a save elsewhere since is a conflict, not overwritten.
        let saved = try store.createDirectDraft(
            draft, actor: actor, expectedDirectSourceGeneration: try generation(),
            revision: DraftRevisionCheck(baseRevision: session.baseRevision, sendLaterJobID: input.sendLaterJobID)
        )
        draftIdentity.record(revision: saved, for: draft.id)
        return draft
    }

    func beginNewDraftSession() {
        draftIdentity.reset()
    }

    func restoreDraftSession(draftID: String, revision: Int64?) {
        draftIdentity.restore(DraftID(draftID), revision: revision)
    }

    func discardDraft(draftID: String) throws {
        try store.requireDirectMailSource(accountID: accountID)
        let draft = try store.draft(id: DraftID(draftID))
        guard draft.accountID == accountID else {
            throw PlainpostError.permissionDenied("This draft belongs to another account.")
        }
        try store.deleteDraft(
            id: draft.id,
            expectedHash: draft.contentHash,
            actor: actor,
            requiredIDPrefix: "drf_",
            requiredCreatorID: actor.id
        )
        draftIdentity.reset(ifCurrent: draft.id)
    }
}

/// Keep my version after a server or Node conflict (#37): the composer's version saved with its base at the
/// conflict's revision (`SaveDraft.serverBase`, as `PlainpostCore.keepMyDraftVersion`), under the save's own source
/// fence, so the draft's next server save replaces that version and only that one.
extension SelectedDirectComposerDraftHandler: ComposerDraftConflictResolving {
    func keepMyVersion(input: ComposerDraftInput, draftID: String, over current: Int64) async throws -> Draft {
        try await Task.detached(priority: .userInitiated) { [self] in
            let draft = try ComposerDraftBuilder.makeDraft(
                input: input, id: DraftID(draftID), accountID: accountID, from: from, actor: actor
            )
            _ = try draft.validated()
            let saved = try store.createDirectDraft(
                draft, actor: actor, expectedDirectSourceGeneration: try generation(),
                revision: DraftRevisionCheck(serverBase: current)
            )
            draftIdentity.restore(draft.id, revision: nil)
            draftIdentity.record(revision: saved, for: draft.id)
            return draft
        }.value
    }
}

private struct AccountReadOnlyOperationClient: PlainpostOperationClientProtocol {
    private func rejected() -> PlainpostError {
        .validationFailed("This cached mailbox is read-only while the account is offline.")
    }

    func executeInboxSync(_ input: PlainpostInboxSyncInput) async throws -> PlainpostInboxSyncResult {
        throw rejected()
    }

    func executeAI(_ input: PlainpostAIOperationInput) async throws -> PlainpostAIOperationResult {
        throw rejected()
    }

    func enqueueIncrementalSmartInbox(_ input: PlainpostAIOperationInput) async throws {
        throw rejected()
    }

    func approveSend(requestID: SendRequestID, approvedBy: String) async throws {
        throw rejected()
    }

    func denySend(requestID: SendRequestID, deniedBy: String) async throws {
        throw rejected()
    }
}

#if os(macOS)
extension PlainpostAppRuntime {
    // Separate typed helpers keep the local API server construction cheap to
    // type-check under Swift 6.4.
    fileprivate static func localAPILastSync(store: SQLiteMailStore) -> @Sendable () -> Date? {
        { [store] in (try? store.lastSuccessfulMailboxSyncAt()) ?? nil }
    }

    /// The agent grants on this app's reader core, which the Local API's gate checks the browser extension against.
    fileprivate static func localAPIGrants(store: SQLiteMailStore) -> LocalAPIGrantGate.Grants {
        { [store] in
            let read: @Sendable (CoreAPIV1.Request) throws -> CoreAPIV1.Result = { try store.coreReads().call($0) }
            return try CoreAgentGrants(submit: { _ in throw CoreAgentGrants.Failure.unexpectedResult }, read: read).grants()
        }
    }

    /// The browser extension's reply: the service's, whose core sends it (or whose router hands a
    /// Sync Node account's to the Node), P4-g.
    fileprivate static func localAPIDeliveryService(
        store: SQLiteMailStore, runtime: LocalOperationRuntime?,
        serviceClient: any PlainpostServiceClientProtocol
    ) -> any BrowserReplyDelivering {
        PlainpostServiceBrowserReplyDeliveryAdapter(serviceClient: serviceClient)
    }
}
#endif

/// The device-wide runtime's search: every account `DeviceMailScope.current` lists, Direct accounts and Node-backed
/// ones in node or fallback mode (their mirrored mail). A store-wide index rebuild is deliberately unavailable from it.
private struct DirectSourceBoundMailSearchService: MailSearchService {
    let base: any MailSearchService
    let store: SQLiteMailStore
    /// Where a search records its hits as read, so actions on them are checked against the
    /// generation the search read.
    var readState: DeviceDirectReadState?

    func search(_ request: MailSearchRequest) async throws -> MailSearchResponse {
        let sources = DeviceMailScope.current(in: store)
        let result = try await base.search(try deviceWideRequest(request))
        if let readState, DeviceMailScope.current(in: store) == sources {
            readState.record(result.hits.map { hit in
                switch hit {
                case .conversation(let hit): (hit.bestMatchingMessageID, hit.accountID)
                case .message(let hit): (hit.messageID, hit.accountID)
                }
            }, sources: sources)
        }
        return result
    }

    func suggestions(_ request: MailSearchSuggestionRequest) async throws -> [MailSearchSuggestionSection] {
        try await base.suggestions(try deviceWideRequest(request))
    }

    /// A device-wide search covers the accounts it asks for, or all of them.
    private func deviceWideRequest(_ request: MailSearchRequest) throws -> MailSearchRequest {
        let accounts = try directAccounts(asked: request.scope.accountIDs)
        return MailSearchRequest(
            query: request.query,
            scope: MailSearchSelectionScope(accountIDs: Array(accounts), mailboxIDs: request.scope.mailboxIDs),
            mode: request.mode, limit: request.limit, cursor: request.cursor
        )
    }

    /// Suggestions draw on the same accounts as results.
    private func deviceWideRequest(_ request: MailSearchSuggestionRequest) throws -> MailSearchSuggestionRequest {
        let accounts = try directAccounts(asked: request.scope.accountIDs)
        return MailSearchSuggestionRequest(
            query: request.query,
            scope: MailSearchSelectionScope(accountIDs: Array(accounts), mailboxIDs: request.scope.mailboxIDs),
            recentQueries: request.recentQueries,
            activeRange: request.activeRange
        )
    }

    /// The accounts a device-wide request covers: those it asks for, or all of them. An
    /// empty scope means every account, so no account means no request.
    private func directAccounts(asked: [AccountID]) throws -> Set<AccountID> {
        let direct = DeviceMailScope.current(in: store).accountIDs
        let accounts = asked.isEmpty ? direct : Set(asked).intersection(direct)
        guard !accounts.isEmpty else {
            throw PlainpostError.permissionDenied("There is no mail account to search.")
        }
        return accounts
    }

    func indexState() async -> MailSearchIndexState {
        await base.indexState()
    }
}

@MainActor enum ProductionMessageLabelActionsFactory {
    /// `service` is the Mac service's core (`.some`, nil inside when the service client has no core channel); none
    /// writes straight to `store`.
    static func make(store: SQLiteMailStore, service: (any MailIntentTransport)?? = nil) -> MessageLabelActions {
        MessageLabelActions(snapshots: store, mutate: mutation(store: store, service: service))
    }

    /// The label write alone, for callers without a label menu: the person's `mail.label_add` or `mail.label_remove`
    /// on the Mac service's core (agent-actions slice 9), the only writer; straight to the store without a service.
    static func mutation(store: SQLiteMailStore, service: (any MailIntentTransport)?? = nil) -> MessageLabelActions.Mutation {
        guard let service else { return MessageLabelActions.assignmentMutation(store) }
        // The service without its core channel: nothing can make the change.
        guard let transport = service else { return { _, _, _ in throw PlainpostServiceClientError.serviceUnavailable } }
        let person = transport.personActions
        return { labelID, messageID, selected in
            try await person.setLabel(labelID, on: messageID.rawValue, add: selected)
        }
    }
}

/// What the device-wide runtime has listed: the latest inbox read's sources, and for each
/// message a list showed (inbox, folder or search), the account and source generation it was
/// read under. Shared with action handlers that run off the main actor.
final class DeviceDirectReadState: @unchecked Sendable {
    /// Lists record their rows as they read; past this many, older reads are dropped.
    static let messageLimit = 5_000
    private let lock = NSLock()
    private var sources: DeviceMailSources?
    private var reads: [MessageID: (owner: AccountID, generation: Int64)] = [:]
    private var accounts: [AccountID: Account] = [:]

    var value: DeviceMailSources? {
        get { lock.withLock { sources } }
        set { lock.withLock { sources = newValue } }
    }

    /// Records `rows` (message and its account) as read at `sources`, and the accounts a
    /// later per-row lookup names.
    func record(_ rows: [(MessageID, AccountID?)], sources: DeviceMailSources, accounts: [Account]? = nil) {
        lock.withLock {
            if reads.count + rows.count > Self.messageLimit { reads.removeAll(keepingCapacity: true) }
            for (messageID, owner) in rows {
                guard let owner, let generation = sources.generations[owner] else { continue }
                reads[messageID] = (owner, generation)
            }
            if let accounts {
                self.accounts = Dictionary(accounts.map { ($0.id, $0) }, uniquingKeysWith: { first, _ in first })
            }
        }
    }

    /// The generation `messageID` was listed at under `owner`; for a message no list showed,
    /// the latest inbox read's.
    func generation(for messageID: MessageID, owner: AccountID) -> Int64? {
        lock.withLock {
            if let read = reads[messageID], read.owner == owner { return read.generation }
            return sources?.generations[owner]
        }
    }

    func owner(of messageID: MessageID) -> AccountID? {
        lock.withLock { reads[messageID]?.owner }
    }

    func account(_ id: AccountID) -> Account? {
        lock.withLock { accounts[id] }
    }
}

/// A device-wide background sync pass in which one account failed; the other accounts
/// still synced.
public struct DirectSyncFailure: Error {
    public let accountID: AccountID
    public let underlying: Error
}

/// Which accounts' notifications a runtime resolves, and the opaque tokens and inbox scopes
/// it hands the notification layer: every account on the Mac, one selected account (Node or
/// Direct), or every Direct account on the device-wide iPhone runtime.
struct RuntimeNotificationScope: Sendable {
    let store: SQLiteMailStore
    let selectedAccountID: AccountID?
    let scopesLocalNotifications: Bool
    let hasNodeAuthority: Bool
    let isDeviceWideDirect: Bool

    func messageToken(for messageID: String) -> String? {
        guard scopesLocalNotifications else {
            return NotificationOpaqueIdentities.messageToken(for: messageID)
        }
        if isDeviceWideDirect {
            let sources = DeviceMailScope.current(in: store)
            guard let owner = store.accountID(forMessageID: MessageID(messageID)),
                  let generation = sources.generations[owner] else { return nil }
            let kind: AccountMailSourceKind = sources.nodeAccountIDs.contains(owner) ? .nodeBacked : .direct
            return NotificationOpaqueIdentities.messageToken(
                for: messageID, accountID: owner.rawValue,
                sourceKind: kind.rawValue, sourceGeneration: generation
            )
        }
        guard let selectedAccountID,
              store.accountID(forMessageID: MessageID(messageID)) == selectedAccountID,
              let source = try? store.mailSource(accountID: selectedAccountID) else { return nil }
        return NotificationOpaqueIdentities.messageToken(
            for: messageID,
            accountID: selectedAccountID.rawValue,
            sourceKind: source.kind.rawValue,
            sourceGeneration: source.generation
        )
    }

    func inboxScope(for rawAccountID: String) -> PlainpostNotificationInboxScope? {
        let accountID = AccountID(rawAccountID)
        if isDeviceWideDirect {
            guard DeviceMailScope.current(in: store).accountIDs.contains(accountID) else { return nil }
        } else if scopesLocalNotifications {
            guard accountID == selectedAccountID else {
                return nil
            }
            if hasNodeAuthority {
                guard let source = try? store.mailSource(accountID: accountID),
                      source.kind == .nodeBacked, source.mode == .node else { return nil }
            } else {
                guard (try? store.requireDirectMailSource(accountID: accountID)) != nil else { return nil }
            }
        }
        guard let account = store.accounts.first(where: { $0.id == accountID }),
              let messageIDs = try? store.mailboxListMessageIDs(
                  accountID: accountID,
                  inMailboxPath: "INBOX"
              ) else { return nil }
        return PlainpostNotificationInboxScope(
            accountID: rawAccountID,
            messageIDs: Set(messageIDs.map(\.rawValue)),
            accountIdentity: MailboxAccountIdentity(
                displayName: account.displayName.isEmpty
                    ? account.email.rawValue
                    : account.displayName,
                email: account.email.rawValue
            )
        )
    }
}

/// One account's drafts on the Mac: one draft id per message, saved through the store, and
/// deleted when From moves the message to another account.
private final class AccountComposerDraftHandler: ComposerDraftSessionHandling, @unchecked Sendable {
    let store: SQLiteMailStore
    let accountID: AccountID
    let from: EmailAddress
    let actor: Actor
    /// Throws when the account's source is no longer the one this composer saves for.
    private let requireCurrentSource: @Sendable () throws -> Void
    private let draftIdentity = ComposerDraftIdentity()
    /// It reads and writes the store only (on the Mac, the service's core over XPC): the composer
    /// saves off the main actor, so a slow round trip never stalls the window (R4 M3).
    var writesOffMainActor: Bool { true }

    init(
        store: SQLiteMailStore, accountID: AccountID, from: EmailAddress, actor: Actor,
        requireCurrentSource: @escaping @Sendable () throws -> Void = {}
    ) {
        self.store = store
        self.accountID = accountID
        self.from = from
        self.actor = actor
        self.requireCurrentSource = requireCurrentSource
    }

    func saveDraft(input: ComposerDraftInput) throws -> Draft {
        try requireCurrentSource()
        let session = draftIdentity.currentForSave(orCreate: { DraftID("drf_\(UUID().uuidString.lowercased())") })
        let draft = try ComposerDraftBuilder.makeDraft(
            input: input, id: session.id, accountID: accountID, from: from, actor: actor
        )
        _ = try draft.validated()
        // Saving again under a draft's id never moves it to another account.
        if let existing = try? store.draft(id: draft.id), existing.accountID != accountID {
            throw PlainpostError.permissionDenied("This draft belongs to another account.")
        }
        // Against the revision this session last saved (#37): a save elsewhere since is a conflict, not overwritten.
        let saved = try store.createDraft(
            draft, actor: actor, revision: DraftRevisionCheck(baseRevision: session.baseRevision, sendLaterJobID: input.sendLaterJobID))
        draftIdentity.record(revision: saved, for: draft.id)
        return draft
    }

    func beginNewDraftSession() {
        draftIdentity.reset()
    }

    func restoreDraftSession(draftID: String, revision: Int64?) {
        draftIdentity.restore(DraftID(draftID), revision: revision)
    }

    func discardDraft(draftID: String) throws {
        try requireCurrentSource()
        let draft = try store.draft(id: DraftID(draftID))
        guard draft.accountID == accountID else {
            throw PlainpostError.permissionDenied("This draft belongs to another account.")
        }
        try store.deleteDraft(
            id: draft.id,
            expectedHash: draft.contentHash,
            actor: actor,
            requiredIDPrefix: "drf_",
            requiredCreatorID: actor.id
        )
        draftIdentity.reset(ifCurrent: draft.id)
    }
}

/// Keep my version after a server or Node conflict (#37), as `SelectedDirectComposerDraftHandler`'s.
extension AccountComposerDraftHandler: ComposerDraftConflictResolving {
    func keepMyVersion(input: ComposerDraftInput, draftID: String, over current: Int64) async throws -> Draft {
        try await Task.detached(priority: .userInitiated) { [self] in
            try requireCurrentSource()
            let draft = try ComposerDraftBuilder.makeDraft(
                input: input, id: DraftID(draftID), accountID: accountID, from: from, actor: actor
            )
            _ = try draft.validated()
            if let existing = try? store.draft(id: draft.id), existing.accountID != accountID {
                throw PlainpostError.permissionDenied("This draft belongs to another account.")
            }
            let saved = try store.createDraft(draft, actor: actor, revision: DraftRevisionCheck(serverBase: current))
            draftIdentity.restore(draft.id, revision: nil)
            draftIdentity.record(revision: saved, for: draft.id)
            return draft
        }.value
    }
}

/// The device-wide runtime's sender: a Sync Node account's draft goes to the device's Node
/// (which saves it there and sends it), every other draft to the Direct sender.
private struct DeviceMailComposerSender: DirectComposerSending {
    let store: SQLiteMailStore
    let direct: any DirectComposerSending
    let nodeMail: (any DeviceNodeMailBridging)?

    func send(draft: Draft) async throws -> DirectComposerSendResult {
        guard DeviceMailScope.isNodeOwner(draft.accountID, in: store) else {
            return try await direct.send(draft: draft)
        }
        guard let nodeMail else {
            throw PlainpostError.validationFailed(DeviceNodeInboxMailActionHandler.unavailableMessage)
        }
        switch try await nodeMail.send(draft) {
        case let .failed(message):
            throw PlainpostError.validationFailed(message)
        case .confirmed:
            return DirectComposerSendResult(messageID: draft.id.rawValue, remoteSentCopyAppended: true)
        case .waitingForNode, .uncertain:
            return DirectComposerSendResult(messageID: draft.id.rawValue, remoteSentCopyAppended: false, isQueuedForSyncNode: true)
        }
    }
}

let newMailPushLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "new-mail-push")

/// The accounts a Sync Node pushes new-mail alerts for, read when an alert is due. Sources that don't read keep the
/// last answer, logged: an empty one would post a local alert for every new mail the Node pushes too. The last answer
/// misses only an account moved off its Node meanwhile, while the reads keep failing.
final class NewMailPushedAccounts: @unchecked Sendable {
    private let lock = NSLock()
    private var last: Set<AccountID> = []

    func accounts(pushedBy logicalMailboxIDs: Set<String>, sources: () throws -> [AccountMailSource]) -> Set<AccountID> {
        guard !logicalMailboxIDs.isEmpty else {
            lock.withLock { last = [] }
            return []
        }
        do {
            let found = PlainpostAppRuntime.accounts(pushedBy: logicalMailboxIDs, among: try sources())
            lock.withLock { last = found }
            return found
        } catch {
            newMailPushLogger.error("pushed_accounts_unreadable error=\(String(reflecting: error), privacy: .public)")
            return lock.withLock { last }
        }
    }
}

/// A set of strings read from any thread.
final class LockedStringSet: @unchecked Sendable {
    private let lock = NSLock()
    private var stored: Set<String> = []
    var value: Set<String> {
        get { lock.withLock { stored } }
        set { lock.withLock { stored = newValue } }
    }
}

/// A composer window's draft context, read off the main actor
/// (`PlainpostAppRuntime.composerSceneContext(for:)`).
public enum ComposerSceneContext: Sendable {
    case none
    case reply(ComposerReplyContext?)
    case replyAll(ComposerReplyContext?)
    case forward(ComposerForwardContext?, files: [MailAttachment])
    case sendAgain(ComposerSendAgainContext?, files: [MailAttachment])

    public static func sourceMessageID(of request: PlainpostComposerWindowRequest) -> String? {
        switch request {
        case .newMessage, .restore: nil
        case .reply(let id), .replyAll(let id), .forward(let id), .sendAgain(let id), .quickReply(let id, _),
             .replyDraftingWithAI(let id), .aiReply(let id, _, _), .aiReplyAll(let id, _): id
        }
    }
}

/// Reads a reply's source message and builds its composer contexts, under the guards every
/// selected-message read goes through. A value, so it reads on any thread.
struct ComposerSourceReader: Sendable {
    let store: SQLiteMailStore
    /// A Sync Node's copy of the message, from the runtime's memory; nil for Direct.
    let nodeMessage: MessageSummary??
    let isDeviceWideDirect: Bool
    let selectedAccountID: AccountID?
    let isNode: Bool

    func message(_ sourceMessageID: String) -> MessageSummary? {
        if isNode { return nodeMessage ?? nil }
        if isDeviceWideDirect {
            guard let owner = store.accountID(forMessageID: MessageID(sourceMessageID)),
                  (try? DeviceMailScope.requireCurrentOwner(owner, expected: nil, in: store)) != nil
            else { return nil }
        }
        return try? store.messageSummary(id: MessageID(sourceMessageID))
    }

    private var ownAddresses: Set<String> { Set(store.accounts.map { $0.email.rawValue.lowercased() }) }

    /// Whether a stored message is filed in its account's Sent folder, by the role the
    /// Mailboxes list gives it.
    private func isInSentFolder(_ message: MessageSummary) -> Bool {
        guard let accountID = store.accountID(forMessageID: message.id) else { return false }
        return store.isInSentFolder(message, accountID: accountID)
    }

    /// Reply or Reply All recipients for the user's own stored message; nil for anyone else's.
    private func ownReplyRecipients(_ message: MessageSummary, replyAll: Bool) -> (to: [EmailAddress], cc: [EmailAddress])? {
        let ownAddresses = ownAddresses
        guard ReplyAddressPolicy.isOwnMessage(
            sender: message.from, ownAddresses: ownAddresses, inSentFolder: isInSentFolder(message)
        ) else { return nil }
        return ReplyAddressPolicy.ownMessageRecipients(
            replyAll: replyAll, to: message.to, cc: message.cc, ownAddresses: ownAddresses
        )
    }

    func replyContext(_ sourceMessageID: String, recipient: String?) -> ComposerReplyContext? {
        guard let message = message(sourceMessageID) else { return nil }
        let own = recipient == nil ? ownReplyRecipients(message, replyAll: false) : nil
        let resolvedRecipient = recipient
            ?? own?.to.map(\.rawValue).joined(separator: ", ")
            ?? ReplyAddressPolicy.recipient(replyTo: message.replyTo, from: message.from)?.rawValue
        guard let resolvedRecipient else { return nil }
        return ComposerReplyContext(
            sourceThreadID: message.threadID,
            sourceMessageID: message.id,
            rfcMessageID: message.rfcMessageID,
            sourceInReplyTo: message.inReplyTo,
            references: message.references,
            recipient: resolvedRecipient,
            subject: message.subject,
            senderName: message.fromDisplayName ?? message.from.rawValue,
            dateLabel: MailTimestampFormatter.quoteLabel(for: message.sentAt),
            quotedBody: EmailBodyRenderer.quotableText(message.body, html: message.bodyHTML)
        )
    }

    func replyAllContext(_ sourceMessageID: String) -> ComposerReplyContext? {
        guard let message = message(sourceMessageID) else { return nil }
        let recipients = ownReplyRecipients(message, replyAll: true).map {
            (to: $0.to.map(\.rawValue).joined(separator: ", "), cc: $0.cc.map(\.rawValue))
        } ?? ComposeCoordinator.replyAllRecipients(
            sender: message.from.rawValue,
            replyTo: message.replyTo?.rawValue,
            to: message.to.map(\.rawValue),
            cc: message.cc.map(\.rawValue),
            ownAddresses: ownAddresses
        )
        return ComposerReplyContext(
            sourceThreadID: message.threadID,
            sourceMessageID: message.id,
            rfcMessageID: message.rfcMessageID,
            sourceInReplyTo: message.inReplyTo,
            references: message.references,
            recipient: recipients.to,
            subject: message.subject,
            senderName: message.fromDisplayName ?? message.from.rawValue,
            dateLabel: MailTimestampFormatter.quoteLabel(for: message.sentAt),
            quotedBody: EmailBodyRenderer.quotableText(message.body, html: message.bodyHTML),
            cc: recipients.cc
        )
    }

    func forwardContext(_ sourceMessageID: String) -> ComposerForwardContext? {
        guard let message = message(sourceMessageID) else { return nil }
        return ComposeCoordinator.forwardContext(
            sourceMessageID: message.id.rawValue,
            subject: message.subject,
            senderDisplayName: message.fromDisplayName,
            sender: message.from.rawValue,
            dateLabel: MailTimestampFormatter.quoteLabel(for: message.sentAt),
            quotedBody: EmailBodyRenderer.quotableText(message.body, html: message.bodyHTML)
        )
    }

    func sendAgainContext(_ sourceMessageID: String) -> ComposerSendAgainContext? {
        guard let message = message(sourceMessageID) else { return nil }
        let isOwn = ReplyAddressPolicy.isOwnMessage(
            sender: message.from, ownAddresses: ownAddresses, inSentFolder: isInSentFolder(message)
        )
        return ComposerSendAgainContext(
            sourceMessageID: message.id, to: message.to.map(\.rawValue), cc: message.cc.map(\.rawValue),
            bcc: isOwn ? message.bcc.map(\.rawValue) : [], subject: message.subject, body: message.body
        )
    }

    func attachmentSources(_ messageID: String) -> [MailAttachment] {
        guard let message = message(messageID) else { return [] }
        if isNode { return message.attachments }
        let source = CoreInboxProjectionSource(store: store, accountID: selectedAccountID)
        return (try? source.attachments(for: message)) ?? []
    }

    func sceneContext(for request: PlainpostComposerWindowRequest, sourceMessageID: String) -> ComposerSceneContext {
        switch request {
        case .newMessage, .restore: .none
        case .reply, .quickReply, .replyDraftingWithAI: .reply(replyContext(sourceMessageID, recipient: nil))
        case let .aiReply(_, _, recipient): .reply(replyContext(sourceMessageID, recipient: recipient))
        case .replyAll, .aiReplyAll: .replyAll(replyAllContext(sourceMessageID))
        case .forward:
            .forward(forwardContext(sourceMessageID), files: attachmentSources(sourceMessageID))
        case .sendAgain:
            .sendAgain(sendAgainContext(sourceMessageID), files: attachmentSources(sourceMessageID))
        }
    }
}

#if DEBUG && os(macOS)
/// The seeded-store Debug launch (`PLAINPOST_SEEDED_STORE=1`): the Mac's runtime over a
/// temporary store, with an in-process stand-in for PlainpostService. The packaged helper,
/// the browser host, Notification Center and the installed app's data are never reached.
extension PlainpostAppRuntime {
    public convenience init(
        debugSeededStoreAt databaseURL: URL,
        serviceClient: any PlainpostServiceClientProtocol,
        followUpAccount: AccountID? = nil
    ) throws {
        try self.init(
            configuration: PlainpostAppRuntimeConfiguration(databaseURL: databaseURL, serviceClient: serviceClient),
            notificationScheduler: NoopLocalNotificationScheduler(),
            aiOperationClientFactory: nil,
            operationWorkerSignal: NoopOperationWorkerSignal(),
            undoSendSleep: { try await Task.sleep(for: $0) },
            browserNativeHostStartup: { _ in },
            macNewMailDeliveryFactory: { _ in DebugSeededStoreNewMailDelivery() }
        )
        scheduledMail = DebugSeededScheduledMail(followUpAccount: followUpAccount)
        // The seeded accounts' servers are stand-ins (`DebugSeededServiceClient` answers their sends): their
        // Undo Send stays the app's send, never a job the seeded core would try to deliver.
        undoSendCoordinator.directJobs = nil
    }
}

/// Reminders in a seeded store: jobs live in memory, and nothing ever comes due. It stands in for the core's routed
/// scheduling (`CoreScheduledMailClient`) for the seeded Node account, whose Node is a fixture.
private actor DebugSeededScheduledMail: ScheduledMailClient {
    private var jobs: [String: ScheduledMailJob] = [:]
    private var owners: [String: AccountID] = [:]

    /// Two follow-ups for the Reminders view: one waiting, one past due with no reply.
    init(followUpAccount: AccountID? = nil) {
        guard let followUpAccount else { return }
        let now = Date()
        for (id, subject, to, due) in [("seed-followup-due", "Contract renewal", "jordan@acme.example", true),
                                       ("seed-followup-pending", "Pilot numbers", "kim@globex.example", false)] {
            let payload = FollowUpPayload(followUpID: id, draftID: id, alerts: true, sent: true, to: [to], subject: subject, due: due)
            jobs[id] = ScheduledMailJob(jobID: id, dueAt: now.addingTimeInterval(due ? -3_600 : 2 * 86_400), content: .followUp(payload),
                                        state: "scheduled")
            owners[id] = followUpAccount
        }
    }

    func schedule(jobID: String, content: ScheduledMailContent, dueAt: Date, accountID: AccountID) async throws {
        jobs[jobID] = ScheduledMailJob(jobID: jobID, dueAt: dueAt, content: content, state: "scheduled")
        owners[jobID] = accountID
    }

    func update(jobID: String, kind: NodeScheduledJobKind, dueAt: Date?, content: ScheduledMailContent?, accountID: AccountID) async throws {
        guard let job = jobs[jobID] else { return }
        // A reminder taken back returns at once.
        let isDue = (dueAt ?? job.dueAt) <= Date()
        jobs[jobID] = ScheduledMailJob(jobID: jobID, dueAt: dueAt ?? job.dueAt, content: content ?? job.content,
                                       state: isDue ? "done" : "scheduled")
    }

    func cancel(jobID: String, kind: NodeScheduledJobKind, accountID: AccountID) async throws { jobs[jobID] = nil }

    func jobs(kind: NodeScheduledJobKind, accountID: AccountID) async throws -> [ScheduledMailJob] {
        jobs.values.filter { $0.kind == kind && owners[$0.jobID] == accountID }.sorted { $0.dueAt < $1.dueAt }
    }
}

/// New mail never arrives in a seeded store, and nothing is posted to Notification Center.
private struct DebugSeededStoreNewMailDelivery: MacNewMailDelivering {
    func start() async {}
    func stop() async {}
    func deliverPending(maxWait: Duration) async {}
}
#endif

public extension View {
    /// Settings › Calendars in the Settings window saves to this runtime's calendar records.
    func plainpostCalendarRecords(of runtime: PlainpostAppRuntime) -> some View {
        environment(\.plainpostCalendarRecordStores, runtime.calendarRecordStores)
    }
}

extension PlainpostAppRuntime {
    /// The Mac app opens an unread message as the person: one `mail.mark_read` `PerformAction` (`human` on `ui`) on
    /// the service's writer core over the core channel (agent-actions section 16, which retired the typed `markRead`
    /// operation); the core decides it and routes it Direct (the intent and the flag) or to the Sync Node, so the app
    /// writes neither the message nor a flag job itself. No undo entry: opening isn't an action to take back.
    nonisolated static func serviceCoreOpen(
        store: SQLiteMailStore, serviceClient: any PlainpostServiceClientProtocol
    ) -> MessageOpeningService.Open {
        serviceCoreOpen(store: store, transport: serviceMailIntentTransport(serviceClient: serviceClient, store: store))
    }

    /// The same over `transport` (nil: no core channel, and an unread message can't be marked).
    nonisolated static func serviceCoreOpen(
        store: SQLiteMailStore, transport: (any MailIntentTransport)?
    ) -> MessageOpeningService.Open {
        { messageID in
            guard let message = try store.messageSummary(id: messageID), !message.isDeleted else {
                throw PlainpostError.notFound("Message not found.")
            }
            guard !message.isSeen else { return message }
            guard let transport else { throw PlainpostServiceClientError.serviceUnavailable }
            try await markOpenedMessageRead(messageID, actions: transport.personActions)
            return try store.messageSummary(id: messageID) ?? message
        }
    }

    /// The person opened an unread message, on either app: one `mail.mark_read` `PerformAction` (`human` on `ui`) on
    /// the writer core, no undo entry. The core journals it store-first and shows it read at once whatever the
    /// account's source, so a read still on its way (a Sync Node away or not connected here, a server not reached) is
    /// done here and the journal's to retry. Throws only what the core refused, with the words the person reads: a
    /// source that moved on since the list read the account (#75), or the core's own reason.
    nonisolated static func markOpenedMessageRead(_ messageID: MessageID, actions: PersonMailActions) async throws {
        let outcome = await actions.perform(.markRead, messageIDs: [messageID.rawValue], shownIn: nil)
        if case .failed(let text, _)? = outcome.outcomes[messageID.rawValue] {
            throw PlainpostError.validationFailed(text)
        }
        MailStoreChangeSignal.post(scope: .mailbox)
    }

    /// Opening a message in a cached read-only runtime (or one with no service): it reads the
    /// message and changes nothing.
    nonisolated static func readOnlyOpen(store: SQLiteMailStore) -> MessageOpeningService.Open {
        { messageID in
            guard let message = try store.messageSummary(id: messageID), !message.isDeleted else {
                throw PlainpostError.notFound("Message not found.")
            }
            return message
        }
    }
}
