import Foundation
import os
import PlainpostAccounts
import PlainpostCore
import PlainpostCoreBridge
import PlainpostDB
import PlainpostProtocolTypes

/// A device's mail on its writer core (phase 4 plan, P4-f1 and P4-f2; spec A5): the one
/// implementation the iPhone app (`IOSCoreMailEngine`, in process) and the Mac service
/// (`ServiceCoreMailEngine`) both run.
///
/// - **Accounts.** The core's own (core-account-registry CR-6): a writer loads its registry from its store at open
///   and refreshes OAuth accounts with the build's clients (`Config.oauthClients`); setup, Sign In Again and deletion
///   change it through `AddAccount`, `UpdateAccount` and `DeleteAccount` (`CoreMailStoreWriter`). The app DB has no
///   account table (CR-10): at `prepare` and on every `AccountsChanged` the engine runs `AccountJanitor`, which
///   removes the app-DB rows of accounts the registry no longer has, and it answers the writes waiting for that
///   event (`CoreAccountsChangedWaiters`). It never registers or removes an account itself.
/// - **Rules.** None to push: the core's sync reads its own (`core_mail_rules`, CR-9).
/// - **Events.** The process's one consumer of the core's events: `MailboxChanged` replays the
///   change log (`CoreChangeReplayer`: the Swift follow-ups, `MailStoreChangeSignal`, which on the
///   Mac reaches the app as a distributed notification, and the new-mail alerts from
///   `newMail`/`newMailSuppressed`), `StoreReset` reattaches the store and replays from 0,
///   `AccountsChanged` runs the janitor. A refused grant's `needsSignIn` is the core's to persist.
///
/// Every store attaching the core's file writes the moved tables through the core
/// (`CoreMailStoreWriter`, installed at init).
public final class CoreMailEngine: @unchecked Sendable {
    public let core: PlainpostCore
    /// The change log consumer this process acknowledges as (`core_change_acks`).
    public let consumer: String
    private let lock = NSLock()
    private var store: SQLiteMailStore?
    private var replayer: CoreChangeReplayer?
    private var eventLoop: Task<Void, Never>?
    private var eventObservers: [@Sendable (CoreAPIV1.CoreEvent) -> Void] = []
    static let logger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "core-mail")

    /// - Parameter consumer: the change-log consumer name (`ios-app`, `mac-service`).
    public init(core: PlainpostCore, consumer: String) {
        self.core = core
        self.consumer = consumer
        // Every store attaching this core's file writes the moved tables through it (P4-f1b).
        CoreMailStoreWriter.install(on: core)
        CoreAccountsChangedWaiters.attach(core)
    }

    deinit {
        // Only this core's writer: a newer engine's writer for the same file stays.
        CoreMailStoreWriter.uninstall(from: core)
        CoreAccountsChangedWaiters.detach(core)
        eventLoop?.cancel()
    }

    /// The core's read calls (`pp_core_call`).
    public var readTransport: @Sendable (Data) throws -> Data {
        let core = core
        return { try core.callRaw($0) }
    }

    /// Also hands every core event to `observer` (after the engine handled it): the Mac service
    /// forwards sync state to its status surface. Add before `prepare`.
    public func observeEvents(_ observer: @escaping @Sendable (CoreAPIV1.CoreEvent) -> Void) {
        lock.withLock { eventObservers.append(observer) }
    }

    // MARK: Engine

    /// Points the engine at a store: cleans up after removed accounts, starts the event loop and replays the
    /// log. Cheap to repeat.
    public func prepare(store: SQLiteMailStore) async {
        // Decision 14's data move (P6-u3), both apps: the app DB's definitions go into the core once, before the
        // Direct sync reads its rules from them. A failure is tried again at the store's next definitions use.
        do { try store.importDefinitionsIfNeeded() } catch {
            Self.logger.error("Importing the definitions failed: \(String(describing: error), privacy: .public)")
        }
        // v118 (#82, CR-10): the app DB's existing-mail runs and their waiting Node requests go to the core once, after
        // the definitions (which read the same old tables); then the app DB drops those tables.
        do { try store.importMailRuleRunsIfNeeded() } catch {
            Self.logger.error("Importing the mail rule runs failed: \(String(describing: type(of: error)), privacy: .public)")
        }
        // A label change's definition ops a crash or refusal left waiting go before the sync reads the rules.
        do { try store.replayPendingDefinitionOps() } catch {
            Self.logger.error("Writing waiting definition ops failed: \(String(describing: type(of: error)), privacy: .public)")
        }
        let replayer = attach(store)
        // The open's reconcile: orphans a missed `AccountsChanged` left go. No `.accounts` post (the Mac service's mail
        // monitor syncs every account on one); the janitor posts when it removed something.
        Task.detached(priority: .utility) { await Self.reconcileAccounts(store: store) }
        startEventLoop()
        do { try replayer.replay() } catch {
            Self.logger.error("Change log replay failed: \(String(describing: error), privacy: .public)")
        }
    }

    /// The registry changed (or may have: a prepare): the views read it again, and `AccountJanitor` removes what
    /// accounts the registry no longer has left in the app DB, in the background. A registry the core hasn't loaded
    /// changes nothing.
    public func accountsChanged(store: SQLiteMailStore) {
        MailStoreChangeSignal.post(scope: .accounts)
        Task.detached(priority: .utility) { await Self.reconcileAccounts(store: store) }
    }

    /// `accountsChanged`'s cleanup, awaited (tests).
    @discardableResult
    public static func reconcileAccounts(store: SQLiteMailStore) async -> AccountJanitor.Outcome {
        await AccountJanitor(store: store).run()
    }

    public func syncNow(accountID: AccountID, background: Bool) async throws {
        defer { catchUp() }
        try await Self.passStoppedIsCancellation { try await core.syncNow(accountID: accountID, background: background) }
    }

    public func historicalSync(accountID: AccountID, mailbox: String? = nil) async throws {
        defer { catchUp() }
        try await Self.passStoppedIsCancellation { try await core.historicalSync(accountID: accountID, mailbox: mailbox) }
    }

    public func runFor(deadline: Duration) async throws {
        defer { catchUp() }
        try await Self.passStoppedIsCancellation { try await core.runFor(deadline: deadline) }
    }

    /// A pass the core stopped for a checkpoint (the app left: `lifecycle(.suspending)`) or a
    /// close answers `closed`: that's the pass being cancelled, not a sync failure, so callers
    /// show no "Mail sync failed" for it.
    static func passStoppedIsCancellation(_ pass: () async throws -> Void) async throws {
        do { try await pass() } catch PlainpostCore.CoreError.failed(code: .closed, _) {
            throw CancellationError()
        }
    }

    /// Replays the change log now: a pass's callers see what it wrote without waiting for its
    /// events.
    public func catchUp() {
        do { try lock.withLock { replayer }?.replay() } catch {
            Self.logger.error("Change log replay failed: \(String(describing: error), privacy: .public)")
        }
    }

    /// Account setup's IMAP check (`VerifyIMAP` with the typed credential): INBOX's highest UID. The server's
    /// protection is the apps' rule from host and port (the DEBUG mail fixture's TLS on loopback ports with
    /// `MailFixtureTransport`).
    public func verifyIMAP(host: String, port: UInt16, username: String, authentication: MailAuthentication) async throws -> Int? {
        let auth: CoreAPIV1.SubmitAuth = switch authentication {
        case .password(let password): .plain(.init(username: username, password: password))
        case .xoauth2(let token): .xoauth2(.init(username: username, accessToken: token))
        }
        let endpoint = CoreAPIV1.ProviderEndpoint(host: host, port: Int(port), security: Self.setupIMAPSecurity(host: host, port: Int(port)))
        do {
            return try await core.verifyIMAP(.init(endpoint: endpoint, auth: auth, timeoutSeconds: 60)).baselineUID
        } catch let failure as ProviderFailure {
            throw Self.setupError(failure, authentication: authentication)
        }
    }

    /// The protection setup's inline IMAP check names (`VerifyIMAP` needs one; the registry calls work it out in
    /// the core): a loopback host is plaintext on this machine, 143 STARTTLS, else TLS.
    static func setupIMAPSecurity(host: String, port: Int) -> CoreAPIV1.SocketSecurity {
        #if DEBUG
        if MailFixtureTransport.tlsOnLoopback { return .ssl }
        #endif
        return MailTransportSecurityPolicy.isLoopback(host) ? .onThisMac : (port == 143 ? .startTLS : .ssl)
    }

    /// The core's IMAP check refusal as the errors setup's callers read (the ones the Swift IMAP
    /// client threw before P4-g): a refused token is `MailAuthenticationError.rejected` (Microsoft
    /// setup turns it into "Exchange refused IMAP sign-in"), a refused password
    /// `IMAPClientError.authenticationFailed`; the rest keep the core's failure.
    public static func setupError(_ failure: ProviderFailure, authentication: MailAuthentication) -> any Error {
        switch failure.kind {
        case .authFailed, .authDisabled:
            if case .xoauth2 = authentication { return MailAuthenticationError.rejected }
            return IMAPClientError.authenticationFailed
        case .mechanismUnavailable: return MailAuthenticationError.mechanismUnavailable
        case .invalidCredentialCharacters: return MailAuthenticationError.invalidCredentialCharacters
        case .tls: return IMAPClientError.tlsFailed
        case .timeout: return IMAPClientError.timedOut
        case .unavailable: return IMAPClientError.unreachableBeforeCommand
        default: return failure
        }
    }

    // MARK: Store, replay and events

    public var currentStore: SQLiteMailStore? { lock.withLock { store } }

    private func attach(_ newStore: SQLiteMailStore) -> CoreChangeReplayer {
        lock.lock()
        defer { lock.unlock() }
        if let store, store === newStore, let replayer { return replayer }
        store = newStore
        let replayer = CoreChangeReplayer(
            store: newStore, log: CoreChangeLogClient(core: core), consumer: consumer, trimsLog: true,
            onChanges: { [weak newStore] entries in
                guard let newStore else { return }
                Self.recordNewMail(entries, in: newStore)
            }
        )
        self.replayer = replayer
        return replayer
    }

    public static func recordNewMail(_ entries: [CoreChangeEntry], in store: SQLiteMailStore) {
        var alerting: [MessageID] = []
        var silenced: [MessageID] = []
        for entry in entries {
            switch entry.kind {
            case CoreChangeKind.newMail: alerting += entry.ids.map { MessageID($0) }
            case CoreChangeKind.newMailSuppressed: silenced += entry.ids.map { MessageID($0) }
            default: break
            }
        }
        guard !alerting.isEmpty || !silenced.isEmpty else { return }
        do {
            try store.recordCoreNewMail(newMail: alerting, suppressed: silenced)
        } catch {
            logger.error("Queuing new-mail alerts failed: \(String(describing: error), privacy: .public)")
        }
    }

    private func startEventLoop() {
        lock.lock()
        defer { lock.unlock() }
        guard eventLoop == nil else { return }
        let events = core.events
        eventLoop = Task.detached(priority: .utility) { [weak self] in
            for await envelope in events {
                guard let self else { return }
                self.handle(envelope.event)
            }
        }
    }

    func handle(_ event: CoreAPIV1.CoreEvent) {
        let (store, replayer, observers) = lock.withLock { (self.store, self.replayer, self.eventObservers) }
        switch event {
        case .mailboxChanged(let changed):
            if changed.seq > 0 {
                do { try replayer?.mailboxChanged(seq: Int64(changed.seq)) } catch {
                    Self.logger.error("Change log replay failed: \(String(describing: error), privacy: .public)")
                }
            } else {
                MailStoreChangeSignal.post(scope: .mailbox)
            }
        case .storeReset:
            do {
                try store?.coreStoreDidReset()
                try replayer?.storeReset()
                try replayer?.replay()
            } catch {
                Self.logger.error("Store reset handling failed: \(String(describing: error), privacy: .public)")
            }
        case .accountsChanged(let changed):
            // A refused grant's `needsSignIn` (`AccountState`) is persisted by the core; the registry read shows it.
            // The janitor needn't finish first: nothing reads an account's rows once the registry dropped it.
            if let store { accountsChanged(store: store) }
            CoreAccountsChangedWaiters.post(core: core, accountIDs: changed.accountIDs)
        case .accountState(let state) where state.state != .unavailable:
            // The core persisted the account's `needsSignIn` (or cleared it) without an `AccountsChanged`: the views
            // read the sign-in state from the registry again (Sign In Again appears; on the Mac through the
            // service's distributed change signal).
            MailStoreChangeSignal.post(scope: .accounts)
        case .syncState(let state) where state.phase == .failed:
            Self.logger.info("Sync of \(state.accountID, privacy: .public) failed: \(state.error ?? "", privacy: .public)")
        default:
            break
        }
        for observer in observers { observer(event) }
    }
}

/// The core's change log (`ChangesSince`, `TrimChanges`) on the process's writer core.
public struct CoreChangeLogClient: CoreChangeLog {
    let core: PlainpostCore

    public init(core: PlainpostCore) {
        self.core = core
    }

    public func changes(since seq: Int64, limit: Int) throws -> [CoreChangeEntry] {
        let result = try core.call(.changesSince(.init(
            seq: Int(max(0, seq)),
            limit: min(max(limit, CoreAPIV1.changesSinceLimitMinimum), CoreAPIV1.changesSinceLimitMaximum))))
        guard case .changesSinceResult(let answer) = result else {
            throw PlainpostCore.CoreError.undecodable("ChangesSince answered \(result)")
        }
        return answer.changes.map(CoreReadMapping.change)
    }

    public func trimChanges(below seq: Int64) throws {
        let result = try core.call(.trimChanges(.init(belowSeq: Int(max(0, seq)))))
        guard case .trimChangesResult = result else {
            throw PlainpostCore.CoreError.undecodable("TrimChanges answered \(result)")
        }
    }
}
