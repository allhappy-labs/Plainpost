import Foundation
import XCTest
import PlainpostAccounts
import PlainpostCore
import PlainpostDB
import PlainpostSecrets
import PlainpostServiceIPC
import PlainpostTestSupport
@testable import PlainpostService

final class PlainpostServiceMicrosoftAccountTests: XCTestCase {
    private let clientID = "00000000-1111-4222-8333-444444444444"
    private let redirect = "http://127.0.0.1:53123/oauth/mail/microsoft"
    private let verifier = String(repeating: "v", count: 43)

    func testServiceResolvesClientFromContainingApp() async throws {
        let fixture = try await MicrosoftServiceFixture()
        defer { fixture.cleanup() }
        let helper = try fixture.helperInsideApp(values: [
            MicrosoftOAuthPublicClient.macClientIDInfoKey: clientID,
            MicrosoftOAuthPublicClient.macPersonalAudienceInfoKey: "YES",
        ])

        let packaged = PlainpostServiceComposition.makeMailCredentials(
            store: fixture.store, vault: fixture.assembly.vault, bundle: helper)
        XCTAssertNotNil(packaged.microsoftOAuth)

        let unpackaged = PlainpostServiceComposition.makeMailCredentials(
            store: fixture.store, vault: fixture.assembly.vault, bundle: try fixture.helperInsideApp(values: [:]))
        XCTAssertNil(unpackaged.microsoftOAuth)
    }

    func testMicrosoftAccountAddRunsSetupServiceWithCode() async throws {
        let fixture = try await MicrosoftServiceFixture()
        defer { fixture.cleanup() }
        // Graph answers for someone else, so the add stops after the exchange
        // and identity check, before any mail connection.
        let http = ServiceMicrosoftHTTP(email: "eve@outlook.com")
        let credentials = PlainpostServiceComposition.makeMailCredentials(
            store: fixture.store, vault: fixture.assembly.vault,
            bundle: try fixture.helperInsideApp(values: [
                MicrosoftOAuthPublicClient.macClientIDInfoKey: clientID,
                MicrosoftOAuthPublicClient.macPersonalAudienceInfoKey: "YES",
            ]),
            transport: ScriptedProviderTransport(microsoft: http))
        let operations = fixture.operations(credentials: credentials)
        await operations.reopenRuntimeConstruction()

        do {
            _ = try await operations.perform(.microsoftAccountAdd(PlainpostMicrosoftAccountSetupPayload(
                displayName: "Ada", email: "ada@outlook.com", code: "M.C-code", verifier: verifier,
                redirectURI: redirect)))
            XCTFail("a different Microsoft identity was accepted")
        } catch PlainpostServiceClientError.microsoftSetupFailed(.identityMismatch) {
            // The reason crosses XPC, so the Mac shows the iPhone's words.
        }

        let forms = await http.forms
        let exchange = try XCTUnwrap(forms.first)
        XCTAssertEqual(exchange["grant_type"], "authorization_code")
        XCTAssertEqual(exchange["code"], "M.C-code")
        XCTAssertEqual(exchange["code_verifier"], verifier)
        XCTAssertEqual(exchange["redirect_uri"], redirect)
        XCTAssertTrue(fixture.store.accounts.isEmpty)
        let accountID = MailProviderProfile.microsoft.makeOAuthAccount(
            displayName: "Ada", email: EmailAddress("ada@outlook.com")).id
        let stored = try await fixture.assembly.vault.load(MailCredentialKeys.microsoftRefreshToken(accountID))
        XCTAssertNil(stored)
    }

    func testWithoutClientAddFailsNotConfigured() async throws {
        let fixture = try await MicrosoftServiceFixture()
        defer { fixture.cleanup() }
        let credentials = PlainpostServiceComposition.makeMailCredentials(
            store: fixture.store, vault: fixture.assembly.vault, bundle: try fixture.helperInsideApp(values: [:]),
            transport: ScriptedProviderTransport(microsoft: RefusingMicrosoftHTTP()))
        let operations = fixture.operations(credentials: credentials)
        await operations.reopenRuntimeConstruction()

        do {
            _ = try await operations.perform(.microsoftAccountAdd(PlainpostMicrosoftAccountSetupPayload(
                displayName: "Ada", email: "ada@outlook.com", code: "M.C-code", verifier: verifier,
                redirectURI: redirect)))
            XCTFail("Microsoft setup ran without a packaged client")
        } catch PlainpostServiceClientError.microsoftSetupFailed(.notConfigured) {}
        do {
            _ = try await operations.perform(.replaceMicrosoftAccountCredential(PlainpostMicrosoftCredentialReplacementPayload(
                accountID: "acc_ada_outlook_com", email: "ada@outlook.com", code: "M.C-code", verifier: verifier,
                redirectURI: redirect)))
            XCTFail("Microsoft reauthorization ran without a packaged client")
        } catch PlainpostServiceClientError.microsoftSetupFailed(.notConfigured) {}
        XCTAssertTrue(fixture.store.accounts.isEmpty)
    }
}

