import os
@preconcurrency import BackgroundTasks
import Combine
import SwiftUI
import UIKit
import Foundation
import PlainpostCore
import PlainpostCoreBridge
import PlainpostDB
import PlainpostIOSRuntime
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostNodeMailMode
import PlainpostNodeTransport
import PlainpostUI
import UserNotifications

extension Notification.Name {
    static let plainpostAPNsToken = Notification.Name("PlainpostAPNsToken")
    static let plainpostAPNsRegistrationFailed = Notification.Name("PlainpostAPNsRegistrationFailed")
    static let plainpostNotificationTapped = Notification.Name("PlainpostNotificationTapped")
    static let plainpostOpenNotification = Notification.Name("PlainpostOpenNotification")
    /// This iPhone's Node account began or ended: add or release the Node's accounts.
    static let plainpostNodeAccountChanged = Notification.Name("PlainpostNodeAccountChanged")
}

private extension Result where Success == MobileMailRoute {
    var selectedLocalAccountID: AccountID? {
        guard case .success(let route) = self else { return nil }
        switch route {
        case .localSetup: return nil
        case .nodeUnavailable(let accountID): return accountID
        case .allDirect: return nil
        }
    }
}

@MainActor
final class PlainpostAppDelegate: NSObject, UIApplicationDelegate, @preconcurrency UNUserNotificationCenterDelegate {
    func application(_ application: UIApplication, didFinishLaunchingWithOptions launchOptions: [UIApplication.LaunchOptionsKey: Any]? = nil) -> Bool {
        UNUserNotificationCenter.current().delegate = self
        // The handler must be registered before launch finishes.
        MobileBackgroundMailRefresh.shared.register()
        #if DEBUG
        DebugPerfNotificationTap.schedule()
        #endif
        // Every launch asks APNs for the token again when notifications are allowed, so a
        // changed token reaches the Node (`NodeAccountPushCoordinator` registers it again).
        Task { @MainActor in
            let settings = await UNUserNotificationCenter.current().notificationSettings()
            switch settings.authorizationStatus {
            case .authorized, .provisional, .ephemeral: application.registerForRemoteNotifications()
            default: break
            }
        }
        return true
    }

    /// A new-mail push while Plainpost is in the background (`content-available`): one
    /// bounded Sync Node mirror pass, so the list is current when the app opens.
    func application(_ application: UIApplication, didReceiveRemoteNotification userInfo: [AnyHashable: Any], fetchCompletionHandler completionHandler: @escaping (UIBackgroundFetchResult) -> Void) {
        guard MobilePushMailWake.isNewMailPush(userInfo) else {
            completionHandler(.noData)
            return
        }
        if application.applicationState == .active {
            Task { @MainActor in
                await MobilePushMailWake.foreground(runtime: MobileBackgroundMailRefresh.shared.activeRuntime)
                completionHandler(.newData)
            }
            return
        }
        Task { @MainActor in
            let result = await MobilePushMailWake.backgroundPass(
                runtime: MobileBackgroundMailRefresh.shared.activeRuntime,
                makeRuntime: MobileBackgroundMailRefresh.shared.makeRuntime,
                isActive: { application.applicationState == .active },
                nodeID: MobilePushMailWake.pushingNodeID(userInfo)
            )
            // Before iOS suspends the app again: the mirrored mail's count, not the push's. Forced: the
            // extension's new-mail guess changed the badge behind the app's back.
            await MobileAppIconBadge.refresh(force: true)
            completionHandler(result)
        }
    }

    func application(_ application: UIApplication, didRegisterForRemoteNotificationsWithDeviceToken deviceToken: Data) {
        NotificationCenter.default.post(name: .plainpostAPNsToken, object: deviceToken)
    }

    func application(_ application: UIApplication, didFailToRegisterForRemoteNotificationsWithError error: Error) {
        NotificationCenter.default.post(name: .plainpostAPNsRegistrationFailed, object: error)
    }

    func userNotificationCenter(_ center: UNUserNotificationCenter, didReceive response: UNNotificationResponse, withCompletionHandler completionHandler: @escaping () -> Void) {
        notificationOpenLogger.error("notification_tapped state=\(UIApplication.shared.applicationState.rawValue, privacy: .public)")
        let content = response.notification.request.content
        if PlainpostSyncServiceNoticeTap.handle(categoryIdentifier: content.categoryIdentifier)
            || PlainpostSyncFailureTap.handle(categoryIdentifier: content.categoryIdentifier, userInfo: content.userInfo) {
            completionHandler()
            return
        }
        if var request = MobileNotificationOpenRequest(userInfo: content.userInfo) {
            request.preview = MobileNotificationPreview(
                title: content.title, subtitle: content.subtitle, body: content.body, date: response.notification.date
            )
            // A tap that launched the app can arrive before the mail screen listens.
            MobileNotificationTaps.pending = request
            NotificationCenter.default.post(name: .plainpostNotificationTapped, object: request)
        }
        completionHandler()
    }

    /// While Plainpost is open, an alert still shows as a banner (the mail may be for another
    /// screen than the one in view). A new-mail push also sounds, and wakes the Sync Node
    /// mirror so the message is in the list at once; a local alert stays quiet.
    func userNotificationCenter(_ center: UNUserNotificationCenter, willPresent notification: UNNotification, withCompletionHandler completionHandler: @escaping (UNNotificationPresentationOptions) -> Void) {
        let isPush = notification.request.trigger is UNPushNotificationTrigger
        completionHandler(MobilePushMailWake.presentationOptions(isPush: isPush))
        guard isPush else { return }
        Task { @MainActor in
            await MobilePushMailWake.foreground(runtime: MobileBackgroundMailRefresh.shared.activeRuntime)
        }
    }
}

/// A new-mail push brings the device's Sync Node mail up to date at once, instead of at the
/// mirror's next minute tick.
@MainActor
enum MobilePushMailWake {
    /// How long a background push may run the mirror; iOS allows about 30 s.
    static let backgroundPassLimit: Duration = .seconds(20)

    static func seconds(_ duration: Duration) -> TimeInterval {
        let parts = duration.components
        return TimeInterval(parts.seconds) + TimeInterval(parts.attoseconds) / 1e18
    }

    static func presentationOptions(isPush: Bool) -> UNNotificationPresentationOptions {
        isPush ? [.banner, .list, .sound] : [.banner, .list]
    }

    /// A Plainpost new-mail push: it carries an envelope or an open token.
    nonisolated static func isNewMailPush(_ userInfo: [AnyHashable: Any]) -> Bool {
        userInfo["plainpost.envelope"] != nil || userInfo["envelope"] != nil
            || userInfo["plainpost.deepLinkToken"] != nil
            || (userInfo["plainpost"] as? [AnyHashable: Any])?["envelope"] != nil
    }

    /// The Node that sent a push (its envelope's producer, #76), so the wake passes only that membership's client; nil
    /// without a readable envelope (then every client passes).
    nonisolated static func pushingNodeID(_ userInfo: [AnyHashable: Any]) -> String? {
        NotificationServicePresentation.envelopeRoute(in: userInfo)?.producerDeviceID.rawValue.lowercased()
    }

    /// In the foreground the mirror runs: it passes now.
    static func foreground(runtime: PlainpostAppRuntime?) async {
        await runtime?.wakeDeviceNodeMail()
    }

    /// The device's Node client (P6-h1), for a push wake's bounded pass.
    static var nodeClient: IOSCoreNodeClient?

    /// In the background the mirror is stopped: the core's client is started for one pass
    /// (`NodeMirrorPassBefore`), which must end within the limit, then stopped unless the app came
    /// back meanwhile. New data when a pass committed mail during the wake.
    static func backgroundPass(
        runtime: PlainpostAppRuntime?,
        makeRuntime: (() throws -> PlainpostAppRuntime)?,
        isActive: @escaping @MainActor () -> Bool,
        nodeID: String? = nil
    ) async -> UIBackgroundFetchResult {
        let owned = runtime == nil ? MobileBackgroundRuntime.make(makeRuntime, for: "push-wake") : nil
        guard let target = runtime ?? owned else { return .failed }
        let nodeClient = Self.nodeClient
        let result = await backgroundPass(
            start: { await target.startDeviceNodeMail() },
            stop: { await target.stopDeviceNodeMail() },
            isActive: isActive,
            subscribe: {
                let watch = MobileMirroredMailWatch()
                guard let nodeClient else { return { limit in await watch.wait(limit: limit) } }
                let commits = nodeClient.mirrorCommits
                return { limit in
                    await Self.passCommitted(
                        pass: { await nodeClient.mirrorPass(before: Date().addingTimeInterval(Self.seconds(limit)), nodeID: nodeID) },
                        committed: { nodeClient.mirrorCommits > commits },
                        watch: watch)
                }
            }
        )
        if let owned { await owned.shutdown() }
        return result
    }

    /// Whether a push wake's pass got new data: the core reported a pass that committed or removed mail since the
    /// wake began (`NodeMirrorCommitted`, counted from before the client started), whether or not the pass also
    /// finished before the deadline. The event can trail the pass's answer a moment, so a finished pass waits up to a
    /// second for it (or for the store's change replay) before answering no data.
    static func passCommitted(
        pass: () async -> Bool, committed: @escaping @Sendable () -> Bool, watch: MobileMirroredMailWatch,
        grace: Duration = .seconds(1)
    ) async -> Bool {
        let passed = await pass()
        let seen = { committed() || watch.hasSeenMail }
        if seen() { return true }
        guard passed else { return false }
        let clock = ContinuousClock()
        let until = clock.now.advanced(by: grace)
        while clock.now < until {
            try? await Task.sleep(for: .milliseconds(50))
            if seen() { return true }
        }
        return seen()
    }

