import Darwin
import Foundation
@testable import PlainpostCoreBridge
import PlainpostCore
import PlainpostProtocolTypes
import Synchronization
import XCTest

/// The provider requests through the C archive, on macOS and the iOS simulator: SendSMTP against
/// the core's own fixture server (`DebugStartSMTPFixture`: implicit TLS and STARTTLS with a test
/// anchor, onThisMac plaintext; PLAIN and XOAUTH2; a failure per phase through
/// `ProviderFailureAdapter`), parallel sends, a large message through a tmp file, cancellation,
/// timeouts, the reader role's allow-list, and detection's catalog path. SendGraph and the OAuth
/// calls reach fixed provider hosts, so their HTTP is tested in Go (core/ffi provider_test.go,
/// against a local TLS fake); here only their ABI round trip (a failure decided before any I/O).
final class ProviderBridgeTests: XCTestCase {
    private var directories: [URL] = []
    private static let username = "user@example.invalid"
    private static let secret = "synthetic-secret"

    override func tearDown() {
        for directory in directories { try? FileManager.default.removeItem(at: directory) }
        directories = []
    }

    private func open(role: CoreAPIV1.CoreRole = .writer, allowTestAnchors: Bool = true) throws -> PlainpostCore {
        let directory = try temporaryDirectory()
        directories.append(directory)
        return try PlainpostCore(configuration: .init(
            dataDirectory: directory, role: role, debugHooks: true, allowTestAnchors: allowTestAnchors
        ))
    }

    private struct Fixture {
        let id: Int
        let port: Int
        let certificate: Data
    }

    private func startFixture(
        _ core: PlainpostCore, security: CoreAPIV1.SubmitSecurity, mechanism: CoreAPIV1.DebugStartSMTPFixtureMechanism = .plain,
        failAt: CoreAPIV1.DebugStartSMTPFixtureFailAt? = nil, secret: String = ProviderBridgeTests.secret
    ) throws -> Fixture {
        let result = try core.call(.debugStartSMTPFixture(.init(
            security: security, mechanism: mechanism, username: Self.username, secret: secret, failAt: failAt
        )))
        guard case .debugSMTPFixtureStarted(let started) = result, let der = Data(base64Encoded: started.certificateDER) else {
            throw XCTSkip("no fixture: \(result)")
        }
        return Fixture(id: started.fixtureID, port: started.port, certificate: der)
    }

    private func messages(_ core: PlainpostCore, _ fixture: Fixture) throws -> [CoreAPIV1.DebugSMTPFixtureMessage] {
        guard case .debugSMTPFixtureReportResult(let report) = try core.call(.debugSMTPFixtureReport(.init(fixtureID: fixture.id))) else {
            XCTFail("no fixture report")
            return []
        }
        return report.messages
    }

    private func submission(
        port: Int, security: ProviderSMTPSecurity, mechanism: ProviderFailureAdapter.SMTPMechanism = .plain,
        anchor: Data?, message: Data = Data("Subject: bridge\n\n.dot line\nbody\n".utf8), timeout: Duration = .seconds(60),
        secret: String = ProviderBridgeTests.secret
    ) -> ProviderSMTPSubmission {
        ProviderSMTPSubmission(
            host: "127.0.0.1", port: port, security: security,
            authentication: mechanism == .plain ? .plain(username: Self.username, password: secret) : .xoauth2(username: Self.username, accessToken: secret),
            from: Self.username, recipients: ["recipient@example.invalid"], message: message,
            commandTimeout: .seconds(20), finalReplyTimeout: .seconds(20), timeout: timeout,
            trustAnchorsDER: anchor.map { [$0] } ?? []
        )
    }

    func testSendSMTPOverEachSecurityAndMechanism() async throws {
        let core = try open()
        defer { core.close() }
        let securities: [(CoreAPIV1.SubmitSecurity, ProviderSMTPSecurity)] = [(.implicitTLS, .implicitTLS), (.startTLS, .startTLS), (.onThisMac, .onThisMac)]
        for (fixtureSecurity, security) in securities {
            for mechanism in [ProviderFailureAdapter.SMTPMechanism.plain, .xoauth2] {
                let fixture = try startFixture(core, security: fixtureSecurity, mechanism: mechanism == .plain ? .plain : .xoauth2)
                let receipt = try await core.sendSMTP(submission(
                    port: fixture.port, security: security, mechanism: mechanism, anchor: security == .onThisMac ? nil : fixture.certificate
                ))
                XCTAssertTrue(receipt.finalReply.hasPrefix("250"), "\(security)/\(mechanism): \(receipt.finalReply)")
                let accepted = try messages(core, fixture)
                XCTAssertEqual(accepted.count, 1, "\(security)/\(mechanism)")
                XCTAssertEqual(accepted.first.flatMap { Data(base64Encoded: $0.dataBase64) }, Data("Subject: bridge\r\n\r\n.dot line\r\nbody\r\n".utf8),
                               "\(security)/\(mechanism): CRLF on the wire, the dot line stuffed and unstuffed")
                XCTAssertEqual(accepted.first?.to, ["recipient@example.invalid"])
            }
        }
    }

