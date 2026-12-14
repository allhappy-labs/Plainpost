import Foundation
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostAccounts
import PlainpostCore
import PlainpostCoreBridge
import PlainpostDB
import PlainpostIOSRuntime
import PlainpostNodeTransport
import PlainpostNodeMailMode
import PlainpostSecrets
import PlainpostUI
import PlainpostCoreNodeStore
import PlainpostProtocolTypes

enum MobileMailRoute {
    case localSetup
    /// One runtime for every account on the device, Direct or mirrored from a Sync Node.
    case allDirect
    case nodeUnavailable(AccountID)
}

struct MobileLocalMailAccountChoice: Identifiable {
    let id: AccountID
    let title: String
    /// The account's address, the switcher's label while it's selected.
    var email: String?
    /// The account itself, for the Settings account rows.
    var account: Account?
    /// Its mail comes from a Sync Node.
    var viaSyncNode = false
}

enum MobileLocalAccountSwitchPolicy {
    static func isBlocked(hasUnsavedComposer: Bool, isSendPending: Bool) -> Bool {
        hasUnsavedComposer || isSendPending
    }
}

/// Resolves the selected provider account from the device's durable source
/// catalog. It makes no Central call.
@MainActor
final class MobileLocalMailLaunchModel {
    let databaseURL: URL
    private let credentials: any CredentialVault
    /// The device's Sync Node, run by the phone's writer core (P6-h1), when the phone can hold a Node session: the
    /// device-wide runtime mirrors every Sync Node account through it.
    var nodeClient: IOSCoreNodeClient?
    /// Whether a move (or Sign In Again) is giving the Node an account now: the core's switch passes wait meanwhile.
    var nodeSwitchMoving: @Sendable () async -> Bool = { false }
    /// The core client's handle and bridge, once attached to the writer core: one for the process.
    private var nodeMail: (handle: NodeClientHandle, bridge: any DeviceNodeMailBridging)?

    /// The iPhone's mail database.
    nonisolated static var defaultDatabaseURL: URL {
        IOSLocalDatabaseProtection.databaseURL(
            in: (FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first
                ?? FileManager.default.temporaryDirectory).appendingPathComponent("Plainpost", isDirectory: true)
        )
    }

    init(
        databaseURL: URL = MobileLocalMailLaunchModel.defaultDatabaseURL,
        credentials: any CredentialVault = IOSDeviceCredentialVault()
    ) {
        self.databaseURL = databaseURL
        self.credentials = credentials
    }

    func route(for accountID: AccountID?) throws -> MobileMailRoute {
        guard let accountID else { return .localSetup }
        try IOSLocalDatabaseProtection.prepare(url: databaseURL)
        let store = try SQLiteMailStore(path: databaseURL.path, readOnly: true)
        try IOSLocalDatabaseProtection.verify(url: databaseURL)
        guard store.accounts.contains(where: { $0.id == accountID }) else {
            throw PlainpostError.permissionDenied("Selected mail account is unavailable.")
        }
        let source = try store.mailSource(accountID: accountID)
        switch source.kind {
        case .direct:
            // Every account shares one device-wide runtime.
            try store.requireDirectMailSource(accountID: accountID)
            return .allDirect
        case .nodeBacked where nodeClient != nil:
            // The device mirrors its Sync Node accounts into the same runtime (the core's Node client). An
            // account in fallback (its Node was unreachable) is served there directly, and the core's
            // reachability supervisor moves it back once the Node answers: routing it anywhere else would
            // leave it unavailable with nothing left to move it back.
            return .allDirect
        case .nodeBacked:
            // No Node session on this phone (P6-h1: the one-account Node route is gone, decision 22).
            return .nodeUnavailable(accountID)
        }
    }

