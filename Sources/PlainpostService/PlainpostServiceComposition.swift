import Foundation
import PlainpostAccounts
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostDB
import PlainpostNodeMailMode
import PlainpostNodeTransport
import PlainpostProtocolTypes
import PlainpostSecrets
import PlainpostServiceIPC
import PlainpostServiceRuntime
import PlainpostAccountProtocol

struct PlainpostServiceComposition {
    let listener: PlainpostServiceListener
    let lifecycle: PlainpostServiceLifecycleCoordinator
    let operations: PlainpostServiceOperations
    let store: SQLiteMailStore
    /// The core's Node client on the service's writer core (P6-h2); nil when the core didn't open or the split is
    /// blocked (no Node mail runs then, R4-F4). `main` starts it after the listener and stops it at shutdown.
    var nodeClient: ServiceNodeClient? = nil
    /// This Mac's Send Later and follow-up alerts (#95): the service posts them; nil when the core didn't open or the
    /// service isn't in an app bundle.
    var deviceJobAlerts: ServiceDeviceJobAlerts? = nil

    /// The service's Google and Microsoft OAuth clients, for account setup and reauthorization
    /// (signed-in accounts authenticate in the core, P4-b/P4-g). The Google Desktop client and the
    /// Microsoft Mac client come from the packaged bundle (or, for the service helper, its
    /// containing app); without one, that provider's setup fails with `notConfigured`.
    ///
    /// Their token, profile and Graph calls go through `transport`, the service's writer core.
    static func makeMailCredentials(
        store: SQLiteMailStore,
        vault: any CredentialVault,
        bundle: Bundle,
        transport: any ProviderTransport = ProcessProviderTransport()
    ) -> (googleOAuthTokens: GoogleOAuthTokenClient?, microsoftOAuth: MicrosoftMailOAuthProvider?) {
        let tokens = GoogleOAuthDesktopClient.resolve(from: bundle).map {
            GoogleOAuthTokenClient(client: $0, transport: transport)
        }
        let microsoft = MicrosoftOAuthPublicClient.resolveMac(from: bundle).map {
            MicrosoftMailOAuthProvider(client: $0, transport: transport)
        }
        return (tokens, microsoft)
    }

    /// Sets this process's wording from a status the Node answered: hosted when it lists its
    /// hosted state.
    static let followNodeWording: @Sendable (NodeSyncStatusResult) -> Void = { status in
        PlainpostNodeWording.process = status.hosted == nil ? .selfHost : .hosted
    }

    /// What runs after a mirror pass that committed mail (`NodeMirrorCommitted`). The new-mail alerts the pass
    /// recorded go through the rule step now, so they are ready (and the app's delivery is signalled) without waiting
    /// for a background-job drain: on a Mac whose mail comes only through its Node, nothing else runs that step soon
    /// enough. `mailCommitted` tells the app (`PlainpostNodeMirrorSignal`), which runs Smart Inbox and search upkeep for
    /// the mail, as after a Direct sync. (The core's loop already dispatched the changes waiting for the mirror.)
    static func afterNodeMirroring(
        operations: PlainpostServiceOperations,
        mailCommitted: @escaping @Sendable () -> Void = PlainpostNodeMirrorSignal.postMailCommitted
    ) -> @Sendable ([String]) async -> Void {
        { _ in
            await operations.resolveNewMailRules()
            mailCommitted()
        }
    }

    /// The device's Node-account side as the service reads it from the shared group the app writes (membership,
    /// device identity, verified trust head, stored session); it never creates an identity.
    static func makeNodeAccountRuntime() -> (runtime: NodeAccountBrokerRuntime, credentials: AccountCredentialStore, endpointStore: SyncNodeEndpointStore)? {
        let group = PlainpostAccountSharedKeychain.accessGroup
        let credentials = AccountCredentialStore(accessGroup: group)
        guard let endpointStore = try? SyncNodeEndpointStore(accessGroup: group) else { return nil }
        let runtime = NodeAccountBrokerRuntime(credentials: credentials, endpointStore: endpointStore, platform: .macos)
        return (runtime, credentials, endpointStore)
    }

    /// The core's Node host ports for the service's writer core (decision 3, P6-a/P6-sw): custody of the device's
    /// Node session and the switcher's move flag.
    static func installNodeHostPorts(
        runtime: NodeAccountBrokerRuntime, credentials: AccountCredentialStore, endpointStore: SyncNodeEndpointStore,
        moving: MovingAccounts
    ) {
        CoreNodeSessionHost.install(.nodeAccount(runtime: runtime, credentials: credentials, endpointStore: endpointStore))
        CoreNodeSwitchHost.install(CoreNodeSwitchHost(moving: { !moving.isEmpty }))
    }

