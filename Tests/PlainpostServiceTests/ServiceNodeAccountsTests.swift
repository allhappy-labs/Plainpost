import Foundation
import XCTest
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostAccounts
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostDB
@testable import PlainpostNodeMailMode
@testable import PlainpostNodeTransport
import PlainpostProtocolTypes
import PlainpostSecrets
import PlainpostServiceIPC
@testable import PlainpostService
import PlainpostNodeSeeding

/// The Mac service's accounts on its Sync Node since P6-h2: the catalog pass, the pending switches and the release
/// run in the writer core's switcher (pinned in Go: `core/nodeclient/switcher`, the ported catalog cases of this class
/// and `NodePendingSwitchTests`). The service keeps the move's give (`ensureNodeHasAccount`, through the core's lane as
/// caller `service`) and Sign in again, and answers the app's account commands from the core.
@MainActor
final class ServiceNodeAccountsTests: XCTestCase {
    private let nodeID = "40000000-0000-4000-8000-000000000902"
    private let patLogical = LogicalMailboxID(rawValue: Data(repeating: 0x11, count: 32))!
    private let samLogical = LogicalMailboxID(rawValue: Data(repeating: 0x22, count: 32))!
    private var directory: URL!

    override func setUp() async throws {
        directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("plainpost-service-node-accounts-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
    }

    override func tearDown() async throws {
        try? FileManager.default.removeItem(at: directory)
    }

    private func makeStore() throws -> SQLiteMailStore {
        let store = try SQLiteMailStore(path: directory.appendingPathComponent("plainpost.sqlite").path)
        try store.migrate()
        return store
    }

    /// The service's accounts over a scripted writer core whose lane answers from `node` (the Node behind it).
    func makeAccounts(
        store: SQLiteMailStore, node: (any NodeSessionRequestSending)? = nil, running: Bool = true,
        trusted: NodeSessionTrustedNode? = nil, vault: InMemoryCredentialVault = InMemoryCredentialVault()
    ) -> (accounts: ServiceNodeAccounts, core: ScriptedNodeCore, access: FakeNodeClientAccess) {
        let core = ScriptedNodeCore(node: node)
        let access = FakeNodeClientAccess(core: core, running: running)
        let trustedNode = trusted ?? .node(nodeID)
        let accounts = ServiceNodeAccounts(
            store: store, vault: vault, nodeClient: access,
            attachCore: NodeAccountMove.CoreAttach(
                submit: { try await core.submit($0) },
                errorCode: { error in
                    if case PlainpostCore.CoreError.failed(let code, _) = error { return code }
                    return nil
                }),
            trustedNode: { trustedNode })
        return (accounts, core, access)
    }

    private func nodeOnly(_ store: SQLiteMailStore) throws -> Account {
        let sam = Account(id: AccountID.stableAccountID(email: EmailAddress("sam@example.test"), scope: .personal), displayName: "sam@example.test",
                          email: EmailAddress("sam@example.test"), imapHost: "", smtpHost: "")
        _ = try store.createNodeBackedAccount(sam, source: AccountMailSource.direct(sam.id).nodeBacked(
            nodeID: nodeID, logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(samLogical), providerIdentity: "sam@example.test"))
        return sam
    }

    /// The app's Sync now and account rows read the service's mirror through the accounts command: the core's passes,
    /// each Node account's reachability from the running client's events and its unlisted state from the switcher.
    func testTheMirrorStatusNamesEachNodeAccountsStateFromTheCore() async throws {
        let store = try makeStore()
        let sam = try nodeOnly(store)
        let (accounts, core, access) = makeAccounts(store: store)
        core.passes = .init(running: true, inFlight: false, finished: 3, lastSucceededAt: 1_700_000_000)

        let status = try await accounts.perform(.mirrorStatus).mirror
        XCTAssertEqual(status?.states, [sam.id: .ready])
        XCTAssertEqual(status?.passes, DeviceNodeMirrorPasses(inFlight: false, finished: 3, lastSucceededAt: Date(timeIntervalSince1970: 1_700_000_000)))

        // The mirror reported the Node unreachable (three failed passes): the old XPC facade read every account reachable.
        access.facadeValue?.observe(.nodeClientState(.init(nodeAccountID: "member-1", nodeID: "40000000-0000-4000-8000-000000000917", running: true, status: .connected, mirrorUnreachable: true)))
        let unreachable = try await accounts.perform(.mirrorStatus).mirror
        XCTAssertEqual(unreachable?.states, [sam.id: .unreachable])

        // The Node holds the account and can't serve it (issue #68): said while the Node answers, and not over an
        // unreachable Node, whose last word may be stale.
        core.unavailable = [sam.id.rawValue]
        let stale = try await accounts.perform(.mirrorStatus).mirror
        XCTAssertEqual(stale?.states, [sam.id: .unreachable])
        access.facadeValue?.observe(.nodeClientState(.init(nodeAccountID: "member-1", nodeID: "40000000-0000-4000-8000-000000000917", running: true, status: .connected, mirrorUnreachable: false)))
        let unavailable = try await accounts.perform(.mirrorStatus).mirror
        XCTAssertEqual(unavailable?.states, [sam.id: .unavailableOnSyncNode])
        access.facadeValue?.observe(.nodeClientState(.init(nodeAccountID: "member-1", nodeID: "40000000-0000-4000-8000-000000000917", running: true, status: .connected, mirrorUnreachable: true)))
        core.unavailable = []

        core.unlisted = [sam.id.rawValue]
        let unlisted = try await accounts.perform(.wakeMirror).mirror
        XCTAssertEqual(unlisted?.states, [sam.id: .noLongerOnSyncNode])
        XCTAssertTrue(core.requests.contains { if case .nodeMirrorWake(let wake) = $0 { return wake.urgent == true }; return false })

        let (stopped, _, _) = makeAccounts(store: store, running: false)
        let none = try await stopped.perform(.mirrorStatus)
        XCTAssertNil(none.mirror, "no client running: no mirror")
    }

    /// The account rows' pending switches are the core's (`NodeSwitchDiagnosis`), in the Swift switch's words.
    func testThePendingSwitchesAreTheCoresInTheSwiftWords() async throws {
        let store = try makeStore()
        let pat = Account(id: AccountID("acc-pat"), displayName: "Pat", email: EmailAddress("pat@example.test"),
                          imapHost: "imap.example.test", smtpHost: "smtp.example.test")
        try store.cacheAccounts([pat])
        let (accounts, core, _) = makeAccounts(store: store)
        core.pending = [
            .init(accountID: "acc-pat", state: .problem, recordedAt: 1, problem: .init(reason: .missingOnNode, code: "pending.missing_on_node", reportCode: false)),
            .init(accountID: "acc-other", state: .waiting, recordedAt: 2),
        ]
        let reply = try await accounts.perform(.state)
        XCTAssertEqual(reply.pending, [
            .init(accountID: "acc-pat", state: .problem, message: NodePendingSwitchRunner.message(for: .missingOnNode), code: nil),
            .init(accountID: "acc-other", state: .waiting),
        ])
        XCTAssertTrue(reply.nodeConnected)
    }

    /// Release all is the core's former-Node release (#76: no Node named); a release it couldn't make yet says why.
    func testReleaseAllIsTheCoresAndAFailureSaysWhy() async throws {
        let store = try makeStore()
        let (accounts, core, _) = makeAccounts(store: store)
        _ = try await accounts.perform(.releaseAll)
        XCTAssertTrue(core.requests.contains { if case .releaseNodeAccounts(let release) = $0 { return release.nodeID == nil }; return false })

        core.releaseFailures = [.init(accountID: "acc-sam", code: "host.signInUnreadable")]
        do {
            _ = try await accounts.perform(.releaseAll)
            XCTFail("a failed release answered ok")
        } catch let error as PlainpostError {
            guard case .validationFailed = error else { return XCTFail("\(error)") }
        }
    }

    /// Check now reads the membership again and wakes the mirror; the switcher's pass runs on its own minute.
    func testCheckNowReadsTheSessionAgainAndWakesTheMirror() async throws {
        let store = try makeStore()
        let (accounts, core, access) = makeAccounts(store: store)
        _ = try await accounts.perform(.checkNow)
        XCTAssertEqual(access.sessionChanges, 1)
        XCTAssertTrue(core.requests.contains { if case .nodeMirrorWake = $0 { return true }; return false })
    }

    /// No Node client (no membership, or it can't start): a move says so and nothing reaches a Node.
    func testAMoveWithoutANodeClientSaysTheNodeIsntConnected() async throws {
        let store = try makeStore()
        let pat = Account(id: AccountID("acc-pat"), displayName: "Pat", email: EmailAddress("pat@example.test"),
                          imapHost: "imap.example.test", smtpHost: "smtp.example.test")
        try store.cacheAccounts([pat])
        let (accounts, core, _) = makeAccounts(store: store, running: false)
        let reply = try await accounts.perform(.move(accountID: pat.id.rawValue, google: nil))
        XCTAssertEqual(reply.move, .failed(message: ServiceNodeAccounts.noNodeMessage, code: nil))
        XCTAssertFalse(core.requests.contains { if case .attachNodeAccount = $0 { return true }; return false })
    }

    func testTheMovingFlagTheSwitcherReadsFollowsTheMoves() {
        let moving = MovingAccounts()
        XCTAssertTrue(moving.isEmpty)
        XCTAssertTrue(moving.insert(AccountID("a")))
        XCTAssertFalse(moving.insert(AccountID("a")), "a second move of the same account is refused")
        XCTAssertFalse(moving.isEmpty)
        moving.remove(AccountID("a"))
        XCTAssertTrue(moving.isEmpty)
    }
}

@MainActor
extension ServiceNodeAccountsTests {
    /// Sign In Again on the Mac: the service first answers with the Node's Google client, then
    /// hands the app's one-time code to the Node for the account's own logical mailbox. The
    /// account stays the Node's; nothing switches.
    func testSignInAgainHandsTheNodeAGoogleCodeForTheAccountsOwnMailbox() async throws {
        let store = try makeStore()
        let pat = Account(id: AccountID.stableAccountID(email: EmailAddress("pat@gmail.com"), scope: .personal), displayName: "pat@gmail.com",
                          email: EmailAddress("pat@gmail.com"), imapHost: "imap.gmail.com", smtpHost: "smtp.gmail.com")
        _ = try store.createNodeBackedAccount(pat, source: AccountMailSource.direct(pat.id).nodeBacked(
            nodeID: nodeID, logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(patLogical), providerIdentity: "pat@gmail.com"))
        let sender = GmailSignInSender(logical: patLogical)
        let (accounts, core, _) = makeAccounts(store: store, node: sender)

        let first = try await accounts.perform(.signInAgain(accountID: pat.id.rawValue, google: nil))
        XCTAssertEqual(first.move, .googleSignInRequired(clientID: "node-desktop.apps.googleusercontent.com"))
        XCTAssertTrue(sender.authorizations.isEmpty, "nothing reaches the Node before the sign-in")
        let capabilityRequests = core.requests.compactMap { request -> CoreAPIV1.CalendarCapabilities? in
            if case .calendarCapabilities(let capabilities) = request { return capabilities }
            return nil
        }
        XCTAssertEqual(capabilityRequests, [.init(accountID: pat.id.rawValue)],
                       "the client ID is the Google client of the Node serving the account, read through the writer core (#76)")

        let code = PlainpostNodeAccountCommand.GoogleCode(code: "4/one-time", verifier: String(repeating: "v", count: 43),
                                                          redirectURI: "http://127.0.0.1:52100/oauth/mail/google")
        let second = try await accounts.perform(.signInAgain(accountID: pat.id.rawValue, google: code))
        XCTAssertEqual(second.move, .moved)
        XCTAssertEqual(sender.authorizations.map(\.logicalMailboxID), [patLogical])
        XCTAssertEqual(sender.authorizations.map(\.expectedProviderIdentity), ["pat@gmail.com"])
        XCTAssertEqual(sender.authorizations.map(\.authorizationCode), ["4/one-time"])
        XCTAssertEqual(try store.mailSource(accountID: pat.id).kind, .nodeBacked)
        XCTAssertEqual(second.pending, [], "no switch: the account was the Node's already")
    }
}

/// A Node with one Gmail account it can't sign in to and the authorize route (its Google client comes through the
/// writer core, `ScriptedNodeCore.googleClientID`); everything else 404.
private final class GmailSignInSender: NodeSessionRequestSending, NodePendingRequestReconciling, NodeAuthorityEpochUpdating, @unchecked Sendable {
    private let lock = NSLock()
    private let logical: LogicalMailboxID
    private var recorded: [NodeSyncGoogleAuthorizeRequest] = []
    var authorizations: [NodeSyncGoogleAuthorizeRequest] { lock.withLock { recorded } }
    init(logical: LogicalMailboxID) { self.logical = logical }

