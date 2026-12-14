import Foundation
import PlainpostAccountRuntime
import PlainpostAccounts
import PlainpostCore
import PlainpostCoreNodeStore
import PlainpostDB
import PlainpostNodeMailMode
import PlainpostNodeTransport
import PlainpostProtocolTypes
import PlainpostSecrets
import PlainpostServiceIPC

/// The Mac's accounts on its Sync Node, run by the service (P6-h2: the core's switcher, phase 6 plan, decision 9).
///
/// The catalog pass, the pending switches and their recheck run in the writer core's switcher while the Node client
/// runs (`ServiceNodeClient`). What stays here is what the core can't do: a move gives the Node its own copy of a
/// Direct account with this Mac's sign-in (`NodeAccountMove.ensureNodeHasAccount`, over the core's lane as caller
/// `service`), then asks the core to switch it (`AttachNodeAccount`); Sign in again; and the app's account commands
/// over XPC (`PlainpostNodeAccountCommand`), answered from the core (`NodeSwitchDiagnosis`, `ReleaseNodeAccounts`,
/// the mirror's passes).
@MainActor
final class ServiceNodeAccounts {
    /// Raised by the Google step of a move without a code: the app signs in and moves again.
    private struct GoogleCodeNeeded: Error {
        let clientID: String
    }

    /// Raised by the Microsoft step of a move without a code: the app signs in and moves again.
    private struct MicrosoftCodeNeeded: Error {
        let clientID: String
        let scopes: [String]
    }

    private let store: SQLiteMailStore
    private let vault: any CredentialVault
    private let nodeClient: any ServiceNodeClientAccess
    private let attachCore: NodeAccountMove.CoreAttach
    /// Whether the verified trust names a Sync Node (`NodeSessionBroker.trustedNode`'s reading).
    private let trustedNode: @Sendable () async -> NodeSessionTrustedNode?
    /// The accounts a move or Sign in again is changing: the core's switcher leaves them alone meanwhile
    /// (`NodeSwitchMoving`, through `CoreNodeSwitchHost`).
    nonisolated let movingAccounts = MovingAccounts()

    nonisolated init(
        store: SQLiteMailStore,
        vault: any CredentialVault,
        nodeClient: any ServiceNodeClientAccess,
        attachCore: NodeAccountMove.CoreAttach,
        trustedNode: @escaping @Sendable () async -> NodeSessionTrustedNode?
    ) {
        self.store = store
        self.vault = vault
        self.nodeClient = nodeClient
        self.attachCore = attachCore
        self.trustedNode = trustedNode
    }

    func perform(_ command: PlainpostNodeAccountCommand) async throws -> PlainpostNodeAccountReply {
        try await perform(command, membership: nil)
    }

    /// `command`, a move going to `membership`'s Node (the one the person chose, #76; nil: the active one).
    private func perform(_ command: PlainpostNodeAccountCommand, membership: String?) async throws -> PlainpostNodeAccountReply {
        switch command {
        case let .forMembership(nodeAccountID, inner):
            if case .forMembership = inner { throw PlainpostServiceClientError.operationFailed }
            return try await perform(inner, membership: nodeAccountID)
        case let .move(rawID, google):
            return await reply(move: await move(AccountID(rawID), google: google, membership: membership))
        case let .moveWithAppPassword(rawID, appPassword):
            return await reply(move: await move(AccountID(rawID), google: nil, appPassword: appPassword.value, membership: membership))
        case let .moveWithMicrosoft(rawID, microsoft):
            return await reply(move: await move(AccountID(rawID), google: nil, microsoft: microsoft, membership: membership))
        case let .signInAgainWithMicrosoft(rawID, microsoft):
            return await reply(move: await signInAgain(AccountID(rawID), google: nil, microsoft: microsoft))
        case let .signInAgain(rawID, google):
            return await reply(move: await signInAgain(AccountID(rawID), google: google))
        case let .signInAgainWithAppPassword(rawID, appPassword):
            return await reply(move: await signInAgain(AccountID(rawID), google: nil, appPassword: appPassword.value))
        case .state:
            return await reply()
        case .checkNow:
            // The membership read again, every lane admitted again, and the mirror woken; the switcher's own pass
            // runs on its minute (15 s while a switch waits).
            await nodeClient.sessionChanged()
            _ = try? await nodeClient.facade?.wakeMirror(urgent: false)
            return await reply()
        case .releaseAll:
            // Every former Node's accounts (#76): the Nodes no live membership's client trusts.
            let result = try await nodeClient.submit(.releaseNodeAccounts(.init()))
            if case .releaseNodeAccountsResult(let released) = result, let failure = released.failed.first {
                throw PlainpostError.validationFailed(NodeAccountMoveMessages.message(forCode: failure.code, email: nil))
            }
            return await reply()
        case .wakeMirror:
            _ = try? await nodeClient.facade?.wakeMirror(urgent: true)
            return PlainpostNodeAccountReply(mirror: await mirrorStatus())
        case .mirrorStatus:
            return PlainpostNodeAccountReply(mirror: await mirrorStatus())
        }
    }

