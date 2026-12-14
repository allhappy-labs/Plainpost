#if os(iOS)
import CryptoKit
import Foundation
import PlainpostAccounts
import PlainpostCore
import PlainpostUI
import XCTest

@MainActor
final class IOSMailOAuthSessionTests: XCTestCase {
    private let client = GoogleOAuthPublicClient(
        clientID: "123-abc.apps.googleusercontent.com",
        registeredSchemes: ["com.googleusercontent.apps.123-abc"])!

    func testAuthorizationUsesFreshPKCEAndValidatesCallback() async throws {
        var attempts: [(String, String)] = []
        let session = IOSMailOAuthSession { url, scheme in
            XCTAssertEqual(scheme, self.client.callbackScheme)
            let query = try XCTUnwrap(URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems)
            func value(_ name: String) -> String? { query.first(where: { $0.name == name })?.value }
            XCTAssertEqual(value("client_id"), self.client.clientID)
            XCTAssertEqual(value("redirect_uri"), self.client.redirectURI)
            XCTAssertEqual(value("scope"), "https://mail.google.com/ https://www.googleapis.com/auth/calendar.calendarlist.readonly https://www.googleapis.com/auth/calendar.events")
            XCTAssertNil(value("include_granted_scopes"))
            XCTAssertEqual(value("code_challenge_method"), "S256")
            XCTAssertNil(value("client_secret"))
            let state = try XCTUnwrap(value("state"))
            let challenge = try XCTUnwrap(value("code_challenge"))
            XCTAssertGreaterThanOrEqual(state.count, 43)
            attempts.append((state, challenge))
            return URL(string: "\(self.client.redirectURI)?state=\(state)&code=4%2Fcode")!
        }
        let first = try await session.authorize(client: client, loginHint: "ada+mail@example.test", consent: .newSignIn)
        let expectedChallenge = Data(SHA256.hash(data: Data(first.verifier.utf8))).base64EncodedString()
            .replacingOccurrences(of: "+", with: "-").replacingOccurrences(of: "/", with: "_")
            .replacingOccurrences(of: "=", with: "")
        XCTAssertEqual(attempts[0].1, expectedChallenge)
        XCTAssertEqual(first.code, "4/code")
        _ = try await session.authorize(client: client, loginHint: "ada@example.test", consent: .newSignIn)
        XCTAssertNotEqual(attempts[0].0, attempts[1].0)
        XCTAssertFalse(String(reflecting: first).contains("4/code"))
    }

    /// Sign in again keeps what was granted (decision 15, scopes-v1).
    func testSignInAgainConsentIncludesGrantedScopes() async throws {
        for consent in [GoogleOAuthConsent.signInAgain] {
            let session = IOSMailOAuthSession { url, _ in
                let query = try XCTUnwrap(URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems)
                XCTAssertEqual(query.filter { $0.name == "scope" }.map(\.value), [consent.scopes.joined(separator: " ")])
                XCTAssertEqual(query.filter { $0.name == "include_granted_scopes" }.map(\.value), ["true"])
                let state = try XCTUnwrap(query.first(where: { $0.name == "state" })?.value)
                return URL(string: "\(self.client.redirectURI)?state=\(state)&code=4%2Fcode")!
            }
            _ = try await session.authorize(client: client, loginHint: "ada@example.test", consent: consent)
        }
    }

    func testOneTapGmailSignInShowsAccountChooserWithoutLoginHint() async throws {
        let session = IOSMailOAuthSession { url, _ in
            let query = try XCTUnwrap(URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems)
            XCTAssertFalse(query.contains(where: { $0.name == "login_hint" }))
            let state = try XCTUnwrap(query.first(where: { $0.name == "state" })?.value)
            return URL(string: "\(self.client.redirectURI)?state=\(state)&code=4%2Fcode")!
        }

        let result = try await session.authorize(client: client, loginHint: "", consent: .newSignIn)
        XCTAssertEqual(result.code, "4/code")
    }

