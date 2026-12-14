import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostServiceIPC
import OSLog
import Combine
#if os(macOS)
import ServiceManagement
#endif

private let packagedServiceLogger = Logger(
    subsystem: "com.marynavdovenko.Plainpost",
    category: "packaged-service"
)

public struct PlainpostNotificationOpenRequest: Equatable, Sendable {
    public let id: UUID
    public let destination: PlainpostNotificationOpenDestination

    public init(id: UUID = UUID(), destination: PlainpostNotificationOpenDestination) {
        self.id = id
        self.destination = destination
    }
}

@MainActor public final class PlainpostApplicationModel: ObservableObject {
    public static let unlockReason = "Unlock Plainpost to access your saved mail credentials."

    @Published public private(set) var runtime: PlainpostAppRuntime?
    @Published public private(set) var runtimeError: String?
    /// The mail store couldn't open (decision 13): no core file, or one the app can't read.
    @Published public private(set) var mailCantStart: MailCantStartNotice?
    /// The mail already on this Mac, read-only, while the service isn't answering, or while a
    /// re-check of a vault that was open in this session is slow. Never before the vault is known
    /// open: a launch or an unlock waits on a loading screen instead, so a locked vault never
    /// flashes the mail and takes it away again. Gone once the vault is open (the runtime replaces
    /// it) or turns out locked.
    @Published public private(set) var cachedMailRuntime: PlainpostAppRuntime?
    @Published public private(set) var vaultLaunchState: PlainpostVaultLaunchState = .checking
    /// An unlock (or Start Over) the user asked for is waiting on the service and the Mac's
    /// authentication: the window shows that wait, then the mail once it opens.
    @Published public private(set) var isUnlocking = false
    @Published public private(set) var notificationOpenRequest: PlainpostNotificationOpenRequest?
    /// Whether the background service answering on the shared Mach name is
    /// this installation's own.
    @Published public private(set) var serviceOwnership: PlainpostServiceOwnership = .unknown
    /// Set when an explicit Lock Vault failed; the vault then still counts
    /// as unlocked and the runtime is restored.
    @Published public private(set) var lockVaultError: String?
    nonisolated public static let lockVaultFailureMessage = "Plainpost could not lock the vault. Try again."
    /// Set when "Start Over with Saved Sign-ins" did not finish and the key
    /// is still missing.
    @Published public private(set) var vaultStartOverError: String?
    /// Set once "Start Over with Saved Sign-ins" opened a fresh vault; the
    /// Mac app then opens Settings, where each account signs in again.
    @Published public private(set) var startedOverWithSavedSignIns = false
    /// The Mac onboarding, one for the app: every main window shares it, so a step runs once.
    public private(set) lazy var onboarding = OnboardingModel(
        defaults: .standard,
        hasAccounts: { [weak self] in
            // No runtime yet is "not known", never "no accounts".
            guard let runtime = self?.runtime else { throw PlainpostApplicationModel.AccountsUnknown() }
            return try runtime.mailAccountsExist()
        },
        readAccountsInBackground: { [weak self] in
            guard let runtime = self?.runtime else { throw PlainpostApplicationModel.AccountsUnknown() }
            return try await runtime.mailAccountsExistOffMain()
        }
    )
    struct AccountsUnknown: Error {}
    /// mailto links opened with Plainpost as the default mail app, for the mail windows.
    public let mailtoRequests = MailtoRequests()
    /// Destinations Settings asked a mail window to show (Agent Approvals, AI Index Status).
    public let mailDestinationRequests = MailDestinationRequests()
    nonisolated public static let vaultStartOverFailureMessage =
        "Plainpost couldn't finish starting over. Your mail on this Mac is unchanged. Try again."