    /// A Microsoft-sized XOAUTH2 token (2.5 KB) and passwords the apps always sent (angle brackets, spaces, long) reach
    /// the server whole and are accepted: the core refuses only what can't be framed.
    func testMicrosoftSizedTokenAndAnyPasswordAreSent() async throws {
        let core = try open()
        defer { core.close() }
        let token = "eyJ0eXAiOiJKV1QifQ." + String(repeating: "c3ludGhldGljLXRva2Vu", count: 100) + "."
            + String(repeating: "c2lnbmF0dXJl", count: 45)
        XCTAssertEqual(token.utf8.count, 2560)
        let cases: [(String, ProviderFailureAdapter.SMTPMechanism, String)] = [
            ("2.5 KB token", .xoauth2, token),
            ("angle brackets", .plain, "ab<cd>12"),
            ("long with spaces", .plain, String(repeating: "pass word <>", count: 400)),
        ]
        for (name, mechanism, secret) in cases {
            let fixture = try startFixture(core, security: .startTLS, mechanism: mechanism == .plain ? .plain : .xoauth2, secret: secret)
            let receipt = try await core.sendSMTP(submission(
                port: fixture.port, security: .startTLS, mechanism: mechanism, anchor: fixture.certificate, secret: secret
            ))
            XCTAssertTrue(receipt.finalReply.hasPrefix("250"), "\(name): \(receipt.finalReply)")
            XCTAssertEqual(try messages(core, fixture).count, 1, name)
        }
        // A password with NUL (PLAIN's separator) can't be framed: refused before connecting.
        let fixture = try startFixture(core, security: .startTLS)
        do {
            _ = try await core.sendSMTP(submission(port: fixture.port, security: .startTLS, anchor: fixture.certificate, secret: "pass\u{0}word"))
            XCTFail("a NUL password was sent")
        } catch let failure as ProviderFailure {
            XCTAssertEqual(failure.kind, .invalidCredentialCharacters)
            XCTAssertEqual(Self.name(of: ProviderFailureAdapter.smtpError(failure, mechanism: .plain)), "MailAuthenticationError.invalidCredentialCharacters")
        }
        XCTAssertEqual(try messages(core, fixture).count, 0)
    }

    func testFailurePerPhaseBecomesTodaysError() async throws {
        let core = try open()
        defer { core.close() }
        let closedPort = try Self.closedPort()
        struct Case {
            let name: String
            let mechanism: ProviderFailureAdapter.SMTPMechanism
            let failAt: CoreAPIV1.DebugStartSMTPFixtureFailAt?
            var noAnchor = false
            var closed = false
            let kind: ProviderFailure.Kind
            let expected: String
        }
        let cases = [
            Case(name: "connect refused", mechanism: .plain, failAt: nil, closed: true, kind: .unavailable, expected: "SMTPClientError.unreachableBeforeData"),
            Case(name: "untrusted certificate", mechanism: .plain, failAt: nil, noAnchor: true, kind: .tls, expected: "SMTPClientError.tlsFailed"),
            Case(name: "password refused", mechanism: .plain, failAt: .authRejected, kind: .authFailed, expected: "SMTPClientError.authenticationFailed"),
            Case(name: "token refused after the challenge", mechanism: .xoauth2, failAt: .xoauth2Challenge, kind: .authFailed, expected: "MailAuthenticationError.rejected"),
            Case(name: "recipient refused", mechanism: .plain, failAt: .rcptRejected, kind: .recipientRejected, expected: "SMTPClientError.recipientRejected"),
            Case(name: "message refused", mechanism: .plain, failAt: .finalRejected, kind: .rejected, expected: "SMTPClientError.unexpectedResponse"),
            Case(name: "dropped before the final reply", mechanism: .plain, failAt: .dropBeforeFinal, kind: .uncertain, expected: "SMTPClientError.deliveryUncertain"),
        ]
        for c in cases {
            let fixture = try startFixture(core, security: .implicitTLS, mechanism: c.mechanism == .plain ? .plain : .xoauth2, failAt: c.failAt)
            do {
                _ = try await core.sendSMTP(submission(
                    port: c.closed ? closedPort : fixture.port, security: .implicitTLS, mechanism: c.mechanism,
                    anchor: c.noAnchor ? nil : fixture.certificate
                ))
                XCTFail("\(c.name): sent")
            } catch let failure as ProviderFailure {
                XCTAssertEqual(failure.kind, c.kind, c.name)
                let error = ProviderFailureAdapter.smtpError(failure, mechanism: c.mechanism)
                XCTAssertEqual(Self.name(of: error), c.expected, "\(c.name): \(failure)")
                if case SMTPClientError.recipientRejected(let address, let code, _) = error {
                    XCTAssertEqual(address.rawValue, "recipient@example.invalid")
                    XCTAssertEqual(code, 550)
                }
            }
        }
    }