    /// The selected account (`MailAccountSelection`): `held`, the shell's choice this session, while
    /// its account is still on the device; else the saved one, else the first Direct account. An
    /// account removed in the session falls through to the remaining ones, or to setup (#103).
    func selectedAccountID(holding held: AccountID? = nil) throws -> AccountID? {
        guard let store = try existingReadOnlyStore() else { return nil }
        return MailAccountSelection.resolve(
            held: held,
            saved: UserDefaults.standard.string(forKey: "plainpost.ios.selected-provider-account").map { AccountID($0) },
            accounts: store.accounts.map(\.id),
            isDirect: { (try? store.requireDirectMailSource(accountID: $0)) != nil })
    }

    /// The device's account IDs; empty before its database exists.
    func accountIDs() throws -> [AccountID] {
        try existingReadOnlyStore()?.accounts.map(\.id) ?? []
    }

    /// The device's database read-only; nil before it exists.
    private func existingReadOnlyStore() throws -> SQLiteMailStore? {
        guard FileManager.default.fileExists(atPath: databaseURL.path) else { return nil }
        try IOSLocalDatabaseProtection.prepare(url: databaseURL)
        let store = try SQLiteMailStore(path: databaseURL.path, readOnly: true)
        try IOSLocalDatabaseProtection.verify(url: databaseURL)
        return store
    }

    func accountChoices() throws -> [MobileLocalMailAccountChoice] {
        guard FileManager.default.fileExists(atPath: databaseURL.path) else { return [] }
        try IOSLocalDatabaseProtection.prepare(url: databaseURL)
        let store = try SQLiteMailStore(path: databaseURL.path, readOnly: true)
        try IOSLocalDatabaseProtection.verify(url: databaseURL)
        return store.accounts.sorted { $0.id.rawValue < $1.id.rawValue }.compactMap { account in
            guard let source = try? store.mailSource(accountID: account.id) else { return nil }
            let sourceLabel: String
            switch source.kind {
            case .direct: sourceLabel = "Direct"
            case .nodeBacked: sourceLabel = NodeWording.current.productName
            }
            return MobileLocalMailAccountChoice(
                id: account.id,
                title: "\(account.displayName) (\(account.email.rawValue)) · \(sourceLabel)",
                email: account.email.rawValue,
                account: account,
                viaSyncNode: source.kind == .nodeBacked
            )
        }
    }

    func selectAccountID(_ accountID: AccountID) throws {
        guard try accountChoices().contains(where: { $0.id == accountID }) else {
            throw PlainpostError.permissionDenied("The selected mail account is unavailable.")
        }
        UserDefaults.standard.set(accountID.rawValue, forKey: "plainpost.ios.selected-provider-account")
    }

    /// The device-wide runtime: no selected account, every Direct account. It is the only runtime
    /// the iPhone builds with runtime dependencies (a Sync Node authority's runtime has none), so
    /// no iPhone runtime has both dependencies and a selected account (R4 m5).
    func makeLocalRuntime(readOnly: Bool = false) throws -> PlainpostAppRuntime {
        if let failure = Self.startWriterCore(databaseURL: databaseURL) { throw failure }
        try IOSLocalDatabaseProtection.prepare(url: databaseURL)
        let runtime = try PlainpostAppRuntime(
            configuration: PlainpostAppRuntimeConfiguration(
                databaseURL: databaseURL,
                runtimeDependencies: try directMailDependencies()
            ),
            accountAccess: readOnly ? .cachedReadOnly : .readWrite
        )
        try IOSLocalDatabaseProtection.prepare(url: databaseURL)
        try IOSLocalDatabaseProtection.verify(url: databaseURL)
        return runtime
    }

