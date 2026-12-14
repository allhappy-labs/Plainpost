import XCTest
import PlainpostCoreBridge
@testable import PlainpostCore
import PlainpostTestSupport

final class XOAUTH2TransportTests: XCTestCase {
    override func setUp() {
        super.setUp()
        // Sends go through the process's core (ProviderTransportRuntime).
        PlainpostCoreRuntime.startForTesting()
    }

    func testSMTPAuthenticatesWithXOAUTH2WithoutPasswordMechanisms() async throws {
        let fixture = try await XOAUTH2MailFixture.start(username: "ada@example.test", acceptedToken: "access-1")
        defer { fixture.stop() }
        let smtp = MailTransportClientFactory.smtpClient(host: "127.0.0.1", port: fixture.smtpPort)
        try await smtp.send(username: "ada@example.test", authentication: .xoauth2(accessToken: "access-1"),
                            from: EmailAddress("ada@example.test"), to: [EmailAddress("fixture@example.test")],
                            data: "Subject: t\r\n\r\nbody")
        XCTAssertFalse(fixture.transcript.contains("LOGIN "))
        XCTAssertFalse(fixture.transcript.contains("AUTH PLAIN"))
        XCTAssertEqual(fixture.acceptedAuthenticationCount, 1)
    }

    func testSMTPRejectsRevokedTokenBeforeAnyEnvelope() async throws {
        let fixture = try await XOAUTH2MailFixture.start(username: "ada@example.test", acceptedToken: "access-1")
        defer { fixture.stop() }
        let smtp = MailTransportClientFactory.smtpClient(host: "127.0.0.1", port: fixture.smtpPort)
        do {
            try await smtp.send(username: "ada@example.test", authentication: .xoauth2(accessToken: "revoked"),
                                from: EmailAddress("ada@example.test"), to: [EmailAddress("fixture@example.test")],
                                data: "Subject: t\r\n\r\nbody")
            XCTFail("revoked token sent mail")
        } catch MailAuthenticationError.rejected {}
        XCTAssertEqual(fixture.acceptedAuthenticationCount, 0)
        XCTAssertEqual(fixture.acceptedMessageCount, 0)
        XCTAssertFalse(fixture.transcript.contains("MAIL FROM"))
        XCTAssertTrue(fixture.transcript.contains("AUTH XOAUTH2 <xoauth2>"))
    }

    func testSMTPMissingXOAUTH2CapabilityFailsWithoutSendingToken() async throws {
        let fixture = try await XOAUTH2MailFixture.start(
            username: "ada@example.test", acceptedToken: "access-1", advertisesXOAUTH2: false)
        defer { fixture.stop() }
        let smtp = MailTransportClientFactory.smtpClient(host: "127.0.0.1", port: fixture.smtpPort)
        do {
            try await smtp.send(username: "ada@example.test", authentication: .xoauth2(accessToken: "access-1"),
                                from: EmailAddress("ada@example.test"), to: [EmailAddress("fixture@example.test")],
                                data: "Subject: t\r\n\r\nbody")
            XCTFail("SMTP authenticated without XOAUTH2 capability")
        } catch MailAuthenticationError.mechanismUnavailable {}
        XCTAssertFalse(fixture.transcript.contains("AUTH "))
        XCTAssertEqual(fixture.acceptedAuthenticationCount, 0)
    }

    // MARK: Refusal classification (only credential refusals drive refresh and reauthorization)

    private func smtpOutcome(_ refusals: XOAUTH2MailFixture.Refusals) async throws -> (Error?, String) {
        let fixture = try await XOAUTH2MailFixture.start(
            username: "ada@example.test", acceptedToken: "access-1", refusals: refusals)
        defer { fixture.stop() }
        let smtp = MailTransportClientFactory.smtpClient(host: "127.0.0.1", port: fixture.smtpPort)
        do {
            try await smtp.send(username: "ada@example.test", authentication: .xoauth2(accessToken: "stale"),
                                from: EmailAddress("ada@example.test"), to: [EmailAddress("fixture@example.test")],
                                data: "Subject: t\r\n\r\nbody")
            return (nil, fixture.transcript)
        } catch {
            return (error, fixture.transcript)
        }
    }

    func testSMTPTemporaryAuthenticationRefusalsAreNotRejected() async throws {
        for lines in [
            ["454 4.7.0 Too many login attempts, please try again later."],
            ["421 4.7.0 Try again later, closing connection."],
            ["432 4.7.12 A password transition is needed"],
        ] {
            let (error, transcript) = try await smtpOutcome(.init(smtpWithoutChallenge: lines))
            XCTAssertEqual(error as? MailAuthenticationError, .temporarilyRefused, lines[0])
            XCTAssertFalse(transcript.contains("MAIL FROM"))
        }
        let (afterChallenge, _) = try await smtpOutcome(.init(smtpAfterChallenge: ["454 4.7.0 Temporary authentication failure"]))
        XCTAssertEqual(afterChallenge as? MailAuthenticationError, .temporarilyRefused)
    }

    func testSMTPCredentialRefusalNeedsTheChallengeOr578() async throws {
        let (withoutChallenge, transcript) = try await smtpOutcome(.init(smtpWithoutChallenge: [
            "535-5.7.8 Username and Password not accepted.",
            "535 5.7.8 https://support.google.com/mail/?p=BadCredentials",
        ]))
        XCTAssertEqual(withoutChallenge as? MailAuthenticationError, .rejected)
        XCTAssertFalse(transcript.contains("MAIL FROM"))

        let (challenged, _) = try await smtpOutcome(.init(smtpAfterChallenge: ["535 5.7.1 Credentials rejected"]))
        XCTAssertEqual(challenged as? MailAuthenticationError, .rejected)

        let (other535, _) = try await smtpOutcome(.init(smtpWithoutChallenge: ["535 5.7.0 Something else"]))
        XCTAssertNotEqual(other535 as? MailAuthenticationError, .rejected)
    }

    /// `534 5.7.14` is Gmail's "log in via your web browser" refusal. Like its
    /// IMAP twin it arrives without a SASL error challenge and never clears by
    /// itself, so it must reach Reauthorize Gmail instead of a retry loop.
    func testSMTPWebLoginRefusalIsACredentialRefusal() async throws {
        for lines in [
            ["534-5.7.14 <https://accounts.google.com/signin/continue> Please log in via",
             "534 5.7.14 your web browser. For more information, go to"],
            ["534 5.7.14 Please log in via your web browser"],
        ] {
            let (error, transcript) = try await smtpOutcome(.init(smtpWithoutChallenge: lines))
            XCTAssertEqual(error as? MailAuthenticationError, .rejected, lines[0])
            XCTAssertFalse(transcript.contains("MAIL FROM"))
        }
        // Other 534 replies carry no durable-refusal marker and stay transient.
        let (other534, _) = try await smtpOutcome(.init(smtpWithoutChallenge: ["534 5.7.9 Application-specific password required"]))
        XCTAssertNotEqual(other534 as? MailAuthenticationError, .rejected)
    }
}