    func testParallelSends() async throws {
        let core = try open()
        defer { core.close() }
        let fixture = try startFixture(core, security: .startTLS)
        let sends = 12
        try await withThrowingTaskGroup(of: ProviderSMTPReceipt.self) { group in
            for index in 0..<sends {
                let message = Data("Subject: parallel \(index)\r\n\r\nbody \(index)\r\n".utf8)
                let request = submission(port: fixture.port, security: .startTLS, anchor: fixture.certificate, message: message)
                group.addTask { try await core.sendSMTP(request) }
            }
            for try await receipt in group { XCTAssertTrue(receipt.finalReply.hasPrefix("250")) }
        }
        let subjects = try messages(core, fixture).compactMap { Data(base64Encoded: $0.dataBase64).map { String(decoding: $0, as: UTF8.self) } }
        XCTAssertEqual(Set(subjects).count, sends, "every message arrived once")
    }

    func testLargeMessageGoesThroughATmpFileThatIsDeleted() async throws {
        let core = try open()
        defer { core.close() }
        let fixture = try startFixture(core, security: .onThisMac)
        let large = Data(("Subject: large\r\n\r\n" + String(repeating: "0123456789abcdef\r\n", count: 12_000)).utf8)
        XCTAssertGreaterThan(large.count, PlainpostCore.inlineMessageLimit)
        _ = try await core.sendSMTP(submission(port: fixture.port, security: .onThisMac, anchor: nil, message: large))
        XCTAssertEqual(try messages(core, fixture).last.flatMap { Data(base64Encoded: $0.dataBase64) }, large)
        let tmp = core.configuration.dataDirectory.appendingPathComponent("tmp")
        let left = try FileManager.default.contentsOfDirectory(atPath: tmp.path)
        XCTAssertEqual(left, [], "the bridge deletes its tmp file when the call returns")
    }

    func testReaderRoleAllowList() async throws {
        let core = try open(role: .reader)
        defer { core.close() }
        func code(_ body: () async throws -> Void) async -> String {
            do {
                try await body()
                return "ok"
            } catch PlainpostCore.CoreError.failed(let code, _) {
                return code.rawValue
            } catch is ProviderFailure {
                return "provider_failure"
            } catch {
                return "\(error)"
            }
        }
        let refused = await [
            code { _ = try await core.sendSMTP(self.submission(port: 9, security: .startTLS, anchor: nil)) },
            code { _ = try await core.sendGraph(.init(accessToken: "synthetic", message: Data("x".utf8))) },
            code { _ = try await core.oauthRefresh(.init(issuer: .google, refreshToken: "synthetic", clientID: "x")) },
            code { _ = try await core.microsoftVerify(accessToken: "synthetic") },
        ]
        XCTAssertEqual(refused, ["forbidden", "forbidden", "forbidden", "forbidden"])
        // Allowed: these two are refused by the provider layer before any I/O, which shows they ran.
        let exchange = await code {
            _ = try await core.oauthExchange(.init(issuer: .google, code: "c", verifier: String(repeating: "v", count: 43), redirectURI: "x:/y", clientID: "bad"))
        }
        let profile = await code { _ = try await core.googleProfile(accessToken: "bad\ntoken") }
        XCTAssertEqual([exchange, profile], ["provider_failure", "provider_failure"])
        let detected = try await core.detectProvider(email: "someone@gmail.com")
        XCTAssertTrue(detected.found)
        XCTAssertEqual(detected.profile.route, .google)
        XCTAssertEqual(detected.profile.settings.imap.host, "imap.gmail.com")
    }