    private let makeRuntime: @MainActor () throws -> PlainpostAppRuntime
    /// Waits before a read-write runtime opens (the Mac: for the service's core file and migration),
    /// off the main actor; nil opens it at once.
    var prepareRuntime: (@Sendable () async throws -> Void)?
    /// Opens the app's reader core before each runtime (R5; `PlainpostAppCore.launch`): every mail read goes
    /// through it, so one that didn't open is "Mail can't start" (as on the iPhone, `MailCoreLaunch`), and Try
    /// Again opens it again. Nil opens nothing (tests, the seeded app's own start).
    public var coreLaunch: MailCoreLaunch?
    /// Restarts Plainpost Service: Try Again on a problem that is the service's
    /// (`MailCantStartNotice.isServiceSide`: its core didn't open, its storage update is blocked), so it
    /// opens its core and tries the update again.
    var restartService: (@Sendable () async -> Void)?
    /// Reset Mail Storage through Plainpost Service (R4-F4), for `MailCantStartView`: the service resets its
    /// core's storage and finishes the storage update, then Try Again restarts it (the notices that offer a
    /// reset are the service's) and the mail opens on the new storage. Nil without a service (tests).
    public private(set) var mailStorageReset: MailStorageResetAction?
    private var runtimePreparationTask: Task<Void, Never>?
    private let makeReadOnlyRuntime: @MainActor () throws -> PlainpostAppRuntime
    private let monitor: @MainActor (PlainpostAppRuntime) async throws -> Void
    private let shutdownRuntime: @MainActor (PlainpostAppRuntime) async -> Void
    private let prepareServiceAction: @Sendable () async -> Void
    private let vaultReadiness: @Sendable () async -> PlainpostVaultLaunchState
    private let unlockVaultAction: @Sendable (String) async -> PlainpostVaultLaunchState
    private let startOverVaultAction: @Sendable (String) async -> PlainpostVaultLaunchState
    private let lockVaultAction: @Sendable () async -> Void
    #if DEBUG
    private let acceptanceReadinessBootstrap:
        (@Sendable (PlainpostVaultLaunchState) async -> PlainpostVaultLaunchState)?
    #endif
    private var monitoringTask: Task<Void, Never>?
    private var readinessTask: Task<Void, Never>?
    private var runtimeShutdownTask: Task<Void, Never>?
    private var runtimeAccessTask: Task<Void, Never>?
    private var notificationOpenTask: Task<Void, Never>?
    private var lockedVaultWatchTask: Task<Void, Never>?
    private var unavailableServiceWatchTask: Task<Void, Never>?
    private var cachedMailTask: Task<Void, Never>?
    /// The vault was open in this app session and nothing since said it locked: a slow re-check
    /// may show the saved mail. False at launch, after a lock, and for a vault that needs the user.
    private var vaultWasOpen = false
    /// Off unless set: only the app's own model reads the mail before the service answers.
    var showsCachedMailWhileChecking = false
    /// How long a start may wait on the service before the saved mail shows. A healthy
    /// service answers sooner, so its start builds one runtime.
    var cachedMailDelay: Duration = .milliseconds(300)
    private var serviceUnavailableAttempts = 0
    /// Delays between readiness passes while the service is unavailable.
    var serviceUnavailableBackoff: [Duration] = [
        .seconds(5), .seconds(15), .seconds(30), .seconds(60), .seconds(120), .seconds(300),
    ]
    /// Pauses before asking a runtime's service again after a call failed for want of an
    /// answer. A Mac too busy to run the service in time (a big build) answers late, not never:
    /// its windows stay unless every ask comes back unanswered.
    var serviceProbeRetryDelays: [Duration] = [.seconds(3), .seconds(10)]
    /// How often a locked vault is re-read, so an unlock from the CLI or
    /// another client resumes the runtime without a window.
    var lockedVaultPollInterval: Duration = .seconds(15)
    /// The explicit Lock Vault call, which reports failure. Shutdown keeps
    /// the best-effort `lockVaultAction`.
    var explicitLockAction: (@Sendable () async throws -> Void)?
    /// Says that the vault is locked when nobody is looking (the Mac app sets it; issue #53).
    public var lockedVaultAnnouncer: PlainpostLockedVaultAnnouncer?
    private var pendingNotificationOpenToken: String?
    private var hasStarted = false
    private var lifecycleGeneration: UInt64 = 0
    private var teardownInProgress = false
    private var retryAfterTeardown = false
    private var shutdownInProgress = false
    @Published public private(set) var accountReadOnly = false
    private var runtimeReadOnly: Bool?
    /// The app's connection to PlainpostService, shared with the device account model so
    /// the Sync Node page and the calendar go through the service broker.
    public private(set) var nodeSessionClient: (any PlainpostServiceClientProtocol)?

    public convenience init(
        configuration: PlainpostAppRuntimeConfiguration = PlainpostAppRuntimeConfiguration(),
        startsImmediately: Bool = true
    ) {
        let serviceOwner = DefaultGUIServiceOwner(configuration: configuration)
        self.init(
            makeRuntime: { try serviceOwner.makeRuntime() },
            makeReadOnlyRuntime: { try serviceOwner.makeRuntime(accountAccess: .cachedReadOnly) },
            monitor: { runtime in try await runtime.monitorMail() },
            prepareService: { await serviceOwner.prepareService() },
            vaultReadiness: { await serviceOwner.evaluate() },
            unlockVault: { reason in await serviceOwner.unlock(reason: reason) },
            startOverVault: { reason in await serviceOwner.startOver(reason: reason) },
            lockVault: { await serviceOwner.lock() }, initializeImmediately: false)
        nodeSessionClient = configuration.serviceClient
        prepareRuntime = { [databaseURL = configuration.databaseURL] in
            try await DefaultGUIServiceOwner.waitForService(databaseURL: databaseURL)
        }
        restartService = { await DefaultGUIServiceOwner.restartPackagedService() }
        mailStorageReset = MailStorageResetAction(
            heldLocation: MailStorageResetAction.heldLocation(besideDatabase: configuration.databaseURL)
        ) { [client = configuration.serviceClient] force in
            // "Reset anyway" is its own service method (decision 6); the service's calendar_busy comes back typed.
            do {
                if force { try await client.resetMailStorageAnyway() } else { try await client.resetMailStorage() }
            } catch PlainpostServiceClientError.calendarBusy {
                throw MailStorageCalendarBusy(steps: 0)
            }
        }
        showsCachedMailWhileChecking = true
        explicitLockAction = { try await serviceOwner.lockReportingFailure() }
        serviceOwner.ownershipRelay.handler = { [weak self] ownership in
            self?.serviceOwnership = ownership
        }
        if startsImmediately { start() }
    }

#if DEBUG
    public convenience init(
        configuration: PlainpostAppRuntimeConfiguration,
        acceptanceReadinessBootstrap:
            @escaping @Sendable (PlainpostVaultLaunchState) async -> PlainpostVaultLaunchState
    ) {
        let gate = PlainpostVaultReadinessGate(serviceClient: configuration.serviceClient)
        self.init(
            makeRuntime: { try PlainpostAppRuntime(configuration: configuration) },
            monitor: { runtime in try await runtime.monitorMail() },
            vaultReadiness: { await gate.evaluate() },
            unlockVault: { reason in await gate.unlock(reason: reason) },
            startOverVault: { reason in await gate.startOver(reason: reason) },
            lockVault: { try? await configuration.serviceClient.lock() },
            acceptanceReadinessBootstrap: acceptanceReadinessBootstrap, initializeImmediately: false
        )
        start()
    }

