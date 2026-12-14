import SwiftUI
import PlainpostCore
import PlainpostCoreNodeStore
import PlainpostServiceIPC
import PlainpostCoreBridge
import PlainpostAccountRuntime
import PlainpostDB
import PlainpostProtocolTypes
#if DEBUG
@_spi(DesignPreview) import PlainpostUI
#else
import PlainpostUI
#endif
import AppKit
import Combine
import ServiceManagement
@preconcurrency import UserNotifications

#if DEBUG
@MainActor
enum PlainpostDebugMailboxUIAcceptance {
    static let environmentKey = "PLAINPOST_MAILBOX_UI_ACCEPTANCE"
    static let composerPresentationPolicy = ComposerPresentationPolicy.snapshotWindow

    enum Error: Swift.Error, Equatable {
        case invalidValue
        case conflictsWithSyncAcceptance
    }

    static func resolve(
        environment: [String: String],
        syncAcceptanceConfigured: Bool = false
    ) throws -> Bool {
        guard let value = environment[environmentKey] else {
            return false
        }
        guard value == "1" else {
            throw Error.invalidValue
        }
        guard !syncAcceptanceConfigured else {
            throw Error.conflictsWithSyncAcceptance
        }
        return true
    }
}

@MainActor
enum PlainpostDebugMailboxScrollProfile {
    static let environmentKey = "PLAINPOST_MAILBOX_SCROLL_PROFILE"

    static func resolve(environment: [String: String]) throws -> Bool {
        guard let rawValue = environment[environmentKey] else { return false }
        guard rawValue == "1" else {
            throw PlainpostDebugMailboxUIAcceptance.Error.invalidValue
        }
        return true
    }
}

@MainActor
enum PlainpostDebugWindowlessAcceptance {
    static func shouldConfigure(environment: [String: String]) -> Bool {
        environment["PLAINPOST_ACCEPTANCE_MODE"] != "smart-inbox"
    }

    static func perform(
        closeUserFacingWindows: () -> Void,
        userFacingWindowCount: () -> Int,
        setAccessoryPolicy: () -> Void,
        writeStatus: () throws -> Void
    ) async throws {
        closeUserFacingWindows()
        setAccessoryPolicy()
        for _ in 0..<100 {
            if userFacingWindowCount() == 0 {
                try writeStatus()
                return
            }
            closeUserFacingWindows()
            try await Task.sleep(for: .milliseconds(50))
        }
        throw CancellationError()
    }
}

@MainActor
struct PlainpostApplicationPresentationDependencies {
    let contactDirectory: ContactDirectoryModel
    let siteIconDirectory: SiteIconDirectoryModel

    static func debugAcceptance(
        rootURL: URL,
        makeSystemContacts: () -> ContactDirectoryModel = { .system() },
        makeSystemSiteIcons: () -> SiteIconDirectoryModel = { .system() }
    ) throws -> Self {
        // The factories are intentionally accepted for an observable contract:
        // a fully resolved acceptance configuration must never call them.
        _ = makeSystemContacts
        _ = makeSystemSiteIcons
        return Self(
            contactDirectory: .designPreview(),
            siteIconDirectory: try .debugAcceptance(rootURL: rootURL)
        )
    }
}
#endif
@MainActor
final class PlainpostApplicationPresenceController {
    private let currentActivationPolicy: () -> NSApplication.ActivationPolicy
    private let setActivationPolicy: (NSApplication.ActivationPolicy) -> Void
    private let hasUserFacingWindow: () -> Bool
    private let activateAfterPresentation: () -> Void

    init(
        currentActivationPolicy: @escaping () -> NSApplication.ActivationPolicy = {
            NSApp.activationPolicy()
        },
        setActivationPolicy: @escaping (NSApplication.ActivationPolicy) -> Void = {
            NSApp.setActivationPolicy($0)
        },
        hasUserFacingWindow: @escaping () -> Bool = {
            PlainpostApplicationPresence.hasUserFacingWindow(in: NSApp.windows)
        },
        activateAfterPresentation: @escaping () -> Void = {
            DispatchQueue.main.async {
                NSApp.activate()
            }
        }
    ) {
        self.currentActivationPolicy = currentActivationPolicy
        self.setActivationPolicy = setActivationPolicy
        self.hasUserFacingWindow = hasUserFacingWindow
        self.activateAfterPresentation = activateAfterPresentation
    }

    func prepareForWindowPresentation() {
        setActivationPolicyIfNeeded(.regular)
    }

    func activatePresentedWindow() {
        activateAfterPresentation()
    }

    func presentWindow(_ action: () -> Void) {
        prepareForWindowPresentation()
        action()
        activatePresentedWindow()
    }

    func reconcileActivationPolicy() {
        setActivationPolicyIfNeeded(hasUserFacingWindow() ? .regular : .accessory)
    }

    /// Menu bar only: no Dock icon and no window.
    func enterBackground() {
        setActivationPolicyIfNeeded(.accessory)
    }

    var hasPresentedWindow: Bool {
        hasUserFacingWindow()
    }

    private func setActivationPolicyIfNeeded(_ policy: NSApplication.ActivationPolicy) {
        guard currentActivationPolicy() != policy else {
            return
        }
        setActivationPolicy(policy)
    }
}

