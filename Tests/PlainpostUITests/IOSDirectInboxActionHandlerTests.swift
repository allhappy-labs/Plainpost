import Foundation
import XCTest
import PlainpostCore
import PlainpostDB
import PlainpostOperationRuntime
import PlainpostIOSRuntime
import PlainpostTestSupport
@testable import PlainpostUI

/// The phone's inbox actions run in the mail core (`MailboxAction`, P4-f1): the core's Go tests cover the IMAP
/// side, and `IOSWriteBoundaryTests` the composition with a real core. Without a core nothing changes.
final class IOSDirectInboxActionHandlerTests: XCTestCase {
    func testWithoutTheCoreEveryActionRefusesBeforeAnyChange() async throws {
        let url = SQLiteTestFiles.databaseURL("ios-direct-actions")
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let handler = IOSDirectInboxActionHandler(store: store, coreMail: nil)
        for action in [InboxMailAction.markRead, .markUnread, .archive, .delete, .flag, .move(to: "Folder")] {
            do {
                _ = try await handler.perform(action, messageID: MessageID("msg_any"))
                XCTFail("\(action) ran without the mail core")
            } catch {
                XCTAssertEqual(error as? PlainpostError, LocalOperationRuntime.mailRunsInCore)
            }
        }
        XCTAssertTrue(try store.jobs(limit: 10).isEmpty)
    }
}
