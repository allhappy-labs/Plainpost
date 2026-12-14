import Foundation
import PlainpostAccountProtocol
import PlainpostNodeTransport
import XCTest
@testable import PlainpostAccountRuntime

/// `HostedCentralClient`'s email and passkey sign-in calls against a fake Central (Protocol/hosted-session-v1):
/// the routes and bodies, a sign-in's session kept, and the error mapping the sheet and Settings rely on. Runs on
/// macOS and iOS.
final class HostedSignInClientTests: XCTestCase {
    static let origin = URL(string: "https://plainpost-api.example.com")!
    static let challengeID = "0b7e2a51-3c4d-4e5f-8a9b-0c1d2e3f4a5b"
    static let sessionToken = "CAkKCwwNDg8QERITFBUWFxgZGhscHR4fICEiIyQlJic"
    static let session = #"{"accountCreated":true,"accountID":"2d3e4f5a-6b7c-4d8e-9fa0-b1c2d3e4f5a6","assurance":"strong","expiresAt":"2099-11-22T11:00:00Z","kind":"hosted.session.v1","provider":"email","refreshExpiresAt":"2099-12-22T10:00:00Z","refreshToken":"BwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyAhIiMkJSY","sessionToken":"CAkKCwwNDg8QERITFBUWFxgZGhscHR4fICEiIyQlJic","strongAuthAt":"2026-11-22T10:00:00Z"}"#
    static let challenge = #"{"challengeID":"0b7e2a51-3c4d-4e5f-8a9b-0c1d2e3f4a5b","codeLength":8,"expiresAt":"2026-11-22T10:10:00Z","kind":"hosted.email-sign-in-challenge.v1"}"#
    static let noAccount = #"{"expiresAt":"2026-11-22T10:10:00Z","kind":"hosted.email-sign-in-no-account.v1","ticket":"AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA"}"#
    static let methods = #"{"events":[],"identities":[{"addedAt":"2026-11-20T10:00:00Z","id":"1c2d3e4f-5a6b-4c7d-8e9f-a0b1c2d3e4f5","label":"p•••@example.com","lastUsedAt":"2026-11-22T10:00:00Z","provider":"email"}],"kind":"hosted.sign-in-methods.v1","passkeys":[]}"#

