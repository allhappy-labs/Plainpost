import XCTest
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostAccounts
import PlainpostCore
import PlainpostDB
import PlainpostNodeTransport
import PlainpostSecrets
@testable import PlainpostNodeMailMode

final class NodeAccountMoveTests: XCTestCase {
    private let logicalMailboxID = LogicalMailboxID(rawValue: Data(repeating: 7, count: 32))!

    private func account(email: String = "Pat@Example.TEST", username: String? = nil, imapHost: String = "IMAP.example.test",
                         imapPort: UInt16 = 993, smtpHost: String = "smtp.example.test", smtpPort: Int = 465) -> Account {
        Account(id: AccountID("pat"), displayName: "Pat", email: EmailAddress(email), username: username,
                imapHost: imapHost, imapPort: imapPort, smtpHost: smtpHost, smtpPort: smtpPort)
    }

    private func mailboxes(without role: String? = nil) -> [Mailbox] {
        let all: [(String, String?)] = [("INBOX", "\\Inbox"), ("Sent", "\\Sent"), ("Drafts", "\\Drafts"),
                                         ("Trash", "\\Trash"), ("Archive", "\\Archive"), ("Work", nil)]
        return all.filter { $0.1 != role }.map {
            Mailbox(id: MailboxID("pat-\($0.0)"), accountID: AccountID("pat"), name: $0.0, path: $0.0, specialUse: $0.1)
        }
    }

    func testEachAccountKindNeedsWhatTheNodeCanServe() {
        XCTAssertEqual(NodeAccountMove.requirement(account: account(), method: .password), .password)
        // Gmail is an app-password account on the Node too (issue #50), however it signs in here.
        XCTAssertEqual(NodeAccountMove.requirement(account: account(imapHost: "imap.gmail.com"), method: .googleOAuth), .appPassword)
        XCTAssertEqual(NodeAccountMove.requirement(account: account(imapHost: "imap.gmail.com"), method: .password), .appPassword)
        XCTAssertEqual(NodeAccountMove.requirement(account: account(imapHost: "imap.gmail.com"), method: .password, gmail: .googleSignIn), .googleSignIn,
                       "only an older Node without app passwords")
        XCTAssertEqual(NodeAccountMove.requirement(account: account(imapHost: "outlook.office365.com"), method: .microsoftOAuth), .unsupported)
        XCTAssertEqual(NodeAccountMove.requirement(account: account(imapHost: "outlook.office365.com"), method: .microsoftOAuth, gmail: .googleSignIn, microsoft: true), .microsoftSignIn)
    }

    func testAPasswordAccountBecomesTheNodesIMAPImport() throws {
        let request = try NodeAccountMove.imapImportRequest(
            account: account(), mailboxes: mailboxes(), imapPassword: "secret", smtpPassword: nil, logicalMailboxID: logicalMailboxID
        )
        XCTAssertEqual(request.expectedProviderIdentity, "pat@example.test")
        XCTAssertEqual(request.username, "Pat@Example.TEST", "the login keeps its case: it's the account's username")
        XCTAssertEqual(request.imap, try NodeSyncMailEndpoint(host: "imap.example.test", port: 993, security: "implicit_tls"))
        XCTAssertEqual(request.smtp, try NodeSyncMailEndpoint(host: "smtp.example.test", port: 465, security: "implicit_tls"))
        XCTAssertEqual(request.roles, try NodeSyncMailboxRolePaths(archive: "Archive", drafts: "Drafts", inbox: "INBOX", sent: "Sent", trash: "Trash"))
        XCTAssertEqual(request.password, "secret")
        XCTAssertEqual(request.logicalMailboxID, logicalMailboxID)
        XCTAssertFalse(String(describing: request).contains("secret"), "the password never reaches a description")
    }

    func testStartTLSPortsAndTheSameSMTPPassword() throws {
        let request = try NodeAccountMove.imapImportRequest(
            account: account(imapPort: 143, smtpPort: 587), mailboxes: mailboxes(without: "\\Archive"),
            imapPassword: "secret", smtpPassword: "secret", logicalMailboxID: logicalMailboxID
        )
        XCTAssertEqual(request.imap.security, "starttls")
        XCTAssertEqual(request.smtp.security, "starttls")
        XCTAssertNil(request.roles.archive)
    }

    func testWhatTheNodeCannotTakeIsNamed() {
        func failure(_ build: () throws -> NodeSyncIMAPProviderImportRequest) -> NodeAccountMove.Failure? {
            do { _ = try build(); return nil } catch { return error as? NodeAccountMove.Failure }
        }
        XCTAssertEqual(failure { try NodeAccountMove.imapImportRequest(account: account(), mailboxes: mailboxes(), imapPassword: nil, smtpPassword: nil, logicalMailboxID: logicalMailboxID) }, .passwordMissing)
        XCTAssertEqual(failure { try NodeAccountMove.imapImportRequest(account: account(), mailboxes: mailboxes(), imapPassword: "a", smtpPassword: "b", logicalMailboxID: logicalMailboxID) }, .separateSMTPPassword)
        XCTAssertEqual(failure { try NodeAccountMove.imapImportRequest(account: account(), mailboxes: mailboxes(without: "\\Drafts"), imapPassword: "a", smtpPassword: nil, logicalMailboxID: logicalMailboxID) }, .mailboxRoleMissing("Drafts"))
        XCTAssertEqual(failure { try NodeAccountMove.imapImportRequest(account: account(imapPort: 1993), mailboxes: mailboxes(), imapPassword: "a", smtpPassword: nil, logicalMailboxID: logicalMailboxID) }, .unsupportedPort("IMAP"))
        XCTAssertEqual(failure { try NodeAccountMove.imapImportRequest(account: account(smtpPort: 25), mailboxes: mailboxes(), imapPassword: "a", smtpPassword: nil, logicalMailboxID: logicalMailboxID) }, .unsupportedPort("SMTP"))
    }

    func testSentFallsBackToTheAccountsSentMailbox() throws {
        let noSpecialSent = mailboxes(without: "\\Sent") + [Mailbox(id: MailboxID("pat-sent"), accountID: AccountID("pat"), name: "Sent Items", path: "Sent Items", specialUse: nil)]
        let withSent = Account(id: AccountID("pat"), displayName: "Pat", email: EmailAddress("pat@example.test"), sentMailbox: "Sent Items",
                               imapHost: "imap.example.test", imapPort: 993, smtpHost: "smtp.example.test", smtpPort: 465)
        let request = try NodeAccountMove.imapImportRequest(account: withSent, mailboxes: noSpecialSent, imapPassword: "a", smtpPassword: nil, logicalMailboxID: logicalMailboxID)
        XCTAssertEqual(request.roles.sent, "Sent Items")
    }

    func testEveryLogicalMailboxIDIsFreshAndValid() {
        let first = NodeAccountMove.randomLogicalMailboxID(), second = NodeAccountMove.randomLogicalMailboxID()
        XCTAssertNotEqual(first, second)
        XCTAssertEqual(first.rawValue.count, 32)
    }

    // MARK: - Giving the Node its copy of the account

    private func vault(imap: String? = "secret") async throws -> InMemoryCredentialVault {
        let vault = InMemoryCredentialVault()
        if let imap { try await vault.store(Data(imap.utf8), for: MailCredentialKeys.imapPassword(AccountID("pat"))) }
        return vault
    }

    private func ensure(_ node: MoveTestNode, account: Account? = nil, method: AccountAuthenticationMethod = .password,
                        vault: InMemoryCredentialVault? = nil,
                        google: NodeAccountMove.GoogleSignIn? = nil,
                        appPassword: String? = nil,
                        microsoft: NodeAccountMove.MicrosoftSignIn? = nil,
                        keep: NodeAccountMove.KeepAppPassword? = nil) async throws -> NodeAccountMove.Outcome {
        let credentials: InMemoryCredentialVault
        if let vault { credentials = vault } else { credentials = try await self.vault() }
        let logical = logicalMailboxID
        return try await NodeAccountMove.ensureNodeHasAccount(
            account ?? self.account(), method: method, mailboxes: mailboxes(), credentials: credentials,
            client: NodeSyncClient(sender: node), google: google, appPassword: appPassword, microsoft: microsoft,
            keepAppPassword: keep, newLogicalMailboxID: { logical }
        )
    }

    private func failure(_ work: () async throws -> NodeAccountMove.Outcome) async -> NodeAccountMove.Failure? {
        do { _ = try await work(); return nil } catch { return error as? NodeAccountMove.Failure }
    }

