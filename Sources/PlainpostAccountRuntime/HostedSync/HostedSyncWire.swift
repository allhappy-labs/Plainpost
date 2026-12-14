import Foundation
import PlainpostAccountProtocol
import PlainpostNodeTransport

// The app's half of hosted Plainpost Sync's public wire (shared interfaces §4;
// Go: `Services/PlainpostHosted/internal/hostedwire`). Requests are written
// exactly as hostedwire encodes them: members in byte order, no HTML escaping,
// times RFC 3339 in whole UTC seconds, bytes base64url without padding.
// Answers are read forward-compatibly: unknown members are set aside and
// member order is free, but `kind`, types and enum values are strict.

/// How strongly a hosted session signed in (email-passkey sign-in design §5): `strong` for Apple, a passkey,
/// or an email code on an account with neither; `standard` for an email code alone on one that has one.
public enum HostedSessionAssurance: String, Sendable {
    case strong, standard
}

/// A hosted session (`hosted.session.v1`). The tokens never reach a
/// description, debug description or `Mirror`. `provider` is the identity
/// provider it signed in with (`apple`, `email` or `passkey`) and `strongAuthAt`
/// that sign-in, which a refresh keeps. `assurance` is nil from a Central older
/// than email and passkey sign-in (every session was Apple's, so strong);
/// `accountCreated` is set on the sign-in that made the account.
public struct HostedSession: Equatable, Sendable, CustomStringConvertible, CustomDebugStringConvertible, CustomReflectable {
    public let sessionToken: String
    public let expiresAt: Date
    public let refreshToken: String
    public let refreshExpiresAt: Date
    public let strongAuthAt: Date
    public let provider: String
    public let accountID: String
    public let assurance: HostedSessionAssurance?
    public let accountCreated: Bool

    /// A session from a Central that doesn't say is strong: only an Apple one decodes without `assurance`.
    public var isStrong: Bool { (assurance ?? .strong) == .strong }

    public init(sessionToken: String, expiresAt: Date, refreshToken: String, refreshExpiresAt: Date, strongAuthAt: Date, provider: String = HostedSyncWire.providerApple, accountID: String, assurance: HostedSessionAssurance? = nil, accountCreated: Bool = false) {
        self.sessionToken = sessionToken
        self.expiresAt = expiresAt
        self.refreshToken = refreshToken
        self.refreshExpiresAt = refreshExpiresAt
        self.strongAuthAt = strongAuthAt
        self.provider = provider
        self.accountID = accountID
        self.assurance = assurance
        self.accountCreated = accountCreated
    }

    public var description: String { "HostedSession(redacted)" }
    public var debugDescription: String { description }
    public var customMirror: Mirror { Mirror(self, children: [], displayStyle: .struct) }
}

/// Central's answer to begin (`hosted.session-challenge.v1`). `nonce` is the
/// 32 bytes whose base64url text is the Sign in with Apple request nonce.
public struct HostedSessionChallenge: Equatable, Sendable, CustomReflectable {
    public let challengeID: String
    public let nonce: Data
    public let expiresAt: Date

    public init(challengeID: String, nonce: Data, expiresAt: Date) {
        self.challengeID = challengeID
        self.nonce = nonce
        self.expiresAt = expiresAt
    }

    public var customMirror: Mirror { Mirror(self, children: ["challengeID": challengeID, "expiresAt": expiresAt], displayStyle: .struct) }
}

public enum HostedAccountState: String, Sendable {
    case none, inviteRequired = "invite_required", trial, active, grace, paused, suspended, erasing
}