@MainActor
final class PlainpostApplicationDelegate: NSObject, NSApplicationDelegate,
    @preconcurrency UNUserNotificationCenterDelegate
{
    private let presenceController: PlainpostApplicationPresenceController
    private let installNotificationDelegate: (any UNUserNotificationCenterDelegate) -> Void
    /// Set by the bundled login item: start hidden, with no window.
    let isLoginLaunch: Bool
    private let openMailboxOverride: (() -> Void)?
    private let initialWindowCheckDelay: TimeInterval
    private var attentionObserver: NSObjectProtocol?
    private var appearanceObserver: NSObjectProtocol?
    private var attentionContexts: [UUID: PlainpostNotificationAttentionContext] = [:]
    private var notificationOpenHandler: ((String) -> Void)?
    private var pendingNotificationOpenTokens: [String] = []

    override init() {
        presenceController = PlainpostApplicationPresenceController()
        installNotificationDelegate = { delegate in
            guard Bundle.main.bundleURL.pathExtension == "app" else { return }
            UNUserNotificationCenter.current().delegate = delegate
        }
        isLoginLaunch = PlainpostLoginLaunch.isLoginLaunch(arguments: CommandLine.arguments)
        openMailboxOverride = nil
        initialWindowCheckDelay = 0.25
        super.init()
    }

    init(
        presenceController: PlainpostApplicationPresenceController,
        launchArguments: [String] = CommandLine.arguments,
        openMailbox: (() -> Void)? = nil,
        initialWindowCheckDelay: TimeInterval = 0.25,
        installNotificationDelegate: @escaping (
            any UNUserNotificationCenterDelegate
        ) -> Void = { _ in }
    ) {
        self.presenceController = presenceController
        self.installNotificationDelegate = installNotificationDelegate
        isLoginLaunch = PlainpostLoginLaunch.isLoginLaunch(arguments: launchArguments)
        openMailboxOverride = openMailbox
        self.initialWindowCheckDelay = initialWindowCheckDelay
        super.init()
    }

    /// A login launch suppresses the mailbox scene SwiftUI would otherwise
    /// present at launch.
    static func presentsMailboxAtLaunch(arguments: [String]) -> Bool {
        !PlainpostLoginLaunch.isLoginLaunch(arguments: arguments)
    }

    func applicationWillFinishLaunching(_ notification: Notification) {
        // As early as possible, so a login launch never shows a Dock icon.
        if isLoginLaunch {
            presenceController.enterBackground()
        }
    }

    func applicationDidFinishLaunching(_ notification: Notification) {
        installNotificationDelegate(self)
        // Settings › General › Appearance, now and whenever it changes.
        AppearancePreference.stored().apply()
        appearanceObserver = NotificationCenter.default.addObserver(
            forName: UserDefaults.didChangeNotification, object: nil, queue: .main
        ) { _ in
            MainActor.assumeIsolated {
                let preference = AppearancePreference.stored()
                if NSApp.appearance?.name != preference.appearance?.name { preference.apply() }
            }
        }
        attentionObserver = NotificationCenter.default.addObserver(
            forName: .plainpostNotificationAttentionUpdate,
            object: nil,
            queue: .main
        ) { [weak self] notification in
            guard let update = notification.object as? PlainpostNotificationAttentionUpdate else {
                return
            }
            Task { @MainActor in self?.apply(update) }
        }
        if isLoginLaunch {
            // Menu bar only. The runtime and notification delivery start
            // without a window; reopening from the Dock,
            // Finder or the menu bar presents the mailbox.
            presenceController.enterBackground()
        } else {
            prepareForWindowPresentation()
        }
        NotificationCenter.default.addObserver(
            self,
            selector: #selector(windowWillClose(_:)),
            name: NSWindow.willCloseNotification,
            object: nil
        )
        NotificationCenter.default.addObserver(
            self,
            selector: #selector(windowDidBecomeMain(_:)),
            name: NSWindow.didBecomeMainNotification,
            object: nil
        )

        guard !isLoginLaunch else { return }
        DispatchQueue.main.asyncAfter(deadline: .now() + initialWindowCheckDelay) {
            guard !self.presenceController.hasPresentedWindow else {
                return
            }

            // Early SwiftPM bundles wrote an AppKit restoration record without
            // a restoration class. If that migration record suppresses the
            // default scene, invoke SwiftUI's own mailbox command so the system
            // still creates and owns the window, toolbar, and scene lifecycle.
            self.openMailbox()
        }
    }

    private func openMailbox() {
        if let openMailboxOverride {
            openMailboxOverride()
        } else {
            openMailboxUsingApplicationCommand()
        }
    }

    func applicationShouldTerminateAfterLastWindowClosed(_ sender: NSApplication) -> Bool {
        false
    }

    func applicationShouldHandleReopen(
        _ sender: NSApplication,
        hasVisibleWindows flag: Bool
    ) -> Bool {
        prepareForWindowPresentation()
        if let window = sender.windows.first(where: PlainpostApplicationPresence.isUserFacingWindow) {
            if window.isMiniaturized {
                window.deminiaturize(nil)
            }
            window.makeKeyAndOrderFront(nil)
        }
        // Returning true lets SwiftUI reopen its default mailbox scene when no
        // content window exists. Sending the mailbox command here as well would
        // race that system path and create two windows.
        activateAfterWindowPresentation()
        return true
    }

    func applicationWillTerminate(_ notification: Notification) {
        if let attentionObserver {
            NotificationCenter.default.removeObserver(attentionObserver)
            self.attentionObserver = nil
        }
        NotificationCenter.default.removeObserver(self)
    }

    func setNotificationOpenHandler(_ handler: @escaping (String) -> Void) {
        notificationOpenHandler = handler
        let queued = pendingNotificationOpenTokens
        pendingNotificationOpenTokens.removeAll(keepingCapacity: false)
        queued.forEach(handler)
    }

    func handleNotificationOpenToken(_ token: String) {
        guard !token.isEmpty, token.utf8.count <= 256,
              !token.contains(where: { $0 == "\0" || $0.isNewline }) else {
            return
        }
        if let notificationOpenHandler {
            notificationOpenHandler(token)
        } else {
            pendingNotificationOpenTokens.append(token)
        }
        bringMailboxWindowForward()
    }

    private func bringMailboxWindowForward() {
        prepareForWindowPresentation()
        // The open mailbox window shows the message: the window command makes a new one
        // each time (a second session reading the whole mailbox again). SwiftUI names the
        // mailbox group's windows after its id; without one, the command opens it.
        if let window = NSApp.windows.first(where: {
            PlainpostApplicationPresence.isUserFacingWindow($0)
                && $0.identifier?.rawValue.hasPrefix("main") == true
        }) {
            if window.isMiniaturized { window.deminiaturize(nil) }
            window.makeKeyAndOrderFront(nil)
        } else {
            openMailboxUsingApplicationCommand()
        }
        activateAfterWindowPresentation()
    }

    func userNotificationCenter(
        _ center: UNUserNotificationCenter,
        willPresent notification: UNNotification,
        withCompletionHandler completionHandler: @escaping (
            UNNotificationPresentationOptions
        ) -> Void
    ) {
        if notification.request.content.categoryIdentifier == PlainpostLockedVaultNotice.categoryIdentifier, NSApp.isActive {
            // The window in front already shows the unlock screen.
            completionHandler([])
            return
        }
        let token = notification.request.content.userInfo["plainpost.openToken"] as? String
        let policy = PlainpostNotificationPresentationPolicy.resolve(
            isApplicationActive: NSApp.isActive,
            openToken: token,
            contexts: Array(attentionContexts.values),
            playsSound: notification.request.content.sound != nil
        )
        var options: UNNotificationPresentationOptions = []
        if policy.showsBanner { options.insert(.banner) }
        if policy.addsToList { options.insert(.list) }
        if policy.playsSound { options.insert(.sound) }
        completionHandler(options)
    }

    func userNotificationCenter(
        _ center: UNUserNotificationCenter,
        didReceive response: UNNotificationResponse,
        withCompletionHandler completionHandler: @escaping () -> Void
    ) {
        let content = response.notification.request.content
        if PlainpostLockedVaultNoticeTap.handle(categoryIdentifier: content.categoryIdentifier) {
            // The window shows the unlock screen behind the prompt the tap asked for.
            bringMailboxWindowForward()
        } else if PlainpostSyncServiceNoticeTap.handle(categoryIdentifier: content.categoryIdentifier)
            || PlainpostSyncFailureTap.handle(categoryIdentifier: content.categoryIdentifier, userInfo: content.userInfo) {
            bringMailboxWindowForward()
        } else if let token = response.notification.request.content.userInfo[
            "plainpost.openToken"
        ] as? String {
            handleNotificationOpenToken(token)
        }
        completionHandler()
    }

    private func apply(_ update: PlainpostNotificationAttentionUpdate) {
        switch update {
        case .set(let sourceID, let context):
            attentionContexts[sourceID] = context
        case .remove(let sourceID):
            attentionContexts[sourceID] = nil
        }
    }

    func prepareForWindowPresentation() {
        presenceController.prepareForWindowPresentation()
    }

    func activateAfterWindowPresentation() {
        presenceController.activatePresentedWindow()
    }

    func presentWindow(_ action: () -> Void) {
        presenceController.presentWindow(action)
    }

    private func openMailboxUsingApplicationCommand() {
        guard let item = Self.menuItem(titled: "Open Mailbox Window", in: NSApp.mainMenu),
              let action = item.action else {
            return
        }
        presentWindow {
            NSApp.sendAction(action, to: item.target, from: item)
        }
    }

    @objc
    private func windowWillClose(_ notification: Notification) {
        DispatchQueue.main.async { [weak self] in
            self?.reconcileActivationPolicy()
        }
    }

    @objc
    private func windowDidBecomeMain(_ notification: Notification) {
        prepareForWindowPresentation()
    }

    private func reconcileActivationPolicy() {
        presenceController.reconcileActivationPolicy()
    }

    private static func menuItem(titled title: String, in menu: NSMenu?) -> NSMenuItem? {
        guard let menu else {
            return nil
        }
        for item in menu.items {
            if item.title == title {
                return item
            }
            if let match = menuItem(titled: title, in: item.submenu) {
                return match
            }
        }
        return nil
    }
}

/// Runs before any model exists. The login item's own launch leaves an
/// already-running Plainpost alone (registering the item starts one extra
/// copy), and removes a login item the user turned off.
@MainActor
enum PlainpostLoginLaunchStartup {
    /// Held for the life of the process.
    private static var instanceLock: PlainpostInstanceLock?

    static func resolve(arguments: [String] = CommandLine.arguments) {
        let isLoginLaunch = PlainpostLoginLaunch.isLoginLaunch(arguments: arguments)
        defer { holdInstanceLock(isLoginLaunch: isLoginLaunch) }
        guard isLoginLaunch else { return }
        let decision = PlainpostLoginLaunch.startupDecision(
            arguments: arguments,
            otherInstanceRunning: anotherInstanceIsRunning(),
            openAtLogin: PlainpostLoginLaunch.openAtLogin(in: .standard)
        )
        switch decision {
        case .run:
            return
        case .yield:
            exit(0)
        case .retire:
            // This process is the job's own; unregistering ends it.
            try? SMAppService.agent(plistName: PlainpostLoginLaunch.plistName).unregister()
            exit(0)
        }
    }

    /// A second hidden login launch that raced past the running-instance
    /// check exits here, so two hidden copies never both run a runtime.
    /// (Each new-mail event is also leased in SQLite, so two processes
    /// could not post the same notification twice.) A manual launch keeps
    /// running without the lock.
    private static func holdInstanceLock(isLoginLaunch: Bool) {
        let url = PlainpostAppRuntimeConfiguration.defaultDatabaseURL()
            .deletingLastPathComponent()
            .appendingPathComponent("app-instance.lock")
        instanceLock = PlainpostInstanceLock.acquire(at: url)
        if instanceLock == nil, isLoginLaunch {
            exit(0)
        }
    }

    private static func anotherInstanceIsRunning() -> Bool {
        guard let bundleIdentifier = Bundle.main.bundleIdentifier else { return false }
        let current = ProcessInfo.processInfo.processIdentifier
        return NSRunningApplication.runningApplications(withBundleIdentifier: bundleIdentifier)
            .contains { $0.processIdentifier != current && !$0.isTerminated }
    }
}

/// The Mac app's Go mail core (Spec A): a reader of the service's core directory, beside the app
/// database. Opening it installs its rule evaluator (`MailRuleEvaluation`), which every rule the app
/// evaluates (Rules & Labels previews, Block, reminder alerts) goes through. A core that doesn't open
/// pauses rules and leaves mail and alerts alone (`PlainpostCoreRuntime.startOrPauseRules`).
/// It's also the transport of Gmail setup's code exchange and identity check
/// (`ProviderTransportRuntime.setup`, which the reader's role allows); everything that sends or
/// refreshes runs in the service's writer core. Without the core, setup's Google calls fail as
/// "Google unreachable, try again" (`GoogleOAuthError.unavailable`).
///
/// P4-f2: the reader also answers the app's list, thread and reader reads (`CoreMailStoreReaders`, read by
/// `PlainpostAppRuntime` through `CoreInboxProjectionSource`), and every write the app process makes into the
/// moved tables goes to the service's writer core over XPC (`CoreServiceClient.installAppWriter`). Since P5-r0b
/// it is the app's one read seam: every read of a moved table, calls and submits (search), goes to it, in the
/// app process (phase 5 plan, decisions 4 and 5).
enum PlainpostAppCore {
    static func start(databaseURL: URL) {
        let directory = PlainpostCoreRuntime.dataDirectory(besideDatabase: databaseURL)
        _ = openReader(dataDirectory: directory)
        let channel = PlainpostServiceClient()
        CoreServiceClient.installAppWriter(channel: channel, coreDirectory: directory)
        installServiceNodeClient(channel: channel)
        calendarChannel = channel
    }

    nonisolated(unsafe) private static var calendarChannel: PlainpostServiceClient?

