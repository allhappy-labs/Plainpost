import Foundation
@testable import PlainpostCoreBridge
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostProtocolTypes
import XCTest

/// The account bootstrap manifest through the C archive, on macOS and the iOS simulator (#87, design §6): a writer
/// opened with `centralOrigin` answers `BootstrapManifestStatus`, a reader of its directory too, and the apps' store
/// authenticates the response under the pinned roots. The origin is a closed local port, so the writer's first fetch
/// fails at once and nothing leaves the machine.
final class BootstrapManifestBridgeTests: XCTestCase {
    private var directory: URL!

    override func setUpWithError() throws {
        directory = FileManager.default.temporaryDirectory.appendingPathComponent("bootstrap-manifest-\(UUID().uuidString)", isDirectory: true)
    }

    override func tearDown() {
        try? FileManager.default.removeItem(at: directory)
    }

    func testAWriterWithACentralOriginAnswersTheStatusAndTheStoreReadsIt() throws {
        let writer = try PlainpostCore(configuration: .init(dataDirectory: directory, role: .writer, centralOrigin: "https://127.0.0.1:1"))
        defer { writer.close() }
        let status = try writer.bootstrapManifestStatus()
        XCTAssertEqual(status.source, .bundled)
        XCTAssertEqual(status.manifestVersion, "1")
        let expiresAt = Date(timeIntervalSince1970: TimeInterval(status.expiresAt))
        XCTAssertEqual(expiresAt, AccountWireCodec.parseTimestamp("2027-09-06T00:00:00Z"))
        let now = Date()
        XCTAssertEqual(status.valid, now < expiresAt)
        XCTAssertEqual(status.needsUpdate, now >= expiresAt.addingTimeInterval(-30 * 24 * 60 * 60))

        let response = try AccountWireCodec.decodeManifestResponse(Data(status.response.utf8))
        XCTAssertEqual(response.current.manifestVersion.wireValue, status.manifestVersion)
        let store = try BootstrapKeyManifestStore.fromCore(status: { status })
        XCTAssertEqual(store.source, .core)
        XCTAssertEqual(store.manifests.map(\.manifestVersion.value), [1])

        // The Mac app's reader core reads what the service's writer holds.
        let reader = try PlainpostCore(configuration: .init(dataDirectory: directory, role: .reader))
        defer { reader.close() }
        XCTAssertEqual(try reader.bootstrapManifestStatus().response, status.response)
    }

    /// Why the apps pass only `CentralServerConfigurationResolver.coreOrigin()`: another form fails the open.
    func testANonCanonicalOriginFailsTheOpenAndTheResolverNeverHandsOneOver() throws {
        XCTAssertThrowsError(try PlainpostCore(configuration: .init(dataDirectory: directory, role: .writer, centralOrigin: "https://Central.Example.com/"))) { error in
            XCTAssertEqual(error as? PlainpostCore.CoreError, .openFailed(-1))
        }
        XCTAssertNil(CentralServerConfigurationResolver.coreOrigin(bundledOrigin: "https://Central.Example.com/"))
        XCTAssertNil(CentralServerConfigurationResolver.coreOrigin(bundledOrigin: nil))
        XCTAssertEqual(CentralServerConfigurationResolver.coreOrigin(bundledOrigin: "https://api.plainpost.dev"), "https://api.plainpost.dev")
    }
}