/// `hosted.tenant.v1`: the account's Plainpost Sync server, as Sync Control
/// reports it. The bootstrap carries the Node's capability, so it is left out
/// of every description and `Mirror`. Central names each tenant's audience and
/// owner: a person's personal tenant, or an organisation's team tenant.
public struct HostedTenant: Equatable, Sendable, CustomStringConvertible, CustomDebugStringConvertible, CustomReflectable {
    public enum State: String, Sendable { case provisioning, ready, failed, erasing, erased }
    public enum Audience: String, Sendable { case personal, team }
    public struct Owner: Equatable, Sendable {
        public enum Kind: String, Sendable { case person, organisation }
        public let kind: Kind
        public let id: String
        public init(kind: Kind, id: String) { self.kind = kind; self.id = id }
    }
    public enum Step: String, Sendable { case placing, creating, awaitingGenesis = "awaiting_genesis" }
    public struct Failure: Equatable, Sendable {
        public let code: String
        public let retryable: Bool
        public init(code: String, retryable: Bool) { self.code = code; self.retryable = retryable }
    }
    public struct Erase: Equatable, Sendable {
        public let phase: String
        public let keyDestroyedAt: Date?
        public let purgedAt: Date?
        public init(phase: String, keyDestroyedAt: Date?, purgedAt: Date?) { self.phase = phase; self.keyDestroyedAt = keyDestroyedAt; self.purgedAt = purgedAt }
    }

    public let id: String
    public let state: State
    public let step: Step?
    public let failure: Failure?
    public let origin: String?
    public let nodeID: String?
    public let bootstrap: SyncNodeBootstrapProfile?
    public let erase: Erase?
    /// Set only while `ready`: a start-over erase is scheduled (P1-3 Ruling 14).
    public let eraseScheduledAt: Date?
    public let createdAt: Date
    /// Nil only from a Central older than identities by provider: read as personal.
    public let audience: Audience?
    public let owner: Owner?

    /// A personal tenant, the only kind the apps set up until team features ship.
    public var isPersonal: Bool { (audience ?? .personal) == .personal }

    public init(id: String, state: State, step: Step?, failure: Failure?, origin: String?, nodeID: String?, bootstrap: SyncNodeBootstrapProfile?, erase: Erase?, eraseScheduledAt: Date?, createdAt: Date, audience: Audience? = nil, owner: Owner? = nil) {
        self.id = id
        self.state = state
        self.step = step
        self.failure = failure
        self.origin = origin
        self.nodeID = nodeID
        self.bootstrap = bootstrap
        self.erase = erase
        self.eraseScheduledAt = eraseScheduledAt
        self.createdAt = createdAt
        self.audience = audience
        self.owner = owner
    }

    public var description: String {
        "HostedTenant(state: \(state.rawValue), step: \(step?.rawValue ?? "none"), bootstrap: \(bootstrap == nil ? "none" : "redacted"))"
    }
    public var debugDescription: String { description }
    public var customMirror: Mirror {
        Mirror(self, children: ["state": state, "step": step as Any, "failure": failure as Any, "hasBootstrap": bootstrap != nil, "erase": erase as Any, "eraseScheduledAt": eraseScheduledAt as Any, "createdAt": createdAt], displayStyle: .struct)
    }
}

/// `hosted.status.v1`.
public struct HostedStatus: Equatable, Sendable {
    public let account: HostedAccountState
    public let entitlements: [String]
    /// The tenants the person owns or provisions for, oldest first.
    public let tenants: [HostedTenant]
    /// The person's personal tenant: the one the apps set up and show until team features ship.
    public var tenant: HostedTenant? { tenants.first(where: \.isPersonal) }
    public let trialEndsAt: Date?
    public let renewsAt: Date?
    /// The warning address; nil when Central has no mail sender, and the apps then hide it.
    public let email: HostedEmail?
    /// A grace account's pause.
    public let pausesAt: Date?
    /// A paused account's erase.
    public let erasesAt: Date?
    /// What was bought and what is on offer; nil with billing off, and nothing about it shows.
    public let billing: HostedBilling?
    /// When a free beta ends, once announced.
    public let betaEndsAt: Date?

    public init(account: HostedAccountState, entitlements: [String], tenant: HostedTenant?, trialEndsAt: Date?, renewsAt: Date?, email: HostedEmail? = nil, pausesAt: Date? = nil, erasesAt: Date? = nil, billing: HostedBilling? = nil, betaEndsAt: Date? = nil) {
        self.init(account: account, entitlements: entitlements, tenants: tenant.map { [$0] } ?? [], trialEndsAt: trialEndsAt, renewsAt: renewsAt, email: email, pausesAt: pausesAt, erasesAt: erasesAt, billing: billing, betaEndsAt: betaEndsAt)
    }

