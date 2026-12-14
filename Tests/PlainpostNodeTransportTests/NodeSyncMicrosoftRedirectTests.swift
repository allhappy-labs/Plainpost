import XCTest
import PlainpostAccountProtocol
@testable import PlainpostNodeTransport

/// The Node redeems Microsoft codes issued to the Mac's loopback or the
/// iPhone's `msauth.<scheme>://auth` redirect, and nothing else.
final class NodeSyncMicrosoftRedirectTests: XCTestCase {
    func testAcceptsMacLoopbackAndIPhoneMsauthForms() {
        for accepted in [
            "http://127.0.0.1:52100/oauth/mail/microsoft",
            "msauth.com.marynavdovenko.plainpost.ios://auth",
            "msauth.dev.plainpost-oauth+x://auth",
        ] {
            XCTAssertTrue(NodeSyncMailModeValidation.microsoftRedirectURI(accepted), accepted)
        }
    }

    func testRefusesTheOldFormAndNearMisses() {
        for refused in [
            "com.marynavdovenko.plainpost.ios:/oauth/microsoft",
            "msauth.com.marynavdovenko.plainpost.ios:/oauth/microsoft",
            "msauth.Com.Marynavdovenko.Plainpost.iOS://auth",
            "msauth.com.marynavdovenko.plainpost.ios://auth/",
            "msauth.com.marynavdovenko.plainpost.ios://auth?x=1",
            "msauth.com.marynavdovenko.plainpost.ios://other",
            "com.marynavdovenko.plainpost.ios://auth",
            "msauth.://auth",
            "msauth.1app://auth",
            "http://127.0.0.1:52100/oauth/microsoft",
        ] {
            XCTAssertFalse(NodeSyncMailModeValidation.microsoftRedirectURI(refused), refused)
        }
    }

    func testCapabilitiesNameGraphAndExchangeConsent() throws {
        XCTAssertEqual(NodeSyncMicrosoftProviderCapabilities.consentScopes, [
            "https://graph.microsoft.com/Mail.Send", "https://graph.microsoft.com/User.Read",
            "https://outlook.office.com/IMAP.AccessAsUser.All", "https://outlook.office.com/SMTP.Send", "offline_access",
        ])
        XCTAssertThrowsError(try NodeSyncMicrosoftProviderCapabilities(
            authorize: false, clientID: nil,
            scopes: ["https://outlook.office.com/IMAP.AccessAsUser.All", "https://outlook.office.com/SMTP.Send", "offline_access"]))
    }
}
