import XCTest
@testable import PlainpostCore
import PlainpostTestSupport

final class TransportSecurityPolicyTests: XCTestCase {
    func testCleartextTransportAllowsLoopbackHarnessHosts() throws {
        XCTAssertNoThrow(try MailTransportSecurityPolicy.validateCleartextHarnessHost("127.0.0.1"))
        XCTAssertNoThrow(try MailTransportSecurityPolicy.validateCleartextHarnessHost("localhost"))
        XCTAssertNoThrow(try MailTransportSecurityPolicy.validateCleartextHarnessHost("::1"))
    }

    func testCleartextTransportRejectsRemoteHosts() {
        XCTAssertThrowsError(try MailTransportSecurityPolicy.validateCleartextHarnessHost("imap.example.com")) { error in
            XCTAssertEqual(
                error as? PlainpostError,
                .validationFailed("Cleartext mail transport is only allowed for loopback test harnesses.")
            )
        }
    }

    func testSMTPClientNeverSendsPlaintextToARemoteHost() async {
        // A remote host on a port other than 465/587 has no security: refused before the core is called.
        let transport = RecordingSMTPTransport()
        let client = CoreSMTPClient(host: "smtp.example.com", port: 2525, transport: transport)

        do {
            try await client.send(
                username: "me@example.com",
                password: "secret",
                from: EmailAddress("me@example.com"),
                to: [EmailAddress("alice@example.com")],
                data: "Subject: Blocked\r\n\r\nBody"
            )
            XCTFail("Expected remote SMTP without TLS to be rejected.")
        } catch {
            XCTAssertEqual(error as? PlainpostError, .validationFailed("Secure SMTP transport is not implemented for this port."))
        }
        let submissions = await transport.submissions
        XCTAssertTrue(submissions.isEmpty)
    }

    func testSMTPFactoryUsesTheCoreWithTLSForRemoteSubmissionPortsAndPlaintextOnlyForLoopbackHarnesses() async throws {
        for (host, port, security) in [
            ("smtp.example.com", 465, ProviderSMTPSecurity.implicitTLS),
            ("smtp.example.com", 587, .startTLS),
            ("127.0.0.1", 2525, .onThisMac),
            ("localhost", 587, .onThisMac),
        ] {
            let transport = RecordingSMTPTransport()
            let client = MailTransportClientFactory.smtpClient(host: host, port: port, transport: transport)
            XCTAssertTrue(client is CoreSMTPClient, "\(host):\(port)")
            try await client.send(
                username: "me@example.com", password: "secret", from: EmailAddress("me@example.com"),
                to: [EmailAddress("alice@example.com")], data: "Subject: x\r\n\r\nBody")
            let submissions = await transport.submissions
            XCTAssertEqual(submissions.map(\.security), [security], "\(host):\(port)")
            XCTAssertEqual(submissions.first?.host, host)
            XCTAssertEqual(submissions.first?.port, port)
        }
        XCTAssertTrue(MailTransportClientFactory.smtpClient(host: "smtp.example.com", port: 25) is UnsupportedSMTPSecurityClient)
        XCTAssertTrue(MailTransportClientFactory.smtpClient(host: "smtp.example.com", port: 2525) is UnsupportedSMTPSecurityClient)
    }

    /// The host the security rule reads is the host the core connects to: trimmed, one trailing dot dropped, an
    /// IPv6 literal unbracketed (the core refuses `localhost.`-style names it can't dial as loopback otherwise).
    func testSMTPHostIsNormalisedOnceForTheRuleAndTheConnection() async throws {
        for (host, port, security, sent) in [
            (" localhost. ", 587, ProviderSMTPSecurity.onThisMac, "localhost"),
            ("[::1]", 1025, .onThisMac, "::1"),
            ("LOCALHOST.", 2525, .onThisMac, "LOCALHOST"),
            ("\tsmtp.example.com.\n", 465, .implicitTLS, "smtp.example.com"),
        ] {
            let transport = RecordingSMTPTransport()
            let client = MailTransportClientFactory.smtpClient(host: host, port: port, transport: transport)
            try await client.send(
                username: "me@example.com", password: "secret", from: EmailAddress("me@example.com"),
                to: [EmailAddress("alice@example.com")], data: "Subject: x\r\n\r\nBody")
            let submissions = await transport.submissions
            XCTAssertEqual(submissions.map(\.security), [security], host)
            XCTAssertEqual(submissions.first?.host, sent, host)
        }
        XCTAssertEqual(MailTransportSecurityPolicy.normalizedHost("localhost.."), "localhost..")
        XCTAssertEqual(MailTransportSecurityPolicy.normalizedHost("127.0.0.1."), "127.0.0.1.")
        XCTAssertFalse(MailTransportSecurityPolicy.isLoopback("localhost.."))
        XCTAssertFalse(MailTransportSecurityPolicy.isLoopback("127.example."))
    }

    func testLoopbackMeansOnlyRealLoopbackAddresses() {
        for host in ["127.0.0.1", "127.1.2.3", " 127.0.0.1 ", "::1", "[::1]", "localhost", "LOCALHOST", "localhost."] {
            XCTAssertTrue(MailTransportSecurityPolicy.isLoopback(host), host)
        }
        for host in [
            "127.evil.com", "127.0.0.1.evil.com", "127.0.0.256", "127.0.0", "127.0.0.1.", "1270.0.0.1",
            "127.example", "127.0.0.01x", "localhost.evil.com", "evil-localhost", "128.0.0.1", "",
        ] {
            XCTAssertFalse(MailTransportSecurityPolicy.isLoopback(host), host)
        }
        // A name that merely starts with "127." gets TLS like any remote server.
        XCTAssertEqual(ProviderSMTPSecurity.forEndpoint(host: "127.evil.com", port: 465), .implicitTLS)
        XCTAssertTrue(MailTransportClientFactory.smtpClient(host: "127.evil.com", port: 465) is CoreSMTPClient)
        XCTAssertTrue(MailTransportClientFactory.smtpClient(host: "127.evil.com", port: 2525) is UnsupportedSMTPSecurityClient)
    }
}
