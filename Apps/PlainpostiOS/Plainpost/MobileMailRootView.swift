import os
import Combine
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostCoreBridge
import PlainpostDB
import PlainpostNodeTransport
import PlainpostUI
import SwiftUI
import PlainpostOperations

enum MobileDirectSyncRetryPolicy {
    static let waitingDelay: Duration = .seconds(12)

    static func message(isPending: Bool, elapsed: Duration) -> String? {
        guard isPending, elapsed >= waitingDelay else { return nil }
        return "Mail sync is still in progress."
    }
}

private struct MobileHistoryProgress {
    let mailboxPath: String
    let downloaded: Int
    let estimatedTotal: Int?
}

struct MobileMailRootView: View {
    @StateObject private var model: MobileMailRuntimeModel
    /// The Node-account page (Batch 5): Set Up a Sync Node, Join with a Code, and the page
    /// of a device whose Sync Node is its account.
    @Environment(\.plainpostNodeAccountPage) private var nodeAccountPage
    /// A notification tap waiting for the unsaved composer.
    @ObservedObject private var notificationTaps = MobileNotificationTapGate.shared
    /// Notification taps still being resolved: the banner says the message is opening.
    @State private var openingNotifications = 0
    /// The iPhone's page over the mail while a tapped notification's message opens.
    @State private var notificationOpening: NotificationOpening?
    @State private var notificationOpenTask: Task<Void, Never>?
    @State private var pendingLocalAccountID: AccountID?
    @State private var routedLocalAccountID: AccountID?
    @State private var localMonitorTask: Task<Void, Never>?
    /// Starts and stops the device's Sync Node mail in order, so a quick background and return
    /// never leaves it stopped.
    @State private var nodeMailLifecycle: Task<Void, Never>?
    @State private var localSyncTask: Task<Void, Never>?
    @State private var localSyncRequestID: UUID?
    @State private var historySyncTask: Task<Void, Never>?
    @State private var localSyncStalledTask: Task<Void, Never>?
    @State private var localSyncFailure: String?
    @State private var localSyncNotice: String?
    @State private var localSyncing = false
    @State private var completeHistoryEnabled = false
    @State private var historyProgress: MobileHistoryProgress?
    @State private var historyDownloadStatus: String?
    @State private var historyRequestStartedAt: Date?
    /// The account whose complete history the user last asked for; its page shows progress.
    @State private var historyAccountID: AccountID?
    /// The account the current sync failure is about, named in the Activity row.
    @State private var localSyncFailureAccountID: AccountID?
    @State private var activeDirectRuntimeID: ObjectIdentifier?
    /// The runtime's accounts, read when the runtime or the account set changes: the host
    /// values derived from them are compared on every body pass, which must not open SQLite.
    @State private var runtimeAccounts: [Account] = []
    /// The store split waits for sends to finish (P4-f0): the same strip as the Mac's.
    @State private var storeUpdateNotice: MailStoreUpdateNotice?
    @Environment(\.scenePhase) private var scenePhase
    @AppStorage(AppearancePreference.storageKey) private var appearanceSetting = AppearancePreference.system.rawValue
    @StateObject private var mobileEnvironment = MobileMailEnvironment()
    /// Why the mail is read-only, or nil while it's writable.
    let readOnlyReason: MobileReadOnlyReason?
    var readOnly: Bool { readOnlyReason != nil }
    let route: MobileMailRoute
    let onLocalAccountSetupConnected: (AccountID) -> Void
    let onLocalAccountSwitchBlockedChanged: (Bool) -> Void
    let contactDirectory: ContactDirectoryModel?
    /// Settings ▸ account page's "Sync this account with Plainpost Sync", when the route offers it.
    let useSyncNodeForAccount: (@MainActor (AccountID) -> Void)?
    /// The Sync Node page's "Move All Accounts to Sync Node", when the route offers it.
    let syncNodeAccountMove: SyncNodeAccountMoveModel?
    /// Sign In Again for a Gmail account the Sync Node can't sign in to.
    let syncNodeSignInAgain: SyncNodeSignInAgainModel?
    /// Turning on Plainpost Sync and its start-over banner.
    let plainpostSync: PlainpostSyncModel?
    /// This device's Node account: the calendar's way in.
    let deviceAccount: DeviceAccountModel?

    /// iPhone runs the native shell in every orientation; iPad keeps the split-view root.
    static func usesMobileShell(idiom: UIUserInterfaceIdiom) -> Bool { idiom == .phone }
    /// The undo window for archive and delete on iPhone (O2 b): the change leaves after it.
    static let mobileCommitDelay: Duration = .seconds(4)
    private var usesMobileShell: Bool { Self.usesMobileShell(idiom: UIDevice.current.userInterfaceIdiom) }

    init(
        readOnlyReason: MobileReadOnlyReason?,
        route: MobileMailRoute = .localSetup,
        localLaunchModel: MobileLocalMailLaunchModel = MobileLocalMailLaunchModel(),
        contactDirectory: ContactDirectoryModel? = nil,
        useSyncNodeForAccount: (@MainActor (AccountID) -> Void)? = nil,
        syncNodeAccountMove: SyncNodeAccountMoveModel? = nil,
        syncNodeSignInAgain: SyncNodeSignInAgainModel? = nil,
        plainpostSync: PlainpostSyncModel? = nil,
        deviceAccount: DeviceAccountModel? = nil,
        onLocalAccountSetupConnected: @escaping (AccountID) -> Void = { _ in },
        onLocalAccountSwitchBlockedChanged: @escaping (Bool) -> Void = { _ in }
    ) {
        _model = StateObject(wrappedValue: MobileMailRuntimeModel(localLaunchModel: localLaunchModel))
        self.readOnlyReason = readOnlyReason
        self.route = route
        self.onLocalAccountSetupConnected = onLocalAccountSetupConnected
        self.onLocalAccountSwitchBlockedChanged = onLocalAccountSwitchBlockedChanged
        self.contactDirectory = contactDirectory
        self.useSyncNodeForAccount = useSyncNodeForAccount
        self.syncNodeAccountMove = syncNodeAccountMove
        self.syncNodeSignInAgain = syncNodeSignInAgain
        self.plainpostSync = plainpostSync
        self.deviceAccount = deviceAccount
    }

