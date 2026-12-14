import Foundation
import PlainpostOperations
import PlainpostProtocolTypes
import PlainpostServiceIPC
import XCTest
@testable import PlainpostCore
@testable import PlainpostCoreNodeStore

/// The foreground operations' mapping onto the core, which the service and the seeded Mac app share.
final class CoreForegroundMailTests: XCTestCase {
    /// The service operation left (A5 moved the apps' removals and stars to the core channel, agent-actions slice 8
    /// the CLI's, section 16 the read state): the erase.
    func testEachInboxActionMapsToItsCoreAction() {
        let payload = PlainpostMailActionPayload(messageID: "m1")
        let permanent = PlainpostMailActionPayload(messageID: "m1", permanent: true, sourceMailbox: "Trash")
        let cases: [(PlainpostForegroundOperation, CoreAPIV1.MailboxActionAction)] = [
            (.delete(permanent), .deletePermanently),
        ]
        for (operation, expected) in cases {
            let mapped = CoreForegroundMail.mailboxAction(for: operation)
            XCTAssertEqual(mapped?.action, expected, "\(operation)")
            XCTAssertEqual(mapped?.payload.messageID, permanent.messageID)
        }
        XCTAssertNil(CoreForegroundMail.mailboxAction(for: .delete(payload)), "a move to Trash is no service operation")
        XCTAssertNil(CoreForegroundMail.mailboxAction(for: .inboxSync(.init(accountID: AccountID("a"), trigger: .manual))))
    }

    func testASyncAnswersWithoutCountsOrJob() {
        let recent = CoreForegroundMail.syncResult(accountID: AccountID("a"), scope: .recent)
        XCTAssertEqual(recent.source, .incremental)
        XCTAssertEqual(recent.syncedMessageCount, 0)
        XCTAssertEqual(recent.jobID, "")
        XCTAssertEqual(CoreForegroundMail.syncResult(accountID: AccountID("a"), scope: .completeHistory).source, .historicalBackfill)
    }
}
