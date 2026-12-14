import Foundation
@testable import PlainpostCoreBridge
import PlainpostAccounts
import PlainpostCore
import PlainpostProtocolTypes
import PlainpostSecrets
import Synchronization
import XCTest

/// The core's device accounts through the C archive, on macOS and the iOS simulator (phase 4 plan
/// decision 12, P4-b): the SecretStore host port answered by `CoreSecretHost` from a test vault,
/// its host timeout, a rotated refresh token persisted before the retry, Graph's one retry on 401,
/// the SMTP fallback, and the `needsSignIn` AccountState event. The SMTP server is the core's own
/// fixture (`DebugStartSMTPFixture`), the token endpoints and Graph its scripted HTTP fixture
/// (`DebugStartHTTPFixture`), so nothing leaves the machine.
final class AccountBridgeTests: XCTestCase {
    private var directories: [URL] = []
    private static let accountID = AccountID("acc_me_example_com")
    private static let email = "me@example.com"
    private static let googleToken = (host: "oauth2.googleapis.com", path: "/token")
    private static let microsoftToken = (host: "login.microsoftonline.com", path: "/common/oauth2/v2.0/token")
    private static let graphSend = (host: "graph.microsoft.com", path: "/v1.0/me/sendMail")
    private static let graphScope = "https://graph.microsoft.com/User.Read https://graph.microsoft.com/Mail.Send"

    override func tearDown() {
        for directory in directories { try? FileManager.default.removeItem(at: directory) }
        directories = []
    }

    /// A test vault that records each write and can be slowed down.
    private actor RecordingVault: CredentialVault {
        var records: [CredentialRecordKey: Data] = [:]
        var writes: [String] = []
        var delay: Duration?
        var beforeStore: (@Sendable () -> Void)?

        func setDelay(_ value: Duration?) { delay = value }
        func setBeforeStore(_ body: (@Sendable () -> Void)?) { beforeStore = body }
        func value(_ key: CredentialRecordKey) -> String? { records[key].flatMap { String(data: $0, encoding: .utf8) } }

        func store(_ secret: Data, for key: CredentialRecordKey) async throws {
            beforeStore?()
            writes.append("\(key.rawValue)=\(String(decoding: secret, as: UTF8.self))")
            records[key] = secret
        }

        func load(_ key: CredentialRecordKey) async throws -> Data? {
            if let delay { try await Task.sleep(for: delay) }
            return records[key]
        }

        func remove(_ key: CredentialRecordKey) async throws { records[key] = nil }

        func loadOrCreate(_ keys: [CredentialRecordKey], create: @escaping @Sendable () throws -> [Data]) async throws -> [Data?] {
            keys.map { records[$0] }
        }

        func seed(_ key: CredentialRecordKey, _ value: String) { records[key] = Data(value.utf8) }
    }

    private func open(vault: RecordingVault, hostRequestTimeout: Duration = .seconds(5)) throws -> PlainpostCore {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("account-bridge-\(UUID().uuidString)", isDirectory: true)
        directories.append(directory)
        let host = CoreSecretHost(vault: vault)
        return try PlainpostCore(
            configuration: .init(dataDirectory: directory, role: .writer, hostRequestTimeout: hostRequestTimeout, debugHooks: true, allowTestAnchors: true),
            hostHandler: { request in
                guard let result = try await host.answer(request) else { throw CancellationError() }
                return result
            })
    }

    private struct SMTPFixture { let id: Int; let port: Int; let certificate: String }

    private func smtpFixture(_ core: PlainpostCore, secret: String, failAt: CoreAPIV1.DebugStartSMTPFixtureFailAt? = nil) throws -> SMTPFixture {
        guard case .debugSMTPFixtureStarted(let started) = try core.call(.debugStartSMTPFixture(.init(
            security: .implicitTLS, mechanism: .xoauth2, username: Self.email, secret: secret, failAt: failAt)))
        else { throw XCTSkip("no SMTP fixture") }
        return SMTPFixture(id: started.fixtureID, port: started.port, certificate: started.certificateDER)
    }

    private static func smtpMessageCount(_ core: PlainpostCore, _ fixtureID: Int) -> Int {
        guard case .debugSMTPFixtureReportResult(let report)? = try? core.call(.debugSMTPFixtureReport(.init(fixtureID: fixtureID))) else { return -1 }
        return report.messages.count
    }