    var body: some View {
        VStack(spacing: 0) {
            accountChrome
            if !usesMobileShell, let storeUpdateNotice {
                MailStoreUpdateNoticeStrip(storeUpdateNotice, dismiss: dismissStoreUpdateNotice)
            }
            if isDirectMailRoute, !readOnly, !usesMobileShell, let localSyncFailure {
                AppShellStatusStrip(.notice(.warning), message: localSyncFailure) {
                    Button("Retry sync") { retryDirectMail() }
                        .buttonStyle(.plainpost(.secondary, size: .small))
                        .accessibilityIdentifier("direct-mail.retry-sync")
                }
            }
            if isDirectMailRoute, !readOnly, !completeHistoryEnabled, !usesMobileShell, let localSyncNotice {
                AppShellStatusStrip(.working, message: localSyncNotice)
            }
            mailContent
        }
        .plainpostSyncTurnOn(settingsHost.plainpostSync)
        .preferredColorScheme(AppearancePreference(storedValue: appearanceSetting).colorScheme)
        .modifier(MobileOnboardingCoverIfPhone(usesMobileShell: usesMobileShell, environment: mobileEnvironment, nodeAccountPage: nodeAccountPage, settingsHost: settingsHost))
        .task(id: preparationTaskIdentity) {
            launchTimingLogger.info("mail_root_prepare runtime=\(model.runtime != nil, privacy: .public)")
            await model.prepare(
                readOnly: readOnly,
                route: route,
                // There is no account switch: one runtime serves every account.
                isUserAccountSwitch: false,
                isAccountListed: { _ in true },
                // Right before the swap, after any wait on a send: an archive or delete started
                // while the switch waited reaches the core with the runtime that shows it.
                beforeReplacing: { await mobileEnvironment.settleStartedActions() }
            )
        }
        // Local setup's first account brings a new runtime: onboarding's next page waits for it.
        .onChange(of: isLocalSetupRoute, initial: true) { _, isLocalSetup in
            mobileEnvironment.onboarding.replacesRuntimeOnAccountAdded = isLocalSetup
        }
        .onChange(of: model.failure) { _, failure in
            if failure != nil { mobileEnvironment.onboarding.runtimeSwapEnded() }
        }
        .onChange(of: model.runtimeGeneration) { _, _ in
            restartDirectMailLifecycle()
            // A switch replaces the runtime without changing the account count.
            refreshRuntimeAccounts()
        }
        .onChange(of: model.runtimeGeneration, initial: true) { _, _ in
            storeUpdateNotice = model.runtime?.mailStoreUpdateNotice
        }
        .onReceive(MailStoreChangeSignal.mainThreadChanges) { scope in
            // Only while it shows: once the old file's drafts are back it goes.
            if storeUpdateNotice != nil { storeUpdateNotice = model.runtime?.mailStoreUpdateNotice }
            if scope == .accounts || scope == .all {
                Task { @MainActor in
                    refreshRuntimeAccounts()
                    refreshNewMailPushedMailboxes()
                }
            }
            guard scope == .operations else { return }
            Task { @MainActor in
                if let runtime = model.runtime, isDirectMailRoute {
                    refreshCompleteHistoryStatus(runtime)
                }
            }
        }
        .task { await runUITestNotificationTap() }
        .task { installSimulatorNotificationFixtures() }
        .onChange(of: Self.mobileSyncActionKey(route: route, readOnly: readOnly, scenePhase: scenePhase), initial: true) { _, _ in
            // The action captures this view's route, read-only state and scene phase, and the
            // view outlives changes to all three (local setup becomes Direct in place).
            configureMobileEnvironment()
        }
        .onChange(of: readOnlyReason, initial: true) { _, reason in
            mobileEnvironment.readOnlyReason = reason
        }
        .onChange(of: mobileBannerKey, initial: true) { _, key in
            mobileEnvironment.banner = key == Self.noMobileBannerKey ? nil : AnyView(mobileBannerContent)
            #if DEBUG
            if ProcessInfo.processInfo.environment["PLAINPOST_UI_TEST_BANNER"] == "1" {
                mobileEnvironment.banner = AnyView(Text("Test banner").frame(maxWidth: .infinity).padding(6).background(.bar).accessibilityIdentifier("mail-account.test-banner"))
            }
            #endif
        }
        // The Sync Node's push is the alert for its mailboxes' mail: the runtime posts none of
        // its own for them, in node mode or fallback.
        .onReceive(NotificationCenter.default.publisher(for: .plainpostNodeAccountPushChanged)) { _ in
            refreshNewMailPushedMailboxes()
        }
        .onChange(of: model.runtimeGeneration, initial: true) { _, _ in
            refreshNewMailPushedMailboxes()
        }
        .onChange(of: currentHostActivities, initial: true) { _, activities in
            // The shell lists these in Mailboxes' Activity section; a failure also heads the list.
            mobileEnvironment.hostActivities = activities
        }
        .onChange(of: accountCount, initial: true) { _, _ in
            mobileEnvironment.fromAddress = fromAddress
        }
        .onChange(of: model.hasUnsavedComposer, initial: true) { _, unsaved in
            // A notification tap waits for an unsaved composer.
            notificationTaps.setComposerHasUnsavedChanges(unsaved)
            #if DEBUG
            // UI acceptance: a notification arrives the moment the draft has unsaved changes.
            if unsaved, ProcessInfo.processInfo.environment["PLAINPOST_UI_TEST_NOTIFICATION_TAP_WHILE_COMPOSING"] == "1" {
                notificationTaps.handle(MobileNotificationOpenRequest(token: "ui-test", logicalMailboxID: nil))
            }
            #endif
            onLocalAccountSwitchBlockedChanged(MobileLocalAccountSwitchPolicy.isBlocked(
                hasUnsavedComposer: unsaved, isSendPending: model.isSendPending
            ))
            mobileEnvironment.fromAddress = fromAddress
            releaseCompletedLocalSetupIfSafe()
        }
        .onChange(of: model.isSendPending, initial: true) { _, pending in
            onLocalAccountSwitchBlockedChanged(MobileLocalAccountSwitchPolicy.isBlocked(
                hasUnsavedComposer: model.hasUnsavedComposer, isSendPending: pending
            ))
            mobileEnvironment.fromAddress = fromAddress
            releaseCompletedLocalSetupIfSafe()
        }
        .onDisappear {
            cancelDirectMailLifecycle()
            notificationTaps.setComposerHasUnsavedChanges(false)
        }
        .onChange(of: scenePhase, initial: true) { _, phase in
            // The core returns freed memory to the system in the background (Spec A, A5/A9).
            switch phase {
            case .active: PlainpostCoreRuntime.current?.lifecycle(.foreground)
            case .background: PlainpostCoreRuntime.current?.lifecycle(.background)
            default: break
            }
            if phase == .active { restartDirectMailLifecycle() }
            else { cancelDirectMailLifecycle() }
            if phase == .active { refreshNewMailPushedMailboxes() }
        }
        .task {
            // A tap that launched the app was posted before this screen listened.
            guard let pending = MobileNotificationTaps.pending else { return }
            NotificationCenter.default.post(name: .plainpostOpenNotification, object: pending)
        }
        .onReceive(NotificationCenter.default.publisher(for: .plainpostOpenNotification)) { notification in
            guard let request = notification.object as? MobileNotificationOpenRequest else { return }
            MobileNotificationTaps.pending = nil
            // A newer tap replaces an open still under way.
            notificationOpenTask?.cancel()
            let opening = NotificationOpening(preview: request.preview)
            if usesMobileShell { notificationOpening = opening }
            notificationOpenTask = Task { @MainActor in
                openingNotifications += 1
                defer {
                    openingNotifications -= 1
                    if notificationOpening?.id == opening.id {
                        withAnimation(.easeOut(duration: 0.2)) { notificationOpening = nil }
                    }
                }
                let started = ContinuousClock.now
                func elapsed() -> String { started.duration(to: .now).formatted(.units(allowed: [.milliseconds])) }
                notificationOpenLogger.error("notification_open_started runtime=\(model.runtime != nil, privacy: .public)")
                // The open rebuilds the mail root (`.id` below). An archive or delete still on its
                // way to the core gets there first (the core holds it from then, window or not).
                await mobileEnvironment.settleStartedActions()
                // A newer tap, or Back on the opening page, gave up on this open.
                guard !Task.isCancelled else { return }
                // One runtime serves every account: the message opens in place, whichever
                // account it came to, with no switch.
                let openToken = model.beginNotificationOpen()
                for _ in 0..<40 where model.runtime == nil && !Task.isCancelled {
                    try? await Task.sleep(for: .milliseconds(50))
                    await Task.yield()
                }
                guard !Task.isCancelled else { return }
                guard let runtime = model.runtime else {
                    notificationOpenLogger.error("notification_open_no_runtime elapsed=\(elapsed(), privacy: .public)")
                    model.finishNotificationOpen(.allInboxes, token: openToken, resolvedBy: nil)
                    return
                }
                notificationOpenLogger.error("notification_open_runtime_ready elapsed=\(elapsed(), privacy: .public)")
                let hint = request.logicalMailboxID.map { AccountWireCodec.encodeBase64URL($0.rawValue) }
                // On the runtime on screen: one that replaced `runtime` while the open waited answers again, within the
                // same overall wait.
                let resolved = await model.resolveNotificationOpen(until: .now + runtime.notificationMirrorCap) { current, deadline in
                    await current.resolveNotificationOpen(request.token, logicalMailboxHint: hint, waitingUntil: deadline)
                }
                let destination = resolved?.destination ?? .allInboxes
                let resolver = resolved?.resolvedBy ?? runtime
                notificationOpenLogger.error("notification_open_resolved destination=\(String(describing: destination).prefix(24), privacy: .public) elapsed=\(elapsed(), privacy: .public)")
                // Back on the opening page gave up on this open.
                guard !Task.isCancelled else { return }
                if usesMobileShell, model.isCurrentNotificationOpen(token: openToken, resolvedBy: resolver),
                   let inPlace = Self.inPlaceNotificationMessage(destination),
                   // Under the opening page, which then fades to show the message in place.
                   Self.withoutAnimation({ mobileEnvironment.openNotificationMessage(inPlace.messageID) }) {
                    // The shell on screen shows it: no rebuild, so its lists and the mirror keep going.
                    if let notice = Self.notificationOpenNotice(destination) { mobileEnvironment.notice = notice }
                    return
                }
                model.finishNotificationOpen(destination, token: openToken, resolvedBy: resolver)
                if let notice = Self.notificationOpenNotice(destination) { mobileEnvironment.notice = notice }
            }
        }
        .id(model.notificationOpen.map { String(describing: $0.destination) } ?? "plainpost-mail-root")
    }