    func testCallbackRejectsMismatchDuplicatesAndReplayState() throws {
        let redirect = client.redirectURI, state = String(repeating: "s", count: 43)
        let invalid = [
            "other:/oauth2redirect?state=\(state)&code=x",
            "\(redirect)/other?state=\(state)&code=x",
            "\(redirect)?state=other&code=x",
            "\(redirect)?state=\(state)&state=\(state)&code=x",
            "\(redirect)?state=\(state)&code=x&code=y",
            "\(redirect)?state=\(state)",
            "\(redirect)?state=\(state)&code=x#fragment",
        ]
        for text in invalid {
            XCTAssertThrowsError(try IOSMailOAuthSession.validate(
                callback: URL(string: text)!, redirectURI: redirect, expectedState: state), text)
        }
        XCTAssertThrowsError(try IOSMailOAuthSession.validate(
            callback: URL(string: "\(redirect)?state=\(state)&error=access_denied")!,
            redirectURI: redirect, expectedState: state)) {
                XCTAssertEqual($0 as? IOSMailOAuthSession.Failure, .denied)
            }
    }

    func testGoogleCallbackAcceptsAdditionalResponseParameters() throws {
        let state = String(repeating: "s", count: 43)
        let callback = URL(string: "\(client.redirectURI)?state=\(state)&code=4%2Fcode&scope=https%3A%2F%2Fmail.google.com%2F&authuser=0&prompt=consent")!
        XCTAssertEqual(try IOSMailOAuthSession.validate(
            callback: callback, redirectURI: client.redirectURI, expectedState: state), "4/code")
        let unknown = URL(string: "\(client.redirectURI)?state=\(state)&code=4%2Fcode&extra=ignored")!
        XCTAssertEqual(try IOSMailOAuthSession.validate(
            callback: unknown, redirectURI: client.redirectURI, expectedState: state), "4/code")
        let duplicateState = URL(string: "\(client.redirectURI)?state=\(state)&state=\(state)&code=x&scope=a")!
        XCTAssertThrowsError(try IOSMailOAuthSession.validate(
            callback: duplicateState, redirectURI: client.redirectURI, expectedState: state))
    }

    func testMicrosoftAuthorizationUsesExactRegisteredRedirectAndDistinctExchangeScopes() async throws {
        let microsoft = try XCTUnwrap(MicrosoftOAuthPublicClient(
            clientID: "00000000-1111-4222-8333-444444444444",
            redirectURI: "msauth.com.plainpost.mail://auth",
            registeredSchemes: ["msauth.com.plainpost.mail"], supportsPersonalAccounts: true))
        let session = IOSMailOAuthSession { url, scheme in
            XCTAssertEqual(scheme, microsoft.callbackScheme)
            let query = try XCTUnwrap(URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems)
            func value(_ name: String) -> String? { query.first(where: { $0.name == name })?.value }
            XCTAssertEqual(value("redirect_uri"), microsoft.redirectURI)
            XCTAssertEqual(value("code_challenge_method"), "S256")
            XCTAssertEqual(value("scope"), MicrosoftMailOAuthProvider.consentScope)
            XCTAssertNil(value("client_secret"))
            let state = try XCTUnwrap(value("state"))
            return URL(string: "\(microsoft.redirectURI)?state=\(state)&code=opaque-code")!
        }
        let result = try await session.authorize(client: microsoft, loginHint: "ada@outlook.com")
        XCTAssertEqual(result.code, "opaque-code")
        XCTAssertEqual(result.redirectURI, microsoft.redirectURI)
        XCTAssertFalse(String(reflecting: result).contains("opaque-code"))
    }