    /// The app's XPC Node routes, answered through the core's lane (P6-h2): a Node session request is a
    /// `NodeProxyRequest` stamped caller `app` and this Mac's Node account (the lane checks `appRoutes`), the
    /// scheduled-job pseudo-route a `SubmitScheduledJobOperation`; the account and trust commands.
    static func nodeSessionHandlers(
        nodeClient: ServiceNodeClient?,
        accounts: ServiceNodeAccounts? = nil,
        trust: NodeAccountTrustActions? = nil
    ) -> PlainpostNodeSessionHandlers {
        var accountCommands: (@Sendable (PlainpostNodeAccountCommand) async throws -> PlainpostNodeAccountReply)?
        if let accounts {
            accountCommands = { command in try await accounts.perform(command) }
        }
        var trustCommands: (@Sendable (PlainpostNodeTrustCommand) async throws -> PlainpostNodeTrustReply)?
        if let trust {
            trustCommands = { command in try await trust.performNodeTrustCommand(command) }
        }
        return PlainpostNodeSessionHandlers(
            perform: { request in
                guard let nodeClient, let active = nodeClient.currentNodeAccountID() else {
                    throw PlainpostServiceClientError.nodeSession(.noActiveSession)
                }
                // #76: a request about one logical mailbox (a scheduled job, a held draft) goes to the membership
                // whose Node serves that mailbox's account; any other to the active one.
                let nodeAccountID = nodeClient.nodeAccountID(servingLogicalMailboxIn: request.body) ?? active
                do {
                    return try await appNodeRequest(request, nodeAccountID: nodeAccountID, submit: nodeClient.submit)
                } catch {
                    throw PlainpostServiceClientError.nodeSession(nodeSessionFailure(for: error))
                }
            },
            accounts: accountCommands,
            trust: trustCommands
        )
    }

    /// One app Node request through the writer core's lane, as the broker relayed it.
    static func appNodeRequest(
        _ request: PlainpostNodeSessionRequest, nodeAccountID: String,
        submit: @Sendable (CoreAPIV1.Request) async throws -> CoreAPIV1.Result
    ) async throws -> PlainpostNodeSessionResponse {
        if request.method == "POST", request.path == appScheduledJobOperationPath {
            let result = try await submit(.submitScheduledJobOperation(.init(
                nodeAccountID: nodeAccountID, body: request.body.base64EncodedString())))
            guard case .scheduledJobOperationResult(let answer) = result, let body = Data(base64Encoded: answer.body) else {
                throw CoreNodeClientError.unexpectedResult
            }
            return try PlainpostNodeSessionResponse(
                statusCode: Int(answer.status), headers: ["Content-Type": "application/json"], body: body)
        }
        guard let method = CoreAPIV1.NodeProxyRequestMethod(rawValue: request.method) else {
            throw CoreNodeClientError.node(.invalidValue, message: "method")
        }
        let result = try await submit(.nodeProxyRequest(.init(
            nodeAccountID: nodeAccountID, caller: .app, method: method, path: request.path,
            body: request.body.base64EncodedString(), captureDigest: nil)))
        guard case .nodeProxyRequestResult(let answer) = result, let body = Data(base64Encoded: answer.body) else {
            throw CoreNodeClientError.unexpectedResult
        }
        var headers: [String: String] = [:]
        for header in answer.headers { headers[header.name] = header.value }
        return try PlainpostNodeSessionResponse(statusCode: Int(answer.status), headers: headers, body: body)
    }

    /// The broker's app pseudo-route for a scheduled-job operation (`NodeSyncPlatformCodec.appScheduledJobOperationPath`).
    static let appScheduledJobOperationPath = "/v1/app/scheduled-jobs/operations"

    /// A lane failure as the typed XPC failure the app reads (`NodeSessionBroker.failure(for:)`'s words).
    static func nodeSessionFailure(for error: any Error) -> PlainpostNodeSessionFailure {
        guard case CoreNodeClientError.node(let failure, _) = error else {
            if let failure = error as? PlainpostServiceClientError, case .nodeSession(let inner) = failure { return inner }
            return .unavailable
        }
        switch failure {
        case .pathNotAllowed: return .pathNotAllowed
        case .notAdmitted: return .notAdmitted
        case .authenticationRejected: return .authenticationRejected
        case .applicationResultUncertain: return .applicationResultUncertain
        case .transportFailureAfterDispatch: return .transportFailureAfterDispatch
        case .nodeUnreachable, .transportFailure: return .transportFailure
        case .invalidValue, .untrustedResponse: return .invalidValue
        case .unavailable, .unknown: return .unavailable
        }
    }

