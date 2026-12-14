#if os(macOS)
import AppKit
import PlainpostAccountRuntime
import PlainpostAccounts
import PlainpostCore
import PlainpostDB
import PlainpostServiceIPC

/// The Mac's side of moving accounts to the Sync Node. The service moves and switches them
/// (it owns the Node session and the saved sign-ins); this keeps the Sync Node page's move
/// model in step with it and runs the Google sign-in a Gmail move needs in the browser.
@MainActor
final class MacSyncNodeAccounts {
    let model: SyncNodeAccountMoveModel
    /// Sign In Again for a Gmail or Outlook account the Node can't sign in to; the service gives
    /// the Node the app password or the code, as for a move.
    let signInAgain = SyncNodeSignInAgainModel { _, _ in .failed("\(NodeWording.current.productName) isn’t ready yet.") }
    private let serviceClient: any PlainpostServiceClientProtocol
    private let store: SQLiteMailStore
    private let googleSignIn: @MainActor (_ clientID: String, _ loginHint: String) async throws -> GmailAuthorizationCode
    private let microsoftSignIn: @MainActor (_ clientID: String, _ loginHint: String, _ scopes: [String]) async throws -> MicrosoftAuthorizationCode
    private var signedInHere: Set<AccountID> = []
    nonisolated(unsafe) private var distributedToken: NSObjectProtocol?
    /// Follows the service's pending switches (`NodePendingSwitchFollower`, as the iPhone): it read them only at
    /// launch and when the Sync Node page asked.
    nonisolated(unsafe) private var pendingSwitchFollow: Task<Void, Never>?

    init(
        serviceClient: any PlainpostServiceClientProtocol,
        store: SQLiteMailStore,
        googleSignIn: @escaping @MainActor (_ clientID: String, _ loginHint: String) async throws -> GmailAuthorizationCode = MacSyncNodeAccounts.browserGoogleSignIn,
        microsoftSignIn: @escaping @MainActor (_ clientID: String, _ loginHint: String, _ scopes: [String]) async throws -> MicrosoftAuthorizationCode = MacSyncNodeAccounts.browserMicrosoftSignIn
    ) {
        self.serviceClient = serviceClient
        self.store = store
        self.googleSignIn = googleSignIn
        self.microsoftSignIn = microsoftSignIn
        model = SyncNodeAccountMoveModel { _ in .failed("\(NodeWording.current.productName) isn’t ready yet.") }
        // Until the service answers, no account page offers a move.
        model.isAvailable = false
        model.move = { [weak self] accountID in
            await self?.move(accountID) ?? .failed("\(NodeWording.current.productName) isn’t ready yet.")
        }
        model.moveWithAppPassword = { [weak self] accountID, appPassword in
            await self?.moveWithAppPassword(accountID, appPassword) ?? .failed("\(NodeWording.current.productName) isn’t ready yet.")
        }
        model.checkPendingSwitches = { [weak self] in await self?.run(.checkNow) }
        signInAgain.signIn = { [weak self] email, appPassword in
            await self?.signNodeInAgain(email, appPassword: appPassword) ?? .failed("\(NodeWording.current.productName) isn’t ready yet.")
        }
        refreshDirectAccounts()
        // The service switches accounts and adds the Node's; its writes arrive as store
        // changes from another process.
        distributedToken = DistributedNotificationCenter.default().addObserver(
            forName: MailStoreChangeSignal.notificationName, object: nil, queue: .main
        ) { [weak self] _ in
            MainActor.assumeIsolated { self?.refreshDirectAccounts() }
        }
        let follower = NodePendingSwitchFollower()
        pendingSwitchFollow = Task { [weak self] in
            await follower.follow { [weak self] in
                guard let self else { return false }
                await self.run(.state)
                return self.model.hasWaitingSwitch
            }
        }
    }

    deinit {
        if let distributedToken { DistributedNotificationCenter.default().removeObserver(distributedToken) }
        pendingSwitchFollow?.cancel()
    }