    private var preparationTaskIdentity: String {
        Self.preparationTaskIdentity(route: route, readOnly: readOnly)
    }

    static func preparationTaskIdentity(route: MobileMailRoute, readOnly: Bool) -> String {
        switch route {
        case .localSetup: return "local-setup-\(readOnly)"
        case .allDirect: return "all-direct-\(readOnly)"
        case .nodeUnavailable(let id): return "node-unavailable-\(id.rawValue)-\(readOnly)"
        }
    }

    private var isDirectMailRoute: Bool {
        if case .allDirect = route { return true }
        return false
    }

    private var isLocalSetupRoute: Bool {
        if case .localSetup = route { return true }
        return false
    }

    private func refreshCompleteHistoryStatus(_ runtime: PlainpostAppRuntime) {
        guard let accountID = historyAccountID else {
            completeHistoryEnabled = false
            historyProgress = nil
            return
        }
        completeHistoryEnabled = (try? runtime.store.syncPreferences(accountID: accountID).downloadCompleteHistory) == true
        let latest = try? runtime.store.mailboxSyncStatuses(accountID: accountID)
            .filter { $0.phase.rawValue == "backfill" && !$0.complete }
            .max(by: { $0.updatedAt < $1.updatedAt })
        historyProgress = completeHistoryEnabled
            ? latest.map { MobileHistoryProgress(
                mailboxPath: $0.mailboxPath,
                downloaded: $0.downloaded,
                estimatedTotal: $0.estimatedTotal
            ) }
            : nil
        if historySyncTask != nil, let latest,
           let historyRequestStartedAt, latest.updatedAt >= historyRequestStartedAt,
           let historyProgress {
            historyDownloadStatus = DownloadProgressText.text(
                downloaded: historyProgress.downloaded,
                estimatedTotal: historyProgress.estimatedTotal
            )
        }
    }

