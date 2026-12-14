import Foundation
import XCTest
@testable import PlainpostAccounts
import PlainpostTestSupport

final class MicrosoftOAuthPublicClientTests: XCTestCase {
    private let clientID = "00000000-1111-4222-8333-444444444444"

    func testResolveMacReadsAppAndContainingApp() throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent("plainpost-ms-bundle-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: root) }
        let app = root.appendingPathComponent("Plainpost.app")
        let helper = app.appendingPathComponent("Contents/Library/Helpers/PlainpostService.app")
        try writeInfo(at: app, values: [
            MicrosoftOAuthPublicClient.macClientIDInfoKey: clientID,
            MicrosoftOAuthPublicClient.macPersonalAudienceInfoKey: "YES",
        ])
        try writeInfo(at: helper, values: [:])
        let loose = root.appendingPathComponent("Elsewhere/Library/Helpers/PlainpostService.app")
        try writeInfo(at: loose, values: [:])

        let expected = try XCTUnwrap(MicrosoftOAuthPublicClient(
            clientID: clientID, loopbackPath: "/oauth/mail/microsoft", supportsPersonalAccounts: true))
        XCTAssertEqual(MicrosoftOAuthPublicClient.resolveMac(from: try XCTUnwrap(Bundle(url: app))), expected)
        XCTAssertEqual(MicrosoftOAuthPublicClient.resolveMac(from: try XCTUnwrap(Bundle(url: helper))), expected)
        XCTAssertNil(MicrosoftOAuthPublicClient.resolveMac(from: try XCTUnwrap(Bundle(url: loose))))
        XCTAssertEqual(expected.redirect, .loopback(path: "/oauth/mail/microsoft"))
    }

    func testUnexpandedOrEmptyClientIDIsNil() throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent("plainpost-ms-bundle-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: root) }
        let cases: [[String: String]] = [
            [:],
            [MicrosoftOAuthPublicClient.macClientIDInfoKey: "", MicrosoftOAuthPublicClient.macPersonalAudienceInfoKey: "YES"],
            [MicrosoftOAuthPublicClient.macClientIDInfoKey: "$(PLAINPOST_MICROSOFT_OAUTH_CLIENT_ID)",
             MicrosoftOAuthPublicClient.macPersonalAudienceInfoKey: "YES"],
            [MicrosoftOAuthPublicClient.macClientIDInfoKey: "not-a-uuid", MicrosoftOAuthPublicClient.macPersonalAudienceInfoKey: "YES"],
            [MicrosoftOAuthPublicClient.macClientIDInfoKey: clientID],
            [MicrosoftOAuthPublicClient.macClientIDInfoKey: clientID, MicrosoftOAuthPublicClient.macPersonalAudienceInfoKey: "NO"],
        ]
        for (index, values) in cases.enumerated() {
            let app = root.appendingPathComponent("Case\(index)/Plainpost.app")
            try writeInfo(at: app, values: values)
            XCTAssertNil(MicrosoftOAuthPublicClient.resolveMac(from: try XCTUnwrap(Bundle(url: app))), "case \(index)")
        }
        XCTAssertNil(MicrosoftOAuthPublicClient(clientID: clientID, loopbackPath: "/oauth/microsoft", supportsPersonalAccounts: true))
        XCTAssertNil(MicrosoftOAuthPublicClient(clientID: clientID, loopbackPath: "/oauth/mail/microsoft", supportsPersonalAccounts: false))
    }