    /// Whether the account's own provider sign-in is on this Mac, as of the service's last
    /// answer. Asks again first.
    func providerSignInIsHere(_ accountID: AccountID) async -> Bool {
        await run(.state)
        return signedInHere.contains(accountID)
    }

    private func move(_ accountID: AccountID) async -> SyncNodeAccountMoveModel.Outcome {
        let email = store.accounts.first { $0.id == accountID }?.email.rawValue
        do {
            // To the membership the Sync Node page shows (#76; nil: the active one).
            let target = model.targetMembershipID
            var reply = try await serviceClient.performNodeAccountCommand(.move(accountID: accountID.rawValue, google: nil).scoped(to: target))
            if case let .googleSignInRequired(clientID)? = reply.move {
                // Gmail: sign in to Google with the Node's own client; only the Node can
                // redeem the one-time code.
                let code: GmailAuthorizationCode
                do {
                    code = try await googleSignIn(clientID, email ?? "")
                } catch GmailOAuthAuthorizer.Error.denied {
                    return .failed(Self.googleRefusedMessage(email))
                } catch {
                    return .failed("The Google sign-in for \(email ?? "this account") was closed, so it stays on this \(ThisDevice.name). Try again when you’re ready.")
                }
                reply = try await serviceClient.performNodeAccountCommand(PlainpostNodeAccountCommand.move(
                    accountID: accountID.rawValue,
                    google: .init(code: code.code, verifier: code.verifier, redirectURI: code.redirectURI)
                ).scoped(to: target))
            }
            if case let .microsoftSignInRequired(clientID, scopes)? = reply.move {
                // Outlook: sign in to Microsoft with the Node's own client; only the Node can
                // redeem the one-time code.
                let code: MicrosoftAuthorizationCode
                do {
                    code = try await microsoftSignIn(clientID, email ?? "", scopes)
                } catch let blocked as MicrosoftConsentBlocked {
                    return .adminConsentRequired(tenant: blocked.tenant ?? Self.domain(email), clientID: clientID)
                } catch GmailOAuthAuthorizer.Error.denied, is MicrosoftAuthorizationRefused {
                    return .failed(PlainpostSyncCopy.microsoftRefused(email: email ?? "this account"))
                } catch {
                    return .failed("The Microsoft sign-in for \(email ?? "this account") was closed, so it stays on this \(ThisDevice.name). Try again when you’re ready.")
                }
                reply = try await serviceClient.performNodeAccountCommand(PlainpostNodeAccountCommand.moveWithMicrosoft(
                    accountID: accountID.rawValue,
                    microsoft: .init(code: code.code, verifier: code.verifier, redirectURI: code.redirectURI)
                ).scoped(to: target))
            }
            return outcome(of: reply, email: email)
        } catch {
            return .failed("Plainpost’s background service didn’t answer. Try again in a moment.")
        }
    }

    /// A Gmail account on a hosted Sync Node, moved with its Google app password.
    private func moveWithAppPassword(_ accountID: AccountID, _ appPassword: String) async -> SyncNodeAccountMoveModel.Outcome {
        let email = store.accounts.first { $0.id == accountID }?.email.rawValue
        do {
            let reply = try await serviceClient.performNodeAccountCommand(
                PlainpostNodeAccountCommand.moveWithAppPassword(accountID: accountID.rawValue, appPassword: .init(value: appPassword))
                    .scoped(to: model.targetMembershipID))
            return outcome(of: reply, email: email)
        } catch {
            return .failed("Plainpost’s background service didn’t answer. Try again in a moment.")
        }
    }