    /// The device's Sync Node mail and its new-mail alerts run while the app is in the
    /// foreground; in the background, `MobileBackgroundMailRefresh` passes run on this runtime.
    private func setForegroundMailWork(running: Bool) {
        guard let runtime = model.runtime else { return }
        if running { MobileBackgroundMailRefresh.shared.activeRuntime = runtime }
        let previous = nodeMailLifecycle
        nodeMailLifecycle = Task { @MainActor in
            await previous?.value
            if running {
                await runtime.startDeviceNodeMail()
                await runtime.startNewMailAlerts()
            } else {
                await runtime.stopNewMailAlerts()
                await runtime.stopDeviceNodeMail()
            }
        }
    }

    /// Stops the Direct accounts' sync; the device's Sync Node mail stops too unless `keepsNodeMail` (it keeps running,
    /// so a pass in flight isn't cancelled: on a phone with no account yet that pass is what brings them in).
    private func cancelDirectMailLifecycle(keepsNodeMail: Bool = false) {
        setForegroundMailWork(running: keepsNodeMail)
        localMonitorTask?.cancel()
        localMonitorTask = nil
        localSyncTask?.cancel()
        localSyncTask = nil
        localSyncRequestID = nil
        historySyncTask?.cancel()
        historySyncTask = nil
        historyDownloadStatus = nil
        historyRequestStartedAt = nil
        localSyncStalledTask?.cancel()
        localSyncStalledTask = nil
        localSyncing = false
        localSyncNotice = nil
        historyProgress = nil
        activeDirectRuntimeID = nil
    }

    /// Simulator check of the notification extension's sender photo
    /// (`NotificationAvatarSimulatorFixture`); nothing unless asked for, never on a device.
    private func installSimulatorNotificationFixtures() {
        #if DEBUG && targetEnvironment(simulator)
        NotificationAvatarSimulatorFixture.installIfRequested()
        #endif
    }

    /// UI acceptance: a push tap for the Sync Node message named by
    /// `PLAINPOST_UI_TEST_NOTIFICATION_TAP_NODE_MESSAGE`, once the mirror has it ("missing"
    /// taps one this device never had, once the mail has opened).
    private func runUITestNotificationTap() async {
        #if DEBUG
        guard let nodeMessageID = ProcessInfo.processInfo.environment["PLAINPOST_UI_TEST_NOTIFICATION_TAP_NODE_MESSAGE"],
              !Self.uiTestNotificationTapped else { return }
        // A tap that arrives while the user is elsewhere in the app.
        if let delay = ProcessInfo.processInfo.environment["PLAINPOST_UI_TEST_NOTIFICATION_TAP_DELAY_S"].flatMap(Double.init) {
            try? await Task.sleep(for: .seconds(delay))
        }
        let token = NotificationOpaqueIdentities.messageToken(for: nodeMessageID)
        for _ in 0..<240 where !Task.isCancelled {
            if let runtime = model.runtime {
                let found = await runtime.resolveNotificationOpen(token)
                if nodeMessageID == "missing" { break }
                if case .message = found { break }
            }
            try? await Task.sleep(for: .milliseconds(250))
        }
        guard !Task.isCancelled, !Self.uiTestNotificationTapped else { return }
        Self.uiTestNotificationTapped = true
        notificationTaps.handle(MobileNotificationOpenRequest(token: token, logicalMailboxID: nil))
        #endif
    }

    #if DEBUG
    @MainActor private static var uiTestNotificationTapped = false

    /// The realistic UI fixture's account has no server; its mail is already in the store.
    private static var skipsDirectSync: Bool {
        ProcessInfo.processInfo.environment["PLAINPOST_REALISTIC_MAIL_UI_ACCEPTANCE"] != nil
    }
    #else
    private static let skipsDirectSync = false
    #endif