    /// The calendar's way to the core (P7-u1; phase 7 decision 5): calls to the app's reader core (bounded local reads
    /// of `core-calendar.sqlite`), submits to the service's writer core over the core channel.
    static func calendarTransport() -> CoreCalendarTransport {
        let channel = calendarChannel ?? PlainpostServiceClient()
        return CoreCalendarTransport(
            call: { request in
                guard let core = PlainpostCoreRuntime.current else { throw PlainpostCore.CoreError.closed }
                return try core.calendarCall(request)
            },
            submit: { request in
                let envelope = try JSONEncoder().encode(CoreAPIV1.RequestEnvelope.attributed(request))
                let response = try await channel.performCoreRequest(envelope, submit: true)
                return try JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: response)
            })
    }

    /// The app's handle on its service's Node client over XPC (P6-h2; `NodeClientBridgeFactory.serviceNodeClient`).
    /// The service runs the client; the app sends only what the core channel admits (`NodeProxyRequest`,
    /// `NodeAttachmentFetch`, `NodeMirrorWake`, `NodeMirrorPasses`, `NodeSearch`, `NodeOverview`), and the service stamps caller `app`
    /// and this Mac's Node account on each, so the account ID here is a placeholder. The app's own Node sender stays the service's
    /// Node session route (`ServiceBrokeredNodeSender`), which the service answers through the same lane.
    static func installServiceNodeClient(channel: PlainpostServiceClient) {
        let client = CoreNodeClient(transport: ServiceCoreNodeTransport(channel: channel), nodeAccountID: "service")
        NodeClientBridgeFactory.serviceNodeClient = NodeClientHandle(
            // The app never starts clients (the service does, one per membership): no memberships of its own.
            facade: CoreNodeClientFacade(client: client, config: .mac(membership: nil), memberships: { [] }),
            appSender: ServiceBrokeredNodeSender(serviceClient: channel),
            // A search's Node phase (P6-n2): `NodeSearch` on the service's writer core, stamped with its Node account.
            nodeSearch: { try await client.app.search($0) },
            // The user-record sync's pass (P6-u4): `UserRecordSync` on the service's writer core, stamped likewise.
            userRecordSync: { try await client.app.syncUserRecords(force: $0) },
            // The Sync Node page's chosen membership (#76): `NodeOverview` over the core channel; the service's core
            // reads that Node on its own client's lane.
            nodeOverview: { try await client.app.overview(nodeID: $0) })
    }

    /// The reader core for the application model (`PlainpostApplicationModel.coreLaunch`): before each runtime it
    /// opens the reader again when `start` couldn't (R5), so a failure is "Mail can't start" with Try Again, not
    /// a window whose every list fails with `noCoreReader`.
    static func launch(databaseURL: URL) -> MailCoreLaunch {
        let directory = PlainpostCoreRuntime.dataDirectory(besideDatabase: databaseURL)
        return MailCoreLaunch { openReader(dataDirectory: directory) }
    }

    /// Opens the reader core (or gets the one open) and installs its reads; why it didn't open otherwise (rules
    /// are paused meanwhile, `PlainpostCoreRuntime.startReportingFailure`).
    private static func openReader(dataDirectory directory: URL) -> MailCoreOpenFailure? {
        if let core = PlainpostCoreRuntime.current, CoreMailStoreReader.isInstalled(on: core) { return nil }
        // The reader only reads the account bootstrap manifest the service's writer keeps current (#87); the origin
        // keeps the two cores' configurations alike.
        switch PlainpostCoreRuntime.startReportingFailure(
            dataDirectory: directory, role: .reader, centralOrigin: CentralServerConfigurationResolver.coreOrigin()
        ) {
        case .success(let core):
            installReader(core)
            return nil
        case .failure(let error):
            return MailCoreOpenFailure(
                description: error.localizedDescription,
                storeUnusable: (error as? PlainpostCore.CoreError) == .openFailed(PlainpostCore.openStoreUnusable)
            )
        }
    }

    /// Every read of the moved tables through `core`, for its file. None when it didn't open: every read of a
    /// moved table, the runtime's lists included, then throws `noCoreReader` (there is no read over the attach).
    static func installReader(_ core: PlainpostCore?) {
        guard let core else { return }
        CoreMailStoreReader.install(on: core)
    }

    #if DEBUG
    /// The seeded calendar's core (`PlainpostCoreRuntime.openSeededCalendarCore`, its own writer beside the seeded
    /// store); its changes reach the calendar as the service's forwarded events do.
    static func seededCalendarTransport(directory: URL) throws -> CoreCalendarTransport {
        let core = try PlainpostCoreRuntime.openSeededCalendarCore(directory: directory) {
            CoreChangeSignal.post(CoreChangeSignal.calendarChanged($0))
        }
        return CoreCalendarTransport(call: { try core.calendarCall($0) }, submit: { try await core.calendarSubmit($0) })
    }

    /// The seeded store's core: a reader, its reads through the core as the installed app's are. With the
    /// mail fixture (`DebugSeededCoreMail`) the writer is already open, with its engine and writer: this
    /// gets it and installs its reader.
    static func startSeeded(databaseURL: URL) {
        let directory = PlainpostCoreRuntime.dataDirectory(besideDatabase: databaseURL)
        let writer = DebugSeededCoreMailFixture.isRequested()
        let core = PlainpostCoreRuntime.startOrPauseRules(
            dataDirectory: directory, role: writer ? .writer : .reader, allowTestAnchors: writer
        )
        installReader(core)
    }
    #endif
}

enum PlainpostWindowToolbarConfiguration {
    static let mailboxShowsTitle = false
    static let composeShowsTitle = true
    static let settingsShowsTitle = true
}

@main
struct PlainpostApplication: App {
    @NSApplicationDelegateAdaptor(PlainpostApplicationDelegate.self) private var appDelegate
    @AppStorage("Plainpost.smartInbox.enabled") private var smartInboxEnabled = true
    @AppStorage("Plainpost.hintStrip.visible") private var hintStripVisible = true
    /// The key mailbox window's folders and right panel, for the menus' Show/Hide titles.
    @FocusedValue(\.mailShellMenuState) private var shellMenuState
    @StateObject private var applicationModel: PlainpostApplicationModel
    @StateObject private var deviceAccount: DeviceAccountModel
    @StateObject private var contactDirectory: ContactDirectoryModel
    @StateObject private var siteIconDirectory: SiteIconDirectoryModel
    private let loginItemModel: PlainpostLoginItemModel?
    private static let presentsMailboxAtLaunch =
        PlainpostApplicationDelegate.presentsMailboxAtLaunch(arguments: CommandLine.arguments)
#if DEBUG
    private let mailboxUIAcceptanceEnabled: Bool
    private let mailboxScrollProfileEnabled: Bool
#endif

    init() {
#if DEBUG
        let environment = ProcessInfo.processInfo.environment
        let seededStore: Bool
        do {
            seededStore = try PlainpostDebugSeededStore.resolve(
                environment: environment, bundleIdentifier: Bundle.main.bundleIdentifier
            )
        } catch {
            preconditionFailure(
                "Invalid Plainpost Debug seeded store configuration (\(error)): launch it with Scripts/run-mac-seeded-store.sh"
            )
        }
        if seededStore {
            PlainpostDebugSeededStore.isolateHome()
            // Make Default never changes this Mac's real mail handler from the seeded app.
            DefaultMailApp.current = InMemoryDefaultMailApp()
            PlainpostDebugSeededStore.applyOnboardingKeys(environment: environment, defaults: .standard)
            // Dictation here never touches the microphone or the speech model.
            ComposeVoice.makeTranscriber = {
                ScriptedVoiceTranscriber(mode: environment[PlainpostDebugSeededStore.voiceEnvironmentKey])
            }
            // No login-item check and no instance lock: both live with the installed app's data.
            MailStoreChangeSignal.debugKeepsChangesInProcess = true
            mailboxUIAcceptanceEnabled = false
            mailboxScrollProfileEnabled = false
            do {
                let databaseURL = try PlainpostDebugSeededStore.prepare()
                PlainpostAppCore.startSeeded(databaseURL: databaseURL)
                let serviceClient = try DebugSeededServiceClient(databaseURL: databaseURL)
                let applicationModel = PlainpostApplicationModel.debugSeededStore {
                    try PlainpostAppRuntime(debugSeededStoreAt: databaseURL, serviceClient: serviceClient, followUpAccount: DebugSeededMailFixture.workAccountID)
                }
                let presentationDependencies = try PlainpostApplicationPresentationDependencies.debugAcceptance(
                    rootURL: databaseURL.deletingLastPathComponent()
                )
                _applicationModel = StateObject(wrappedValue: applicationModel)
                // With the beta flag, the Sync step's Turn on works over a fake flow;
                // PLAINPOST_SEEDED_NO_MEMBER=1 is a device with no Node, for the Needs Plainpost Sync
                // sheet; otherwise a member with the seeded calendar (a seeded core's, P7-seed).
                let deviceAccount: DeviceAccountModel
                if PlainpostSyncAvailability.isTurnOnOffered() {
                    deviceAccount = PlainpostSyncTurnOnPreview.seededDeviceAccount()
                } else if environment["PLAINPOST_SEEDED_NO_MEMBER"] == "1" {
                    deviceAccount = DeviceAccountModel()
                } else if environment["PLAINPOST_SEEDED_CALENDAR"] == DebugGoogleConsentCalendar.scenario {
                    // A Direct Google account whose calendar waits for Google's consent, with a fake consent (P7-g2),
                    // as on the iPhone.
                    deviceAccount = DebugGoogleConsentCalendar.deviceAccount()
                } else {
                    // PLAINPOST_SEEDED_CALENDAR picks another seeded scenario (settings-direct: a Direct account's
                    // own CalDAV setup, P7-u2), as on the iPhone.
                    let scenario = environment["PLAINPOST_SEEDED_CALENDAR"].flatMap(DebugSeededCalendar.Scenario.init(rawValue:)) ?? .seeded
                    deviceAccount = DebugSeededCalendar.deviceAccount(scenario, transport: try PlainpostAppCore.seededCalendarTransport(
                        directory: databaseURL.deletingLastPathComponent().appendingPathComponent("SeededCalendar", isDirectory: true)))
                }
                _deviceAccount = StateObject(wrappedValue: deviceAccount)
                _contactDirectory = StateObject(wrappedValue: presentationDependencies.contactDirectory)
                _siteIconDirectory = StateObject(wrappedValue: presentationDependencies.siteIconDirectory)
                loginItemModel = nil
                FileHandle.standardError.write(Data("Plainpost seeded store: \(databaseURL.path)\n".utf8))
                Task { @MainActor in applicationModel.start() }
            } catch {
                preconditionFailure("Plainpost Debug seeded store could not be prepared: \(error)")
            }
            return
        }
        PlainpostLoginLaunchStartup.resolve()
        let mailboxUIAcceptance: Bool
        do {
            mailboxUIAcceptance = try PlainpostDebugMailboxUIAcceptance.resolve(
                environment: environment,
                syncAcceptanceConfigured: false
            )
        } catch {
            preconditionFailure("Invalid Plainpost Debug mailbox UI acceptance configuration")
        }
        let mailboxScrollProfile: Bool
        do {
            mailboxScrollProfile = try PlainpostDebugMailboxScrollProfile.resolve(
                environment: environment
            )
        } catch {
            preconditionFailure("Invalid Plainpost Debug mailbox scroll profile configuration")
        }
        mailboxUIAcceptanceEnabled = mailboxUIAcceptance || mailboxScrollProfile
        mailboxScrollProfileEnabled = mailboxScrollProfile
        if mailboxUIAcceptanceEnabled {
            let rootURL = FileManager.default.temporaryDirectory
                .appendingPathComponent(
                    "Plainpost-MailboxUIAcceptance-\(ProcessInfo.processInfo.processIdentifier)",
                    isDirectory: true
                )
            do {
                try FileManager.default.createDirectory(
                    at: rootURL,
                    withIntermediateDirectories: true
                )
                try FileManager.default.setAttributes(
                    [.posixPermissions: 0o700],
                    ofItemAtPath: rootURL.path
                )
                let presentationDependencies =
                    try PlainpostApplicationPresentationDependencies.debugAcceptance(
                        rootURL: rootURL
                    )
                _applicationModel = StateObject(
                    wrappedValue: .debugMailboxUIAcceptance()
                )
                _deviceAccount = StateObject(wrappedValue: DeviceAccountModel())
                _contactDirectory = StateObject(
                    wrappedValue: presentationDependencies.contactDirectory
                )
                _siteIconDirectory = StateObject(
                    wrappedValue: presentationDependencies.siteIconDirectory
                )
                loginItemModel = nil
            } catch {
                preconditionFailure("Invalid Plainpost Debug mailbox UI acceptance storage")
            }
        } else {
            PlainpostAppCore.start(databaseURL: PlainpostAppRuntimeConfiguration.defaultDatabaseURL())
            let applicationModel = PlainpostApplicationModel(startsImmediately: false)
            applicationModel.coreLaunch = PlainpostAppCore.launch(databaseURL: PlainpostAppRuntimeConfiguration.defaultDatabaseURL())
            _applicationModel = StateObject(wrappedValue: applicationModel)
            _deviceAccount = StateObject(wrappedValue: .production(
                serviceClient: applicationModel.nodeSessionClient,
                credentials: AccountCredentialStore(accessGroup: PlainpostAccountSharedKeychain.accessGroup),
                calendarTransport: PlainpostAppCore.calendarTransport()
            ))
            _contactDirectory = StateObject(wrappedValue: .system())
            _siteIconDirectory = StateObject(wrappedValue: .system())
            loginItemModel = Self.startInBackground(applicationModel: applicationModel)
        }
#else
        PlainpostLoginLaunchStartup.resolve()
        PlainpostAppCore.start(databaseURL: PlainpostAppRuntimeConfiguration.defaultDatabaseURL())
        let applicationModel = PlainpostApplicationModel(startsImmediately: false)
        applicationModel.coreLaunch = PlainpostAppCore.launch(databaseURL: PlainpostAppRuntimeConfiguration.defaultDatabaseURL())
        _applicationModel = StateObject(wrappedValue: applicationModel)
        _deviceAccount = StateObject(wrappedValue: .production(
            serviceClient: applicationModel.nodeSessionClient,
            credentials: AccountCredentialStore(accessGroup: PlainpostAccountSharedKeychain.accessGroup),
            calendarTransport: PlainpostAppCore.calendarTransport()
        ))
        _contactDirectory = StateObject(wrappedValue: .system())
        _siteIconDirectory = StateObject(wrappedValue: .system())
        loginItemModel = Self.startInBackground(applicationModel: applicationModel)
#endif
    }

