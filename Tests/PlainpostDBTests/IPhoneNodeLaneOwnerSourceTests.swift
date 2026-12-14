import Foundation
import XCTest

/// One Node sequence owner in the iPhone's process (P6-h1; the phase 6 plan's risk "two sequence owners in one
/// process"): the core's lane owns the session from h1 on, so the iPhone's sources never build the old
/// `NodeSessionBroker` (whose lane would race the core's for the same Keychain record), never restore a
/// `NodeSessionTransport` outside join and recovery (which hold the custody lease), and the old device bridge is gone.
final class IPhoneNodeLaneOwnerSourceTests: XCTestCase {
    func testTheIPhoneBuildsNoBrokerAndNoSessionTransportOfItsOwn() throws {
        let root = CoreWriteBoundarySourceTests.repositoryRoot
        var offenders: [String] = []
        for directory in ["Apps/PlainpostiOS/Plainpost", "Sources/PlainpostIOSRuntime"] {
            guard let files = FileManager.default.enumerator(at: root.appendingPathComponent(directory), includingPropertiesForKeys: nil)
            else { return XCTFail("missing \(directory)") }
            for case let url as URL in files where url.pathExtension == "swift" {
                let lines = try String(contentsOf: url, encoding: .utf8).split(separator: "\n")
                    .filter { !$0.trimmingCharacters(in: .whitespaces).hasPrefix("//") }
                for line in lines where ["NodeSessionBroker(", "NodeSessionBroker.production(", "NodeSessionTransport(",
                                         "DeviceNodeMailBridge(", "IOSNodeMailStoreWriter"].contains(where: line.contains) {
                    offenders.append("\(url.lastPathComponent): \(line.trimmingCharacters(in: .whitespaces))")
                }
            }
        }
        XCTAssertEqual(offenders, [], "the core's lane is the iPhone's only Node sequence owner")
        XCTAssertFalse(FileManager.default.fileExists(
            atPath: root.appendingPathComponent("Sources/PlainpostNodeMailMode/DeviceNodeMailBridge.swift").path))
    }
}