    func testNetworkRequestsAreRefusedOnCall() throws {
        let core = try open()
        defer { core.close() }
        let request = CoreAPIV1.Request.detectProvider(.init(email: "someone@gmail.com"))
        XCTAssertThrowsError(try core.call(request)) { error in
            guard case .failed(let code, _)? = error as? PlainpostCore.CoreError else { return XCTFail("\(error)") }
            XCTAssertEqual(code, .unsupportedRequest, "pp_core_call never does network I/O")
        }
    }

    func testOAuthFailureFactsCrossTheABI() async throws {
        let core = try open()
        defer { core.close() }
        do {
            _ = try await core.oauthRefresh(.init(issuer: .microsoft, refreshToken: "bad\ntoken", clientID: "00000000-0000-0000-0000-000000000001", resource: .graph))
            XCTFail("refreshed")
        } catch let failure as ProviderFailure {
            // Refused before any I/O; the OAuth adapter (PlainpostAccounts) reads it as today's invalidGrant.
            XCTAssertEqual(failure, ProviderFailure(kind: .rejected, phase: .http, message: "invalid_request"))
        }
    }

    func testTestAnchorsNeedTheConfigFlag() async throws {
        let core = try open(allowTestAnchors: false)
        defer { core.close() }
        let fixture = try startFixture(core, security: .implicitTLS)
        do {
            _ = try await core.sendSMTP(submission(port: fixture.port, security: .implicitTLS, anchor: fixture.certificate))
            XCTFail("sent with a test anchor the core doesn't allow")
        } catch PlainpostCore.CoreError.failed(let code, _) {
            XCTAssertEqual(code, .forbidden)
        }
    }

    /// DebugTrustCertificate: a fixture's fresh certificate is refused without an anchor until the core trusts it,
    /// and the request needs allowTestAnchors.
    func testDebugTrustCertificateTrustsAFixture() async throws {
        let refusing = try open(allowTestAnchors: false)
        defer { refusing.close() }
        do {
            try refusing.debugTrustCertificate(der: Data([0x30, 0x0a]))
            XCTFail("trusted a certificate without allowTestAnchors")
        } catch PlainpostCore.CoreError.failed(let code, _) {
            XCTAssertEqual(code, .forbidden)
        }
        let core = try open()
        defer { core.close() }
        let fixture = try startFixture(core, security: .implicitTLS)
        do {
            _ = try await core.sendSMTP(submission(port: fixture.port, security: .implicitTLS, anchor: nil))
            XCTFail("sent to a fixture whose certificate nothing trusts")
        } catch is ProviderFailure {}
        try core.debugTrustCertificate(der: fixture.certificate)
        let receipt = try await core.sendSMTP(submission(port: fixture.port, security: .implicitTLS, anchor: nil))
        XCTAssertTrue(receipt.finalReply.hasPrefix("250"), receipt.finalReply)
    }

    func testCancellingASendStopsItInTheCore() async throws {
        let core = try open()
        defer { core.close() }
        let server = try SilentServer()
        defer { server.stop() }
        let request = submission(port: server.port, security: .onThisMac, anchor: nil)
        let send = Task { try await core.sendSMTP(request) }
        XCTAssertTrue(server.waitForConnection(timeout: 5), "the core never connected")
        let cancelled = ContinuousClock.now
        send.cancel()
        do {
            _ = try await send.value
            XCTFail("sent")
        } catch {
            XCTAssertTrue(error is CancellationError, "\(error)")
        }
        // The core stopped the request: it closed its connection.
        XCTAssertTrue(server.waitForClose(timeout: 5), "the core kept the connection after the cancel")
        XCTAssertLessThan(ContinuousClock.now - cancelled, .seconds(5))
    }