    /// The Dock's unread badge, for the app's life (the iPhone's app icon badge's twin).
    @MainActor private static var dockBadge: PlainpostDockBadge?

    /// The runtime runs whether or not a window is open, so closing the last window keeps
    /// notifications flowing and a hidden login launch starts them with no window at all.
    /// Vault ruling (user, binding): the vault stays unlocked for the whole login session; it
    /// locks only on Lock Vault or when the service terminates.
    private static func startInBackground(applicationModel: PlainpostApplicationModel) -> PlainpostLoginItemModel {
        installLockedVaultNotice(on: applicationModel)
        dockBadge = PlainpostDockBadge(applicationModel: applicationModel)
        Task { @MainActor in applicationModel.start() }
        let loginItem = PlainpostLoginItemModel.production(
            isLoginLaunch: PlainpostLoginLaunch.isLoginLaunch(arguments: CommandLine.arguments)
        )
        Task { @MainActor in await loginItem.reconcile() }
        return loginItem
    }

    /// A Mac locked with no window open says so (issue #53): the alert, its Unlock action, and the tap.
    private static func installLockedVaultNotice(on applicationModel: PlainpostApplicationModel) {
        if Bundle.main.bundleURL.pathExtension == "app" {
            UNUserNotificationCenter.current().setNotificationCategories([PlainpostSystemLockedVaultNotice.category])
        }
        applicationModel.lockedVaultAnnouncer = PlainpostLockedVaultAnnouncer(
            notice: PlainpostSystemLockedVaultNotice(),
            isApplicationActive: { NSApp?.isActive ?? false }
        )
        PlainpostLockedVaultNoticeTap.unlock = { [weak applicationModel] in applicationModel?.unlockVault() }
    }

    var body: some Scene {
        WindowGroup("Plainpost", id: "main") {
            Group {
#if DEBUG
            if PlainpostDebugSeededStore.opensDesignKit {
                DesignKitGallery()
                    .frame(minWidth: 720, minHeight: 600)
            } else if let scenario = OnboardingSetupPreviewScenario.requested {
                // Add your email in one state, on a scripted setup (`PLAINPOST_SETUP_PREVIEW`).
                OnboardingSetupPreview(scenario: scenario)
                    .frame(minWidth: 720, minHeight: 600)
            } else if mailboxUIAcceptanceEnabled {
                PlainpostDebugMailboxUIAcceptanceRoot(
                    scrollProfile: mailboxScrollProfileEnabled
                )
                    .mailContactDirectory(contactDirectory)
                    .mailSiteIconDirectory(siteIconDirectory)
                    .task { await contactDirectory.prepare() }
            } else {
                mailContent
            }
#else
            mailContent
#endif
            }
            // The app's one accent, whatever accent colour the Mac is set to: checkboxes,
            // prominent buttons and links wear the post blue, never the system's purple.
            .tint(PlainpostTokens.Palette.accent)
            .onOpenURL { url in
                // A tap on a follow-up or missed Send Later alert, handed over by the service that posted it
                // (#95): it opens like a notification tap.
                if let tap = DeviceJobAlertTap(url: url) {
                    appDelegate.handleNotificationOpenToken(tap.openToken)
                    return
                }
                // A mailto link (Plainpost as the default mail app) opens a new draft; a
                // shared join code opens Join with a Code.
                if applicationModel.mailtoRequests.open(url) { return }
                _ = deviceAccount.nodeAccountPage?.openJoinLink(url)
            }
            .environment(\.mailtoRequests, applicationModel.mailtoRequests)
            .environment(\.mailDestinationRequests, applicationModel.mailDestinationRequests)
            // An open mail window takes mailto and join links; without this every link opened
            // another main window.
            .handlesExternalEvents(preferring: ["*"], allowing: ["*"])
            .onAppear {
                appDelegate.setNotificationOpenHandler { token in
                    applicationModel.requestNotificationOpen(token: token)
                }
            }
            // The first message opened shouldn't wait for WebKit to start. A moment after the
            // window opens, so starting WebKit doesn't hold up the mail list's first rows.
            .task {
                try? await Task.sleep(for: .seconds(1))
                HTMLMessageWebViewPool.prewarm()
            }
        }
        .defaultSize(width: 1440, height: 900)
        .defaultLaunchBehavior(Self.presentsMailboxAtLaunch ? .presented : .suppressed)
        .restorationBehavior(.disabled)
        // No title bar band: the mailbox window has no toolbar, so its content starts under
        // the traffic lights, as Superhuman's does.
        .windowStyle(.hiddenTitleBar)
        .windowToolbarStyle(.unified(showsTitle: PlainpostWindowToolbarConfiguration.mailboxShowsTitle))
        .commands {
            PlainpostWindowCommands(applicationDelegate: appDelegate)

            CommandGroup(replacing: .newItem) {
                Button("New Message", systemImage: "square.and.pencil") {
                    PlainpostAppCommand.compose.post()
                }
                .keyboardShortcut("n", modifiers: [.command])
            }

            CommandMenu("Navigate") {
                if smartInboxEnabled {
                    Button("Smart Inbox", systemImage: "tray.full") {
                        PlainpostAppCommand.smartInbox.post()
                    }
                    .keyboardShortcut("1", modifiers: [.command])

                    Divider()
                }
                // Agent Approvals is in ⌘K (Agent), not the menu bar.

                Button(MailShellMenuState.foldersTitle(shellMenuState), systemImage: "sidebar.left") {
                    PlainpostAppCommand.toggleDrawer.post()
                }
                .keyboardShortcut("s", modifiers: [.command, .option])

                Divider()

                // All Accounts is ⌃0, then each account in drawer order is ⌃1 to ⌃9.
                ForEach(PlainpostAppCommand.accountShortcuts, id: \.self) { command in
                    let index = command.accountShortcutIndex ?? 0
                    Button(index == 0 ? "All Accounts" : "Account \(index)") {
                        command.post()
                    }
                    .keyboardShortcut(KeyEquivalent(Character("\(index)")), modifiers: [.control])
                }
            }

            CommandGroup(after: .sidebar) {
                Button(MailShellMenuState.rightPanelTitle(shellMenuState), systemImage: "sidebar.right") {
                    PlainpostAppCommand.toggleRightPanel.post()
                }
                .keyboardShortcut("0", modifiers: [.command, .option])

                Button("New Ask Chat", systemImage: "square.and.pencil") {
                    PlainpostAppCommand.newAskChat.post()
                }
                .keyboardShortcut("j", modifiers: [.command, .shift])

                // App-wide: every window's strip follows it, whichever window is key.
                Toggle("Show Shortcut Hints", isOn: $hintStripVisible)
            }

            CommandGroup(after: .textEditing) {
                Button("Search Mail", systemImage: "magnifyingglass") {
                    PlainpostAppCommand.focusSearch.post()
                }
                .keyboardShortcut("f", modifiers: [.command])

                Button("Command Center", systemImage: "command") {
                    // While compose has focus, ⌘K is compose's own command palette.
                    if !ComposeCommandRouting.togglePaletteIfComposeFocused() {
                        PlainpostAppCommand.commandCenter.post()
                    }
                }
                .keyboardShortcut("k", modifiers: [.command])
            }
        }

        WindowGroup("Compose", for: PlainpostComposerWindowRequest.self) { request in
            Group {
#if DEBUG
                if mailboxUIAcceptanceEnabled {
                    PlainpostDebugComposerSceneContent(
                        request: request.wrappedValue ?? .newMessage
                    )
                } else {
                    PlainpostComposerSceneRoot(
                        request: request.wrappedValue ?? .newMessage,
                        applicationModel: applicationModel
                    )
                }
#else
                PlainpostComposerSceneRoot(
                    request: request.wrappedValue ?? .newMessage,
                    applicationModel: applicationModel
                )
#endif
            }
            .tint(PlainpostTokens.Palette.accent)
            .mailContactDirectory(contactDirectory)
            .mailSiteIconDirectory(siteIconDirectory)
        }
        // A letter's proportions: the r5 panel saw the 680 pt window as a big empty box.
        .defaultSize(width: 720, height: 580)
        // Compact: the title row stays the bar's height with its own title item (r11).
        .windowToolbarStyle(.unifiedCompact(showsTitle: PlainpostWindowToolbarConfiguration.composeShowsTitle))
        // Links go to the mail windows, never a composer.
        .handlesExternalEvents(matching: [])

        Settings {
            PlainpostSettingsSceneRoot(
                applicationModel: applicationModel,
                deviceAccount: deviceAccount
            )
            .tint(PlainpostTokens.Palette.accent)
            .task { await contactDirectory.prepare() }
            .mailContactDirectory(contactDirectory)
            .mailSiteIconDirectory(siteIconDirectory)
            .environment(\.plainpostLoginItemModel, loginItemModel)
        }
        // The sidebar and the pages' column, no wider: the window keeps that width (System
        // Settings' way) and only its height changes.
        .defaultSize(width: SettingsWorkspace.windowWidth, height: 760)
        .windowResizability(.contentSize)
        .windowToolbarStyle(.unified(showsTitle: PlainpostWindowToolbarConfiguration.settingsShowsTitle))

        MenuBarExtra {
            PlainpostMenuBarMenu(
                applicationDelegate: appDelegate,
                applicationModel: applicationModel,
                loginItemModel: loginItemModel
            )
        } label: {
            PlainpostMenuBarLabel(applicationModel: applicationModel)
        }
        .menuBarExtraStyle(.menu)
    }