    /// The Mac's Node-account trust actions (Batch 5), through the core's lane (caller `service`, the signed-request
    /// digest captured): the app asks over XPC. The service reads the identity, trust and session the app writes in
    /// the shared group, and never creates an identity (§6.4): the app creates it before a setup or a join.
    static func makeNodeTrustActions(
        nodeClient: ServiceNodeClient, credentials: AccountCredentialStore, endpointStore: SyncNodeEndpointStore
    ) -> NodeAccountTrustActions {
        var environment = NodeAccountTrustActions.Environment(
            credentials: credentials,
            endpointStore: endpointStore,
            profileStore: SyncNodeBootstrapProfileStore(),
            platform: .macos,
            createsIdentity: false,
            trustSender: {
                guard let host = await nodeClient.host else { throw NodeSessionBrokerError.noEnrolledNode }
                return CoreNodeHostSender(host: host)
            },
            // The session's own monitor: one place verifies a removal and ends the session.
            synchronize: {
                guard let monitor = await nodeClient.trustMonitor else { throw NodeSessionBrokerError.unavailable }
                return try await monitor.synchronize()
            },
            sessionChanged: { await nodeClient.sessionChanged() },
            sessionEnded: { await nodeClient.sessionChanged() }
        )
        // Reconnect picks the chain of the Node the kept accounts belong to (`NodeAccountReconnect`).
        environment.reconnectEvidence = { await nodeClient.reconnectEvidence() }
        environment.addressesByNode = { nodeClient.addressesByNode() }
        environment.statusByNode = { nodeClient.statusByNode() }
        // A command for a membership the page chose (#76) goes over that membership's own client and monitor.
        environment.membershipSender = { accountID in
            guard nodeClient.isLiveMembership(accountID.rawValue) else { throw NodeSessionBrokerError.noEnrolledNode }
            return CoreNodeHostSender(host: nodeClient.membershipHost(accountID.rawValue))
        }
        environment.membershipSynchronize = { accountID in
            guard let monitor = await nodeClient.trustMonitor(nodeAccountID: accountID.rawValue) else { throw NodeSessionBrokerError.unavailable }
            return try await monitor.synchronize()
        }
        return NodeAccountTrustActions(environment: environment)
    }

    /// The app's core channel on the service's writer core: a call answers at once, a submit when
    /// its result arrives. Without a core, the listener answers the channel unavailable.
    /// `answered` hears each request the core answered (this Mac's job alerts read the jobs again after one that
    /// scheduled, changed or cancelled a job).
    static func coreRequestHandler(
        core: PlainpostCore?, answered: (@Sendable (Data) -> Void)? = nil
    ) -> PlainpostCoreRequestHandler? {
        guard let core else { return nil }
        return { data, submit in
            let response = submit ? try JSONEncoder().encode(try await core.submitRaw(data)) : try core.callRaw(data)
            answered?(data)
            return response
        }
    }