    private static func token(_ access: String, refresh: String? = nil, scope: String? = nil) -> CoreAPIV1.DebugHTTPFixtureAnswer {
        var fields: [String: Any] = ["access_token": access, "token_type": "Bearer", "expires_in": 3600]
        if let refresh { fields["refresh_token"] = refresh }
        if let scope { fields["scope"] = scope }
        let body = String(decoding: try! JSONSerialization.data(withJSONObject: fields), as: UTF8.self)
        return .init(status: 200, body: body)
    }

    private func httpFixture(_ core: PlainpostCore, _ routes: [CoreAPIV1.DebugHTTPFixtureRoute]) throws -> Int {
        guard case .debugHTTPFixtureStarted(let started) = try core.call(.debugStartHTTPFixture(.init(routes: routes))) else {
            throw XCTSkip("no HTTP fixture")
        }
        return started.fixtureID
    }

    private func httpRequests(_ core: PlainpostCore, _ fixtureID: Int) throws -> [CoreAPIV1.DebugHTTPFixtureRequest] {
        guard case .debugHTTPFixtureReportResult(let report) = try core.call(.debugHTTPFixtureReport(.init(fixtureID: fixtureID))) else { return [] }
        return report.requests
    }

    private func register(_ core: PlainpostCore, auth: CoreAPIV1.AccountAuthKind, smtpPort: Int) throws {
        let refs: CoreAPIV1.AccountSecretRefs = switch auth {
        case .password:
            .init(imapPassword: PlainpostCore.secretRef(Self.accountID, .imapPassword), smtpPassword: PlainpostCore.secretRef(Self.accountID, .smtpPassword))
        case .oauthGoogle: .init(refreshToken: PlainpostCore.secretRef(Self.accountID, .googleRefreshToken))
        case .oauthMicrosoft: .init(refreshToken: PlainpostCore.secretRef(Self.accountID, .microsoftRefreshToken))
        }
        try core.registerAccount(.init(
            accountID: Self.accountID.rawValue, email: Self.email, username: Self.email,
            servers: .init(imap: .init(host: "127.0.0.1", port: 993, security: .ssl), smtp: .init(host: "127.0.0.1", port: smtpPort, security: .implicitTLS)),
            authKind: auth, secretRefs: refs,
            oauthClient: auth == .password ? nil : .init(clientID: "00000000-0000-0000-0000-000000000001")))
    }