    /// Gives the Sync Node its own copy of the selected Direct account (a password account's
    /// saved password, a Gmail account's app password). The account stays Direct: it switches
    /// once the Node has caught up with it (a pending switch), so the move never waits on
    /// the Node's first sync.
    func giveSelectedDirectAccountToNode(
        nodeClient: IOSCoreNodeClient,
        google: NodeAccountMove.GoogleSignIn? = nil,
        appPassword: String? = nil,
        microsoft: NodeAccountMove.MicrosoftSignIn? = nil,
        nodeAccountID: String? = nil
    ) async throws {
        guard let accountID = try selectedAccountID() else { throw NodeSessionBrokerError.unavailable }
        try IOSLocalDatabaseProtection.prepare(url: databaseURL)
        let store = try SQLiteMailStore(path: databaseURL.path, readOnly: true)
        try IOSLocalDatabaseProtection.verify(url: databaseURL)
        guard let account = store.accounts.first(where: { $0.id == accountID }) else { throw NodeSessionBrokerError.unavailable }
        guard try store.mailSource(accountID: accountID).kind == .direct else { throw NodeSessionBrokerError.notAdmitted }
        // The Node of the membership the Sync Node page shows (#76), else the active one's.
        let client = try Self.admittedNodeClient(nodeClient, nodeAccountID: nodeAccountID)
        _ = try await NodeAccountMove.ensureNodeHasAccount(
            account, method: try store.accountAuthentication(accountID: accountID).method,
            mailboxes: try store.mailboxes(limit: 1_000, accountID: accountID),
            credentials: credentials, client: client, google: google, appPassword: appPassword, microsoft: microsoft,
            keepAppPassword: keepAppPassword(accountID)
        )
    }

    /// Keeps a Gmail app password the Node took as the account's own sign-in on this iPhone
    /// (`NodeAccountMove.keepAppPassword`), in a store opened for writing.
    private func keepAppPassword(_ accountID: AccountID) -> NodeAccountMove.KeepAppPassword {
        NodeAccountMove.keepAppPassword(accountID: accountID) { [databaseURL] in
            try IOSLocalDatabaseProtection.prepare(url: databaseURL)
            return try SQLiteMailStore(path: databaseURL.path)
        }
    }

    /// What each account needs to join Plainpost Sync, from its sign-in method and server.
    func accountKinds() throws -> [AccountID: PlainpostSyncAccountKind] {
        guard FileManager.default.fileExists(atPath: databaseURL.path) else { return [:] }
        try IOSLocalDatabaseProtection.prepare(url: databaseURL)
        let store = try SQLiteMailStore(path: databaseURL.path, readOnly: true)
        try IOSLocalDatabaseProtection.verify(url: databaseURL)
        var kinds: [AccountID: PlainpostSyncAccountKind] = [:]
        for account in store.accounts {
            let method = (try? store.accountAuthentication(accountID: account.id).method) ?? .password
            kinds[account.id] = .classify(imapHost: account.imapHost, method: method)
        }
        return kinds
    }

    /// Sign In Again: gives the Sync Node a new Gmail app password (or, for Outlook, a Microsoft
    /// sign-in) for the account with this address that it serves but can no longer sign in to
    /// (`NodeAccountMove.signNodeInAgain`). The account is already the Node's; a Gmail app
    /// password the Node took is kept as the account's sign-in on this iPhone.
    func signNodeAccountInAgain(
        email: String,
        nodeClient: IOSCoreNodeClient,
        google: NodeAccountMove.GoogleSignIn? = nil,
        appPassword: String? = nil,
        microsoft: NodeAccountMove.MicrosoftSignIn? = nil
    ) async throws {
        try IOSLocalDatabaseProtection.prepare(url: databaseURL)
        let store = try SQLiteMailStore(path: databaseURL.path, readOnly: true)
        try IOSLocalDatabaseProtection.verify(url: databaseURL)
        let address = email.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        let nodeBacked = Set(try store.mailSources().filter { $0.kind == .nodeBacked }.map(\.accountID))
        guard let account = store.accounts.first(where: {
            nodeBacked.contains($0.id) && $0.email.rawValue.lowercased() == address
        }) else { throw NodeAccountSwitch.Failure.accountNotOnNode(email: email) }
        // The Node that serves the account (#76), whichever membership's it is.
        let nodeID = try? store.mailSource(accountID: account.id).nodeID
        let membership = nodeID.flatMap { nodeClient.liveMembership(nodeID: $0) }
        _ = try await NodeAccountMove.signNodeInAgain(
            account, mailboxes: try store.mailboxes(limit: 1_000, accountID: account.id),
            client: try Self.admittedNodeClient(nodeClient, nodeAccountID: membership), google: google,
            appPassword: appPassword, microsoft: microsoft, keepAppPassword: keepAppPassword(account.id))
    }