    public init(account: HostedAccountState, entitlements: [String], tenants: [HostedTenant], trialEndsAt: Date?, renewsAt: Date?, email: HostedEmail? = nil, pausesAt: Date? = nil, erasesAt: Date? = nil, billing: HostedBilling? = nil, betaEndsAt: Date? = nil) {
        self.account = account
        self.entitlements = entitlements
        self.tenants = tenants
        self.trialEndsAt = trialEndsAt
        self.renewsAt = renewsAt
        self.email = email
        self.pausesAt = pausesAt
        self.erasesAt = erasesAt
        self.billing = billing
        self.betaEndsAt = betaEndsAt
    }
}

/// `hosted.email.v1`: the address warnings go to, and one waiting for its code.
public struct HostedEmail: Equatable, Sendable {
    public enum State: String, Sendable { case none, pending, verified, undeliverable }
    public let state: State
    public let address: String?
    public let pendingAddress: String?

    public init(state: State, address: String?, pendingAddress: String?) {
        self.state = state
        self.address = address
        self.pendingAddress = pendingAddress
    }
}

/// `hosted.access-audit.v1`. `document` keeps the answer's bytes as received,
/// for Download my data.
public struct HostedAccessAudit: Equatable, Sendable {
    public struct Event: Equatable, Sendable {
        public let at: Date
        public let reason: String
        public let operators: [String]
        public init(at: Date, reason: String, operators: [String]) { self.at = at; self.reason = reason; self.operators = operators }
    }
    public let events: [Event]
    public let document: Data

    public init(events: [Event], document: Data) { self.events = events; self.document = document }
}

/// The closed `code` set of `hosted.problem.v1` (shared interfaces §4).
public enum HostedProblemCode: String, Sendable {
    case invalidRequest = "invalid_request", unauthenticated, appleRefused = "apple_refused"
    case recentSignInRequired = "recent_sign_in_required", inviteInvalid = "invite_invalid", inviteRequired = "invite_required"
    case accountSuspended = "account_suspended", accessLapsed = "access_lapsed", eraseAuthorizationRequired = "erase_authorization_required"
    case eraseAuthorizationInvalid = "erase_authorization_invalid", tenantExists = "tenant_exists", notFound = "not_found"
    case rateLimited = "rate_limited", unavailable
    case emailInvalid = "email_invalid", emailCodeInvalid = "email_code_invalid", emailCodeExpired = "email_code_expired", emailUnavailable = "email_unavailable"
    case purchaseElsewhere = "purchase_elsewhere", billingNotOffered = "billing_not_offered", subscriptionRequired = "subscription_required"
    /// Email and passkey sign-in (Protocol/hosted-session-v1): a sign-in or registration that didn't verify (any
    /// provider but Apple, which keeps `apple_refused`), a method another account has, and the last way in.
    case signInRefused = "sign_in_refused", identityInUse = "identity_in_use", lastSignInMethod = "last_sign_in_method"
}

public enum HostedCentralError: Error, Equatable, Sendable {
    /// No Plainpost Sync origin is configured on this device.
    case notConfigured
    /// The transport failed, a 5xx, or `unavailable`/`rate_limited`; `Retry-After` in seconds when given.
    case unreachable(retryAfter: TimeInterval?)
    /// Any other closed problem code.
    case refused(HostedProblemCode)
    /// No session, or its refresh was refused.
    case signInRequired
    /// An answer that fails a check.
    case untrusted
}

/// What a sign-in must answer to replace the stored session (email-passkey sign-in review B1): a step-up, or a
/// sign-in in the middle of a change, is the account the change started on and, for a step-up, a strong sign-in.
/// The client checks it before it saves anything, so a mismatch leaves the stored session as it was.
public struct HostedSessionRequirement: Equatable, Sendable {
    /// Nil: any account (nothing was started on one).
    public var accountID: String?
    public var strong: Bool

    public init(accountID: String?, strong: Bool) {
        self.accountID = accountID
        self.strong = strong
    }

    public func check(_ session: HostedSession) throws {
        if let accountID, session.accountID != accountID { throw HostedSessionMismatch.otherAccount }
        if strong, !session.isStrong { throw HostedSessionMismatch.notStrong }
    }
}