    private func restartDirectMailLifecycle() {
        let active = scenePhase == .active
        guard ForegroundMailWork.runsDirectSync(
                  isActive: active, hasMailAccounts: isDirectMailRoute, readOnly: readOnly, skipsSync: Self.skipsDirectSync),
              let runtime = model.runtime else {
            // No mail account yet (local setup): the Sync Node mail still runs (ForegroundMailWork).
            cancelDirectMailLifecycle(keepsNodeMail: ForegroundMailWork.runsNodeMail(
                isActive: active, readOnly: readOnly, skipsSync: Self.skipsDirectSync))
            return
        }
        if activeDirectRuntimeID == ObjectIdentifier(runtime),
           localSyncTask != nil || localMonitorTask != nil { return }
        cancelDirectMailLifecycle(keepsNodeMail: true)
        activeDirectRuntimeID = ObjectIdentifier(runtime)
        // After a relaunch, pick up a history download that is still running.
        if historyAccountID == nil { historyAccountID = runtime.directAccountWithHistoryInProgress() }
        refreshCompleteHistoryStatus(runtime)
        // The Sync Node mail is running (kept by the cancel above).
        // Read state queued while away goes out now, not after a long first sync.
        Task { await runtime.resumeQueuedMailboxWriteBack() }
        syncDirectMail()
        startDirectMonitor(runtime)
    }

    private func startDirectMonitor(_ runtime: PlainpostAppRuntime) {
        guard scenePhase == .active, model.runtime === runtime,
              localMonitorTask == nil else { return }
        // Each pass names a failing account, or clears the failure once every account synced;
        // the monitor keeps running through it.
        runtime.directSyncFailureHandler = { failure in
            guard model.runtime === runtime else { return }
            if let failure {
                localSyncFailureAccountID = failure.accountID
                localSyncFailure = Self.directSyncFailureMessage(
                    runtime, accountID: failure.accountID, fallback: "Mail sync failed. Check your connection and retry.")
            } else if localSyncFailureAccountID != nil {
                localSyncFailureAccountID = nil
                localSyncFailure = nil
            }
        }
        localMonitorTask = Task {
            do {
                try await runtime.monitorMail()
            } catch {
                guard !Task.isCancelled, model.runtime === runtime else { return }
                localSyncFailureAccountID = (error as? DirectSyncFailure)?.accountID
                localSyncFailure = "Mail sync stopped. Check your connection and retry."
            }
            guard !Task.isCancelled, model.runtime === runtime else { return }
            localMonitorTask = nil
        }
    }

    private func syncDirectMail() {
        _ = beginDirectMailRefresh(replacingWaiter: false)
    }

    private func beginDirectMailRefresh(replacingWaiter: Bool) -> Task<Void, Never>? {
        guard !Self.skipsDirectSync, scenePhase == .active, isDirectMailRoute, !readOnly,
              let runtime = model.runtime else { return nil }
        if let localSyncTask, !replacingWaiter { return localSyncTask }
        // A pull is a genuine new provider-checkpoint request, even if startup
        // or another view waiter is still pending. Cancellation detaches only
        // that observer; the runtime retains the historical execution owner.
        localSyncTask?.cancel()
        let requestID = UUID()
        localSyncRequestID = requestID
        localSyncFailure = nil
        localSyncNotice = nil
        localSyncing = true
        refreshCompleteHistoryStatus(runtime)
        localSyncStalledTask?.cancel()
        localSyncStalledTask = Task {
            try? await Task.sleep(for: MobileDirectSyncRetryPolicy.waitingDelay)
            guard !Task.isCancelled, model.runtime === runtime,
                  localSyncRequestID == requestID else { return }
            localSyncNotice = MobileDirectSyncRetryPolicy.message(
                isPending: true, elapsed: MobileDirectSyncRetryPolicy.waitingDelay)
        }
        let task = Task {
            defer {
                if model.runtime === runtime, localSyncRequestID == requestID {
                    if Task.isCancelled { localSyncNotice = nil }
                    localSyncStalledTask?.cancel()
                    localSyncStalledTask = nil
                    localSyncing = false
                    localSyncTask = nil
                    localSyncRequestID = nil
                }
            }
            // Every Direct account syncs side by side; the first failing account (by id) is
            // the one the Activity row names.
            let results = await runtime.syncAllDirectMailNow()
            guard !Task.isCancelled, model.runtime === runtime,
                  localSyncRequestID == requestID else { return }
            localSyncNotice = nil
            let failure = results.sorted { $0.key.rawValue < $1.key.rawValue }.lazy
                .compactMap { accountID, result -> (AccountID, Error)? in
                    if case .failure(let error) = result { return (accountID, error) }
                    return nil
                }.first
            if let (accountID, error) = failure {
                localSyncFailureAccountID = accountID
                if let error = error as? PlainpostError,
                   case .validationFailed("Google sign-in isn't available in this build.") = error {
                    localSyncFailure = AccountSignInPresenter.googleSignInUnavailableSyncFailure
                } else {
                    localSyncFailure = Self.directSyncFailureMessage(
                        runtime, accountID: accountID, fallback: "Mail sync failed. Check your connection and retry.")
                }
            } else {
                localSyncFailure = nil
                localSyncFailureAccountID = nil
            }
            // A failed periodic monitor has exited. Once the healthy accounts synced, monitoring
            // resumes for them (and retries the failing one on its schedule).
            if results.values.contains(where: { if case .success = $0 { true } else { false } }) {
                startDirectMonitor(runtime)
            }
        }
        localSyncTask = task
        return task
    }

    /// A failed Direct sync's line: what the core's sync health says is wrong and what to do
    /// ("Gmail refused the app password for me@example.com. Update it in Settings."), else
    /// `fallback`. The core answers a failure it retries quietly as a success, so this runs only
    /// for one to show.
    static func directSyncFailureMessage(_ runtime: PlainpostAppRuntime, accountID: AccountID, fallback: String) -> String {
        let title = runtime.store.accounts.first { $0.id == accountID }?.email.rawValue
        return SyncStatusPresentation.failureMessage(
            store: runtime.store, accountID: accountID, accountTitle: title, fallback: fallback)
    }

    private func retryDirectMail() {
        // The operation client coalesces repeated Inbox sync requests for the
        // same account. Cancel this view's waiter, leaving the durable job
        // intact, then signal it again when connectivity may have returned.
        localSyncTask?.cancel()
        localSyncTask = nil
        localSyncStalledTask?.cancel()
        localSyncStalledTask = nil
        localSyncing = false
        localSyncNotice = nil
        syncDirectMail()
    }