    /// The mirror's passes and each Node account's state, as the iPhone's bridge answers them: reachability from the
    /// running client's mirror (`NodeClientState.mirrorUnreachable`), the unlisted and the unavailable accounts from
    /// the switcher.
    func mirrorStatus() async -> PlainpostNodeMirrorStatus? {
        guard let facade = await nodeClient.facade else { return nil }
        let read: DeviceNodeMirrorPasses?? = try? await facade.mirrorPasses()
        guard let passes = read ?? nil else { return nil }
        let reachable = await facade.mirrorReportsUnreachable() != true
        let diagnosis = await diagnosis()
        let unlisted = Set((diagnosis?.unlisted ?? []).map { AccountID($0) })
        let unavailable = Set((diagnosis?.unavailable ?? []).map { AccountID($0) })
        let sources: [AccountMailSource] = (try? store.mailSources()) ?? []
        let states = DeviceNodeAccountStates.states(sources: sources, reachable: reachable, unlisted: unlisted, unavailable: unavailable)
        return PlainpostNodeMirrorStatus(passes: passes, states: states)
    }

    private func diagnosis() async -> CoreAPIV1.NodeSwitchDiagnosisResult? {
        guard case .nodeSwitchDiagnosisResult(let result)? = try? await nodeClient.submit(.nodeSwitchDiagnosis(.init())) else {
            return nil
        }
        return result
    }

    // MARK: Move

    /// A second move of an account already moving.
    nonisolated static var alreadyMovingMessage: String { "This account is already moving to \(PlainpostNodeWording.process.yourName)." }
    /// A second Sign in again of an account already changing.
    nonisolated static var alreadyChangingMessage: String { "\(PlainpostNodeWording.process.yourNameCapitalized) is already changing this account. Wait a minute, then try again." }
    /// The Node client isn't running (no Node-account membership, or it can't start).
    nonisolated static var noNodeMessage: String { "\(PlainpostNodeWording.process.yourNameCapitalized) isn't connected. Try again in a moment." }