    func reconcilePendingRequest() async throws -> NodeHTTPResponse? { nil }
    func setAuthorityEpoch(_ epoch: String, for logicalMailboxID: LogicalMailboxID) throws {}

    func send(method: String, path: String, body: Data, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
        let url = URL(string: "https://node.example.ts.net:443" + path)!
        func ok(_ data: Data) -> NodeHTTPResponse { NodeHTTPResponse(statusCode: 200, url: url, headers: [:], body: data) }
        switch (method, path) {
        case ("GET", "/v1/mail/accounts"):
            let account = try NodeSyncMailAccount(assignments: [
                NodeSyncDiscoveredMailbox(displayName: "Inbox", logicalMailboxID: logical, mailboxHandle: "INBOX", role: "inbox", authorityEpoch: "1"),
            ], logicalMailboxID: logical, primary: true, providerIdentity: "pat@gmail.com", providerKind: "gmail", state: .authenticationRequired)
            return ok(try NodeSyncMailModeCodec.encodeMailAccountsResult(NodeSyncMailAccountsResult(accounts: [account], primaryState: .available)))
        case ("GET", "/v1/mail/providers/google/capabilities"):
            return ok(try NodeSyncMailModeCodec.encodeGoogleProviderCapabilities(NodeSyncGoogleProviderCapabilities(googleAuthorize: true)))
        case ("POST", "/v1/mail/providers/google/authorize"):
            let request = try NodeSyncMailModeCodec.decodeGoogleAuthorizeRequest(body)
            lock.withLock { recorded.append(request) }
            return ok(try NodeSyncMailModeCodec.encodeProviderImportResult(try NodeSyncProviderImportResult(
                assignments: [], logicalMailboxID: request.logicalMailboxID, providerIdentity: request.expectedProviderIdentity, state: .replaced)))
        default:
            return NodeHTTPResponse(statusCode: 404, url: url, headers: [:], body: Data())
        }
    }
}

@MainActor
extension ServiceNodeAccountsTests {
    /// A Gmail account on a hosted Node: the move asks for an app password first, then hands the
    /// Node that password under the account's roles.
    /// #76: a move names the membership the page shows; the account goes to that membership's Node and the core's
    /// switch names it. One this Mac doesn't hold live moves nothing.
    func testAMoveGoesToTheMembershipThePageShows() async throws {
        let store = try makeStore()
        let gmail = Account(id: AccountID("acc-gmail"), displayName: "Pat", email: EmailAddress("pat@gmail.com"),
                            imapHost: "imap.gmail.com", smtpHost: "smtp.gmail.com")
        try store.cacheAccounts([gmail])
        try store.cacheMailboxes([("INBOX", "\\Inbox"), ("Sent", "\\Sent"), ("Drafts", "\\Drafts"), ("Trash", "\\Trash")].map {
            Mailbox(id: MailboxID("gmail-\($0.0)"), accountID: gmail.id, name: $0.0, path: $0.0, specialUse: $0.1)
        })
        let sender = HostedGmailSender()
        let (accounts, core, access) = makeAccounts(store: store, node: sender)
        access.others = ["member-2"]

        let unknown = try await accounts.perform(.forMembership(nodeAccountID: "member-9", command: .moveWithAppPassword(accountID: gmail.id.rawValue, appPassword: .init(value: "abcd efgh ijkl mnop"))))
        XCTAssertEqual(unknown.move, .failed(message: ServiceNodeAccounts.noNodeMessage, code: nil))
        XCTAssertTrue(sender.imports.isEmpty)

        let moved = try await accounts.perform(PlainpostNodeAccountCommand.moveWithAppPassword(accountID: gmail.id.rawValue, appPassword: .init(value: "abcd efgh ijkl mnop")).scoped(to: "member-2"))
        // No writer core here, so this Mac can't keep the app password: the move still lands, and says so (#102).
        guard case let .notKeptHere(_, message, _)? = moved.move else {
            return XCTFail("\(String(describing: moved.move))")
        }
        XCTAssertTrue(message.contains("couldn’t keep the app password for pat@gmail.com"), message)
        XCTAssertEqual(sender.imports.count, 1)
        let proxied = core.requests.compactMap { request -> String? in
            if case .nodeProxyRequest(let proxy) = request { return proxy.nodeAccountID }
            return nil
        }
        XCTAssertFalse(proxied.isEmpty)
        XCTAssertEqual(Set(proxied), ["member-2"], "the Node's copy went to the chosen membership's Node")
        let attached = core.requests.compactMap { request -> String? in
            if case .attachNodeAccount(let attach) = request { return attach.nodeAccountID }
            return nil
        }
        XCTAssertEqual(attached, ["member-2"])
    }