/// A sign-in Central answered that a `HostedSessionRequirement` refused; its session was not kept.
public enum HostedSessionMismatch: Error, Equatable, Sendable {
    /// Another account's session; or, on a request's retry after a refresh, the stored session became another
    /// account's meanwhile (the request isn't repeated on it).
    case otherAccount
    /// The same account, but not the strong sign-in the change needs.
    case notStrong
}

public enum HostedSyncWire {
    /// The identity provider of Sign in with Apple: `/v1/hosted/sessions/apple/…`.
    public static let providerApple = "apple"
    static let sessionBeginKind = "hosted.session-begin.v1"
    static let sessionChallengeKind = "hosted.session-challenge.v1"
    static let sessionFinalizeKind = "hosted.session-finalize.v1"
    static let sessionRefreshKind = "hosted.session-refresh.v1"
    static let sessionKind = "hosted.session.v1"
    static let statusKind = "hosted.status.v1"
    static let appleTransactionKind = "billing.apple-transaction.v1"
    static let webCheckoutKind = "billing.web-checkout.v1"
    static let emailKind = "hosted.email.v1"
    static let emailBeginKind = "hosted.email-begin.v1"
    static let emailVerifyKind = "hosted.email-verify.v1"
    static let inviteRedeemKind = "hosted.invite-redeem.v1"
    static let tenantCreateKind = "hosted.tenant-create.v1"
    static let tenantKind = "hosted.tenant.v1"
    static let tenantEraseKind = "hosted.tenant-erase.v1"
    static let tenantStartOverKind = "hosted.tenant-start-over.v1"
    static let accessAuditKind = "hosted.access-audit.v1"
    static let problemKind = "hosted.problem.v1"
    static let eraseAuthorizationKind = "node-account.erase-authorization.v1"
    static let authorizationScheme = "PlainpostHosted"
    static let regionEU = "eu"
    static let audiencePersonal = "personal"
    /// hostedwire's `MaxStatusTenants`.
    static let maximumStatusTenants = 16
    /// Every answer is read with this cap.
    static let maximumResponseBytes = 64 * 1024
    /// hostedwire's `MaxBootstrapBytes`: the decoded Server Setup file.
    static let maximumBootstrapBytes = 8 * 1024

    // MARK: Requests

    /// `/v1/hosted/sessions/{provider}/begin` or `/finalize`.
    static func sessionPath(provider: String, _ action: String) -> String {
        "/v1/hosted/sessions/\(provider)/\(action)"
    }

    static func sessionBegin(platform: String) -> Data {
        encodeObject([("kind", string(sessionBeginKind)), ("platform", string(platform))])
    }

    static func sessionFinalize(challengeID: String, identityToken: String) -> Data {
        encodeObject([("challengeID", string(challengeID)), ("identityToken", string(identityToken)), ("kind", string(sessionFinalizeKind))])
    }

    static func sessionRefresh(refreshToken: String) -> Data {
        encodeObject([("kind", string(sessionRefreshKind)), ("refreshToken", string(refreshToken))])
    }

    static func inviteRedeem(code: String) -> Data {
        encodeObject([("code", string(code)), ("kind", string(inviteRedeemKind))])
    }

    /// The person's personal tenant; a team tenant names its organisation, which the apps don't ask for yet.
    static func tenantCreate(clientRequestID: UUID) -> Data {
        encodeObject([("audience", string(audiencePersonal)), ("clientRequestID", string(clientRequestID.uuidString.lowercased())), ("kind", string(tenantCreateKind)), ("region", string(regionEU))])
    }

    /// Each document is embedded as its exact bytes; an absent one is an
    /// omitted member (P1-3 Rulings 3 and 13).
    static func tenantErase(eraseAuthorization: Data?, deletionOrder: Data?) -> Data {
        var members: [(String, String)] = []
        if let deletionOrder { members.append(("deletionOrder", String(decoding: deletionOrder, as: UTF8.self))) }
        if let eraseAuthorization { members.append(("eraseAuthorization", String(decoding: eraseAuthorization, as: UTF8.self))) }
        members.append(("kind", string(tenantEraseKind)))
        return encodeObject(members)
    }