    private func downloadCompleteHistory(_ accountID: AccountID) {
        if historySyncTask != nil {
            historyDownloadStatus = "History download is already running…"
            return
        }
        historyDownloadStatus = "Starting history download…"
        historyRequestStartedAt = Date()
        guard isDirectMailRoute, !readOnly,
              let runtime = model.runtime else {
            historyDownloadStatus = "History download is unavailable for this account."
            return
        }
        historyAccountID = accountID
        do {
            try runtime.enableCompleteHistory(for: accountID)
            refreshCompleteHistoryStatus(runtime)
            historyDownloadStatus = "Downloading"
            historySyncTask = Task {
                do {
                    try await runtime.syncDirectMailHistoryNow(for: accountID)
                    guard !Task.isCancelled, model.runtime === runtime else { return }
                    refreshCompleteHistoryStatus(runtime)
                    historyDownloadStatus = "Up to date"
                } catch {
                    guard !Task.isCancelled, model.runtime === runtime else { return }
                    historyDownloadStatus = "History download failed. Check your connection and retry."
                }
                historySyncTask = nil
            }
        } catch {
            localSyncFailure = "Complete mail history could not be started. Try again."
            historyDownloadStatus = localSyncFailure
        }
    }

    private func releaseCompletedLocalSetupIfSafe() {
        guard !model.isSendPending, !model.hasUnsavedComposer,
              let accountID = pendingLocalAccountID else { return }
        pendingLocalAccountID = nil
        routedLocalAccountID = accountID
        onLocalAccountSetupConnected(accountID)
    }

    /// A local account finished setup in `runtime`: hand it to the app once no composer or
    /// undoable send would be lost.
    private func localAccountSetupConnected(_ accountID: AccountID, runtime: PlainpostAppRuntime) {
        guard model.runtime === runtime else { return }
        guard pendingLocalAccountID != accountID, routedLocalAccountID != accountID else { return }
        pendingLocalAccountID = accountID
        releaseCompletedLocalSetupIfSafe()
    }

    /// The storage update's strip was closed (sends that may have been sent): it doesn't come back.
    private func dismissStoreUpdateNotice() {
        storeUpdateNotice = model.runtime?.dismissMailStoreUpdateNotice()
    }

    /// The status lines the iPhone shell shows above its Mailboxes list.
    @ViewBuilder
    private var mobileBannerContent: some View {
        VStack(spacing: 0) {
            if let storeUpdateNotice { MailStoreUpdateNoticeStrip(storeUpdateNotice, dismiss: dismissStoreUpdateNotice) }
            switchHoldReleasedAndDeferredNotification(paintsDeferredLine: false)
        }
        .background(.bar)
    }

    /// Names the mailboxes whose new-mail alerts this iPhone's Node account pushes, so the
    /// runtime posts no local alert of its own for them.
    private func refreshNewMailPushedMailboxes() {
        guard let runtime = model.runtime else { return }
        MobileNodePushedMailboxes.refresh(runtime)
    }

    private var mobileBannerKey: String {
        Self.mobileBannerKey(
            switchHold: model.switchHold,
            hasReleasedFailedSend: model.releasedFailedSend != nil,
            hasDeferredNotificationOpen: notificationTaps.hasDeferredOpen,
            isOpeningNotification: openingNotifications > 0 && !usesMobileShell,
            storeUpdateNotice: storeUpdateNotice
        )
    }

    /// Changes whenever the banner's content would.
    static func mobileBannerKey(
        switchHold: MobileMailRuntimeSwitchHold?, hasReleasedFailedSend: Bool, hasDeferredNotificationOpen: Bool,
        isOpeningNotification: Bool = false, storeUpdateNotice: MailStoreUpdateNotice? = nil
    ) -> String {
        "\(String(describing: switchHold))|\(hasReleasedFailedSend)|\(hasDeferredNotificationOpen)|\(isOpeningNotification)"
            + (storeUpdateNotice.map { "|store:\($0.title)" } ?? "")
    }

    /// What the shell on screen can open in place: a message, or All Inboxes (nil) when the
    /// message isn't on this iPhone. Anything else rebuilds the shell around the destination.
    static func inPlaceNotificationMessage(_ destination: PlainpostNotificationOpenDestination) -> InPlaceNotificationOpen? {
        switch destination {
        case let .message(messageID): InPlaceNotificationOpen(messageID: messageID)
        case .allInboxes, .messageUnavailable, .syncNodeUnreachable: InPlaceNotificationOpen(messageID: nil)
        default: nil
        }
    }

    /// The line a notification open leaves when it couldn't show its message.
    static func notificationOpenNotice(_ destination: PlainpostNotificationOpenDestination) -> String? {
        switch destination {
        case .messageUnavailable: "This message is no longer on this iPhone."
        case .syncNodeUnreachable: "Couldn't reach \(NodeWording.current.yourName) to load this message. Check your connection and try again."
        default: nil
        }
    }

    struct InPlaceNotificationOpen: Equatable {
        let messageID: String?
    }

    struct NotificationOpening: Identifiable {
        let id = UUID()
        let preview: MobileNotificationPreview?
    }

    /// The message opens under the opening page without the push animation, so the page
    /// fading away shows it already in place.
    private static func withoutAnimation<T>(_ body: () -> T) -> T {
        var transaction = Transaction()
        transaction.disablesAnimations = true
        return withTransaction(transaction, body)
    }

    /// The key while the banner has nothing to show, so the shell gets no banner at all.
    static let noMobileBannerKey = mobileBannerKey(
        switchHold: nil, hasReleasedFailedSend: false, hasDeferredNotificationOpen: false
    )