    func testAGmailMoveOnAHostedNodeAnswersAppPasswordRequiredThenTakesIt() async throws {
        let store = try makeStore()
        let gmail = Account(id: AccountID("acc-gmail"), displayName: "Pat", email: EmailAddress("pat@gmail.com"),
                            imapHost: "imap.gmail.com", smtpHost: "smtp.gmail.com")
        try store.cacheAccounts([gmail])
        try store.cacheMailboxes([("INBOX", "\\Inbox"), ("Sent", "\\Sent"), ("Drafts", "\\Drafts"), ("Trash", "\\Trash")].map {
            Mailbox(id: MailboxID("gmail-\($0.0)"), accountID: gmail.id, name: $0.0, path: $0.0, specialUse: $0.1)
        })
        let sender = HostedGmailSender()
        let vault = InMemoryCredentialVault()
        // The keep is the core registry's UpdateAccount (CR-6); the stand-in writes what the core would.
        let registry = PasswordUpdateRegistry(store: store, vault: vault)
        let corePath = try XCTUnwrap(store.coreStorePath)
        AccountRegistryStandIns.install(registry, forCoreFile: corePath)
        defer { AccountRegistryStandIns.install(nil, forCoreFile: corePath) }
        let accounts = makeAccounts(store: store, node: sender, vault: vault).accounts

        let first = try await accounts.perform(.move(accountID: gmail.id.rawValue, google: nil))
        XCTAssertEqual(first.move, .appPasswordRequired)
        XCTAssertTrue(sender.imports.isEmpty, "nothing reaches the Node before the password")

        let second = try await accounts.perform(.moveWithAppPassword(accountID: gmail.id.rawValue, appPassword: .init(value: "abcd efgh ijkl mnop")))
        XCTAssertTrue(second.move == .moved || second.move == .switchPending, "\(String(describing: second.move))")
        XCTAssertEqual(sender.imports.count, 1)
        XCTAssertEqual(sender.imports.first?.password, "abcdefghijklmnop")
        XCTAssertEqual(sender.imports.first?.expectedProviderIdentity, "pat@gmail.com")
        // The Node took it: this Mac keeps it as the account's own sign-in, for when the Node is away.
        let imap = try await vault.load(MailCredentialKeys.imapPassword(gmail.id))
        XCTAssertEqual(imap, Data("abcdefghijklmnop".utf8))
        XCTAssertEqual(try store.accountAuthentication(accountID: gmail.id).method, .password)
        XCTAssertEqual(registry.updates, [gmail.id.rawValue], "kept as one UpdateAccount")
    }

