import Foundation
import PlainpostTestSupport
import XCTest
@testable import PlainpostNodeTransport

/// The apps' Node-side readers of the shared OAuth vectors (Protocol/oauth-v1): the redirect URIs the apps
/// accept before they send a code for the Node to redeem, and the Microsoft consent they accept from a
/// Node's capabilities. The Go twin is `Services/PlainpostGo/core/provider/oauth_vector_test.go`;
/// the apps' own token clients are read by `Tests/PlainpostAccountsTests/OAuthVectorTests.swift`.
final class OAuthNodeVectorTests: XCTestCase {
    private struct RedirectInput: Decodable {
        let check: String
        let uri: String?
    }

    private struct RedirectExpect: Decodable {
        let accepted: Bool
    }

    func testVectorOAuthRedirectURIs() throws {
        var checked: [String: Int] = [:]
        let run = try ProtocolVectors.forEachCase(family: "oauth-v1", file: "redirect-uri-v1.json") { vector in
            let input = try vector.decodeInput(RedirectInput.self)
            let expect = try vector.decodeExpect(RedirectExpect.self)
            let accepted: Bool
            switch input.check {
            case "microsoft": accepted = NodeSyncMailModeValidation.microsoftRedirectURI(input.uri ?? "")
            case "google-loopback": accepted = NodeSyncMailModeValidation.loopbackRedirectURI(input.uri ?? "")
            default:
                // The apps' own iPhone clients, read by PlainpostAccountsTests.
                checked["elsewhere", default: 0] += 1
                return
            }
            checked[input.check, default: 0] += 1
            try vector.expectEqual(accepted, expect.accepted, "accepted")
        }
        XCTAssertEqual(run, ProtocolVectorRun(ran: 64, skipped: 0, pendingIDs: []))
        XCTAssertEqual(checked, ["microsoft": 37, "google-loopback": 18, "elsewhere": 9])
    }

    private struct ScopesInput: Decodable {
        let provider: String
        let request: String
    }

    private struct ScopesExpect: Decodable {
        let scopes: [String]
    }

    /// Only the Microsoft consent comes from a Node; every other request is the apps' own token client's.
    /// The rule, not a list of ids: a Google consent case is the apps' own (they build Google's consent
    /// page), so this reader never reads one; `OAuthVectorTests` does.
    func testVectorOAuthMicrosoftConsentFromTheNode() throws {
        var checked = 0
        let run = try ProtocolVectors.forEachCase(family: "oauth-v1", file: "scopes-v1.json") { vector in
            let input = try vector.decodeInput(ScopesInput.self)
            guard input.provider == "microsoft", input.request == "consent" else { return }
            checked += 1
            try vector.expectEqual(NodeSyncMicrosoftProviderCapabilities.consentScopes, try vector.decodeExpect(ScopesExpect.self).scopes, "scopes")
        }
        XCTAssertEqual(run, ProtocolVectorRun(ran: 9, skipped: 0, pendingIDs: []))
        XCTAssertEqual(checked, 1)
    }
}