    /// The Direct sync's state as Activity rows for the iPhone shell.
    /// `notice` is the stalled-sync line ("Mail sync is still in progress."), shown under a
    /// running sync that isn't downloading history.
    static func hostActivities(
        accountTitle: String, isSyncing: Bool, failure: String?,
        historyMailbox: String?, downloaded: Int, total: Int?,
        notice: String? = nil
    ) -> [MobileHostActivity] {
        if let failure {
            return [MobileHostActivity(kind: .failed, accountTitle: accountTitle, detail: failure)]
        }
        guard isSyncing else { return [] }
        if let historyMailbox, let total, total > 0 {
            return [MobileHostActivity(
                kind: .syncing, accountTitle: accountTitle,
                detail: "\(SyncStatusPresentation.mailboxName(path: historyMailbox, name: nil)) · \(downloaded) of \(total)",
                fraction: Double(downloaded) / Double(total)
            )]
        }
        return [MobileHostActivity(kind: .syncing, accountTitle: accountTitle, detail: notice)]
    }

    private var currentHostActivities: [MobileHostActivity] {
        let isSyncing = localSyncing || historySyncTask != nil
        guard usesMobileShell, isDirectMailRoute, !readOnly, isSyncing || localSyncFailure != nil else { return [] }
        // The failing account, else the one downloading its history, else mail in general.
        let accountID = localSyncFailure != nil ? localSyncFailureAccountID : historyAccountID
        let title = accountID.flatMap { id in runtimeAccounts.first { $0.id == id }?.email.rawValue } ?? "mail"
        return Self.hostActivities(
            accountTitle: title,
            isSyncing: isSyncing,
            failure: localSyncFailure,
            historyMailbox: historyProgress?.mailboxPath,
            downloaded: historyProgress?.downloaded ?? 0,
            total: historyProgress?.estimatedTotal,
            // The iPhone shell has no row for the old root's stalled-sync line; it goes here.
            notice: localSyncNotice
        )
    }

    /// Changes whenever the pull-to-refresh action's captured inputs do.
    static func mobileSyncActionKey(route: MobileMailRoute, readOnly: Bool, scenePhase: ScenePhase) -> String {
        "\(preparationTaskIdentity(route: route, readOnly: readOnly))|\(scenePhase)"
    }

    private func configureMobileEnvironment() {
        mobileEnvironment.syncAction = {
            guard isDirectMailRoute, !readOnly else { return }
            let refresh = beginDirectMailRefresh(replacingWaiter: true)
            await withTaskCancellationHandler {
                await refresh?.value
            } onCancel: {
                refresh?.cancel()
            }
        }
        // Retry restarts a sync still running, as the old root's Retry did: an offline sync
        // can wait far longer than the user will.
        mobileEnvironment.retryAction = {
            guard isDirectMailRoute, !readOnly else { return }
            retryDirectMail()
            await localSyncTask?.value
        }
    }

    /// How many accounts this runtime knows about, Direct or mirrored from the Sync Node.
    private var accountCount: Int { runtimeAccounts.count }

    /// The selected account's address, shown read-only in Compose's From row when there's more
    /// than one account (F7: replaces a `Bool`, which named the wrong account).
    private var fromAddress: String? {
        fromAddress(accounts: runtimeAccounts)
    }

    private func fromAddress(accounts: [Account]) -> String? {
        guard let runtime = model.runtime else { return nil }
        return Self.fromAddress(
            accountCount: accounts.count,
            selectedAccountID: runtime.configuration.selectedAccountID,
            accounts: accounts
        )
    }

    /// Re-reads the runtime's accounts: on a new runtime and on an account change, never in
    /// `body`.
    private func refreshRuntimeAccounts() {
        let accounts = model.runtime?.store.accounts ?? []
        runtimeAccounts = accounts
        mobileEnvironment.fromAddress = fromAddress(accounts: accounts)
    }

    static func fromAddress(accountCount: Int, selectedAccountID: AccountID?, accounts: [Account]) -> String? {
        guard accountCount > 1, let selectedAccountID else { return nil }
        return accounts.first { $0.id == selectedAccountID }?.email.rawValue
    }

    /// The session the shell shows. Debug builds started with PLAINPOST_DEBUG_SCHEDULING=1
    /// swap in an in-memory scheduler for the UI tests.
    private func shellSession(_ session: MailSession, runtime: PlainpostAppRuntime) -> MailSession {
        #if DEBUG
        return DebugNodeScheduling.install(on: session, runtime: runtime)
        #else
        return session
        #endif
    }

    private var mailContent: some View {
        mailContentBody
        #if DEBUG
            .modifier(DebugSchedulingDraftsLog(runtime: model.runtime))
            .modifier(DebugStoreCounts(runtime: model.runtime))
        #endif
    }