    /// A Gmail account on an app password moves with its saved one, as an IMAP account does: no prompt.
    func testAGmailAccountOnAnAppPasswordMovesWithItsSavedOne() async throws {
        let store = try makeStore()
        let gmail = Account(id: AccountID("acc-gmail"), displayName: "Pat", email: EmailAddress("pat@gmail.com"),
                            imapHost: "imap.gmail.com", smtpHost: "smtp.gmail.com")
        try store.cacheAccounts([gmail])
        try store.setAccountAuthentication(accountID: gmail.id, method: .password, state: .ready)
        try store.cacheMailboxes([("INBOX", "\\Inbox"), ("Sent", "\\Sent"), ("Drafts", "\\Drafts"), ("Trash", "\\Trash")].map {
            Mailbox(id: MailboxID("gmail-\($0.0)"), accountID: gmail.id, name: $0.0, path: $0.0, specialUse: $0.1)
        })
        let vault = InMemoryCredentialVault()
        try await vault.store(Data("abcd efgh ijkl mnop".utf8), for: MailCredentialKeys.imapPassword(gmail.id))
        let sender = HostedGmailSender()
        let accounts = makeAccounts(store: store, node: sender, vault: vault).accounts

        let reply = try await accounts.perform(.move(accountID: gmail.id.rawValue, google: nil))
        XCTAssertTrue(reply.move == .moved || reply.move == .switchPending, "\(String(describing: reply.move))")
        XCTAssertEqual(sender.imports.map(\.password), ["abcdefghijklmnop"])
    }

