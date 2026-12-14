import CryptoKit
import XCTest
import PlainpostAccounts
@testable import PlainpostAccountRuntime

@MainActor
final class MicrosoftLoopbackAuthorizerTests: XCTestCase {
    private let clientID = "00000000-1111-4222-8333-444444444444"

    func testAuthorizationURLUsesLoopbackRedirectAndPKCE() async throws {
        let opened = OpenedMicrosoftURLs()
        let authorizer = MicrosoftLoopbackAuthorizer(client: try client(), timeout: 30) { opened.urls.append($0); return true }
        let authorizing = Task { try await authorizer.authorize(loginHint: "ada+mail@outlook.com") }
        let url = try await waitForOpenedURL { opened.urls.first }
        let items = try queryItems(url)
        XCTAssertEqual(url.host, "login.microsoftonline.com")
        XCTAssertEqual(items["client_id"], clientID)
        XCTAssertEqual(items["code_challenge_method"], "S256")
        XCTAssertEqual(items["response_type"], "code")
        XCTAssertEqual(items["login_hint"], "ada+mail@outlook.com")
        XCTAssertTrue(url.absoluteString.contains("login_hint=ada%2Bmail@outlook.com"), url.absoluteString)
        XCTAssertNil(items["client_secret"])
        let redirect = try XCTUnwrap(items["redirect_uri"])
        let port = try XCTUnwrap(URLComponents(string: redirect)?.port)
        XCTAssertEqual(redirect, "http://127.0.0.1:\(port)/oauth/mail/microsoft")
        XCTAssertTrue(authorizer.hasPendingAuthorization)

        _ = try await URLSession.shared.data(from: XCTUnwrap(URL(string: "\(redirect)?code=M.C123&state=\(items["state"] ?? "")")))
        let code = try await authorizing.value

        XCTAssertEqual(code.code, "M.C123")
        XCTAssertEqual(code.redirectURI, redirect)
        let challenge = Data(SHA256.hash(data: Data(code.verifier.utf8))).base64EncodedString()
            .replacingOccurrences(of: "+", with: "-").replacingOccurrences(of: "/", with: "_").replacingOccurrences(of: "=", with: "")
        XCTAssertEqual(items["code_challenge"], challenge)
        XCTAssertGreaterThanOrEqual(code.verifier.count, 43)
        XCTAssertFalse(String(describing: code).contains("M.C123"))
        XCTAssertFalse(authorizer.hasPendingAuthorization)
    }

    func testRejectsWrongState() async throws {
        let opened = OpenedMicrosoftURLs()
        let authorizer = MicrosoftLoopbackAuthorizer(client: try client(), timeout: 30) { opened.urls.append($0); return true }
        let authorizing = Task { try await authorizer.authorize(loginHint: "ada@outlook.com") }
        let items = try queryItems(try await waitForOpenedURL { opened.urls.first })
        let redirect = try XCTUnwrap(items["redirect_uri"])
        _ = try await URLSession.shared.data(from: XCTUnwrap(URL(string: "\(redirect)?code=stolen&state=stale-state")))
        do { _ = try await authorizing.value; XCTFail("a stale state was accepted") } catch {
            XCTAssertEqual(error as? MicrosoftLoopbackAuthorizer.Error, .invalidCallback)
        }
    }

    func testARefusalNamingTheOrganizationsApprovalIsConsentBlocked() async throws {
        let opened = OpenedMicrosoftURLs()
        let authorizer = MicrosoftLoopbackAuthorizer(client: try client(), timeout: 30) { opened.urls.append($0); return true }
        let authorizing = Task { try await authorizer.authorize(loginHint: "ada@contoso.example", scope: "node-scope") }
        let items = try queryItems(try await waitForOpenedURL { opened.urls.first })
        XCTAssertEqual(items["scope"], "node-scope")
        let redirect = try XCTUnwrap(items["redirect_uri"])
        let uri = "https%3A%2F%2Flogin.example%2Ferror%3Ftid%3D11111111-2222-3333-4444-555555555555"
        _ = try await URLSession.shared.data(from: XCTUnwrap(URL(string: "\(redirect)?error=consent_required&error_description=AADSTS65001&error_uri=\(uri)&state=\(items["state"] ?? "")")))
        do { _ = try await authorizing.value; XCTFail("a blocked consent returned a code") } catch {
            XCTAssertEqual(error as? MicrosoftConsentBlocked, MicrosoftConsentBlocked(tenant: "11111111-2222-3333-4444-555555555555"))
        }
    }

    /// Any other error Microsoft returns keeps its OAuth error and AADSTS code, instead of
    /// reading as a cancel.
    func testAMicrosoftErrorIsARefusalWithItsCode() async throws {
        let opened = OpenedMicrosoftURLs()
        let authorizer = MicrosoftLoopbackAuthorizer(client: try client(), timeout: 30) { opened.urls.append($0); return true }
        let authorizing = Task { try await authorizer.authorize(loginHint: "ada@outlook.com") }
        let items = try queryItems(try await waitForOpenedURL { opened.urls.first })
        let redirect = try XCTUnwrap(items["redirect_uri"])
        let description = "AADSTS50011%3A%20The%20redirect%20URI%20does%20not%20match.%20Trace%20ID%3A%20abc"
        _ = try await URLSession.shared.data(from: XCTUnwrap(URL(string: "\(redirect)?error=invalid_request&error_description=\(description)&state=\(items["state"] ?? "")")))
        do { _ = try await authorizing.value; XCTFail("a refusal returned a code") } catch {
            XCTAssertEqual(error as? MicrosoftAuthorizationRefused,
                           MicrosoftAuthorizationRefused(error: "invalid_request", description: "AADSTS50011: x"))
        }
    }