private final class MicrosoftServiceFixture: @unchecked Sendable {
    let applicationSupportURL: URL
    let store: SQLiteMailStore
    let assembly: SQLiteCredentialVaultAssembly

    init() async throws {
        applicationSupportURL = FileManager.default.temporaryDirectory
            .appendingPathComponent("plainpost-service-microsoft-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: applicationSupportURL, withIntermediateDirectories: true)
        store = try SQLiteMailStore(path: applicationSupportURL.appendingPathComponent("plainpost.sqlite").path)
        try store.migrate()
        assembly = SQLiteCredentialVaultAssembly(store: store, provider: MicrosoftFixedVaultKeyProvider())
        try await assembly.unlockForeground(prompt: "Test-only in-memory vault unlock")
    }

    func cleanup() { try? FileManager.default.removeItem(at: applicationSupportURL) }

    func operations(
        credentials: (googleOAuthTokens: GoogleOAuthTokenClient?, microsoftOAuth: MicrosoftMailOAuthProvider?)
    ) -> PlainpostServiceOperations {
        PlainpostServiceOperations(
            applicationSupportURL: applicationSupportURL, store: store, assembly: assembly,
            mailMonitorFactory: { _ in MicrosoftNoopMailMonitor() },
            googleOAuthTokens: credentials.googleOAuthTokens,
            microsoftOAuth: credentials.microsoftOAuth, nodeMailWriter: store)
    }

    /// `Plainpost.app/Contents/Library/Helpers/PlainpostService.app`, with
    /// `values` in the containing app's Info.plist only.
    func helperInsideApp(values: [String: String]) throws -> Bundle {
        let app = applicationSupportURL.appendingPathComponent("Fixture-\(UUID().uuidString)/Plainpost.app")
        let helper = app.appendingPathComponent("Contents/Library/Helpers/PlainpostService.app")
        try writeInfo(at: app, values: values)
        try writeInfo(at: helper, values: [:])
        return try XCTUnwrap(Bundle(url: helper))
    }

    private func writeInfo(at bundleURL: URL, values: [String: String]) throws {
        let contents = bundleURL.appendingPathComponent("Contents")
        try FileManager.default.createDirectory(at: contents, withIntermediateDirectories: true)
        var info = ["CFBundleIdentifier": "com.olhapi.fixture.\(UUID().uuidString)", "CFBundlePackageType": "APPL"]
        info.merge(values) { _, new in new }
        try PropertyListSerialization.data(fromPropertyList: info, format: .xml, options: 0)
            .write(to: contents.appendingPathComponent("Info.plist"))
    }
}

private actor MicrosoftFixedVaultKeyProvider: VaultKeyProvider {
    private let key = Data(repeating: 0x4D, count: 32)
    func createIfMissing() async throws {}
    func load(interactive: Bool, prompt: String?) async throws -> Data? { key }
    func countMatchingItems() async throws -> Int { 1 }
}

private actor MicrosoftNoopMailMonitor: ServiceMailMonitoring {
    func start() {}
    func stop() {}
}

private struct RefusingMicrosoftHTTP: ProviderHTTPScript {
    func send(_ request: URLRequest) async throws -> (Data, HTTPURLResponse) {
        XCTFail("unexpected Microsoft request")
        throw URLError(.cannotConnectToHost)
    }
}

/// Answers Microsoft's token endpoint for both resources and Graph's profile
/// with `email`, recording each token form.
private actor ServiceMicrosoftHTTP: ProviderHTTPScript {
    private let email: String
    private(set) var forms: [[String: String]] = []

    init(email: String) { self.email = email }

    func send(_ request: URLRequest) async throws -> (Data, HTTPURLResponse) {
        let body: String
        if request.url?.host == "graph.microsoft.com" {
            body = #"{"mail":"\#(email)"}"#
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