    /// Sign In Again for a Gmail account on a Node that takes app passwords: the service answers
    /// `appPasswordRequired` (no Google sign-in), then gives the Node the app password under the
    /// account's own logical mailbox and keeps it as this Mac's sign-in. Nothing switches.
    func testSignInAgainGivesTheNodeAGmailAppPasswordAndKeepsIt() async throws {
        let store = try makeStore()
        let pat = Account(id: AccountID.stableAccountID(email: EmailAddress("pat@gmail.com"), scope: .personal), displayName: "pat@gmail.com",
                          email: EmailAddress("pat@gmail.com"), imapHost: "imap.gmail.com", smtpHost: "smtp.gmail.com")
        _ = try store.createNodeBackedAccount(pat, source: AccountMailSource.direct(pat.id).nodeBacked(
            nodeID: nodeID, logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(patLogical), providerIdentity: "pat@gmail.com"))
        try store.cacheMailboxes([("INBOX", "\\Inbox"), ("[Gmail]/Sent Mail", "\\Sent"), ("[Gmail]/Drafts", "\\Drafts"), ("[Gmail]/Trash", "\\Trash")].map {
            Mailbox(id: MailboxID("pat-\($0.0)"), accountID: pat.id, name: $0.0, path: $0.0, specialUse: $0.1)
        })
        let sender = HostedGmailSender(stale: (identity: "pat@gmail.com", logical: patLogical))
        let vault = InMemoryCredentialVault()
        // The keep is the core registry's UpdateAccount (CR-6); the stand-in writes what the core would.
        let registry = PasswordUpdateRegistry(store: store, vault: vault)
        let corePath = try XCTUnwrap(store.coreStorePath)
        AccountRegistryStandIns.install(registry, forCoreFile: corePath)
        defer { AccountRegistryStandIns.install(nil, forCoreFile: corePath) }
        let (accounts, core, _) = makeAccounts(store: store, node: sender, vault: vault)

        let first = try await accounts.perform(.signInAgain(accountID: pat.id.rawValue, google: nil))
        XCTAssertEqual(first.move, .appPasswordRequired)
        XCTAssertTrue(sender.imports.isEmpty)
        XCTAssertFalse(core.requests.contains { if case .calendarCapabilities = $0 { true } else { false } },
                       "no Google client is looked up")

        let second = try await accounts.perform(.signInAgainWithAppPassword(
            accountID: pat.id.rawValue, appPassword: .init(value: "abcd efgh ijkl mnop")))
        XCTAssertEqual(second.move, .moved)
        XCTAssertEqual(sender.imports.map(\.logicalMailboxID), [patLogical])
        XCTAssertEqual(sender.imports.map(\.password), ["abcdefghijklmnop"])
        XCTAssertEqual(sender.imports.first?.roles.sent, "[Gmail]/Sent Mail")
        XCTAssertEqual(try store.mailSource(accountID: pat.id).kind, .nodeBacked)
        XCTAssertEqual(second.signedInHere, [pat.id.rawValue], "this Mac now holds the account's own sign-in")
        XCTAssertEqual(registry.updates, [pat.id.rawValue], "kept as one UpdateAccount")
    }
}

/// The core registry's `UpdateAccount` with a password, as the core writes it (the vault records, then the row's
/// password sign-in, OK), for the keep (`NodeAccountMove.keepAppPassword`) in a test with no writer core.
private final class PasswordUpdateRegistry: AccountRegistryWriting, @unchecked Sendable {
    private let store: SQLiteMailStore
    private let vault: any CredentialVault
    private let lock = NSLock()
    private var recorded: [String] = []
    init(store: SQLiteMailStore, vault: any CredentialVault) { self.store = store; self.vault = vault }
    var updates: [String] { lock.withLock { recorded } }

