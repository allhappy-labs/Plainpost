import Foundation
import PlainpostCore
import PlainpostCoreBridge
@testable import PlainpostCoreNodeStore
@testable import PlainpostDB
import PlainpostProtocolTypes
import XCTest
import PlainpostNodeSeeding

/// The harness itself: a core write lands in the app DB, a refusal throws the store's error, and
/// the change log records nothing for bookkeeping.
final class CoreTransplantTests: XCTestCase {
    private static let nodeID = "30000000-0000-4000-8000-000000000801"

    func testCursorRoundTripsThroughTheCore() throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("transplant-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let store = try SQLiteMailStore(path: directory.appendingPathComponent("plainpost.sqlite").path, coreStore: .none)
        try store.migrate()
        let transplant = try CoreTransplant(store: store)
        let cursor = CoreAPIV1.NodeMirrorCursor(nodeID: Self.nodeID, deltaCursor: "c1", revision: "1", complete: false)

        _ = try transplant.writer.mirror(.saveNodeMirrorCursor(.init(cursor: cursor)))
        XCTAssertEqual(try store.nodeMirrorCursor(nodeID: Self.nodeID),
                       NodeMirrorCursor(nodeID: Self.nodeID, deltaCursor: "c1", revision: "1", complete: false))
        XCTAssertThrowsError(try transplant.writer.mirror(.saveNodeMirrorCursor(.init(cursor: cursor)))) { error in
            XCTAssertEqual(error as? NodeMailModeStoreError, .generationConflict)
        }
        XCTAssertTrue(try transplant.coreChanges().isEmpty)
    }
}