    /// The mail, Direct or through this Mac's Node account.
    private var mailContent: some View {
        PlainpostRuntimeRootView(
            applicationModel: applicationModel,
            deviceAccount: deviceAccount
        )
        .deviceAccount(deviceAccount)
        .mailContactDirectory(contactDirectory)
        .mailSiteIconDirectory(siteIconDirectory)
        .task { await contactDirectory.prepare() }
    }
}

#if DEBUG
@MainActor
private struct PlainpostDebugMailboxUIAcceptanceRoot: View {
    private static let designNow = ISO8601DateFormatter().date(
        from: "2026-07-22T10:00:00Z"
    )!

    let scrollProfile: Bool

    var body: some View {
        PlainpostRootView(
            viewModel: scrollProfile ? .debugScrollProfilePreview() : .designPreview(),
            aiAssistant: .designPreview(),
            composerPresentationPolicy:
                PlainpostDebugMailboxUIAcceptance.composerPresentationPolicy,
            designNow: Self.designNow
        )
    }
}
#endif

private struct PlainpostWindowCommands: Commands {
    @Environment(\.openWindow) private var openWindow
    let applicationDelegate: PlainpostApplicationDelegate

    var body: some Commands {
        CommandMenu("Mailbox") {
            Button("Open Mailbox Window", systemImage: "macwindow") {
                applicationDelegate.presentWindow {
                    openWindow(id: "main")
                }
            }
            .keyboardShortcut("0", modifiers: [.command])

            Button("Refresh Mail", systemImage: "arrow.clockwise") {
                PlainpostAppCommand.refreshMail.post()
            }
            .keyboardShortcut("r", modifiers: [.command])
        }
    }
}

/// The menu bar icon; with a lock beside it while the vault is locked, when nothing syncs.
private struct PlainpostMenuBarLabel: View {
    @ObservedObject var applicationModel: PlainpostApplicationModel

    var body: some View {
        let status = PlainpostMenuBarStatus(
            vaultState: applicationModel.vaultLaunchState,
            ownership: applicationModel.serviceOwnership
        )
        Image(nsImage: status.showsLockedMark ? PlainpostMenuBarMarkImage.lockedTemplate : PlainpostMenuBarMarkImage.template)
            .accessibilityLabel(status.showsLockedMark ? "Plainpost, locked" : "Plainpost")
    }
}

private struct PlainpostMenuBarMenu: View {
    @Environment(\.openWindow) private var openWindow
    @Environment(\.openSettings) private var openSettings
    let applicationDelegate: PlainpostApplicationDelegate
    @ObservedObject var applicationModel: PlainpostApplicationModel
    let loginItemModel: PlainpostLoginItemModel?

    private var status: PlainpostMenuBarStatus {
        PlainpostMenuBarStatus(
            vaultState: applicationModel.vaultLaunchState,
            ownership: applicationModel.serviceOwnership,
            lockError: applicationModel.lockVaultError
        )
    }

    var body: some View {
        let status = status
        ForEach(status.messages, id: \.self) { message in
            Text(message)
        }
        if status.offersUnlock {
            Button("Unlock Plainpost…", systemImage: "lock.open") {
                applicationModel.unlockVault()
            }
        }
        if !status.messages.isEmpty || status.offersUnlock {
            Divider()
        }

        Button("Open Plainpost", systemImage: "macwindow") {
            applicationDelegate.presentWindow {
                openWindow(id: "main")
            }
        }

        Button("New Message", systemImage: "square.and.pencil") {
            applicationDelegate.presentWindow {
                openWindow(value: PlainpostComposerWindowRequest.newMessage)
            }
        }

        Button("Settings…", systemImage: "gearshape") {
            applicationDelegate.presentWindow {
                openSettings()
            }
        }

        if let loginItemModel {
            PlainpostMenuBarLoginItemToggle(model: loginItemModel)
        }

        Divider()

        // Vault ruling: the vault stays unlocked for the whole login
        // session; this explicit item (like sign-out, session end or the
        // service terminating) is what locks it.
        if status.offersLock {
            Button("Lock Vault", systemImage: "lock") {
                Task { await applicationModel.lockVault() }
            }
        }

        Button("Quit Plainpost", systemImage: "power") {
            NSApp.terminate(nil)
        }
    }
}

private struct PlainpostMenuBarLoginItemToggle: View {
    @ObservedObject var model: PlainpostLoginItemModel

    var body: some View {
        if model.presentation.isToggleEnabled {
            Toggle("Open Plainpost at Login", isOn: Binding(
                get: { model.isEnabled },
                set: { enabled in Task { await model.setEnabled(enabled) } }
            ))
        }
    }
}

@MainActor
private struct PlainpostComposerSceneRoot: View {
    let request: PlainpostComposerWindowRequest
    @ObservedObject var applicationModel: PlainpostApplicationModel

    @ViewBuilder
    var body: some View {
        if let runtime = applicationModel.runtime {
            PlainpostComposerSceneContent(runtime: runtime, request: request)
        } else {
            SceneRuntimeErrorView(message: applicationModel.runtimeError ?? "The composer is unavailable.")
        }
    }
}

/// What a composer scene reads to prepare its draft: the runtime, or a test's stand-in.
@MainActor
protocol ComposerSceneSource: AnyObject {
    func makeComposerViewModel(sourceMessageID: String?) -> ComposerViewModel
    func makeComposeAIServices() -> ComposeAIServices
    /// The draft's context, read off the main actor.
    func composerSceneContext(for request: PlainpostComposerWindowRequest) async -> ComposerSceneContext
    func forwardAttachments(from sources: [MailAttachment]) async -> (attachments: [DraftAttachment], unavailable: [String])
    func loadCorrespondentHistory() async -> CorrespondentHistory
}

extension PlainpostAppRuntime: ComposerSceneSource {}

/// A composer scene's composer and writing menu, made once per scene. SwiftUI evaluates a
/// `StateObject`'s initial value only when it installs the scene, so a re-render never
/// prepares the draft again (Quick Reply would apply its template and record its use each
/// time). Making it reads nothing from the store: the window shows at once, holding Send
/// (and the fields) with "Loading the message…" while `prepare()` (the scene's `.task`) reads
/// the message a reply answers off the main actor and fills the draft in.
@MainActor
final class PlainpostComposerScenePreparation: ObservableObject {
    let composer: ComposerViewModel
    let aiMenu: ComposeAIMenuModel
    let request: PlainpostComposerWindowRequest
    private let source: ComposerSceneSource
    /// Draft Reply with AI: the window starts Draft reply once, when prepared.
    private(set) var startsAIDraftOnOpen = false
    @Published private(set) var isPrepared = false