    func testAnAccountTheNodeHasIsUsedAsIs() async throws {
        let node = MoveTestNode(identities: ["pat@example.test"])
        let outcome = try await ensure(node)
        XCTAssertEqual(outcome, .alreadyOnNode)
        let imports = await node.imports
        XCTAssertTrue(imports.isEmpty)
    }

    func testAPasswordAccountTheNodeLacksIsImportedWithItsSavedPassword() async throws {
        let node = MoveTestNode(identities: [])
        let outcome = try await ensure(node)
        XCTAssertEqual(outcome, .imported)
        let imports = await node.imports
        XCTAssertEqual(imports.map(\.password), ["secret"])
        XCTAssertEqual(imports.map(\.expectedProviderIdentity), ["pat@example.test"])
    }

    /// A retry after a lost reply finds the Node already imported it under another mailbox ID.
    func testAConflictingImportAdoptsTheNodesCopy() async throws {
        let node = MoveTestNode(identities: [], importAnswer: .conflictAfterAdding)
        let outcome = try await ensure(node)
        XCTAssertEqual(outcome, .alreadyOnNode)
    }

    func testANodeThatCannotImportOrAnotherIdentityIsRefused() async {
        let old = MoveTestNode(identities: [], imapImport: false)
        let refusedOld = await failure { try await self.ensure(old) }
        XCTAssertEqual(refusedOld, .nodeCannotImport)
        let other = MoveTestNode(identities: [], importAnswer: .identity("someone@example.test"))
        let refusedOther = await failure { try await self.ensure(other) }
        XCTAssertEqual(refusedOther, .identityMismatch(nodeIdentity: "someone@example.test"))
    }

    func testGmailNeedsASignInAndMicrosoftIsNotSupported() async {
        let node = MoveTestNode(identities: [])
        let gmail = await failure { try await self.ensure(node, account: self.account(imapHost: "imap.gmail.com"), method: .googleOAuth) }
        XCTAssertEqual(gmail, .googleSignInRequired)
        let outlook = await failure { try await self.ensure(node, method: .microsoftOAuth) }
        XCTAssertEqual(outlook, .unsupportedProvider)
        let imports = await node.imports
        XCTAssertTrue(imports.isEmpty, "nothing was sent for either")
    }

    // MARK: Outlook

    private var outlook: Account { account(email: "pat@contoso.example", imapHost: "outlook.office365.com") }
    private static let nodeMicrosoftClient = "5b0e8c1a-1f4e-4c9e-9a59-0d3f1f6a7b21"

    private func microsoft(signIns: SignInLog, failure: (any Error & Sendable)? = nil) -> NodeAccountMove.MicrosoftSignIn {
        NodeAccountMove.MicrosoftSignIn { clientID, hint, scopes in
            await signIns.record(clientID: clientID, hint: hint)
            XCTAssertEqual(scopes, NodeSyncMicrosoftProviderCapabilities.consentScopes)
            if let failure { throw failure }
            return MicrosoftAuthorizationCode(code: "M.one-time", verifier: String(repeating: "v", count: 43),
                                              redirectURI: "http://127.0.0.1:52100/oauth/mail/microsoft")
        }
    }

    func testMicrosoftAccountRequiresSignInWhenNodeOffersIt() async {
        let node = MoveTestNode(identities: [], microsoftClientID: Self.nodeMicrosoftClient)
        let refused = await failure { try await self.ensure(node, account: self.outlook, method: .microsoftOAuth) }
        XCTAssertEqual(refused, .microsoftSignInRequired)
    }

    func testMicrosoftAccountStaysUnsupportedWhenNodeDoesNot() async {
        let node = MoveTestNode(identities: [])
        let signIns = SignInLog()
        let refused = await failure { try await self.ensure(node, account: self.outlook, method: .microsoftOAuth, microsoft: self.microsoft(signIns: signIns)) }
        XCTAssertEqual(refused, .unsupportedProvider)
        let recorded = await signIns.calls
        XCTAssertTrue(recorded.isEmpty, "no sign-in starts for a Node that can't take it")
    }

    func testCodeHandedToTheNode() async throws {
        let node = MoveTestNode(identities: [], microsoftClientID: Self.nodeMicrosoftClient)
        let signIns = SignInLog()
        let outcome = try await ensure(node, account: outlook, method: .microsoftOAuth, microsoft: microsoft(signIns: signIns))
        XCTAssertEqual(outcome, .imported)
        let recorded = await signIns.calls
        XCTAssertEqual(recorded.map(\.clientID), [Self.nodeMicrosoftClient], "the Node's client, even for an account signed in here")
        XCTAssertEqual(recorded.map(\.hint), ["pat@contoso.example"])
        let authorizations = await node.microsoftAuthorizations
        XCTAssertEqual(authorizations.map(\.authorizationCode), ["M.one-time"])
        XCTAssertEqual(authorizations.map(\.expectedProviderIdentity), ["pat@contoso.example"])
        XCTAssertEqual(authorizations.map(\.redirectURI), ["http://127.0.0.1:52100/oauth/mail/microsoft"])
    }

    func testIdentityMismatchIsReported() async {
        let node = MoveTestNode(identities: [], microsoftClientID: Self.nodeMicrosoftClient,
                                microsoftAnswer: .reasoned(status: 409, category: .conflict, reason: .providerSignInMismatch))
        let signIns = SignInLog()
        let refused = await failure { try await self.ensure(node, account: self.outlook, method: .microsoftOAuth, microsoft: self.microsoft(signIns: signIns)) }
        XCTAssertEqual(refused, .microsoftSignInMismatch)
        XCTAssertEqual(NodeAccountMoveMessages.message(for: NodeAccountMove.Failure.microsoftSignInMismatch, email: "pat@contoso.example", wording: .hosted),
                       "Microsoft signed in to a different account. Try again and choose pat@contoso.example.")
    }

    func testBlockedConsentBecomesAdminConsentRequired() async {
        let node = MoveTestNode(identities: [], microsoftClientID: Self.nodeMicrosoftClient)
        let signIns = SignInLog()
        let named = await failure {
            try await self.ensure(node, account: self.outlook, method: .microsoftOAuth,
                                  microsoft: self.microsoft(signIns: signIns, failure: MicrosoftConsentBlocked(tenant: "11111111-2222-3333-4444-555555555555")))
        }
        XCTAssertEqual(named, .adminConsentRequired(tenant: "11111111-2222-3333-4444-555555555555", clientID: Self.nodeMicrosoftClient))
        let fromAddress = await failure {
            try await self.ensure(node, account: self.outlook, method: .microsoftOAuth,
                                  microsoft: self.microsoft(signIns: signIns, failure: MicrosoftConsentBlocked(tenant: nil)))
        }
        XCTAssertEqual(fromAddress, .adminConsentRequired(tenant: "contoso.example", clientID: Self.nodeMicrosoftClient))
    }

    func testAClosedOrRefusedMicrosoftSignInIsNamed() async {
        let node = MoveTestNode(identities: [], microsoftClientID: Self.nodeMicrosoftClient)
        let signIns = SignInLog()
        let closed = await failure { try await self.ensure(node, account: self.outlook, method: .microsoftOAuth, microsoft: self.microsoft(signIns: signIns, failure: GmailOAuthAuthorizer.Error.cancelled)) }
        XCTAssertEqual(closed, .microsoftSignInCancelled)
        let denied = await failure { try await self.ensure(node, account: self.outlook, method: .microsoftOAuth, microsoft: self.microsoft(signIns: signIns, failure: GmailOAuthAuthorizer.Error.denied)) }
        XCTAssertEqual(denied, .microsoftSignInRefused)
    }

    /// Exchange refusing the token shows Sign In Again; the Node keeps the logical mailbox.
    func testSignInAgainGivesTheNodeANewMicrosoftSignIn() async throws {
        let node = MoveTestNode(identities: ["pat@contoso.example"], states: [.authenticationRequired], providerKind: "generic", microsoftClientID: Self.nodeMicrosoftClient)
        let signIns = SignInLog()
        let outcome = try await NodeAccountMove.signNodeInAgain(outlook, client: NodeSyncClient(sender: node), google: google(signIns: signIns), microsoft: microsoft(signIns: signIns))
        XCTAssertEqual(outcome, .credentialReplaced)
        let authorizations = await node.microsoftAuthorizations
        XCTAssertEqual(authorizations.map(\.logicalMailboxID), [MoveTestNode.logical(0)])
    }