    /// The Node's client for a move (caller `service` through the core's lane), once custody admits this phone: the
    /// broker's `currentAdmission() == .readWrite` check, answered by the session's local check.
    static func admittedNodeClient(_ nodeClient: IOSCoreNodeClient, nodeAccountID: String? = nil) throws -> NodeSyncClient {
        if let nodeAccountID {
            // A membership the page chose (#76): it must be live here; custody checks it on every request.
            guard nodeClient.isLiveMembership(nodeAccountID) else { throw NodeSessionBrokerError.noEnrolledNode }
            return NodeSyncClient(sender: try nodeClient.hostSender(nodeAccountID: nodeAccountID))
        }
        if let refusal = nodeClient.sessions.refusal() {
            throw refusal == "noSession" ? NodeSessionBrokerError.noEnrolledNode : NodeSessionBrokerError.notAdmitted
        }
        return NodeSyncClient(sender: try nodeClient.hostSender)
    }

    /// Why Use Sync Node couldn't switch an account to the Node.
    typealias NodeAttachFailure = NodeAccountSwitch.Failure

    /// The Node's copy of a local account: the one catalog account with its address.
    static func nodeAccount(for email: EmailAddress, in accounts: [NodeMailAccount]) throws -> NodeMailAccount {
        try NodeAccountSwitch.nodeAccount(for: email, in: accounts)
    }

    /// What the iPhone says above the mail when Use Sync Node fails.
    static func attachFailureMessage(_ error: Error, email: String? = nil) -> String {
        NodeAccountMoveMessages.message(for: error, email: email)
    }

    /// The code shown under a failed account's message.
    static func attachFailureCode(_ error: Error) -> String? {
        NodeAccountMoveMessages.reportCode(for: error)
    }

    /// The switch half of a move, once the Node has its copy (P6-sw, P6-h1): the core's switcher checks the
    /// admission, records the pending switch and switches it now when the Node's copy is ready.
    func attachToNode(_ accountID: AccountID, email: String?, nodeAccountID: String? = nil) async -> NodeAccountMove.AttachOutcome {
        guard let nodeClient else { return .failed(message: "\(NodeWording.current.productName) isn’t set up on this iPhone.", code: nil) }
        _ = try? nodeMailHandle()
        return await nodeClient.attach(accountID, email: email, nodeAccountID: nodeAccountID)
    }

