import Foundation
import os
import PlainpostAccountProtocol
import PlainpostNodeTransport

private let hostedCentralLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "hosted-sync")

/// Hosted Plainpost Sync at Central (shared interfaces §4).
public protocol HostedCentralServing: HostedPurchaseCentral {
    func beginAppleSignIn(platform: AccountPlatform) async throws -> HostedSessionChallenge
    func finishAppleSignIn(challengeID: String, identityToken: String) async throws -> HostedSession
    /// Whether a session is stored. Sends nothing.
    func hasSession() async -> Bool
    /// The session, refreshed when it is within 60 s of expiry.
    func session() async throws -> HostedSession
    func status() async throws -> HostedStatus
    func redeemInvite(_ code: String) async throws -> HostedStatus
    func createTenant(clientRequestID: UUID) async throws -> HostedTenant
    func tenant(id: String) async throws -> HostedTenant
    /// `eraseAuthorization` is the Node's raw `node-account.erase-authorization.v1` bytes.
    func eraseTenant(id: String, eraseAuthorization: Data?, deletionOrder: NodeSignedDocumentV1?) async throws -> HostedTenant
    func accessAudit(tenantID: String) async throws -> HostedAccessAudit
    /// `POST …/start-over`; answered 202 with the scheduled tenant.
    func startOver(tenantID: String) async throws -> HostedTenant
    /// Forgets the session on this device. Sends nothing.
    func signOut() async
    /// Sends a code to the address; it stays unused until `verifyEmail`.
    func beginEmail(address: String) async throws -> HostedEmail
    func verifyEmail(code: String) async throws -> HostedEmail
    func deleteEmail() async throws
    /// A purchase through the App Store; Central binds it to this session's account.
    func registerApple(signedTransaction: String) async throws -> HostedStatus
    #if os(macOS)
    /// A fresh merchant address, on tap. iPhone has no way to these (§8.3).
    func webCheckout(product: String) async throws -> URL
    func webPortal() async throws -> URL
    #endif

    // Email and passkey sign-in (email-passkey sign-in design §7). A sign-in replaces the stored session; a link,
    // registration or removal answers the account's methods. `rate_limited` is `.refused(.rateLimited)` on these
    // routes, so the sheet can say "Too many tries".
    func beginEmailSignIn(platform: AccountPlatform, address: String) async throws -> HostedEmailSignInChallenge
    /// `createTicket` is a no-account answer's ticket: the finalize creates the account (Q6).
    func finishEmailSignIn(challengeID: String, code: String, createTicket: String?) async throws -> HostedEmailSignInResult
    func beginPasskeySignIn(platform: AccountPlatform) async throws -> HostedPasskeyRequestOptions
    func finishPasskeySignIn(challengeID: String, assertion: HostedPasskeyAssertion) async throws -> HostedSession
    func beginPasskeyRegistration() async throws -> HostedPasskeyCreationOptions
    func finishPasskeyRegistration(challengeID: String, registration: HostedPasskeyRegistration) async throws -> HostedSignInMethods
    func signInMethods() async throws -> HostedSignInMethods
    func beginEmailLink(platform: AccountPlatform, address: String) async throws -> HostedEmailSignInChallenge
    func finishEmailLink(challengeID: String, code: String) async throws -> HostedSignInMethods
    func beginAppleLink(platform: AccountPlatform) async throws -> HostedSessionChallenge
    func finishAppleLink(challengeID: String, identityToken: String) async throws -> HostedSignInMethods
    func removeIdentity(id: String) async throws -> HostedSignInMethods
    func removePasskey(id: String) async throws -> HostedSignInMethods
    /// A passkey still on its recovery hold goes (from a strong session).
    func cancelRecoveryHold(passkeyID: String) async throws -> HostedSignInMethods

