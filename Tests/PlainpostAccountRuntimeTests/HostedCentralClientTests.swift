import Foundation
import PlainpostAccountProtocol
import XCTest
@testable import PlainpostAccountRuntime
import PlainpostNodeTransport

/// The app's hosted Central client against a fake Central. Every response
/// fixture below is a byte-exact copy of what `internal/hostedwire` (P1-3
/// Task 1, branch `feat/hosted-sync-p1`) encodes; variants rebuild the same
/// shape (sorted members, whole-second UTC times, unpadded base64url).
final class HostedCentralClientTests: XCTestCase {
    // MARK: - Fixtures (hostedwire Encode output)

    static let challengeID = "6f9c1a2e-3b4d-4e5f-8a6b-7c8d9e0f1a2b"
    static let nonceText = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"
    static let challenge = #"{"challengeID":"6f9c1a2e-3b4d-4e5f-8a6b-7c8d9e0f1a2b","expiresAt":"2026-10-28T12:05:00Z","kind":"hosted.session-challenge.v1","nonce":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"}"#
    static let session = #"{"accountID":"0b0b0b0b-0000-4000-8000-000000000001","expiresAt":"2026-10-28T13:00:00Z","kind":"hosted.session.v1","provider":"apple","refreshExpiresAt":"2026-11-27T12:00:00Z","refreshToken":"ERERERERERERERERERERERERERERERERERERERERERE","sessionToken":"IiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiI","strongAuthAt":"2026-10-28T12:00:00Z"}"#
    static let accountID = "0b0b0b0b-0000-4000-8000-000000000001"
    static let tenantID = "7e57e000-0000-4000-8000-0000000000aa"
    static let nodeID = "11111111-1111-4111-8111-111111111111"
    static let tenantOrigin = "https://t-7f3a.eu.plainpost.dev:443"
    static let statusInviteRequired = #"{"account":"invite_required","entitlements":[],"kind":"hosted.status.v1"}"#
    static let statusActive = #"{"account":"active","entitlements":["hosted_sync.beta","push"],"kind":"hosted.status.v1","tenants":[{"audience":"personal","createdAt":"2026-10-28T12:00:00Z","id":"7e57e000-0000-4000-8000-0000000000aa","kind":"hosted.tenant.v1","nodeID":"11111111-1111-4111-8111-111111111111","origin":"https://t-7f3a.eu.plainpost.dev:443","owner":{"id":"0b0b0b0b-0000-4000-8000-000000000001","kind":"person"},"state":"ready"}]}"#
    static let statusSuspended = #"{"account":"suspended","entitlements":[],"kind":"hosted.status.v1"}"#
    static let statusErasing = #"{"account":"erasing","entitlements":["hosted_sync.beta","push"],"kind":"hosted.status.v1","tenants":[{"audience":"personal","createdAt":"2026-10-28T12:00:00Z","erase":{"phase":"requested"},"id":"7e57e000-0000-4000-8000-0000000000aa","kind":"hosted.tenant.v1","owner":{"id":"0b0b0b0b-0000-4000-8000-000000000001","kind":"person"},"state":"erasing"}]}"#
    static let tenantPlacing = #"{"createdAt":"2026-10-28T12:00:00Z","id":"7e57e000-0000-4000-8000-0000000000aa","kind":"hosted.tenant.v1","state":"provisioning","step":"placing"}"#
    static let tenantReadyScheduled = #"{"createdAt":"2026-10-28T12:00:00Z","eraseScheduledAt":"2026-11-04T12:00:00Z","id":"7e57e000-0000-4000-8000-0000000000aa","kind":"hosted.tenant.v1","nodeID":"11111111-1111-4111-8111-111111111111","origin":"https://t-7f3a.eu.plainpost.dev:443","state":"ready"}"#
    static let tenantErasing = #"{"createdAt":"2026-10-28T12:00:00Z","erase":{"keyDestroyedAt":"2026-10-28T12:01:00Z","phase":"destroying_key"},"id":"7e57e000-0000-4000-8000-0000000000aa","kind":"hosted.tenant.v1","nodeID":"11111111-1111-4111-8111-111111111111","origin":"https://t-7f3a.eu.plainpost.dev:443","state":"erasing"}"#
    static let tenantFailed = #"{"createdAt":"2026-10-28T12:00:00Z","failure":{"code":"placement_failed","retryable":true},"id":"7e57e000-0000-4000-8000-0000000000aa","kind":"hosted.tenant.v1","state":"failed"}"#
    /// The provisioning tenant hostedwire encodes around `bootstrapFile`.
    static let tenantProvisioning = #"{"bootstrap":"eyJjYXBhYmlsaXR5IjoicGFXbHBhV2xwYVdscGFXbHBhV2xwYVdscGFXbHBhV2xwYVdscGFXbHBhVSIsImNhcGFiaWxpdHlJRCI6IkFRSURCQVVHQndnSkNnc01EUTRQRUEiLCJjYW5vbmljYWxPcmlnaW4iOiJodHRwczovL3QtN2YzYS5ldS5wbGFpbnBvc3QuZGV2OjQ0MyIsImtpbmQiOiJzeW5jLW5vZGUuYm9vdHN0cmFwLXByb2ZpbGUudjMiLCJub2RlRGV2aWNlSUQiOiIxMTExMTExMS0xMTExLTQxMTEtODExMS0xMTExMTExMTExMTEiLCJwdXJwb3NlIjoiZ2VuZXNpcyIsInNpZ25pbmdLZXlEaWdlc3QiOiJFUkVSRVJFUkVSRVJFUkVSRVJFUkVSRVJFUkVSRVJFUkVSRVJFUkVSRVJFIn0K","createdAt":"2026-10-28T12:00:00Z","id":"7e57e000-0000-4000-8000-0000000000aa","kind":"hosted.tenant.v1","nodeID":"11111111-1111-4111-8111-111111111111","origin":"https://t-7f3a.eu.plainpost.dev:443","state":"provisioning","step":"awaiting_genesis"}"#
    /// A v3 Server Setup file in its frozen key order, plus its newline.
    static let bootstrapFile = #"{"capability":"paWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaU","capabilityID":"AQIDBAUGBwgJCgsMDQ4PEA","canonicalOrigin":"https://t-7f3a.eu.plainpost.dev:443","kind":"sync-node.bootstrap-profile.v3","nodeDeviceID":"11111111-1111-4111-8111-111111111111","purpose":"genesis","signingKeyDigest":"ERERERERERERERERERERERERERERERERERERERERERE"}"# + "\n"
    static let audit = #"{"events":[{"at":"2026-10-28T12:00:00Z","operators":["alice","bob"],"reason":"Ticket 42: Node unreachable"}],"kind":"hosted.access-audit.v1"}"#
    static let eraseBoth = #"{"deletionOrder":{"kind":"node.central-link-delete.v1","payload":"eyJhIjoxfQ","signature":"BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBw"},"eraseAuthorization":{"kind":"node-account.erase-authorization.v1","payload":"eyJiIjoyfQ","signature":"CQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQ"},"kind":"hosted.tenant-erase.v1"}"#

    static func problem(_ code: String, _ status: Int, _ title: String) -> String {
        #"{"code":"\#(code)","kind":"hosted.problem.v1","status":\#(status),"title":"\#(title)","type":"urn:plainpost:hosted:\#(code)"}"#
    }

    /// Tokens as hostedwire spells them: 32 bytes, base64url, 43 characters.
    static func token(_ byte: UInt8) -> String { AccountWireCodec.encodeBase64URL(Data(repeating: byte, count: 32)) }
    static let tok1 = token(0x22), refresh1 = token(0x11)
    static let tok2 = token(0x44), refresh2 = token(0x33)

    static let t0 = Date(timeIntervalSince1970: 1_793_188_800) // 2026-10-28T12:00:00Z