    private func move(_ accountID: AccountID, google: PlainpostNodeAccountCommand.GoogleCode?, appPassword: String? = nil, microsoft: PlainpostNodeAccountCommand.MicrosoftCode? = nil, membership: String? = nil) async -> PlainpostNodeAccountReply.MoveOutcome {
        guard movingAccounts.insert(accountID) else {
            return .failed(message: Self.alreadyMovingMessage, code: nil)
        }
        defer { movingAccounts.remove(accountID) }
        guard let account = store.accounts.first(where: { $0.id == accountID }) else {
            return .failed(message: "This account is no longer on this Mac.", code: nil)
        }
        let email = account.email.rawValue
        var target: CoreNodeClient.Host?
        var notKept: NodeAccountMove.NotKeptHere?
        do {
            guard try store.mailSource(accountID: accountID).kind == .direct else { return .moved }
            // A move gives the account to the Node of the membership the person chose on the page (#76), else the
            // active one's.
            guard let host = await nodeClient.host(forMembership: membership) else { return .failed(message: Self.noNodeMessage, code: nil) }
            target = host
            let sender = CoreNodeHostSender(host: host)
            _ = try await NodeAccountMove.ensureNodeHasAccount(
                account, method: try store.accountAuthentication(accountID: accountID).method,
                mailboxes: try store.mailboxes(limit: 1_000, accountID: accountID),
                credentials: vault, client: NodeSyncClient(sender: sender), google: googleSignIn(google, nodeAccountID: host.nodeAccountID),
                appPassword: appPassword, microsoft: microsoftSignIn(microsoft), keepAppPassword: keepAppPassword(accountID)
            )
        } catch let failure as NodeAccountMove.NotKeptHere {
            // The Node has the account: the move goes on, and says what this Mac couldn't keep.
            notKept = failure
        } catch let needed as GoogleCodeNeeded {
            return .googleSignInRequired(clientID: needed.clientID)
        } catch let needed as MicrosoftCodeNeeded {
            return .microsoftSignInRequired(clientID: needed.clientID, scopes: needed.scopes)
        } catch NodeAccountMove.Failure.appPasswordRequired {
            return .appPasswordRequired
        } catch NodeAccountMove.Failure.unsupportedProvider {
            return .microsoftNotSetUp
        } catch CredentialVaultError.locked {
            return .failed(message: "Unlock Plainpost, then try again.", code: nil)
        } catch {
            NodeAccountSwitchDiagnosis.log(.give, error)
            return .failed(message: NodeAccountMoveMessages.message(for: error, email: email),
                           code: NodeAccountMoveMessages.reportCode(for: error))
        }
        guard let host = target else { return .failed(message: Self.noNodeMessage, code: nil) }
        // The core records the pending switch and switches now if the Node's copy is ready.
        switch await NodeAccountMove.attach(accountID, email: email, nodeAccountID: host.nodeAccountID, core: attachCore) {
        case .moved:
            return notKept.map { .notKeptHere(switchPending: false, message: $0.message, code: $0.code) } ?? .moved
        case .switchPending:
            return notKept.map { .notKeptHere(switchPending: true, message: $0.message, code: $0.code) } ?? .switchPending
        case let .failed(message, code): return .failed(message: message, code: code)
        }
    }

    // MARK: Sign in again

    /// A new Gmail app password (or Microsoft sign-in) for an account the Node serves but can't
    /// sign in to (`NodeAccountMove.signNodeInAgain`). The account is already the Node's, so
    /// nothing switches; the next catalog read finds it syncing. An app password the Node took
    /// is kept as the account's sign-in on this Mac.
    private func signInAgain(
        _ accountID: AccountID, google: PlainpostNodeAccountCommand.GoogleCode?, appPassword: String? = nil,
        microsoft: PlainpostNodeAccountCommand.MicrosoftCode? = nil
    ) async -> PlainpostNodeAccountReply.MoveOutcome {
        guard movingAccounts.insert(accountID) else {
            return .failed(message: Self.alreadyChangingMessage, code: nil)
        }
        defer { movingAccounts.remove(accountID) }
        guard let account = store.accounts.first(where: { $0.id == accountID }) else {
            return .failed(message: "This account is no longer on this Mac.", code: nil)
        }
        do {
            // The Node that serves the account (#76), whichever membership's it is.
            let nodeID = try? store.mailSource(accountID: accountID).nodeID
            guard let host = await nodeClient.host(forNode: nodeID) else { return .failed(message: Self.noNodeMessage, code: nil) }
            let sender = CoreNodeHostSender(host: host)
            _ = try await NodeAccountMove.signNodeInAgain(
                account, mailboxes: try store.mailboxes(limit: 1_000, accountID: accountID),
                client: NodeSyncClient(sender: sender), google: googleSignIn(google, accountID: accountID.rawValue),
                appPassword: appPassword, microsoft: microsoftSignIn(microsoft), keepAppPassword: keepAppPassword(accountID))
        } catch let failure as NodeAccountMove.NotKeptHere {
            // The Node is signed in again; only this Mac's fallback is missing.
            return .notKeptHere(switchPending: false, message: failure.message, code: failure.code)
        } catch let needed as GoogleCodeNeeded {
            return .googleSignInRequired(clientID: needed.clientID)
        } catch let needed as MicrosoftCodeNeeded {
            return .microsoftSignInRequired(clientID: needed.clientID, scopes: needed.scopes)
        } catch NodeAccountMove.Failure.appPasswordRequired {
            return .appPasswordRequired
        } catch CredentialVaultError.locked {
            return .failed(message: "Unlock Plainpost, then try again.", code: nil)
        } catch {
            NodeAccountSwitchDiagnosis.log(.give, error)
            return .failed(message: NodeAccountMoveMessages.message(for: error, email: account.email.rawValue),
                           code: NodeAccountMoveMessages.reportCode(for: error))
        }
        return .moved
    }