    // A sign-in that replaces the stored session only when `requirement` holds (review B1): otherwise it throws
    // `HostedSessionMismatch` and the stored session stays. Nil requires nothing.
    func finishAppleSignIn(challengeID: String, identityToken: String, requiring requirement: HostedSessionRequirement?) async throws -> HostedSession
    func finishEmailSignIn(challengeID: String, code: String, createTicket: String?, requiring requirement: HostedSessionRequirement?) async throws -> HostedEmailSignInResult
    func finishPasskeySignIn(challengeID: String, assertion: HostedPasskeyAssertion, requiring requirement: HostedSessionRequirement?) async throws -> HostedSession
    /// The stored session, read without a refresh or a request; nil when none is stored. A change reads it when
    /// it starts, so a sign-in in its middle is bound to that account.
    func signedInSession() async -> HostedSession?
}

/// A Central with no mail sender, the default for a stand-in that has none.
public extension HostedCentralServing {
    func beginEmail(address: String) async throws -> HostedEmail { throw HostedCentralError.refused(.emailUnavailable) }
    func verifyEmail(code: String) async throws -> HostedEmail { throw HostedCentralError.refused(.emailUnavailable) }
    func deleteEmail() async throws { throw HostedCentralError.refused(.emailUnavailable) }
    func registerApple(signedTransaction: String) async throws -> HostedStatus { throw HostedCentralError.refused(.billingNotOffered) }
    #if os(macOS)
    func webCheckout(product: String) async throws -> URL { throw HostedCentralError.refused(.billingNotOffered) }
    func webPortal() async throws -> URL { throw HostedCentralError.refused(.billingNotOffered) }
    #endif
}

/// A Central without email and passkey sign-in, the default for a stand-in that has none (Central answers a
/// provider it doesn't offer `not_found`).
public extension HostedCentralServing {
    func beginEmailSignIn(platform: AccountPlatform, address: String) async throws -> HostedEmailSignInChallenge { throw HostedCentralError.refused(.notFound) }
    func finishEmailSignIn(challengeID: String, code: String, createTicket: String?) async throws -> HostedEmailSignInResult { throw HostedCentralError.refused(.notFound) }
    func beginPasskeySignIn(platform: AccountPlatform) async throws -> HostedPasskeyRequestOptions { throw HostedCentralError.refused(.notFound) }
    func finishPasskeySignIn(challengeID: String, assertion: HostedPasskeyAssertion) async throws -> HostedSession { throw HostedCentralError.refused(.notFound) }
    func beginPasskeyRegistration() async throws -> HostedPasskeyCreationOptions { throw HostedCentralError.refused(.notFound) }
    func finishPasskeyRegistration(challengeID: String, registration: HostedPasskeyRegistration) async throws -> HostedSignInMethods { throw HostedCentralError.refused(.notFound) }
    func signInMethods() async throws -> HostedSignInMethods { throw HostedCentralError.refused(.notFound) }
    func beginEmailLink(platform: AccountPlatform, address: String) async throws -> HostedEmailSignInChallenge { throw HostedCentralError.refused(.notFound) }
    func finishEmailLink(challengeID: String, code: String) async throws -> HostedSignInMethods { throw HostedCentralError.refused(.notFound) }
    func beginAppleLink(platform: AccountPlatform) async throws -> HostedSessionChallenge { throw HostedCentralError.refused(.notFound) }
    func finishAppleLink(challengeID: String, identityToken: String) async throws -> HostedSignInMethods { throw HostedCentralError.refused(.notFound) }
    func removeIdentity(id: String) async throws -> HostedSignInMethods { throw HostedCentralError.refused(.notFound) }
    func removePasskey(id: String) async throws -> HostedSignInMethods { throw HostedCentralError.refused(.notFound) }
    func cancelRecoveryHold(passkeyID: String) async throws -> HostedSignInMethods { throw HostedCentralError.refused(.notFound) }
}

/// A stand-in that stores nothing checks the requirement after its sign-in; `HostedCentralClient` checks it before
/// it saves the session.
public extension HostedCentralServing {
    func finishAppleSignIn(challengeID: String, identityToken: String, requiring requirement: HostedSessionRequirement?) async throws -> HostedSession {
        let session = try await finishAppleSignIn(challengeID: challengeID, identityToken: identityToken)
        try requirement?.check(session)
        return session
    }

    func finishEmailSignIn(challengeID: String, code: String, createTicket: String?, requiring requirement: HostedSessionRequirement?) async throws -> HostedEmailSignInResult {
        let result = try await finishEmailSignIn(challengeID: challengeID, code: code, createTicket: createTicket)
        if case .session(let session) = result { try requirement?.check(session) }
        return result
    }

