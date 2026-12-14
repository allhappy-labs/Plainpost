import Foundation
import XCTest
import PlainpostCore
import PlainpostTestSupport
@testable import PlainpostDB
@testable import PlainpostUI

/// The runtime names a snooze's message to the Node by the Node's own ID, and never sends
/// a device's local ID in its place.
@MainActor
final class AppRuntimeSnoozeTests: XCTestCase {
    private let account = Account(
        id: AccountID("acc_node"), displayName: "Ada", email: EmailAddress("ada@example.test"),
        imapHost: "imap.example", smtpHost: "smtp.example"
    )

    func testAMessageNotLinkedToTheNodeHasNoSnoozeTarget() throws {
        let url = SQLiteTestFiles.databaseURL("snooze-runtime")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let runtime = try PlainpostAppRuntime(
            configuration: PlainpostAppRuntimeConfiguration(databaseURL: url),
            notificationScheduler: NoopLocalNotificationScheduler()
        )
        let inbox = Mailbox(id: MailboxID("acc_node-inbox"), accountID: account.id, name: "Inbox", path: "INBOX", specialUse: "\\Inbox")
        try runtime.store.cacheAccountSetup(account: account, inbox: inbox, source: try AccountMailSource(
            accountID: account.id, kind: .direct, mode: nil, nodeID: nil, logicalMailboxID: nil, providerIdentity: nil, generation: 1
        ))
        _ = try runtime.store.commitIncomingMessage(
            MessageSummary(id: MessageID("local-m1"), threadID: nil, from: EmailAddress("grace@example.test"),
                           fromDisplayName: "Grace", subject: "Plans", preview: "", smartCategory: .personal),
            metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: account.id, mailboxPath: "INBOX", uidValidity: 1, uid: 1, notificationEligible: false
        )
        XCTAssertNotNil(runtime.messageMenuSummary(id: "local-m1"), "the message is known here")

        XCTAssertNil(runtime.snoozeNodeMessageID(MessageID("local-m1")), "no mirror link: no Node ID")
        XCTAssertNil(runtime.snoozeTarget(messageID: MessageID("local-m1"), accountID: account.id),
                     "refused, never sent under the local ID")
        XCTAssertEqual(runtime.snoozeLocalMessageID(MessageID("node-m1"), accountID: account.id), MessageID("node-m1"),
                       "opening falls back to the same ID")

        let session = runtime.makeMailSession(
            composerPresentationPolicy: .embedded, commitDelay: .zero, deviceAccount: nil,
            initialDestination: .allInboxes, initialSelectedMessageID: nil, onAccountSetupConnected: { _ in },
            contactDirectory: nil
        )
        XCTAssertNil(session.nodeMessageID(MessageID("local-m1")), "the session asks the runtime")
        Task { await runtime.shutdown() }
    }
}
