import Foundation
import XCTest
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime

final class CentralServerConfigurationTests: XCTestCase {
    private let origin = "https://central.example"

    func testOriginTextAcceptsOnlyHTTPSRootOrigins() throws {
        let cases: [(String, CentralServerConfiguration.ValidationError)] = [
            ("", .malformedConfiguration),
            (" https://central.example", .malformedConfiguration),
            ("central.example", .malformedConfiguration),
            ("http://central.example", .httpsRequired),
            ("https:///", .hostRequired),
            ("https://central.example/api", .rootOriginRequired),
            ("https://user@central.example", .forbiddenURLComponents),
            ("https://central.example?q=1", .forbiddenURLComponents),
            ("https://central.example#top", .forbiddenURLComponents),
        ]
        for (text, expected) in cases {
            XCTAssertThrowsError(try CentralServerConfiguration(originText: text), text) { error in
                XCTAssertEqual(error as? CentralServerConfiguration.ValidationError, expected)
            }
        }

        let value = try CentralServerConfiguration(originText: "https://central.example:8443")
        XCTAssertEqual(value.origin.absoluteString, "https://central.example:8443")
    }

    func testResolverUsesTheBuiltInOrigin() throws {
        XCTAssertEqual(CentralServerConfigurationResolver.resolve(bundledOrigin: origin), .configured(try CentralServerConfiguration(originText: origin)))
        XCTAssertEqual(CentralServerConfigurationResolver.resolve(bundledOrigin: "https://central.example:8443"), .configured(try CentralServerConfiguration(originText: "https://central.example:8443")))
    }

    func testResolverRequiresSetupWithoutAnOrigin() {
        XCTAssertEqual(CentralServerConfigurationResolver.resolve(bundledOrigin: nil), .setupRequired)
        // The test runner's main bundle carries no PlainpostCentralOrigin key.
        XCTAssertNil(CentralServerConfiguration.bundledOriginText)
        XCTAssertEqual(CentralServerConfigurationResolver.resolve(), .setupRequired)
    }

    /// The built-in origin must already be canonical, the form the Node reports in its link
    /// challenge; a value the apps would silently normalize is a build mistake.
    func testAnInvalidOrNonCanonicalOriginIsUnavailable() {
        for text in [
            "", "$(PLAINPOST_CENTRAL_ORIGIN)", "http://central.example", "https://central.example/api",
            "https://central.example/", "https://CENTRAL.example", "https://central.example:443",
            "https://central.example?q=1", "https://central.example#top", "https://user@central.example",
        ] {
            XCTAssertEqual(CentralServerConfigurationResolver.resolve(bundledOrigin: text), .unavailable(.invalidBundledConfiguration), text)
        }
    }

    /// A device whose Keychain still holds the selection an older build stored (another origin)
    /// resolves to the built-in origin, and launch removes the stale item.
    func testAStoredOldSelectionIsIgnoredAndRemoved() throws {
        let secrets = InMemoryAccountSecretStore()
        let group = "group.example"
        let key = AccountSecretKey(service: "com.marynavdovenko.Plainpost.Account", account: "central.server.selection.v1", accessGroup: group)
        try secrets.replace(Self.oldSelection, key: key, attributes: .deviceOnly)

        XCTAssertEqual(CentralServerConfigurationResolver.resolve(bundledOrigin: origin), .configured(try CentralServerConfiguration(originText: origin)))
        CentralServerConfigurationResolver.removeStoredSelection(secretStore: secrets, accessGroup: group)
        XCTAssertNil(try secrets.load(key))
        // Again: nothing left, nothing thrown.
        CentralServerConfigurationResolver.removeStoredSelection(secretStore: secrets, accessGroup: group)
    }

    static let oldSelection = Data(#"{"boundOrigin":"https://old-central.example","configuration":{"kind":"plainpost.central-server-config.v1","origin":"https://old-central.example"},"kind":"plainpost.central-server-selection.v1"}"#.utf8)

    func testConfigurationExposesNoAudience() throws {
        let configuration = try CentralServerConfiguration(originText: "https://central.example")
        let labels = Mirror(reflecting: configuration).children.compactMap(\.label)
        XCTAssertEqual(labels, ["origin"], "a Central origin must never be reusable as your own server audience")
    }
}

extension CentralServerConfigurationTests {
    /// The Mac's service helper reads the origin from its containing Plainpost.app (`PackagedAppInfo`), and the core
    /// gets only the canonical form (#87).
    func testTheOriginIsReadFromTheFirstInfoDictionaryThatHasItAndTheCoreGetsOnlyACanonicalOne() {
        let key = CentralServerConfiguration.originInfoKey
        XCTAssertNil(CentralServerConfiguration.originText(in: [[:], ["Other": "x"]]))
        XCTAssertEqual(CentralServerConfiguration.originText(in: [[:], [key: "https://api.plainpost.dev"]]), "https://api.plainpost.dev")
        XCTAssertEqual(CentralServerConfiguration.originText(in: [[key: 7]]), "")
        XCTAssertEqual(CentralServerConfigurationResolver.coreOrigin(bundledOrigin: "https://api.plainpost.dev"), "https://api.plainpost.dev")
        XCTAssertNil(CentralServerConfigurationResolver.coreOrigin(bundledOrigin: "https://api.plainpost.dev:443"))
        XCTAssertNil(CentralServerConfigurationResolver.coreOrigin(bundledOrigin: ""))
        XCTAssertNil(CentralServerConfigurationResolver.coreOrigin(bundledOrigin: nil))
    }
}
