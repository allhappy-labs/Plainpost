import PlainpostAccounts
import PlainpostCore
import XCTest

final class MailProviderCatalogTests: XCTestCase {
    func testSupportedEndpointPairs() {
        XCTAssertTrue(MailServerEndpoint(host: "imap.example.com", port: 993, security: .ssl).isSupportedIMAP)
        XCTAssertTrue(MailServerEndpoint(host: "imap.example.com", port: 143, security: .startTLS).isSupportedIMAP)
        XCTAssertFalse(MailServerEndpoint(host: "imap.example.com", port: 143, security: .ssl).isSupportedIMAP)
        XCTAssertFalse(MailServerEndpoint(host: "imap.example.com", port: 993, security: .startTLS).isSupportedIMAP)
        XCTAssertFalse(MailServerEndpoint(host: "imap.example.com", port: 1993, security: .ssl).isSupportedIMAP)

        XCTAssertTrue(MailServerEndpoint(host: "smtp.example.com", port: 465, security: .ssl).isSupportedSMTP)
        XCTAssertTrue(MailServerEndpoint(host: "smtp.example.com", port: 587, security: .startTLS).isSupportedSMTP)
        XCTAssertFalse(MailServerEndpoint(host: "smtp.example.com", port: 25, security: .startTLS).isSupportedSMTP)
        XCTAssertFalse(MailServerEndpoint(host: "smtp.example.com", port: 587, security: .ssl).isSupportedSMTP)
        XCTAssertFalse(MailServerEndpoint(host: "smtp.example.com", port: 465, security: .startTLS).isSupportedSMTP)
        // An IMAP pair is never a supported SMTP pair and vice versa.
        XCTAssertFalse(MailServerEndpoint(host: "mail.example.com", port: 993, security: .ssl).isSupportedSMTP)
        XCTAssertFalse(MailServerEndpoint(host: "mail.example.com", port: 465, security: .ssl).isSupportedIMAP)
        // Plain text only to a server on this Mac (Proton Mail Bridge), never to a name.
        XCTAssertTrue(MailServerEndpoint(host: "127.0.0.1", port: 1143, security: .onThisMac).isSupportedIMAP)
        XCTAssertTrue(MailServerEndpoint(host: "localhost", port: 1025, security: .onThisMac).isSupportedSMTP)
        XCTAssertFalse(MailServerEndpoint(host: "127.evil.com", port: 1143, security: .onThisMac).isSupportedIMAP)
        XCTAssertFalse(MailServerEndpoint(host: "imap.example.com", port: 143, security: .onThisMac).isSupportedIMAP)
    }

    func testAppPasswordNormalisation() {
        let letters = AppPasswordRule.sixteenLetters
        XCTAssertEqual(letters.normalized(" abcd-efgh-ijkl-mnop "), "abcdefghijklmnop")
        XCTAssertEqual(letters.normalized("abcd efgh\tijkl\nmnop"), "abcdefghijklmnop")
        XCTAssertTrue(letters.isValid("abcd-efgh-ijkl-mnop"))
        XCTAssertTrue(letters.isValid("abcd efgh ijkl mnop"))
        XCTAssertFalse(letters.isValid("abcd-efgh-ijkl-mno"))
        XCTAssertFalse(letters.isValid("abcd-efgh-ijkl-mn0p"))
        XCTAssertFalse(letters.isValid("abcd-efgh-ijkl-mnopq"))

        // iCloud: Apple shows xxxx-xxxx-xxxx-xxxx; only spaces go, the dashes stay.
        let apple = AppPasswordRule.appleDashed
        XCTAssertEqual(apple.normalized(" abcd-efgh-ijkl-mnop "), "abcd-efgh-ijkl-mnop")
        XCTAssertTrue(apple.isValid("abcd-efgh-ijkl-mnop"))
        XCTAssertTrue(apple.isValid("abcdefghijklmnop"))
        XCTAssertFalse(apple.isValid("abcd-efgh-ijkl-mn0p"))
        XCTAssertFalse(apple.isValid("abcd--efgh-ijkl-mnop"))
        XCTAssertFalse(apple.isValid("abc-defgh-ijkl-mnop"))

        let alphanumerics = AppPasswordRule.sixteenAlphanumerics
        XCTAssertTrue(alphanumerics.isValid("abcd1234efgh5678"))
        XCTAssertTrue(alphanumerics.isValid("abcd 1234 efgh 5678"))
        XCTAssertFalse(alphanumerics.isValid("abcd1234efgh567"))
        XCTAssertFalse(alphanumerics.isValid("abcd1234efgh567!"))

        guard let icloud = MailProviderCatalog.appPasswordGuide(for: .icloud, profile: .icloud, asksForICloudAddress: false) else {
            return XCTFail("iCloud has an app password guide")
        }
        XCTAssertEqual(icloud.rule, .appleDashed)
        XCTAssertEqual(icloud.formatHint, "xxxx-xxxx-xxxx-xxxx")
        XCTAssertEqual(icloud.helpURL, URL(string: "https://account.apple.com/account/manage"))
        XCTAssertEqual(icloud.profile, .icloud)
        XCTAssertFalse(icloud.asksForICloudAddress)

        guard let fastmail = MailProviderCatalog.appPasswordGuide(for: .fastmail, profile: .fastmail, asksForICloudAddress: false) else {
            return XCTFail("Fastmail has an app password guide")
        }
        XCTAssertEqual(fastmail.rule, .sixteenAlphanumerics)
        XCTAssertEqual(fastmail.profile, .fastmail)
        XCTAssertEqual(fastmail.helpURL, URL(string: "https://app.fastmail.com/settings/security/apps"))
    }