    func addAccount(_ request: CoreAPIV1.AddAccount) async throws -> CoreAPIV1.AccountAdded {
        throw PlainpostError.validationFailed("not in this test")
    }

    func updateAccount(_ request: CoreAPIV1.UpdateAccount) async throws {
        guard case .password(let password) = request.credentials else { throw PlainpostError.validationFailed("password only") }
        let id = AccountID(request.accountID)
        lock.withLock { recorded.append(id.rawValue) }
        try await vault.store(Data(password.imapPassword.utf8), for: MailCredentialKeys.imapPassword(id))
        try await vault.store(Data((password.smtpPassword ?? password.imapPassword).utf8), for: MailCredentialKeys.smtpPassword(id))
        try store.setAccountAuthentication(accountID: id, method: .password, state: .ready)
    }

    func deleteAccount(accountID: AccountID) async throws -> CoreAccountMailPurge {
        throw PlainpostError.validationFailed("not in this test")
    }
}

extension ServiceNodeAccountsTests {
    /// The Mac's service holds the Node session and the app holds the browser: the service asks
    /// the app for a code against the Node's client, then hands that code to the Node.
    @MainActor
    func testServiceAsksTheAppForAMicrosoftCode() async throws {
        let store = try makeStore()
        let pat = Account(id: AccountID.stableAccountID(email: EmailAddress("pat@contoso.example"), scope: .personal), displayName: "pat@contoso.example",
                          email: EmailAddress("pat@contoso.example"), imapHost: "outlook.office365.com", smtpHost: "smtp.office365.com")
        try store.cacheAccounts([pat])
        try store.setAccountAuthentication(accountID: pat.id, method: .microsoftOAuth, state: .ready)
        let sender = MicrosoftMoveSender()
        let accounts = makeAccounts(store: store, node: sender).accounts
        let first = try await accounts.perform(.move(accountID: pat.id.rawValue, google: nil))
        XCTAssertEqual(first.move, .microsoftSignInRequired(clientID: MicrosoftMoveSender.client, scopes: NodeSyncMicrosoftProviderCapabilities.consentScopes))
        XCTAssertTrue(sender.authorizations.isEmpty, "nothing reaches the Node before the sign-in")
        let code = PlainpostNodeAccountCommand.MicrosoftCode(code: "M.one-time", verifier: String(repeating: "v", count: 43), redirectURI: "http://127.0.0.1:52100/oauth/mail/microsoft")
        let second = try await accounts.perform(.moveWithMicrosoft(accountID: pat.id.rawValue, microsoft: code))
        XCTAssertTrue(second.move == .moved || second.move == .switchPending, "\(String(describing: second.move))")
        XCTAssertEqual(sender.authorizations.map(\.authorizationCode), ["M.one-time"])
        XCTAssertEqual(sender.authorizations.map(\.expectedProviderIdentity), ["pat@contoso.example"])
    }
}

/// A Node with its own Microsoft client and no accounts yet.
private final class MicrosoftMoveSender: NodeSessionRequestSending, NodePendingRequestReconciling, NodeAuthorityEpochUpdating, @unchecked Sendable {
    static let client = "5b0e8c1a-1f4e-4c9e-9a59-0d3f1f6a7b21"
    private let lock = NSLock()
    private var recorded: [NodeSyncMicrosoftAuthorizeRequest] = []
    var authorizations: [NodeSyncMicrosoftAuthorizeRequest] { lock.withLock { recorded } }

    func reconcilePendingRequest() async throws -> NodeHTTPResponse? { nil }
    func setAuthorityEpoch(_ epoch: String, for logicalMailboxID: LogicalMailboxID) throws {}