    func finishPasskeySignIn(challengeID: String, assertion: HostedPasskeyAssertion, requiring requirement: HostedSessionRequirement?) async throws -> HostedSession {
        let session = try await finishPasskeySignIn(challengeID: challengeID, assertion: assertion)
        try requirement?.check(session)
        return session
    }

    func signedInSession() async -> HostedSession? {
        guard await hasSession() else { return nil }
        return try? await session()
    }
}

/// The app's hosted Central client. Every route except begin and finalize
/// carries `Authorization: PlainpostHosted <sessionToken>`. A session within
/// 60 s of expiry, or a request answered 401 `unauthenticated`, is refreshed
/// once; refresh is single-flight, and the rotated session is written to the
/// Keychain before its token is used (P1-3 Ruling 4). A refresh answered
/// `unauthenticated` clears the slot and asks for Sign in with Apple.
///
/// One instance per app process: single-flight refresh holds only inside one
/// actor, and two instances refreshing the same session would reuse a
/// refresh token, which Central treats as theft. The Mac service must never
/// construct one; the session lives in the app’s Keychain only.
public actor HostedCentralClient: HostedCentralServing {
    static let refreshMargin: TimeInterval = 60
    static let timeout: TimeInterval = 30

    private let origin: URL
    private let configured: Bool
    private let sessions: any HostedSessionStoring
    private let transport: any AccountHTTPTransport
    private let now: @Sendable () -> Date

    private var cached: HostedSession?
    /// A rotated session whose Keychain write failed: kept for this process
    /// and written again on the next call.
    private var unsaved: Data?
    private var refreshing: (id: UInt64, task: Task<HostedSession, Error>)?
    private var nextRefreshID: UInt64 = 0
    /// Bumped whenever the stored session is replaced from outside a refresh
    /// (sign-out, a refused refresh, a new Apple sign-in), so a refresh
    /// already in flight never writes its answer over that change.
    private var generation: UInt64 = 0
    /// Callers that joined a refresh already in flight (tests observe it).
    private(set) var refreshJoins = 0

    public init(origin: URL, sessions: any HostedSessionStoring, transport: any AccountHTTPTransport = URLSessionAccountHTTPTransport(), now: @escaping @Sendable () -> Date = Date.init) {
        self.origin = origin
        configured = CentralLinkWire.validOrigin(CentralLinkClient.originString(origin))
        self.sessions = sessions
        self.transport = transport
        self.now = now
    }

    // MARK: Sessions

    public func beginAppleSignIn(platform: AccountPlatform) async throws -> HostedSessionChallenge {
        guard platform == .ios || platform == .macos else { throw HostedCentralError.refused(.invalidRequest) }
        let response = try await send("POST", HostedSyncWire.sessionPath(provider: HostedSyncWire.providerApple, "begin"), route: "begin", body: HostedSyncWire.sessionBegin(platform: platform.rawValue), token: nil)
        return try HostedSyncWire.decodeChallenge(Self.body(response, expecting: 200, route: "begin"))
    }

    public func finishAppleSignIn(challengeID: String, identityToken: String) async throws -> HostedSession {
        try await finishAppleSignIn(challengeID: challengeID, identityToken: identityToken, requiring: nil)
    }

    public func finishAppleSignIn(challengeID: String, identityToken: String, requiring requirement: HostedSessionRequirement?) async throws -> HostedSession {
        let response = try await send("POST", HostedSyncWire.sessionPath(provider: HostedSyncWire.providerApple, "finalize"), route: "finalize", body: HostedSyncWire.sessionFinalize(challengeID: challengeID, identityToken: identityToken), token: nil)
        let body = try Self.body(response, expecting: 200, route: "finalize")
        let session = try HostedSyncWire.decodeSession(body)
        try adopt(session, document: body, requiring: requirement)
        return session
    }

    // MARK: Email and passkey sign-in

    public func beginEmailSignIn(platform: AccountPlatform, address: String) async throws -> HostedEmailSignInChallenge {
        let body = try HostedSyncWire.emailSignInBegin(platform: platform.rawValue, address: address)
        let response = try await send("POST", HostedSyncWire.sessionPath(provider: HostedSyncWire.providerEmail, "begin"), route: "email_sign_in_begin", body: body, token: nil)
        return try HostedSyncWire.decodeEmailSignInChallenge(Self.body(response, expecting: 200, route: "email_sign_in_begin", signIn: true))
    }

    public func finishEmailSignIn(challengeID: String, code: String, createTicket: String?) async throws -> HostedEmailSignInResult {
        try await finishEmailSignIn(challengeID: challengeID, code: code, createTicket: createTicket, requiring: nil)
    }

    public func finishEmailSignIn(challengeID: String, code: String, createTicket: String?, requiring requirement: HostedSessionRequirement?) async throws -> HostedEmailSignInResult {
        let body = try HostedSyncWire.emailSignInFinalize(challengeID: challengeID, code: code, create: createTicket)
        let response = try await send("POST", HostedSyncWire.sessionPath(provider: HostedSyncWire.providerEmail, "finalize"), route: "email_sign_in_finalize", body: body, token: nil)
        let answer = try Self.body(response, expecting: 200, route: "email_sign_in_finalize", signIn: true)
        let result = try HostedSyncWire.decodeEmailSignInResult(answer)
        if case .session(let session) = result { try adopt(session, document: answer, requiring: requirement) }
        return result
    }

    public func beginPasskeySignIn(platform: AccountPlatform) async throws -> HostedPasskeyRequestOptions {
        let body = try HostedSyncWire.passkeySignInBegin(platform: platform.rawValue)
        let response = try await send("POST", HostedSyncWire.sessionPath(provider: HostedSyncWire.providerPasskey, "begin"), route: "passkey_sign_in_begin", body: body, token: nil)
        return try HostedSyncWire.decodePasskeyRequestOptions(Self.body(response, expecting: 200, route: "passkey_sign_in_begin", signIn: true))
    }

    public func finishPasskeySignIn(challengeID: String, assertion: HostedPasskeyAssertion) async throws -> HostedSession {
        try await finishPasskeySignIn(challengeID: challengeID, assertion: assertion, requiring: nil)
    }

    public func finishPasskeySignIn(challengeID: String, assertion: HostedPasskeyAssertion, requiring requirement: HostedSessionRequirement?) async throws -> HostedSession {
        let body = try HostedSyncWire.passkeyAssertion(challengeID: challengeID, assertion)
        let response = try await send("POST", HostedSyncWire.sessionPath(provider: HostedSyncWire.providerPasskey, "finalize"), route: "passkey_sign_in_finalize", body: body, token: nil)
        let answer = try Self.body(response, expecting: 200, route: "passkey_sign_in_finalize", signIn: true)
        let session = try HostedSyncWire.decodeSession(answer)
        try adopt(session, document: answer, requiring: requirement)
        return session
    }

    public func beginPasskeyRegistration() async throws -> HostedPasskeyCreationOptions {
        try HostedSyncWire.decodePasskeyCreationOptions(await authorized("POST", HostedSyncWire.passkeysPath + "/begin", route: "passkey_register_begin", body: HostedSyncWire.passkeyRegistrationBegin, expecting: 200, signIn: true))
    }

    public func finishPasskeyRegistration(challengeID: String, registration: HostedPasskeyRegistration) async throws -> HostedSignInMethods {
        let body = try HostedSyncWire.passkeyRegistration(challengeID: challengeID, registration)
        return try HostedSyncWire.decodeSignInMethods(await authorized("POST", HostedSyncWire.passkeysPath + "/finalize", route: "passkey_register_finalize", body: body, expecting: 200, signIn: true))
    }

    public func signInMethods() async throws -> HostedSignInMethods {
        try HostedSyncWire.decodeSignInMethods(await authorized("GET", HostedSyncWire.signInMethodsPath, route: "sign_in_methods", body: nil, expecting: 200, signIn: true))
    }

    public func beginEmailLink(platform: AccountPlatform, address: String) async throws -> HostedEmailSignInChallenge {
        let body = try HostedSyncWire.emailSignInBegin(platform: platform.rawValue, address: address)
        return try HostedSyncWire.decodeEmailSignInChallenge(await authorized("POST", HostedSyncWire.identityLinkPath(provider: HostedSyncWire.providerEmail, "begin"), route: "email_link_begin", body: body, expecting: 200, signIn: true))
    }

    public func finishEmailLink(challengeID: String, code: String) async throws -> HostedSignInMethods {
        let body = try HostedSyncWire.emailSignInFinalize(challengeID: challengeID, code: code, create: nil)
        return try HostedSyncWire.decodeSignInMethods(await authorized("POST", HostedSyncWire.identityLinkPath(provider: HostedSyncWire.providerEmail, "finalize"), route: "email_link_finalize", body: body, expecting: 200, signIn: true))
    }

    public func beginAppleLink(platform: AccountPlatform) async throws -> HostedSessionChallenge {
        guard platform == .ios || platform == .macos else { throw HostedCentralError.refused(.invalidRequest) }
        return try HostedSyncWire.decodeChallenge(await authorized("POST", HostedSyncWire.identityLinkPath(provider: HostedSyncWire.providerApple, "begin"), route: "apple_link_begin", body: HostedSyncWire.sessionBegin(platform: platform.rawValue), expecting: 200, signIn: true))
    }

    public func finishAppleLink(challengeID: String, identityToken: String) async throws -> HostedSignInMethods {
        try HostedSyncWire.decodeSignInMethods(await authorized("POST", HostedSyncWire.identityLinkPath(provider: HostedSyncWire.providerApple, "finalize"), route: "apple_link_finalize", body: HostedSyncWire.sessionFinalize(challengeID: challengeID, identityToken: identityToken), expecting: 200, signIn: true))
    }

    public func removeIdentity(id: String) async throws -> HostedSignInMethods {
        let path = try Self.request(HostedSyncWire.identityPath(id: id))
        return try HostedSyncWire.decodeSignInMethods(await authorized("DELETE", path, route: "identity_remove", body: nil, expecting: 200, signIn: true))
    }

    public func removePasskey(id: String) async throws -> HostedSignInMethods {
        let path = try Self.request(HostedSyncWire.passkeyPath(id: id))
        return try HostedSyncWire.decodeSignInMethods(await authorized("DELETE", path, route: "passkey_remove", body: nil, expecting: 200, signIn: true))
    }

    public func cancelRecoveryHold(passkeyID: String) async throws -> HostedSignInMethods {
        let path = try Self.request(HostedSyncWire.passkeyHoldCancelPath(id: passkeyID))
        return try HostedSyncWire.decodeSignInMethods(await authorized("POST", path, route: "passkey_hold_cancel", body: nil, expecting: 200, signIn: true))
    }

    /// A new sign-in's session replaces the stored one, once `requirement` holds; a mismatch keeps the stored one
    /// (review B1). Central's session for the other account isn't kept anywhere and lapses with its hour.
    private func adopt(_ session: HostedSession, document: Data, requiring requirement: HostedSessionRequirement?) throws {
        do {
            try requirement?.check(session)
        } catch {
            hostedCentralLogger.error("hosted_sign_in_mismatch kind=\(error as? HostedSessionMismatch == .otherAccount ? "other_account" : "not_strong", privacy: .public)")
            throw error
        }
        generation &+= 1
        keep(session, document: document)
    }

    public func signedInSession() async -> HostedSession? {
        flushUnsaved()
        return try? storedSession()
    }

    /// An ID that isn't the lower-case canonical UUID is never put in a path.
    private static func request(_ path: @autoclosure () throws -> String) throws -> String {
        do { return try path() } catch { throw HostedCentralError.refused(.invalidRequest) }
    }

    /// Whether a session is stored. A session is kept when a request is
    /// answered 401 again right after a successful refresh: that call throws
    /// `.signInRequired` while `hasSession()` still returns true, and the next
    /// Apple sign-in replaces it.
    public func hasSession() async -> Bool {
        if cached != nil { return true }
        return ((try? sessions.load()) ?? nil) != nil
    }

    public func session() async throws -> HostedSession {
        try await currentSession()
    }

    public func signOut() async {
        // A refresh in flight finishes, and its answer is dropped (see `generation`).
        refreshing = nil
        forget()
    }

    // MARK: Account and tenants

    public func status() async throws -> HostedStatus {
        try HostedSyncWire.decodeStatus(await authorized("GET", "/v1/hosted/status", route: "status", body: nil, expecting: 200))
    }

    public func beginEmail(address: String) async throws -> HostedEmail {
        try HostedSyncWire.decodeEmail(await authorized("POST", "/v1/hosted/email", route: "email", body: HostedSyncWire.emailBegin(address: address), expecting: 202))
    }

    public func verifyEmail(code: String) async throws -> HostedEmail {
        try HostedSyncWire.decodeEmail(await authorized("POST", "/v1/hosted/email/verify", route: "email_verify", body: HostedSyncWire.emailVerify(code: code), expecting: 200))
    }

    public func deleteEmail() async throws {
        _ = try await authorized("DELETE", "/v1/hosted/email", route: "email_delete", body: nil, expecting: 204)
    }

    public func redeemInvite(_ code: String) async throws -> HostedStatus {
        let body = HostedSyncWire.inviteRedeem(code: code.trimmingCharacters(in: .whitespacesAndNewlines))
        return try HostedSyncWire.decodeStatus(await authorized("POST", "/v1/hosted/invites/redeem", route: "redeem", body: body, expecting: 200))
    }

    public func registerApple(signedTransaction: String) async throws -> HostedStatus {
        try HostedSyncWire.decodeStatus(try await authorized("POST", "/v1/billing/apple/transactions", route: "billing_apple", body: HostedSyncWire.appleTransaction(signedTransaction: signedTransaction), expecting: 200))
    }

    #if os(macOS)
    public func webCheckout(product: String) async throws -> URL {
        try Self.webURL(try await authorized("POST", "/v1/billing/web/checkout", route: "billing_checkout", body: HostedSyncWire.webCheckout(product: product), expecting: 200))
    }

    public func webPortal() async throws -> URL {
        try Self.webURL(try await authorized("GET", "/v1/billing/web/portal", route: "billing_portal", body: nil, expecting: 200))
    }

    /// Opened in a browser, so https only, and it isn't logged: it's a short-lived session.
    private static func webURL(_ data: Data) throws -> URL {
        guard let fields = try? NodeAccountRawJSON.members(data, maximumBytes: 8 * 1024), let member = fields["url"],
              let text = try? NodeAccountRawJSON.string(member), let url = URL(string: text), url.scheme == "https"
        else { throw HostedCentralError.untrusted }
        return url
    }
    #endif

    public func createTenant(clientRequestID: UUID) async throws -> HostedTenant {
        try HostedSyncWire.decodeTenant(await authorized("POST", "/v1/hosted/tenants", route: "tenant-create", body: HostedSyncWire.tenantCreate(clientRequestID: clientRequestID), expecting: 202))
    }

    public func tenant(id: String) async throws -> HostedTenant {
        let path = try Self.tenantPath(id)
        return try Self.tenant(await authorized("GET", path, route: "tenant", body: nil, expecting: 200), id: id)
    }

    public func eraseTenant(id: String, eraseAuthorization: Data?, deletionOrder: NodeSignedDocumentV1?) async throws -> HostedTenant {
        let path = try Self.tenantPath(id) + "/erase"
        if let eraseAuthorization {
            guard let document = try? NodeSignedDocumentV1.decode(eraseAuthorization, maximumBytes: HostedSyncWire.maximumResponseBytes),
                  document.kind == HostedSyncWire.eraseAuthorizationKind, document.encoded == eraseAuthorization
            else { throw HostedCentralError.untrusted }
        }
        if let deletionOrder, deletionOrder.kind != CentralLinkKind.deletionOrder { throw HostedCentralError.untrusted }
        let body = HostedSyncWire.tenantErase(eraseAuthorization: eraseAuthorization, deletionOrder: deletionOrder?.encoded)
        return try Self.tenant(await authorized("POST", path, route: "tenant-erase", body: body, expecting: 202), id: id)
    }

    public func startOver(tenantID: String) async throws -> HostedTenant {
        let path = try Self.tenantPath(tenantID) + "/start-over"
        return try Self.tenant(await authorized("POST", path, route: "tenant-start-over", body: HostedSyncWire.tenantStartOver, expecting: 202), id: tenantID)
    }

    public func accessAudit(tenantID: String) async throws -> HostedAccessAudit {
        let path = try Self.tenantPath(tenantID) + "/access-audit"
        return try HostedSyncWire.decodeAccessAudit(await authorized("GET", path, route: "access-audit", body: nil, expecting: 200))
    }

    // MARK: Session state

    private func currentSession() async throws -> HostedSession {
        flushUnsaved()
        let session = try storedSession()
        guard session.expiresAt.timeIntervalSince(now()) > Self.refreshMargin else {
            return try await refreshed(replacing: session.sessionToken)
        }
        return session
    }

    private func storedSession() throws -> HostedSession {
        if let cached { return cached }
        let loaded: HostedSession?
        do {
            loaded = try sessions.load()
        } catch AccountRuntimeError.corruptSecret {
            hostedCentralLogger.error("hosted_session_unreadable")
            forget()
            throw HostedCentralError.signInRequired
        } catch {
            // A Keychain that can't be read now (locked) may be readable on the next try.
            hostedCentralLogger.error("hosted_session_keychain_failed")
            throw HostedCentralError.unreachable(retryAfter: nil)
        }
        guard let loaded else { throw HostedCentralError.signInRequired }
        cached = loaded
        return loaded
    }

    /// A session to use in place of the one whose token is `token`: the
    /// current one if another refresh already replaced it, else one refresh,
    /// which concurrent callers share.
    private func refreshed(replacing token: String) async throws -> HostedSession {
        if let refreshing {
            refreshJoins += 1
            return try await refreshing.task.value
        }
        let current = try storedSession()
        if current.sessionToken != token, current.expiresAt.timeIntervalSince(now()) > Self.refreshMargin { return current }
        guard current.refreshExpiresAt > now() else {
            forget()
            throw HostedCentralError.signInRequired
        }
        let task = Task { try await self.performRefresh(current) }
        nextRefreshID &+= 1
        let id = nextRefreshID
        refreshing = (id, task)
        // Clear only this refresh: after a sign-out another may already be in flight.
        defer { if refreshing?.id == id { refreshing = nil } }
        return try await task.value
    }

    private func performRefresh(_ previous: HostedSession) async throws -> HostedSession {
        let started = generation
        let response = try await send("POST", "/v1/hosted/sessions/refresh", route: "refresh", body: HostedSyncWire.sessionRefresh(refreshToken: previous.refreshToken), token: nil)
        // Signed out (or signed in again) while this refresh was in flight: its answer is dropped.
        guard generation == started else { throw HostedCentralError.signInRequired }
        if response.statusCode == 401, HostedSyncWire.problemCode(response) == .unauthenticated {
            // Expired, or the token was already used: Central treats reuse as theft.
            forget()
            throw HostedCentralError.signInRequired
        }
        let body = try Self.body(response, expecting: 200, route: "refresh")
        let session = try HostedSyncWire.decodeSession(body)
        guard session.accountID == previous.accountID else { throw HostedCentralError.untrusted }
        keep(session, document: body)
        return session
    }

    /// Writes the session's bytes to the Keychain, then makes it current.
    private func keep(_ session: HostedSession, document: Data) {
        do {
            try sessions.save(document)
            unsaved = nil
        } catch {
            hostedCentralLogger.error("hosted_session_save_failed")
            unsaved = document
        }
        cached = session
    }

    private func flushUnsaved() {
        guard let unsaved else { return }
        if (try? sessions.save(unsaved)) != nil { self.unsaved = nil }
    }

    private func forget() {
        generation &+= 1
        cached = nil
        unsaved = nil
        do { try sessions.clear() } catch { hostedCentralLogger.error("hosted_session_clear_failed") }
    }

    // MARK: HTTP

    /// Sends an authorised request; a 401 `unauthenticated` refreshes once
    /// and repeats it once.
    private func authorized(_ method: String, _ path: String, route: String, body: Data?, expecting status: Int, signIn: Bool = false) async throws -> Data {
        guard configured else { throw HostedCentralError.notConfigured }
        let session = try await currentSession()
        var response = try await send(method, path, route: route, body: body, token: session.sessionToken)
        if Self.unauthenticated(response) {
            let replacement = try await refreshed(replacing: session.sessionToken)
            // Another sign-in replaced the session meanwhile: the request was this account's, so it isn't
            // repeated on another's (review B1).
            guard replacement.accountID == session.accountID else {
                hostedCentralLogger.error("hosted_retry_other_account route=\(route, privacy: .public)")
                throw HostedSessionMismatch.otherAccount
            }
            response = try await send(method, path, route: route, body: body, token: replacement.sessionToken)
            if Self.unauthenticated(response) { throw HostedCentralError.signInRequired }
        }
        return try Self.body(response, expecting: status, route: route, signIn: signIn)
    }

    private func send(_ method: String, _ path: String, route: String, body: Data?, token: String?) async throws -> AccountHTTPResponse {
        guard configured else { throw HostedCentralError.notConfigured }
        var request = URLRequest(url: origin.appending(path: path))
        request.httpMethod = method
        request.timeoutInterval = Self.timeout
        if let body {
            request.httpBody = body
            request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        }
        if let token { request.setValue("\(HostedSyncWire.authorizationScheme) \(token)", forHTTPHeaderField: "Authorization") }
        // The handshake naming step-up (#100): Central asks this app, which can step up, for a recent sign-in on
        // the warning address and the billing portal, and keeps the old rule for builds that don't say so.
        if let client = NodeHandshake.central.clientValue { request.setValue(client, forHTTPHeaderField: NodeHandshake.clientHeader) }
        if let features = NodeHandshake.central.featuresValue, !features.isEmpty {
            request.setValue(features, forHTTPHeaderField: NodeHandshake.featuresHeader)
        }
        do {
            return try await transport.send(request, maximumResponseBytes: HostedSyncWire.maximumResponseBytes)
        } catch is CancellationError {
            throw CancellationError()
        } catch {
            hostedCentralLogger.error("hosted_unreachable route=\(route, privacy: .public)")
            throw HostedCentralError.unreachable(retryAfter: nil)
        }
    }

    private static func unauthenticated(_ response: AccountHTTPResponse) -> Bool {
        response.statusCode == 401 && HostedSyncWire.problemCode(response) == .unauthenticated
    }

    private static func body(_ response: AccountHTTPResponse, expecting status: Int, route: String, signIn: Bool = false) throws -> Data {
        guard response.statusCode == status else { throw failure(response, route: route, signIn: signIn) }
        return response.body
    }

    /// A problem in the closed set is named; anything else is `.untrusted`
    /// for a 4xx and `.unreachable(nil)` for a 5xx. On the sign-in routes
    /// (`signIn`), `rate_limited` stays named: it is the person's limit (too
    /// many codes or tries), not a busy server to retry.
    static func failure(_ response: AccountHTTPResponse, route: String, signIn: Bool = false) -> HostedCentralError {
        let code = HostedSyncWire.problemCode(response)
        hostedCentralLogger.error("hosted_refused route=\(route, privacy: .public) status=\(response.statusCode, privacy: .public) code=\(code?.rawValue ?? "none", privacy: .public)")
        guard response.statusCode >= 400 else { return .untrusted }
        guard let code else { return response.statusCode >= 500 ? .unreachable(retryAfter: nil) : .untrusted }
        switch code {
        case .rateLimited where signIn: return .refused(.rateLimited)
        case .rateLimited, .unavailable: return .unreachable(retryAfter: HostedSyncWire.retryAfter(response))
        default: return .refused(code)
        }
    }

    /// Tenant IDs are Sync Control UUIDs in their lower-case spelling.
    private static func tenantPath(_ id: String) throws -> String {
        guard let canonical = try? AccountDeviceID(id), canonical.rawValue == id else { throw HostedCentralError.refused(.invalidRequest) }
        return "/v1/hosted/tenants/\(id)"
    }

    /// The tenant answer, which must be the tenant asked about.
    private static func tenant(_ body: Data, id: String) throws -> HostedTenant {
        let tenant = try HostedSyncWire.decodeTenant(body)
        guard tenant.id == id else { throw HostedCentralError.untrusted }
        return tenant
    }
}