    private func outcome(of reply: PlainpostNodeAccountReply, email: String?) -> SyncNodeAccountMoveModel.Outcome {
        apply(reply)
        switch reply.move {
        case .moved?: return .moved
        case .switchPending?: return .switchPending
        case .appPasswordRequired?: return .appPasswordRequired
        case .microsoftNotSetUp?: return .outlookNotSetUp
        case let .failed(message, code)?: return .failed(message, code: code)
        case let .notKeptHere(switchPending, message, code)?: return .notKeptHere(switchPending: switchPending, message, code: code)
        case .microsoftSignInRequired?: return .failed("\(NodeWording.current.yourNameCapitalized) needs a Microsoft sign-in for \(email ?? "this account"). Try again.")
        case .googleSignInRequired?, nil: return .failed("\(NodeWording.current.yourNameCapitalized) needs a Google sign-in for \(email ?? "this account"). Try again.")
        }
    }

    /// A new sign-in for the Sync Node account with this address: a Gmail account's app
    /// password the user entered, which the service hands to the Node (and keeps on this Mac
    /// once the Node took it); or, for Outlook (and Gmail on an older Node without app
    /// passwords), a browser sign-in with the Node's client whose one-time code the service
    /// hands to the Node. The Node checks the address.
    private func signNodeInAgain(_ email: String, appPassword: String?) async -> SyncNodeSignInAgainModel.Outcome {
        let key = SyncNodeSignInAgainModel.key(email)
        let nodeBacked = Set(((try? store.mailSources()) ?? []).filter { $0.kind == .nodeBacked }.map(\.accountID))
        guard let account = store.accounts.first(where: {
            nodeBacked.contains($0.id) && SyncNodeSignInAgainModel.key($0.email.rawValue) == key
        }) else { return .failed("\(email) isn’t a \(NodeWording.current.productName) account on this \(ThisDevice.name).") }
        let id = account.id.rawValue
        do {
            var reply = try await serviceClient.performNodeAccountCommand(appPassword.map {
                .signInAgainWithAppPassword(accountID: id, appPassword: .init(value: $0))
            } ?? .signInAgain(accountID: id, google: nil))
            if case let .googleSignInRequired(clientID)? = reply.move {
                let code: GmailAuthorizationCode
                do {
                    code = try await googleSignIn(clientID, account.email.rawValue)
                } catch GmailOAuthAuthorizer.Error.denied {
                    return .failed(Self.googleRefusedMessage(email))
                } catch {
                    return .failed("The Google sign-in for \(email) was closed. Try again when you’re ready.")
                }
                reply = try await serviceClient.performNodeAccountCommand(.signInAgain(
                    accountID: id, google: .init(code: code.code, verifier: code.verifier, redirectURI: code.redirectURI)
                ))
            }
            if case let .microsoftSignInRequired(clientID, scopes)? = reply.move {
                let code: MicrosoftAuthorizationCode
                do {
                    code = try await microsoftSignIn(clientID, account.email.rawValue, scopes)
                } catch is MicrosoftConsentBlocked {
                    return .failed(NodeWording.current.isHosted ? PlainpostSyncCopy.askAdminMessage : PlainpostSyncCopy.askAdminMessageOwnServer)
                } catch GmailOAuthAuthorizer.Error.denied, is MicrosoftAuthorizationRefused {
                    return .failed(PlainpostSyncCopy.microsoftRefused(email: email ?? "this account"))
                } catch {
                    return .failed("The Microsoft sign-in for \(email) was closed. Try again when you’re ready.")
                }
                reply = try await serviceClient.performNodeAccountCommand(.signInAgainWithMicrosoft(
                    accountID: id, microsoft: .init(code: code.code, verifier: code.verifier, redirectURI: code.redirectURI)
                ))
            }
            apply(reply)
            switch reply.move {
            case .moved?, .switchPending?: return .signedIn
            case let .notKeptHere(_, message, code)?: return .signedInNotKeptHere(message, code: code)
            case .microsoftNotSetUp?: return .failed(PlainpostSyncCopy.outlookNotSetUpDetail(email: email))
            case .microsoftSignInRequired?: return .failed("\(NodeWording.current.yourNameCapitalized) needs a Microsoft sign-in for \(email ?? "this account"). Try again.")
            case .appPasswordRequired?: return .failed("\(email) needs a new Gmail app password. Choose \(AccountSignInPresenter.useAppPasswordTitle)")
            case let .failed(message, code)?: return .failed(message, code: code)
            case .googleSignInRequired?, nil: return .failed("\(NodeWording.current.yourNameCapitalized) needs a Google sign-in for \(email). Try again.")
            }
        } catch {
            return .failed("Plainpost’s background service didn’t answer. Try again in a moment.")
        }
    }