    /// `subscribe` starts watching for mirrored mail before `start`, so a pass that commits
    /// at once is not missed; its result waits for that mail or the limit.
    static func backgroundPass(
        start: @MainActor () async -> Void,
        stop: @MainActor () async -> Void,
        isActive: @MainActor () -> Bool,
        subscribe: @MainActor () -> @MainActor (Duration) async -> Bool,
        limit: Duration = backgroundPassLimit
    ) async -> UIBackgroundFetchResult {
        guard !isActive() else { return .noData }
        let waitForMail = subscribe()
        await start()
        let mirrored = await waitForMail(limit)
        // The app opened meanwhile: its mail screen keeps the mirror running.
        if !isActive() { await stop() }
        return mirrored ? .newData : .noData
    }
}

/// Watches, from its creation, for the mirror committing mail (a `.mailbox` or `.all`
/// store change). A change before `wait` counts.
final class MobileMirroredMailWatch: @unchecked Sendable {
    private let lock = NSLock()
    private var fired = false
    private var expired = false
    private var waiter: CheckedContinuation<Bool, Never>?
    private var observer: NSObjectProtocol?
    private let center: NotificationCenter

    init(center: NotificationCenter = .default) {
        self.center = center
        observer = center.addObserver(forName: MailStoreChangeSignal.notificationName, object: nil, queue: nil) { [weak self] notification in
            let scope = MailStoreChangeSignal.scope(from: notification)
            guard scope == .mailbox || scope == .all else { return }
            self?.resolve(true)
        }
    }

    deinit { if let observer { center.removeObserver(observer) } }

    /// Whether mail was mirrored since creation, without waiting.
    var hasSeenMail: Bool { lock.withLock { fired } }

    /// True once mail was mirrored (now or since creation), false at the limit.
    func wait(limit: Duration) async -> Bool {
        let timer = Task { [weak self] in
            try? await Task.sleep(for: limit)
            self?.resolve(false)
        }
        defer { timer.cancel() }
        return await withCheckedContinuation { continuation in
            lock.lock()
            if fired || expired {
                let value = fired
                lock.unlock()
                continuation.resume(returning: value)
                return
            }
            waiter = continuation
            lock.unlock()
        }
    }

    private func resolve(_ value: Bool) {
        lock.lock()
        if value { fired = true } else { expired = true }
        let continuation = waiter
        waiter = nil
        lock.unlock()
        continuation?.resume(returning: value)
    }
}

/// The tap that launched the app, until the mail screen opens it.
@MainActor
enum MobileNotificationTaps {
    static var pending: MobileNotificationOpenRequest?
}

/// A tapped notification: the opaque message token plus the logical mailbox
/// named by the envelope's outer header. The mailbox is an unauthenticated
/// hint; ownership of the message is always proven by the mail on this iPhone.
struct MobileNotificationOpenRequest: Equatable, Sendable {
    let token: String
    let logicalMailboxID: LogicalMailboxID?
    /// What the tapped alert showed, for the page shown while its message opens.
    var preview: MobileNotificationPreview?

    init(token: String, logicalMailboxID: LogicalMailboxID?) {
        self.token = token
        self.logicalMailboxID = logicalMailboxID
    }

    init?(userInfo: [AnyHashable: Any]) {
        // A push names `plainpost.deepLinkToken`; a local new-mail alert, `plainpost.openToken`.
        guard let token = userInfo["plainpost.deepLinkToken"] as? String
            ?? userInfo["plainpost.openToken"] as? String else { return nil }
        self.token = token
        let encoded = userInfo["plainpost.envelope"] as? String
            ?? userInfo["envelope"] as? String
            ?? (userInfo["plainpost"] as? [AnyHashable: Any])?["envelope"] as? String
        if let encoded,
           let wire = try? AccountWireCodec.decodeBase64URL(encoded, exactBytes: nil),
           wire.count <= 4096,
           let mailbox = try? RichNotificationEnvelope.mailboxID(in: wire) {
            logicalMailboxID = LogicalMailboxID(rawValue: mailbox)
        } else {
            logicalMailboxID = nil
        }
    }
}

/// Opens tapped notifications in the mail on screen. Opening rebuilds the mail session, which
/// discards an open composer: while the composer has unsaved changes the latest tap waits, and
/// opens once the draft is saved or closed.
@MainActor
final class MobileNotificationTapGate: ObservableObject {
    static let shared = MobileNotificationTapGate()

    /// A tap is waiting for the open composer.
    @Published private(set) var hasDeferredOpen = false
    private var composerHasUnsavedChanges = false
    private var deferred: MobileNotificationOpenRequest?
    private let open: @MainActor (MobileNotificationOpenRequest) -> Void

    init(open: @escaping @MainActor (MobileNotificationOpenRequest) -> Void = {
        NotificationCenter.default.post(name: .plainpostOpenNotification, object: $0)
    }) {
        self.open = open
    }

    func handle(_ request: MobileNotificationOpenRequest) {
        let token = request.token
        guard !token.isEmpty, token.utf8.count <= 256,
              !token.contains(where: { $0 == "\0" || $0.isNewline }) else { return }
        guard !composerHasUnsavedChanges else {
            deferred = request
            hasDeferredOpen = true
            return
        }
        open(request)
    }

    /// Reported by the mail root. Once the composer has no unsaved changes, a waiting tap opens.
    func setComposerHasUnsavedChanges(_ unsaved: Bool) {
        composerHasUnsavedChanges = unsaved
        guard !unsaved, let request = deferred else { return }
        deferred = nil
        hasDeferredOpen = false
        handle(request)
    }
}

/// The Sync Node's Keychain records on this iPhone.
enum MobileSyncNodeKeychain {
    /// The Node session and cached endpoint live in the app's own Keychain group, out of
    /// the notifications group the Notification Service extension shares.
    nonisolated static func endpointStore() throws -> SyncNodeEndpointStore {
        try SyncNodeEndpointStore(accessGroup: PlainpostIOSAppKeychain.accessGroup)
    }

    /// Server Setup profiles are bearer capabilities: they stay in the app's own group too.
    static func bootstrapProfileStore() -> SyncNodeBootstrapProfileStore {
        SyncNodeBootstrapProfileStore(accessGroup: PlainpostIOSAppKeychain.accessGroup)
    }
}

/// The Node-backed accounts' logical mailboxes while this iPhone's pushes come through its
/// Node account: the Node alerts for every mailbox it holds, so the runtime posts no local
/// new-mail alert of its own for them. Direct accounts keep their local alerts. Sources that
/// don't read keep the mailboxes named before (`PlainpostAppRuntime.pushedMailboxes`).
@MainActor
enum MobileNodePushedMailboxes {
    static func refresh(_ runtime: PlainpostAppRuntime) {
        runtime.refreshNewMailPushedMailboxes(pushActive: NodeAccountPushCoordinator.isActive)
    }
}

/// A runtime a background job (a push wake, a background refresh) builds for itself when the app
/// holds none. There is no screen to show a failure on: the job reports it failed to iOS, and the
/// log says why (the next launch shows "Mail can't start" for a store that won't open).
enum MobileBackgroundRuntime {
    private static let logger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "background-runtime")

    static func make(_ makeRuntime: (() throws -> PlainpostAppRuntime)?, for job: String) -> PlainpostAppRuntime? {
        guard let makeRuntime else {
            logger.error("background_runtime_unavailable job=\(job, privacy: .public) reason=no-factory")
            return nil
        }
        do {
            return try makeRuntime()
        } catch {
            logger.error("background_runtime_failed job=\(job, privacy: .public) error=\(String(reflecting: error), privacy: .public)")
            return nil
        }
    }
}

/// Keeps Direct mail, and its new-mail alerts, current while Plainpost is in the background.
/// iOS decides when the refresh runs (usually no more than a few times an hour, less for an
/// app that is rarely opened), so an alert can follow its message by a while.
@MainActor
final class MobileBackgroundMailRefresh {
    static let shared = MobileBackgroundMailRefresh()
    /// How long after its arrival a message found by a refresh still alerts.
    static let alertWindow: TimeInterval = 24 * 60 * 60
    private static let earliestInterval: TimeInterval = 15 * 60

    /// Builds a device-wide runtime when the app was launched just for the refresh.
    var makeRuntime: (() throws -> PlainpostAppRuntime)?
    /// The mail screen's runtime, while the app still holds one.
    weak var activeRuntime: PlainpostAppRuntime?

    private var identifier: String {
        (Bundle.main.bundleIdentifier ?? "com.marynavdovenko.Plainpost.iOS") + ".mail-refresh"
    }

    func register() {
        SQLiteMailStore.newMailNotificationWindow = Self.alertWindow
        BGTaskScheduler.shared.register(forTaskWithIdentifier: identifier, using: .main) { task in
            MainActor.assumeIsolated {
                guard let refresh = task as? BGAppRefreshTask else {
                    task.setTaskCompleted(success: false)
                    return
                }
                MobileBackgroundMailRefresh.shared.run(refresh)
            }
        }
    }

    func schedule() {
        let request = BGAppRefreshTaskRequest(identifier: identifier)
        request.earliestBeginDate = Date(timeIntervalSinceNow: Self.earliestInterval)
        // Fails only where background refresh is unavailable (Simulator, or turned off).
        try? BGTaskScheduler.shared.submit(request)
    }

    private func run(_ task: BGAppRefreshTask) {
        schedule()
        let work = Task { @MainActor in await refresh() }
        task.expirationHandler = { work.cancel() }
        Task { @MainActor in
            task.setTaskCompleted(success: await work.value)
        }
    }