    func send(method: String, path: String, body: Data, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
        let url = URL(string: "https://node.example.ts.net:443" + path)!
        func ok(_ data: Data) -> NodeHTTPResponse { NodeHTTPResponse(statusCode: 200, url: url, headers: [:], body: data) }
        switch (method, path) {
        case ("GET", "/v1/mail/accounts"):
            return ok(try NodeSyncMailModeCodec.encodeMailAccountsResult(NodeSyncMailAccountsResult(accounts: [], primaryState: .none)))
        case ("GET", "/v1/mail/providers/microsoft/capabilities"):
            return ok(try NodeSyncMailModeCodec.encodeMicrosoftProviderCapabilities(NodeSyncMicrosoftProviderCapabilities(
                authorize: true, clientID: Self.client, scopes: NodeSyncMicrosoftProviderCapabilities.consentScopes)))
        case ("POST", "/v1/mail/providers/microsoft/authorize"):
            let request = try NodeSyncMailModeCodec.decodeMicrosoftAuthorizeRequest(body)
            lock.withLock { recorded.append(request) }
            return ok(try NodeSyncMailModeCodec.encodeProviderImportResult(try NodeSyncProviderImportResult(
                assignments: [], logicalMailboxID: request.logicalMailboxID, providerIdentity: request.expectedProviderIdentity, state: .created)))
        default:
            return NodeHTTPResponse(statusCode: 404, url: url, headers: [:], body: Data())
        }
    }
}

/// A hosted Node: Google sign-in refused by reason, app passwords offered, no accounts yet.
private final class HostedGmailSender: NodeSessionRequestSending, NodePendingRequestReconciling, NodeAuthorityEpochUpdating, @unchecked Sendable {
    private let lock = NSLock()
    private var recorded: [NodeSyncGmailPasswordImportRequest] = []
    var imports: [NodeSyncGmailPasswordImportRequest] { lock.withLock { recorded } }
    /// A Gmail account the Node lists and can't sign in to.
    private let stale: (identity: String, logical: LogicalMailboxID)?

    init(stale: (identity: String, logical: LogicalMailboxID)? = nil) { self.stale = stale }

    func reconcilePendingRequest() async throws -> NodeHTTPResponse? { nil }
    func setAuthorityEpoch(_ epoch: String, for logicalMailboxID: LogicalMailboxID) throws {}

    func send(method: String, path: String, body: Data, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
        let url = URL(string: "https://node.example.ts.net:443" + path)!
        func ok(_ data: Data) -> NodeHTTPResponse { NodeHTTPResponse(statusCode: 200, url: url, headers: [:], body: data) }
        switch (method, path) {
        case ("GET", "/v1/capabilities"):
            return ok(try NodeSyncPlatformCodec.encodeCapabilities(NodeSyncCapabilities(features: [NodeSyncCapabilities.gmailAppPassword])))
        case ("GET", "/v1/mail/accounts"):
            guard let stale, imports.isEmpty else {
                return ok(try NodeSyncMailModeCodec.encodeMailAccountsResult(NodeSyncMailAccountsResult(accounts: [], primaryState: .none)))
            }
            let account = try NodeSyncMailAccount(assignments: [
                NodeSyncDiscoveredMailbox(displayName: "Inbox", logicalMailboxID: stale.logical, mailboxHandle: "INBOX", role: "inbox", authorityEpoch: "1"),
            ], logicalMailboxID: stale.logical, primary: true, providerIdentity: stale.identity, providerKind: "gmail", state: .authenticationRequired)
            return ok(try NodeSyncMailModeCodec.encodeMailAccountsResult(NodeSyncMailAccountsResult(accounts: [account], primaryState: .available)))
        case ("GET", "/v1/mail/providers/google/capabilities"):
            return NodeHTTPResponse(statusCode: 403, url: url, headers: [:], body: try NodeSyncCodec.encodeProblem(
                NodeSyncProblemResult(category: .invalidRequest, reason: .providerMethodUnavailable)))
        case ("POST", "/v1/mail/providers/gmail/password-import"):
            let request = try NodeSyncMailModeCodec.decodeGmailPasswordImportRequest(body)
            lock.withLock { recorded.append(request) }
            return ok(try NodeSyncMailModeCodec.encodeProviderImportResult(try NodeSyncProviderImportResult(
                assignments: [], logicalMailboxID: request.logicalMailboxID, providerIdentity: request.expectedProviderIdentity, state: .created)))
        default:
            return NodeHTTPResponse(statusCode: 404, url: url, headers: [:], body: Data())
        }
    }
}

/// `ServiceNodeClientAccess` over a scripted core: the facade exists while `running`.
final class FakeNodeClientAccess: ServiceNodeClientAccess, @unchecked Sendable {
    private let core: ScriptedNodeCore
    let facadeValue: CoreNodeClientFacade?
    private let lock = NSLock()
    private var changes = 0
    var sessionChanges: Int { lock.withLock { changes } }

    init(core: ScriptedNodeCore, running: Bool) {
        self.core = core
        facadeValue = running
            ? CoreNodeClientFacade(client: CoreNodeClient(transport: core, nodeAccountID: "member-1"), config: .mac(membership: "member-1"),
                                   memberships: { [] })
            : nil
    }