    func testMicrosoftCallbackMustMatchTheMsauthRedirect() throws {
        let redirect = "msauth.com.marynavdovenko.plainpost.ios://auth"
        // Microsoft's personal-account sign-in matches `://auth/` to the registration too.
        for accepted in ["\(redirect)?state=s&code=c", "\(redirect)/?state=s&code=c"] {
            XCTAssertEqual(try IOSMailOAuthSession.validateMicrosoft(
                callback: URL(string: accepted)!, redirectURI: redirect, expectedState: "s"), "c", accepted)
        }
        for wrong in [
            "msauth.com.marynavdovenko.plainpost.ios://auth/x?state=s&code=c",
            "msauth.com.marynavdovenko.plainpost.ios://other?state=s&code=c",
            "msauth.com.marynavdovenko.plainpost.ios:/oauth/microsoft?state=s&code=c",
            "msauth.other://auth?state=s&code=c",
        ] {
            XCTAssertThrowsError(try IOSMailOAuthSession.validateMicrosoft(
                callback: URL(string: wrong)!, redirectURI: redirect, expectedState: "s"), wrong) {
                    XCTAssertEqual($0 as? IOSMailOAuthSession.Failure, .invalidCallback, wrong)
                }
        }
        XCTAssertThrowsError(try IOSMailOAuthSession.validateMicrosoft(
            callback: URL(string: "\(redirect)?state=s&error=unauthorized_client&error_description=AADSTS700016%3A%20not%20found")!,
            redirectURI: redirect, expectedState: "s")) {
                XCTAssertEqual($0 as? MicrosoftAuthorizationRefused,
                               MicrosoftAuthorizationRefused(error: "unauthorized_client", description: "AADSTS700016"))
            }
    }

    /// The real session hands a Microsoft error back as a refusal the setup screen can name.
    func testMicrosoftSignInReturnsMicrosoftsRefusal() async throws {
        let microsoft = try XCTUnwrap(MicrosoftOAuthPublicClient(
            clientID: "00000000-0000-0000-0000-000000000000", redirectURI: "msauth.plainpost-test://auth",
            registeredSchemes: ["msauth.plainpost-test"], supportsPersonalAccounts: true))
        let session = IOSMailOAuthSession { url, _ in
            let query = try XCTUnwrap(URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems)
            let state = try XCTUnwrap(query.first { $0.name == "state" }?.value)
            return URL(string: "\(microsoft.redirectURI)/?state=\(state)&error=invalid_scope&error_description=AADSTS70011%20bad%20scope")!
        }
        do {
            _ = try await session.authorize(client: microsoft, loginHint: "ada@outlook.com")
            XCTFail("a refusal returned a code")
        } catch {
            XCTAssertEqual((error as? MicrosoftAuthorizationRefused)?.code, "AADSTS70011")
        }
    }

    /// The Node's sign-in asks for the Node's scopes, and a refusal naming the organization's
    /// approval says so; an ordinary denial stays one.
    func testMicrosoftSignInForTheNodeReadsABlockedConsent() async throws {
        let microsoft = try XCTUnwrap(MicrosoftOAuthPublicClient(
            clientID: "00000000-0000-0000-0000-000000000000", redirectURI: "msauth.plainpost-test://auth",
            registeredSchemes: ["msauth.plainpost-test"], supportsPersonalAccounts: true))
        let session = IOSMailOAuthSession { url, _ in
            let query = try XCTUnwrap(URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems)
            XCTAssertEqual(query.first { $0.name == "scope" }?.value, "scope-a scope-b")
            let state = try XCTUnwrap(query.first { $0.name == "state" }?.value)
            return URL(string: "\(microsoft.redirectURI)?state=\(state)&error=access_denied&error_description=AADSTS90094%20admin%20approval")!
        }
        do {
            _ = try await session.authorize(client: microsoft, loginHint: "ada@contoso.example", scope: "scope-a scope-b")
            XCTFail("a blocked consent returned a code")
        } catch {
            XCTAssertEqual(error as? MicrosoftConsentBlocked, MicrosoftConsentBlocked(tenant: nil))
        }
        let denied = IOSMailOAuthSession { url, _ in
            let query = try XCTUnwrap(URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems)
            let state = try XCTUnwrap(query.first { $0.name == "state" }?.value)
            return URL(string: "\(microsoft.redirectURI)?state=\(state)&error=access_denied")!
        }
        do {
            _ = try await denied.authorize(client: microsoft, loginHint: "ada@contoso.example")
            XCTFail("a denial returned a code")
        } catch {
            XCTAssertEqual(error as? IOSMailOAuthSession.Failure, .denied)
        }
    }
}
#endif