    static func problem(_ code: String, _ status: Int) -> AccountHTTPResponse {
        AccountHTTPResponse(statusCode: status, headers: ["Content-Type": "application/problem+json"], body: Data(#"{"code":"\#(code)","kind":"hosted.problem.v1","status":\#(status),"title":"x","type":"urn:plainpost:hosted:\#(code)"}"#.utf8))
    }

    static func ok(_ body: String) -> AccountHTTPResponse { AccountHTTPResponse(statusCode: 200, headers: ["Content-Type": "application/json"], body: Data(body.utf8)) }

    final class Transport: AccountHTTPTransport, @unchecked Sendable {
        private let lock = NSLock()
        private var answers: [AccountHTTPResponse]
        private(set) var requests: [URLRequest] = []
        init(_ answers: [AccountHTTPResponse]) { self.answers = answers }
        func send(_ request: URLRequest) async throws -> AccountHTTPResponse { try await send(request, maximumResponseBytes: 64 * 1024) }
        func send(_ request: URLRequest, maximumResponseBytes: Int) async throws -> AccountHTTPResponse {
            try lock.withLock {
                requests.append(request)
                guard !answers.isEmpty else { throw URLError(.notConnectedToInternet) }
                return answers.removeFirst()
            }
        }
        var lines: [String] { lock.withLock { requests.map { "\($0.httpMethod ?? "") \($0.url?.path ?? "")" } } }
        func body(_ index: Int) -> String { lock.withLock { String(decoding: requests[index].httpBody ?? Data(), as: UTF8.self) } }
        func authorization(_ index: Int) -> String? { lock.withLock { requests[index].value(forHTTPHeaderField: "Authorization") } }
    }

    final class Store: HostedSessionStoring, @unchecked Sendable {
        private let lock = NSLock()
        private var document: Data?
        init(_ document: String? = nil) { self.document = document.map { Data($0.utf8) } }
        func load() throws -> HostedSession? { try lock.withLock { try document.map(HostedSyncWire.decodeSession) } }
        func save(_ document: Data) throws { lock.withLock { self.document = document } }
        func clear() throws { lock.withLock { document = nil } }
    }

    private func client(_ answers: [AccountHTTPResponse], store: Store = Store()) -> (HostedCentralClient, Transport, Store) {
        let transport = Transport(answers)
        return (HostedCentralClient(origin: Self.origin, sessions: store, transport: transport, now: { Date(timeIntervalSince1970: 1_795_000_000) }), transport, store)
    }

    func testEmailSignInSendsTheDocumentsAndKeepsTheSession() async throws {
        let (central, transport, store) = client([Self.ok(Self.challenge), Self.ok(Self.session)])
        let challenge = try await central.beginEmailSignIn(platform: .ios, address: "person@example.com")
        XCTAssertEqual(challenge.challengeID, Self.challengeID)
        XCTAssertEqual(challenge.codeLength, 8)
        guard case .session(let session) = try await central.finishEmailSignIn(challengeID: challenge.challengeID, code: "12345678", createTicket: nil) else { return XCTFail("a session") }
        XCTAssertEqual(session.provider, "email")
        XCTAssertEqual(session.assurance, .strong)
        XCTAssertTrue(session.accountCreated)
        XCTAssertEqual(transport.lines, ["POST /v1/hosted/sessions/email/begin", "POST /v1/hosted/sessions/email/finalize"])
        XCTAssertEqual(transport.body(0), #"{"address":"person@example.com","kind":"hosted.email-sign-in-begin.v1","platform":"ios"}"#)
        XCTAssertEqual(transport.body(1), #"{"challengeID":"0b7e2a51-3c4d-4e5f-8a9b-0c1d2e3f4a5b","code":"12345678","kind":"hosted.email-sign-in-finalize.v1"}"#)
        XCTAssertNil(transport.authorization(0), "begin and finalize carry no session")
        XCTAssertEqual(try store.load()?.sessionToken, Self.sessionToken, "the new session is stored")
        let hasSession = await central.hasSession()
        XCTAssertTrue(hasSession)
    }

    func testANoAccountAnswerCarriesTheTicketAndCreateSendsIt() async throws {
        let (central, transport, store) = client([Self.ok(Self.noAccount), Self.ok(Self.session)])
        guard case .noAccount(let answer) = try await central.finishEmailSignIn(challengeID: Self.challengeID, code: "12345678", createTicket: nil) else { return XCTFail("no account") }
        XCTAssertNil(try store.load(), "no session until the person creates the account")
        _ = try await central.finishEmailSignIn(challengeID: Self.challengeID, code: "12345678", createTicket: answer.ticket)
        XCTAssertEqual(transport.body(1), #"{"challengeID":"0b7e2a51-3c4d-4e5f-8a9b-0c1d2e3f4a5b","code":"12345678","create":"AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA","kind":"hosted.email-sign-in-finalize.v1"}"#)
    }

    /// Every request names the app and step-up (#100), so Central asks it, and not an older build, for a recent
    /// sign-in on the warning address and the billing portal.
    func testEveryRequestDeclaresStepUp() async throws {
        let (central, transport, _) = client([Self.ok(Self.challenge)])
        _ = try await central.beginEmailSignIn(platform: .ios, address: "person@example.com")
        let request = try XCTUnwrap(transport.requests.first)
        XCTAssertEqual(request.value(forHTTPHeaderField: "Plainpost-Features"), "hosted_step_up.v1")
        let client = try XCTUnwrap(request.value(forHTTPHeaderField: "Plainpost-Client"))
        XCTAssertEqual(client, NodeHandshake.central.clientValue)
        XCTAssertTrue(client.hasSuffix(" protocol=\(NodeHandshake.level)"), client)
    }

    func testSignInProblemsAreNamed() async throws {
        for (code, status) in [("rate_limited", 429), ("email_code_expired", 410), ("email_code_invalid", 400), ("sign_in_refused", 401), ("email_invalid", 400)] {
            let (central, _, _) = client([Self.problem(code, status)])
            do {
                _ = try await central.finishEmailSignIn(challengeID: Self.challengeID, code: "12345678", createTicket: nil)
                XCTFail(code)
            } catch HostedCentralError.refused(let refused) {
                XCTAssertEqual(refused.rawValue, code, "rate_limited stays named on a sign-in route, not a retry")
            }
        }
    }

    func testPasskeySignInAndMethodRoutes() async throws {
        let options = #"{"challenge":"CQoLDA0ODxAREhMUFRYXGBkaGxwdHh8gISIjJCUmJyg","challengeID":"0b7e2a51-3c4d-4e5f-8a9b-0c1d2e3f4a5b","kind":"hosted.passkey-request-options.v1","rpID":"plainpost.dev","timeoutMs":300000}"#
        let (central, transport, _) = client([Self.ok(options), Self.ok(Self.session), Self.ok(Self.methods), Self.ok(Self.methods), Self.ok(Self.methods), Self.ok(Self.methods)])
        let request = try await central.beginPasskeySignIn(platform: .macos)
        XCTAssertEqual(request.rpID, "plainpost.dev")
        XCTAssertEqual(request.timeout, 300)
        let assertion = HostedPasskeyAssertion(credentialID: Data(repeating: 1, count: 16), clientDataJSON: Data("{}".utf8), authenticatorData: Data(repeating: 2, count: 37), signature: Data([3]), userHandle: Data([4]))
        _ = try await central.finishPasskeySignIn(challengeID: request.challengeID, assertion: assertion)
        _ = try await central.signInMethods()
        _ = try await central.removePasskey(id: "6f1e2d3c-4b5a-4968-8776-a5b4c3d2e1f0")
        _ = try await central.removeIdentity(id: "1c2d3e4f-5a6b-4c7d-8e9f-a0b1c2d3e4f5")
        _ = try await central.cancelRecoveryHold(passkeyID: "6f1e2d3c-4b5a-4968-8776-a5b4c3d2e1f0")
        XCTAssertEqual(transport.lines, [
            "POST /v1/hosted/sessions/passkey/begin", "POST /v1/hosted/sessions/passkey/finalize", "GET /v1/hosted/sign-in-methods",
            "DELETE /v1/hosted/passkeys/6f1e2d3c-4b5a-4968-8776-a5b4c3d2e1f0", "DELETE /v1/hosted/identities/1c2d3e4f-5a6b-4c7d-8e9f-a0b1c2d3e4f5",
            "POST /v1/hosted/passkeys/holds/6f1e2d3c-4b5a-4968-8776-a5b4c3d2e1f0/cancel",
        ])
        XCTAssertEqual(transport.authorization(2), "PlainpostHosted \(Self.sessionToken)", "the passkey's session authorises what follows")
    }

    func testAMethodChangeWhoseSessionEndedAsksToSignInAgain() async throws {
        // 401 unauthenticated, then the refresh refused too: the session is gone.
        let (central, _, store) = client([Self.problem("unauthenticated", 401), Self.problem("unauthenticated", 401)], store: Store(Self.session))
        do {
            _ = try await central.removePasskey(id: "6f1e2d3c-4b5a-4968-8776-a5b4c3d2e1f0")
            XCTFail("signed out")
        } catch HostedCentralError.signInRequired {}
        XCTAssertNil(try store.load())
    }

    func testAMethodChangeNamesItsRefusals() async throws {
        for code in ["recent_sign_in_required", "identity_in_use", "last_sign_in_method", "sign_in_refused"] {
            let (central, _, _) = client([Self.problem(code, code == "sign_in_refused" ? 401 : (code == "recent_sign_in_required" ? 403 : 409))], store: Store(Self.session))
            do {
                _ = try await central.finishEmailLink(challengeID: Self.challengeID, code: "12345678")
                XCTFail(code)
            } catch HostedCentralError.refused(let refused) {
                XCTAssertEqual(refused.rawValue, code)
            }
        }
    }

    func testABadIDIsNeverPutInAPath() async throws {
        let (central, transport, _) = client([], store: Store(Self.session))
        do {
            _ = try await central.removeIdentity(id: "../status")
            XCTFail("refused")
        } catch HostedCentralError.refused(.invalidRequest) {}
        XCTAssertTrue(transport.lines.isEmpty)
    }
}