    private func send(_ core: PlainpostCore, anchor: String?) async throws -> CoreAPIV1.ResponseEnvelope {
        let message = Data("From: me@example.com\r\nTo: you@example.com\r\nSubject: hi\r\n\r\nbody\r\n".utf8)
        let request = CoreAPIV1.Request.sendSMTP(.init(
            envelope: .init(from: Self.email, to: ["you@example.com"]), message: .init(inlineBase64: message.base64EncodedString()),
            trustAnchorsDER: anchor.map { [$0] }, timeoutSeconds: 60, accountID: Self.accountID.rawValue))
        return try await core.submitRaw(JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: request)))
    }

    func testSecretHostMapsRefsAndComparesRevisions() async throws {
        let vault = RecordingVault()
        let host = CoreSecretHost(vault: vault)
        let ref = PlainpostCore.secretRef(Self.accountID, .googleRefreshToken)
        XCTAssertEqual(try CoreSecretHost.recordKey(ref), MailCredentialKeys.googleRefreshToken(Self.accountID))
        // The Google Calendar grant (SPEC-H 8.1) is its own record, apart from the mail's.
        XCTAssertEqual(try CoreSecretHost.recordKey(PlainpostCore.secretRef(Self.accountID, .googleCalendarRefreshToken)),
                       MailCredentialKeys.googleCalendarRefreshToken(Self.accountID))
        XCTAssertNotEqual(MailCredentialKeys.googleCalendarRefreshToken(Self.accountID), MailCredentialKeys.googleRefreshToken(Self.accountID))
        XCTAssertThrowsError(try CoreSecretHost.recordKey(.init(accountID: "x:imap-password", kind: .smtpPassword)))
        guard case .secretGetResult(let missing)? = try await host.answer(.secretGet(.init(ref: ref))) else { return XCTFail() }
        XCTAssertFalse(missing.found)
        // A put naming a revision over a missing secret is a conflict, not a write.
        guard case .secretPutResult(let refused)? = try await host.answer(.secretPut(.init(ref: ref, value: "R2", revision: 1))) else { return XCTFail() }
        XCTAssertFalse(refused.written)
        await vault.seed(MailCredentialKeys.googleRefreshToken(Self.accountID), "R1")
        guard case .secretGetResult(let found)? = try await host.answer(.secretGet(.init(ref: ref))), let revision = found.revision else { return XCTFail() }
        XCTAssertEqual(found.value, "R1")
        XCTAssertEqual(revision, CoreSecretHost.revision(of: Data("R1".utf8)))
        XCTAssertLessThan(revision, 1 << 53)
        guard case .secretPutResult(let stale)? = try await host.answer(.secretPut(.init(ref: ref, value: "R2", revision: revision + 1))) else { return XCTFail() }
        XCTAssertFalse(stale.written)
        guard case .secretPutResult(let written)? = try await host.answer(.secretPut(.init(ref: ref, value: "R2", revision: revision))) else { return XCTFail() }
        XCTAssertTrue(written.written)
        let stored = await vault.value(MailCredentialKeys.googleRefreshToken(Self.accountID))
        XCTAssertEqual(stored, "R2")
        _ = try await host.answer(.secretDelete(.init(ref: ref)))
        let deleted = await vault.value(MailCredentialKeys.googleRefreshToken(Self.accountID))
        XCTAssertNil(deleted)
    }

    func testSecretHostTimeoutFailsTheSend() async throws {
        let vault = RecordingVault()
        await vault.setDelay(.seconds(5))
        await vault.seed(MailCredentialKeys.smtpPassword(Self.accountID), "secret")
        let core = try open(vault: vault, hostRequestTimeout: .milliseconds(200))
        defer { core.close() }
        try register(core, auth: .password, smtpPort: 465)
        let started = ContinuousClock.now
        let response = try await send(core, anchor: nil)
        XCTAssertFalse(response.ok)
        XCTAssertEqual(response.error?.code, .hostTimeout)
        XCTAssertLessThan(ContinuousClock.now - started, .seconds(4))
    }

    func testRotationIsPersistedBeforeTheRetry() async throws {
        let vault = RecordingVault()
        await vault.seed(MailCredentialKeys.googleRefreshToken(Self.accountID), "R1")
        let core = try open(vault: vault)
        defer { core.close() }
        let smtp = try smtpFixture(core, secret: "A2")
        let http = try httpFixture(core, [.init(host: Self.googleToken.host, path: Self.googleToken.path, answers: [
            Self.token("A1"), Self.token("A2", refresh: "R2", scope: "https://mail.google.com/"),
        ])])
        let messagesAtStore = Mutex<Int?>(nil)
        await vault.setBeforeStore { messagesAtStore.withLock { $0 = Self.smtpMessageCount(core, smtp.id) } }
        try register(core, auth: .oauthGoogle, smtpPort: smtp.port)

        let response = try await send(core, anchor: smtp.certificate)
        guard response.ok, case .sendSMTPResult(let result)? = response.result else { return XCTFail("\(String(describing: response.error))") }
        XCTAssertEqual(result.deliveredVia, .smtp)
        let writes = await vault.writes
        XCTAssertEqual(writes, ["\(MailCredentialKeys.googleRefreshToken(Self.accountID).rawValue)=R2"])
        XCTAssertEqual(messagesAtStore.withLock { $0 }, 0, "the rotation was stored before the retry sent the message")
        XCTAssertEqual(Self.smtpMessageCount(core, smtp.id), 1)
        XCTAssertEqual(try httpRequests(core, http).compactMap(\.refreshToken), ["R1", "R1"])
    }

    func testGraphRetriesOnceOn401() async throws {
        let vault = RecordingVault()
        await vault.seed(MailCredentialKeys.microsoftRefreshToken(Self.accountID), "R1")
        let core = try open(vault: vault)
        defer { core.close() }
        let http = try httpFixture(core, [
            .init(host: Self.microsoftToken.host, path: Self.microsoftToken.path, answers: [
                Self.token("G1", scope: Self.graphScope), Self.token("G2", scope: Self.graphScope),
            ]),
            .init(host: Self.graphSend.host, path: Self.graphSend.path, answers: [.init(status: 401), .init(status: 202)]),
        ])
        try register(core, auth: .oauthMicrosoft, smtpPort: 587)
        let response = try await send(core, anchor: nil)
        guard response.ok, case .sendSMTPResult(let result)? = response.result else { return XCTFail("\(String(describing: response.error))") }
        XCTAssertEqual(result.deliveredVia, .graph)
        let posts = try httpRequests(core, http).filter { $0.path == Self.graphSend.path }.map(\.bearer)
        XCTAssertEqual(posts, ["G1", "G2"])
    }

    func testGraphRefusalFallsBackToSMTP() async throws {
        let vault = RecordingVault()
        await vault.seed(MailCredentialKeys.microsoftRefreshToken(Self.accountID), "R1")
        let core = try open(vault: vault)
        defer { core.close() }
        let smtp = try smtpFixture(core, secret: "E1")
        _ = try httpFixture(core, [
            .init(host: Self.microsoftToken.host, path: Self.microsoftToken.path, answers: [
                Self.token("G1", scope: Self.graphScope), Self.token("E1"),
            ]),
            .init(host: Self.graphSend.host, path: Self.graphSend.path, answers: [.init(status: 403)]),
        ])
        try register(core, auth: .oauthMicrosoft, smtpPort: smtp.port)
        let response = try await send(core, anchor: smtp.certificate)
        guard response.ok, case .sendSMTPResult(let result)? = response.result else { return XCTFail("\(String(describing: response.error))") }
        XCTAssertEqual(result.deliveredVia, .smtp)
        XCTAssertEqual(Self.smtpMessageCount(core, smtp.id), 1)
    }

    func testRefusedGrantEmitsNeedsSignIn() async throws {
        let vault = RecordingVault()
        await vault.seed(MailCredentialKeys.googleRefreshToken(Self.accountID), "R1")
        let core = try open(vault: vault)
        defer { core.close() }
        _ = try httpFixture(core, [.init(host: Self.googleToken.host, path: Self.googleToken.path, answers: [
            .init(status: 400, body: #"{"error":"invalid_grant"}"#),
        ])])
        try register(core, auth: .oauthGoogle, smtpPort: 465)
        let watcher = Task { () -> CoreAPIV1.AccountState? in
            for await envelope in core.events {
                if case .accountState(let state) = envelope.event { return state }
            }
            return nil
        }
        let response = try await send(core, anchor: nil)
        XCTAssertEqual(response.error?.providerFailure?.kind, .authFailed)
        let state = try await withThrowingTaskGroup(of: CoreAPIV1.AccountState?.self) { group in
            group.addTask { await watcher.value }
            group.addTask { try await Task.sleep(for: .seconds(10)); return nil }
            defer { group.cancelAll(); watcher.cancel() }
            let first: CoreAPIV1.AccountState?? = try await group.next()
            return first ?? nil
        }
        XCTAssertEqual(state?.accountID, Self.accountID.rawValue)
        XCTAssertEqual(state?.state, .needsSignIn)
        // Until it signs in again, nothing more goes out.
        let again = try await send(core, anchor: nil)
        XCTAssertEqual(again.error?.providerFailure?.message, "needs_sign_in")
    }

    func testRemoveAccountAndVerifyIMAPThroughTheBridge() async throws {
        let vault = RecordingVault()
        await vault.seed(MailCredentialKeys.imapPassword(Self.accountID), "secret")
        await vault.seed(MailCredentialKeys.smtpPassword(Self.accountID), "secret")
        let core = try open(vault: vault)
        defer { core.close() }
        try register(core, auth: .password, smtpPort: 465)
        do {
            _ = try await core.verifyIMAP(.init(
                endpoint: .init(host: "127.0.0.1", port: 9, security: .ssl), auth: .plain(.init(username: "u", password: "p")), timeoutSeconds: 5))
            XCTFail("a closed port verified")
        } catch let failure as ProviderFailure {
            XCTAssertEqual(failure.kind, .unavailable)
        }
        try await core.removeAccount(Self.accountID.rawValue, deleteSecrets: true)
        let imap = await vault.value(MailCredentialKeys.imapPassword(Self.accountID))
        XCTAssertNil(imap)
        let response = try await send(core, anchor: nil)
        XCTAssertEqual(response.error?.code, .unknownAccount)
    }
}