    private func directMailDependencies() throws -> IOSLocalMailRuntimeDependencies {
        #if DEBUG
        let environment = ProcessInfo.processInfo.environment
        if environment["PLAINPOST_STANDALONE_MAIL_E2E"] == "1" {
            guard let imapText = environment["PLAINPOST_MAIL_FIXTURE_IMAP_PORT"],
                  UInt16(imapText) != nil,
                  let smtpText = environment["PLAINPOST_MAIL_FIXTURE_SMTP_PORT"],
                  let smtpPort = Int(smtpText),
                  let imapTextAnchor = environment["PLAINPOST_MAIL_FIXTURE_IMAP_ANCHOR"],
                  Data(base64Encoded: imapTextAnchor) != nil,
                  let smtpTextAnchor = environment["PLAINPOST_MAIL_FIXTURE_SMTP_ANCHOR"],
                  let smtpAnchor = Data(base64Encoded: smtpTextAnchor) else {
                throw PlainpostError.permissionDenied("Incomplete secure mail fixture configuration.")
            }
            return IOSLocalMailRuntimeDependencies(
                credentials: credentials,
                googleClient: GoogleOAuthPublicClient.resolve(from: .main),
                microsoftClient: MicrosoftOAuthPublicClient.resolve(from: .main),
                // Through the phone's core like every send; it trusts the fixture's anchor
                // because this DEBUG launch opened it with test anchors allowed.
                smtpClientFactory: { _, _ in
                    CoreSMTPClient(host: "127.0.0.1", port: smtpPort, transport: ProcessProviderTransport(),
                                   security: .implicitTLS, trustAnchorsDER: [smtpAnchor])
                },
                mailRuleEvaluator: Self.coreRuleEvaluator(databaseURL: databaseURL, credentials: credentials),
                coreMail: Self.coreMailEngine(databaseURL: databaseURL)
            )
        }
        #endif
        let nodeMail = try nodeMailHandle()
        return IOSLocalMailRuntimeDependencies(
            credentials: credentials, googleClient: GoogleOAuthPublicClient.resolve(from: .main),
            microsoftClient: MicrosoftOAuthPublicClient.resolve(from: .main),
            deviceNodeMail: nodeMail?.bridge,
            nodeAppSender: nodeMail?.handle.appSender,
            nodeClient: nodeMail?.handle,
            mailRuleEvaluator: Self.coreRuleEvaluator(databaseURL: databaseURL, credentials: credentials),
            coreMail: Self.coreMailEngine(databaseURL: databaseURL))
    }

    /// The phone's mail engine: its writer core (P4-f1). Every Direct account's sync, the mail
    /// actions, drafts and sends run there; its SecretStore port answers from the phone's vault
    /// (`coreRuleEvaluator` installs it). Nil when the core didn't open (then no runtime opens:
    /// "Mail can't start"), and in app-hosted tests, whose runtimes keep the Swift paths they test.
    ///
    /// DEBUG, the standalone mail fixture (`PLAINPOST_STANDALONE_MAIL_E2E`): the fixture's TLS
    /// servers on loopback ports, whose certificates the core is told to trust, and `.tls`
    /// endpoints. Read here, not passed in: the engine is one per process, and whichever caller
    /// makes it first (setup's runtime, the Node bridge, a background pass) fixes its endpoints.
    nonisolated static func coreMailEngine(databaseURL: URL) -> IOSCoreMailEngine? {
        #if DEBUG
        if NSClassFromString("XCTestCase") != nil { return nil }
        #endif
        guard case .success(let core) = startWriterCoreResult(databaseURL: databaseURL) else { return nil }
        #if DEBUG
        let fixtureAnchors = standaloneMailFixtureAnchors
        if !fixtureAnchors.isEmpty {
            for anchor in fixtureAnchors {
                do { try core.debugTrustCertificate(der: anchor) } catch {
                    assertionFailure("The core didn't trust the mail fixture's certificate: \(error)")
                }
            }
            // The fixture's TLS on loopback ports: setup names each server's security (CR-6).
            MailFixtureTransport.tlsOnLoopback = true
        }
        #endif
        return IOSCoreMailEngine.shared(core: core)
    }

    #if DEBUG
    /// The standalone mail fixture's certificates (IMAP's, SMTP's), when this launch talks to it.
    nonisolated private static var standaloneMailFixtureAnchors: [Data] {
        let environment = ProcessInfo.processInfo.environment
        guard environment["PLAINPOST_STANDALONE_MAIL_E2E"] == "1" else { return [] }
        return ["PLAINPOST_MAIL_FIXTURE_IMAP_ANCHOR", "PLAINPOST_MAIL_FIXTURE_SMTP_ANCHOR"]
            .compactMap { environment[$0].flatMap { Data(base64Encoded: $0) } }
    }
    #endif