    init(source: ComposerSceneSource, request: PlainpostComposerWindowRequest) {
        self.source = source
        self.request = request
        let composer = source.makeComposerViewModel(sourceMessageID: ComposerSceneContext.sourceMessageID(of: request))
        self.composer = composer
        aiMenu = ComposeAIMenuModel(composer: composer, services: source.makeComposeAIServices())
        if ComposerSceneContext.sourceMessageID(of: request) != nil {
            composer.beginPreparingContext()
        }
    }

    static func sourceMessageID(of request: PlainpostComposerWindowRequest) -> String? {
        ComposerSceneContext.sourceMessageID(of: request)
    }

    /// Fills the draft in from the request, once: the reply's context, a forward's body (its
    /// files follow), a restored snapshot. What it opens with is the baseline, so an untouched
    /// reply never becomes a draft.
    ///
    /// Safe to cancel: a cancelled read leaves the draft unprepared (Send still waiting), and
    /// the scene's restarted `.task` reads again. Of two reads that overlap, the first to
    /// finish fills the draft in.
    func prepare() async {
        if !isPrepared {
            let context = await source.composerSceneContext(for: request)
            guard !Task.isCancelled else { return }
            if !isPrepared { apply(context) }
        }
        await attachPendingForwardFiles()
    }

    /// A forward's (or Send Again's) original files, still to attach after a cancelled read.
    private var pendingForwardAttachments: [MailAttachment] = []

    /// Reads the forward's files and attaches them; the composer keeps edits made meanwhile.
    /// Cancelled, they stay pending for the restarted task.
    private func attachPendingForwardFiles() async {
        guard !pendingForwardAttachments.isEmpty else { return }
        let files = await source.forwardAttachments(from: pendingForwardAttachments)
        guard !Task.isCancelled, !pendingForwardAttachments.isEmpty else { return }
        pendingForwardAttachments = []
        composer.attachForwardedFiles(files.attachments, unavailable: files.unavailable)
    }

    private func apply(_ context: ComposerSceneContext) {
        isPrepared = true
        composer.endPreparingContext()
        var pendingForwardAttachments: [MailAttachment] = []
        switch (request, context) {
        case (.newMessage, _):
            composer.prepareNewMessage()
        case let (.quickReply(_, templateID), .reply(reply)):
            if let reply { composer.prepareReply(context: reply) } else { composer.prepareNewMessage() }
            composer.applyTemplate(id: templateID)
        case let (.replyDraftingWithAI, .reply(reply)):
            if let reply {
                composer.prepareReply(context: reply)
                startsAIDraftOnOpen = true
            } else {
                composer.prepareNewMessage()
            }
        case let (.aiReply(_, bodyMarkdown, _), .reply(reply)):
            if let reply {
                composer.prepareAIDraftReply(context: reply, bodyMarkdown: bodyMarkdown)
            } else {
                composer.prepareNewMessage()
                composer.bodyMarkdown = bodyMarkdown
            }
        case let (.aiReplyAll(_, bodyMarkdown), .replyAll(reply)):
            if let reply {
                composer.prepareAIDraftReplyAll(context: reply, bodyMarkdown: bodyMarkdown)
            } else {
                composer.prepareNewMessage()
                composer.bodyMarkdown = bodyMarkdown
            }
        case let (_, .reply(reply)):
            if let reply { composer.prepareReply(context: reply) } else { composer.prepareNewMessage() }
        case let (_, .replyAll(reply)):
            if let reply { composer.prepareReplyAll(context: reply) } else { composer.prepareNewMessage() }
        case let (_, .forward(forward, files)):
            if let forward {
                composer.prepareForward(context: forward, attachments: [], unavailable: [])
                pendingForwardAttachments = files
                composer.beginAttachingForwardedFiles(count: files.count)
            } else {
                composer.prepareNewMessage()
            }
        case let (_, .sendAgain(again, files)):
            if let again {
                composer.prepareSendAgain(context: again, attachments: [], unavailable: [])
                pendingForwardAttachments = files
                composer.beginAttachingForwardedFiles(count: files.count)
            } else {
                composer.prepareNewMessage()
            }
        case let (.restore(snapshot), _):
            composer.restore(from: snapshot)
        case (_, .none):
            composer.prepareNewMessage()
        }
        composer.markOpened()
        self.pendingForwardAttachments = pendingForwardAttachments
    }

    /// True once, after `prepare`, when the window should start Draft reply.
    func takeAIDraftOnOpen() -> Bool {
        defer { startsAIDraftOnOpen = false }
        return startsAIDraftOnOpen
    }

    func loadCorrespondentHistory() async -> CorrespondentHistory {
        await source.loadCorrespondentHistory()
    }
}

@MainActor
private struct PlainpostComposerSceneContent: View {
    @StateObject private var prepared: PlainpostComposerScenePreparation

    init(runtime: PlainpostAppRuntime, request: PlainpostComposerWindowRequest) {
        _prepared = StateObject(wrappedValue: PlainpostComposerScenePreparation(source: runtime, request: request))
    }

    var body: some View {
        // The surface shows at once; Send waits while the message is read in.
        PlainpostComposerSceneView(
            composer: prepared.composer,
            aiMenu: prepared.aiMenu,
            loadCorrespondents: { [prepared] in await prepared.loadCorrespondentHistory() },
            takesAIDraftOnOpen: { [prepared] in prepared.takeAIDraftOnOpen() }
        )
        .task { await prepared.prepare() }
    }
}

#if DEBUG
@MainActor
private struct PlainpostDebugComposerSceneContent: View {
    @State private var composer: ComposerViewModel

    init(request: PlainpostComposerWindowRequest) {
        let composer = ComposerViewModel.preview()
        switch request {
        case .restore(let snapshot):
            composer.restore(from: snapshot)
        case .newMessage:
            composer.prepareNewMessage()
        case .reply, .replyAll, .forward, .sendAgain, .quickReply, .replyDraftingWithAI:
            composer.prepareNewMessage()
        case .aiReplyAll(_, let bodyMarkdown):
            composer.prepareNewMessage()
            composer.bodyMarkdown = bodyMarkdown
        case .aiReply(_, let bodyMarkdown, let recipient):
            composer.prepareNewMessage()
            composer.to = recipient
            composer.bodyMarkdown = bodyMarkdown
        }
        _composer = State(initialValue: composer)
    }

    var body: some View {
        PlainpostComposerSceneView(composer: composer)
    }
}
#endif

@MainActor
private struct PlainpostComposerSceneView: View {
    @Environment(\.dismissWindow) private var dismissWindow
    var composer: ComposerViewModel
    /// The AI writing menu; nil in the DEBUG preview composer.
    var aiMenu: ComposeAIMenuModel? = nil
    var loadCorrespondents: (() async -> CorrespondentHistory)? = nil
    var takesAIDraftOnOpen: () -> Bool = { false }

    var body: some View {
        // The compose surface holds Send (⌘↩, ⇧⌘D), 📎, snippets, ✦, Writing Tools, Send Later
        // and where the draft stands in its footer, so the title bar is the title alone: "New
        // Message", then the subject once typed. Drafts save themselves; ⌘S saves at once.
        ComposerWindow(
            viewModel: composer,
            aiMenu: aiMenu,
            close: { dismissWindow() },
            showsEmbeddedChrome: false,
            showsCommandBar: false,
            loadCorrespondents: loadCorrespondents,
            takesAIDraftOnOpen: takesAIDraftOnOpen
        )
        .frame(minWidth: 620, minHeight: 520)
        .navigationTitle(ComposeWindowTitle.text(subject: composer.subject))
        .background {
            Button("Save Draft") {
                Task { try? await composer.saveDraft() }
            }
            .keyboardShortcut("s", modifiers: [.command])
            .disabled(!composer.canSaveDraft)
            .opacity(0)
            .frame(width: 0, height: 0)
            .accessibilityHidden(true)
        }
    }
}

@MainActor
private struct PlainpostSettingsSceneRoot: View {
    @ObservedObject var applicationModel: PlainpostApplicationModel
    let deviceAccount: DeviceAccountModel
    @Environment(\.openWindow) private var openWindow

    /// Replay the tour: it runs in a mail window, opened if none is.
    private func replayTour() {
        // The window brought forward runs the tour; with none, the one opened for it.
        let front = targetMailWindow
        guard applicationModel.onboarding.replayTour(inWindowNumber: front?.windowNumber) else { return }
        showMailWindow()
    }

    /// Settings › Advanced's Agent Approvals and AI Index Status: the mail window brought forward
    /// shows it once its mail is on screen (a window just opened, unlocking or in onboarding
    /// takes it when its shell shows).
    private func openMailDestination(_ destination: PlainpostDestination) {
        let window = showMailWindow()
        applicationModel.mailDestinationRequests.request(destination, inWindowNumber: window?.windowNumber)
    }

    /// The mail window Settings brings forward: the frontmost visible one, else a minimised one.
    private var targetMailWindow: NSWindow? {
        let windows = NSApp.orderedWindows + NSApp.windows.filter { !NSApp.orderedWindows.contains($0) }
        let candidates = windows.map { window in
            MailWindowTarget.Candidate(
                number: window.windowNumber,
                isMail: window.identifier?.rawValue.hasPrefix("main") == true,
                isVisible: window.isVisible,
                isMiniaturized: window.isMiniaturized
            )
        }
        guard let chosen = MailWindowTarget.choose(candidates) else { return nil }
        return windows.first { $0.windowNumber == chosen.number }
    }

    /// Brings a mail window forward (restoring a minimised one), or opens one when there is
    /// none. Returns the window brought forward; nil when one was opened.
    @discardableResult
    private func showMailWindow() -> NSWindow? {
        if let mailWindow = targetMailWindow {
            if mailWindow.isMiniaturized { mailWindow.deminiaturize(nil) }
            mailWindow.makeKeyAndOrderFront(nil)
            return mailWindow
        }
        openWindow(id: "main")
        return nil
    }