    func testBlockedConsentReadsTheTenantFromTheErrorURI() {
        let blocked = MicrosoftConsentBlocked.classify(
            error: "invalid_client", description: "AADSTS65001: The user or administrator has not consented.",
            errorURI: "https://login.microsoftonline.com/error?code=65001&tid=11111111-2222-3333-4444-555555555555")
        XCTAssertEqual(blocked, MicrosoftConsentBlocked(tenant: "11111111-2222-3333-4444-555555555555"))
        XCTAssertEqual(MicrosoftConsentBlocked.classify(error: "consent_required", description: nil, errorURI: nil), MicrosoftConsentBlocked(tenant: nil))
        XCTAssertEqual(MicrosoftConsentBlocked.classify(error: "access_denied", description: "AADSTS90094: admin approval", errorURI: nil), MicrosoftConsentBlocked(tenant: nil))
        XCTAssertNil(MicrosoftConsentBlocked.classify(error: "access_denied", description: "The user declined.", errorURI: nil))
    }

    private func google(signIns: SignInLog) -> NodeAccountMove.GoogleSignIn {
        NodeAccountMove.GoogleSignIn(clientID: { "node-desktop.apps.googleusercontent.com" }) { clientID, hint in
            await signIns.record(clientID: clientID, hint: hint)
            return GmailAuthorizationCode(code: "4/one-time", verifier: String(repeating: "v", count: 43),
                                          redirectURI: "http://127.0.0.1:52100/oauth/mail/google")
        }
    }

    private var gmail: Account { account(email: "pat@gmail.com", imapHost: "imap.gmail.com") }

    /// A Gmail account signs in to Google with the Node's own client, and the Node redeems the code.
    func testAGmailAccountGivesTheNodeAGoogleSignInItRedeems() async throws {
        let node = MoveTestNode(identities: [])
        let signIns = SignInLog()
        let outcome = try await ensure(node, account: gmail, method: .googleOAuth, google: google(signIns: signIns))
        XCTAssertEqual(outcome, .imported)
        let recorded = await signIns.calls
        XCTAssertEqual(recorded.map(\.clientID), ["node-desktop.apps.googleusercontent.com"], "the Node's client, not the phone's")
        XCTAssertEqual(recorded.map(\.hint), ["pat@gmail.com"])
        let authorizations = await node.authorizations
        XCTAssertEqual(authorizations.map(\.authorizationCode), ["4/one-time"])
        XCTAssertEqual(authorizations.map(\.expectedProviderIdentity), ["pat@gmail.com"])
        XCTAssertEqual(authorizations.map(\.redirectURI), ["http://127.0.0.1:52100/oauth/mail/google"])
        let imports = await node.imports
        XCTAssertTrue(imports.isEmpty, "no password goes to the Node for Gmail")
    }

    func testAGmailMoveIsRefusedByNameWhenTheNodeOrGoogleSaysNo() async {
        let noClient = MoveTestNode(identities: [], googleAuthorize: false)
        let refusedNoClient = await failure { try await self.ensure(noClient, account: self.gmail, method: .googleOAuth, google: self.google(signIns: SignInLog())) }
        XCTAssertEqual(refusedNoClient, .nodeCannotImport)
        let refusedByGoogle = MoveTestNode(identities: [], authorizeAnswer: .unauthorized)
        let refused = await failure { try await self.ensure(refusedByGoogle, account: self.gmail, method: .googleOAuth, google: self.google(signIns: SignInLog())) }
        XCTAssertEqual(refused, .googleSignInRefused)
    }

    /// The Node answers "unavailable" when it can't reach the provider (no DNS, no route):
    /// the move names that instead of a generic failure.
    func testANodeThatCannotReachTheProviderSaysSo() async {
        let imap = MoveTestNode(identities: [], importAnswer: .unavailable)
        let refusedIMAP = await failure { try await self.ensure(imap) }
        XCTAssertEqual(refusedIMAP, .providerUnreachable)
        let google = MoveTestNode(identities: [], authorizeAnswer: .unavailable)
        let refusedGoogle = await failure { try await self.ensure(google, account: self.gmail, method: .googleOAuth, google: self.google(signIns: SignInLog())) }
        XCTAssertEqual(refusedGoogle, .providerUnreachable)
    }

    /// A Node at its mailbox cap refuses the next account by reason, and the app names the
    /// cap the Node's mail capabilities report, on every way into the Node.
    func testMailboxLimitShowsTheCount() async {
        let refusal = (status: 409, category: NodeSyncProblem.conflict, reason: NodeSyncProblemReason.mailboxLimitReached)
        let imap = MoveTestNode(identities: [], importAnswer: .reasoned(status: refusal.status, category: refusal.category, reason: refusal.reason), mailboxLimit: 10)
        let refusedIMAP = await failure { try await self.ensure(imap) }
        XCTAssertEqual(refusedIMAP, .mailboxLimitReached(limit: 10))
        let google = MoveTestNode(identities: [], authorizeAnswer: .reasoned(status: refusal.status, category: refusal.category, reason: refusal.reason), mailboxLimit: 3)
        let refusedGoogle = await failure { try await self.ensure(google, account: self.gmail, method: .googleOAuth, google: self.google(signIns: SignInLog())) }
        XCTAssertEqual(refusedGoogle, .mailboxLimitReached(limit: 3))
        // A Node that names no cap still refuses in plain words.
        let unnamed = MoveTestNode(identities: [], importAnswer: .reasoned(status: refusal.status, category: refusal.category, reason: refusal.reason))
        let refusedUnnamed = await failure { try await self.ensure(unnamed) }
        XCTAssertEqual(refusedUnnamed, .mailboxLimitReached(limit: nil))

        XCTAssertEqual(NodeAccountMoveMessages.message(for: NodeAccountMove.Failure.mailboxLimitReached(limit: 10), wording: .hosted),
                       "Plainpost Sync holds up to 10 email accounts.")
        XCTAssertEqual(NodeAccountMoveMessages.message(for: NodeAccountMove.Failure.mailboxLimitReached(limit: 10), wording: .selfHost),
                       "Your own server holds up to 10 email accounts.")
        XCTAssertEqual(NodeAccountMoveMessages.message(for: NodeAccountMove.Failure.mailboxLimitReached(limit: nil), wording: .hosted),
                       "Plainpost Sync can’t hold any more email accounts.")
        XCTAssertFalse(NodeAccountSwitchDiagnosis.isTransient(NodeAccountMove.Failure.mailboxLimitReached(limit: 10)), "waiting doesn't make room")
    }

    /// What the Node says went wrong names the cause: a refused password, a request or limit
    /// the Node can't take, an import already running, or a reason only a newer app knows.
    func testANodeProblemDuringTheImportIsNamedByWhatHappened() async {
        let password = MoveTestNode(identities: [], importAnswer: .problem(status: 403, category: "unauthorized"))
        let refusedPassword = await failure { try await self.ensure(password) }
        XCTAssertEqual(refusedPassword, .providerSignInRefused)
        let limited = MoveTestNode(identities: [], importAnswer: .problem(status: 400, category: "invalid_request"))
        let refusedLimit = await failure { try await self.ensure(limited) }
        XCTAssertEqual(refusedLimit, .nodeRefusedAccount, "a resource limit isn't a password problem")
        let busy = MoveTestNode(identities: [], importAnswer: .problem(status: 409, category: "conflict"))
        let refusedBusy = await failure { try await self.ensure(busy) }
        XCTAssertEqual(refusedBusy, .nodeBusyWithAccount)
        let newer = MoveTestNode(identities: [], importAnswer: .problem(status: 429, category: "rate_limited"))
        do {
            _ = try await ensure(newer)
            XCTFail("an unknown problem is a failure")
        } catch {
            XCTAssertEqual(error as? NodeSyncClientError, .problem(.unknown))
        }
    }

