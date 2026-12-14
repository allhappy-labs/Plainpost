import PlainpostCore
@testable import PlainpostDB
import XCTest

/// Settings › Inbox › Notifications on the iPhone, in an iOS host: Direct mail follows each
/// account's Important / All mail / None, as on the Mac.
final class MobileNotificationPolicyTests: XCTestCase {
    private let account = AccountID("acc-ios-policy")

    func testIOSFollowsStorePolicy() throws {
        let url = FileManager.default.temporaryDirectory.appendingPathComponent("ios-policy-\(UUID().uuidString).sqlite")
        addTeardownBlock { try? FileManager.default.removeItem(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.cacheAccounts([Account(
            id: account, displayName: "Me", email: EmailAddress("me@example.com"),
            imapHost: "imap.example.com", smtpHost: "smtp.example.com"
        )])
        try store.setInboxNotificationPolicy(.none, accountID: account)
        let message = MessageSummary(
            id: MessageID("msg-person"), threadID: ThreadID("thr-person"), from: EmailAddress("anna@example.com"),
            subject: "Lunch?", preview: "", smartCategory: .personal, labels: [], isSeen: false,
            mailboxPath: "INBOX", isDeleted: false, body: "", sentAt: Date()
        )
        _ = try store.commitIncomingMessage(
            message,
            metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: account, mailboxPath: "INBOX", uidValidity: 1, uid: 1,
            notificationDisposition: .candidate(providerArrivalAt: Date().addingTimeInterval(-5))
        )

        try store.resolveMacNewMailEvents(accountID: account, messageIDs: [message.id], suppressedIDs: [], now: Date())

        XCTAssertEqual(try store.macNewMailEvents(accountID: account).map(\.state), [.suppressed], "None is silent on the iPhone too")
    }
}