    @ViewBuilder
    var body: some View {
        if let runtime = applicationModel.runtime {
            PlainpostSettingsSceneContent(
                runtime: runtime,
                deviceAccount: deviceAccount
            )
            .replayTour(applicationModel.onboarding, run: replayTour)
            .environment(\.openMailDestination, openMailDestination)
        } else if applicationModel.vaultLaunchState == .serviceUnavailable {
            // The mail window shows the saved mail under the same notice; Settings waits for
            // the service, with the same way to ask again.
            AppShellPrompt(
                systemImage: "exclamationmark.triangle", title: "Plainpost Service isn't answering.",
                message: "Settings open once it answers.", tint: AppShellPrompt.neutralTint,
                actions: [AppShellPromptAction("Try Again", action: applicationModel.retry)])
                .frame(minWidth: 420, minHeight: 260)
        } else if applicationModel.vaultLaunchState == .checking {
            AppShellLoadingView(applicationModel.isUnlocking ? "Unlocking Plainpost…" : "Connecting to Plainpost Service…")
                .frame(minWidth: 420, minHeight: 260)
        } else {
            SceneRuntimeErrorView(message: applicationModel.runtimeError ?? "Settings are unavailable.")
        }
    }
}

@MainActor
private struct PlainpostSettingsSceneContent: View {
    @State private var selection: PlainpostSettingsDestination?
    @StateObject private var accountSetup: AccountSetupViewModel
    @StateObject private var aiProviderSettings: AIProviderSettingsViewModel
    @StateObject private var translationSettings: TranslationLanguageSettingsViewModel
    @StateObject private var auditLog: AuditLogViewModel
    @StateObject private var maintenance: MailMaintenanceViewModel
    @StateObject private var mailRules: MailRulesViewModel
    @StateObject private var mailLabels: MailLabelsViewModel
    @StateObject private var notificationPermission = NotificationPermissionModel()
    @ObservedObject private var deviceAccount: DeviceAccountModel
    private let mailTemplates: SnippetsViewModel
    private let nodeSettings: SyncNodeSettingsViewModel?
    private let aiIndexStatus: AIIndexStatusModel
    private let settingsHost: PlainpostSettingsHost
    private let runtime: PlainpostAppRuntime
    /// Observed: a Settings window opened before any mail session shows the splits once one
    /// starts, without reopening.
    @ObservedObject private var inboxSplits: InboxSplitsSource

    init(
        runtime: PlainpostAppRuntime,
        deviceAccount: DeviceAccountModel
    ) {
        let accountSetup = runtime.makeAccountSetupViewModel()
        let aiProviderSettings = runtime.makeAIProviderSettingsViewModel()
        let translationSettings = runtime.translationState.languageSettings
        _accountSetup = StateObject(wrappedValue: accountSetup)
        _aiProviderSettings = StateObject(wrappedValue: aiProviderSettings)
        _translationSettings = StateObject(wrappedValue: translationSettings)
        _auditLog = StateObject(wrappedValue: runtime.makeAuditLogViewModel())
        _maintenance = StateObject(
            wrappedValue: runtime.makeMailMaintenanceViewModel(
                accountSetup: accountSetup,
                aiProviderSettings: aiProviderSettings
            )
        )
        _mailRules = StateObject(wrappedValue: runtime.makeMailRulesViewModel())
        _mailLabels = StateObject(wrappedValue: runtime.makeMailLabelsViewModel())
        mailTemplates = runtime.mailTemplates
        self.deviceAccount = deviceAccount
        nodeSettings = runtime.makeNodeSettingsViewModel()
        aiIndexStatus = runtime.makeAIIndexStatusModel()
        settingsHost = PlainpostRuntimeRootView.settingsHost(for: runtime, deviceAccount: deviceAccount)
        inboxSplits = runtime.settingsInboxSplitsSource
        self.runtime = runtime
    }

    var body: some View {
        SettingsWorkspace(
            selection: $selection,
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
            inboxSplits: inboxSplits.model
        )
        .frame(width: SettingsWorkspace.windowWidth)
        .frame(minHeight: 560)
        .background(SettingsWindowChrome(title: windowTitle))
        // Compose's Edit Signatures…, a broken account's Account Settings in the drawer: this
        // window opens or comes forward on that page.
        .onReceive(SettingsSectionRequests.shared.$pending) { _ in
            if let destination = SettingsSectionRequests.shared.take() { selection = destination }
        }
        .notificationPermission(notificationPermission)
        .environment(\.plainpostCalendarAuthority, deviceAccount.calendarAuthority)
        .plainpostCalendarRecords(of: runtime)
        .syncNodeMoveProgress(settingsHost.syncNodeAccountMove)
        .plainpostSettingsHost(settingsHost)
    }

    private var windowTitle: String {
        selection?.title(accountSetup: accountSetup, nodeAccounts: settingsHost.nodeMailAccounts) ?? "Settings"
    }
}

private struct SettingsWindowChrome: NSViewRepresentable {
    let title: String

    func makeNSView(context: Context) -> SettingsWindowChromeView {
        SettingsWindowChromeView(title: title)
    }

    func updateNSView(_ view: SettingsWindowChromeView, context: Context) {
        view.title = title
        view.applyWindowChrome()
    }
}

private final class SettingsWindowChromeView: NSView {
    var title: String

    init(title: String) {
        self.title = title
        super.init(frame: .zero)
    }

    @available(*, unavailable)
    required init?(coder: NSCoder) {
        fatalError("init(coder:) has not been implemented")
    }

    override func viewDidMoveToWindow() {
        super.viewDidMoveToWindow()
        DispatchQueue.main.async { [weak self] in
            self?.applyWindowChrome()
        }
    }

    override func layout() {
        super.layout()
        applyWindowChrome()
    }

    func applyWindowChrome() {
        guard let window else { return }
        window.title = title
        window.titleVisibility = .visible
        window.titlebarAppearsTransparent = false

        let buttonTypes: [NSWindow.ButtonType] = [.closeButton, .miniaturizeButton, .zoomButton]
        let buttons = buttonTypes.compactMap(window.standardWindowButton)
        guard let container = buttons.first?.superview else { return }

        let leftInset: CGFloat = 18
        let spacing: CGFloat = 7
        for (index, button) in buttons.enumerated() {
            let x = leftInset + CGFloat(index) * (button.frame.width + spacing)
            let y = max(2, container.bounds.height - button.frame.height - 10)
            button.setFrameOrigin(NSPoint(x: x, y: y))
        }
    }
}

private struct SceneRuntimeErrorView: View {
    let message: String

    var body: some View {
        AppShellPrompt.failure(title: "Plainpost is unavailable", message: message)
            .frame(minWidth: 420, minHeight: 260)
    }
}

@MainActor
private struct PlainpostRuntimeRootView: View {
    @ObservedObject var applicationModel: PlainpostApplicationModel
    @ObservedObject var deviceAccount: DeviceAccountModel
    @Environment(\.openSettings) private var openSettings
    init(applicationModel: PlainpostApplicationModel, deviceAccount: DeviceAccountModel) {
        self.applicationModel = applicationModel
        self.deviceAccount = deviceAccount
    }

    /// The app's one onboarding; the gate applies once the runtime is ready.
    private var onboarding: OnboardingModel { applicationModel.onboarding }

    /// The Settings pieces the main window and the Settings scene need: the Sync Node page,
    /// and the Node's mail accounts and how each is doing.
    static func settingsHost(for runtime: PlainpostAppRuntime, deviceAccount: DeviceAccountModel) -> PlainpostSettingsHost {
        var host = PlainpostSettingsHost()
        host.nodeAccountPage = deviceAccount.nodeAccountPage
        // The page's status and catalog follow the membership it shows (#76), as on the iPhone.
        runtime.followPageMembership(deviceAccount.nodeAccountPage)
        host.signatures = runtime.signatures
        host.nodeMailAccounts = runtime.settingsNodeMailAccounts
        host.syncNodeAccounts = runtime.syncNodeAccountsModel
        host.syncNodeSignInAgain = runtime.syncNodeSignInAgain
        host.syncNodeLastSyncedAt = { [weak runtime] accountID in await runtime?.syncNodeLastSyncedAt(accountID: accountID) }
        // "Connect Google Calendar" for a Direct Google account's calendar (SPEC-H 8.1: its own Google sign-in, whatever
        // the mail signs in with), as on the iPhone.
        host.calendarGoogleConsent = .host(store: runtime.store, authorization: runtime.makeGoogleCalendarAuthorization())
        // Settings › Advanced › Mail Engine: the service's and this app's core crash reports and fault logs, as on the
        // iPhone (FFI-3).
        host.coreDiagnosticsDirectory = PlainpostCoreRuntime.dataDirectory(besideDatabase: runtime.configuration.databaseURL)
        // Settings › Privacy › Connected clients: approving and revoking MCP clients' and the browser extension's grants
        // (agent-actions slice 7, section 16). Mac only: the iPhone has no MCP, CLI or Local API.
        host.mcpClients = runtime.makeMCPClientsModel()
        // Move All on the Sync Node page and Use Sync Node on an account's page; the service
        // moves the account and switches it once the Node has caught up.
        if let move = runtime.syncNodeAccountMove {
            host.syncNodeAccountMove = move
            host.useSyncNodeForAccount = { accountID in Task { await move.moveOne(accountID) } }
        }
        // Plainpost Sync: its checklist moves accounts with this runtime and connects Google
        // Calendar on the Node (as the iPhone's does). Attached once per move model, after this view update,
        // never during it; a runtime without moves (the saved mail) leaves the checklist as it is.
        if let plainpostSync = deviceAccount.plainpostSync {
            host.plainpostSync = plainpostSync
            if let moves = runtime.syncNodeAccountMove, !plainpostSync.hasAttached(moves) {
                Task { @MainActor [weak deviceAccount] in
                    guard !plainpostSync.hasAttached(moves), let deviceAccount else { return }
                    plainpostSync.attach(moves: moves, connectCalendar: deviceAccount.plainpostSyncCalendarConsent)
                }
            }
        }
        return host
    }