    var facade: CoreNodeClientFacade? { get async { facadeValue } }
    func submit(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.Result { try await core.submit(request) }
    func sessionChanged() async { lock.withLock { changes += 1 } }
    /// Other live memberships (#76), each with its own client over the same core.
    var others: Set<String> = []

    func host(forMembership nodeAccountID: String?) async -> CoreNodeClient.Host? {
        guard let active = facadeValue?.client.host else { return nil }
        guard let nodeAccountID, nodeAccountID != active.nodeAccountID else { return active }
        return others.contains(nodeAccountID) ? CoreNodeClient(transport: core, nodeAccountID: nodeAccountID).host : nil
    }

    func host(forNode nodeID: String?) async -> CoreNodeClient.Host? { facadeValue?.client.host }
}

/// The writer core as `ServiceNodeAccounts` reaches it: the lane answers from `node`, the switcher from its fields.
final class ScriptedNodeCore: CoreNodeClientTransport, @unchecked Sendable {
    private let node: (any NodeSessionRequestSending)?
    private let lock = NSLock()
    private var recorded: [CoreAPIV1.Request] = []
    private var state = (
        passes: CoreAPIV1.NodeMirrorPassesResult(running: true, inFlight: false, finished: 0),
        unlisted: [String](), unavailable: [String](), pending: [CoreAPIV1.NodePendingSwitch](),
        releaseFailures: [CoreAPIV1.NodeAccountReleaseFailure](), attach: CoreAPIV1.AttachNodeAccountResultOutcome.moved
    )

    /// The paired Node's Google client, as `CalendarCapabilities{pairedNode}` answers it.
    var googleClientID = "node-desktop.apps.googleusercontent.com"

    init(node: (any NodeSessionRequestSending)?) { self.node = node }

    var requests: [CoreAPIV1.Request] { lock.withLock { recorded } }
    var passes: CoreAPIV1.NodeMirrorPassesResult {
        get { lock.withLock { state.passes } }
        set { lock.withLock { state.passes = newValue } }
    }
    var unlisted: [String] {
        get { lock.withLock { state.unlisted } }
        set { lock.withLock { state.unlisted = newValue } }
    }
    var unavailable: [String] {
        get { lock.withLock { state.unavailable } }
        set { lock.withLock { state.unavailable = newValue } }
    }
    var pending: [CoreAPIV1.NodePendingSwitch] {
        get { lock.withLock { state.pending } }
        set { lock.withLock { state.pending = newValue } }
    }
    var releaseFailures: [CoreAPIV1.NodeAccountReleaseFailure] {
        get { lock.withLock { state.releaseFailures } }
        set { lock.withLock { state.releaseFailures = newValue } }
    }

    func submitResponse(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.ResponseEnvelope {
        let current = lock.withLock { () -> (passes: CoreAPIV1.NodeMirrorPassesResult, unlisted: [String], unavailable: [String], pending: [CoreAPIV1.NodePendingSwitch], releaseFailures: [CoreAPIV1.NodeAccountReleaseFailure], attach: CoreAPIV1.AttachNodeAccountResultOutcome) in
            recorded.append(request)
            return state
        }
        switch request {
        case .nodeProxyRequest(let proxy):
            guard let node else { return .init(ok: false, error: .init(code: .nodeFailure, message: "no Node", nodeFailure: .unavailable)) }
            let answer = try await node.send(
                method: proxy.method.rawValue, path: proxy.path, body: Data(base64Encoded: proxy.body) ?? Data(),
                maximumResponseBytes: 8 << 20)
            return .init(ok: true, result: .nodeProxyRequestResult(.init(
                status: answer.statusCode, headers: answer.headers.map { .init(name: $0.key, value: $0.value) },
                body: answer.body.base64EncodedString(),
                signedRequestDigest: proxy.captureDigest == true ? String(repeating: "A", count: 43) : nil)))
        case .calendarCapabilities(let capabilities):
            // A move asks the paired Node, Sign In Again the Node serving the account (#76).
            guard capabilities.pairedNode == true || capabilities.accountID != nil else {
                return .init(ok: false, error: .init(code: .invalidRequest, message: "unscripted"))
            }
            return .init(ok: true, result: .calendarCapabilitiesResult(.init(
                enabled: true, version: 1, providers: [.caldav], google: .init(configured: true, clientID: googleClientID))))
        case .nodeMirrorPasses:
            return .init(ok: true, result: .nodeMirrorPassesResult(current.passes))
        case .nodeMirrorWake:
            return .init(ok: true, result: .nodeMirrorWakeResult(.init(running: true)))
        case .nodeSwitchDiagnosis:
            return .init(ok: true, result: .nodeSwitchDiagnosisResult(.init(pending: current.pending, unlisted: current.unlisted, unavailable: current.unavailable)))
        case .releaseNodeAccounts:
            return .init(ok: true, result: .releaseNodeAccountsResult(.init(released: [], failed: current.releaseFailures)))
        case .attachNodeAccount(let attach):
            // A move names the active membership whose Node got the account (#76).
            guard attach.nodeAccountID == "member-1" else { return .init(ok: false, error: .init(code: .nodeUnavailable, message: "membership")) }
            return .init(ok: true, result: .attachNodeAccountResult(.init(accountID: attach.accountID, outcome: current.attach)))
        default:
            return .init(ok: false, error: .init(code: .invalidRequest, message: "unscripted"))
        }
    }
}