    #if DEBUG
    /// The standalone mail e2e's BGTask (`PLAINPOST_E2E_BACKGROUND_REFRESH=1`): the Simulator never
    /// launches one, so leaving for the background runs the same refresh under a background task,
    /// 3 s later, so the test can deliver mail once the app is away.
    func debugRefreshOnBackground() {
        guard ProcessInfo.processInfo.environment["PLAINPOST_E2E_BACKGROUND_REFRESH"] == "1" else { return }
        // The refresh's window (20 s) and its alert wait fit the background task's time.
        let task = UIApplication.shared.beginBackgroundTask(expirationHandler: nil)
        Task { @MainActor in
            try? await Task.sleep(for: .seconds(3))
            _ = await refresh()
            UIApplication.shared.endBackgroundTask(task)
        }
    }
    #endif

    private func refresh() async -> Bool {
        // A stopped client mirrors once in the window (the core's RunFor participant), which needs its config: a
        // process the refresh launched never started it (P6-h1).
        await MobilePushMailWake.nodeClient?.configureForBackground()
        let synced: Bool
        if let activeRuntime {
            synced = await activeRuntime.refreshDirectMailInBackground()
        } else {
            guard let runtime = MobileBackgroundRuntime.make(makeRuntime, for: "mail-refresh") else { return false }
            synced = await runtime.refreshDirectMailInBackground()
            await runtime.shutdown()
        }
        // Before the task completes and iOS suspends the app. Forced: a push's new-mail guess may
        // have changed the badge since the app last set it.
        await MobileAppIconBadge.refresh(force: true)
        return synced
    }
}

/// The core's checkpoint as the app leaves (spec A5, R4 M1): `lifecycle(.suspending)` returns at once,
/// then this waits (up to a second, off the main thread) for the core's passes to stop, under a
/// short background task so iOS doesn't suspend the process halfway.
@MainActor
enum MobileCoreCheckpoint {
    private static var task = UIBackgroundTaskIdentifier.invalid

    static func settle() {
        guard let engine = IOSCoreMailEngine.current, task == .invalid else { return }
        task = UIApplication.shared.beginBackgroundTask(withName: "Mail checkpoint") { end() }
        Task.detached(priority: .userInitiated) {
            await engine.settleCheckpoint()
            await MainActor.run { end() }
        }
    }

    private static func end() {
        guard task != .invalid else { return }
        UIApplication.shared.endBackgroundTask(task)
        task = .invalid
    }
}

/// The app icon's badge follows the app's own unread count of every inbox (the All tab's
/// number), so mail read, deleted or archived here lowers it at once (`AppIconBadgeController`).
/// A Sync Node push meanwhile shows its Node's count for its accounts' part, or adds one
/// (`NotificationBadgeLedger`, which the app records with each Node's part).
@MainActor
enum MobileAppIconBadge {
    private static var controller: AppIconBadgeController?

    /// Follows the database's mailbox changes from now on. Calling it again does nothing.
    static func start(databaseURL: URL) {
        guard controller == nil else { return }
        let reader = MobileAppIconBadgeCount(databaseURL: databaseURL)
        let controller = AppIconBadgeController(
            count: { reader.read() },
            isAuthorized: {
                await UNUserNotificationCenter.current().notificationSettings().badgeSetting == .enabled
            },
            setBadge: { badge in
                do {
                    try await UNUserNotificationCenter.current().setBadgeCount(badge)
                    // The notification extension counts new mail from here, with each Node's part
                    // of the count this badge was read with.
                    NotificationBadgeLedger(
                        store: NotificationSharedKeychainStore(accessGroup: NodeAccountPushCoordinator.keychainGroup)
                    ).record(badge, nodeParts: reader.nodeParts(for: badge))
                    return true
                } catch {
                    return false
                }
            }
        )
        controller.start()
        self.controller = controller
    }

    /// `force` sets the badge even when the app's count didn't change: a push may have set
    /// another number meanwhile.
    static func refresh(force: Bool = false) async {
        await controller?.refresh(force: force)
    }
}

/// Reads the badge's count through one read-only connection to the iPhone's mail database,
/// opened once the database exists.
final class MobileAppIconBadgeCount: @unchecked Sendable {
    private let databaseURL: URL
    private let lock = NSLock()
    private var store: SQLiteMailStore?

    init(databaseURL: URL) {
        self.databaseURL = databaseURL
    }

    private var last: InboxBadgeCount?

    /// Nil while there's no database yet or it can't be read (before first unlock).
    func read() -> Int? {
        lock.withLock {
            if store == nil {
                guard FileManager.default.fileExists(atPath: databaseURL.path) else { return nil }
                try? IOSLocalDatabaseProtection.prepare(url: databaseURL)
                store = try? SQLiteMailStore(path: databaseURL.path, readOnly: true)
            }
            guard let store, let count = try? AppIconBadgeController.inboxBadge(in: store) else { return nil }
            last = count
            return count.total
        }
    }

    /// Each Sync Node's part of the count `read` last answered, when that count is `total` (the
    /// badge set from it); none otherwise, so a push from any Node adds one.
    func nodeParts(for total: Int) -> [String: Int] {
        lock.withLock {
            guard let last, min(max(last.total, 0), AppIconBadgeController.maximum) == total else { return [:] }
            return last.nodeParts
        }
    }
}

@main
struct PlainpostApp: App {
    @UIApplicationDelegateAdaptor(PlainpostAppDelegate.self) private var appDelegate
    @StateObject private var siteIconDirectory = SiteIconDirectoryModel.system()
    @StateObject private var contactDirectory: ContactDirectoryModel
    @State private var localSelectedAccountID: AccountID?
    @State private var localTransitionError: String?
    /// The writer core didn't open at launch (decision 13): "Mail can't start" in place of the mail.
    @State private var coreStartFailure: MailCantStartNotice?
    @State private var localRouteAttempt = 0
    /// Bumped to add the Sync Node's accounts to the device's catalog again.
    @State private var localNodeAccountsAttempt = 0
    @State private var localAccountSwitchBlocked = false
    @State private var localNodeAttachInProgress = false
    /// A check of the pending Sync Node switches is running (see `checkPendingNodeSwitches`).
    /// The accounts the core had pending switches for at the last look (to notice one it switched).
    @State private var localPendingNodeSwitches: Set<AccountID> = []
    @State private var pendingSwitchFollower = NodePendingSwitchFollower()
    /// The Sync Node page's "Move All Accounts to Sync Node"; its move is set in the body.
    @StateObject private var syncNodeAccountMove = SyncNodeAccountMoveModel { _ in .failed("\(NodeWording.current.productName) isn’t ready yet.") }
    /// Sign In Again for a Gmail account the Sync Node can't sign in to; its sign-in is set in
    /// the body.
    @StateObject private var syncNodeSignInAgain = SyncNodeSignInAgainModel { _, _ in .failed("\(NodeWording.current.productName) isn’t ready yet.") }
    @StateObject private var notificationPermission = NotificationPermissionModel()
    /// The Sync Node page of a Node account, and Set Up a Sync Node / Join with a Code.
    @StateObject private var nodeAccountPage: NodeAccountPageModel
    /// `mailto:` links wait here for the mail, whichever screen is up when they arrive.
    @StateObject private var mailtoRequests = MailtoRequests()
    /// Turning on Plainpost Sync, its start-over banner and Settings › Plainpost Sync.
    @StateObject private var plainpostSync: PlainpostSyncModel
    @StateObject private var deviceAccount: DeviceAccountModel
    /// This iPhone's push for its Node account (Batch 7).
    private let nodeAccountPush: NodeAccountPushCoordinator
    @Environment(\.scenePhase) private var scenePhase
    private let localLaunchModel: MobileLocalMailLaunchModel
    /// The device's Sync Node, run by the phone's writer core (P6-h1); nil where the phone can't hold a Node session.
    private let localNodeClient: IOSCoreNodeClient?
    /// Whether a move or a blocked switch should hold the core's switch passes back.
    private let nodeMoving = MobileNodeMovingFlags()
    private let accountCredentials: AccountCredentialStore
    /// The fixture Sync Node's last accepted mutation shows over the mail (UI acceptance).
    private let showsDebugNodeMutations: Bool