    /// Keeps a Gmail app password the Node took as the account's sign-in on this Mac
    /// (`NodeAccountMove.keepAppPassword`), in the service's store and vault.
    private func keepAppPassword(_ accountID: AccountID) -> NodeAccountMove.KeepAppPassword {
        NodeAccountMove.keepAppPassword(accountID: accountID) { [store] in store }
    }

    /// The Node's Google client, and the app's one-time code once it has signed in; without
    /// one, the Google step asks the app for it (`GoogleCodeNeeded`). #76: the Node the code is for: the target
    /// membership's (`nodeAccountID`, a move) or the one serving `accountID` (Sign In Again).
    private func googleSignIn(
        _ google: PlainpostNodeAccountCommand.GoogleCode?, nodeAccountID: String? = nil, accountID: String? = nil
    ) -> NodeAccountMove.GoogleSignIn {
        NodeAccountMove.GoogleSignIn(
            // That Node's calendar capabilities, from the writer core (`CalendarCapabilities`).
            clientID: { [nodeClient] in
                try await CoreCalendarService.pairedNodeGoogleClientID(nodeAccountID: nodeAccountID, accountID: accountID) {
                    try await nodeClient.submit($0)
                }
            },
            authorize: { clientID, _ in
                guard let google else { throw GoogleCodeNeeded(clientID: clientID) }
                return GmailAuthorizationCode(code: google.code, verifier: google.verifier, redirectURI: google.redirectURI)
            }
        )
    }

    /// The app's one-time Microsoft code once it has signed in; without one, the Microsoft step
    /// asks the app for it (`MicrosoftCodeNeeded`).
    private func microsoftSignIn(_ microsoft: PlainpostNodeAccountCommand.MicrosoftCode?) -> NodeAccountMove.MicrosoftSignIn {
        NodeAccountMove.MicrosoftSignIn { clientID, _, scopes in
            guard let microsoft else { throw MicrosoftCodeNeeded(clientID: clientID, scopes: scopes) }
            return MicrosoftAuthorizationCode(code: microsoft.code, verifier: microsoft.verifier, redirectURI: microsoft.redirectURI)
        }
    }

    // MARK: Reply

    private func reply(move: PlainpostNodeAccountReply.MoveOutcome? = nil) async -> PlainpostNodeAccountReply {
        let pending = (await diagnosis()?.pending ?? []).map { entry in
            let state: PlainpostNodeAccountReply.PendingSwitch.State = switch entry.state {
            case .waiting: .waiting
            case .switching: .switching
            case .problem: .problem
            }
            guard state == .problem, let problem = entry.problem else {
                return PlainpostNodeAccountReply.PendingSwitch(accountID: entry.accountID, state: state)
            }
            let email = store.accounts.first { $0.id.rawValue == entry.accountID }?.email.rawValue
            return PlainpostNodeAccountReply.PendingSwitch(
                accountID: entry.accountID, state: .problem,
                message: NodeAccountMoveMessages.message(for: problem, email: email),
                code: problem.reportCode ? problem.code : nil)
        }
        var signedInHere: [String] = []
        for source in (try? store.mailSources()) ?? [] where source.kind == .nodeBacked {
            if await Self.hasProviderSignIn(source.accountID, store: store, vault: vault) {
                signedInHere.append(source.accountID.rawValue)
            }
        }
        let nodeConnected = await isNodeConnected()
        return PlainpostNodeAccountReply(move: move, pending: pending, signedInHere: signedInHere, nodeConnected: nodeConnected)
    }

