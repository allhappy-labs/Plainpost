import Foundation
import PlainpostAccounts
import PlainpostCore
@testable import PlainpostCoreBridge
import PlainpostProtocolTypes
import XCTest

/// `CoreProviderDetector`: the Go core's `DetectProvider` answer as the email-first setup's `MailSetupRoute`, on
/// macOS and the iOS simulator. The catalog cases run through a real core (no network); the mapping's edges
/// through a scripted answer. `testLiveDetection` (opt-in: `PLAINPOST_LIVE_DETECTION=1`, or
/// `TEST_RUNNER_PLAINPOST_LIVE_DETECTION=1` through xcodebuild) asks the real DNS and ISPDB.
final class CoreProviderDetectorTests: XCTestCase {
    private var directories: [URL] = []

    override func tearDown() {
        for directory in directories { try? FileManager.default.removeItem(at: directory) }
        directories = []
    }

    private func open(role: CoreAPIV1.CoreRole) throws -> PlainpostCore {
        let directory = try temporaryDirectory()
        directories.append(directory)
        return try PlainpostCore(configuration: .init(dataDirectory: directory, role: role))
    }

    func testCatalogRoutesThroughTheCore() async throws {
        let core = try open(role: .reader)
        defer { core.close() }
        let detector = CoreProviderDetector(core: core)
        func route(_ email: String) async -> MailSetupRoute { await detector.route(for: EmailAddress(email)) }

        let gmail = await route("ada@gmail.com")
        XCTAssertEqual(gmail, .google(workspace: false))
        let outlook = await route("ada@outlook.com")
        XCTAssertEqual(outlook, .microsoft(business: false))
        let icloud = await route("ada@icloud.com")
        XCTAssertEqual(icloud, .appPassword(MailProviderCatalog.icloudGuide(customDomain: false)))
        let yahoo = await route("ada@yahoo.com")
        XCTAssertEqual(yahoo, .appPassword(MailProviderCatalog.yahooGuide))
        let aol = await route("ada@aol.com")
        XCTAssertEqual(aol, .appPassword(MailProviderCatalog.aolGuide))
        let fastmail = await route("ada@fastmail.com")
        XCTAssertEqual(fastmail, .appPassword(MailProviderCatalog.fastmailGuide))
        let proton = await route("ada@proton.me")
        XCTAssertEqual(proton, MailProviderCatalog.protonRoute, "Proton Mail Bridge on this Mac, with its note")
        let typo = await route("ada@")
        XCTAssertEqual(typo, .serverSettings(prefill: .guess(domain: ""), note: nil))
    }

    func testMappingOfEveryRoute() {
        let email = EmailAddress("ada@custom.example")
        func settings(_ imap: (String, Int, CoreAPIV1.SocketSecurity), _ smtp: (String, Int, CoreAPIV1.SocketSecurity), _ username: CoreAPIV1.UsernameTemplate = .emailAddress) -> CoreAPIV1.ProviderSettings {
            .init(imap: .init(host: imap.0, port: imap.1, security: imap.2), smtp: .init(host: smtp.0, port: smtp.1, security: smtp.2), username: username)
        }
        func route(_ profile: CoreAPIV1.ProviderProfile, found: Bool = true) -> MailSetupRoute {
            CoreProviderDetector.route(.init(found: found, profile: profile), email: email)
        }
        let gmail = settings(("imap.gmail.com", 993, .ssl), ("smtp.gmail.com", 587, .startTLS))
        XCTAssertEqual(route(.init(route: .google, provider: .gmail, workspace: true, settings: gmail)), .google(workspace: true))
        XCTAssertEqual(route(.init(route: .microsoft, provider: .microsoft, business: true, settings: gmail)), .microsoft(business: true))

        let icloud = settings(("imap.mail.me.com", 993, .ssl), ("smtp.mail.me.com", 587, .startTLS))
        let custom = route(.init(route: .appPassword, provider: .icloud, asksForICloudAddress: true, providerName: "iCloud", settings: icloud, sentMailbox: "Sent Messages"))
        XCTAssertEqual(custom, .appPassword(MailProviderCatalog.icloudGuide(customDomain: true)))

        let discovered = settings(("mail.custom.example", 993, .ssl), ("mail.custom.example", 465, .ssl), .localPart)
        XCTAssertEqual(
            route(.init(route: .password, providerName: "Custom Mail", settings: discovered)),
            .password(MailServerSettings(
                imap: .init(host: "mail.custom.example", port: 993, security: .ssl),
                smtp: .init(host: "mail.custom.example", port: 465, security: .ssl),
                username: .localPart
            ), providerName: "Custom Mail"))
        // An app-password provider this build has no guide for still gets its servers.
        XCTAssertEqual(
            route(.init(route: .appPassword, provider: .unknown("newmail"), providerName: "New", settings: discovered)),
            route(.init(route: .password, providerName: "New", settings: discovered)))

        let guess = settings(("imap.custom.example", 993, .ssl), ("smtp.custom.example", 587, .startTLS))
        XCTAssertEqual(route(.init(route: .serverSettings, settings: guess), found: false), .guess(for: email))
        XCTAssertEqual(route(.init(route: .unknown("later"), settings: guess)), .guess(for: email))

        // Something this build can't read: the guess, never a crash.
        let odd = settings(("imap.custom.example", 993, .unknown("quantum")), ("smtp.custom.example", 587, .startTLS))
        XCTAssertEqual(route(.init(route: .password, settings: odd)), .guess(for: email))
        XCTAssertEqual(route(.init(route: .password, settings: settings(("a", 993, .ssl), ("b", 465, .ssl), .unknown("x")))), .guess(for: email))
    }