    init() {
        launchTimingLogger.info("app_init")
        #if DEBUG
        // Before this launch seeds its own UI-acceptance fixture, clear out any left by a
        // previous one: each seeds a fresh UUID-named directory and never removes it. Ledger
        // Task 8.
        DebugUIAcceptanceFixtures.removeStale()
        let environment = ProcessInfo.processInfo.environment
        // UI acceptance starts from the defaults, whatever an earlier run left behind: these two
        // are kept per device, across launches, so one failed test would otherwise reach the next.
        if environment["PLAINPOST_MULTI_ACCOUNT_UI_ACCEPTANCE"] == "1"
            || environment["PLAINPOST_REALISTIC_MAIL_UI_ACCEPTANCE"] != nil {
            UserDefaults.standard.removeObject(forKey: "Mail.accountScope")
            UserDefaults.standard.removeObject(forKey: "Plainpost.iphone.actionLayout")
        }
        // Dictation in UI tests: a scripted transcriber, no microphone and no speech model.
        if let voice = environment["PLAINPOST_UI_TEST_VOICE"] {
            ComposeVoice.makeTranscriber = { ScriptedVoiceTranscriber(mode: voice) }
        }
        // Each UI run starts from its own idea of onboarding, not the last run's.
        if environment.keys.contains(where: { $0.hasSuffix("UI_ACCEPTANCE") || $0 == "PLAINPOST_STANDALONE_MAIL_E2E" }),
           environment["PLAINPOST_UI_TEST_ONBOARDING_KEEP"] != "1" {
            UserDefaults.standard.removeObject(forKey: OnboardingModel.stepKey)
            UserDefaults.standard.removeObject(forKey: OnboardingModel.completedKey)
        }
        if let step = environment["PLAINPOST_UI_TEST_ONBOARDING_STEP"] {
            UserDefaults.standard.set(step, forKey: OnboardingModel.stepKey)
        }
        // Open-speed measurement keeps the production shell around the fixture Node's mail.
        let perfNode = environment["PLAINPOST_PERF_NODE"]
        // The fixture Node is an existing install: an earlier test's onboarding state, with the
        // accounts not read yet on a slow connection, mustn't put Welcome over its mail.
        if perfNode != nil { UserDefaults.standard.set(true, forKey: OnboardingModel.completedKey) }
        let usesFixtureNode = perfNode != nil || environment["PLAINPOST_MULTI_ACCOUNT_UI_ACCEPTANCE"] == "1"
        showsDebugNodeMutations = environment["PLAINPOST_MULTI_ACCOUNT_UI_ACCEPTANCE"] == "1"
        #else
        showsDebugNodeMutations = false
        #endif
        let credentials = AccountCredentialStore()
        accountCredentials = credentials
        // The Sync Node runs in the phone's writer core (P6-h1): no NodeSessionBroker, so the core's lane is the
        // only sequence owner in the process.
        let nodeClient = (try? MobileSyncNodeKeychain.endpointStore()).map {
            IOSCoreNodeClient.production(credentials: credentials, endpointStore: $0)
        }
        localNodeClient = nodeClient
        MobilePushMailWake.nodeClient = nodeClient
        let (nodeAccountPage, nodeAccountActions) = Self.makeNodeAccountPage(credentials: credentials, nodeClient: nodeClient)
        nodeAccountPush = NodeAccountPushCoordinator(actions: nodeAccountActions, credentials: credentials)
        _nodeAccountPage = StateObject(wrappedValue: nodeAccountPage)
        let plainpostSyncModel = Self.makePlainpostSync(page: nodeAccountPage, credentials: credentials, nodeClient: nodeClient)
        _plainpostSync = StateObject(wrappedValue: plainpostSyncModel)
        _deviceAccount = StateObject(wrappedValue: Self.makeDeviceAccount(page: nodeAccountPage, plainpostSync: plainpostSyncModel, credentials: credentials, nodeClient: nodeClient))
        #if DEBUG
        // The UI fixtures seed moved tables through the store: a DEBUG seeding attach while they
        // seed (P4-f3); the app's own stores attach the core's file read-only, as in production.
        CoreStoreSeeding.debugApp = true
        if let perfNode {
            // Kept across launches (not removed as stale), so a relaunch opens cached mail.
            let directory = (FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first
                ?? FileManager.default.temporaryDirectory)
                .appendingPathComponent("Plainpost-node-perf-\(perfNode)", isDirectory: true)
            // A cold phone (a new install, a store reset): the kept database goes first.
            if environment["PLAINPOST_PERF_NODE_FRESH"] == "1" { try? FileManager.default.removeItem(at: directory) }
            localLaunchModel = MobileLocalMailLaunchModel(databaseURL: IOSLocalDatabaseProtection.databaseURL(in: directory))
        } else if let rawID = environment["PLAINPOST_APPROVAL_QUEUE_UI_ACCEPTANCE"],
           let acceptanceID = UUID(uuidString: rawID) {
            let directory = (FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first
                ?? FileManager.default.temporaryDirectory)
                .appendingPathComponent("Plainpost-approval-acceptance-\(acceptanceID.uuidString)", isDirectory: true)
            let databaseURL = IOSLocalDatabaseProtection.databaseURL(in: directory)
            do {
                try DebugApprovalQueueFixture.seed(databaseURL: databaseURL)
            } catch {
                fatalError("Approval Queue UI fixture could not be seeded: \(error)")
            }
            localLaunchModel = MobileLocalMailLaunchModel(databaseURL: databaseURL)
        } else if let rawID = environment["PLAINPOST_LOCAL_SEARCH_UI_ACCEPTANCE"],
                  let acceptanceID = UUID(uuidString: rawID) {
            let directory = (FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first
                ?? FileManager.default.temporaryDirectory)
                .appendingPathComponent("Plainpost-search-acceptance-\(acceptanceID.uuidString)", isDirectory: true)
            let databaseURL = IOSLocalDatabaseProtection.databaseURL(in: directory)
            do {
                try DebugLocalSearchFixture.seed(databaseURL: databaseURL)
            } catch {
                fatalError("Local search UI fixture could not be seeded: \(error)")
            }
            localLaunchModel = MobileLocalMailLaunchModel(databaseURL: databaseURL)
        } else if let rawID = environment["PLAINPOST_REALISTIC_MAIL_UI_ACCEPTANCE"],
                  let acceptanceID = UUID(uuidString: rawID) {
            let directory = (FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first
                ?? FileManager.default.temporaryDirectory)
                .appendingPathComponent("Plainpost-realistic-acceptance-\(acceptanceID.uuidString)", isDirectory: true)
            let databaseURL = IOSLocalDatabaseProtection.databaseURL(in: directory)
            do {
                // Two local accounts, starting on the first: a previous run's switch is forgotten.
                let secondAccount = environment["PLAINPOST_UI_TEST_SECOND_LOCAL_ACCOUNT"] == "1"
                if secondAccount {
                    UserDefaults.standard.removeObject(forKey: "plainpost.ios.selected-provider-account")
                }
                try DebugRealisticMailFixture.seed(
                    databaseURL: databaseURL,
                    now: DebugRealisticMailFixture.fixtureNow(environment),
                    secondAccount: secondAccount,
                    verificationCodeMail: environment["PLAINPOST_UI_TEST_VERIFICATION_CODE_MAIL"] == "1"
                )
            } catch {
                fatalError("Realistic mail UI fixture could not be seeded: \(error)")
            }
            localLaunchModel = MobileLocalMailLaunchModel(databaseURL: databaseURL)
        } else if let rawID = environment["PLAINPOST_ASK_MAIL_UI_ACCEPTANCE"],
                  let acceptanceID = UUID(uuidString: rawID) {
            let directory = (FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first
                ?? FileManager.default.temporaryDirectory)
                .appendingPathComponent("Plainpost-ask-mail-acceptance-\(acceptanceID.uuidString)", isDirectory: true)
            let databaseURL = IOSLocalDatabaseProtection.databaseURL(in: directory)
            do {
                try DebugAskMailFixture.seed(databaseURL: databaseURL)
            } catch {
                fatalError("Ask Mail UI fixture could not be seeded: \(error)")
            }
            localLaunchModel = MobileLocalMailLaunchModel(databaseURL: databaseURL)
        } else if let acceptanceID = environment["PLAINPOST_LOCAL_MAIL_UI_ACCEPTANCE"] {
            let directory = (FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first
                ?? FileManager.default.temporaryDirectory)
                .appendingPathComponent("Plainpost-local-acceptance-\(acceptanceID)", isDirectory: true)
            localLaunchModel = MobileLocalMailLaunchModel(databaseURL: IOSLocalDatabaseProtection.databaseURL(in: directory))
        } else if usesFixtureNode {
            // The fixture Sync Node's accounts, mirrored into a fresh database like a phone's.
            let directory = (FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first
                ?? FileManager.default.temporaryDirectory)
                .appendingPathComponent("Plainpost-node-acceptance-\(UUID().uuidString)", isDirectory: true)
            localLaunchModel = MobileLocalMailLaunchModel(databaseURL: IOSLocalDatabaseProtection.databaseURL(in: directory))
        } else {
            localLaunchModel = Self.productionLocalLaunchModel(nodeClient: nodeClient)
        }
        CoreStoreSeeding.debugApp = false
        // Every fixture launched with the fixture Sync Node (the approval fixture too) mirrors
        // it through the device-wide runtime, as a Node-account iPhone mirrors its Node.
        if usesFixtureNode {
            let sender = DebugTwoAccountNodeSender.fromEnvironment()
            DebugNodeScheduling.nodeSender = sender
            // The core's lane, served by the in-app fixture Node (DebugRouteNodeToHost).
            let fixtureClient = DebugTwoAccountNodeSender.coreNodeClient(serving: sender, databaseURL: localLaunchModel.databaseURL)
            localLaunchModel.nodeClient = fixtureClient
            MobilePushMailWake.nodeClient = fixtureClient
        }
        #else
        localLaunchModel = Self.productionLocalLaunchModel(nodeClient: nodeClient)
        #endif
        localLaunchModel.nodeSwitchMoving = { [nodeMoving] in nodeMoving.moving }
        // The writer core opens before any store (P4-f0): it creates `Core/core-mail.sqlite`, which
        // every connection of the app DB attaches, and every store reads the moved tables through it
        // (P5-r0b). (A fixture seeded above opened it already, `DebugFixtureCore`: this gets the same
        // core.) A failure is "Mail can't start".
        _coreStartFailure = State(initialValue: MobileLocalMailLaunchModel.startWriterCore(databaseURL: localLaunchModel.databaseURL))
        MobileBackgroundMailRefresh.shared.makeRuntime = { [localLaunchModel] in
            let runtime = try localLaunchModel.makeLocalRuntime()
            // A background pass alerts too: the Node's mailboxes stay its push's.
            MobileNodePushedMailboxes.refresh(runtime)
            return runtime
        }
        MobileAppIconBadge.start(databaseURL: localLaunchModel.databaseURL)
        nodeAccountPage.onMembershipChanged = {
            NotificationCenter.default.post(name: .plainpostNodeAccountChanged, object: nil)
        }
        #if DEBUG
        if environment["PLAINPOST_CONTACT_AUTOCOMPLETE_UI_ACCEPTANCE"] == "1" {
            _contactDirectory = StateObject(wrappedValue: .contactAutocompleteAcceptancePreview())
        } else {
            let usesUIFixtureContacts = usesFixtureNode
                || environment["PLAINPOST_LOCAL_MAIL_UI_ACCEPTANCE"] != nil
                || environment["PLAINPOST_APPROVAL_QUEUE_UI_ACCEPTANCE"] != nil
                || environment["PLAINPOST_REALISTIC_MAIL_UI_ACCEPTANCE"] != nil
            _contactDirectory = StateObject(wrappedValue: usesUIFixtureContacts ? .designPreview() : .system())
        }
        #else
        _contactDirectory = StateObject(wrappedValue: .system())
        #endif
    }