    func testLoopbackCodeRedirectAcceptedForAnyPort() async throws {
        let client = try XCTUnwrap(MicrosoftOAuthPublicClient(
            clientID: clientID, loopbackPath: "/oauth/mail/microsoft", supportsPersonalAccounts: true))
        for port in [1024, 53123, 65535] {
            XCTAssertTrue(client.accepts(redirectURI: "http://127.0.0.1:\(port)/oauth/mail/microsoft"), "\(port)")
        }
        for refused in [
            "http://127.0.0.1/oauth/mail/microsoft", "https://127.0.0.1:53123/oauth/mail/microsoft",
            "http://localhost:53123/oauth/mail/microsoft", "http://127.0.0.1:53123/oauth/mail/google",
            "http://127.0.0.1:53123/oauth/mail/microsoft?x=1", "http://127.0.0.1:80/oauth/mail/microsoft",
            "http://user@127.0.0.1:53123/oauth/mail/microsoft", "msauth.com.plainpost.mail://auth",
        ] {
            XCTAssertFalse(client.accepts(redirectURI: refused), refused)
        }

        let redirect = "http://127.0.0.1:53123/oauth/mail/microsoft"
        let provider = MicrosoftMailOAuthProvider(client: client, transport: ScriptedProviderTransport(RecordingMicrosoftHTTP()))
        let url = try provider.authorizationURL(
            state: "state", codeChallenge: String(repeating: "C", count: 43), loginHint: "ada@outlook.com",
            redirectURI: redirect)
        let fields = Dictionary(uniqueKeysWithValues: try XCTUnwrap(URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems)
            .map { ($0.name, $0.value ?? "") })
        XCTAssertEqual(fields["redirect_uri"], redirect)
        XCTAssertThrowsError(try provider.authorizationURL(
            state: "state", codeChallenge: String(repeating: "C", count: 43), loginHint: "ada@outlook.com",
            redirectURI: "http://127.0.0.1:53123/elsewhere"))

        let http = RecordingMicrosoftHTTP()
        let exchanging = MicrosoftMailOAuthProvider(client: client, transport: ScriptedProviderTransport(http))
        _ = try await exchanging.exchangeAndVerify(
            MicrosoftAuthorizationCode(code: "auth-code", verifier: String(repeating: "v", count: 43), redirectURI: redirect),
            expectedEmail: "ada@outlook.com")
        let forms = await http.forms
        XCTAssertEqual(forms.first?["redirect_uri"], redirect)
        XCTAssertEqual(forms.first?["code"], "auth-code")
        XCTAssertNil(forms.first?["client_secret"])

        do {
            _ = try await exchanging.exchangeAndVerify(
                MicrosoftAuthorizationCode(code: "auth-code", verifier: String(repeating: "v", count: 43),
                                           redirectURI: "http://127.0.0.1:53123/oauth/mail/google"),
                expectedEmail: "ada@outlook.com")
            XCTFail("a foreign redirect was exchanged")
        } catch MicrosoftOAuthError.invalidResponse {}
    }

    func testCustomSchemeIsMicrosoftsIOSForm() async throws {
        let redirect = "msauth.com.marynavdovenko.plainpost.ios://auth"
        let scheme = "msauth.com.marynavdovenko.plainpost.ios"
        let client = try XCTUnwrap(MicrosoftOAuthPublicClient(
            clientID: clientID, redirectURI: redirect, registeredSchemes: [scheme],
            supportsPersonalAccounts: true))
        XCTAssertEqual(client.redirect, .customScheme(redirectURI: redirect))
        XCTAssertEqual(client.redirectURI, redirect)
        XCTAssertEqual(client.callbackScheme, scheme)
        XCTAssertTrue(client.accepts(redirectURI: redirect))
        XCTAssertFalse(client.accepts(redirectURI: "http://127.0.0.1:53123/oauth/mail/microsoft"))
        let provider = MicrosoftMailOAuthProvider(client: client, transport: ScriptedProviderTransport(RecordingMicrosoftHTTP()))
        let url = try provider.authorizationURL(
            state: "state", codeChallenge: String(repeating: "C", count: 43), loginHint: "ada@outlook.com")
        let fields = Dictionary(uniqueKeysWithValues: try XCTUnwrap(URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems)
            .map { ($0.name, $0.value ?? "") })
        XCTAssertEqual(fields["redirect_uri"], redirect)
    }

    func testCustomSchemeRefusesOtherForms() {
        let scheme = "msauth.com.marynavdovenko.plainpost.ios"
        for refused in [
            "\(scheme):/oauth/microsoft",           // the old single-slash form
            "com.plainpost.mail:/oauth/microsoft",
            "com.plainpost.mail://auth",            // not msauth.
            "msauth.Com.Marynavdovenko.Plainpost.iOS://auth",  // not lowercase
            "\(scheme)://auth/",
            "\(scheme)://auth/callback",
            "\(scheme)://other",
            "\(scheme)://auth?x=1",
            "\(scheme)://auth#x",
            "\(scheme)://user@auth",
            "\(scheme)://auth:443",
            "msauth.://auth",
            "msauth.1app://auth",
        ] {
            let registered = URLComponents(string: refused)?.scheme.map { [$0] } ?? [scheme]
            XCTAssertNil(MicrosoftOAuthPublicClient(
                clientID: clientID, redirectURI: refused, registeredSchemes: registered + [scheme],
                supportsPersonalAccounts: true), refused)
        }
        // The scheme must be registered, the ID a UUID, the audience personal.
        XCTAssertNil(MicrosoftOAuthPublicClient(
            clientID: clientID, redirectURI: "\(scheme)://auth", registeredSchemes: ["msauth.other"],
            supportsPersonalAccounts: true))
        for unset in ["", "$(PLAINPOST_MICROSOFT_IOS_OAUTH_CLIENT_ID)"] {
            XCTAssertNil(MicrosoftOAuthPublicClient(
                clientID: unset, redirectURI: "\(scheme)://auth", registeredSchemes: [scheme],
                supportsPersonalAccounts: true), unset)
        }
        XCTAssertNil(MicrosoftOAuthPublicClient(
            clientID: clientID, redirectURI: "\(scheme)://auth", registeredSchemes: [scheme],
            supportsPersonalAccounts: false))
    }