    /// A hosted.session.v1 in hostedwire's shape.
    static func sessionDocument(token: String, refresh: String, expiresAt: Date, refreshExpiresAt: Date? = nil) -> Data {
        let refreshExpiry = refreshExpiresAt ?? t0.addingTimeInterval(30 * 86_400)
        return Data(#"{"accountID":"\#(accountID)","expiresAt":"\#(NodeAccountTime.string(expiresAt))","kind":"hosted.session.v1","provider":"apple","refreshExpiresAt":"\#(NodeAccountTime.string(refreshExpiry))","refreshToken":"\#(refresh)","sessionToken":"\#(token)","strongAuthAt":"2026-10-28T12:00:00Z"}"#.utf8)
    }

    static func base64URL(_ text: String) -> String { AccountWireCodec.encodeBase64URL(Data(text.utf8)) }

    static func tenant(bootstrap: String, nodeID: String = nodeID, origin: String = tenantOrigin) -> String {
        #"{"bootstrap":"\#(bootstrap)","createdAt":"2026-10-28T12:00:00Z","id":"\#(tenantID)","kind":"hosted.tenant.v1","nodeID":"\#(nodeID)","origin":"\#(origin)","state":"provisioning","step":"awaiting_genesis"}"#
    }

    // MARK: - Fake Central

    final class Clock: @unchecked Sendable {
        private let lock = NSLock(); private var value: Date
        init(_ value: Date) { self.value = value }
        var now: Date { get { lock.withLock { value } } set { lock.withLock { value = newValue } } }
    }

    /// Holds a handler until opened; counts who is waiting.
    final class Gate: @unchecked Sendable {
        private let lock = NSLock()
        private var opened = false
        private var waiters: [CheckedContinuation<Void, Never>] = []
        private var _arrivals = 0
        var arrivals: Int { lock.withLock { _arrivals } }
        func wait() async {
            await withCheckedContinuation { continuation in
                let resume = lock.withLock { () -> Bool in
                    _arrivals += 1
                    if opened { return true }
                    waiters.append(continuation)
                    return false
                }
                if resume { continuation.resume() }
            }
        }
        func open() {
            let pending = lock.withLock { () -> [CheckedContinuation<Void, Never>] in opened = true; defer { waiters = [] }; return waiters }
            pending.forEach { $0.resume() }
        }
    }

    /// Polls until `condition` holds (a failure after 5 s).
    func eventually(_ what: String, _ condition: () async -> Bool) async {
        let deadline = Date().addingTimeInterval(5)
        while await !condition() {
            guard Date() < deadline else { return XCTFail("timed out waiting for \(what)") }
            try? await Task.sleep(for: .milliseconds(1))
        }
    }

    struct Request: Sendable {
        let method: String, path: String, body: Data, authorization: String?, contentType: String?, timeout: TimeInterval
        var text: String { String(decoding: body, as: UTF8.self) }
    }

    /// Records every request and answers through `handler`.
    final class FakeCentral: AccountHTTPTransport, @unchecked Sendable {
        private let lock = NSLock()
        private var recorded: [Request] = []
        private var _handler: @Sendable (Request) async throws -> AccountHTTPResponse = { _ in AccountHTTPResponse(statusCode: 500, headers: [:], body: Data()) }
        private(set) var maximumResponseBytes: [Int] = []
        var requests: [Request] { lock.withLock { recorded } }
        var handler: @Sendable (Request) async throws -> AccountHTTPResponse {
            get { lock.withLock { _handler } }
            set { lock.withLock { _handler = newValue } }
        }
        func send(_ request: URLRequest) async throws -> AccountHTTPResponse { try await send(request, maximumResponseBytes: .max) }
        func send(_ request: URLRequest, maximumResponseBytes: Int) async throws -> AccountHTTPResponse {
            let value = Request(method: request.httpMethod ?? "GET", path: request.url!.path, body: request.httpBody ?? Data(), authorization: request.value(forHTTPHeaderField: "Authorization"), contentType: request.value(forHTTPHeaderField: "Content-Type"), timeout: request.timeoutInterval)
            let handler = lock.withLock { () -> @Sendable (Request) async throws -> AccountHTTPResponse in
                recorded.append(value); self.maximumResponseBytes.append(maximumResponseBytes); return _handler
            }
            return try await handler(value)
        }
        var paths: [String] { requests.map(\.path) }
    }

    static func ok(_ text: String, status: Int = 200) -> AccountHTTPResponse { ok(Data(text.utf8), status: status) }
    static func ok(_ data: Data, status: Int = 200) -> AccountHTTPResponse { AccountHTTPResponse(statusCode: status, headers: ["Content-Type": "application/json"], body: data) }
    static func refusal(_ code: String, _ status: Int, _ title: String, headers: [String: String] = [:]) -> AccountHTTPResponse {
        AccountHTTPResponse(statusCode: status, headers: headers.merging(["Content-Type": "application/problem+json"]) { a, _ in a }, body: Data(problem(code, status, title).utf8))
    }

    let origin = URL(string: "https://plainpost-api.example.com")!

    func makeClient(central: FakeCentral, store: any HostedSessionStoring, clock: Clock = Clock(t0.addingTimeInterval(60))) -> HostedCentralClient {
        HostedCentralClient(origin: origin, sessions: store, transport: central, now: { clock.now })
    }

    /// A store holding the session `tok1`, valid until `expiresAt`.
    func signedInStore(expiresAt: Date = t0.addingTimeInterval(3600)) throws -> (KeychainHostedSessionStore, InMemoryAccountSecretStore) {
        let secrets = InMemoryAccountSecretStore()
        let store = KeychainHostedSessionStore(secretStore: secrets, accessGroup: nil)
        try store.save(Self.sessionDocument(token: Self.tok1, refresh: Self.refresh1, expiresAt: expiresAt))
        return (store, secrets)
    }

    func assertError(_ expected: HostedCentralError, file: StaticString = #filePath, line: UInt = #line, _ body: () async throws -> Void) async {
        do {
            try await body()
            XCTFail("expected \(expected)", file: file, line: line)
        } catch let error as HostedCentralError {
            XCTAssertEqual(error, expected, file: file, line: line)
        } catch {
            XCTFail("unexpected \(error)", file: file, line: line)
        }
    }

    // MARK: - Tests

    func testSignInBeginsWithThePlatformAndStoresTheFinalizedSession() async throws {
        let central = FakeCentral()
        central.handler = { request in
            switch request.path {
            case "/v1/hosted/sessions/apple/begin": return Self.ok(Self.challenge)
            case "/v1/hosted/sessions/apple/finalize": return Self.ok(Self.session)
            default: return Self.refusal("not_found", 404, "Not Found")
            }
        }
        let secrets = InMemoryAccountSecretStore()
        let store = KeychainHostedSessionStore(secretStore: secrets, accessGroup: nil)
        let client = makeClient(central: central, store: store)
        let hasSessionBefore = await client.hasSession()
        XCTAssertFalse(hasSessionBefore)
        XCTAssertTrue(central.requests.isEmpty, "asking whether there is a session sends nothing")

        let challenge = try await client.beginAppleSignIn(platform: .macos)
        XCTAssertEqual(central.requests[0].text, #"{"kind":"hosted.session-begin.v1","platform":"macos"}"#)
        XCTAssertEqual(central.requests[0].method, "POST")
        XCTAssertNil(central.requests[0].authorization)
        XCTAssertEqual(central.requests[0].contentType, "application/json")
        XCTAssertEqual(central.requests[0].timeout, 30)
        XCTAssertEqual(central.maximumResponseBytes.first, 64 * 1024)
        XCTAssertEqual(challenge.challengeID, Self.challengeID)
        XCTAssertEqual(challenge.nonce, Data((0 ..< 32).map(UInt8.init)))
        XCTAssertEqual(challenge.expiresAt, Self.t0.addingTimeInterval(300))

        let session = try await client.finishAppleSignIn(challengeID: challenge.challengeID, identityToken: "apple.identity.token")
        XCTAssertEqual(central.requests[1].text, #"{"challengeID":"6f9c1a2e-3b4d-4e5f-8a6b-7c8d9e0f1a2b","identityToken":"apple.identity.token","kind":"hosted.session-finalize.v1"}"#)
        XCTAssertNil(central.requests[1].authorization)
        XCTAssertEqual(session.accountID, Self.accountID)
        XCTAssertEqual(session.sessionToken, Self.tok1)
        XCTAssertEqual(session.refreshToken, Self.refresh1)
        XCTAssertEqual(session.expiresAt, Self.t0.addingTimeInterval(3600))
        XCTAssertEqual(session.refreshExpiresAt, Self.t0.addingTimeInterval(30 * 86_400))
        XCTAssertEqual(session.strongAuthAt, Self.t0)
        XCTAssertEqual(try store.load()?.accountID, Self.accountID)
        // The bytes as received are the Keychain item.
        XCTAssertEqual(secrets.records[KeychainHostedSessionStore.storageKey(accessGroup: nil)]?.value, Data(Self.session.utf8))
        let hasSessionAfter = await client.hasSession()
        XCTAssertTrue(hasSessionAfter)

        _ = try await client.beginAppleSignIn(platform: .ios)
        XCTAssertEqual(central.requests[2].text, #"{"kind":"hosted.session-begin.v1","platform":"ios"}"#)
    }

    func testEveryHostedRouteCarriesTheSessionHeader() async throws {
        let central = FakeCentral()
        central.handler = { request in
            switch request.path {
            case "/v1/hosted/status", "/v1/hosted/invites/redeem": return Self.ok(Self.statusActive)
            case "/v1/hosted/tenants": return Self.ok(Self.tenantPlacing, status: 202)
            case "/v1/hosted/tenants/\(Self.tenantID)": return Self.ok(Self.tenantPlacing)
            case "/v1/hosted/tenants/\(Self.tenantID)/erase": return Self.ok(Self.tenantErasing, status: 202)
            case "/v1/hosted/tenants/\(Self.tenantID)/start-over": return Self.ok(Self.tenantReadyScheduled, status: 202)
            case "/v1/hosted/tenants/\(Self.tenantID)/access-audit": return Self.ok(Self.audit)
            default: return Self.refusal("not_found", 404, "Not Found")
            }
        }
        let (store, _) = try signedInStore()
        let client = makeClient(central: central, store: store)
        let status = try await client.status()
        XCTAssertEqual(status.account, .active)
        _ = try await client.redeemInvite("  BETA-1234\n")
        _ = try await client.createTenant(clientRequestID: UUID(uuidString: "A1B2C3D4-E5F6-4A7B-8C9D-0E1F2A3B4C5D")!)
        _ = try await client.tenant(id: Self.tenantID)
        _ = try await client.eraseTenant(id: Self.tenantID, eraseAuthorization: nil, deletionOrder: nil)
        _ = try await client.startOver(tenantID: Self.tenantID)
        let audit = try await client.accessAudit(tenantID: Self.tenantID)
        XCTAssertEqual(audit.document, Data(Self.audit.utf8))
        XCTAssertEqual(audit.events, [HostedAccessAudit.Event(at: Self.t0, reason: "Ticket 42: Node unreachable", operators: ["alice", "bob"])])

        XCTAssertEqual(central.requests.map { "\($0.method) \($0.path)" }, [
            "GET /v1/hosted/status",
            "POST /v1/hosted/invites/redeem",
            "POST /v1/hosted/tenants",
            "GET /v1/hosted/tenants/\(Self.tenantID)",
            "POST /v1/hosted/tenants/\(Self.tenantID)/erase",
            "POST /v1/hosted/tenants/\(Self.tenantID)/start-over",
            "GET /v1/hosted/tenants/\(Self.tenantID)/access-audit",
        ])
        for request in central.requests {
            XCTAssertEqual(request.authorization, "PlainpostHosted \(Self.tok1)", request.path)
            XCTAssertEqual(request.timeout, 30, request.path)
        }
        XCTAssertEqual(central.requests[1].text, #"{"code":"BETA-1234","kind":"hosted.invite-redeem.v1"}"#)
        XCTAssertTrue(central.maximumResponseBytes.allSatisfy { $0 == 64 * 1024 })
    }

    func testStartOverSendsItsKindAndReadsTheSchedule() async throws {
        let central = FakeCentral()
        central.handler = { _ in Self.ok(Self.tenantReadyScheduled, status: 202) }
        let (store, _) = try signedInStore()
        let client = makeClient(central: central, store: store)
        let tenant = try await client.startOver(tenantID: Self.tenantID)
        XCTAssertEqual(central.requests.last?.text, #"{"kind":"hosted.tenant-start-over.v1"}"#)
        XCTAssertEqual(tenant.state, .ready)
        XCTAssertEqual(tenant.eraseScheduledAt, Self.t0.addingTimeInterval(7 * 86_400))
        XCTAssertEqual(tenant.nodeID, Self.nodeID)
        XCTAssertEqual(tenant.origin, Self.tenantOrigin)
        XCTAssertNil(tenant.bootstrap)

        // eraseScheduledAt belongs to a ready tenant only (P1-3 Ruling 14).
        let provisioning = Self.tenantReadyScheduled.replacingOccurrences(of: #""state":"ready""#, with: #""state":"provisioning""#)
        central.handler = { _ in Self.ok(provisioning, status: 202) }
        await assertError(.untrusted) { _ = try await client.startOver(tenantID: Self.tenantID) }

        // A 200 where 202 is the answer, or another tenant, is not trusted.
        central.handler = { _ in Self.ok(Self.tenantReadyScheduled, status: 200) }
        await assertError(.untrusted) { _ = try await client.startOver(tenantID: Self.tenantID) }
        central.handler = { _ in Self.ok(Self.tenantReadyScheduled.replacingOccurrences(of: Self.tenantID, with: "7e57e000-0000-4000-8000-0000000000bb"), status: 202) }
        await assertError(.untrusted) { _ = try await client.startOver(tenantID: Self.tenantID) }
    }

    func testAnExpiredSessionIsRefreshedOnceThenSignInIsRequired() async throws {
        let central = FakeCentral()
        let session2 = Self.sessionDocument(token: Self.tok2, refresh: Self.refresh2, expiresAt: Self.t0.addingTimeInterval(7200))
        central.handler = { request in
            switch request.path {
            case "/v1/hosted/sessions/refresh": return Self.ok(session2)
            case "/v1/hosted/status":
                return request.authorization == "PlainpostHosted \(Self.tok2)" ? Self.ok(Self.statusActive) : Self.refusal("unauthenticated", 401, "Unauthorized")
            default: return Self.refusal("not_found", 404, "Not Found")
            }
        }
        let (store, _) = try signedInStore()
        let client = makeClient(central: central, store: store)
        _ = try await client.status()
        XCTAssertEqual(central.paths, ["/v1/hosted/status", "/v1/hosted/sessions/refresh", "/v1/hosted/status"])
        XCTAssertEqual(central.requests[1].text, #"{"kind":"hosted.session-refresh.v1","refreshToken":"\#(Self.refresh1)"}"#)
        XCTAssertNil(central.requests[1].authorization)
        XCTAssertEqual(central.requests[2].authorization, "PlainpostHosted \(Self.tok2)")
        XCTAssertEqual(try store.load()?.sessionToken, Self.tok2)

        // The rotated session is refused too: one refresh, answered 401, and sign-in is required.
        central.handler = { request in
            request.path == "/v1/hosted/sessions/refresh" ? Self.refusal("unauthenticated", 401, "Unauthorized") : Self.refusal("unauthenticated", 401, "Unauthorized")
        }
        let before = central.requests.count
        await assertError(.signInRequired) { _ = try await client.status() }
        XCTAssertEqual(Array(central.paths.dropFirst(before)), ["/v1/hosted/status", "/v1/hosted/sessions/refresh"])
        XCTAssertNil(try store.load())
        let hasSession = await client.hasSession()
        XCTAssertFalse(hasSession)

        // With no session, nothing is sent.
        let after = central.requests.count
        await assertError(.signInRequired) { _ = try await client.status() }
        XCTAssertEqual(central.requests.count, after)
    }

    func testASessionNearExpiryIsRefreshedBeforeTheRequest() async throws {
        let central = FakeCentral()
        let clock = Clock(Self.t0.addingTimeInterval(3570)) // the session expires 30 s from now
        let session2 = Self.sessionDocument(token: Self.tok2, refresh: Self.refresh2, expiresAt: Self.t0.addingTimeInterval(7170))
        central.handler = { request in
            request.path == "/v1/hosted/sessions/refresh" ? Self.ok(session2) : Self.ok(Self.statusActive)
        }
        let (store, _) = try signedInStore()
        let client = makeClient(central: central, store: store, clock: clock)
        _ = try await client.status()
        XCTAssertEqual(central.paths, ["/v1/hosted/sessions/refresh", "/v1/hosted/status"])
        XCTAssertEqual(central.requests[1].authorization, "PlainpostHosted \(Self.tok2)")
        let current = try await client.session()
        XCTAssertEqual(current.sessionToken, Self.tok2)
        XCTAssertEqual(central.requests.count, 2, "a fresh session is not refreshed again")

        // A refresh token past its expiry asks for Sign in with Apple, sending nothing.
        clock.now = Self.t0.addingTimeInterval(31 * 86_400)
        await assertError(.signInRequired) { _ = try await client.status() }
        XCTAssertEqual(central.requests.count, 2)
    }

    func testWarningEmailRoutes() async throws {
        let central = FakeCentral()
        central.handler = { request in
            switch request.path {
            case "/v1/hosted/email" where request.method == "POST": return Self.ok(#"{"kind":"hosted.email.v1","pendingAddress":"a@example.test","state":"pending"}"#, status: 202)
            case "/v1/hosted/email/verify": return Self.ok(#"{"address":"a@example.test","kind":"hosted.email.v1","state":"verified"}"#)
            case "/v1/hosted/email": return AccountHTTPResponse(statusCode: 204, headers: [:], body: Data())
            default: return Self.refusal("not_found", 404, "Not Found")
            }
        }
        let (store, _) = try signedInStore()
        let client = makeClient(central: central, store: store)
        let pending = try await client.beginEmail(address: "a@example.test")
        XCTAssertEqual(pending, HostedEmail(state: .pending, address: nil, pendingAddress: "a@example.test"))
        let verified = try await client.verifyEmail(code: "123456")
        XCTAssertEqual(verified, HostedEmail(state: .verified, address: "a@example.test", pendingAddress: nil))
        try await client.deleteEmail()
        XCTAssertEqual(central.requests.map { "\($0.method) \($0.path)" }, ["POST /v1/hosted/email", "POST /v1/hosted/email/verify", "DELETE /v1/hosted/email"])
        XCTAssertEqual(central.requests[0].body, Data(#"{"address":"a@example.test","kind":"hosted.email-begin.v1"}"#.utf8))
        XCTAssertEqual(central.requests[1].body, Data(#"{"code":"123456","kind":"hosted.email-verify.v1"}"#.utf8))
    }

    /// A byte-exact copy of what hostedwire encodes.
    func testStatusListsTenantsWithAudienceAndOwner() throws {
        let personal = #"{"audience":"personal","createdAt":"2026-10-28T12:00:00Z","id":"7e57e000-0000-4000-8000-0000000000aa","kind":"hosted.tenant.v1","owner":{"id":"0b0b0b0b-0000-4000-8000-000000000001","kind":"person"},"state":"ready"}"#
        let team = #"{"audience":"team","createdAt":"2026-10-28T12:00:00Z","id":"7e57e000-0000-4000-8000-0000000000bb","kind":"hosted.tenant.v1","owner":{"id":"6f1e3c2a-9b8d-4e7f-a6b5-c4d3e2f1a0b9","kind":"organisation"},"state":"provisioning","step":"placing"}"#
        // A team tenant listed first still leaves the personal one as the app's tenant.
        let status = try HostedSyncWire.decodeStatus(Data(#"{"account":"active","entitlements":[],"kind":"hosted.status.v1","tenants":[\#(team),\#(personal)]}"#.utf8))
        XCTAssertEqual(status.tenants.map(\.id), ["7e57e000-0000-4000-8000-0000000000bb", Self.tenantID])
        XCTAssertEqual(status.tenants.first?.audience, .team)
        XCTAssertEqual(status.tenants.first?.owner, HostedTenant.Owner(kind: .organisation, id: "6f1e3c2a-9b8d-4e7f-a6b5-c4d3e2f1a0b9"))
        XCTAssertEqual(status.tenant?.id, Self.tenantID)
        XCTAssertEqual(status.tenant?.owner, HostedTenant.Owner(kind: .person, id: Self.accountID))
        // Only a team tenant: the person has no tenant of their own yet.
        XCTAssertNil(try HostedSyncWire.decodeStatus(Data(#"{"account":"active","entitlements":[],"kind":"hosted.status.v1","tenants":[\#(team)]}"#.utf8)).tenant)
        // No tenants member at all, as from a Central before tenants[]: none.
        XCTAssertEqual(try HostedSyncWire.decodeStatus(Data(Self.statusSuspended.utf8)).tenants, [])
        for refused in [
            #"{"account":"active","entitlements":[],"kind":"hosted.status.v1","tenants":{}}"#,
            #"{"account":"active","entitlements":[],"kind":"hosted.status.v1","tenants":[null]}"#,
            #"{"account":"active","entitlements":[],"kind":"hosted.status.v1","tenants":[\#(personal.replacingOccurrences(of: #""kind":"person""#, with: #""kind":"organisation""#))]}"#,
            #"{"account":"active","entitlements":[],"kind":"hosted.status.v1","tenants":[\#(personal.replacingOccurrences(of: #""audience":"personal","#, with: ""))]}"#,
            #"{"account":"active","entitlements":[],"kind":"hosted.status.v1","tenants":[\#(personal.replacingOccurrences(of: #""audience":"personal""#, with: #""audience":"family""#))]}"#,
            #"{"account":"active","entitlements":[],"kind":"hosted.status.v1","tenants":[\#(Array(repeating: personal, count: 17).joined(separator: ","))]}"#,
        ] {
            XCTAssertThrowsError(try HostedSyncWire.decodeStatus(Data(refused.utf8)), refused)
        }
    }

    func testASessionNamesItsProvider() throws {
        let session = try HostedSyncWire.decodeSession(Data(Self.session.utf8))
        XCTAssertEqual(session.provider, HostedSyncWire.providerApple)
        XCTAssertEqual(session.strongAuthAt, Self.t0)
        let email = Self.session.replacingOccurrences(of: #""provider":"apple""#, with: #""provider":"email""#)
        XCTAssertEqual(try HostedSyncWire.decodeSession(Data(email.utf8)).provider, "email")
        for refused in [
            Self.session.replacingOccurrences(of: #""provider":"apple","#, with: ""),
            Self.session.replacingOccurrences(of: #""provider":"apple""#, with: #""provider":"Apple""#),
            Self.session.replacingOccurrences(of: #""provider":"apple""#, with: #""provider":"a/b""#),
            // A session stored by a build before providers: sign in again.
            Self.session.replacingOccurrences(of: #""strongAuthAt""#, with: #""appleSignedInAt""#),
        ] {
            XCTAssertThrowsError(try HostedSyncWire.decodeSession(Data(refused.utf8)), refused)
        }
        XCTAssertEqual(HostedSyncWire.sessionPath(provider: HostedSyncWire.providerApple, "begin"), "/v1/hosted/sessions/apple/begin")
    }

    func testStatusDecodesPausesAtAndErasesAt() throws {
        let grace = #"{"account":"grace","entitlements":[],"kind":"hosted.status.v1","pausesAt":"2026-11-20T12:00:00Z"}"#
        let paused = #"{"account":"paused","entitlements":[],"erasesAt":"2026-12-20T12:00:00Z","kind":"hosted.status.v1"}"#
        XCTAssertEqual(try HostedSyncWire.decodeStatus(Data(grace.utf8)).pausesAt, ISO8601DateFormatter().date(from: "2026-11-20T12:00:00Z"))
        XCTAssertEqual(try HostedSyncWire.decodeStatus(Data(paused.utf8)).erasesAt, ISO8601DateFormatter().date(from: "2026-12-20T12:00:00Z"))
    }

    /// Central never sends an address in the status (index C9), so one can't open anywhere.
    func testStatusReadsNoRenewalAddress() throws {
        let status = try HostedSyncWire.decodeStatus(Data(#"{"account":"paused","entitlements":[],"kind":"hosted.status.v1","renewalURL":"https://plainpost.dev/renew"}"#.utf8))
        XCTAssertFalse(String(describing: status).contains("plainpost.dev"))
    }

    func testStatusCarriesTheEmail() throws {
        let document = #"{"account":"active","email":{"address":"a@example.test","kind":"hosted.email.v1","state":"undeliverable"},"entitlements":[],"kind":"hosted.status.v1"}"#
        XCTAssertEqual(try HostedSyncWire.decodeStatus(Data(document.utf8)).email, HostedEmail(state: .undeliverable, address: "a@example.test", pendingAddress: nil))
        XCTAssertNil(try HostedSyncWire.decodeStatus(Data(Self.statusSuspended.utf8)).email)
        let unknown = #"{"account":"active","email":{"kind":"hosted.email.v1","state":"other"},"entitlements":[],"kind":"hosted.status.v1"}"#
        XCTAssertThrowsError(try HostedSyncWire.decodeStatus(Data(unknown.utf8)))
    }

    func testProblemsMapToTheClosedSet() async throws {
        let central = FakeCentral()
        let (store, _) = try signedInStore()
        let client = makeClient(central: central, store: store)
        let cases: [(AccountHTTPResponse, HostedCentralError)] = [
            (Self.refusal("invite_invalid", 409, "Conflict"), .refused(.inviteInvalid)),
            (Self.refusal("email_invalid", 400, "Bad Request"), .refused(.emailInvalid)),
            (Self.refusal("email_code_invalid", 409, "Conflict"), .refused(.emailCodeInvalid)),
            (Self.refusal("email_code_expired", 409, "Conflict"), .refused(.emailCodeExpired)),
            (Self.refusal("email_unavailable", 503, "Service Unavailable"), .refused(.emailUnavailable)),
            (Self.refusal("invite_required", 403, "Forbidden"), .refused(.inviteRequired)),
            (Self.refusal("tenant_exists", 409, "Conflict"), .refused(.tenantExists)),
            (Self.refusal("recent_sign_in_required", 403, "Forbidden"), .refused(.recentSignInRequired)),
            (Self.refusal("not_found", 404, "Not Found"), .refused(.notFound)),
            (Self.refusal("invalid_request", 400, "Bad Request"), .refused(.invalidRequest)),
            (Self.refusal("rate_limited", 429, "Too Many Requests", headers: ["Retry-After": "7"]), .unreachable(retryAfter: 7)),
            (Self.refusal("rate_limited", 429, "Too Many Requests"), .unreachable(retryAfter: nil)),
            (Self.refusal("unavailable", 503, "Service Unavailable", headers: ["retry-after": "30"]), .unreachable(retryAfter: 30)),
            (Self.refusal("unavailable", 503, "Service Unavailable"), .unreachable(retryAfter: nil)),
            (AccountHTTPResponse(statusCode: 503, headers: [:], body: Data("<html>busy</html>".utf8)), .unreachable(retryAfter: nil)),
            (AccountHTTPResponse(statusCode: 502, headers: ["Content-Type": "application/problem+json"], body: Data(Self.problem("teapot", 502, "Bad Gateway").utf8)), .unreachable(retryAfter: nil)),
            (Self.refusal("teapot", 409, "Conflict"), .untrusted),
            (AccountHTTPResponse(statusCode: 409, headers: [:], body: Data("{}".utf8)), .untrusted),
            // A known code in a body that isn't a hosted problem (another kind, or not problem+json).
            (AccountHTTPResponse(statusCode: 409, headers: ["Content-Type": "application/problem+json"], body: Data(#"{"code":"invite_invalid","kind":"central.link-problem.v1"}"#.utf8)), .untrusted),
            (AccountHTTPResponse(statusCode: 409, headers: ["Content-Type": "application/json"], body: Data(Self.problem("invite_invalid", 409, "Conflict").utf8)), .untrusted),
        ]
        for (response, expected) in cases {
            central.handler = { _ in response }
            await assertError(expected) { _ = try await client.redeemInvite("BETA-1234") }
        }
        central.handler = { _ in throw URLError(.notConnectedToInternet) }
        await assertError(.unreachable(retryAfter: nil)) { _ = try await client.status() }
        central.handler = { _ in throw AccountRuntimeError.transportFailure }
        await assertError(.unreachable(retryAfter: nil)) { _ = try await client.beginAppleSignIn(platform: .ios) }
        // Sign-in refusals are named, not treated as an expired session.
        central.handler = { _ in Self.refusal("apple_refused", 401, "Unauthorized") }
        await assertError(.refused(.appleRefused)) { _ = try await client.finishAppleSignIn(challengeID: Self.challengeID, identityToken: "apple.identity.token") }
        // A well-formed answer of the wrong kind.
        central.handler = { _ in Self.ok(Self.tenantPlacing) }
        await assertError(.untrusted) { _ = try await client.status() }
    }

    func testTenantCreateIsIdempotentByRequestID() async throws {
        let central = FakeCentral()
        central.handler = { _ in Self.ok(Self.tenantPlacing, status: 202) }
        let (store, _) = try signedInStore()
        let client = makeClient(central: central, store: store)
        let requestID = UUID(uuidString: "A1B2C3D4-E5F6-4A7B-8C9D-0E1F2A3B4C5D")!
        let first = try await client.createTenant(clientRequestID: requestID)
        let second = try await client.createTenant(clientRequestID: requestID)
        let expected = #"{"audience":"personal","clientRequestID":"a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d","kind":"hosted.tenant-create.v1","region":"eu"}"#
        XCTAssertEqual(central.requests.map(\.text), [expected, expected])
        XCTAssertEqual(first, second)
        XCTAssertEqual(first.id, Self.tenantID)
        XCTAssertEqual(first.state, .provisioning)
        XCTAssertEqual(first.step, .placing)
        XCTAssertEqual(first.createdAt, Self.t0)
        XCTAssertNil(first.origin)
        XCTAssertNil(first.nodeID)

        central.handler = { _ in Self.ok(Self.tenantFailed, status: 202) }
        let failed = try await client.createTenant(clientRequestID: requestID)
        XCTAssertEqual(failed.state, .failed)
        XCTAssertEqual(failed.failure, HostedTenant.Failure(code: "placement_failed", retryable: true))

        central.handler = { _ in Self.ok(Self.tenantErasing) }
        let erasing = try await client.tenant(id: Self.tenantID)
        XCTAssertEqual(erasing.erase, HostedTenant.Erase(phase: "destroying_key", keyDestroyedAt: Self.t0.addingTimeInterval(60), purgedAt: nil))

        central.handler = { _ in Self.refusal("tenant_exists", 409, "Conflict") }
        await assertError(.refused(.tenantExists)) { _ = try await client.createTenant(clientRequestID: requestID) }
    }

    func testTheBootstrapIsReadAsTheBytesSyncControlSent() async throws {
        let central = FakeCentral()
        let (store, _) = try signedInStore()
        let client = makeClient(central: central, store: store)
        // hostedwire's own encoding of the file's bytes.
        XCTAssertTrue(Self.tenantProvisioning.contains(Self.base64URL(Self.bootstrapFile)))
        central.handler = { _ in Self.ok(Self.tenantProvisioning) }
        let tenant = try await client.tenant(id: Self.tenantID)
        let profile = try XCTUnwrap(tenant.bootstrap)
        XCTAssertEqual(profile.capabilityID, Data((1 ... 16).map(UInt8.init)))
        XCTAssertEqual(profile.purpose, .genesis)
        XCTAssertEqual(profile.nodeDeviceID.rawValue, Self.nodeID)
        XCTAssertEqual(profile.canonicalOrigin.url.absoluteString, Self.tenantOrigin)
        XCTAssertEqual(profile, try SyncNodeBootstrapProfile.decode(Data(Self.bootstrapFile.utf8)))
        XCTAssertEqual(tenant.step, .awaitingGenesis)

        // A file one byte longer (another origin) needs padding in standard base64.
        let longerOrigin = "https://t-7f3ab.eu.plainpost.dev:443"
        let longerFile = Self.bootstrapFile.replacingOccurrences(of: Self.tenantOrigin, with: longerOrigin)
        let unpadded = Self.base64URL(longerFile)
        let padded = unpadded + String(repeating: "=", count: (4 - unpadded.count % 4) % 4)
        XCTAssertNotEqual(padded, unpadded)
        central.handler = { _ in Self.ok(Self.tenant(bootstrap: unpadded, origin: longerOrigin)) }
        let longer = try await client.tenant(id: Self.tenantID)
        XCTAssertEqual(longer.bootstrap?.canonicalOrigin.url.absoluteString, longerOrigin)
        let oversized = AccountWireCodec.encodeBase64URL(Data(Self.bootstrapFile.utf8) + Data(repeating: 0x20, count: 8 * 1024))
        let refused = [
            Self.tenant(bootstrap: padded, origin: longerOrigin),
            Self.tenant(bootstrap: oversized),
            Self.tenant(bootstrap: Self.base64URL(Self.bootstrapFile + "\n")),
        ]
        for document in refused {
            central.handler = { _ in Self.ok(document) }
            await assertError(.untrusted) { _ = try await client.tenant(id: Self.tenantID) }
        }
        // The same bytes inside a status answer are read the same way.
        let status = #"{"account":"active","entitlements":["hosted_sync.beta","push"],"kind":"hosted.status.v1","tenants":[\#(Self.tenantProvisioning)]}"#
        central.handler = { _ in Self.ok(status) }
        let read = try await client.status()
        XCTAssertEqual(read.tenant?.bootstrap, profile)
    }

    func testTheBeginNonceIsUsedVerbatim() async throws {
        let central = FakeCentral()
        let client = makeClient(central: central, store: KeychainHostedSessionStore(secretStore: InMemoryAccountSecretStore(), accessGroup: nil))
        central.handler = { _ in Self.ok(Self.challenge) }
        let challenge = try await client.beginAppleSignIn(platform: .ios)
        XCTAssertEqual(challenge.nonce.count, 32)
        XCTAssertEqual(AccountWireCodec.encodeBase64URL(challenge.nonce), Self.nonceText)

        let short = AccountWireCodec.encodeBase64URL(Data(repeating: 1, count: 31))
        let padded = Self.nonceText + "="
        // The last character's two unused bits set: the same bytes, another spelling.
        let nonCanonical = String(Self.nonceText.dropLast()) + "9"
        XCTAssertEqual(Data(base64Encoded: (String(Self.nonceText.dropLast()) + "8=")), Data(base64Encoded: nonCanonical + "="))
        for nonce in [short, padded, nonCanonical, "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh+/", ""] {
            let document = Self.challenge.replacingOccurrences(of: Self.nonceText, with: nonce)
            central.handler = { _ in Self.ok(document) }
            await assertError(.untrusted) { _ = try await client.beginAppleSignIn(platform: .ios) }
        }
        // An upper-case challenge ID is not hostedwire's spelling.
        central.handler = { _ in Self.ok(Self.challenge.replacingOccurrences(of: Self.challengeID, with: Self.challengeID.uppercased())) }
        await assertError(.untrusted) { _ = try await client.beginAppleSignIn(platform: .ios) }
    }

    func testConcurrentRequestsShareOneRefreshAndTheRotatedSessionIsStoredFirst() async throws {
        let central = FakeCentral()
        let clock = Clock(Self.t0.addingTimeInterval(3600 + 10)) // expired
        let (store, secrets) = try signedInStore()
        let session2 = Self.sessionDocument(token: Self.tok2, refresh: Self.refresh2, expiresAt: Self.t0.addingTimeInterval(7200))
        let key = KeychainHostedSessionStore.storageKey(accessGroup: nil)
        let storedBeforeUse = Clock(.distantPast) // reused as a flag box: distantFuture = a violation
        let gate = Gate()
        central.handler = { request in
            switch request.path {
            case "/v1/hosted/sessions/refresh":
                await gate.wait()
                return Self.ok(session2)
            default:
                if request.authorization == "PlainpostHosted \(Self.tok2)", secrets.records[key]?.value != session2 {
                    storedBeforeUse.now = .distantFuture
                }
                return Self.ok(Self.statusActive)
            }
        }
        let client = makeClient(central: central, store: store, clock: clock)
        async let first = client.status()
        async let second = client.status()
        // Both calls are in flight: one holds the refresh at the gate, the other joined it.
        await eventually("the refresh to start") { gate.arrivals == 1 }
        await eventually("the second caller to join the refresh") { await client.refreshJoins == 1 }
        gate.open()
        _ = try await (first, second)
        XCTAssertEqual(central.paths.filter { $0 == "/v1/hosted/sessions/refresh" }.count, 1)
        XCTAssertEqual(central.requests.filter { $0.path == "/v1/hosted/status" }.map(\.authorization), ["PlainpostHosted \(Self.tok2)", "PlainpostHosted \(Self.tok2)"])
        XCTAssertEqual(storedBeforeUse.now, .distantPast, "a request used tok-2 before the Keychain held it")
        XCTAssertEqual(secrets.records[key]?.value, session2)

        // The old refresh token reused (theft, or a lost answer): Central answers 401 and the slot is cleared.
        clock.now = Self.t0.addingTimeInterval(7200 + 10)
        central.handler = { request in
            request.path == "/v1/hosted/sessions/refresh" ? Self.refusal("unauthenticated", 401, "Unauthorized") : Self.ok(Self.statusActive)
        }
        await assertError(.signInRequired) { _ = try await client.status() }
        XCTAssertNil(secrets.records[key])
        XCTAssertEqual(central.paths.last, "/v1/hosted/sessions/refresh")
    }

    func testARotatedSessionThatCannotBeStoredIsKeptAndStoredLater() async throws {
        let central = FakeCentral()
        let clock = Clock(Self.t0.addingTimeInterval(3600 + 10))
        let secrets = FlakySecretStore()
        let store = KeychainHostedSessionStore(secretStore: secrets, accessGroup: nil)
        try store.save(Self.sessionDocument(token: Self.tok1, refresh: Self.refresh1, expiresAt: Self.t0.addingTimeInterval(3600)))
        let session2 = Self.sessionDocument(token: Self.tok2, refresh: Self.refresh2, expiresAt: Self.t0.addingTimeInterval(7200))
        central.handler = { request in request.path == "/v1/hosted/sessions/refresh" ? Self.ok(session2) : Self.ok(Self.statusActive) }
        let client = makeClient(central: central, store: store, clock: clock)
        secrets.failing = true
        _ = try await client.status()
        XCTAssertEqual(central.requests.last?.authorization, "PlainpostHosted \(Self.tok2)")
        secrets.failing = false
        XCTAssertNotEqual(try store.load()?.sessionToken, Self.tok2)
        _ = try await client.status()
        XCTAssertEqual(try store.load()?.sessionToken, Self.tok2, "the write is retried on the next call")
        XCTAssertEqual(central.paths.filter { $0 == "/v1/hosted/sessions/refresh" }.count, 1)
    }

    func testSigningOutDuringARefreshDropsItsAnswer() async throws {
        let central = FakeCentral()
        let clock = Clock(Self.t0.addingTimeInterval(3600 + 10)) // expired
        let (store, secrets) = try signedInStore()
        let session2 = Self.sessionDocument(token: Self.tok2, refresh: Self.refresh2, expiresAt: Self.t0.addingTimeInterval(7200))
        let gate = Gate()
        central.handler = { request in
            if request.path == "/v1/hosted/sessions/refresh" {
                await gate.wait()
                return Self.ok(session2)
            }
            return Self.ok(Self.statusActive)
        }
        let client = makeClient(central: central, store: store, clock: clock)
        let call = Task { try await client.status() }
        await eventually("the refresh to start") { gate.arrivals == 1 }
        await client.signOut()
        gate.open()
        do {
            _ = try await call.value
            XCTFail("the signed-out call finished")
        } catch {
            XCTAssertEqual(error as? HostedCentralError, .signInRequired)
        }
        XCTAssertNil(try store.load())
        XCTAssertTrue(secrets.records.isEmpty)
        let hasSession = await client.hasSession()
        XCTAssertFalse(hasSession, "no session is cached either")
        XCTAssertEqual(central.paths, ["/v1/hosted/sessions/refresh"], "the rotated token was never used")

        // A sign-in afterwards works and isn't overwritten by anything left over.
        central.handler = { _ in Self.ok(Self.session) }
        _ = try await client.finishAppleSignIn(challengeID: Self.challengeID, identityToken: "apple.identity.token")
        XCTAssertEqual(try store.load()?.sessionToken, Self.tok1)
    }

    func testALapsedAccountIsNamed() async throws {
        let central = FakeCentral()
        central.handler = { _ in Self.refusal("access_lapsed", 403, "Forbidden") }
        let (store, _) = try signedInStore()
        let client = makeClient(central: central, store: store)
        await assertError(.refused(.accessLapsed)) { _ = try await client.createTenant(clientRequestID: UUID()) }
    }

    func testASuspendedAccountIsNamed() async throws {
        let central = FakeCentral()
        central.handler = { _ in Self.refusal("account_suspended", 403, "Forbidden") }
        let (store, _) = try signedInStore()
        let client = makeClient(central: central, store: store)
        await assertError(.refused(.accountSuspended)) { _ = try await client.createTenant(clientRequestID: UUID()) }
        await assertError(.refused(.accountSuspended)) { _ = try await client.redeemInvite("BETA-1234") }
        central.handler = { _ in Self.ok(Self.statusSuspended) }
        let status = try await client.status()
        XCTAssertEqual(status.account, .suspended)
        XCTAssertEqual(status.entitlements, [])
        XCTAssertNil(status.tenant)
    }

    func testABootstrapThatDisagreesWithItsTenantIsRefused() async throws {
        let central = FakeCentral()
        let (store, _) = try signedInStore()
        let client = makeClient(central: central, store: store)
        let file = Self.bootstrapFile
        let otherNode = "22222222-2222-4222-8222-222222222222"
        let refused = [
            // nodeDeviceID ≠ the tenant's nodeID
            Self.tenant(bootstrap: Self.base64URL(file.replacingOccurrences(of: Self.nodeID, with: otherNode))),
            Self.tenant(bootstrap: Self.base64URL(file), nodeID: otherNode),
            // canonicalOrigin ≠ the tenant's origin
            Self.tenant(bootstrap: Self.base64URL(file.replacingOccurrences(of: "t-7f3a", with: "t-0000"))),
            Self.tenant(bootstrap: Self.base64URL(file), origin: "https://t-7f3a.eu.plainpost.dev:8443"),
            // a replacement file is never a hosted genesis
            Self.tenant(bootstrap: Self.base64URL(file.replacingOccurrences(of: #""purpose":"genesis""#, with: #""purpose":"replace""#))),
            // a bootstrap with no nodeID or origin to check it against
            #"{"bootstrap":"\#(Self.base64URL(file))","createdAt":"2026-10-28T12:00:00Z","id":"\#(Self.tenantID)","kind":"hosted.tenant.v1","state":"provisioning","step":"awaiting_genesis"}"#,
        ]
        for document in refused {
            central.handler = { _ in Self.ok(document) }
            await assertError(.untrusted) { _ = try await client.tenant(id: Self.tenantID) }
            let status = #"{"account":"active","entitlements":[],"kind":"hosted.status.v1","tenants":[\#(document)]}"#
            central.handler = { _ in Self.ok(status) }
            await assertError(.untrusted) { _ = try await client.status() }
        }
    }

    func testEraseSendsTheOrderOrNothing() async throws {
        let central = FakeCentral()
        central.handler = { _ in Self.ok(Self.tenantErasing, status: 202) }
        let (store, _) = try signedInStore()
        let client = makeClient(central: central, store: store)
        let order = try NodeSignedDocumentV1(kind: CentralLinkKind.deletionOrder, payload: Data(#"{"a":1}"#.utf8), signature: Data(repeating: 7, count: 64))
        let authorization = try NodeSignedDocumentV1(kind: "node-account.erase-authorization.v1", payload: Data(#"{"b":2}"#.utf8), signature: Data(repeating: 9, count: 64)).encoded
        let tenant = try await client.eraseTenant(id: Self.tenantID, eraseAuthorization: authorization, deletionOrder: order)
        XCTAssertEqual(tenant.state, .erasing)
        XCTAssertEqual(central.requests.last?.text, Self.eraseBoth, "hostedwire's encoding of the same request")
        XCTAssertEqual(central.requests.last?.path, "/v1/hosted/tenants/\(Self.tenantID)/erase")

        _ = try await client.eraseTenant(id: Self.tenantID, eraseAuthorization: authorization, deletionOrder: nil)
        XCTAssertEqual(central.requests.last?.text, #"{"eraseAuthorization":\#(String(decoding: authorization, as: UTF8.self)),"kind":"hosted.tenant-erase.v1"}"#)

        _ = try await client.eraseTenant(id: Self.tenantID, eraseAuthorization: nil, deletionOrder: nil)
        XCTAssertEqual(central.requests.last?.text, #"{"kind":"hosted.tenant-erase.v1"}"#)

        // Bytes that aren't the Node's erase authorization are never sent.
        let sent = central.requests.count
        await assertError(.untrusted) { _ = try await client.eraseTenant(id: Self.tenantID, eraseAuthorization: order.encoded, deletionOrder: nil) }
        await assertError(.untrusted) { _ = try await client.eraseTenant(id: Self.tenantID, eraseAuthorization: Data("not json".utf8), deletionOrder: nil) }
        XCTAssertEqual(central.requests.count, sent)

        central.handler = { _ in Self.refusal("erase_authorization_invalid", 403, "Forbidden") }
        await assertError(.refused(.eraseAuthorizationInvalid)) { _ = try await client.eraseTenant(id: Self.tenantID, eraseAuthorization: authorization, deletionOrder: nil) }
        central.handler = { _ in Self.refusal("erase_authorization_required", 403, "Forbidden") }
        await assertError(.refused(.eraseAuthorizationRequired)) { _ = try await client.eraseTenant(id: Self.tenantID, eraseAuthorization: nil, deletionOrder: nil) }
    }

    func testStatusReadsEveryP1AccountStateAndUnknownMembers() async throws {
        let central = FakeCentral()
        let (store, _) = try signedInStore()
        let client = makeClient(central: central, store: store)
        central.handler = { _ in Self.ok(Self.statusInviteRequired) }
        var status = try await client.status()
        XCTAssertEqual(status, HostedStatus(account: .inviteRequired, entitlements: [], tenant: nil, trialEndsAt: nil, renewsAt: nil))

        central.handler = { _ in Self.ok(Self.statusActive) }
        status = try await client.status()
        XCTAssertEqual(status.account, .active)
        XCTAssertEqual(status.entitlements, ["hosted_sync.beta", "push"])
        XCTAssertEqual(status.tenant?.state, .ready)
        XCTAssertEqual(status.tenant?.nodeID, Self.nodeID)
        XCTAssertNil(status.tenant?.eraseScheduledAt)

        central.handler = { _ in Self.ok(Self.statusSuspended) }
        status = try await client.status()
        XCTAssertEqual(status.account, .suspended)

        central.handler = { _ in Self.ok(Self.statusErasing) }
        status = try await client.status()
        XCTAssertEqual(status.account, .erasing)
        XCTAssertEqual(status.tenant?.erase, HostedTenant.Erase(phase: "requested", keyDestroyedAt: nil, purgedAt: nil))

        // Unknown members (and member order) are set aside; times are read.
        let future = #"{"future":{"x":[1,2]},"renewsAt":"2026-12-01T00:00:00Z","trialEndsAt":"2026-11-01T00:00:00Z","kind":"hosted.status.v1","entitlements":["push"],"account":"trial"}"#
        central.handler = { _ in Self.ok(future) }
        status = try await client.status()
        XCTAssertEqual(status.account, .trial)
        XCTAssertEqual(status.trialEndsAt, try NodeAccountTime.parse("2026-11-01T00:00:00Z"))
        XCTAssertEqual(status.renewsAt, try NodeAccountTime.parse("2026-12-01T00:00:00Z"))
        let futureTenant = Self.tenantPlacing.replacingOccurrences(of: #"{"createdAt""#, with: #"{"cell":"eu-1","createdAt""#)
        central.handler = { _ in Self.ok(futureTenant) }
        let tenant = try await client.tenant(id: Self.tenantID)
        XCTAssertEqual(tenant.step, .placing)

        // Strict on kind, types and enum values.
        let refused = [
            Self.statusActive.replacingOccurrences(of: "hosted.status.v1", with: "hosted.status.v2"),
            Self.statusActive.replacingOccurrences(of: #""account":"active""#, with: #""account":"retired""#),
            Self.statusActive.replacingOccurrences(of: #""entitlements":["hosted_sync.beta","push"]"#, with: #""entitlements":"push""#),
            Self.statusActive.replacingOccurrences(of: #""state":"ready""#, with: #""state":"sleeping""#),
            Self.statusActive.replacingOccurrences(of: #""createdAt":"2026-10-28T12:00:00Z""#, with: #""createdAt":"2026-10-28T12:00:00.5Z""#),
            #"{"account":"active","entitlements":[],"kind":"hosted.status.v1","kind":"hosted.status.v1"}"#,
            #"{"entitlements":[],"kind":"hosted.status.v1"}"#,
            Self.statusInviteRequired + " x",
        ]
        for document in refused {
            central.handler = { _ in Self.ok(document) }
            await assertError(.untrusted) { _ = try await client.status() }
        }
    }

    func testSecretsAreNeverInADescription() async throws {
        let secrets = InMemoryAccountSecretStore()
        let keychain = KeychainHostedSessionStore(secretStore: secrets, accessGroup: PlainpostIOSAppKeychain.accessGroup)
        try keychain.save(Data(Self.session.utf8))
        let session = try XCTUnwrap(keychain.load())
        for text in [String(describing: session), String(reflecting: session), "\(session)", { var out = ""; dump(session, to: &out); return out }()] {
            XCTAssertFalse(text.contains(Self.tok1), text)
            XCTAssertFalse(text.contains(Self.refresh1), text)
            XCTAssertFalse(text.contains("IiIi"), text)
            XCTAssertFalse(text.contains("ERER"), text)
        }
        XCTAssertTrue(Mirror(reflecting: session).children.isEmpty)
        let challenge = HostedSessionChallenge(challengeID: Self.challengeID, nonce: Data((0 ..< 32).map(UInt8.init)), expiresAt: Self.t0)
        var dumpedChallenge = ""
        dump(challenge, to: &dumpedChallenge)
        XCTAssertFalse(Mirror(reflecting: challenge).children.contains { $0.label == "nonce" })
        XCTAssertFalse(dumpedChallenge.contains("nonce"), dumpedChallenge)

        // The tenant's bootstrap carries the Node's capability.
        let central = FakeCentral()
        central.handler = { _ in Self.ok(Self.tenantProvisioning) }
        let (signedIn, _) = try signedInStore()
        let tenant = try await makeClient(central: central, store: signedIn).tenant(id: Self.tenantID)
        var dumped = ""
        dump(tenant, to: &dumped)
        for text in [String(describing: tenant), String(reflecting: tenant), dumped] {
            XCTAssertFalse(text.contains("paWlpaWl"), text)
            XCTAssertFalse(text.contains("165"), text) // 0xa5, a capability byte
        }

        // The Keychain item: device-only, the documented slot, the bytes as received.
        let key = AccountSecretKey(service: "com.marynavdovenko.Plainpost.HostedSession.v1", account: "current", accessGroup: PlainpostIOSAppKeychain.accessGroup)
        XCTAssertEqual(KeychainHostedSessionStore.storageKey(accessGroup: PlainpostIOSAppKeychain.accessGroup), key)
        XCTAssertEqual(secrets.records[key]?.attributes, .deviceOnly)
        XCTAssertEqual(secrets.records[key]?.value, Data(Self.session.utf8))
        XCTAssertEqual(secrets.records.count, 1)
        // A record that isn't device-only, or isn't a session, is not read.
        try secrets.replace(Data(Self.session.utf8), key: key, attributes: AccountSecretAttributes(accessibility: .afterFirstUnlockThisDeviceOnly, synchronizable: true))
        XCTAssertThrowsError(try keychain.load())
        XCTAssertThrowsError(try keychain.save(Data(Self.statusActive.utf8)))
        try keychain.clear()
        XCTAssertNil(try keychain.load())
    }
}

/// A secret store whose writes can be made to fail.
private final class FlakySecretStore: AccountSecretStoring, @unchecked Sendable {
    private let inner = InMemoryAccountSecretStore()
    private let lock = NSLock()
    private var _failing = false
    var failing: Bool { get { lock.withLock { _failing } } set { lock.withLock { _failing = newValue } } }
    func load(_ key: AccountSecretKey) throws -> AccountSecretRecord? { try inner.load(key) }
    func replace(_ value: Data, key: AccountSecretKey, attributes: AccountSecretAttributes) throws {
        if failing { throw AccountRuntimeError.secretUnavailable }
        try inner.replace(value, key: key, attributes: attributes)
    }
    func compareAndSwap(expected: Data?, replacement: Data, key: AccountSecretKey, attributes: AccountSecretAttributes) throws -> Bool {
        if failing { throw AccountRuntimeError.secretUnavailable }
        return try inner.compareAndSwap(expected: expected, replacement: replacement, key: key, attributes: attributes)
    }
    func delete(_ key: AccountSecretKey) throws { try inner.delete(key) }
}