    func testConsumerRoutesAndGuides() {
        XCTAssertEqual(MailProviderCatalog.consumerRoute(forDomain: " GMail.com. "), .google(workspace: false))
        XCTAssertEqual(MailProviderCatalog.consumerRoute(forDomain: "hotmail.co.uk"), .microsoft(business: false))
        XCTAssertNil(MailProviderCatalog.consumerRoute(forDomain: "icloud.com"))
        XCTAssertNil(MailProviderCatalog.consumerRoute(forDomain: "workspace.example"))
        XCTAssertNil(MailProviderCatalog.appPasswordGuide(for: .gmail, profile: .gmail, asksForICloudAddress: false))
        XCTAssertEqual(MailProviderCatalog.appPasswordGuide(for: .icloud, profile: .icloud, asksForICloudAddress: true)?.asksForICloudAddress, true)
        XCTAssertEqual(MailProviderCatalog.appPasswordGuide(for: .yahoo, profile: .yahoo, asksForICloudAddress: false), MailProviderCatalog.yahooGuide)
        XCTAssertEqual(MailProviderCatalog.appPasswordGuide(for: .aol, profile: .aol, asksForICloudAddress: false), MailProviderCatalog.aolGuide)
    }

    func testCoreMissingDetectionIsTheGuess() async {
        let detector = UnavailableProviderDetector()
        let guess = await detector.route(for: EmailAddress("ada@Example.ORG."))
        XCTAssertEqual(guess, .serverSettings(prefill: .guess(domain: "example.org"), note: nil))
        let typo = await detector.route(for: EmailAddress("ada"))
        XCTAssertEqual(typo, .serverSettings(prefill: .guess(domain: ""), note: nil))
    }

    func testNameForHost() {
        XCTAssertEqual(MailProviderCatalog.name(forHost: "imap.gmail.com"), "Gmail")
        XCTAssertEqual(MailProviderCatalog.name(forHost: "outlook.office365.com"), "Outlook")
        XCTAssertEqual(MailProviderCatalog.name(forHost: "imap.mail.me.com"), "iCloud")
        XCTAssertEqual(MailProviderCatalog.name(forHost: "IMAP.MAIL.YAHOO.COM"), "Yahoo")
        XCTAssertEqual(MailProviderCatalog.name(forHost: "imap.aol.com"), "AOL")
        XCTAssertEqual(MailProviderCatalog.name(forHost: "imap.fastmail.com"), "Fastmail")
        XCTAssertEqual(MailProviderCatalog.name(forHost: "imap.purelymail.com"), "Purelymail")
        XCTAssertEqual(MailProviderCatalog.name(forHost: "notgmail.com"), nil)
    }

    func testUsernameTemplates() {
        let email = EmailAddress("Ada.Lovelace@Example.org")
        let byAddress = MailServerSettings.guess(domain: "example.org")
        XCTAssertEqual(byAddress.imap, MailServerEndpoint(host: "imap.example.org", port: 993, security: .ssl))
        XCTAssertEqual(byAddress.smtp, MailServerEndpoint(host: "smtp.example.org", port: 587, security: .startTLS))
        XCTAssertEqual(byAddress.username, .emailAddress)
        XCTAssertEqual(byAddress.username(for: email), "Ada.Lovelace@Example.org")

        let byLocalPart = MailServerSettings(imap: byAddress.imap, smtp: byAddress.smtp, username: .localPart)
        XCTAssertEqual(byLocalPart.username(for: email), "Ada.Lovelace")
    }

    func testNewProviderProfiles() {
        XCTAssertEqual(MailProviderProfile.yahoo.imapHost, "imap.mail.yahoo.com")
        XCTAssertEqual(MailProviderProfile.yahoo.smtpPort, 465)
        XCTAssertEqual(MailProviderProfile.aol.smtpHost, "smtp.aol.com")
        XCTAssertEqual(MailProviderProfile.fastmail.imapPort, 993)
        XCTAssertEqual(MailProviderProfile.fastmail.sentMailbox, "Sent")
        XCTAssertEqual(MailProviderProfile.fastmail.kind, .fastmail)
    }
}