    private func run(_ command: PlainpostNodeAccountCommand) async {
        guard let reply = try? await serviceClient.performNodeAccountCommand(command) else { return }
        apply(reply)
    }

    private func apply(_ reply: PlainpostNodeAccountReply) {
        var states: [AccountID: SyncNodeAccountMoveModel.PendingSwitch] = [:]
        for entry in reply.pending {
            let id = AccountID(entry.accountID)
            switch entry.state {
            case .waiting: states[id] = .waiting
            case .switching: states[id] = .switching
            case .problem: states[id] = .problem(entry.message ?? "", code: entry.code)
            }
        }
        model.refresh(pendingSwitches: states)
        if model.isAvailable != reply.nodeConnected { model.isAvailable = reply.nodeConnected }
        signedInHere = Set(reply.signedInHere.map { AccountID($0) })
        refreshDirectAccounts()
    }

    private func refreshDirectAccounts() {
        let nodeBacked = Set(((try? store.mailSources()) ?? []).filter { $0.kind == .nodeBacked }.map(\.accountID))
        let accounts = store.accounts
        model.refresh(directAccounts: accounts
            .filter { !nodeBacked.contains($0.id) }
            .map { account in
                let method = (try? store.accountAuthentication(accountID: account.id).method) ?? .password
                return .init(id: account.id, email: account.email.rawValue,
                             kind: .classify(imapHost: account.imapHost, method: method))
            })
    }

    /// Google refused the Node's sign-in, or the user chose another Google account (the Node
    /// accepts only the account's own address).
    static func googleRefusedMessage(_ email: String?) -> String {
        "Google didn’t let \(NodeWording.current.yourName) sign in to \(email ?? "this account"). Try again, choose \(email ?? "this account") in Google’s sign-in, and allow full Gmail access when Google asks."
    }

    /// The organization to name when Microsoft's refusal names none: the address's domain.
    private static func domain(_ email: String?) -> String {
        email?.split(separator: "@").last.map(String.init) ?? ""
    }

    /// The browser sign-in with the Node's own Microsoft client: PKCE and a loopback redirect.
    static func browserMicrosoftSignIn(clientID: String, loginHint: String, scopes: [String]) async throws -> MicrosoftAuthorizationCode {
        guard let client = MicrosoftOAuthPublicClient(
            clientID: clientID, loopbackPath: MicrosoftOAuthPublicClient.macLoopbackPath, supportsPersonalAccounts: true
        ) else { throw GmailOAuthAuthorizer.Error.invalidConfiguration }
        let authorizer = MicrosoftLoopbackAuthorizer(client: client) { NSWorkspace.shared.open($0) }
        do {
            return try await authorizer.authorize(loginHint: loginHint, scope: scopes.joined(separator: " "))
        } catch GmailOAuthAuthorizer.Error.timedOut {
            throw GmailOAuthAuthorizer.Error.cancelled
        }
    }

    /// The browser sign-in with the Node's Desktop client: PKCE and a loopback redirect.
    static func browserGoogleSignIn(clientID: String, loginHint: String) async throws -> GmailAuthorizationCode {
        let authorizer = GmailOAuthAuthorizer(clientID: clientID) { NSWorkspace.shared.open($0) }
        do {
            return try await authorizer.authorize(loginHint: loginHint, consent: .nodeMail)
        } catch GmailOAuthAuthorizer.Error.timedOut {
            throw GmailOAuthAuthorizer.Error.cancelled
        }
    }
}
#endif