    static var tenantStartOver: Data { encodeObject([("kind", string(tenantStartOverKind))]) }

    // MARK: Answers

    static func decodeChallenge(_ data: Data) throws -> HostedSessionChallenge {
        let fields = try document(data, kind: sessionChallengeKind)
        let nonceText = try requiredString(fields, "nonce")
        // The nonce text is sent verbatim to Apple, so it must be the one
        // spelling of 32 bytes (decodeBase64URL re-encodes and compares).
        guard let nonce = try? AccountWireCodec.decodeBase64URL(nonceText, exactBytes: 32),
              AccountWireCodec.encodeBase64URL(nonce) == nonceText
        else { throw HostedCentralError.untrusted }
        return HostedSessionChallenge(challengeID: try uuid(requiredString(fields, "challengeID")), nonce: nonce, expiresAt: try time(requiredString(fields, "expiresAt")))
    }

    static func decodeSession(_ data: Data) throws -> HostedSession {
        let fields = try document(data, kind: sessionKind)
        let signedInWith = try provider(requiredString(fields, "provider"))
        // No `assurance`: a Central older than email and passkey sign-in, whose sessions were all Apple's and
        // strong. Any other provider without it is read as standard, never strong by default (review nit).
        return HostedSession(
            sessionToken: try token(requiredString(fields, "sessionToken")),
            expiresAt: try time(requiredString(fields, "expiresAt")),
            refreshToken: try token(requiredString(fields, "refreshToken")),
            refreshExpiresAt: try time(requiredString(fields, "refreshExpiresAt")),
            strongAuthAt: try time(requiredString(fields, "strongAuthAt")),
            provider: signedInWith,
            accountID: try uuid(requiredString(fields, "accountID")),
            assurance: try optionalString(fields, "assurance").map { text -> HostedSessionAssurance in
                guard let assurance = HostedSessionAssurance(rawValue: text) else { throw HostedCentralError.untrusted }
                return assurance
            } ?? (signedInWith == providerApple ? nil : .standard),
            accountCreated: try optionalBool(fields, "accountCreated") ?? false
        )
    }

    static func decodeStatus(_ data: Data) throws -> HostedStatus {
        let fields = try document(data, kind: statusKind)
        guard let account = HostedAccountState(rawValue: try requiredString(fields, "account")) else { throw HostedCentralError.untrusted }
        guard let entitlementsData = fields["entitlements"],
              let elements = try? NodeAccountRawJSON.elements(entitlementsData, maximumCount: 256)
        else { throw HostedCentralError.untrusted }
        let entitlements = try elements.map { element -> String in
            guard let value = try? NodeAccountRawJSON.string(element) else { throw HostedCentralError.untrusted }
            return value
        }
        // Absent from a Central older than tenants[]; never more than hostedwire sends.
        let tenants = try fields["tenants"].map { member -> [HostedTenant] in
            guard let elements = try? NodeAccountRawJSON.elements(member, maximumCount: maximumStatusTenants) else { throw HostedCentralError.untrusted }
            return try elements.map(decodeTenant)
        } ?? []
        return HostedStatus(
            account: account,
            entitlements: entitlements,
            tenants: tenants,
            trialEndsAt: try optionalString(fields, "trialEndsAt").map(time),
            renewsAt: try optionalString(fields, "renewsAt").map(time),
            email: try fields["email"].map(decodeEmail),
            pausesAt: try optionalString(fields, "pausesAt").map(time),
            erasesAt: try optionalString(fields, "erasesAt").map(time),
            billing: try fields["billing"].map(decodeBilling),
            betaEndsAt: try optionalString(fields, "betaEndsAt").map(time)
        )
    }