    public static func debugMailboxUIAcceptance() -> PlainpostApplicationModel {
        PlainpostApplicationModel(
            makeRuntime: {
                preconditionFailure("Mailbox UI acceptance must not construct a runtime.")
            }, monitor: { _ in }, vaultReadiness: { .serviceUnavailable },
            initializeImmediately: false)
    }

    /// The seeded-store Debug launch: the vault counts as open, nothing asks a service, and
    /// no mail monitor runs (a seeded store never syncs). Call `start()` to build the runtime.
    public static func debugSeededStore(
        makeRuntime: @escaping @MainActor () throws -> PlainpostAppRuntime
    ) -> PlainpostApplicationModel {
        PlainpostApplicationModel(
            makeRuntime: makeRuntime, monitor: { _ in }, vaultReadiness: { .ready },
            initializeImmediately: false)
    }
#endif

    init(
        makeRuntime: @escaping @MainActor () throws -> PlainpostAppRuntime,
        makeReadOnlyRuntime: (@MainActor () throws -> PlainpostAppRuntime)? = nil,
        monitor: @escaping @MainActor (PlainpostAppRuntime) async throws -> Void,
        shutdownRuntime: @escaping @MainActor (PlainpostAppRuntime) async -> Void = {
            runtime in await runtime.shutdown()
        },
        prepareService: @escaping @Sendable () async -> Void = {},
        vaultReadiness: @escaping @Sendable () async -> PlainpostVaultLaunchState = { .ready },
        unlockVault: @escaping @Sendable (String) async -> PlainpostVaultLaunchState = { _ in .ready
        },
        startOverVault: @escaping @Sendable (String) async -> PlainpostVaultLaunchState = { _ in .keyMissing },
        lockVault: @escaping @Sendable () async -> Void = {}, initializeImmediately: Bool = true
    ) {
        self.makeRuntime = makeRuntime
        self.makeReadOnlyRuntime = makeReadOnlyRuntime ?? makeRuntime
        self.monitor = monitor
        self.shutdownRuntime = shutdownRuntime
        prepareServiceAction = prepareService
        self.vaultReadiness = vaultReadiness
        unlockVaultAction = unlockVault
        startOverVaultAction = startOverVault
        lockVaultAction = lockVault
        #if DEBUG
        acceptanceReadinessBootstrap = nil
        #endif
        if initializeImmediately {
            hasStarted = true
            vaultLaunchState = .ready
            initializeRuntime()
        }
    }

#if DEBUG
    init(
        makeRuntime: @escaping @MainActor () throws -> PlainpostAppRuntime,
        makeReadOnlyRuntime: (@MainActor () throws -> PlainpostAppRuntime)? = nil,
        monitor: @escaping @MainActor (PlainpostAppRuntime) async throws -> Void,
        shutdownRuntime: @escaping @MainActor (PlainpostAppRuntime) async -> Void = {
            runtime in await runtime.shutdown()
        },
        prepareService: @escaping @Sendable () async -> Void = {},
        vaultReadiness: @escaping @Sendable () async -> PlainpostVaultLaunchState = { .ready },
        unlockVault: @escaping @Sendable (String) async -> PlainpostVaultLaunchState = { _ in .ready
        },
        startOverVault: @escaping @Sendable (String) async -> PlainpostVaultLaunchState = { _ in .keyMissing },
        lockVault: @escaping @Sendable () async -> Void = {},
        acceptanceReadinessBootstrap:
            @escaping @Sendable (PlainpostVaultLaunchState) async -> PlainpostVaultLaunchState,
        initializeImmediately: Bool = true
    ) {
        self.makeRuntime = makeRuntime
        self.makeReadOnlyRuntime = makeReadOnlyRuntime ?? makeRuntime
        self.monitor = monitor
        self.shutdownRuntime = shutdownRuntime
        prepareServiceAction = prepareService
        self.vaultReadiness = vaultReadiness
        unlockVaultAction = unlockVault
        startOverVaultAction = startOverVault
        lockVaultAction = lockVault
        self.acceptanceReadinessBootstrap = acceptanceReadinessBootstrap
        if initializeImmediately {
            hasStarted = true
            vaultLaunchState = .ready
            initializeRuntime()
        }
    }
#endif

    deinit {
        monitoringTask?.cancel()
        lockedVaultWatchTask?.cancel()
        unavailableServiceWatchTask?.cancel()
        readinessTask?.cancel()
        runtimeAccessTask?.cancel()
        notificationOpenTask?.cancel()
        cachedMailTask?.cancel()
        runtimePreparationTask?.cancel()
    }

    public func start(readOnly: Bool = false) {
        accountReadOnly = readOnly
        if hasStarted {
            if runtime != nil, runtimeReadOnly != readOnly {
                replaceRuntimeForAccountAccess()
                return
            }
            reconcileMailMonitoring()
            return
        }
        hasStarted = true
        beginReadinessCheck()
    }