    func testDeniedMapsToDenied() async throws {
        let opened = OpenedMicrosoftURLs()
        let authorizer = MicrosoftLoopbackAuthorizer(client: try client(), timeout: 30) { opened.urls.append($0); return true }
        let authorizing = Task { try await authorizer.authorize(loginHint: "ada@outlook.com") }
        let items = try queryItems(try await waitForOpenedURL { opened.urls.first })
        let redirect = try XCTUnwrap(items["redirect_uri"])
        _ = try await URLSession.shared.data(from: XCTUnwrap(URL(string: "\(redirect)?error=access_denied&state=\(items["state"] ?? "")")))
        do { _ = try await authorizing.value; XCTFail("a denial returned a code") } catch {
            XCTAssertEqual(error as? MicrosoftLoopbackAuthorizer.Error, .denied)
        }
    }

    func testSecondAuthorizeWhileActiveIsBusy() async throws {
        let opened = OpenedMicrosoftURLs()
        let authorizer = MicrosoftLoopbackAuthorizer(client: try client(), timeout: 30) { opened.urls.append($0); return true }
        let first = Task { try await authorizer.authorize(loginHint: "ada@outlook.com") }
        let items = try queryItems(try await waitForOpenedURL { opened.urls.first })

        do { _ = try await authorizer.authorize(loginHint: "eve@outlook.com"); XCTFail("a second sign-in started") } catch {
            XCTAssertEqual(error as? MicrosoftLoopbackAuthorizer.Error, .busy)
        }
        XCTAssertEqual(opened.urls.count, 1)
        XCTAssertTrue(authorizer.hasPendingAuthorization)

        let redirect = try XCTUnwrap(items["redirect_uri"])
        _ = try await URLSession.shared.data(from: XCTUnwrap(URL(string: "\(redirect)?code=first&state=\(items["state"] ?? "")")))
        let code = try await first.value
        XCTAssertEqual(code.code, "first")
    }

    func testTimeoutCancels() async throws {
        let timed = MicrosoftLoopbackAuthorizer(client: try client(), timeout: 0.3) { _ in true }
        do { _ = try await timed.authorize(loginHint: "ada@outlook.com"); XCTFail("timeout returned") } catch {
            XCTAssertEqual(error as? MicrosoftLoopbackAuthorizer.Error, .timedOut)
        }
        XCTAssertFalse(timed.hasPendingAuthorization)

        let opened = OpenedMicrosoftURLs()
        let cancelled = MicrosoftLoopbackAuthorizer(client: try client(), timeout: 30) { opened.urls.append($0); return true }
        let cancelling = Task { try await cancelled.authorize(loginHint: "ada@outlook.com") }
        _ = try await waitForOpenedURL { opened.urls.first }
        cancelled.cancel()
        do { _ = try await cancelling.value; XCTFail("cancel returned") } catch {
            XCTAssertEqual(error as? MicrosoftLoopbackAuthorizer.Error, .cancelled)
        }

        let unopenable = MicrosoftLoopbackAuthorizer(client: try client(), timeout: 30) { _ in false }
        do { _ = try await unopenable.authorize(loginHint: "ada@outlook.com"); XCTFail("unopenable browser started") } catch {
            XCTAssertEqual(error as? MicrosoftLoopbackAuthorizer.Error, .cannotStart)
        }
        let invalid = MicrosoftLoopbackAuthorizer(client: try client(), timeout: 30) { _ in XCTFail("opened a browser"); return true }
        do { _ = try await invalid.authorize(loginHint: "a b"); XCTFail("invalid hint started") } catch {
            XCTAssertEqual(error as? MicrosoftLoopbackAuthorizer.Error, .invalidConfiguration)
        }
    }

    private func client() throws -> MicrosoftOAuthPublicClient {
        try XCTUnwrap(MicrosoftOAuthPublicClient(
            clientID: clientID, loopbackPath: CalendarLoopbackReceiver.microsoftMailCallbackPath,
            supportsPersonalAccounts: true))
    }

    private func queryItems(_ url: URL) throws -> [String: String] {
        Dictionary(uniqueKeysWithValues: try XCTUnwrap(URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems)
            .map { ($0.name, $0.value ?? "") })
    }

    private func waitForOpenedURL(_ read: @MainActor () -> URL?) async throws -> URL {
        for _ in 0..<300 {
            if let url = read() { return url }
            try await Task.sleep(nanoseconds: 10_000_000)
        }
        XCTFail("browser was never opened")
        throw URLError(.timedOut)
    }
}

@MainActor private final class OpenedMicrosoftURLs {
    var urls: [URL] = []
}