    /// Read tolerantly in what the sets may grow by: a product or source this build doesn't
    /// know is left out, so a newer Central can't break the status.
    static func decodeBilling(_ data: Data) throws -> HostedBilling {
        guard let fields = try? NodeAccountRawJSON.members(data, maximumBytes: 64 * 1024) else { throw HostedCentralError.untrusted }
        let known = ["hosted_monthly", "hosted_yearly", "push_monthly", "push_yearly"]
        let products = try fields["products"].map { member -> [String] in
            guard let elements = try? NodeAccountRawJSON.elements(member, maximumCount: 16) else { throw HostedCentralError.untrusted }
            return elements.compactMap { try? NodeAccountRawJSON.string($0) }.filter(known.contains)
        } ?? []
        let sources = try fields["sources"].map { member -> [HostedBilling.Source] in
            guard let elements = try? NodeAccountRawJSON.elements(member, maximumCount: 64) else { throw HostedCentralError.untrusted }
            return try elements.compactMap { element -> HostedBilling.Source? in
                guard let source = try? NodeAccountRawJSON.members(element, maximumBytes: 4 * 1024) else { throw HostedCentralError.untrusted }
                guard let kind = HostedBilling.Source.Kind(rawValue: try requiredString(source, "kind")),
                      let state = HostedBilling.Source.State(rawValue: try requiredString(source, "state"))
                else { return nil }
                let product = try requiredString(source, "product")
                guard known.contains(product) else { return nil }
                return HostedBilling.Source(kind: kind, product: product, state: state, renewsAt: try optionalString(source, "renewsAt").map(time), autoRenew: source["autoRenew"].flatMap { String(decoding: $0, as: UTF8.self) == "true" } ?? false)
            }
        } ?? []
        func flag(_ name: String) -> Bool { fields[name].map { String(decoding: $0, as: UTF8.self) == "true" } ?? false }
        // A day count Central bounds to a year; anything else isn't a trial anyone can rely on.
        let trialDays = fields["trialDays"].flatMap { Int(String(decoding: $0, as: UTF8.self)) }.flatMap { (1 ... 366).contains($0) ? $0 : nil }
        return HostedBilling(accountID: try optionalString(fields, "accountID"), offered: flag("offered"), products: products, sources: sources, payingTwice: flag("payingTwice"), manage: try optionalString(fields, "manage"), trialDays: trialDays, lapseErased: flag("lapseErased"))
    }

    static func appleTransaction(signedTransaction: String) -> Data {
        encodeObject([("kind", string(appleTransactionKind)), ("signedTransaction", string(signedTransaction))])
    }

    static func webCheckout(product: String) -> Data {
        encodeObject([("kind", string(webCheckoutKind)), ("product", string(product))])
    }

    static func decodeEmail(_ data: Data) throws -> HostedEmail {
        let fields = try document(data, kind: emailKind)
        guard let state = HostedEmail.State(rawValue: try requiredString(fields, "state")) else { throw HostedCentralError.untrusted }
        return HostedEmail(state: state, address: try optionalString(fields, "address"), pendingAddress: try optionalString(fields, "pendingAddress"))
    }

    static func emailBegin(address: String) -> Data {
        encodeObject([("address", string(address)), ("kind", string(emailBeginKind))])
    }

    static func emailVerify(code: String) -> Data {
        encodeObject([("code", string(code)), ("kind", string(emailVerifyKind))])
    }