    var body: some Scene {
        WindowGroup {
            Group {
                #if DEBUG
                // The design kit gallery in place of the mail (and of onboarding's cover), for
                // `testCaptureDesignKit`.
                if ProcessInfo.processInfo.environment["PLAINPOST_DESIGN_KIT_PREVIEW"] == "1" {
                    DesignKitGallery()
                } else if let scenario = OnboardingSetupPreviewScenario.requested {
                    // Add your email in one state, on a scripted setup (`PLAINPOST_SETUP_PREVIEW`).
                    OnboardingSetupPreview(scenario: scenario)
                } else {
                    localMailRoot
                }
                #else
                localMailRoot
                #endif
            }
            #if DEBUG
            .modifier(DebugNodeMutationLog(isEnabled: showsDebugNodeMutations))
            #endif
            // The first message opened shouldn't wait for WebKit to start. A moment after launch,
            // so starting WebKit doesn't hold up the mail list's first rows.
            .task {
                try? await Task.sleep(for: .seconds(1))
                HTMLMessageWebViewPool.prewarm()
            }
            .onChange(of: scenePhase, initial: true) { _, phase in
                // Sends again only when the token, the key or the verified head changed.
                if phase == .active { nodeAccountPush.reconcile() }
            }
            .mailSiteIconDirectory(siteIconDirectory)
            // The one accent, post blue, as the Mac's windows wear it: system controls and
            // `.tint` styles take it instead of the system blue.
            .tint(PlainpostTokens.Palette.accent)
            #if DEBUG
            // The Sync Node page's Mail Accounts and move card over fixture accounts, for UI
            // acceptance and simulator screenshots.
            .overlay {
                if ProcessInfo.processInfo.environment["PLAINPOST_SYNC_NODE_MOVE_PREVIEW"] == "1" {
                    SyncNodeMovePreview()
                }
                // The Sync Node page with its membership missing and Reconnect offered (`address`: its prompt).
                if let missing = ProcessInfo.processInfo.environment["PLAINPOST_SYNC_NODE_MISSING_PREVIEW"], !missing.isEmpty {
                    SyncNodeMembershipMissingPreview(opensAddressPrompt: missing == "address")
                }
                // The Plainpost Sync turn-on flow over a fake server, for UI acceptance.
                if ProcessInfo.processInfo.environment["PLAINPOST_SYNC_TURN_ON_PREVIEW"] == "1" {
                    PlainpostSyncTurnOnPreview()
                }
                // The phone's week over a calendar design scenario, for `testWeekAllDayRowFoldsAndOpens`:
                // over the mail, whose runtime installs the calendar's rules.
                if let scenario = ProcessInfo.processInfo.environment["PLAINPOST_CALENDAR_WEEK_PREVIEW"], !scenario.isEmpty {
                    CalendarWeekPreviewScreen(scenario: scenario)
                }
                // The whole calendar over a design scenario, in any view (`CalendarPreviewScreen`).
                if let scenario = ProcessInfo.processInfo.environment["PLAINPOST_CALENDAR_PREVIEW"], !scenario.isEmpty {
                    CalendarPreviewScreen(scenario: scenario, mode: ProcessInfo.processInfo.environment["PLAINPOST_CALENDAR_PREVIEW_MODE"])
                }
            }
            #endif
            .onReceive(NotificationCenter.default.publisher(for: .plainpostAPNsToken)) { notification in
                guard let token = notification.object as? Data else { return }
                nodeAccountPush.didRegister(deviceToken: token)
            }
            .onReceive(NotificationCenter.default.publisher(for: .plainpostAPNsRegistrationFailed)) { notification in
                guard let error = notification.object as? Error else { return }
                nodeAccountPush.didFail(error: error)
            }
            .onReceive(NotificationCenter.default.publisher(for: .plainpostNodeAccountPushRegistrationDue)) { _ in
                nodeAccountPush.notificationsTurnedOn()
            }
            .onReceive(NotificationCenter.default.publisher(for: .plainpostNodeAccountPushTurnedOff)) { _ in
                nodeAccountPush.reconcile(force: true)
            }
            .onReceive(NotificationCenter.default.publisher(for: .plainpostNotificationTapped)) { notification in
                guard let request = notification.object as? MobileNotificationOpenRequest else { return }
                MobileNotificationTapGate.shared.handle(request)
            }
            .notificationPermission(notificationPermission)
            .onChange(of: scenePhase, initial: true) { _, phase in
                // The mail core checkpoints within a second as the app leaves (spec A5), and
                // resumes its mail jobs when it's back.
                switch phase {
                case .active: IOSCoreMailEngine.current?.lifecycle(.foreground)
                case .background:
                    IOSCoreMailEngine.current?.lifecycle(.suspending)
                    MobileCoreCheckpoint.settle()
                default: break
                }
                if phase == .background {
                    MobileBackgroundMailRefresh.shared.schedule()
                    #if DEBUG
                    MobileBackgroundMailRefresh.shared.debugRefreshOnBackground()
                    #endif
                }
                // A push may have set the badge while the app was away; set the app's own count.
                if phase == .active || phase == .background {
                    Task { await MobileAppIconBadge.refresh(force: true) }
                }
            }
            .mailContactDirectory(contactDirectory)
            .environment(\.plainpostNodeAccountPage, nodeAccountPage)
            // A shared `plainpost-join:` link opens Join with a Code.
            .onOpenURL { url in
                // A mailto link waits in the queue for the mail: it may arrive before anything has
                // mounted, or under onboarding.
                if url.scheme?.lowercased() == "mailto" {
                    mailtoRequests.open(url)
                } else {
                    _ = nodeAccountPage.openJoinLink(url)
                }
            }
            .environment(\.mailtoRequests, mailtoRequests)
            #if DEBUG
            .task {
                // UI acceptance: a mailto link that launched the app.
                if let link = ProcessInfo.processInfo.environment["PLAINPOST_UI_TEST_COLD_MAILTO"], let url = URL(string: link) {
                    mailtoRequests.open(url)
                }
            }
            #endif
            .nodeAccountJoinLinks(nodeAccountPage)
            .task { await nodeAccountPage.refresh() }
            .onReceive(NotificationCenter.default.publisher(for: .plainpostNodeAccountChanged)) { _ in
                localNodeAccountsAttempt += 1
                localRouteAttempt += 1
                nodeAccountPush.reconcile()
            }
        }
    }

    /// The iPhone runs its Node account's trust actions itself, through its core's lane (`NodeProxyRequest`
    /// with the signed request's digest, caller service; P6-h1) and the device's own key. It may create the
    /// device identity. Join and recovery build their own session under the custody lease.
    private static func makeNodeAccountPage(credentials: AccountCredentialStore, nodeClient: IOSCoreNodeClient?) -> (NodeAccountPageModel, NodeAccountTrustActions?) {
        let profileStore = MobileSyncNodeKeychain.bootstrapProfileStore()
        let notify: @Sendable () async -> Void = {
            await MainActor.run { NotificationCenter.default.post(name: .plainpostNodeAccountChanged, object: nil) }
        }
        let performer: any NodeAccountTrustRunner
        var actions: NodeAccountTrustActions?
        if let nodeClient, let endpointStore = try? MobileSyncNodeKeychain.endpointStore() {
            var environment = NodeAccountTrustActions.Environment(
                credentials: credentials,
                endpointStore: endpointStore,
                profileStore: profileStore,
                platform: .ios,
                createsIdentity: true,
                trustSender: {
                    guard nodeClient.nodeAccount?.activeMembership().map({ !$0.removed }) == true else { throw NodeSessionBrokerError.noEnrolledNode }
                    return try nodeClient.hostSender
                },
                // The session's own monitor: one place verifies a removal and ends the session.
                synchronize: {
                    guard let monitor = nodeClient.trustMonitor() else { throw NodeSessionBrokerError.unavailable }
                    return try await monitor.synchronize()
                },
                sessionChanged: {
                    await nodeClient.invalidate()
                    await notify()
                },
                sessionEnded: {
                    await nodeClient.invalidate()
                    nodeClient.nodeAccount?.removal.fire()
                    await notify()
                },
                custodyLease: { body in try await nodeClient.withCustodyLease(.join, body) }
            )
            // Reconnect picks the chain of the Node the kept accounts belong to (`NodeAccountReconnect`).
            environment.reconnectEvidence = { nodeClient.reconnectEvidence() }
            environment.addressesByNode = { nodeClient.addressesByNode() }
            environment.statusByNode = { nodeClient.statusByNode() }
            // A command for a membership the page chose (#76) goes over that membership's own client and monitor.
            environment.membershipSender = { accountID in
                guard nodeClient.isLiveMembership(accountID.rawValue) else { throw NodeSessionBrokerError.noEnrolledNode }
                return try nodeClient.hostSender(nodeAccountID: accountID.rawValue)
            }
            environment.membershipSynchronize = { accountID in
                guard let monitor = nodeClient.trustMonitor(nodeAccountID: accountID.rawValue) else { throw NodeSessionBrokerError.unavailable }
                return try await monitor.synchronize()
            }
            let runner = NodeAccountTrustActions(environment: environment)
            performer = runner
            actions = runner
        } else {
            performer = UnavailableNodeTrustPerformer()
        }
        let page = NodeAccountPageModel(dependencies: .init(
            performer: performer,
            authenticator: LocalApprovalAuthenticatorFactory.defaultAuthenticator(),
            deviceLabel: UIDevice.current.name,
            profileStore: profileStore,
            localMembershipHint: NodeAccountPageModel.keychainHint(credentials.makeNodeAccountStore()),
            // The setup page's Reconnect: a chain this iPhone still holds that lists it, unless the person chose Stop
            // Using (the Keychain, no Node).
            reconnectHint: { [nodeAccounts = credentials.makeNodeAccountStore()] in
                NodeAccountReconnect.offeredOnSetUpPage(credentials: credentials, nodeAccounts: nodeAccounts, platform: .ios)
            },
            recoverDevice: { key, origin, label, dropping, expected in
                let recovery = try NodeAccountRecovery(credentials: credentials, nodeAccounts: credentials.makeNodeAccountStore(), endpointStore: MobileSyncNodeKeychain.endpointStore(), platform: .ios)
                // Recovery replaces the session: under the custody lease, so the core's lane parks meanwhile.
                try await Self.underCustodyLease(nodeClient) {
                    _ = try await recovery.recover(key: key, origin: origin, label: label, dropping: dropping, expectedNodeID: expected)
                }
            },
            pendingRecovery: { try credentials.makeNodeAccountStore().loadPendingRecovery() != nil },
            resumeRecovery: {
                let recovery = try NodeAccountRecovery(credentials: credentials, nodeAccounts: credentials.makeNodeAccountStore(), endpointStore: MobileSyncNodeKeychain.endpointStore(), platform: .ios)
                let resumed = MobileFlag()
                try await Self.underCustodyLease(nodeClient) {
                    if try await recovery.resume(confirmed: true) != nil { resumed.set() }
                }
                return resumed.value
            },
            cancelRecovery: { try credentials.makeNodeAccountStore().clearPendingRecovery() }
        ))
        // Notifications (Batch 7): Sign in with Apple and Plainpost's server here, the
        // Node through the runner; once on, this iPhone registers its push token.
        // Central is the bundle's; the selection older builds stored is dead data.
        CentralServerConfigurationResolver.removeStoredSelection()
        page.notificationsDriver = NodeAccountPageModel.NotificationsDriver(
            configuredOrigin: {
                guard case .configured(let server) = CentralServerConfigurationResolver.resolve() else { return nil }
                return server.origin
            },
            signIn: { nonce in try await AppleStepUpSignIn.authorize(nonce: nonce).identityToken },
            verify: { document in try BootstrapKeyManifestStore.fromCore().verifyCentralDocument(document) },
            turnedOn: {
                NotificationCenter.default.post(name: .plainpostNodeAccountPushRegistrationDue, object: nil)
            },
            turnedOff: {
                NotificationCenter.default.post(name: .plainpostNodeAccountPushTurnedOff, object: nil)
            }
        )
        return (page, actions)
    }