    /// The Node names why the provider failed: the move says that, not a generic failure.
    func testAReasonTheNodeGivesIsNamed() async {
        let dns = MoveTestNode(identities: [], importAnswer: .reasoned(status: 503, category: .unavailable, reason: .providerDNS))
        let refusedDNS = await failure { try await self.ensure(dns) }
        XCTAssertEqual(refusedDNS, .providerProblem(.providerDNS))
        let tls = MoveTestNode(identities: [], importAnswer: .reasoned(status: 400, category: .invalidRequest, reason: .providerTLS))
        let refusedTLS = await failure { try await self.ensure(tls) }
        XCTAssertEqual(refusedTLS, .providerProblem(.providerTLS))
        let password = MoveTestNode(identities: [], importAnswer: .reasoned(status: 403, category: .unauthorized, reason: .providerAuthentication))
        let refusedPassword = await failure { try await self.ensure(password) }
        XCTAssertEqual(refusedPassword, .providerSignInRefused)
        let unconfigured = MoveTestNode(identities: [], authorizeAnswer: .reasoned(status: 503, category: .unavailable, reason: .nodeMisconfigured))
        let refusedUnconfigured = await failure { try await self.ensure(unconfigured, account: self.gmail, method: .googleOAuth, google: self.google(signIns: SignInLog())) }
        XCTAssertEqual(refusedUnconfigured, .providerProblem(.nodeMisconfigured))
        let google = MoveTestNode(identities: [], authorizeAnswer: .reasoned(status: 403, category: .unauthorized, reason: .providerAuthentication))
        let refusedGoogle = await failure { try await self.ensure(google, account: self.gmail, method: .googleOAuth, google: self.google(signIns: SignInLog())) }
        XCTAssertEqual(refusedGoogle, .googleSignInRefused)
        // A reason only a newer app knows says what the category means.
        let newer = MoveTestNode(identities: [], importAnswer: .raw(status: 503, body: #"{"category":"unavailable","kind":"node-sync.problem.v1","reason":"provider_on_fire"}"#))
        let refusedNewer = await failure { try await self.ensure(newer) }
        XCTAssertEqual(refusedNewer, .providerUnreachable)
    }

    /// A hosted Node that doesn't offer Gmail OAuth refuses its Google capabilities by
    /// reason: the move says so plainly, and never opens a Google sign-in it can't use.
    func testGmailOAuthRefusedByAHostedNodeSaysSo() async throws {
        let node = MoveTestNode(identities: [], googleCapabilitiesProblem: (status: 403, category: .invalidRequest, reason: .providerMethodUnavailable))
        let signIns = SignInLog()
        do {
            _ = try await ensure(node, account: gmail, method: .googleOAuth, google: google(signIns: signIns))
            XCTFail("a hosted Node without Gmail OAuth refuses the move")
        } catch {
            XCTAssertEqual(error as? NodeSyncClientError, .problem(.invalidRequest, reason: .providerMethodUnavailable))
            XCTAssertEqual(NodeAccountMoveMessages.message(for: error), "This account can’t use Plainpost Sync yet.")
            XCTAssertEqual(NodeAccountMoveMessages.message(for: error, email: "pat@gmail.com"), "This account can’t use Plainpost Sync yet.")
        }
        let recorded = await signIns.calls
        XCTAssertTrue(recorded.isEmpty, "the Google sign-in never started")
        let authorizations = await node.authorizations
        XCTAssertTrue(authorizations.isEmpty)
    }

    // MARK: - A hosted Node: Gmail with an app password

    private func hostedNode(identities: [String] = [], states: [NodeSyncMailAccountState] = [.ready],
                            answer: MoveTestNode.PasswordAnswer = .created) -> MoveTestNode {
        MoveTestNode(identities: identities, states: states, googleCapabilitiesProblem: (status: 403, category: .invalidRequest, reason: .providerMethodUnavailable),
                     features: [NodeSyncCapabilities.gmailAppPassword], gmailPasswordAnswer: answer)
    }

    func testAHostedNodeAsksGmailForAnAppPassword() async throws {
        let node = hostedNode()
        let method = try await NodeAccountMove.gmailMethod(client: NodeSyncClient(sender: node))
        XCTAssertEqual(method, .appPassword)
        XCTAssertEqual(NodeAccountMove.requirement(account: gmail, method: .password, gmail: method), .appPassword)
        XCTAssertEqual(NodeAccountMove.requirement(account: gmail, method: .googleOAuth, gmail: method), .appPassword)
        XCTAssertEqual(NodeAccountMove.requirement(account: account(), method: .password, gmail: method), .password)
        let signIns = SignInLog()
        let refused = await failure { try await self.ensure(node, account: self.gmail, method: .googleOAuth, google: self.google(signIns: signIns)) }
        XCTAssertEqual(refused, .appPasswordRequired)
        XCTAssertEqual(NodeAccountMoveMessages.message(for: NodeAccountMove.Failure.appPasswordRequired, email: "pat@gmail.com"),
                       "pat@gmail.com needs a Gmail app password. Use Finish connecting accounts.")
        let recorded = await signIns.calls
        XCTAssertTrue(recorded.isEmpty, "no Google sign-in")
        let imports = await node.gmailPasswordImports
        XCTAssertTrue(imports.isEmpty)
    }

    func testAGmailAppPasswordIsImportedUnderTheAccountsRoles() async throws {
        let node = hostedNode()
        let outcome = try await ensure(node, account: gmail, method: .password, appPassword: "abcdefghijklmnop")
        XCTAssertEqual(outcome, .imported)
        let imports = await node.gmailPasswordImports
        XCTAssertEqual(imports.count, 1)
        XCTAssertEqual(imports.first?.expectedProviderIdentity, "pat@gmail.com")
        XCTAssertEqual(imports.first?.password, "abcdefghijklmnop")
        XCTAssertEqual(imports.first?.roles, try NodeSyncMailboxRolePaths(archive: "Archive", drafts: "Drafts", inbox: "INBOX", sent: "Sent", trash: "Trash"))
        let imapImports = await node.imports
        XCTAssertTrue(imapImports.isEmpty)
    }

    func testGoogleRefusingTheAppPasswordIsNamed() async {
        let node = hostedNode(answer: .unauthorized)
        let refused = await failure { try await self.ensure(node, account: self.gmail, method: .password, appPassword: "abcdefghijklmnop") }
        XCTAssertEqual(refused, .appPasswordRejected)
        XCTAssertEqual(NodeAccountMoveMessages.message(for: NodeAccountMove.Failure.appPasswordRejected), "Google didn’t accept that password.")
        let reasoned = hostedNode(answer: .reasoned(status: 403, category: .unauthorized, reason: .providerAuthentication))
        let again = await failure { try await self.ensure(reasoned, account: self.gmail, method: .password, appPassword: "abcdefghijklmnop") }
        XCTAssertEqual(again, .appPasswordRejected)
    }

    func testAnAppPasswordThatIsNotSixteenLettersIsRefusedBeforeSending() async {
        let node = hostedNode()
        let refused = await failure { try await self.ensure(node, account: self.gmail, method: .password, appPassword: "abcd") }
        XCTAssertEqual(refused, .appPasswordInvalid)
        XCTAssertEqual(NodeAccountMoveMessages.message(for: NodeAccountMove.Failure.appPasswordInvalid), "An app password is 16 letters.")
        let imports = await node.gmailPasswordImports
        XCTAssertTrue(imports.isEmpty, "nothing was sent")
        let spaced = try? await ensure(hostedNode(), account: gmail, method: .password, appPassword: "abcd efgh ijkl mnop")
        XCTAssertEqual(spaced, .imported, "Google shows the password in groups of four")
    }

    func testAGmailAccountTheNodeCantSignInToGetsTheAppPasswordUnderItsOwnMailbox() async throws {
        let node = hostedNode(identities: ["pat@gmail.com"], states: [.authenticationRequired])
        let outcome = try await ensure(node, account: gmail, method: .password, appPassword: "abcdefghijklmnop")
        XCTAssertEqual(outcome, .credentialReplaced)
        let imports = await node.gmailPasswordImports
        XCTAssertEqual(imports.map(\.logicalMailboxID), [MoveTestNode.logical(0)])
    }

    func testAnOlderBuildsGmailMoveOnAHostedNodeWithoutAppPasswordsSaysItCantYet() async {
        let node = MoveTestNode(identities: [], googleCapabilitiesProblem: (status: 403, category: .invalidRequest, reason: .providerMethodUnavailable))
        do {
            _ = try await ensure(node, account: gmail, method: .password, appPassword: "abcdefghijklmnop")
            XCTFail("refused")
        } catch {
            XCTAssertEqual(error as? NodeSyncClientError, .problem(.invalidRequest, reason: .providerMethodUnavailable))
            XCTAssertEqual(NodeAccountMoveMessages.message(for: error), "This account can’t use Plainpost Sync yet.")
        }
    }

    /// Every Node that lists Gmail app passwords takes one, even one that still offers Google
    /// sign-in (issue #50): the move reads the feature list first and never opens Google's
    /// sign-in for Gmail mail.
    func testANodeThatTakesAppPasswordsNeverOpensGoogleSignInForGmail() async throws {
        let node = MoveTestNode(identities: [], features: [NodeSyncCapabilities.gmailAppPassword])
        let method = try await NodeAccountMove.gmailMethod(client: NodeSyncClient(sender: node))
        XCTAssertEqual(method, .appPassword)
        let probes = await node.requests
        XCTAssertEqual(probes, ["GET /v1/capabilities"], "the Google capabilities aren't read")
        let signIns = SignInLog()
        let outcome = try await ensure(node, account: gmail, method: .googleOAuth, google: google(signIns: signIns), appPassword: "abcdefghijklmnop")
        XCTAssertEqual(outcome, .imported)
        let recorded = await signIns.calls
        XCTAssertTrue(recorded.isEmpty, "no Google sign-in")
        let passwordImports = await node.gmailPasswordImports
        XCTAssertEqual(passwordImports.map(\.password), ["abcdefghijklmnop"])
        let authorizations = await node.authorizations
        XCTAssertTrue(authorizations.isEmpty)
    }

    /// An older Node without Gmail app passwords keeps the Google sign-in it offers.
    func testAnOlderNodeWithoutAppPasswordsStaysOnGoogleSignIn() async throws {
        let node = MoveTestNode(identities: [])
        let method = try await NodeAccountMove.gmailMethod(client: NodeSyncClient(sender: node))
        XCTAssertEqual(method, .googleSignIn)
    }

    // MARK: Gmail's saved app password, and keeping an entered one

    /// A Gmail account on an app password here sends the one it has, as an IMAP account sends its
    /// saved password: no prompt, and nothing new to keep. An account the Node can't sign in to
    /// gets it under its own logical mailbox.
    func testAGmailAccountOnAnAppPasswordSendsItsSavedOne() async throws {
        let node = hostedNode()
        let kept = KeptPasswords()
        let saved = try await vault(imap: "abcd efgh ijkl mnop")
        let outcome = try await ensure(node, account: gmail, method: .password, vault: saved, keep: kept.keep)
        XCTAssertEqual(outcome, .imported)
        let imports = await node.gmailPasswordImports
        XCTAssertEqual(imports.map(\.password), ["abcdefghijklmnop"])
        XCTAssertEqual(imports.map(\.expectedProviderIdentity), ["pat@gmail.com"])
        let keptPasswords = await kept.passwords
        XCTAssertTrue(keptPasswords.isEmpty, "this device's own password already")

        let stale = hostedNode(identities: ["pat@gmail.com"], states: [.authenticationRequired])
        let replaced = try await ensure(stale, account: gmail, method: .password, vault: saved)
        XCTAssertEqual(replaced, .credentialReplaced)
        let staleImports = await stale.gmailPasswordImports
        XCTAssertEqual(staleImports.map(\.logicalMailboxID), [MoveTestNode.logical(0)])
    }

    /// No usable app password here (none saved, one that isn't Google's 16 letters, or an account
    /// still signed in with Google): the move asks for one and sends nothing.
    func testAGmailAccountWithoutAUsableAppPasswordAsksForOne() async throws {
        for (saved, method) in [(nil, AccountAuthenticationMethod.password), ("hunter2", .password), ("abcdefghijklmnop", .googleOAuth)] {
            let node = hostedNode()
            let credentials = try await vault(imap: saved)
            let refused = await failure { try await self.ensure(node, account: self.gmail, method: method, vault: credentials) }
            XCTAssertEqual(refused, .appPasswordRequired, "\(String(describing: saved)) \(method)")
            let imports = await node.gmailPasswordImports
            XCTAssertTrue(imports.isEmpty)
        }
    }

    /// An app password the user entered is kept on this device once the Node took it, without
    /// its spaces, also for an account this device knows no servers for (learned from the Node:
    /// the keep gives it Gmail's, #102); one Google refused is not.
    func testAnEnteredAppPasswordIsKeptOnceTheNodeTookIt() async throws {
        let kept = KeptPasswords()
        _ = try await ensure(hostedNode(), account: gmail, method: .googleOAuth, appPassword: "abcd efgh ijkl mnop", keep: kept.keep)
        let keptPasswords = await kept.passwords
        XCTAssertEqual(keptPasswords, ["abcdefghijklmnop"])

        let refusedKeep = KeptPasswords()
        let refused = await failure {
            try await self.ensure(self.hostedNode(answer: .unauthorized), account: self.gmail, method: .googleOAuth,
                                  appPassword: "abcdefghijklmnop", keep: refusedKeep.keep)
        }
        XCTAssertEqual(refused, .appPasswordRejected)
        let refusedPasswords = await refusedKeep.passwords
        XCTAssertTrue(refusedPasswords.isEmpty)

        let nodeOnly = Account(id: AccountID("pat"), displayName: "Pat", email: EmailAddress("pat@gmail.com"), imapHost: "", smtpHost: "")
        let unknownKeep = KeptPasswords()
        _ = try await ensure(hostedNode(), account: nodeOnly, method: .googleOAuth, appPassword: "abcdefghijklmnop", keep: unknownKeep.keep)
        let unknownPasswords = await unknownKeep.passwords
        XCTAssertEqual(unknownPasswords, ["abcdefghijklmnop"], "kept with Gmail's servers")
    }

    /// A keep that fails (a locked vault) leaves the Node's import as it is, and says so (#102): the
    /// failure carries the move's outcome, so the move goes on, and the words both apps show.
    func testAKeepThatFailsCarriesTheMovesOutcomeAndSaysWhy() async throws {
        do {
            _ = try await ensure(hostedNode(), account: gmail, method: .googleOAuth, appPassword: "abcdefghijklmnop",
                                 keep: { _ in throw CredentialVaultError.locked })
            XCTFail("a keep that failed was only logged")
        } catch let failure as NodeAccountMove.NotKeptHere {
            XCTAssertEqual(failure.outcome, .imported, "the Node's import stands")
            XCTAssertTrue(failure.message.contains("couldn’t keep the app password for pat@gmail.com"), failure.message)
            XCTAssertTrue(failure.message.hasSuffix("Unlock Plainpost, then use the app password again."), failure.message)
        }
        let refused = NodeAccountMoveMessages.notKeptHere(
            email: "pat@gmail.com", reason: PlainpostError.validationFailed("Enter the same 16-character Google App Password for incoming and outgoing mail."))
        XCTAssertTrue(refused.hasSuffix("Enter the same 16-character Google App Password for incoming and outgoing mail."), refused)
    }

    /// Sign In Again for a Gmail account this device knows only through the Node (no servers here): the
    /// Node takes the app password and the keep runs (it fills Gmail's servers, #102); a keep that fails
    /// surfaces with the Node's outcome.
    func testSignInAgainKeepsTheAppPasswordOfANodeOnlyGmailAccount() async throws {
        let nodeOnly = Account(id: AccountID("pat"), displayName: "Pat", email: EmailAddress("pat@gmail.com"), imapHost: "", smtpHost: "")
        let node = MoveTestNode(identities: ["pat@gmail.com"], states: [.authenticationRequired], providerKind: "gmail",
                                features: [NodeSyncCapabilities.gmailAppPassword])
        let kept = KeptPasswords()
        let outcome = try await NodeAccountMove.signNodeInAgain(
            nodeOnly, mailboxes: mailboxes(), client: NodeSyncClient(sender: node),
            appPassword: "abcd efgh ijkl mnop", keepAppPassword: kept.keep)
        XCTAssertEqual(outcome, .credentialReplaced)
        let keptPasswords = await kept.passwords
        XCTAssertEqual(keptPasswords, ["abcdefghijklmnop"])

        let again = MoveTestNode(identities: ["pat@gmail.com"], states: [.authenticationRequired], providerKind: "gmail",
                                 features: [NodeSyncCapabilities.gmailAppPassword])
        do {
            _ = try await NodeAccountMove.signNodeInAgain(
                nodeOnly, mailboxes: mailboxes(), client: NodeSyncClient(sender: again),
                appPassword: "abcdefghijklmnop", keepAppPassword: { _ in throw PlainpostError.validationFailed("refused") })
            XCTFail("a keep that failed was only logged")
        } catch let failure as NodeAccountMove.NotKeptHere {
            XCTAssertEqual(failure.outcome, .credentialReplaced)
        }
    }

    // The hosts' keep (`NodeAccountMove.keepAppPassword`) is the core registry's `UpdateAccount`:
    // GoogleAppPasswordSwitchServiceTests (PlainpostUITests) covers it on the registry stand-in.

    /// The Node holds this Gmail address as another account: the message says so, not "a
    /// different sign-in" (a Google sign-in on the same account switches in place).
    func testAGmailAccountTheNodeHoldsAsAnotherAccountIsNamed() async {
        let node = hostedNode(answer: .reasoned(status: 409, category: .conflict, reason: .providerSignInMismatch))
        let refused = await failure { try await self.ensure(node, account: self.gmail, method: .password, appPassword: "abcdefghijklmnop") }
        XCTAssertEqual(refused, .providerProblem(.providerSignInMismatch))
        XCTAssertEqual(NodeAccountMoveMessages.message(for: NodeAccountMove.Failure.providerProblem(.providerSignInMismatch), email: "pat@gmail.com"),
                       NodeSyncProblemReason.providerSignInMismatch.plainMessage)
        XCTAssertTrue(NodeSyncProblemReason.providerSignInMismatch.plainMessage?.contains("as a separate account") == true)
    }

    func testHostedCapabilityNames() {
        XCTAssertEqual(NodeSyncCapabilities.gmailAppPassword, "gmail_app_password.v1")
        XCTAssertEqual(NodeSyncCapabilities.hosted, "hosted.v1")
        XCTAssertEqual(NodeSyncCapabilities.dataExport, "data_export.v1")
        XCTAssertEqual(NodeSyncCapabilities.eraseAuthorization, "erase_authorization.v1")
        XCTAssertEqual(NodeSyncCapabilities.eraseSchedule, "erase_schedule.v1")
    }

    // MARK: - Replacing the credential of an account the Node can't sign in to

    /// The Node serves the account but can't sign in to it: the saved password goes to it
    /// under the account's existing logical mailbox, never a new one, and the Node replaces
    /// the credential.
    func testAPasswordAccountTheNodeCantSignInToGetsItsSavedPasswordUnderItsOwnMailbox() async throws {
        let node = MoveTestNode(identities: ["pat@example.test"], states: [.authenticationRequired])
        let outcome = try await ensure(node)
        XCTAssertEqual(outcome, .credentialReplaced)
        let imports = await node.imports
        XCTAssertEqual(imports.map(\.logicalMailboxID), [MoveTestNode.logical(0)], "the existing logical mailbox, not \(logicalMailboxID)")
        XCTAssertEqual(imports.map(\.password), ["secret"])
        XCTAssertEqual(imports.map(\.expectedProviderIdentity), ["pat@example.test"])
        let identities = await node.identities
        XCTAssertEqual(identities, ["pat@example.test"], "still one account")
        try await NodeAccountMove.waitUntilReady(identity: "pat@example.test", client: NodeSyncClient(sender: node), attempts: 1, pause: {})
    }

    func testAGmailAccountTheNodeCantSignInToGoesThroughGoogleUnderItsOwnMailbox() async throws {
        let node = MoveTestNode(identities: ["pat@gmail.com"], states: [.authenticationRequired])
        let signIns = SignInLog()
        let outcome = try await ensure(node, account: gmail, method: .googleOAuth, google: google(signIns: signIns))
        XCTAssertEqual(outcome, .credentialReplaced)
        let recorded = await signIns.calls
        XCTAssertEqual(recorded.map(\.hint), ["pat@gmail.com"])
        let authorizations = await node.authorizations
        XCTAssertEqual(authorizations.map(\.logicalMailboxID), [MoveTestNode.logical(0)])
        XCTAssertEqual(authorizations.map(\.expectedProviderIdentity), ["pat@gmail.com"])
        let imports = await node.imports
        XCTAssertTrue(imports.isEmpty, "no password goes to the Node for Gmail")
        // Without a Google sign-in to offer, the move says one is needed.
        let again = MoveTestNode(identities: ["pat@gmail.com"], states: [.authenticationRequired])
        let refused = await failure { try await self.ensure(again, account: self.gmail, method: .googleOAuth) }
        XCTAssertEqual(refused, .googleSignInRequired)
    }

    func testAnAccountTheNodeCanSignInToIsLeftAsItIs() async throws {
        for state in [NodeSyncMailAccountState.ready, .degraded, .unknown] {
            let node = MoveTestNode(identities: ["pat@example.test"], states: [state])
            let outcome = try await ensure(node)
            XCTAssertEqual(outcome, .alreadyOnNode, "\(state)")
            let imports = await node.imports
            XCTAssertTrue(imports.isEmpty, "\(state)")
        }
    }

    /// The Node refuses the new password too: the move names that.
    func testAReplacementTheMailServerRefusesIsNamed() async {
        let node = MoveTestNode(identities: ["pat@example.test"], importAnswer: .reasoned(status: 403, category: .unauthorized, reason: .providerAuthentication),
                                states: [.authenticationRequired])
        let refused = await failure { try await self.ensure(node) }
        XCTAssertEqual(refused, .providerSignInRefused)
        let imports = await node.imports
        XCTAssertEqual(imports.map(\.logicalMailboxID), [MoveTestNode.logical(0)])
    }

    // MARK: - Sign In Again for an account already on the Node

    /// The Node's Google grant for a Gmail account it serves expired: a Google sign-in with
    /// the Node's client goes to the Node under the account's own logical mailbox, for its
    /// address, so the Node replaces the credential (and clears the sign-in block).
    func testSignInAgainGivesTheNodeANewGoogleSignInUnderTheAccountsOwnMailbox() async throws {
        let node = MoveTestNode(identities: ["pat@gmail.com"], states: [.authenticationRequired], providerKind: "gmail")
        let signIns = SignInLog()
        let outcome = try await NodeAccountMove.signNodeInAgain(gmail, client: NodeSyncClient(sender: node), google: google(signIns: signIns))
        XCTAssertEqual(outcome, .credentialReplaced)
        let recorded = await signIns.calls
        XCTAssertEqual(recorded.map(\.hint), ["pat@gmail.com"], "Google's sign-in starts at the account's address")
        XCTAssertEqual(recorded.map(\.clientID), ["node-desktop.apps.googleusercontent.com"])
        let authorizations = await node.authorizations
        XCTAssertEqual(authorizations.map(\.logicalMailboxID), [MoveTestNode.logical(0)], "never a new logical mailbox")
        XCTAssertEqual(authorizations.map(\.expectedProviderIdentity), ["pat@gmail.com"], "the Node checks the address")
        let imports = await node.imports
        XCTAssertTrue(imports.isEmpty)
    }

    /// Nothing to do, or nothing the app can do: no Google sign-in starts.
    func testSignInAgainLeavesAWorkingAccountAndRefusesWhatItCantFix() async throws {
        let ready = MoveTestNode(identities: ["pat@gmail.com"], states: [.ready], providerKind: "gmail")
        let signIns = SignInLog()
        let outcome = try await NodeAccountMove.signNodeInAgain(gmail, client: NodeSyncClient(sender: ready), google: google(signIns: signIns))
        XCTAssertEqual(outcome, .alreadyOnNode)

        let password = MoveTestNode(identities: ["pat@gmail.com"], states: [.authenticationRequired], providerKind: "generic")
        do {
            _ = try await NodeAccountMove.signNodeInAgain(gmail, client: NodeSyncClient(sender: password), google: google(signIns: signIns))
            XCTFail("a password account can't sign in again through Google")
        } catch {
            XCTAssertEqual(error as? NodeAccountMove.Failure, .signInAgainNeedsGmail)
        }

        let absent = MoveTestNode(identities: ["someone@gmail.com"], states: [.authenticationRequired], providerKind: "gmail")
        do {
            _ = try await NodeAccountMove.signNodeInAgain(gmail, client: NodeSyncClient(sender: absent), google: google(signIns: signIns))
            XCTFail("an account the Node doesn't list")
        } catch {
            XCTAssertEqual(error as? NodeAccountSwitch.Failure, .accountNotOnNode(email: "pat@gmail.com"))
        }
        let recorded = await signIns.calls
        XCTAssertTrue(recorded.isEmpty)
    }

    /// The Node refuses a sign-in to another Google account (as when Google refuses): the
    /// message names the account to choose.
    func testSignInAgainWithAnotherGoogleAccountIsRefusedByName() async {
        let node = MoveTestNode(identities: ["pat@gmail.com"],
                                authorizeAnswer: .reasoned(status: 403, category: .unauthorized, reason: .providerAuthentication),
                                states: [.authenticationRequired], providerKind: "gmail")
        do {
            _ = try await NodeAccountMove.signNodeInAgain(gmail, client: NodeSyncClient(sender: node), google: google(signIns: SignInLog()))
            XCTFail("refused")
        } catch {
            XCTAssertEqual(error as? NodeAccountMove.Failure, .googleSignInRefused)
            XCTAssertTrue(NodeAccountMoveMessages.message(for: error, email: "pat@gmail.com")
                .contains("choose pat@gmail.com in Google’s sign-in"))
        }
    }

    /// Sign In Again for a Gmail account on a Node that takes app passwords: the entered app
    /// password goes to the Node under the account's own logical mailbox (a Google-signed-in
    /// account switches in place), and is kept on this device. Without one it is asked for; no
    /// Google sign-in starts.
    func testSignInAgainGivesTheNodeAnAppPasswordUnderTheAccountsOwnMailbox() async throws {
        let node = MoveTestNode(identities: ["pat@gmail.com"], states: [.authenticationRequired], providerKind: "gmail",
                                features: [NodeSyncCapabilities.gmailAppPassword])
        let signIns = SignInLog()
        do {
            _ = try await NodeAccountMove.signNodeInAgain(gmail, mailboxes: mailboxes(), client: NodeSyncClient(sender: node),
                                                          google: google(signIns: signIns))
            XCTFail("an app password is needed")
        } catch {
            XCTAssertEqual(error as? NodeAccountMove.Failure, .appPasswordRequired)
        }
        let kept = KeptPasswords()
        let outcome = try await NodeAccountMove.signNodeInAgain(
            gmail, mailboxes: mailboxes(), client: NodeSyncClient(sender: node), google: google(signIns: signIns),
            appPassword: "abcd efgh ijkl mnop", keepAppPassword: kept.keep)
        XCTAssertEqual(outcome, .credentialReplaced)
        let imports = await node.gmailPasswordImports
        XCTAssertEqual(imports.map(\.logicalMailboxID), [MoveTestNode.logical(0)], "never a new logical mailbox")
        XCTAssertEqual(imports.map(\.expectedProviderIdentity), ["pat@gmail.com"])
        XCTAssertEqual(imports.map(\.password), ["abcdefghijklmnop"])
        XCTAssertEqual(imports.first?.roles, try NodeSyncMailboxRolePaths(archive: "Archive", drafts: "Drafts", inbox: "INBOX", sent: "Sent", trash: "Trash"))
        let keptPasswords = await kept.passwords
        XCTAssertEqual(keptPasswords, ["abcdefghijklmnop"])
        let recorded = await signIns.calls
        XCTAssertTrue(recorded.isEmpty, "no Google sign-in")
        let authorizations = await node.authorizations
        XCTAssertTrue(authorizations.isEmpty)
    }

    // MARK: - Waiting for the Node's first sync

    func testAStateANewerNodeReportsIsAProblemAtOnce() async {
        let node = MoveTestNode(identities: ["pat@example.test"], states: [.unknown])
        do {
            try await NodeAccountMove.waitUntilReady(identity: "pat@example.test", client: NodeSyncClient(sender: node), attempts: 3, pause: {})
            XCTFail("an unknown state isn't ready")
        } catch {
            XCTAssertEqual(error as? NodeAccountMove.Failure, .nodeAccountProblem)
        }
        let reads = await node.accountReads
        XCTAssertEqual(reads, 1, "waiting won't make the state known")
    }

    func testWaitingReturnsOnceTheNodesCopyIsReady() async throws {
        let node = MoveTestNode(identities: ["pat@example.test"], states: [.degraded, .degraded, .ready])
        try await NodeAccountMove.waitUntilReady(
            identity: "pat@example.test", client: NodeSyncClient(sender: node), attempts: 5, pause: {}
        )
        let reads = await node.accountReads
        XCTAssertEqual(reads, 3)
    }

    func testAFirstSyncStillRunningIsNamedAndASignInProblemAtOnce() async {
        let syncing = MoveTestNode(identities: ["pat@example.test"], states: [.degraded])
        do {
            try await NodeAccountMove.waitUntilReady(identity: "pat@example.test", client: NodeSyncClient(sender: syncing), attempts: 3, pause: {})
            XCTFail("still syncing")
        } catch {
            XCTAssertEqual(error as? NodeAccountMove.Failure, .nodeStillSyncing)
        }
        let signIn = MoveTestNode(identities: ["pat@example.test"], states: [.authenticationRequired])
        do {
            try await NodeAccountMove.waitUntilReady(identity: "pat@example.test", client: NodeSyncClient(sender: signIn), attempts: 3, pause: {})
            XCTFail("needs a sign-in")
        } catch {
            XCTAssertEqual(error as? NodeAccountMove.Failure, .nodeNeedsSignIn)
        }
        let reads = await signIn.accountReads
        XCTAssertEqual(reads, 1, "a sign-in problem doesn't wait")
    }

    func testNoSavedPasswordIsNamedBeforeAnythingIsSent() async throws {
        let node = MoveTestNode(identities: [])
        let empty = try await vault(imap: nil)
        let refused = await failure { try await self.ensure(node, vault: empty) }
        XCTAssertEqual(refused, .passwordMissing)
        let imports = await node.imports
        XCTAssertTrue(imports.isEmpty)
    }
}

/// A Node serving `identities`, answering the mail capabilities, account list and IMAP import.
private actor MoveTestNode: NodeSessionRequestSending {
    enum ImportAnswer {
        case created, conflictAfterAdding, identity(String), unavailable
        /// A problem with this status and category, written as a Node would, known or not.
        case problem(status: Int, category: String)
        /// A problem that says why the provider failed.
        case reasoned(status: Int, category: NodeSyncProblem, reason: NodeSyncProblemReason)
        /// Exactly these bytes, as a newer Node might write them.
        case raw(status: Int, body: String)
    }
    private(set) var identities: [String]
    enum AuthorizeAnswer {
        case created, unauthorized, unavailable
        case reasoned(status: Int, category: NodeSyncProblem, reason: NodeSyncProblemReason)
    }
    private(set) var imports: [NodeSyncIMAPProviderImportRequest] = []
    private(set) var authorizations: [NodeSyncGoogleAuthorizeRequest] = []
    private(set) var microsoftAuthorizations: [NodeSyncMicrosoftAuthorizeRequest] = []
    private let microsoftClientID: String?
    private let microsoftAnswer: AuthorizeAnswer
    private(set) var requests: [String] = []
    private(set) var gmailPasswordImports: [NodeSyncGmailPasswordImportRequest] = []
    enum PasswordAnswer { case created, unauthorized, reasoned(status: Int, category: NodeSyncProblem, reason: NodeSyncProblemReason) }
    private let features: [String]
    private let gmailPasswordAnswer: PasswordAnswer
    private let imapImport: Bool
    private let googleAuthorize: Bool
    private let importAnswer: ImportAnswer
    private let authorizeAnswer: AuthorizeAnswer
    /// A problem the Google capabilities read answers with instead of the capabilities.
    private let googleCapabilitiesProblem: (status: Int, category: NodeSyncProblem, reason: NodeSyncProblemReason)?

    /// The state each account read reports, in turn; the last one repeats.
    private var states: [NodeSyncMailAccountState]
    private(set) var accountReads = 0
    private let providerKind: String
    private let mailboxLimit: Int?

    init(identities: [String], imapImport: Bool = true, googleAuthorize: Bool = true,
         importAnswer: ImportAnswer = .created, authorizeAnswer: AuthorizeAnswer = .created,
         states: [NodeSyncMailAccountState] = [.ready], providerKind: String = "generic",
         googleCapabilitiesProblem: (status: Int, category: NodeSyncProblem, reason: NodeSyncProblemReason)? = nil,
         features: [String] = [], gmailPasswordAnswer: PasswordAnswer = .created,
         microsoftClientID: String? = nil, microsoftAnswer: AuthorizeAnswer = .created, mailboxLimit: Int? = nil) {
        self.mailboxLimit = mailboxLimit
        self.microsoftClientID = microsoftClientID
        self.microsoftAnswer = microsoftAnswer
        self.features = features
        self.gmailPasswordAnswer = gmailPasswordAnswer
        self.googleCapabilitiesProblem = googleCapabilitiesProblem
        self.providerKind = providerKind
        self.states = states
        self.identities = identities
        self.imapImport = imapImport
        self.googleAuthorize = googleAuthorize
        self.importAnswer = importAnswer
        self.authorizeAnswer = authorizeAnswer
    }

    func send(method: String, path: String, body: Data, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
        requests.append("\(method) \(path)")
        switch (method, path) {
        case ("GET", "/v1/mail/capabilities"):
            return try ok(NodeSyncMailModeCodec.encodeMailCapabilities(
                NodeSyncMailCapabilities(googleImport: false, imapImport: imapImport, mirrorCoordinates: true, multiAccount: true, mailboxLimit: mailboxLimit)))
        case ("GET", "/v1/capabilities"):
            return try ok(NodeSyncPlatformCodec.encodeCapabilities(NodeSyncCapabilities(features: features)))
        case ("POST", "/v1/mail/providers/gmail/password-import"):
            let request = try NodeSyncMailModeCodec.decodeGmailPasswordImportRequest(body)
            gmailPasswordImports.append(request)
            switch gmailPasswordAnswer {
            case .unauthorized:
                return NodeHTTPResponse(statusCode: 401, url: Self.url, headers: [:],
                                        body: try NodeSyncCodec.encodeProblem(NodeSyncProblemResult(category: .unauthorized)))
            case let .reasoned(status, category, reason):
                return NodeHTTPResponse(statusCode: status, url: Self.url, headers: [:],
                                        body: try NodeSyncCodec.encodeProblem(NodeSyncProblemResult(category: category, reason: reason)))
            case .created:
                return try provide(request.expectedProviderIdentity, logicalMailboxID: request.logicalMailboxID)
            }
        case ("GET", "/v1/mail/accounts"):
            accountReads += 1
            let state = states.count > 1 ? states.removeFirst() : states[0]
            let accounts = try identities.enumerated().map { index, identity in
                let logical = Self.logical(index)
                return try NodeSyncMailAccount(assignments: [
                    NodeSyncDiscoveredMailbox(displayName: "Inbox", logicalMailboxID: logical, mailboxHandle: "INBOX", role: "inbox", authorityEpoch: "1"),
                ], logicalMailboxID: logical, primary: index == 0, providerIdentity: identity, providerKind: providerKind,
                   state: state == .unknown ? .ready : state)
            }
            let listed = try NodeSyncMailModeCodec.encodeMailAccountsResult(
                NodeSyncMailAccountsResult(accounts: accounts, primaryState: accounts.isEmpty ? .none : .available))
            // `.unknown` stands for a state a newer Node reports.
            guard state == .unknown else { return ok(listed) }
            return ok(Data(String(decoding: listed, as: UTF8.self).replacingOccurrences(of: #""state":"ready""#, with: #""state":"paused""#).utf8))
        case ("POST", "/v1/mail/providers/imap/import"):
            let request = try NodeSyncMailModeCodec.decodeIMAPProviderImportRequest(body)
            imports.append(request)
            switch importAnswer {
            case let .problem(status, category):
                return NodeHTTPResponse(statusCode: status, url: Self.url, headers: [:],
                                        body: Data(#"{"category":"\#(category)","detail":{"code":"from-a-newer-node"},"kind":"node-sync.problem.v1"}"#.utf8))
            case .unavailable:
                return NodeHTTPResponse(statusCode: 503, url: Self.url, headers: [:],
                                        body: try NodeSyncCodec.encodeProblem(NodeSyncProblemResult(category: .unavailable)))
            case let .reasoned(status, category, reason):
                return NodeHTTPResponse(statusCode: status, url: Self.url, headers: [:],
                                        body: try NodeSyncCodec.encodeProblem(NodeSyncProblemResult(category: category, reason: reason)))
            case let .raw(status, body):
                return NodeHTTPResponse(statusCode: status, url: Self.url, headers: [:], body: Data(body.utf8))
            case .conflictAfterAdding:
                identities.append(request.expectedProviderIdentity)
                return NodeHTTPResponse(statusCode: 409, url: Self.url, headers: [:],
                                        body: try NodeSyncCodec.encodeProblem(NodeSyncProblemResult(category: .conflict)))
            case .created, .identity:
                let identity: String
                if case .identity(let other) = importAnswer { identity = other } else { identity = request.expectedProviderIdentity }
                return try provide(identity, logicalMailboxID: request.logicalMailboxID)
            }
        case ("GET", "/v1/mail/providers/google/capabilities"):
            if let problem = googleCapabilitiesProblem {
                return NodeHTTPResponse(statusCode: problem.status, url: Self.url, headers: [:],
                                        body: try NodeSyncCodec.encodeProblem(NodeSyncProblemResult(category: problem.category, reason: problem.reason)))
            }
            return try ok(NodeSyncMailModeCodec.encodeGoogleProviderCapabilities(NodeSyncGoogleProviderCapabilities(googleAuthorize: googleAuthorize)))
        case ("GET", "/v1/mail/providers/microsoft/capabilities"):
            return try ok(NodeSyncMailModeCodec.encodeMicrosoftProviderCapabilities(NodeSyncMicrosoftProviderCapabilities(
                authorize: microsoftClientID != nil, clientID: microsoftClientID, scopes: NodeSyncMicrosoftProviderCapabilities.consentScopes)))
        case ("POST", "/v1/mail/providers/microsoft/authorize"):
            let request = try NodeSyncMailModeCodec.decodeMicrosoftAuthorizeRequest(body)
            microsoftAuthorizations.append(request)
            if case let .reasoned(status, category, reason) = microsoftAnswer {
                return NodeHTTPResponse(statusCode: status, url: Self.url, headers: [:],
                                        body: try NodeSyncCodec.encodeProblem(NodeSyncProblemResult(category: category, reason: reason)))
            }
            return try provide(request.expectedProviderIdentity, logicalMailboxID: request.logicalMailboxID)
        case ("POST", "/v1/mail/providers/google/authorize"):
            let request = try NodeSyncMailModeCodec.decodeGoogleAuthorizeRequest(body)
            authorizations.append(request)
            if case .unavailable = authorizeAnswer {
                return NodeHTTPResponse(statusCode: 503, url: Self.url, headers: [:],
                                        body: try NodeSyncCodec.encodeProblem(NodeSyncProblemResult(category: .unavailable)))
            }
            if case .unauthorized = authorizeAnswer {
                return NodeHTTPResponse(statusCode: 403, url: Self.url, headers: [:],
                                        body: try NodeSyncCodec.encodeProblem(NodeSyncProblemResult(category: .unauthorized)))
            }
            if case let .reasoned(status, category, reason) = authorizeAnswer {
                return NodeHTTPResponse(statusCode: status, url: Self.url, headers: [:],
                                        body: try NodeSyncCodec.encodeProblem(NodeSyncProblemResult(category: category, reason: reason)))
            }
            return try provide(request.expectedProviderIdentity, logicalMailboxID: request.logicalMailboxID)
        default:
            return NodeHTTPResponse(statusCode: 404, url: Self.url, headers: [:], body: Data())
        }
    }

    /// The listed logical mailbox of the account at `index`.
    static func logical(_ index: Int) -> LogicalMailboxID { LogicalMailboxID(rawValue: Data(repeating: UInt8(index + 10), count: 32))! }

    /// As the Node does: a new identity is created; the same identity under its own logical
    /// mailbox gets the new credential (`replaced`); under another logical mailbox it conflicts.
    private func provide(_ identity: String, logicalMailboxID: LogicalMailboxID) throws -> NodeHTTPResponse {
        let state: NodeSyncProviderImportState
        if let index = identities.firstIndex(of: identity) {
            guard Self.logical(index) == logicalMailboxID else {
                return NodeHTTPResponse(statusCode: 409, url: Self.url, headers: [:],
                                        body: try NodeSyncCodec.encodeProblem(NodeSyncProblemResult(category: .conflict)))
            }
            state = .replaced
            states = [.ready]
        } else {
            identities.append(identity)
            state = .created
        }
        return try ok(NodeSyncMailModeCodec.encodeProviderImportResult(try NodeSyncProviderImportResult(
            assignments: [], logicalMailboxID: logicalMailboxID, providerIdentity: identity, state: state)))
    }

    private func ok(_ body: Data) -> NodeHTTPResponse { NodeHTTPResponse(statusCode: 200, url: Self.url, headers: [:], body: body) }
    private static let url = URL(string: "https://node.example.ts.net:443")!
}

private actor SignInLog {
    private(set) var calls: [(clientID: String, hint: String)] = []
    func record(clientID: String, hint: String) { calls.append((clientID, hint)) }
}

/// The app passwords a move kept on this device (`NodeAccountMove.KeepAppPassword`).
private actor KeptPasswords {
    private(set) var passwords: [String] = []
    private func add(_ password: String) { passwords.append(password) }
    nonisolated var keep: NodeAccountMove.KeepAppPassword { { [self] password in await self.add(password) } }
}
