import Foundation
import XCTest
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostDB
import PlainpostOperations

final class MailRuleStoreTests: XCTestCase {
    func testEffectiveAccountRulesIncludeGlobalAndSelectedAccountOnly() throws {
        let fixture = try StoreFixture()
        try fixture.store.saveMailRule(try rule(id: "global", name: "A Global", scope: .allAccounts))
        try fixture.store.saveMailRule(try rule(id: "work", name: "B Work", scope: .account(fixture.work.id)))
        try fixture.store.saveMailRule(try rule(
            id: "personal",
            name: "C Personal",
            scope: .account(fixture.personal.id)
        ))

        XCTAssertEqual(
            try fixture.store.mailRules(effectiveFor: fixture.work.id).map(\.id),
            ["global", "work"]
        )
        XCTAssertEqual(
            Set(try fixture.store.mailRules(effectiveFor: nil).map(\.id)),
            ["global", "work", "personal"]
        )
    }

    func testSavingRuleReplacesConditionsAndActionsTransactionally() throws {
        let fixture = try StoreFixture()
        var value = try rule(id: "editable", name: "Editable", scope: .allAccounts)
        try fixture.store.saveMailRule(value)
        value.conditions = [.init(field: .subject, operator: .contains, value: "Invoice")]
        value.actions = [.skipInbox, .markAsRead]
        value.updatedAt = Date(timeIntervalSince1970: 200)

        try fixture.store.saveMailRule(value)

        let loaded = try XCTUnwrap(fixture.store.mailRule(id: "editable"))
        XCTAssertEqual(loaded.conditions, value.conditions)
        XCTAssertEqual(loaded.actions, [.skipInbox, .markAsRead])
        XCTAssertEqual(loaded.updatedAt, value.updatedAt)
    }

    func testEnablementAndDeletionUpdateStoredRules() throws {
        let fixture = try StoreFixture()
        try fixture.store.saveMailRule(try rule(id: "mutable", name: "Mutable", scope: .allAccounts))

        try fixture.store.setMailRuleEnabled(id: "mutable", isEnabled: false)
        XCTAssertEqual(try fixture.store.mailRule(id: "mutable")?.isEnabled, false)

        try fixture.store.deleteMailRule(id: "mutable")
        XCTAssertNil(try fixture.store.mailRule(id: "mutable"))
    }

    func testMailboxListMessageIDsCanBeScopedToOneAccount() throws {
        let fixture = try StoreFixture()
        try fixture.insertInboxMessage(id: "msg-work", account: fixture.work, uid: 1)
        try fixture.insertInboxMessage(id: "msg-personal", account: fixture.personal, uid: 2)

        XCTAssertEqual(
            try fixture.store.mailboxListMessageIDs(
                accountID: fixture.work.id,
                inMailboxPath: "INBOX"
            ),
            [MessageID("msg-work")]
        )
        XCTAssertEqual(
            try fixture.store.mailboxListMessageIDs(
                accountID: fixture.personal.id,
                inMailboxPath: "INBOX"
            ),
            [MessageID("msg-personal")]
        )
    }

    func testEnqueueMailRuleActionsDeduplicatesAcrossMatchingRules() throws {
        let fixture = try StoreFixture()
        try fixture.store.cacheMailboxes([
            Mailbox(
                id: MailboxID("mbx-work-inbox"),
                accountID: fixture.work.id,
                name: "Inbox",
                path: "INBOX",
                specialUse: "\\Inbox"
            ),
            Mailbox(
                id: MailboxID("mbx-work-archive"),
                accountID: fixture.work.id,
                name: "Archive",
                path: "Archive",
                specialUse: "\\Archive"
            ),
        ])
        try fixture.insertInboxMessage(id: "msg-inbox", account: fixture.work, uid: 7)

        let inserted = try fixture.store.enqueueMailRuleActions(
            messageID: MessageID("msg-inbox"),
            accountID: fixture.work.id,
            actions: [.skipInbox, .markAsRead, .suppressNotification],
            sourceRuleIDs: ["global", "work"]
        )

        XCTAssertEqual(
            Set(inserted.map(\.action)),
            [.skipInbox, .markAsRead, .suppressNotification]
        )
        XCTAssertTrue(try fixture.store.enqueueMailRuleActions(
            messageID: MessageID("msg-inbox"),
            accountID: fixture.work.id,
            actions: [.skipInbox, .markAsRead, .suppressNotification],
            sourceRuleIDs: ["work"]
        ).isEmpty)
        XCTAssertTrue(try fixture.store.hasMailRuleAction(
            .suppressNotification,
            messageID: MessageID("msg-inbox")
        ))
        XCTAssertTrue(try XCTUnwrap(
            fixture.store.messages.first { $0.id == MessageID("msg-inbox") }
        ).isSeen)
        XCTAssertFalse(try fixture.store.mailboxListMessageIDs(
            accountID: fixture.work.id,
            inMailboxPath: "INBOX"
        ).contains(MessageID("msg-inbox")))
        XCTAssertFalse(try fixture.store.mailboxListMessageIDs(
            inMailboxPath: "INBOX"
        ).contains(MessageID("msg-inbox")))
        XCTAssertFalse(try fixture.store.mailboxListMessages(
            inMailboxPath: "INBOX"
        ).contains { $0.id == MessageID("msg-inbox") })
        XCTAssertEqual(
            try fixture.store.mailboxListMessageCount(inMailboxPath: "INBOX", query: ""),
            0
        )
        XCTAssertTrue(
            try fixture.store.jobs().filter { $0.state == .queued }.isEmpty,
            "the core's journal carries the rule's actions out: no Swift job is queued"
        )
    }

    private func rule(id: String, name: String, scope: MailRuleScope) throws -> MailRule {
        try MailRule.validated(
            id: id,
            name: name,
            scope: scope,
            conditions: [.init(field: .from, operator: .domainIs, value: "example.com")],
            actions: [.suppressNotification],
            createdAt: Date(timeIntervalSince1970: 100),
            updatedAt: Date(timeIntervalSince1970: 100)
        )
    }
}

private final class StoreFixture {
    let store: SQLiteMailStore
    let url: URL
    let work = Account(
        id: AccountID("acc-work"),
        displayName: "Work",
        email: EmailAddress("me@work.example"),
        imapHost: "imap.work.example",
        smtpHost: "smtp.work.example"
    )
    let personal = Account(
        id: AccountID("acc-personal"),
        displayName: "Personal",
        email: EmailAddress("me@personal.example"),
        imapHost: "imap.personal.example",
        smtpHost: "smtp.personal.example"
    )

    init() throws {
        url = SQLiteTestFiles.databaseURL("plainpost-mail-rules")
        store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.cacheAccounts([work, personal])
    }

    deinit {
        FileManager.default.removeSQLiteDatabase(at: url)
    }

    func insertInboxMessage(id: String, account: Account, uid: Int) throws {
        try store.cacheMessageReliably(MessageSummary(
            id: MessageID(id),
            threadID: nil,
            from: EmailAddress("sender@example.com"),
            subject: id,
            preview: "Preview",
            smartCategory: .personal
        ))
        try store.recordCachedUID(
            accountID: account.id,
            mailboxPath: "INBOX",
            uidValidity: 1,
            uid: uid,
            messageID: MessageID(id)
        )
    }
}