    func testAFailedOrMissingCoreAnswersTheGuess() async {
        let email = EmailAddress("ada@Custom.Example")
        let failing = CoreProviderDetector { _ in throw ProviderFailure(kind: .timeout, message: "slow") }
        let failed = await failing.route(for: email)
        XCTAssertEqual(failed, .serverSettings(prefill: .guess(domain: "custom.example"), note: nil))

        // A closed core (as after the app's core went away) answers the guess too.
        let core = try? open(role: .writer)
        core?.close()
        if let core {
            let closed = await CoreProviderDetector(core: core).route(for: email)
            XCTAssertEqual(closed, .serverSettings(prefill: .guess(domain: "custom.example"), note: nil))
        }
    }

    func testTheRuntimeInstallsTheCoresDetector() async {
        PlainpostCoreRuntime.startForTesting()
        XCTAssertTrue(ProviderDetectionRuntime.isInstalled)
        let gmail = await ProcessProviderDetector().route(for: EmailAddress("ada@googlemail.com"))
        XCTAssertEqual(gmail, .google(workspace: false))
    }

    /// The real resolver and ISPDB from inside the core (MX and SRV through DNS-SD, `systemdns`): read-only lookups.
    func testLiveDetection() async throws {
        let environment = ProcessInfo.processInfo.environment
        try XCTSkipUnless(environment["PLAINPOST_LIVE_DETECTION"] == "1", "set PLAINPOST_LIVE_DETECTION=1 to ask the real DNS")
        for role in [CoreAPIV1.CoreRole.reader, .writer] {
            let core = try open(role: role)
            defer { core.close() }
            let byMX = try await core.detectProvider(email: "someone@olhapi.com")
            print("live \(role.rawValue) olhapi.com: \(byMX)")
            XCTAssertTrue(byMX.found)
            XCTAssertEqual(byMX.profile.settings.imap.host, "imap.purelymail.com", "Purelymail by MX")
            let byISPDB = try await core.detectProvider(email: "someone@gmx.de")
            print("live \(role.rawValue) gmx.de: \(byISPDB)")
            XCTAssertTrue(byISPDB.found)
            XCTAssertEqual(byISPDB.profile.route, .password)
            XCTAssertEqual(byISPDB.profile.settings.imap.host, "imap.gmx.net", "gmx.de through ISPDB")
            let route = await CoreProviderDetector(core: core).route(for: EmailAddress("someone@olhapi.com"))
            guard case .password(let settings, _) = route else { return XCTFail("olhapi.com route \(route)") }
            XCTAssertEqual(settings.smtp.host, "smtp.purelymail.com")
        }
    }
}