    private var connectedAnswer: (value: Bool, at: ContinuousClock.Instant)?

    /// Whether the verified trust names a Sync Node, read at most every 30 seconds: the
    /// Settings pages ask on every refresh.
    private func isNodeConnected() async -> Bool {
        if let connectedAnswer, ContinuousClock.now - connectedAnswer.at < .seconds(30) { return connectedAnswer.value }
        let value = if case .node? = await trustedNode() { true } else { false }
        connectedAnswer = (value, ContinuousClock.now)
        return value
    }

    /// Whether this Mac holds the account's own provider sign-in. False while the vault is
    /// locked or unreadable (the Settings rows only; the core's release reads the vault's `SecretProbe`, which
    /// never guesses).
    nonisolated static func hasProviderSignIn(_ accountID: AccountID, store: SQLiteMailStore, vault: any CredentialVault) async -> Bool {
        (try? await MailProviderSignIn.wasSignedInHere(accountID: accountID, store: store, credentials: vault)) ?? false
    }
}

/// The accounts a move or Sign in again is changing, readable from any thread (`CoreNodeSwitchHost`'s `moving`).
final class MovingAccounts: @unchecked Sendable {
    private let lock = NSLock()
    private var accounts: Set<AccountID> = []

    /// False when the account is already moving.
    func insert(_ accountID: AccountID) -> Bool { lock.withLock { accounts.insert(accountID).inserted } }
    func remove(_ accountID: AccountID) { lock.withLock { _ = accounts.remove(accountID) } }
    var isEmpty: Bool { lock.withLock { accounts.isEmpty } }
}

/// What `ServiceNodeAccounts` needs of the service's Node client (`ServiceNodeClient`; a fake in tests).
protocol ServiceNodeClientAccess: Sendable {
    /// The running client's facade, nil while there is none.
    var facade: CoreNodeClientFacade? { get async }
    /// Submits to the writer core.
    func submit(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.Result
    /// The membership read again and every lane admitted again.
    func sessionChanged() async
    /// The host entry point of a live membership by its account ID (nil: the active one's), nil without it (#76).
    func host(forMembership nodeAccountID: String?) async -> CoreNodeClient.Host?
    /// The host entry point of the live membership whose Node is `nodeID` (nil, or none: the active one's).
    func host(forNode nodeID: String?) async -> CoreNodeClient.Host?
}

extension ServiceNodeClientAccess {
    /// The client's host entry point (caller `service`), nil without one.
    var host: CoreNodeClient.Host? { get async { await facade?.client.host } }

    /// The host entry point of the live membership whose account ID is `nodeAccountID` (nil: the active one's); nil
    /// without it. Here: only the active one.
    func host(forMembership nodeAccountID: String?) async -> CoreNodeClient.Host? {
        guard let host = await host else { return nil }
        return nodeAccountID == nil || nodeAccountID == host.nodeAccountID ? host : nil
    }

    /// The host entry point of the live membership whose Node is `nodeID` (nil: the active one's). Here: the active one.
    func host(forNode nodeID: String?) async -> CoreNodeClient.Host? { await host }
}

extension ServiceNodeClient: ServiceNodeClientAccess {
    func host(forMembership nodeAccountID: String?) async -> CoreNodeClient.Host? {
        guard let nodeAccountID else { return host }
        return isLiveMembership(nodeAccountID) ? membershipHost(nodeAccountID) : nil
    }

    func host(forNode nodeID: String?) async -> CoreNodeClient.Host? {
        guard let nodeID else { return host }
        return liveMembership(nodeID: nodeID).map { membershipHost($0) } ?? host
    }
}