    func testIOSResolveWithEmptyOrUnexpandedClientIDIsNil() throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent("plainpost-ms-ios-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: root) }
        let scheme = "msauth.com.marynavdovenko.plainpost.ios"
        for (index, id) in ["", "$(PLAINPOST_MICROSOFT_IOS_OAUTH_CLIENT_ID)", clientID].enumerated() {
            let app = root.appendingPathComponent("Case\(index)/Plainpost.app")
            let contents = app.appendingPathComponent("Contents")
            try FileManager.default.createDirectory(at: contents, withIntermediateDirectories: true)
            let info: [String: Any] = [
                "CFBundleIdentifier": "com.olhapi.fixture.\(UUID().uuidString)", "CFBundlePackageType": "APPL",
                MicrosoftOAuthPublicClient.clientIDInfoKey: id,
                MicrosoftOAuthPublicClient.redirectURIInfoKey: "\(scheme)://auth",
                MicrosoftOAuthPublicClient.personalAudienceInfoKey: "YES",
                "CFBundleURLTypes": [["CFBundleURLSchemes": [scheme]]],
            ]
            try PropertyListSerialization.data(fromPropertyList: info, format: .xml, options: 0)
                .write(to: contents.appendingPathComponent("Info.plist"))
            let resolved = MicrosoftOAuthPublicClient.resolve(from: try XCTUnwrap(Bundle(url: app)))
            if id == clientID {
                XCTAssertEqual(resolved?.redirectURI, "\(scheme)://auth")
            } else {
                XCTAssertNil(resolved, id)
            }
        }
    }

    private func writeInfo(at bundleURL: URL, values: [String: String]) throws {
        let contents = bundleURL.appendingPathComponent("Contents")
        try FileManager.default.createDirectory(at: contents, withIntermediateDirectories: true)
        var info: [String: String] = ["CFBundleIdentifier": "com.olhapi.fixture.\(UUID().uuidString)", "CFBundlePackageType": "APPL"]
        info.merge(values) { _, new in new }
        let data = try PropertyListSerialization.data(fromPropertyList: info, format: .xml, options: 0)
        try data.write(to: contents.appendingPathComponent("Info.plist"))
    }
}

/// Answers the exchange, the Graph refresh and the Graph profile; records
/// each token request's form.
private actor RecordingMicrosoftHTTP: ProviderHTTPScript {
    private(set) var forms: [[String: String]] = []

    func send(_ request: URLRequest) async throws -> (Data, HTTPURLResponse) {
        let body: String
        if request.url?.host == "graph.microsoft.com" {
            body = #"{"mail":"ada@outlook.com"}"#
        } else {
            var components = URLComponents()
            components.percentEncodedQuery = request.httpBody.map { String(decoding: $0, as: UTF8.self) }
            let form = Dictionary((components.queryItems ?? []).map { ($0.name, $0.value ?? "") }, uniquingKeysWith: { a, _ in a })
            forms.append(form)
            if form["scope"] == MicrosoftMailOAuthProvider.exchangeScope {
                body = #"{"access_token":"exchange-access","refresh_token":"exchange-refresh","expires_in":3600,"token_type":"Bearer"}"#
            } else {
                body = #"{"access_token":"graph-access","refresh_token":"graph-refresh","expires_in":3600,"token_type":"Bearer"}"#
            }
        }
        return (Data(body.utf8), HTTPURLResponse(url: request.url!, statusCode: 200, httpVersion: nil, headerFields: nil)!)
    }
}