    public func retry() {
        guard !shutdownInProgress else { return }
        if teardownInProgress {
            hasStarted = true
            retryAfterTeardown = true
            return
        }
        // The service's own problem: restart it, so it opens its core and tries the update again.
        if runtime == nil, mailCantStart?.isServiceSide == true, restartService != nil {
            mailCantStart = nil
            runtimeError = nil
            hasStarted = true
            beginReadinessCheck(isRetry: true, restartsService: true)
            return
        }
        if vaultLaunchState == .ready {
            if runtime == nil {
                mailCantStart = nil
                initializeRuntime(isRetry: true)
            } else {
                beginReadinessCheck(isRetry: true)
            }
        } else {
            hasStarted = true
            beginReadinessCheck(isRetry: true)
        }
    }

    public func unlockVault() {
        guard vaultLaunchState == .locked, !teardownInProgress, !shutdownInProgress else { return }
        lockVaultError = nil
        beginReadinessCheck(unlockReason: Self.unlockReason)
    }

    /// "Start Over with Saved Sign-ins", offered only while the vault key is
    /// missing: the service archives the saved sign-ins the lost key can no
    /// longer open, creates a fresh key and unlocks it. Each account then asks
    /// to sign in again.
    public func startOverWithSavedSignIns() {
        guard vaultLaunchState == .keyMissing, !teardownInProgress, !shutdownInProgress else { return }
        vaultStartOverError = nil
        beginReadinessCheck(unlockReason: Self.unlockReason, startsOver: true)
    }

    /// Explicit Lock Vault (menu bar). Vault ruling: the vault stays
    /// unlocked for the whole login session and locks only on sign-out or
    /// session end, on this explicit lock, or when the service terminates;
    /// never on window close, sleep or screen lock. The runtime stops, and
    /// resumes after an unlock from the menu bar, a window or the CLI.
    public func lockVault() async {
        guard hasStarted, !shutdownInProgress, !teardownInProgress else { return }
        let generation = nextLifecycleGeneration()
        readinessTask?.cancel()
        readinessTask = nil
        runtimeAccessTask?.cancel()
        runtimeAccessTask = nil
        teardownInProgress = true
        releaseCachedMail()
        await releaseRuntime()
        guard lifecycleGeneration == generation, !shutdownInProgress else { return }
        if let explicitLockAction {
            do {
                try await explicitLockAction()
            } catch {
                guard lifecycleGeneration == generation, !shutdownInProgress else { return }
                // Never show a locked state the service did not reach:
                // report it and bring the runtime back.
                lockVaultError = Self.lockVaultFailureMessage
                teardownInProgress = false
                beginReadinessCheck(isRetry: true)
                return
            }
        } else {
            await lockVaultAction()
        }
        guard lifecycleGeneration == generation, !shutdownInProgress else { return }
        lockVaultError = nil
        vaultWasOpen = false
        isUnlocking = false
        vaultLaunchState = .locked
        teardownInProgress = false
        watchLockedVault(generation: generation)
    }

    public func shutdown() async {
        let generation = nextLifecycleGeneration()
        lockedVaultWatchTask?.cancel()
        lockedVaultWatchTask = nil
        unavailableServiceWatchTask?.cancel()
        unavailableServiceWatchTask = nil
        hasStarted = false
        shutdownInProgress = true
        teardownInProgress = true
        retryAfterTeardown = false
        readinessTask?.cancel()
        readinessTask = nil
        runtimeAccessTask?.cancel()
        runtimeAccessTask = nil
        releaseCachedMail()
        await releaseRuntime()
        guard lifecycleGeneration == generation else { return }
        await lockVaultAction()
        guard lifecycleGeneration == generation else { return }
        vaultWasOpen = false
        isUnlocking = false
        vaultLaunchState = .locked
        teardownInProgress = false
        shutdownInProgress = false
    }

    public func requestNotificationOpen(token: String) {
        pendingNotificationOpenToken = token
        notificationOpenTask?.cancel()
        notificationOpenTask = nil
        resolvePendingNotificationOpenIfPossible()
    }

    public func consumeNotificationOpenRequest(id: UUID) {
        guard notificationOpenRequest?.id == id else { return }
        notificationOpenRequest = nil
    }

    private func beginReadinessCheck(
        unlockReason: String? = nil,
        startsOver: Bool = false,
        isRetry: Bool = false,
        restartsService: Bool = false
    ) {
        guard !shutdownInProgress else { return }
        if teardownInProgress {
            if isRetry {
                retryAfterTeardown = true
            }
            return
        }
        let generation = nextLifecycleGeneration()
        readinessTask?.cancel()
        lockedVaultWatchTask?.cancel()
        lockedVaultWatchTask = nil
        isUnlocking = unlockReason != nil
        vaultLaunchState = .checking
        showCachedMailIfSlow(generation: generation)
        let restartService = restartsService ? restartService : nil
        readinessTask = Task { [prepareServiceAction, vaultReadiness, unlockVaultAction, startOverVaultAction] in
            await restartService?()
            await prepareServiceAction()
            guard !Task.isCancelled else { return }
            let initialState =
                if let unlockReason {
                    startsOver
                        ? await startOverVaultAction(unlockReason)
                        : await unlockVaultAction(unlockReason)
                } else {
                    await vaultReadiness()
                }
            #if DEBUG
            let state =
                if unlockReason == nil, let acceptanceReadinessBootstrap {
                    await acceptanceReadinessBootstrap(initialState)
                } else { initialState }
            #else
            let state = initialState
            #endif
            guard !Task.isCancelled else { return }
            // Started over: the Ask Mail chats saved under the old sign-ins go too, before a
            // runtime can reopen them.
            if startsOver, state == .ready, lifecycleGeneration == generation { AgentChatStore.default.removeAll() }
            await applyVaultLaunchState(state, isRetry: isRetry, generation: generation, askedFor: unlockReason != nil)
            if startsOver, lifecycleGeneration == generation {
                switch state {
                case .ready: startedOverWithSavedSignIns = true
                case .keyMissing: vaultStartOverError = Self.vaultStartOverFailureMessage
                default: break
                }
            }
        }
    }