    /// Runs a recovery step under the custody lease when the phone has a Node client (else as it is).
    private static func underCustodyLease(_ nodeClient: IOSCoreNodeClient?, _ body: @escaping @Sendable () async throws -> Void) async throws {
        guard let nodeClient else { return try await body() }
        try await nodeClient.withCustodyLease(.recovery, body)
    }

    /// The iPhone's Plainpost Sync flow. The app holds the one hosted Central client, its session
    /// in the app's own Keychain group; it is made only when the flow first needs it, so an iPhone
    /// that never turns Plainpost Sync on asks nothing. The Node's `hosted` status comes over the
    /// app's own Node session.
    private static func makeDeviceAccount(page: NodeAccountPageModel, plainpostSync: PlainpostSyncModel, credentials: AccountCredentialStore, nodeClient: IOSCoreNodeClient?) -> DeviceAccountModel {
        #if DEBUG
        if ProcessInfo.processInfo.environment["PLAINPOST_UI_TEST_CALENDAR_FRESH"] == "1" {
            UserDefaults.standard.removeObject(forKey: "Plainpost.iphone.calendarMode")
        }
        switch ProcessInfo.processInfo.environment["PLAINPOST_UI_TEST_CALENDAR"] {
        case "connecting":
            return DeviceAccountModel(isNodeAccount: true, calendarAuthorityFactory: { throw AccountRuntimeError.secretUnavailable })
        // A Direct Google account whose calendar waits for Google's consent, with a fake consent (P7-g2).
        case DebugGoogleConsentCalendar.scenario:
            return DebugGoogleConsentCalendar.deviceAccount()
        // A seeded core's calendar under the local fixture's mail, for UI acceptance (P7-seed): the seeded week, or
        // Settings › Calendars with no account yet (every setup fails with a cause) or with two.
        case let value?:
            if let scenario = DebugSeededCalendar.Scenario(rawValue: value), let transport = seededCalendarTransport() {
                return DebugSeededCalendar.deviceAccount(scenario, transport: transport)
            }
        default:
            break
        }
        #endif
        // The calendar is the in-process core's (P7-u1, P7-u2): for a Node-backed account the core is the Node's
        // calendar client, for a Direct account its own device engine (its own CalDAV server and password); the
        // sending mailboxes stay the app's Node reads (`NodeProxyRequest`, caller app; P6-h1).
        return .iPhone(page: page, plainpostSync: plainpostSync, credentials: credentials, nodeClient: {
            guard let nodeClient, nodeClient.sessions.nodeAccountID() != nil else { throw NodeSessionBrokerError.noEnrolledNode }
            return NodeSyncClient(sender: nodeClient.appSender)
        }, calendarTransport: IOSCoreMailEngine.calendarTransport())
    }

    #if DEBUG
    /// The seeded calendar's core (`PlainpostCoreRuntime.openSeededCalendarCore`), in the app's temporary folder; its
    /// changes reach the calendar as the in-process engine's do.
    private static func seededCalendarTransport() -> CoreCalendarTransport? {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("PlainpostSeededCalendar", isDirectory: true)
        guard let core = try? PlainpostCoreRuntime.openSeededCalendarCore(directory: directory, calendarChanged: {
            CoreChangeSignal.post(CoreChangeSignal.calendarChanged($0))
        }) else { return nil }
        return CoreCalendarTransport(call: { try core.calendarCall($0) }, submit: { try await core.calendarSubmit($0) })
    }
    #endif

    private static func makePlainpostSync(page: NodeAccountPageModel, credentials: AccountCredentialStore, nodeClient: IOSCoreNodeClient?) -> PlainpostSyncModel {
        let nodeAccounts = credentials.makeNodeAccountStore()
        let central = PlainpostSyncCentral(
            origin: {
                guard case .configured(let server) = CentralServerConfigurationResolver.resolve() else { return nil }
                return server.origin
            },
            sessions: { KeychainHostedSessionStore(accessGroup: PlainpostIOSAppKeychain.accessGroup) }
        )
        let memberNodeID: @MainActor () -> String? = {
            guard let membership = try? nodeAccounts.loadActiveMembership(), !membership.removed else { return nil }
            return membership.nodeID.rawValue
        }
        let model = PlainpostSyncModel(page: page, dependencies: .init(
            central: { central.client() },
            centralOrigin: { central.configuredOrigin() },
            appleSignIn: { nonce in try await AppleStepUpSignIn.authorize(nonce: nonce).identityToken },
            // Passkeys for the build's relying party (PLAINPOST_PASSKEY_RP_ID); the window is the key one.
            passkeys: HostedPasskeyAuthorizer.bundled(),
            linkVerify: { document in try BootstrapKeyManifestStore.fromCore().verifyCentralDocument(document) },
            localNodeID: memberNodeID,
            hostedNodeState: {
                guard memberNodeID() != nil else { return nil }
                guard let nodeClient else { throw NodeSessionBrokerError.noEnrolledNode }
                return try await NodeSyncClient(sender: nodeClient.appSender).status().hosted
            },
            platform: .ios,
            turnOnOffered: PlainpostSyncAvailability.isTurnOnOffered(),
            purchases: PlainpostSyncStoreKit()
        ))
        // The app's words follow whether this iPhone's Node is Plainpost Sync's, remembered for the
        // next launch. A UI-acceptance launch (any PLAINPOST_ fixture variable) neither reads nor
        // writes it, so one fixture's hosted Node can't change the next one's words.
        #if DEBUG
        let isFixtureLaunch = ProcessInfo.processInfo.environment.keys.contains { $0.hasPrefix("PLAINPOST_") }
        NodeWording.follow(model, persistingIn: isFixtureLaunch ? nil : .standard)
        #else
        NodeWording.follow(model, persistingIn: .standard)
        #endif
        return model
    }