    static func decodeTenant(_ data: Data) throws -> HostedTenant {
        let fields = try document(data, kind: tenantKind)
        guard let state = HostedTenant.State(rawValue: try requiredString(fields, "state")) else { throw HostedCentralError.untrusted }
        let step = try optionalString(fields, "step").map { text -> HostedTenant.Step in
            guard let step = HostedTenant.Step(rawValue: text) else { throw HostedCentralError.untrusted }
            return step
        }
        let failure = try fields["failure"].map { failureData -> HostedTenant.Failure in
            let failure = try object(failureData)
            guard let retryable = try? NodeAccountRawJSON.bool(failure["retryable"] ?? Data()) else { throw HostedCentralError.untrusted }
            return HostedTenant.Failure(code: try requiredString(failure, "code"), retryable: retryable)
        }
        let erase = try fields["erase"].map { eraseData -> HostedTenant.Erase in
            let erase = try object(eraseData)
            return HostedTenant.Erase(
                phase: try requiredString(erase, "phase"),
                keyDestroyedAt: try optionalString(erase, "keyDestroyedAt").map(time),
                purgedAt: try optionalString(erase, "purgedAt").map(time)
            )
        }
        let origin = try optionalString(fields, "origin")
        let nodeID = try optionalString(fields, "nodeID").map(uuid)
        let eraseScheduledAt = try optionalString(fields, "eraseScheduledAt").map(time)
        guard eraseScheduledAt == nil || state == .ready else { throw HostedCentralError.untrusted }
        let bootstrap = try optionalString(fields, "bootstrap").map { text in
            try bootstrapProfile(text, nodeID: nodeID, origin: origin)
        }
        let audience = try optionalString(fields, "audience").map { text -> HostedTenant.Audience in
            guard let audience = HostedTenant.Audience(rawValue: text) else { throw HostedCentralError.untrusted }
            return audience
        }
        let owner = try fields["owner"].map { ownerData -> HostedTenant.Owner in
            let owner = try object(ownerData)
            guard let kind = HostedTenant.Owner.Kind(rawValue: try requiredString(owner, "kind")) else { throw HostedCentralError.untrusted }
            return HostedTenant.Owner(kind: kind, id: try uuid(requiredString(owner, "id")))
        }
        // Set together, and a personal tenant is a person's, a team tenant an organisation's.
        switch (audience, owner?.kind) {
        case (nil, nil), (.personal, .person), (.team, .organisation): break
        default: throw HostedCentralError.untrusted
        }
        return HostedTenant(
            id: try uuid(requiredString(fields, "id")), state: state, step: step, failure: failure,
            origin: origin, nodeID: nodeID, bootstrap: bootstrap, erase: erase,
            eraseScheduledAt: eraseScheduledAt, createdAt: try time(requiredString(fields, "createdAt")),
            audience: audience, owner: owner
        )
    }

    static func decodeAccessAudit(_ data: Data) throws -> HostedAccessAudit {
        let fields = try document(data, kind: accessAuditKind)
        guard let eventsData = fields["events"], let elements = try? NodeAccountRawJSON.elements(eventsData, maximumCount: 4096) else { throw HostedCentralError.untrusted }
        let events = try elements.map { element -> HostedAccessAudit.Event in
            let event = try object(element)
            guard let operatorsData = event["operators"], let operatorElements = try? NodeAccountRawJSON.elements(operatorsData, maximumCount: 2), operatorElements.count == 2 else { throw HostedCentralError.untrusted }
            let operators = try operatorElements.map { element -> String in
                guard let value = try? NodeAccountRawJSON.string(element) else { throw HostedCentralError.untrusted }
                return value
            }
            return HostedAccessAudit.Event(at: try time(requiredString(event, "at")), reason: try requiredString(event, "reason"), operators: operators)
        }
        return HostedAccessAudit(events: events, document: data)
    }

    /// The closed code of an `application/problem+json` `hosted.problem.v1`
    /// answer; nil for any other body, kind or code.
    static func problemCode(_ response: AccountHTTPResponse) -> HostedProblemCode? {
        guard let contentType = header(response, "Content-Type"),
              contentType.split(separator: ";").first?.trimmingCharacters(in: .whitespaces).lowercased() == "application/problem+json",
              let fields = try? document(response.body, kind: problemKind),
              let code = try? requiredString(fields, "code")
        else { return nil }
        return HostedProblemCode(rawValue: code)
    }

    /// `Retry-After` as a number of seconds; nil when absent or an HTTP date.
    static func retryAfter(_ response: AccountHTTPResponse) -> TimeInterval? {
        guard let text = header(response, "Retry-After")?.trimmingCharacters(in: .whitespaces),
              !text.isEmpty, text.utf8.allSatisfy({ $0 >= 0x30 && $0 <= 0x39 }), let seconds = Int(text)
        else { return nil }
        return TimeInterval(seconds)
    }

    // MARK: Helpers

    static func header(_ response: AccountHTTPResponse, _ name: String) -> String? {
        response.headers.first { $0.key.caseInsensitiveCompare(name) == .orderedSame }?.value
    }