    private func applyVaultLaunchState(
        _ state: PlainpostVaultLaunchState,
        isRetry: Bool,
        generation: UInt64,
        askedFor: Bool = false
    ) async {
        guard lifecycleGeneration == generation, !shutdownInProgress else { return }
        isUnlocking = false
        // The saved mail stays up while the service can't be reached, never over a vault
        // that needs the user.
        if state != .serviceUnavailable { releaseCachedMail() }
        guard state == .ready else {
            teardownInProgress = true
            await releaseRuntime()
            guard lifecycleGeneration == generation, !shutdownInProgress else { return }
            enterNonReadyState(state, generation: generation, askedFor: askedFor)
            return
        }
        serviceUnavailableAttempts = 0
        vaultWasOpen = true
        lockedVaultAnnouncer?.foundOpen()
        vaultLaunchState = .ready
        if runtime == nil {
            initializeRuntime(isRetry: isRetry)
        }
    }

    /// Re-reads a locked vault (status only, never an unlock prompt) until
    /// it opens elsewhere, then resumes the runtime. A hidden login launch
    /// meets a locked vault after every reboot or logout; the menu bar
    /// offers the unlock, and this picks up an unlock made from the CLI.
    private func watchLockedVault(generation: UInt64) {
        lockedVaultWatchTask?.cancel()
        let interval = lockedVaultPollInterval
        lockedVaultWatchTask = Task { [weak self, vaultReadiness] in
            while !Task.isCancelled {
                do { try await Task.sleep(for: interval) } catch { return }
                guard let self, self.lifecycleGeneration == generation,
                      self.vaultLaunchState == .locked,
                      !self.teardownInProgress, !self.shutdownInProgress
                else { return }
                let state = await vaultReadiness()
                guard !Task.isCancelled, self.lifecycleGeneration == generation,
                      self.vaultLaunchState == .locked
                else { return }
                if state == .ready {
                    self.lockedVaultWatchTask = nil
                    await self.applyVaultLaunchState(.ready, isRetry: true, generation: generation)
                    return
                }
            }
        }
    }

    /// Reads the mail already on this Mac when a re-check of a vault that was open is slow to
    /// answer, so a busy or briefly unanswered service keeps the mailbox, not a spinner. A launch
    /// or an unlock doesn't: the vault may well be locked (a service that just started always is),
    /// and the mail would show, go for the unlock screen, and come back.
    private func showCachedMailIfSlow(generation: UInt64) {
        cachedMailTask?.cancel()
        cachedMailTask = nil
        guard vaultWasOpen, !isUnlocking, canShowCachedMail else { return }
        let delay = cachedMailDelay
        cachedMailTask = Task { [weak self] in
            do { try await Task.sleep(for: delay) } catch { return }
            guard let self else { return }
            self.cachedMailTask = nil
            guard self.lifecycleGeneration == generation, self.vaultLaunchState == .checking,
                  self.runtime == nil, !self.shutdownInProgress
            else { return }
            self.cachedMailRuntime = try? self.makeReadOnlyRuntime()
        }
    }

    private var canShowCachedMail: Bool {
        showsCachedMailWhileChecking && !accountReadOnly && runtime == nil && cachedMailRuntime == nil
            && !shutdownInProgress
    }

    /// The service isn't answering: the mail saved on this Mac shows, read-only, under a notice.
    private func showCachedMailForUnansweredService() {
        guard canShowCachedMail else { return }
        cachedMailTask?.cancel()
        cachedMailTask = nil
        cachedMailRuntime = try? makeReadOnlyRuntime()
    }

    private func releaseCachedMail() {
        cachedMailTask?.cancel()
        cachedMailTask = nil
        guard let cached = cachedMailRuntime else { return }
        cachedMailRuntime = nil
        let shutdownRuntime = shutdownRuntime
        Task { @MainActor in await shutdownRuntime(cached) }
    }

    private func releaseRuntime() async {
        notificationOpenTask?.cancel()
        notificationOpenTask = nil
        monitoringTask?.cancel()
        monitoringTask = nil
        if let runtimeShutdownTask {
            await runtimeShutdownTask.value
            return
        }
        guard let runtimeToShutdown = runtime else { return }
        runtime = nil
        runtimeReadOnly = nil
        let shutdownRuntime = shutdownRuntime
        let task = Task { @MainActor in
            await shutdownRuntime(runtimeToShutdown)
        }
        runtimeShutdownTask = task
        await task.value
        runtimeShutdownTask = nil
    }