    func testTheCoreTimeoutEndsASend() async throws {
        let core = try open()
        defer { core.close() }
        let server = try SilentServer()
        defer { server.stop() }
        let started = ContinuousClock.now
        do {
            _ = try await core.sendSMTP(submission(port: server.port, security: .onThisMac, anchor: nil, timeout: .seconds(1)))
            XCTFail("sent")
        } catch let failure as ProviderFailure {
            XCTAssertEqual(failure.kind, .timeout)
            XCTAssertEqual(Self.name(of: ProviderFailureAdapter.smtpError(failure, mechanism: .plain)), "SMTPClientError.unreachableBeforeData")
        }
        let elapsed = ContinuousClock.now - started
        XCTAssertGreaterThanOrEqual(elapsed, .milliseconds(900))
        XCTAssertLessThan(elapsed, .seconds(1) + PlainpostCore.providerCushion, "the core answered, not the bridge's cushion")
    }

    func testSecurityFollowsTodaysPortRule() {
        XCTAssertEqual(ProviderSMTPSecurity.forEndpoint(host: "127.0.0.1", port: 1025), .onThisMac)
        XCTAssertEqual(ProviderSMTPSecurity.forEndpoint(host: "smtp.example.com", port: 465), .implicitTLS)
        XCTAssertEqual(ProviderSMTPSecurity.forEndpoint(host: "smtp.example.com", port: 587), .startTLS)
        XCTAssertNil(ProviderSMTPSecurity.forEndpoint(host: "smtp.example.com", port: 25))
        XCTAssertEqual(PlainpostCore.seconds(.milliseconds(1500)), 2)
        XCTAssertEqual(PlainpostCore.seconds(.seconds(99_999)), 3600)
    }

    // MARK: - Helpers

    static func name(of error: any Error) -> String {
        switch error {
        case is CancellationError: "CancellationError"
        case let error as SMTPClientError:
            switch error {
            case .recipientRejected: "SMTPClientError.recipientRejected"
            case .unexpectedResponse: "SMTPClientError.unexpectedResponse"
            case .refusedBeforeData: "SMTPClientError.refusedBeforeData"
            default: "SMTPClientError.\(error)"
            }
        case let error as MailAuthenticationError: "MailAuthenticationError.\(error)"
        default: "\(type(of: error)).\(error)"
        }
    }

    /// A port nothing listens on.
    static func closedPort() throws -> Int {
        let server = try SilentServer()
        let port = server.port
        server.stop()
        return port
    }
}

/// A TCP server on 127.0.0.1 that accepts one connection and never says anything; it reports
/// when the peer closes.
private final class SilentServer: @unchecked Sendable {
    let port: Int
    private let listener: Int32
    private let connected = DispatchSemaphore(value: 0)
    private let closed = DispatchSemaphore(value: 0)
    private let accepted = AcceptedConnection()

    init() throws {
        let listener = socket(AF_INET, SOCK_STREAM, 0)
        guard listener >= 0 else { throw POSIXError(.EIO) }
        var address = sockaddr_in()
        address.sin_family = sa_family_t(AF_INET)
        address.sin_addr.s_addr = inet_addr("127.0.0.1")
        address.sin_port = 0
        let bound = withUnsafePointer(to: &address) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { bind(listener, $0, socklen_t(MemoryLayout<sockaddr_in>.size)) }
        }
        guard bound == 0, listen(listener, 4) == 0 else {
            close(listener)
            throw POSIXError(.EADDRINUSE)
        }
        var length = socklen_t(MemoryLayout<sockaddr_in>.size)
        _ = withUnsafeMutablePointer(to: &address) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { getsockname(listener, $0, &length) }
        }
        self.listener = listener
        port = Int(UInt16(bigEndian: address.sin_port))
        Thread.detachNewThread { [connected, closed, accepted] in
            let connection = accept(listener, nil, nil)
            guard connection >= 0 else { return }
            accepted.set(connection)
            connected.signal()
            var byte: UInt8 = 0
            while true {
                let count = read(connection, &byte, 1)
                if count <= 0 { break }
            }
            closed.signal()
        }
    }

    func waitForConnection(timeout: TimeInterval) -> Bool { connected.wait(timeout: .now() + timeout) == .success }
    func waitForClose(timeout: TimeInterval) -> Bool { closed.wait(timeout: .now() + timeout) == .success }

    func stop() {
        shutdown(listener, SHUT_RDWR)
        close(listener)
        let connection = accepted.get()
        if connection >= 0 { shutdown(connection, SHUT_RDWR) }
    }
}

private final class AcceptedConnection: @unchecked Sendable {
    private let lock = NSLock()
    private var descriptor: Int32 = -1

    func set(_ value: Int32) { lock.withLock { descriptor = value } }
    func get() -> Int32 { lock.withLock { descriptor } }
}