    /// The Node attachments directory beside the store, created owner-only; nil (every fetch refused) when it can't be.
    static func nodeAttachmentsDirectory(databaseURL: URL) -> URL? {
        let directory = PlainpostCoreRequestPolicy.nodeAttachmentsDirectory(besideDatabase: databaseURL)
        do {
            try FileManager.default.createDirectory(
                at: directory, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
            return directory
        } catch {
            return nil
        }
    }

    /// The service's writer core, with IDLE on, or why it didn't open. DEBUG, against the mail fixture
    /// (`PLAINPOST_SERVICE_MAIL_FIXTURE=1`), with test anchors and the Debug hooks it trusts the
    /// fixture's certificates through.
    static func startWriterCore(databaseURL: URL, resetStore: Bool = false) -> Result<PlainpostCore, any Error> {
        let directory = PlainpostCoreRuntime.dataDirectory(besideDatabase: databaseURL)
        #if DEBUG
        if ProcessInfo.processInfo.environment["PLAINPOST_SERVICE_MAIL_FIXTURE"] == "1" {
            return PlainpostCoreRuntime.startReportingFailure(
                dataDirectory: directory, role: .writer, allowTestAnchors: true, debugHooks: true, syncIdle: true,
                resetStore: resetStore
            )
        }
        #endif
        // The writer keeps the account bootstrap manifest current from the app's Central (#87), read from the
        // containing Plainpost.app's Info.plist.
        return PlainpostCoreRuntime.startReportingFailure(
            dataDirectory: directory, role: .writer, syncIdle: true, resetStore: resetStore,
            centralOrigin: CentralServerConfigurationResolver.coreOrigin())
    }

    /// Reset Mail Storage for the app (R4-F4; `resetMailStorage` over XPC): from "Mail can't start" (its core didn't
    /// open, or the storage update is blocked; the app then restarts the service, whose next start runs the mail on
    /// the new storage), or from the damaged-storage prompt while the mail runs (STO-5: the core stops its sync,
    /// swaps the file and restarts it; the app's mail follows the core's `StoreReset`). `MailStorageReset`, as on
    /// the iPhone: the core open at start resets its storage (one that didn't open opens with a new file), the app
    /// DB's storage update runs into it on a store of its own (the startup report records it, as at a start; a
    /// split store has nothing to run), and the held drafts and outbox come back.
    static func mailStorageResetHandler(
        databaseURL: URL, openedCore: PlainpostCore?
    ) -> PlainpostMailStorageResetHandler {
        { @Sendable force in
            try await Task.detached {
                let current = openedCore ?? PlainpostCoreRuntime.current.flatMap { $0.configuration.role == .writer ? $0 : nil }
                // `force`: Reset anyway, after the core answered calendar writes still under way (decision 6).
                _ = try await MailStorageReset.run(
                    core: current, force: force,
                    openWithReset: { try startWriterCore(databaseURL: databaseURL, resetStore: true).get() },
                    finishStorageUpdate: {
                        let store = try SQLiteMailStore(path: databaseURL.path)
                        try store.migrate(splitsStore: true)
                        try store.recordWriterCoreStart(fault: nil)
                        if case .blocked(let block) = store.storeSplitOutcome { throw block }
                    })
            }.value
        }
    }

    /// The core's open failure as the app shows it ("Mail can't start", shared words for a store it can't use).
    static func coreOpenFault(_ error: any Error) -> String {
        MailCantStartFault.text(
            error.localizedDescription,
            storeUnusable: (error as? PlainpostCore.CoreError) == .openFailed(PlainpostCore.openStoreUnusable)
        )
    }

    /// Whether the service's mail may run on its core (R4 B1): the core opened, and the store split
    /// ran (now or at an earlier start). A blocked split leaves the app DB's own mail tables in place
    /// beside a core that would otherwise start writing its copy of them, so nothing starts.
    static func mailRunsOnCore(_ outcome: StoreSplitOutcome) -> Bool {
        switch outcome {
        case .split, .alreadySplit: true
        case .notAttempted, .blocked: false
        }
    }

    /// The service's reads of the moved tables (phase 5 plan, decision 5; P5-r0b): its writer core, once its mail
    /// runs on it. Without one (the core didn't open, or the split is blocked: `core` nil) none is installed, so
    /// such a read throws `noCoreReader` rather than answer from a core file the mail doesn't run on.
    static func installCoreReader(_ core: PlainpostCore?) {
        guard let core else { return }
        CoreMailStoreReader.install(on: core)
    }

    /// After the service's store split ran (`core` non-nil: its mail runs on it, and `installCoreReader` made it the
    /// store's reader), asks the writer core to repair the search documents ImportPending copied (decision 9; the
    /// iPhone's split path does the same). It runs in the core's background; nothing waits for it.
    @discardableResult
    static func repairSearchAfterSplit(
        _ store: SQLiteMailStore, core: PlainpostCore?
    ) -> Task<SearchRepairOutcome?, Never>? {
        guard core != nil else { return nil }
        return store.submitSearchRepairAfterSplit()
    }

    /// Node mail mode's writer for the service: `CoreNodeHostMailWriter` over the writer core, or, when
    /// the core didn't open or the split is blocked (`core` nil), `RefusingNodeHostMailWriter`, so
    /// every Node write refuses before anything is written (R4-F4). Never the store itself: its
    /// Swift writer is DEBUG-only test configuration.
    static func nodeMailWriter(core: PlainpostCore?, store: SQLiteMailStore) -> any NodeHostMailWriting {
        guard let core else { return RefusingNodeHostMailWriter() }
        return CoreNodeHostMailWriter(core: core, appStore: store)
    }

    static func production(
        databaseURL: URL,
        fileManager: FileManager = .default
    ) throws -> PlainpostServiceComposition {
        try fileManager.createDirectory(
            at: databaseURL.deletingLastPathComponent(),
            withIntermediateDirectories: true
        )
        // The service's Go mail core, the writer (Spec A), opened before the app DB (P4-f0): it
        // creates `Core/core-mail.sqlite`, which every connection of the app DB attaches (the moved
        // tables live there once v109 ran). Every rule the service evaluates goes through its
        // evaluator, and every SMTP, Graph and OAuth call through its provider transport, both
        // installed here. A core that doesn't open never stops the service (its vault and Sync Node
        // keep running), but its mail doesn't run: rules pause (no rule applies, nothing is
        // silenced), every send, sync and mail action refuses before any I/O, the store isn't split,
        // and the app shows "Mail can't start" with the core's fault (from the startup report
        // written below). The app's Try Again restarts the service, which opens the core again.
        // With IDLE on (`Config.syncIdle`): the core watches every registered account's INBOX (P4-f2).
        // A split app DB whose core file is gone is a store reset, not a quiet empty core (R4 M3).
        try? SQLiteMailStore.markCoreStoreLostIfMissing(databaseURL: databaseURL)
        let coreStart = startWriterCore(databaseURL: databaseURL)
        let openedCore = try? coreStart.get()
        let store = try SQLiteMailStore(path: databaseURL.path)
        // The service is the Mac's writer: its migrate splits the store (ImportPending + v109) and
        // records what it found for the app (`mailStoreStartupReport()`).
        try store.migrate(splitsStore: openedCore != nil)
        if case .failure(let error) = coreStart {
            try? store.recordWriterCoreStart(fault: coreOpenFault(error))
        } else {
            try? store.recordWriterCoreStart(fault: nil)
        }
        // A blocked split stops the mail here as a core that didn't open does (R4 B1): no engine, no
        // account registered with the core, no core writer, no Node writes, no app writes through the
        // core channel. The app shows "Finishing the mail storage update"; its Try Again restarts the
        // service, which tries the split again.
        let core = mailRunsOnCore(store.storeSplitOutcome) ? openedCore : nil
        // What Reset Mail Storage held aside comes over once the split ran, before anything reads the store: a
        // service that ended between a reset and its carry-over (R4-F4).
        if let core { MailStorageReset.carryOverHeld(core: core) }
        // Every read of a moved table goes to the same core from here on (phase 5 plan, decision 5; P5-r0b).
        Self.installCoreReader(core)
        // A split that just brought Swift-projected search documents into the core's file: its repair pass
        // (phase 5 plan, decision 9; P5-S2a).
        Self.repairSearchAfterSplit(store, core: core)
        let providerTransport: any ProviderTransport = core ?? UnavailableProviderTransport()
        // The Mac's mail on the core (P4-f2): made after the split, it installs the core's
        // `CoreMailStoreWriter`, so every shared write of a moved table goes to the core from here
        // on. The core writes search text with the mail.
        let coreMail = core.map { ServiceCoreMail.engine(core: $0, bundle: .main) }
        // Accounts added before `account_mail_sources` existed have no source row, and every Direct mail action on
        // them was refused: the writer stores their Direct source now, before the app's first action reaches it.
        if coreMail != nil { store.adoptImplicitDirectSourcesLoggingFailure() }
        // Its events reach the app, which follows the change log through its reader core.
        if let coreMail { ServiceCoreEventForwarding.install(on: coreMail) }
        // This Mac's Send Later and follow-up alerts are the service's (#95): right with the app quit.
        let deviceJobAlerts = coreMail.flatMap { ServiceDeviceJobAlerts.production(engine: $0, store: store) }
        // Node mail mode's moved-table writes (the mirror, the intent journal, queued changes, Node
        // sends, account sources) go to the same core (decision 6, P4-f3), as on the iPhone. Without
        // one every Node write refuses (R4-F4): never the store's DEBUG-only Swift writer.
        let nodeMailWriter = Self.nodeMailWriter(core: core, store: store)

        let provider = MacVaultKeyProvider()
        let assembly = SQLiteCredentialVaultAssembly(
            store: store,
            provider: provider
        )
        // The writer core's SecretStore host port answers from this vault (spec A4, P4-b).
        PlainpostCoreRuntime.installCredentialVault(assembly.vault)
        let mailCredentials = Self.makeMailCredentials(
            store: store, vault: assembly.vault, bundle: .main, transport: providerTransport)
        let operations = PlainpostServiceOperations(
            applicationSupportURL: databaseURL.deletingLastPathComponent(),
            store: store,
            assembly: assembly,
            googleOAuthTokens: mailCredentials.googleOAuthTokens,
            microsoftOAuth: mailCredentials.microsoftOAuth,
            coreMail: coreMail,
            nodeMailWriter: nodeMailWriter
        )
        let lifecycle = PlainpostServiceLifecycleCoordinator(
            vaultSession: assembly.session,
            prepareForegroundUnlock: {
                try await assembly.prepareForegroundUnlock()
            },
            archiveCredentialsAfterKeyLoss: {
                try await assembly.archiveRecordsAfterKeyLoss()
            },
            beginVaultLockdown: {
                await operations.beginVaultLockdown()
            },
            confirmVaultLocked: {
                await operations.confirmVaultLocked()
            },
            recoverAfterUnlock: {
                try await assembly.recoverPendingAccountDeletions()
            },
            reopenRuntimeConstruction: {
                await operations.reopenRuntimeConstruction()
            }
        )
        // The core's Node client (P6-h2): only with a core the mail runs on.
        var nodeClient: ServiceNodeClient?
        var nodeAccounts: ServiceNodeAccounts?
        var nodeTrust: NodeAccountTrustActions?
        if let core, let nodeAccount = Self.makeNodeAccountRuntime() {
            let client = ServiceNodeClient(
                core: core, runtime: nodeAccount.runtime, credentials: nodeAccount.credentials,
                endpointStore: nodeAccount.endpointStore, store: store,
                mirrorCommitted: Self.afterNodeMirroring(operations: operations))
            let accounts = ServiceNodeAccounts(
                store: store, vault: assembly.vault, nodeClient: client, attachCore: CoreNodeAccountAttach.core(core),
                trustedNode: { [runtime = nodeAccount.runtime] in
                    switch runtime.readActiveMembership() {
                    case .none: NodeSessionTrustedNode.none
                    case .unreadable: nil
                    case .member(let membership): await runtime.trustedNode(membership)
                    }
                })
            Self.installNodeHostPorts(
                runtime: nodeAccount.runtime, credentials: nodeAccount.credentials, endpointStore: nodeAccount.endpointStore,
                moving: accounts.movingAccounts)
            coreMail?.observeEvents { event in client.observe(event) }
            nodeTrust = Self.makeNodeTrustActions(
                nodeClient: client, credentials: nodeAccount.credentials, endpointStore: nodeAccount.endpointStore)
            nodeClient = client
            nodeAccounts = accounts
        }
        let serviceNodeClient = nodeClient
        let coreRequestAnswered = deviceJobAlerts?.coreRequestAnswered
        let listener = PlainpostServiceListener(
            lifecycleCoordinator: lifecycle,
            performForegroundOperation: { operation in
                try await operations.perform(operation)
            },
            processBackgroundJobs: {
                try await operations.processBackgroundJobs()
            },
            syncDraftToServer: { draftID, mailbox in
                try await operations.syncDraftToServer(
                    draftID: draftID,
                    mailbox: mailbox
                )
            },
            nodeSession: Self.nodeSessionHandlers(nodeClient: nodeClient, accounts: nodeAccounts, trust: nodeTrust),
            // The app's writes into moved tables, as opaque core-api-v1 envelopes (P4-f2; the
            // listener admits only the app's write commands).
            performCoreRequest: Self.coreRequestHandler(core: core, answered: coreRequestAnswered),
            // The app's Node attachment downloads land only here (P6-h0).
            nodeAttachmentsDirectory: Self.nodeAttachmentsDirectory(databaseURL: databaseURL),
            // The app's Node traffic names this Mac's Node account, whatever the payload said (P6-h2).
            nodeAccountID: { serviceNodeClient?.currentNodeAccountID() },
            // The app's traffic for an account on another membership's Node names that membership (#76).
            liveNodeAccountIDs: { serviceNodeClient?.liveNodeAccountIDs() ?? [] },
            // The app offers it on "Mail can't start" (R4-F4), and when a core found the store damaged (STO-5):
            // then the running core resets in place.
            resetMailStorage: Self.mailStorageResetHandler(databaseURL: databaseURL, openedCore: openedCore)
        )
        return PlainpostServiceComposition(
            listener: listener, lifecycle: lifecycle, operations: operations, store: store,
            nodeClient: serviceNodeClient, deviceJobAlerts: deviceJobAlerts
        )
    }
}