    private func handleRuntimeFailure(
        _ error: PlainpostServiceClientError,
        from failedRuntime: PlainpostAppRuntime
    ) async {
        guard runtime === failedRuntime,
            let state = PlainpostVaultReadinessGate.runtimeFailureState(for: error)
        else { return }
        let generation = nextLifecycleGeneration()
        readinessTask?.cancel()
        readinessTask = nil
        teardownInProgress = true
        vaultLaunchState = .checking
        await releaseRuntime()
        guard lifecycleGeneration == generation, !shutdownInProgress else { return }
        if error == .serviceUnavailable || error == .timedOut {
            teardownInProgress = false
            retryAfterTeardown = false
            beginReadinessCheck(isRetry: true)
            return
        }
        // A CLI lock surfaces here as a runtime failure; the watch started
        // below lets a later CLI unlock resume the runtime.
        enterNonReadyState(state, generation: generation)
    }

    /// Publishes a state other than ready and keeps it recovering without a
    /// window: a locked vault is re-read, an unavailable service is asked
    /// again on a backoff. A retry queued during teardown runs instead.
    /// `askedFor`: an unlock the person started ended here (they cancelled the prompt), so a locked
    /// vault is no news to them.
    private func enterNonReadyState(_ state: PlainpostVaultLaunchState, generation: UInt64, askedFor: Bool = false) {
        vaultLaunchState = state
        if state == .locked {
            lockVaultError = nil
            lockedVaultAnnouncer?.foundLocked(askedFor: askedFor)
        }
        if state == .serviceUnavailable {
            showCachedMailForUnansweredService()
        } else {
            vaultWasOpen = false
        }
        let retryQueued = retryAfterTeardown
        finishTeardown(generation: generation)
        guard !retryQueued, lifecycleGeneration == generation, !shutdownInProgress else { return }
        switch state {
        case .locked: watchLockedVault(generation: generation)
        case .serviceUnavailable: watchUnavailableService(generation: generation)
        default: break
        }
    }

    /// Re-runs readiness for an unavailable service (busy migrating, hung,
    /// or not loaded yet) on a bounded backoff, capped at five minutes. Each
    /// pass goes through `prepareService`, which restarts a service that
    /// stays busy too long.
    private func watchUnavailableService(generation: UInt64) {
        unavailableServiceWatchTask?.cancel()
        let delay = serviceUnavailableBackoff[min(serviceUnavailableAttempts, serviceUnavailableBackoff.count - 1)]
        serviceUnavailableAttempts += 1
        unavailableServiceWatchTask = Task { [weak self] in
            do { try await Task.sleep(for: delay) } catch { return }
            guard let self, self.lifecycleGeneration == generation,
                  self.vaultLaunchState == .serviceUnavailable,
                  !self.teardownInProgress, !self.shutdownInProgress
            else { return }
            self.unavailableServiceWatchTask = nil
            self.beginReadinessCheck(isRetry: true)
        }
    }

    private func initializeRuntime(isRetry: Bool = false) {
        guard runtime == nil, runtimeShutdownTask == nil, runtimePreparationTask == nil, !teardownInProgress,
              !shutdownInProgress
        else { return }
        monitoringTask?.cancel()
        monitoringTask = nil
        guard !accountReadOnly, let prepareRuntime else {
            finishInitializingRuntime(isRetry: isRetry, preparationFailure: nil)
            return
        }
        // The waits poll the service's files: off the main actor, so a slow upgrade never stalls the
        // window (R4 swift-parity m4).
        let generation = lifecycleGeneration
        runtimePreparationTask = Task { [weak self] in
            var failure: (any Error)?
            do { try await prepareRuntime() } catch { failure = error }
            guard let self else { return }
            self.runtimePreparationTask = nil
            guard !Task.isCancelled, self.lifecycleGeneration == generation, self.runtime == nil,
                  self.runtimeShutdownTask == nil, !self.teardownInProgress, !self.shutdownInProgress
            else { return }
            self.finishInitializingRuntime(isRetry: isRetry, preparationFailure: failure)
        }
    }

    private func finishInitializingRuntime(isRetry: Bool, preparationFailure: (any Error)?) {
        do {
            if let preparationFailure { throw preparationFailure }
            try coreLaunch?.requireOpen()
            let runtime = try (accountReadOnly ? makeReadOnlyRuntime : makeRuntime)()
            self.runtime = runtime
            runtimeReadOnly = accountReadOnly
            runtimeError = nil
            mailCantStart = nil
            resolvePendingNotificationOpenIfPossible()
            reconcileMailMonitoring()
        } catch {
            runtime = nil
#if DEBUG
            if acceptanceReadinessBootstrap != nil {
                FileHandle.standardError.write(
                    Data("Plainpost acceptance: runtime initialization unavailable\n".utf8)
                )
            }
#endif
            mailCantStart = MailCantStartNotice.from(error)
            runtimeError = isRetry
                ? "Local runtime initialization still failed. Check that the local data directory is writable, then try again."
                : "Local runtime initialization failed. Check that the local data directory is writable, then try again."
        }
    }