    @ViewBuilder
    private var localMailRoot: some View {
        VStack(spacing: 0) {
            if let coreStartFailure {
                MailCantStartView(
                    coreStartFailure,
                    reset: MobileLocalMailLaunchModel.storageResetAction(databaseURL: localLaunchModel.databaseURL)
                ) {
                    self.coreStartFailure = MobileLocalMailLaunchModel.startWriterCore(databaseURL: localLaunchModel.databaseURL)
                    if self.coreStartFailure == nil { localRouteAttempt += 1 }
                }
            } else {
                let routeResult = localRouteResult
                switch routeResult {
                case .success(let route):
                    if let localTransitionError {
                        AppShellStatusMessage(.error, localTransitionError, compact: true)
                    }
                    if case .nodeUnavailable = route {
                        Button("Try Again") { localRouteAttempt += 1 }
                            .accessibilityIdentifier("local-mail.retry-node")
                    }
                    // A core that finds the storage damaged asks to Reset Mail Storage (STO-5), as on the Mac: the
                    // writer core resets in process and the mail resyncs.
                    MailStorageDamagePromptHost(
                        action: MobileLocalMailLaunchModel.storageResetAction(databaseURL: localLaunchModel.databaseURL)
                    ) {
                    MobileMailRootView(
                        readOnlyReason: localNodeReadOnlyReason(route),
                        route: route,
                        localLaunchModel: localLaunchModel,
                        contactDirectory: contactDirectory,
                        // Not offered while a switch is blocked or an attach is already running.
                        // Attaches the account page's account: selecting it keeps the device-wide
                        // route (a Direct selection opens every Direct account) and names the
                        // account the attach flow moves.
                        useSyncNodeForAccount: localOffersSyncNode(route) && !localAccountSwitchBlocked && !localNodeAttachInProgress
                            ? { accountID in Task { await syncNodeAccountMove.moveOne(accountID) } } : nil,
                        syncNodeAccountMove: localOffersSyncNode(route) && !localAccountSwitchBlocked ? syncNodeAccountMove : nil,
                        syncNodeSignInAgain: localNodeClient == nil ? nil : syncNodeSignInAgain,
                        plainpostSync: plainpostSync,
                        deviceAccount: deviceAccount,
                        onLocalAccountSetupConnected: { accountID in
                            selectLocalAccount(accountID)
                        },
                        onLocalAccountSwitchBlockedChanged: { blocked in
                            localAccountSwitchBlocked = blocked
                            nodeMoving.setBlocked(blocked)
                            // Like `syncNodeAccountMove` above: no move offers while a switch is blocked.
                            plainpostSync.attach(
                                moves: blocked ? nil : syncNodeAccountMove, connectCalendar: deviceAccount.plainpostSyncCalendarConsent)
                        }
                    )
                    }
                case .failure(let error):
                    AppShellPrompt.failure(
                        title: "Mail unavailable", message: error.localizedDescription,
                        actions: [AppShellPromptAction("Try again", identifier: "local-mail.retry-route") { localRouteAttempt += 1 }])
                }
            }
        }
        // A move shows its progress in a centered card over everything, not above the mail.
        .syncNodeMoveProgress(syncNodeAccountMove)
        .onReceive(MailStoreChangeSignal.mainThreadChanges) { scope in
            guard scope == .accounts || scope == .all else { return }
            // An account removed in the session stops being the selected one (#103).
            if let held = localSelectedAccountID, let ids = try? localLaunchModel.accountIDs() {
                localSelectedAccountID = MailAccountSelection.keeping(held, in: ids)
            }
            refreshSyncNodeAccountMove()
            Task { @MainActor in
                // The first accounts, added from the Sync Node, open the mail.
                if case .success(.localSetup) = localRouteResult { localRouteAttempt += 1 }
            }
        }
        .task(id: localRouteAttempt) {
            syncNodeAccountMove.move = { accountID in await moveDirectAccountToNode(accountID) }
            syncNodeAccountMove.moveWithAppPassword = { accountID, appPassword in
                await moveDirectAccountToNode(accountID, appPassword: appPassword)
            }
            syncNodeAccountMove.checkPendingSwitches = { await checkPendingNodeSwitches() }
            syncNodeSignInAgain.signIn = { email, appPassword in await signNodeAccountInAgain(email, appPassword: appPassword) }
            refreshSyncNodeAccountMove()
            // Plainpost Sync's checklist moves accounts the same way, and connects Google Calendar as the Mac's does.
            plainpostSync.attach(
                moves: localAccountSwitchBlocked ? nil : syncNodeAccountMove, connectCalendar: deviceAccount.plainpostSyncCalendarConsent)
        }
        // The core's switcher switches an account the Sync Node is catching up with as soon as the Node's copy is
        // ready (P6-h1); while the app is active the account rows follow its pending switches: on foreground, on
        // each accounts change, and once a minute only while one waits (`NodePendingSwitchFollower`, as the Mac).
        .task(id: scenePhase) {
            guard scenePhase == .active else { return }
            await pendingSwitchFollower.follow { await checkPendingNodeSwitches() }
        }
        .task(id: localNodeAccountsAttempt) {
            // A device whose accounts are all on its Sync Node has nothing else to open: its client starts now, to add
            // them. One with mail to show starts it with the foreground mail work, after the first rows (G3).
            guard MobileLocalMailLaunchModel.startsNodeClientBeforeForeground(
                attempt: localNodeAccountsAttempt, route: localRouteResult) else { return }
            if await localLaunchModel.addSyncNodeAccounts() { localRouteAttempt += 1 }
        }
    }

    private func localOffersSyncNode(_ route: MobileMailRoute) -> Bool {
        if case .allDirect = route, localNodeClient != nil { return true }
        return false
    }

    /// Names the account the attach flow moves, or the account just set up.
    @discardableResult
    private func selectLocalAccount(_ accountID: AccountID) -> Bool {
        do {
            try localLaunchModel.selectAccountID(accountID)
            localTransitionError = nil
            localSelectedAccountID = accountID
            return true
        } catch {
            localTransitionError = error.localizedDescription
            return false
        }
    }

    private var localRouteResult: Result<MobileMailRoute, Error> {
        Result {
            #if DEBUG
            if ProcessInfo.processInfo.environment["PLAINPOST_LOCAL_ROUTE_FAIL_ONCE"] == "1",
               localRouteAttempt == 0 {
                throw PlainpostError.permissionDenied("Temporary local mail error.")
            }
            #endif
            _ = localRouteAttempt
            let accountID = try localLaunchModel.selectedAccountID(holding: localSelectedAccountID)
            return try localLaunchModel.route(for: accountID)
        }
    }

    private func localNodeReadOnlyReason(_ route: MobileMailRoute) -> MobileReadOnlyReason? {
        #if DEBUG
        // Opens the Direct accounts' cached mail read-only, for read-only UI acceptance.
        if ProcessInfo.processInfo.environment["PLAINPOST_UI_TEST_READ_ONLY_MAIL"] == "1",
           case .allDirect = route {
            return .offlineLease(expiresAt: nil)
        }
        #endif
        return nil
    }

    /// The accounts the Sync Node page offers to move: those still synced from this iPhone,
    /// and the ones waiting for the Node to catch up.
    private func refreshSyncNodeAccountMove() {
        let direct = ((try? localLaunchModel.accountChoices()) ?? []).filter { !$0.viaSyncNode }
        let kinds = (try? localLaunchModel.accountKinds()) ?? [:]
        syncNodeAccountMove.refresh(directAccounts: direct.map {
            .init(id: $0.id, email: $0.email ?? $0.account?.email.rawValue ?? $0.title, kind: kinds[$0.id] ?? .password)
        })
        Task { await checkPendingNodeSwitches() }
    }

    /// Gives the Sync Node its own copy of a Direct account. Once the Node has it the move is
    /// done: the account switches now if the Node's copy is ready, or on its own once the
    /// Node has caught up. Its mail stays on screen meanwhile.
    private func moveDirectAccountToNode(_ accountID: AccountID, appPassword: String? = nil) async -> SyncNodeAccountMoveModel.Outcome {
        let email = ((try? localLaunchModel.accountChoices()) ?? []).first { $0.id == accountID }?.email
        guard let nodeClient = localNodeClient, !localAccountSwitchBlocked, !localNodeAttachInProgress else {
            return .failed("Finish what you’re writing or sending, then try again.")
        }
        guard selectLocalAccount(accountID) else {
            return .failed(localTransitionError ?? "This account is no longer on this iPhone.")
        }
        localNodeAttachInProgress = true
        nodeMoving.setMoving(true)
        defer { nodeMoving.setMoving(false) }
        localTransitionError = nil
        // The membership the Sync Node page shows (#76; nil: the active one).
        let target = syncNodeAccountMove.targetMembershipID
        var notKept: NodeAccountMove.NotKeptHere?
        do {
            try await localLaunchModel.giveSelectedDirectAccountToNode(
                nodeClient: nodeClient, google: Self.nodeGoogleSignIn(nodeClient: nodeClient, nodeAccountID: target),
                appPassword: appPassword, microsoft: Self.nodeMicrosoftSignIn, nodeAccountID: target)
        } catch let failure as NodeAccountMove.NotKeptHere {
            // The Node has the account: the move goes on, and says what this iPhone couldn't keep (#102).
            notKept = failure
        } catch NodeAccountMove.Failure.appPasswordRequired {
            localNodeAttachInProgress = false
            return .appPasswordRequired
        } catch let NodeAccountMove.Failure.adminConsentRequired(tenant, clientID) {
            localNodeAttachInProgress = false
            return .adminConsentRequired(tenant: tenant, clientID: clientID)
        } catch NodeAccountMove.Failure.unsupportedProvider {
            localNodeAttachInProgress = false
            return .outlookNotSetUp
        } catch {
            localNodeAttachInProgress = false
            NodeAccountSwitchDiagnosis.log(.give, error)
            return .failed(MobileLocalMailLaunchModel.attachFailureMessage(error, email: email),
                           code: MobileLocalMailLaunchModel.attachFailureCode(error))
        }
        // The core's switcher records the switch and makes it now if the Node's copy is already ready (P6-sw).
        let outcome = await localLaunchModel.attachToNode(accountID, email: email, nodeAccountID: target)
        localNodeAttachInProgress = false
        await checkPendingNodeSwitches()
        switch outcome {
        case .moved:
            // The runtime opens again with the account on the Node.
            localRouteAttempt += 1
            refreshSyncNodeAccountMove()
            return notKept.map { .notKeptHere(switchPending: false, $0.message, code: $0.code) } ?? .moved
        case .switchPending:
            return notKept.map { .notKeptHere(switchPending: true, $0.message, code: $0.code) } ?? .switchPending
        case let .failed(message, code):
            return .failed(message, code: code)
        }
    }