    /// The Server Setup file Sync Control sent: base64url without padding of
    /// its exact bytes (frozen key order, one newline), handed to the
    /// existing decoder unchanged, and only for this tenant's Node.
    private static func bootstrapProfile(_ text: String, nodeID: String?, origin: String?) throws -> SyncNodeBootstrapProfile {
        guard let bytes = try? AccountWireCodec.decodeBase64URL(text), bytes.count <= maximumBootstrapBytes,
              let profile = try? SyncNodeBootstrapProfile.decode(bytes),
              profile.purpose == .genesis,
              let nodeID, profile.nodeDeviceID.rawValue == nodeID,
              let origin, profile.canonicalOrigin.url.absoluteString == origin
        else { throw HostedCentralError.untrusted }
        return profile
    }

    static func document(_ data: Data, kind: String) throws -> [String: Data] {
        let fields = try object(data)
        guard try requiredString(fields, "kind") == kind else { throw HostedCentralError.untrusted }
        return fields
    }

    static func object(_ data: Data) throws -> [String: Data] {
        guard let fields = try? NodeAccountRawJSON.members(data, maximumBytes: maximumResponseBytes) else { throw HostedCentralError.untrusted }
        return fields
    }

    static func requiredString(_ fields: [String: Data], _ name: String) throws -> String {
        guard let value = try optionalString(fields, name) else { throw HostedCentralError.untrusted }
        return value
    }

    static func optionalString(_ fields: [String: Data], _ name: String) throws -> String? {
        guard let data = fields[name] else { return nil }
        guard data.first == 0x22, let value = try? NodeAccountRawJSON.string(data) else { throw HostedCentralError.untrusted }
        return value
    }

    static func optionalBool(_ fields: [String: Data], _ name: String) throws -> Bool? {
        guard let data = fields[name] else { return nil }
        guard let value = try? NodeAccountRawJSON.bool(data) else { throw HostedCentralError.untrusted }
        return value
    }

    static func time(_ text: String) throws -> Date {
        guard let date = try? NodeAccountTime.parse(text) else { throw HostedCentralError.untrusted }
        return date
    }

    /// The lower-case canonical spelling of a UUID, as hostedwire writes it.
    static func uuid(_ text: String) throws -> String {
        guard let id = try? AccountDeviceID(text), id.rawValue == text else { throw HostedCentralError.untrusted }
        return text
    }

    /// hostedwire's `ValidProvider`: `[a-z][a-z0-9_]{0,31}`.
    static func validProvider(_ text: String) -> Bool {
        guard let first = text.utf8.first, (0x61 ... 0x7a).contains(first), text.utf8.count <= 32 else { return false }
        return text.utf8.allSatisfy { (0x61 ... 0x7a).contains($0) || (0x30 ... 0x39).contains($0) || $0 == 0x5f }
    }

    private static func provider(_ text: String) throws -> String {
        guard validProvider(text) else { throw HostedCentralError.untrusted }
        return text
    }

    /// hostedwire's `Token`: 32 bytes, base64url without padding.
    static func token(_ text: String) throws -> String {
        guard (try? AccountWireCodec.decodeBase64URL(text, exactBytes: 32)) != nil else { throw HostedCentralError.untrusted }
        return text
    }

    static func encodeObject(_ members: [(String, String)]) -> Data {
        Data(("{" + members.map { string($0.0) + ":" + $0.1 }.joined(separator: ",") + "}").utf8)
    }

    /// One JSON string as hostedwire's encoder writes it: Go's encoding/json
    /// with HTML escaping off (`<`, `>` and `&` stay as they are).
    static func string(_ value: String) -> String {
        var result = "\""
        for scalar in value.unicodeScalars {
            switch scalar {
            case "\"": result += "\\\""
            case "\\": result += "\\\\"
            case "\n": result += "\\n"
            case "\r": result += "\\r"
            case "\t": result += "\\t"
            case "\u{08}": result += "\\b"
            case "\u{0C}": result += "\\f"
            case "\u{2028}": result += "\\u2028"
            case "\u{2029}": result += "\\u2029"
            default:
                if scalar.value < 0x20 {
                    result += String(format: "\\u%04x", scalar.value)
                } else {
                    result.unicodeScalars.append(scalar)
                }
            }
        }
        return result + "\""
    }
}