    /// The iPhone's Go mail core (Spec A), the writer, in `Core/` beside the app database. Opening
    /// it installs its rule evaluator, which the runtime dependencies inject into every runtime
    /// and rule processor. Opened once per process. A core that doesn't open is "Mail can't start"
    /// (`startWriterCore`): no runtime is built, so nothing evaluates rules meanwhile.
    ///
    /// The same core is the phone's provider transport (SMTP, Graph, OAuth), installed by the
    /// start. A DEBUG launch with the standalone mail fixture (`PLAINPOST_STANDALONE_MAIL_E2E`)
    /// opens it with test anchors allowed, so its sends can trust the local fixture's certificate.
    ///
    /// The core's SecretStore host port answers from `credentials`, the phone's vault (spec A4, P4-b).
    nonisolated static func coreRuleEvaluator(databaseURL: URL, credentials: any CredentialVault) -> (any MailRuleEvaluating)? {
        #if DEBUG
        // App-hosted tests build many launch models, each on its own temporary database. The
        // process still has one core: they share the one the host app (or an earlier test) opened.
        if NSClassFromString("XCTestCase") != nil {
            return PlainpostCoreMailRuleEvaluator(core: PlainpostCoreRuntime.current ?? PlainpostCoreRuntime.startForTesting())
        }
        #endif
        guard case .success(let core) = startWriterCoreResult(databaseURL: databaseURL) else { return nil }
        PlainpostCoreRuntime.installCredentialVault(credentials)
        return PlainpostCoreMailRuleEvaluator(core: core)
    }

    /// Opens the phone's writer core, in `Core/` beside the app database, before any store opens
    /// (P4-f0): it creates `core-mail.sqlite`, which every connection of the app DB attaches (the
    /// moved tables live there once v109 ran). Then it finishes the storage update (the store split,
    /// `finishStorageUpdate`). The app calls it at launch, at Try Again, and before each runtime, the
    /// Node bridge and a background pass (a no-op once both are done). Nil when mail may start;
    /// otherwise the blocking screen ("Mail can't start", decision 13, or "Finishing the mail storage
    /// update", R4 B1), and no runtime, engine or Node bridge is built, so nothing registers with the
    /// core, syncs, sends or is written.
    nonisolated static func startWriterCore(databaseURL: URL) -> MailCantStartNotice? {
        #if DEBUG
        // App-hosted tests share the process's test core; their stores attach a core file of
        // their own (`SQLiteMailStore.CoreStoreAttachment.automatic`), read through a reader core
        // on it (P5-r0b).
        if NSClassFromString("XCTestCase") != nil {
            _ = PlainpostCoreRuntime.current ?? PlainpostCoreRuntime.startForTesting()
            IOSCoreMailEngine.installTestReaders()
            return nil
        }
        #endif
        // A split app DB whose core file is gone is a store reset, not a quiet empty core (R4 M3).
        try? SQLiteMailStore.markCoreStoreLostIfMissing(databaseURL: databaseURL)
        // "Mail can't start" as the Mac app shows for its reader core (`MailCoreLaunch`, shared).
        if let notice = MailCoreLaunch(open: {
            guard case .failure(let error) = startWriterCoreResult(databaseURL: databaseURL) else { return nil }
            return MailCoreOpenFailure(
                description: error.localizedDescription,
                storeUnusable: (error as? PlainpostCore.CoreError) == .openFailed(PlainpostCore.openStoreUnusable)
            )
        }).notice() {
            return notice
        }
        return finishStorageUpdate(databaseURL: databaseURL)
    }

    nonisolated private static let storageUpdateLock = NSLock()
    nonisolated(unsafe) private static var storageUpdateFinished = false