    var body: some View {
        Group {
            // One branch for the saved mail through checking and an unanswered service, so a
            // retry doesn't rebuild it.
            if let cached = applicationModel.cachedMailRuntime,
               [.checking, .serviceUnavailable].contains(applicationModel.vaultLaunchState) {
                cachedMail(cached, serviceUnavailable: applicationModel.vaultLaunchState == .serviceUnavailable)
            } else {
                switch applicationModel.vaultLaunchState {
                case .checking where applicationModel.isUnlocking:
                    // Unlock clicked: a wait through Touch ID or the password, then the mail.
                    AppShellLoadingView("Unlocking Plainpost…", detail: "Confirm it's you to open your mail")
                        .frame(minWidth: 520, minHeight: 320)
                        .accessibilityIdentifier("vault.unlocking")
                case .checking:
                    AppShellLoadingView("Opening Plainpost…", detail: "Checking your Plainpost vault")
                        .frame(minWidth: 520, minHeight: 320)
                case .locked: MailKeychainUnlockView(unlock: applicationModel.unlockVault)
                case .keyMissing:
                    PlainpostVaultKeyMissingView(
                        startOverError: applicationModel.vaultStartOverError,
                        startOver: applicationModel.startOverWithSavedSignIns
                    )
                case .keyAmbiguous:
                    PlainpostVaultIssueView(
                        title: "Multiple Plainpost Vault Keys were found",
                        message:
                            "Plainpost did not choose or change a key. Email support@plainpost.dev to identify the correct Plainpost Vault Key before continuing."
                    )
                case .ciphertextInvalid:
                    PlainpostVaultIssueView(
                        title: "Encrypted credential data is invalid",
                        message:
                            "Plainpost could not safely read the encrypted credential data, so it was preserved unchanged. Email support@plainpost.dev before making any credential changes."
                    )
                case .unsupportedVersion(let version):
                    PlainpostVaultIssueView(
                        title: "This vault version is not supported",
                        message:
                            "The encrypted credentials use vault version \(version). Update Plainpost or contact support; the existing data was preserved unchanged."
                    )
                case .authorizationFailed:
                    PlainpostVaultIssueView(
                        title: "Vault authorization failed",
                        message:
                            "Plainpost could not authorize access. Check your Mac authentication settings, then try again.",
                        buttonTitle: "Try Again", action: applicationModel.retry)
                case .serviceUnavailable:
                    PlainpostVaultIssueView(
                        title: "Plainpost Service is unavailable",
                        message:
                            "Plainpost could not reach its signed local service. Make sure Plainpost is installed correctly, then try again.",
                        buttonTitle: "Try Again", action: applicationModel.retry)
                case .ready: readyContent
                }
            }
        }
        // After starting over, each account must sign in again: Settings
        // marks them and offers the sign-in.
        .onChange(of: applicationModel.startedOverWithSavedSignIns) { _, startedOver in
            if startedOver { openSettings() }
        }
        // The runtime starts at launch; closing this window leaves it running.
    }

    /// The mail saved on this Mac, read-only, while the service is slow to answer.
    @ViewBuilder
    private func cachedMail(_ runtime: PlainpostAppRuntime, serviceUnavailable: Bool) -> some View {
        if (try? runtime.mailAccountsExist()) == true {
            cachedMailShell(runtime, serviceUnavailable: serviceUnavailable)
        } else {
            // No saved mail to show (a fresh install, or the accounts can't be read yet): a
            // neutral wait, not an empty mail window; onboarding follows once the service answers.
            Group {
                if serviceUnavailable {
                    AppShellPrompt(
                        systemImage: "exclamationmark.triangle", title: "Plainpost Service isn't answering.",
                        tint: AppShellPrompt.neutralTint,
                        actions: [AppShellPromptAction("Try Again", action: applicationModel.retry)])
                } else {
                    AppShellLoadingView("Opening Plainpost…")
                }
            }
            .frame(maxWidth: .infinity, maxHeight: .infinity)
            .frame(minWidth: 520, minHeight: 320)
            .accessibilityIdentifier("cached-mail.waiting")
        }
    }

    private func cachedMailShell(_ runtime: PlainpostAppRuntime, serviceUnavailable: Bool) -> some View {
        VStack(spacing: 0) {
            if serviceUnavailable {
                AppShellStatusStrip(
                    .notice(.warning, systemImage: "exclamationmark.triangle"),
                    message: "Plainpost Service isn't answering. This is the mail saved on this Mac.",
                    identifier: "cached-mail.status"
                ) {
                    Button("Try Again", action: applicationModel.retry)
                        .buttonStyle(.plainpost(.secondary, size: .small))
                }
            } else {
                AppShellStatusStrip(.working, message: "Connecting to Plainpost Service…", identifier: "cached-mail.status")
            }
            Divider()
            runtime.makeRootView(deviceAccount: deviceAccount)
                .plainpostSettingsHost(Self.settingsHost(for: runtime, deviceAccount: deviceAccount))
        }
    }

    @ViewBuilder
    private var readyContent: some View {
        if let runtime = applicationModel.runtime {
            // A core that finds the storage damaged asks to Reset Mail Storage (STO-5), as on the iPhone: the
            // service resets its live core in place and the mail resyncs.
            MailStorageDamagePromptHost(action: applicationModel.mailStorageReset) {
                VStack(spacing: 0) {
                    // The storage update's notices (sends that may have been sent, drafts kept aside or given
                    // up on), as on the iPhone; a blocked update is `MailCantStartView` below instead.
                    MacMailStoreUpdateStrip(runtime: runtime)
                    runtime.makeRootView(
                        deviceAccount: deviceAccount,
                        notificationOpenRequest: applicationModel.notificationOpenRequest,
                        notificationOpenHandled: applicationModel.consumeNotificationOpenRequest,
                        onboarding: onboarding
                    )
                }
            }
            .onAppear(perform: onboarding.start)
            .syncNodeMoveProgress(runtime.syncNodeAccountMove)
            .plainpostSettingsHost(Self.settingsHost(for: runtime, deviceAccount: deviceAccount))
        } else if let notice = applicationModel.mailCantStart {
            MailCantStartView(notice, reset: applicationModel.mailStorageReset, retry: applicationModel.retry)
                .frame(minWidth: 520, minHeight: 240)
        } else if let runtimeError = applicationModel.runtimeError {
            AppShellPrompt.failure(
                title: "Plainpost could not start", message: runtimeError,
                actions: [AppShellPromptAction("Retry", action: applicationModel.retry)])
                .frame(minWidth: 520, minHeight: 240)
        } else {
            AppShellLoadingView("Opening Plainpost…", detail: "Preparing your local mailbox")
                .frame(minWidth: 520, minHeight: 320)
        }
    }
}

/// `MailStoreUpdateNoticeStrip` over the mail: read when the window opens, and again on store changes
/// while it shows; closing it acknowledges a closable notice, as on the iPhone.
private struct MacMailStoreUpdateStrip: View {
    let runtime: PlainpostAppRuntime
    @State private var notice: MailStoreUpdateNotice?

    var body: some View {
        Group {
            if let notice {
                MailStoreUpdateNoticeStrip(notice) { self.notice = runtime.dismissMailStoreUpdateNotice() }
                Divider()
            }
        }
        .task { notice = runtime.mailStoreUpdateNotice }
        .onReceive(MailStoreChangeSignal.mainThreadChanges) { _ in
            // Only while it shows: once the old file's drafts are back it goes.
            if notice != nil { notice = runtime.mailStoreUpdateNotice }
        }
    }
}

private struct MailKeychainUnlockView: View {
    let unlock: () -> Void

    var body: some View {
        AppShellPrompt(
            systemImage: "lock.fill", title: "Unlock Mail",
            message: "Plainpost needs access to the mail credentials stored in your Mac Keychain. Unlock them to open your mailbox and resume mail work.",
            actions: [AppShellPromptAction("Unlock Plainpost Credentials", action: unlock)])
    }
}

/// The vault key is gone. After Plainpost is reinstalled under a new developer
/// identity the old key can never be read again, so this screen offers to
/// start over: the old encrypted sign-ins are archived, mail is kept, and each
/// account signs in again.
struct PlainpostVaultKeyMissingView: View {
    static let title = "Plainpost Vault Key is missing"
    static let message =
        "Plainpost can't open the key that protects your saved sign-ins. This happens when Plainpost is reinstalled under a new developer identity, and the old key can't be brought back. Your mail on this Mac is safe."
    static let startOverButtonTitle = "Start Over with Saved Sign-ins…"
    static let confirmationTitle = "Start over with saved sign-ins?"
    static let confirmationButtonTitle = "Start Over"
    static let confirmationMessage =
        "Your mail on this Mac is kept. Your old encrypted sign-ins are archived, not deleted. Afterward, you'll sign in to each mail account again in Settings."

    let startOverError: String?
    let startOver: () -> Void
    @State private var confirmsStartOver = false

    var body: some View {
        AppShellPrompt(
            systemImage: "key.slash", title: Self.title, message: Self.message, tint: AppShellPrompt.neutralTint,
            actions: [AppShellPromptAction(Self.startOverButtonTitle, identifier: "vault-start-over") { confirmsStartOver = true }],
            statusKind: .warning, statusMessage: startOverError)
        .frame(minWidth: 520, minHeight: 320)
        .confirmationDialog(Self.confirmationTitle, isPresented: $confirmsStartOver) {
            Button(Self.confirmationButtonTitle, action: startOver)
            Button("Cancel", role: .cancel) {}
        } message: {
            Text(Self.confirmationMessage)
        }
    }
}

private struct PlainpostVaultIssueView: View {
    let title: String
    let message: String
    var buttonTitle: String?
    var action: (() -> Void)?

    var body: some View {
        AppShellPrompt(
            systemImage: "key.slash", title: title, message: message, tint: AppShellPrompt.neutralTint,
            actions: buttonTitle.flatMap { title in action.map { [AppShellPromptAction(title, action: $0)] } } ?? [])
            .frame(minWidth: 520, minHeight: 320)
    }
}