    private func reconcileMailMonitoring() {
        monitoringTask?.cancel()
        monitoringTask = nil
        guard !accountReadOnly, let runtime else { return }
        let monitor = monitor
        monitoringTask = Task { [weak self, runtime, monitor] in
            await runtime.startNewMailAlerts()
            while !Task.isCancelled {
                do {
                    try await monitor(runtime)
                    return
                } catch is CancellationError {
                    return
                } catch let error as PlainpostServiceClientError {
                    guard !Task.isCancelled, let self else { return }
                    if await self.serviceStillAnswers(after: error, runtime: runtime) { continue }
                    guard !Task.isCancelled else { return }
                    await self.handleRuntimeFailure(error, from: runtime)
                    return
                } catch {
                    return
                }
            }
        }
    }

    /// One slow request says nothing about the service: when it still reports an open vault,
    /// the runtime and its windows stay as they are. A dropped connection counts too: a call
    /// that times out takes the connection, and every call still on it, down with it, and the
    /// service relaunches on demand anyway. Only a vault that needs the user, or a service that
    /// stays unanswered through every ask, rebuilds the runtime.
    private func serviceStillAnswers(
        after error: PlainpostServiceClientError,
        runtime: PlainpostAppRuntime
    ) async -> Bool {
        guard error == .timedOut || error == .serviceUnavailable else { return false }
        var pauses = serviceProbeRetryDelays[...]
        while true {
            let state = await vaultReadiness()
            guard !Task.isCancelled, self.runtime === runtime else { return false }
            if state == .ready { return true }
            guard state == .serviceUnavailable, let pause = pauses.popFirst() else { return false }
            do { try await Task.sleep(for: pause) } catch { return false }
            guard self.runtime === runtime else { return false }
        }
    }

    private func resolvePendingNotificationOpenIfPossible() {
        guard notificationOpenTask == nil,
              let token = pendingNotificationOpenToken,
              let runtime
        else { return }
        notificationOpenTask = Task { [weak self, runtime] in
            let destination = await runtime.resolveNotificationOpen(token)
            guard !Task.isCancelled, let self,
                  self.runtime === runtime,
                  self.pendingNotificationOpenToken == token
            else { return }
            self.pendingNotificationOpenToken = nil
            self.notificationOpenRequest = PlainpostNotificationOpenRequest(
                destination: destination
            )
            self.notificationOpenTask = nil
        }
    }

    private func replaceRuntimeForAccountAccess() {
        let generation = nextLifecycleGeneration()
        runtimeAccessTask?.cancel()
        teardownInProgress = true
        runtimeAccessTask = Task { [weak self] in
            guard let self else { return }
            await self.releaseRuntime()
            guard !Task.isCancelled, self.lifecycleGeneration == generation else { return }
            self.teardownInProgress = false
            self.runtimeAccessTask = nil
            self.initializeRuntime()
        }
    }

    private func nextLifecycleGeneration() -> UInt64 {
        lifecycleGeneration &+= 1
        return lifecycleGeneration
    }

    private func finishTeardown(generation: UInt64) {
        guard lifecycleGeneration == generation, !shutdownInProgress else { return }
        teardownInProgress = false
        guard retryAfterTeardown else { return }
        retryAfterTeardown = false
        beginReadinessCheck(isRetry: true)
    }
}

/// Hands the service ownership found by the restorer (off the main actor)
/// to the application model.
final class PlainpostServiceOwnershipRelay: @unchecked Sendable {
    private let lock = NSLock()
    private var storedHandler: (@MainActor (PlainpostServiceOwnership) -> Void)?

    var handler: (@MainActor (PlainpostServiceOwnership) -> Void)? {
        get { lock.withLock { storedHandler } }
        set { lock.withLock { storedHandler = newValue } }
    }

    func publish(_ ownership: PlainpostServiceOwnership) {
        let handler = handler
        Task { @MainActor in handler?(ownership) }
    }
}

/// What the bundled-service restorer does on each readiness check.
enum PlainpostBundledServiceRestore {
    /// Asks the running service who it is. Unreachable means the job is
    /// missing or unloaded.
    static func reported(
        _ client: any PlainpostServiceClientProtocol
    ) async -> PlainpostBundledServiceRefreshPolicy.Reported {
        // A timeout means the job answered the lookup but is still busy
        // starting; ask once more before calling it busy.
        for attempt in 1...2 {
            do {
                guard let identity = try await client.serviceIdentity() else { return .unidentified }
                return .identity(identity)
            } catch PlainpostServiceClientError.timedOut {
                if attempt == 2 { return .busy }
            } catch {
                return .unreachable
            }
        }
        return .busy
    }

    /// Bounces the service only when the policy says so, then reports who
    /// runs it.
    static func run(
        client: any PlainpostServiceClientProtocol,
        expected: PlainpostServiceBuildIdentity?,
        isRegistered: Bool,
        unregister: () async throws -> Void,
        register: () async throws -> Void,
        publish: (PlainpostServiceOwnership) -> Void,
        busyTracker: PlainpostServiceBusyTracker = PlainpostServiceBusyTracker(),
        now: Date = Date(),
        systemOverloaded: () -> Bool = { PlainpostSystemLoad.isOverloaded() },
        bundleIsGone: (String) -> Bool = { PlainpostBundlePresence.isGone(path: $0) }
    ) async throws {
        let firstAnswer = await reported(client)
        let busy = busyTracker.record(firstAnswer, now: now)
        let decision = PlainpostBundledServiceRefreshPolicy.decide(
            isRegistered: isRegistered,
            reported: firstAnswer,
            expected: expected,
            consecutiveBusyChecks: busy.count,
            busyDuration: busy.duration,
            systemOverloaded: firstAnswer == .busy && systemOverloaded(),
            bundleIsGone: bundleIsGone
        )
        switch decision {
        case .keepRunning:
            publish(firstAnswer == .busy ? .unknown : .own)
        case .foreign(let bundlePath):
            publish(.foreign(bundlePath: bundlePath))
        case .refresh:
            busyTracker.reset()
            try await PlainpostBundledAgentRefresh.refresh(
                isEnabled: isRegistered,
                unregister: unregister,
                register: register
            )
            if case .identity(let identity) = await reported(client) {
                publish(PlainpostServiceOwnership.evaluate(reported: identity, expected: expected))
            } else {
                publish(.unknown)
            }
        }
    }
}