    /// Gmail on an older Node without app passwords: the user signs in to Google with the
    /// Node's own client, and the Node redeems the one-time code itself. A move and Sign In
    /// Again use the same sign-in. #76: the Node the code is for: the target membership's
    /// (`nodeAccountID`, a move; nil: the first's) or the one serving `accountID` (Sign In Again).
    private static func nodeGoogleSignIn(
        nodeClient: IOSCoreNodeClient, nodeAccountID: String? = nil, accountID: String? = nil
    ) -> NodeAccountMove.GoogleSignIn {
        NodeAccountMove.GoogleSignIn(
            // That Node's calendar capabilities, from the writer core (`CalendarCapabilities`).
            clientID: {
                guard let core = nodeClient.writerCore else { throw NodeSessionBrokerError.unavailable }
                return try await CoreCalendarService.pairedNodeGoogleClientID(
                    nodeAccountID: nodeAccountID, accountID: accountID, envelope: { try await core.calendarSubmit($0) })
            },
            authorize: { @MainActor clientID, loginHint in
                do {
                    return try await IOSNodeGoogleSignIn().authorize(clientID: clientID, loginHint: loginHint)
                } catch GmailOAuthAuthorizer.Error.timedOut {
                    throw GmailOAuthAuthorizer.Error.cancelled
                }
            }
        )
    }

    /// Outlook: the user signs in to Microsoft with the Node's own client, and the Node redeems
    /// the one-time code itself. A move and Sign In Again use the same sign-in.
    private static let nodeMicrosoftSignIn = NodeAccountMove.MicrosoftSignIn { @MainActor clientID, loginHint, scopes in
        do {
            return try await IOSNodeMicrosoftSignIn().authorize(clientID: clientID, loginHint: loginHint, scopes: scopes)
        } catch IOSMailOAuthSession.Failure.cancelled {
            throw GmailOAuthAuthorizer.Error.cancelled
        } catch IOSMailOAuthSession.Failure.denied {
            throw GmailOAuthAuthorizer.Error.denied
        }
    }

    /// Sign In Again for a Gmail or Outlook account the Sync Node can't sign in to: the Gmail app
    /// password the user entered, or a Microsoft sign-in on this iPhone with the Node's client,
    /// given to the Node for the account's own logical mailbox. The account stays the Node's;
    /// the Node syncs it again.
    private func signNodeAccountInAgain(_ email: String, appPassword: String?) async -> SyncNodeSignInAgainModel.Outcome {
        guard let nodeClient = localNodeClient else { return .failed(NodeWording.current.isHosted ? PlainpostSyncCopy.notConnected : "Plainpost Sync isn’t set up on this iPhone.") }
        nodeMoving.setMoving(true)
        defer { nodeMoving.setMoving(false) }
        do {
            // The Node that serves the account (#76): its own Google client.
            let accountID = ((try? localLaunchModel.accountChoices()) ?? [])
                .first { $0.email?.caseInsensitiveCompare(email) == .orderedSame }?.id.rawValue
            try await localLaunchModel.signNodeAccountInAgain(
                email: email, nodeClient: nodeClient,
                google: Self.nodeGoogleSignIn(nodeClient: nodeClient, accountID: accountID),
                appPassword: appPassword, microsoft: Self.nodeMicrosoftSignIn)
        } catch let failure as NodeAccountMove.NotKeptHere {
            // The Node is signed in again; only this iPhone's fallback is missing (#102).
            return .signedInNotKeptHere(failure.message, code: failure.code)
        } catch {
            NodeAccountSwitchDiagnosis.log(.give, error)
            return .failed(MobileLocalMailLaunchModel.attachFailureMessage(error, email: email),
                           code: MobileLocalMailLaunchModel.attachFailureCode(error))
        }
        return .signedIn
    }

    /// Reads the core's pending switches for the account rows; true while one waits for the Node's copy. An account
    /// the core switched since the last look opens again in the runtime.
    @discardableResult
    private func checkPendingNodeSwitches() async -> Bool {
        let choices = (try? localLaunchModel.accountChoices()) ?? []
        guard let nodeClient = localLaunchModel.nodeClient,
              let states = await nodeClient.pendingSwitchStates(
                emails: Dictionary(choices.compactMap { choice in choice.email.map { (choice.id, $0) } }, uniquingKeysWith: { first, _ in first }))
        else { return false }
        let pending = Set(states.keys)
        let switched = localPendingNodeSwitches.subtracting(pending).filter { accountID in
            ((try? localLaunchModel.accountChoices()) ?? []).contains { $0.id == accountID && $0.viaSyncNode }
        }
        localPendingNodeSwitches = pending
        syncNodeAccountMove.refresh(pendingSwitches: states)
        if !switched.isEmpty {
            localRouteAttempt += 1
            refreshSyncNodeAccountMove()
        }
        return states.values.contains { if case .problem = $0 { return false }; return true }
    }

    /// The device's mail: every Direct account, and every Sync Node account mirrored through
    /// the device's Node session.
    private static func productionLocalLaunchModel(nodeClient: IOSCoreNodeClient?) -> MobileLocalMailLaunchModel {
        let model = MobileLocalMailLaunchModel()
        model.nodeClient = nodeClient
        return model
    }
}

// MARK: Node-account push (Batch 7)

extension Notification.Name {
    /// Notifications were turned on for this iPhone's Node account: register its push token.
    static let plainpostNodeAccountPushRegistrationDue = Notification.Name("PlainpostNodeAccountPushRegistrationDue")
    /// Notifications were turned off for this iPhone's Node account: leave the Node path.
    static let plainpostNodeAccountPushTurnedOff = Notification.Name("PlainpostNodeAccountPushTurnedOff")
    /// A registration with the Node finished: whether the Node pushes this iPhone's alerts
    /// may have changed (`NodeAccountPushCoordinator.isActive`).
    static let plainpostNodeAccountPushChanged = Notification.Name("PlainpostNodeAccountPushChanged")
}

/// This iPhone's push for its Node account (Batch 7): its APNs token holder and the
/// registration with the Node. Runs at launch and on return to the foreground (sending only
/// on a change), when the token changes, when the Node account changes, and after
/// notifications are turned on or off.
@MainActor
final class NodeAccountPushCoordinator {
    nonisolated static let keychainGroup = Bundle.main.object(forInfoDictionaryKey: "PLAINPOST_NOTIFICATION_KEYCHAIN_GROUP") as? String

    private let tokens = APNsTokenProvider()
    private let registration: NodeAccountPushRegistration?
    private var task: Task<Void, Never>?
    private var queuedForce: Bool?

    init(actions: NodeAccountTrustActions?, credentials: AccountCredentialStore) {
        guard let actions else {
            registration = nil
            return
        }
        let tokens = tokens
        registration = NodeAccountPushRegistration(dependencies: .init(
            actions: actions,
            nodeAccounts: credentials.makeNodeAccountStore(),
            store: NotificationKeychainStore(accessGroup: Self.keychainGroup),
            permissionGranted: {
                let status = await UNUserNotificationCenter.current().notificationSettings().authorizationStatus
                return status == .authorized || status == .provisional || status == .ephemeral
            },
            token: { try await tokens.token() },
            topic: Bundle.main.bundleIdentifier ?? "com.marynavdovenko.Plainpost.iOS",
            environment: NotificationEnvironment.currentApp.rawValue,
            staleRouteMarker: .init(
                isPresent: { UserDefaults.standard.object(forKey: Self.legacySyncNodePushedMailboxesKey) != nil },
                clear: { UserDefaults.standard.removeObject(forKey: Self.legacySyncNodePushedMailboxesKey) }
            )
        ))
    }

    /// What builds with the Plainpost Account kept while a Sync Node pushed for this iPhone
    /// (gone since): read once at launch as a sign the Node may still be pushing to it.
    nonisolated static let legacySyncNodePushedMailboxesKey = "Plainpost.notifications.syncNodePushedMailboxes"

    /// Whether this device's pushes come through its Node account (the Node's context is
    /// saved for the notification extension).
    nonisolated static var isActive: Bool {
        NodeAccountPushRegistration.isActive(store: NotificationKeychainStore(accessGroup: keychainGroup))
    }

    func reconcile(force: Bool = false) {
        guard let registration else { return }
        guard task == nil else {
            queuedForce = (queuedForce ?? false) || force
            return
        }
        task = Task { [weak self] in
            await registration.reconcile(force: force)
            NotificationCenter.default.post(name: .plainpostNodeAccountPushChanged, object: nil)
            guard let self else { return }
            self.task = nil
            if let queued = self.queuedForce {
                self.queuedForce = nil
                self.reconcile(force: queued)
            }
        }
    }

    func didRegister(deviceToken: Data) {
        if tokens.didRegister(deviceToken: deviceToken) { reconcile(force: true) }
    }

    func didFail(error: Error) { tokens.didFail(error: error) }

    /// After Turn On: asks iOS for permission once, then registers.
    func notificationsTurnedOn() {
        Task { [weak self] in
            let center = UNUserNotificationCenter.current()
            if await center.notificationSettings().authorizationStatus == .notDetermined {
                _ = try? await center.requestAuthorization(options: [.alert, .badge, .sound])
            }
            self?.reconcile(force: true)
        }
    }
}

/// Whether the core's switch passes should leave the accounts alone (`NodeSwitchMoving`): a move or Sign In Again is
/// giving the Node an account, or a switch is blocked (something unsent is being written).
final class MobileNodeMovingFlags: @unchecked Sendable {
    private let lock = NSLock()
    private var movingNow = false
    private var blocked = false

    var moving: Bool { lock.withLock { movingNow || blocked } }
    func setMoving(_ value: Bool) { lock.withLock { movingNow = value } }
    func setBlocked(_ value: Bool) { lock.withLock { blocked = value } }
}

/// A flag set from a `@Sendable` closure.
final class MobileFlag: @unchecked Sendable {
    private let lock = NSLock()
    private var isSet = false
    var value: Bool { lock.withLock { isSet } }
    func set() { lock.withLock { isSet = true } }
}