    /// The phone is its database's writer: the store split (ImportPending + v109) runs here, once per
    /// process, before anything can start the core's mail (R4 B1). A split that is blocked stays
    /// blocked until it runs, whatever asks next; one that ran never runs again. An error that isn't
    /// the store's (`MailCantStartNotice.from`) is left to the runtime that opens the store next, as
    /// before.
    ///
    /// `carryingOverHeld`: false on Reset Mail Storage's own run, which brings the held content over itself right
    /// after (awaited, `MailStorageReset.run`), rather than waiting for it here, on its task.
    nonisolated static func finishStorageUpdate(databaseURL: URL, carryingOverHeld: Bool = true) -> MailCantStartNotice? {
        storageUpdateLock.withLock {
            if storageUpdateFinished { return nil }
            do {
                try IOSLocalDatabaseProtection.prepare(url: databaseURL)
                let store = try SQLiteMailStore(path: databaseURL.path)
                try store.migrate(splitsStore: true)
                try MailStoreStartupGate.check(store, writerIsThisProcess: true)
                // The split brought Swift-projected search documents into the core's file: the writer core (this
                // store's reader since it opened) repairs them in its background (phase 5 plan, decision 9; P5-S2a).
                store.submitSearchRepairAfterSplit()
                // Accounts added before `account_mail_sources` existed have no source row, so every Direct action on
                // them was refused: their Direct source is stored now, through the writer core that just opened,
                // before any runtime reads the device's mail scope (the engine installs the writer only later).
                if let core = PlainpostCoreRuntime.current, core.configuration.role == .writer {
                    store.adoptImplicitDirectSourcesLoggingFailure(transport: { try core.callRaw($0) })
                }
                try IOSLocalDatabaseProtection.prepare(url: databaseURL)
                // What Reset Mail Storage held aside comes over now that the split ran (R4-F4): at the next start
                // when the app ended between a reset and its carry-over (a reset's own run carries it over itself).
                if carryingOverHeld { IOSMailStorageReset.carryOverHeld() }
                storageUpdateFinished = true
                return nil
            } catch {
                return MailCantStartNotice.from(error)
            }
        }
    }

    private nonisolated static func startWriterCoreResult(
        databaseURL: URL, resetStore: Bool = false
    ) -> Result<PlainpostCore, any Error> {
        #if DEBUG
        let environment = ProcessInfo.processInfo.environment
        let allowTestAnchors = environment["PLAINPOST_STANDALONE_MAIL_E2E"] == "1"
        // The UI fixtures' Sync Node is served in the app through the core's lane (`DebugRouteNodeToHost`, P6-h1).
        let debugHooks = allowTestAnchors || environment["PLAINPOST_PERF_NODE"] != nil
            || environment["PLAINPOST_MULTI_ACCOUNT_UI_ACCEPTANCE"] == "1"
            // The realistic fixture's windowed account (`PLAINPOST_UI_TEST_OLDER_MAIL`) is seeded with DebugSeedMailbox.
            || environment["PLAINPOST_UI_TEST_OLDER_MAIL"] != nil
        #else
        let allowTestAnchors = false
        let debugHooks = false
        #endif
        let result = PlainpostCoreRuntime.startReportingFailure(
            dataDirectory: PlainpostCoreRuntime.dataDirectory(besideDatabase: databaseURL), role: .writer,
            allowTestAnchors: allowTestAnchors,
            // The phone's background refresh runs hours apart: an arrival alerts for a day
            // (`MobileBackgroundMailRefresh.alertWindow`, SQLiteMailStore.newMailNotificationWindow).
            newMailWindow: .seconds(24 * 60 * 60),
            debugHooks: debugHooks,
            resetStore: resetStore,
            // The writer keeps the account bootstrap manifest current from the app's Central (#87). The UI fixtures
            // (test anchors or Debug hooks) stay off the network.
            centralOrigin: allowTestAnchors || debugHooks ? nil : CentralServerConfigurationResolver.coreOrigin()
        )
        #if DEBUG
        // The fixture Node's host goes to the app's fixture from the core's first moment: a kept store (the
        // open-speed fixture's) has the Node's accounts, whose calendar and client reach for the Node before the
        // client is first started, and a real dial to the made-up host backs the Node's lane off.
        if debugHooks, !allowTestAnchors, case .success(let core) = result {
            do { try IOSCoreNodeClient.debugRouteFixtureNode(on: core, endpoint: DebugTwoAccountNodeSender.endpoint) } catch {
                assertionFailure("The fixture Node's route couldn't be set: \(error)")
            }
        }
        #endif
        // Every store reads the moved tables through this core from the first read on (P5-r0b).
        if case .success(let core) = result { IOSCoreMailEngine.installReader(on: core) }
        return result
    }