    private var mailContentBody: some View {
        Group {
            if let runtime = model.runtime, usesMobileShell {
                // iPhone: the native shell. A new runtime gets a new view identity, so the
                // previous account's session never survives under the new account.
                MobileMailRuntimeScoped(generation: model.runtimeGeneration) {
                    MobileMailShell(
                        session: shellSession(runtime.makeMailSession(
                            composerPresentationPolicy: .embedded,
                            commitDelay: Self.mobileCommitDelay,
                            deviceAccount: deviceAccount,
                            initialDestination: model.initialDestination,
                            initialSelectedMessageID: model.initialSelectedMessageID,
                            onAccountSetupConnected: { accountID in
                                localAccountSetupConnected(accountID, runtime: runtime)
                            },
                            contactDirectory: contactDirectory,
                            prefetchesFirstRead: true
                        ), runtime: runtime),
                        environment: mobileEnvironment
                    )
                    .environment(\.plainpostDownloadCompleteHistory, downloadCompleteHistory)
                    .environment(\.plainpostHistoryDownloadStatus, historyDownloadStatus)
                    .environment(\.plainpostHistoryDownloadAccountID, historyAccountID)
                    .plainpostSettingsHost(settingsHost)
                }
            } else if let runtime = model.runtime {
                // A new runtime gets a new view identity, so the previous
                // account's composer, inbox actions and settings never
                // survive under the new account.
                MobileMailRuntimeScoped(generation: model.runtimeGeneration) {
                    runtime.makeRootView(
                        composerPresentationPolicy: .embedded,
                        initialDestination: model.initialDestination,
                        initialSelectedMessageID: model.initialSelectedMessageID,
                        onAccountSetupConnected: { accountID in
                            localAccountSetupConnected(accountID, runtime: runtime)
                        }
                    )
                    .environment(\.plainpostDownloadCompleteHistory, downloadCompleteHistory)
                    .environment(\.plainpostHistoryDownloadStatus, historyDownloadStatus)
                    .environment(\.plainpostHistoryDownloadAccountID, historyAccountID)
                    .plainpostSettingsHost(settingsHost)
                }
            } else if let failure = model.failure {
                AppShellPrompt.failure(
                    title: "Mail unavailable", message: failure,
                    actions: [AppShellPromptAction("Retry", identifier: "mail.retry-open") {
                        Task {
                            await model.prepare(
                                readOnly: readOnly,
                                route: route,
                                isUserAccountSwitch: false,
                                isAccountListed: { _ in true }
                            )
                        }
                    }])
            } else {
                AppShellLoadingView("Opening mail…")
            }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .overlay {
            if let notificationOpening {
                MobileNotificationOpeningPage(preview: notificationOpening.preview) {
                    notificationOpenTask?.cancel()
                    withAnimation(.easeOut(duration: 0.2)) { self.notificationOpening = nil }
                }
                .background(Color(.systemBackground))
                .transition(.opacity)
            }
        }
    }

    /// The Settings pieces only this app can build: the Node-account page, the Node's mail
    /// accounts and the local-mail actions.
    private var settingsHost: PlainpostSettingsHost {
        var host = PlainpostSettingsHost()
        // Every account, Sync Node ones included, is the runtime's: Settings lists them from it.
        host.useSyncNodeForAccount = useSyncNodeForAccount
        host.syncNodeAccountMove = syncNodeAccountMove
        host.syncNodeAccounts = model.runtime?.syncNodeAccountsModel
        // Plainpost Sync's per-account search rows are labelled by these, as on the Mac.
        host.nodeMailAccounts = model.runtime?.settingsNodeMailAccounts ?? []
        host.syncNodeSignInAgain = syncNodeSignInAgain
        let runtime = model.runtime
        host.syncNodeLastSyncedAt = { [weak runtime] accountID in await runtime?.syncNodeLastSyncedAt(accountID: accountID) }
        host.nodeAccountPage = nodeAccountPage
        // The page's status and catalog follow the membership it shows (#76), as on the Mac.
        runtime?.followPageMembership(nodeAccountPage)
        host.plainpostSync = plainpostSync
        host.signatures = model.runtime?.signatures
        // "Connect Google Calendar" for a Direct Google account's calendar (SPEC-H 8.1: its own Google sign-in, whatever
        // the mail signs in with), as on the Mac.
        if let runtime {
            host.calendarGoogleConsent = .host(store: runtime.store, authorization: runtime.makeGoogleCalendarAuthorization())
            // Settings › Advanced › Mail Engine: the writer core's crash reports and fault logs, as on the Mac (FFI-3).
            host.coreDiagnosticsDirectory = PlainpostCoreRuntime.dataDirectory(besideDatabase: runtime.configuration.databaseURL)
        }
        return host
    }

    /// The selected account's header and the deferred-switch status. It sits
    /// above the mail in layout and never covers the runtime's own bars.
    private var accountChrome: some View {
        VStack(spacing: 0) {
            if !usesMobileShell {
                // While typing on an iPhone in landscape the header steps aside
                // with the account bar, so the composer keeps its height.
                switchHoldReleasedAndDeferredNotification(paintsDeferredLine: true)
            }
        }
    }

    /// The deferred-switch status and the deferred-notification line, shared by the inline
    /// chrome (iPad and macOS) and the iPhone shell's banner. The banner paints one bar
    /// behind all its lines; a deferred line with its own bar inside the Compose sheet's
    /// inset is not hittable, so only the inline chrome paints the line itself.
    @ViewBuilder
    private func switchHoldReleasedAndDeferredNotification(paintsDeferredLine: Bool) -> some View {
        // Shown whenever a replacement waits, with or without the account header, so a held
        // failure can always be dismissed.
        if let hold = model.switchHold {
            MobileMailRuntimeSwitchHoldStatus(hold: hold, dismiss: { model.dismissFailedSend() })
        }
        // A failed send released by a replacement other than the user's switch lost its own
        // notice with its runtime.
        if let releasedFailedSend = model.releasedFailedSend {
            MobileMailReleasedFailedSendNotice(notice: releasedFailedSend, dismiss: { model.dismissReleasedFailedSendNotice() })
        }
        if openingNotifications > 0, !usesMobileShell {
            // A tap shows this at once, while the message is found (or fetched from the Sync Node).
            // The iPhone shows its opening page instead, with Back; here Cancel gives up on it.
            AppShellStatusStrip(.working, message: "Opening message…", identifier: "mail-account.opening-notification") {
                Button("Cancel") { notificationOpenTask?.cancel() }
                    .buttonStyle(.plainpost(.quiet, size: .small))
                    .accessibilityIdentifier("mail-account.opening-notification.cancel")
            }
        }
        if notificationTaps.hasDeferredOpen {
            Text("Save or close the draft to open the notification.")
                .font(.footnote)
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(.horizontal, 16)
                .padding(.vertical, 6)
                .background(paintsDeferredLine ? AnyShapeStyle(.bar) : AnyShapeStyle(.clear))
                .accessibilityIdentifier("mail-account.deferred-notification")
        }
    }
}
