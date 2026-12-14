import Foundation
import XCTest
import PlainpostCore
import PlainpostTestSupport
@testable import PlainpostDB
@testable import PlainpostUI

/// Large batches on Sync Node accounts go to the Node wherever the lists read the store: the
/// Mac's service-backed runtime too (the app shares the service's store), never a read-only one.
@MainActor
final class NodeBulkMailRuntimeTests: XCTestCase {
    private func session(_ runtime: PlainpostAppRuntime) -> MailSession {
        runtime.makeMailSession(
            composerPresentationPolicy: .embedded, commitDelay: .zero, deviceAccount: nil,
            initialDestination: .allInboxes, initialSelectedMessageID: nil, onAccountSetupConnected: { _ in },
            contactDirectory: nil
        )
    }

    func testTheServiceBackedRuntimeHandsLargeBatchesToTheNode() throws {
        let url = SQLiteTestFiles.databaseURL("bulk-runtime")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let runtime = try PlainpostAppRuntime(
            configuration: PlainpostAppRuntimeConfiguration(databaseURL: url),
            notificationScheduler: NoopLocalNotificationScheduler()
        )
        defer { Task { await runtime.shutdown() } }
        XCTAssertNotNil(session(runtime).actions.performNodeBulk)
    }
}