    /// Reset Mail Storage on the phone (R4-F4), from "Mail can't start" or a storage update Try Again can't
    /// finish: the writer core starts its storage over (or opens with a new one when it didn't open), the store
    /// split runs into it, and the held drafts and outbox come back (`MailStorageReset`). Throws the blocking
    /// notice when the split is still blocked, or why the core didn't reset; nothing else changes then.
    nonisolated static func resetMailStorage(databaseURL: URL, force: Bool = false) async throws {
        try await IOSMailStorageReset.run(
            force: force,
            openWithReset: { try startWriterCoreResult(databaseURL: databaseURL, resetStore: true).get() },
            finishStorageUpdate: {
                if let notice = finishStorageUpdate(databaseURL: databaseURL, carryingOverHeld: false) { throw notice }
            })
    }

    /// The reset as the blocking screen runs it, off the main actor.
    static func storageResetAction(databaseURL: URL) -> MailStorageResetAction {
        // `force`: "Reset anyway" after the core answered calendar writes still under way (decision 6).
        MailStorageResetAction(heldLocation: MailStorageResetAction.heldLocation(besideDatabase: databaseURL)) { force in
            try await Task.detached { try await resetMailStorage(databaseURL: databaseURL, force: force) }.value
        }
    }

    /// Whether the app starts the Sync Node client itself (`addSyncNodeAccounts`) rather than leaving it to the
    /// runtime's foreground start (`startDeviceNodeMail`, once the shell is up). At launch the device-wide runtime's
    /// route leaves it to that start: starting it here would run the client's first mirror pass (five Node requests
    /// and the delta) alongside the cached list's first rows (G3, 2026-11-13). Every other route has no runtime to
    /// start it (setup: the Node's accounts are all there is to open; a failed route: they may be the cure), and a
    /// later attempt (a Node joined or changed) starts it at once.
    static func startsNodeClientBeforeForeground(attempt: Int, route: Result<MobileMailRoute, Error>) -> Bool {
        guard attempt == 0, case .success(.allDirect) = route else { return true }
        return false
    }

    /// Starts the device's Sync Node client before any mail runtime runs: its switcher adds the Node's accounts to
    /// the device's catalog (each one posts an `.accounts` change), so a device whose only accounts are on its Sync
    /// Node has something to open. Without a Node session it does nothing and returns false.
    func addSyncNodeAccounts() async -> Bool {
        guard let nodeMail = try? nodeMailHandle() else { return false }
        await nodeMail.bridge.start()
        return true
    }

    /// One Node client for the process (P6-h1): runtimes come and go, the core's client doesn't. Attaching it
    /// installs the host ports on the writer core (custody, the app-DB facts, the switch's accounts) before anything
    /// starts it. Nil without a Node session or a writer core (app-hosted tests).
    func nodeMailHandle() throws -> (handle: NodeClientHandle, bridge: any DeviceNodeMailBridging)? {
        if let nodeMail { return nodeMail }
        guard let nodeClient else { return nil }
        if let failure = Self.startWriterCore(databaseURL: databaseURL) { throw failure }
        guard let engine = Self.coreMailEngine(databaseURL: databaseURL) else { return nil }
        let store = try SQLiteMailStore(path: databaseURL.path)
        // The split ran (or blocked everything) in `startWriterCore`: this store never splits (R4 B1).
        try store.migrate(splitsStore: false)
        nodeClient.attach(engine: engine, store: store, moving: nodeSwitchMoving)
        let handle = nodeClient.handle
        let bridge = NodeClientBridgeFactory.bridge(core: handle, store: store) {
            CoreNodeClientBridge(facade: handle.facade, store: store)
        }
        nodeMail = (handle, bridge)
        #if DEBUG
        DebugNodeScheduling.deviceNodeMail = bridge
        #endif
        return nodeMail
    }
}