@MainActor
final class DefaultGUIServiceOwner {
    private let configuration: PlainpostAppRuntimeConfiguration
    private let serviceClient: any PlainpostServiceClientProtocol
    private let readinessGate: PlainpostVaultReadinessGate
    private let serviceRestorer: PlainpostPackagedServiceRestorer
    let ownershipRelay = PlainpostServiceOwnershipRelay()
    private let busyTracker = PlainpostServiceBusyTracker()

    init(
        configuration: PlainpostAppRuntimeConfiguration,
        serviceClient: (any PlainpostServiceClientProtocol)? = nil
    ) {
        self.configuration = configuration
        let resolved = serviceClient ?? configuration.serviceClient
        self.serviceClient = resolved
        readinessGate = PlainpostVaultReadinessGate(serviceClient: resolved)
        #if os(macOS)
        let legacyPlistURL = FileManager.default.homeDirectoryForCurrentUser
            .appendingPathComponent("Library/LaunchAgents", isDirectory: true)
            .appendingPathComponent(PlainpostPackagedServiceRestorer.bundledPlistName)
        let relay = ownershipRelay
        let busyTracker = busyTracker
        let appBundleURL = Bundle.main.bundleURL
        serviceRestorer = PlainpostPackagedServiceRestorer(
            appBundleURL: appBundleURL,
            legacyPlistURL: legacyPlistURL,
            registerService: {
                let service = SMAppService.agent(
                    plistName: PlainpostPackagedServiceRestorer.bundledPlistName
                )
                try await PlainpostBundledServiceRestore.run(
                    client: resolved,
                    expected: PlainpostServiceBuildIdentity.bundledService(appBundleURL: appBundleURL),
                    isRegistered: service.status == .enabled,
                    unregister: { try await service.unregister() },
                    register: { try service.register() },
                    publish: { relay.publish($0) },
                    busyTracker: busyTracker
                )
            }
        )
        #else
        // iOS has no launchd background agent to restore; use a no-op restorer
        // with the same call surface as the macOS one.
        serviceRestorer = PlainpostPackagedServiceRestorer(
            appBundleURL: Bundle.main.bundleURL,
            legacyPlistURL: nil,
            registerService: {}
        )
        #endif
    }

    /// A read-write runtime opens once the service made its core file and migrated the database
    /// (`PlainpostApplicationModel.prepareRuntime`, off the main actor).
    func makeRuntime(accountAccess: PlainpostRuntimeAccountAccess = .readWrite) throws -> PlainpostAppRuntime {
        try PlainpostAppRuntime(configuration: configuration, accountAccess: accountAccess)
    }

    nonisolated static func waitForService(databaseURL: URL) async throws {
        try await MacCoreStoreWait.waitForServiceCoreStore(besideDatabase: databaseURL)
        try await MacCoreStoreWait.waitForServiceMigration(databaseURL: databaseURL)
    }

    /// Restarts the packaged service (its launch agent goes out and back in, as a stale or stuck one
    /// does on a readiness check), so it opens its core and tries the storage update again. An app
    /// that isn't packaged has no agent to restart.
    nonisolated static func restartPackagedService() async {
        #if os(macOS)
        let service = SMAppService.agent(plistName: PlainpostPackagedServiceRestorer.bundledPlistName)
        guard service.status == .enabled else { return }
        do {
            try await PlainpostBundledAgentRefresh.refresh(
                isEnabled: true, unregister: { try await service.unregister() }, register: { try service.register() }
            )
        } catch {
            let nsError = error as NSError
            packagedServiceLogger.error(
                "restart_failed domain=\(nsError.domain, privacy: .public) code=\(nsError.code, privacy: .public)"
            )
        }
        #endif
    }

    func prepareService() async {
        do {
            _ = try await serviceRestorer.restore()
        } catch {
            let nsError = error as NSError
            packagedServiceLogger.error(
                "restore_failed domain=\(nsError.domain, privacy: .public) code=\(nsError.code, privacy: .public) description=\(nsError.localizedDescription, privacy: .public)"
            )
        }
    }

    func evaluate() async -> PlainpostVaultLaunchState { await readinessGate.evaluate() }

    func unlock(reason: String) async -> PlainpostVaultLaunchState {
        await readinessGate.unlock(reason: reason)
    }

    func startOver(reason: String) async -> PlainpostVaultLaunchState {
        await readinessGate.startOver(reason: reason)
    }

    func lock() async { try? await serviceClient.lock() }

    func lockReportingFailure() async throws { try await serviceClient.lock() }
}
