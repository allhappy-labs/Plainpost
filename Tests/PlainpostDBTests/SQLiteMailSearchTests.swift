import Foundation
import GRDB
import XCTest
import PlainpostCore
import PlainpostTestSupport
@testable import PlainpostDB

final class SQLiteMailSearchTests: XCTestCase {
    func testHTMLOnlyMessageBodyIsSearchable() throws {
        let fixture = try CutoverStoreFixture.make(committed: false)
        defer { fixture.removeArtifacts() }

        _ = try fixture.commit(fixture.message(
            subject: "Weekly digest",
            preview: "",
            body: "",
            bodyHTML: "<div><p>Your <b>invoice</b> for October is ready.</p><img src=\"cid:logo\"></div>"
        ))

        XCTAssertEqual(try fixture.ftsMatch("invoice"), [fixture.messageID.rawValue])
        XCTAssertEqual(try fixture.ftsMatch("october"), [fixture.messageID.rawValue])
        XCTAssertEqual(try fixture.ftsMatch("div"), [], "markup is not indexed")
        try fixture.assertProjectionParity()
    }

    func testPlainTextBodyIsIndexedAsIs() throws {
        let fixture = try CutoverStoreFixture.make(committed: false)
        defer { fixture.removeArtifacts() }

        _ = try fixture.commit(fixture.message(
            subject: "Both parts",
            preview: "Plain words",
            body: "Plain words only",
            bodyHTML: "<p>Rendered htmlonlyterm</p>"
        ))

        XCTAssertEqual(try fixture.ftsMatch("plain"), [fixture.messageID.rawValue])
        XCTAssertEqual(try fixture.ftsMatch("htmlonlyterm"), [], "the plain part wins; HTML is not added")
    }

    func testSearchableBodyTextFallsBackOnlyWhenPlainIsEmpty() {
        XCTAssertEqual(SQLiteMailSearchProjectionWriter.searchableBodyText(bodyText: "Plain", bodyHTML: "<p>Html</p>"), "Plain")
        XCTAssertEqual(SQLiteMailSearchProjectionWriter.searchableBodyText(bodyText: "", bodyHTML: "<p>Html &amp; more</p>"), "Html & more")
        XCTAssertEqual(SQLiteMailSearchProjectionWriter.searchableBodyText(bodyText: "", bodyHTML: "<img src=\"x\">"), "")
        XCTAssertEqual(SQLiteMailSearchProjectionWriter.searchableBodyText(bodyText: "", bodyHTML: nil), "")
    }

    // MARK: - HTML search text is derived once per message

    private var htmlRenderCount: Int { SQLiteMailSearchProjectionWriter.htmlSearchText.renderCount }

    private var inbox: Mailbox {
        Mailbox(id: MailboxID("inbox"), accountID: AccountID("account"), name: "Inbox", path: "INBOX", specialUse: "\\Inbox")
    }

    /// Commits an HTML-only message under its own UID, so every message keeps its Inbox
    /// membership and a mailbox refresh reaches all of them.
    private func commitHTMLOnly(_ fixture: CutoverStoreFixture, id: String, uid: Int, html: String) throws {
        let message = fixture.message(id: MessageID(id), subject: "Digest \(id)", preview: "", body: "", bodyHTML: html)
        _ = try fixture.store.commitIncomingMessage(
            message,
            metadata: .init(to: message.to, cc: [], bcc: [], attachments: [], messageIdentifiers: ["<\(id)@example.com>"]),
            accountID: fixture.account.id,
            mailboxPath: "INBOX",
            uidValidity: 1,
            uid: uid,
            notificationEligible: false
        )
    }

    /// Refreshes the search projection of every Inbox message, as a mailbox change does. The
    /// special-use flips each call (a mailbox named Inbox is the inbox either way), so the
    /// refresh runs although nothing the projection reads has changed.
    private func refreshInbox(_ fixture: CutoverStoreFixture) throws {
        let specialUse = try fixture.store.databasePool.read { database in
            try String.fetchOne(database, sql: "SELECT special_use FROM mailboxes WHERE id = 'inbox'")
        }
        try fixture.store.cacheMailboxes([Mailbox(
            id: MailboxID("inbox"), accountID: AccountID("account"), name: "Inbox", path: "INBOX",
            specialUse: specialUse == nil ? "\\Inbox" : nil
        )])
    }

    private func bodySourceFingerprint(_ fixture: CutoverStoreFixture, id: String) throws -> String? {
        try fixture.store.databasePool.read { database in
            try String.fetchOne(
                database,
                sql: "SELECT body_source_fingerprint FROM mail_search_documents WHERE message_id = ?",
                arguments: [id]
            )
        }
    }

    /// Mail sync calls cacheMailboxes, which refreshes every message of the mailbox in one
    /// write. Re-rendering each HTML body there cost gigabytes on a real mailbox.
    func testRefreshingAMailboxDoesNotRenderAnHTMLBodyAgain() throws {
        let fixture = try CutoverStoreFixture.make(committed: false)
        defer { fixture.removeArtifacts() }
        SQLiteMailSearchProjectionWriter.htmlSearchText.removeAll()

        let beforeCommit = htmlRenderCount
        try commitHTMLOnly(fixture, id: "html-1", uid: 11, html: "<div><p>Your <b>renderonceterm</b> is ready.</p></div>")
        XCTAssertEqual(htmlRenderCount - beforeCommit, 1, "storing the message renders its HTML once")

        let afterCommit = htmlRenderCount
        try refreshInbox(fixture)
        XCTAssertEqual(htmlRenderCount - afterCommit, 0, "a mailbox refresh reuses the text")
        try refreshInbox(fixture)
        XCTAssertEqual(htmlRenderCount - afterCommit, 0, "and so does the next one")

        // A new process knows nothing in memory; the saved search text is reused.
        SQLiteMailSearchProjectionWriter.htmlSearchText.removeAll()
        try refreshInbox(fixture)
        XCTAssertEqual(htmlRenderCount - afterCommit, 0, "after a relaunch the saved text is reused")

        XCTAssertEqual(try fixture.ftsMatch("renderonceterm"), ["html-1"], "the body is still searchable")
        XCTAssertEqual(try fixture.ftsMatch("div"), [], "markup is not indexed")
        try fixture.assertProjectionParity()
    }

    /// Image-only HTML has no text to save, so only memory can say it was already rendered.
    func testHTMLThatRendersToNoTextIsRenderedOnce() throws {
        let fixture = try CutoverStoreFixture.make(committed: false)
        defer { fixture.removeArtifacts() }
        SQLiteMailSearchProjectionWriter.htmlSearchText.removeAll()

        let before = htmlRenderCount
        try commitHTMLOnly(fixture, id: "image-only", uid: 12, html: "<div><img src=\"cid:banner\"></div>")
        for _ in 0..<3 { try refreshInbox(fixture) }

        XCTAssertEqual(htmlRenderCount - before, 1, "three refreshes render nothing more")
        XCTAssertEqual(try fixture.text("body_text", messageID: MessageID("image-only")), "")
    }

    /// A re-downloaded body replaces the HTML; its search text must follow.
    func testChangedHTMLIsRenderedAgain() throws {
        let fixture = try CutoverStoreFixture.make(committed: false)
        defer { fixture.removeArtifacts() }
        SQLiteMailSearchProjectionWriter.htmlSearchText.removeAll()

        try commitHTMLOnly(fixture, id: "html-1", uid: 11, html: "<p>firstversionterm</p>")
        try refreshInbox(fixture)
        let before = htmlRenderCount
        try fixture.store.databasePool.write { database in
            try database.executeAppMail(
                sql: "UPDATE messages SET body_html = ? WHERE id = 'html-1'",
                arguments: ["<p>secondversionterm with more words</p>"]
            )
        }
        try refreshInbox(fixture)

        XCTAssertEqual(htmlRenderCount - before, 1)
        XCTAssertEqual(try fixture.ftsMatch("secondversionterm"), ["html-1"])
        XCTAssertEqual(try fixture.ftsMatch("firstversionterm"), [])
    }

    /// A plain part that arrives later still wins over text derived from HTML.
    func testAPlainPartWinsOverReusedHTMLText() throws {
        let fixture = try CutoverStoreFixture.make(committed: false)
        defer { fixture.removeArtifacts() }
        SQLiteMailSearchProjectionWriter.htmlSearchText.removeAll()

        try commitHTMLOnly(fixture, id: "html-1", uid: 11, html: "<p>htmlderivedterm</p>")
        try fixture.store.databasePool.write { database in
            try database.executeAppMail(sql: "UPDATE messages SET body_text = 'plainpartterm' WHERE id = 'html-1'")
        }
        try refreshInbox(fixture)

        XCTAssertEqual(try fixture.ftsMatch("plainpartterm"), ["html-1"])
        XCTAssertEqual(try fixture.ftsMatch("htmlderivedterm"), [])
    }

    // MARK: - Saved HTML search text is reused only for the HTML it came from

    /// After a relaunch nothing in memory says the HTML changed; the saved text must not stick.
    func testChangedHTMLIsRenderedAgainAfterARelaunch() throws {
        let fixture = try CutoverStoreFixture.make(committed: false)
        defer { fixture.removeArtifacts() }
        SQLiteMailSearchProjectionWriter.htmlSearchText.removeAll()

        try commitHTMLOnly(fixture, id: "html-1", uid: 11, html: "<p>firstversionterm</p>")
        try fixture.store.databasePool.write { database in
            try database.executeAppMail(
                sql: "UPDATE messages SET body_html = ? WHERE id = 'html-1'",
                arguments: ["<p>secondversionterm with more words</p>"]
            )
        }
        SQLiteMailSearchProjectionWriter.htmlSearchText.removeAll()
        let before = htmlRenderCount
        try refreshInbox(fixture)

        XCTAssertEqual(htmlRenderCount - before, 1)
        XCTAssertEqual(try fixture.ftsMatch("secondversionterm"), ["html-1"])
        XCTAssertEqual(try fixture.ftsMatch("firstversionterm"), [])
        try fixture.assertProjectionParity()
    }

    /// Same byte count, different words: the size alone does not identify the HTML.
    func testChangedHTMLOfTheSameSizeIsRenderedAgainAfterARelaunch() throws {
        let fixture = try CutoverStoreFixture.make(committed: false)
        defer { fixture.removeArtifacts() }
        SQLiteMailSearchProjectionWriter.htmlSearchText.removeAll()

        try commitHTMLOnly(fixture, id: "html-1", uid: 11, html: "<p>samesizeaaa</p>")
        try fixture.store.databasePool.write { database in
            try database.executeAppMail(sql: "UPDATE messages SET body_html = '<p>samesizebbb</p>' WHERE id = 'html-1'")
        }
        SQLiteMailSearchProjectionWriter.htmlSearchText.removeAll()
        try refreshInbox(fixture)

        XCTAssertEqual(try fixture.ftsMatch("samesizebbb"), ["html-1"])
        XCTAssertEqual(try fixture.ftsMatch("samesizeaaa"), [])
    }

    /// A message stored with a plain part and stored again HTML-only: the old plain text is
    /// not text derived from the HTML.
    func testAMessageThatLosesItsPlainPartIsIndexedFromItsHTMLAfterARelaunch() throws {
        let fixture = try CutoverStoreFixture.make(committed: false)
        defer { fixture.removeArtifacts() }
        SQLiteMailSearchProjectionWriter.htmlSearchText.removeAll()

        _ = try fixture.commit(fixture.message(
            subject: "Both parts", preview: "", body: "oldplainterm", bodyHTML: "<p>htmlpartterm</p>"
        ))
        XCTAssertEqual(try fixture.ftsMatch("oldplainterm"), [fixture.messageID.rawValue])
        try fixture.store.databasePool.write { database in
            try database.executeAppMail(sql: "UPDATE messages SET body_text = ''")
        }
        SQLiteMailSearchProjectionWriter.htmlSearchText.removeAll()
        try refreshInbox(fixture)

        XCTAssertEqual(try fixture.ftsMatch("htmlpartterm"), [fixture.messageID.rawValue])
        XCTAssertEqual(try fixture.ftsMatch("oldplainterm"), [])
    }

    /// Search text saved before its source was recorded is of unknown origin: it is rendered
    /// once more, and never again after that.
    func testSearchTextOfUnknownOriginIsRenderedOnceThenReused() throws {
        let fixture = try CutoverStoreFixture.make(committed: false)
        defer { fixture.removeArtifacts() }
        SQLiteMailSearchProjectionWriter.htmlSearchText.removeAll()

        try commitHTMLOnly(fixture, id: "html-1", uid: 11, html: "<p>currentterm</p>")
        try commitHTMLOnly(fixture, id: "image-only", uid: 12, html: "<div><img src=\"cid:banner\"></div>")
        // Rows as a database from before v73 holds them; one carries text from older HTML.
        try fixture.store.databasePool.write { database in
            try database.execute(sql: "UPDATE mail_search_documents SET body_source_fingerprint = NULL")
            try database.execute(sql: "UPDATE mail_search_documents SET body_text = 'staleterm' WHERE message_id = 'html-1'")
        }
        SQLiteMailSearchProjectionWriter.htmlSearchText.removeAll()

        let before = htmlRenderCount
        try refreshInbox(fixture)
        XCTAssertEqual(htmlRenderCount - before, 2, "each message is rendered once")
        XCTAssertEqual(try fixture.ftsMatch("currentterm"), ["html-1"])
        XCTAssertEqual(try fixture.ftsMatch("staleterm"), [])
        XCTAssertNotNil(try bodySourceFingerprint(fixture, id: "html-1"))
        XCTAssertNotNil(try bodySourceFingerprint(fixture, id: "image-only"), "HTML with no text records its source too")

        try refreshInbox(fixture)
        XCTAssertEqual(htmlRenderCount - before, 2, "the next refresh renders nothing")
        for _ in 0..<2 {
            SQLiteMailSearchProjectionWriter.htmlSearchText.removeAll()
            try refreshInbox(fixture)
        }
        XCTAssertEqual(htmlRenderCount - before, 2, "nor does a refresh after a relaunch")
    }

    /// The fingerprint is saved with the text, and is the same in every process.
    func testTheSavedFingerprintIdentifiesTheHTML() throws {
        let fixture = try CutoverStoreFixture.make(committed: false)
        defer { fixture.removeArtifacts() }

        try commitHTMLOnly(fixture, id: "html-1", uid: 11, html: "<p>abc</p>")
        // 10 bytes, then the first 8 bytes of the HTML's SHA-256.
        XCTAssertEqual(try bodySourceFingerprint(fixture, id: "html-1"), "10:25d0f020f6881a92")

        _ = try fixture.commit(fixture.message(subject: "Plain", preview: "", body: "Plain words", bodyHTML: "<p>abc</p>"))
        XCTAssertNil(try bodySourceFingerprint(fixture, id: fixture.messageID.rawValue), "a plain part is not derived from HTML")
    }

    /// "Rebuild search index" is the repair for a wrong index, so it trusts no saved text.
    func testRebuildingTheIndexDerivesHTMLSearchTextAgain() throws {
        let fixture = try CutoverStoreFixture.make(committed: false)
        defer { fixture.removeArtifacts() }
        SQLiteMailSearchProjectionWriter.htmlSearchText.removeAll()

        try commitHTMLOnly(fixture, id: "html-1", uid: 11, html: "<p>genuineterm</p>")
        try commitHTMLOnly(fixture, id: "html-2", uid: 12, html: "<p>legacyrowterm</p>")
        // Wrong text under a fingerprint that still matches the HTML, and a row from before v73.
        try fixture.store.databasePool.write { database in
            try database.execute(sql: "UPDATE mail_search_documents SET body_text = 'corruptterm' WHERE message_id = 'html-1'")
            try database.execute(sql: "UPDATE mail_search_documents SET body_source_fingerprint = NULL WHERE message_id = 'html-2'")
        }
        XCTAssertEqual(try fixture.ftsMatch("corruptterm"), ["html-1"])
        SQLiteMailSearchProjectionWriter.htmlSearchText.removeAll()

        let before = htmlRenderCount
        try fixture.store.databasePool.write { try SQLiteMailSearchSchema.rebuild($0) }

        XCTAssertEqual(htmlRenderCount - before, 2, "every HTML-only message is rendered, remembered or not")
        XCTAssertEqual(try fixture.ftsMatch("genuineterm"), ["html-1"])
        XCTAssertEqual(try fixture.ftsMatch("corruptterm"), [])
        XCTAssertEqual(try fixture.ftsMatch("legacyrowterm"), ["html-2"])
        XCTAssertNotNil(try bodySourceFingerprint(fixture, id: "html-2"), "the rebuild records each text's source")
        try fixture.assertProjectionParity()

        SQLiteMailSearchProjectionWriter.htmlSearchText.removeAll()
        let afterRebuild = htmlRenderCount
        try refreshInbox(fixture)
        XCTAssertEqual(htmlRenderCount - afterRebuild, 0, "a refresh after the rebuild reuses its text")
    }

    /// A mailbox refresh that changes nothing writes nothing to the search index.
    func testRefreshingAnUnchangedHTMLMailboxLeavesTheSearchRevisionAlone() throws {
        let fixture = try CutoverStoreFixture.make(committed: false)
        defer { fixture.removeArtifacts() }
        SQLiteMailSearchProjectionWriter.htmlSearchText.removeAll()

        try commitHTMLOnly(fixture, id: "html-1", uid: 11, html: "<p>steadyterm</p>")
        try refreshInbox(fixture)
        let revision = try fixture.searchRevision(accountID: fixture.account.id)
        SQLiteMailSearchProjectionWriter.htmlSearchText.removeAll()
        try refreshInbox(fixture)

        XCTAssertEqual(try fixture.searchRevision(accountID: fixture.account.id), revision)
    }

    /// The crash: a sync refreshed thousands of HTML-only messages, rendering each again.
    func testRefreshingALargeHTMLMailboxRendersNothing() throws {
        let fixture = try CutoverStoreFixture.make(committed: false)
        defer { fixture.removeArtifacts() }
        SQLiteMailSearchProjectionWriter.htmlSearchText.removeAll()
        let filler = String(repeating: "<tr><td style=\"padding:4px\">Line item &amp; price 12.00</td></tr>\n", count: 780)
        let count = 300

        let beforeCommits = htmlRenderCount
        for index in 0..<count {
            let html = "<html><body><table>\(filler)</table><p>bulkterm\(index)</p></body></html>"
            XCTAssertGreaterThan(html.utf8.count, 50_000)
            try commitHTMLOnly(fixture, id: String(format: "bulk-%03d", index), uid: 100 + index, html: html)
        }
        XCTAssertEqual(htmlRenderCount - beforeCommits, count, "each message is rendered when it is stored")

        let afterCommits = htmlRenderCount
        try refreshInbox(fixture)
        XCTAssertEqual(htmlRenderCount - afterCommits, 0, "refreshing \(count) HTML-only messages renders none")
        SQLiteMailSearchProjectionWriter.htmlSearchText.removeAll()
        try refreshInbox(fixture)
        XCTAssertEqual(htmlRenderCount - afterCommits, 0, "nor does a refresh after a relaunch")

        XCTAssertEqual(try fixture.ftsMatch("bulkterm299"), ["bulk-299"])
        XCTAssertEqual(try fixture.scalarSQL("SELECT COUNT(*) FROM mail_search_documents WHERE body_text <> ''"), count)
    }

    // MARK: - A mailbox refreshes its messages only when the mailbox itself changed

    /// Every sync caches every mailbox. Nothing in a message's search row depends on a
    /// mailbox row that did not change, so its messages are left alone.
    func testCachingAnUnchangedMailboxRefreshesNoMessage() throws {
        let fixture = try CutoverStoreFixture.make(committed: false)
        defer { fixture.removeArtifacts() }

        try commitHTMLOnly(fixture, id: "html-1", uid: 11, html: "<p>untouchedterm</p>")
        try fixture.store.cacheMailboxes([inbox])
        // Marks a refresh would undo: a wrong subject, and text of unknown origin (a render).
        try fixture.store.databasePool.write { database in
            try database.execute(sql: """
                UPDATE mail_search_documents SET subject = 'markedsubject', body_source_fingerprint = NULL
                """)
        }
        SQLiteMailSearchProjectionWriter.htmlSearchText.removeAll()
        let renders = htmlRenderCount
        let revision = try fixture.searchRevision(accountID: fixture.account.id)

        for _ in 0..<3 { try fixture.store.cacheMailboxes([inbox]) }

        XCTAssertEqual(htmlRenderCount - renders, 0, "no HTML is rendered")
        XCTAssertEqual(try fixture.text("subject", messageID: MessageID("html-1")), "markedsubject", "no message is refreshed")
        XCTAssertNil(try bodySourceFingerprint(fixture, id: "html-1"))
        XCTAssertEqual(try fixture.searchRevision(accountID: fixture.account.id), revision)
        XCTAssertEqual(try fixture.mailboxName(id: MailboxID("inbox")), "Inbox")
    }

    func testCachingARenamedMailboxRefreshesItsMessages() throws {
        let fixture = try CutoverStoreFixture.make(committed: false)
        defer { fixture.removeArtifacts() }

        try commitHTMLOnly(fixture, id: "html-1", uid: 11, html: "<p>renamedterm</p>")
        try fixture.store.cacheMailboxes([inbox])
        XCTAssertEqual(try fixture.text("mailbox_names", messageID: MessageID("html-1")), "Inbox")

        try fixture.store.cacheMailboxes([Mailbox(
            id: inbox.id, accountID: inbox.accountID, name: "Receipts", path: "INBOX", specialUse: "\\Inbox"
        )])

        XCTAssertEqual(try fixture.text("mailbox_names", messageID: MessageID("html-1")), "Receipts")
        XCTAssertEqual(try fixture.ftsMatch("mailbox_names:receipts"), ["html-1"])
        XCTAssertEqual(try fixture.ftsMatch("mailbox_names:inbox"), [])
    }

    func testCachingAMailboxWithANewSpecialUseRefreshesItsMessages() throws {
        let fixture = try CutoverStoreFixture.make(committed: false)
        defer { fixture.removeArtifacts() }

        try commitHTMLOnly(fixture, id: "html-1", uid: 11, html: "<p>specialuseterm</p>")
        try fixture.store.cacheMailboxes([inbox])
        XCTAssertEqual(try fixture.scalar("is_trash", messageID: MessageID("html-1")), 0)

        try fixture.store.cacheMailboxes([Mailbox(
            id: inbox.id, accountID: inbox.accountID, name: "Inbox", path: "INBOX", specialUse: "\\Trash"
        )])

        XCTAssertEqual(try fixture.scalar("is_trash", messageID: MessageID("html-1")), 1)
    }

    /// A mailbox first seen after its messages: they learn which mailbox they are in.
    func testCachingANewMailboxRefreshesItsMessages() throws {
        let fixture = try CutoverStoreFixture.make(committed: false)
        defer { fixture.removeArtifacts() }

        try commitHTMLOnly(fixture, id: "html-1", uid: 11, html: "<p>newmailboxterm</p>")
        try fixture.store.databasePool.write { database in
            try database.execute(sql: "DELETE FROM mailboxes")
            try SQLiteMailSearchProjectionWriter.refresh(messageID: MessageID("html-1"), database: database)
        }
        XCTAssertEqual(try fixture.text("mailbox_ids", messageID: MessageID("html-1")), "")

        try fixture.store.cacheMailboxes([inbox])

        XCTAssertEqual(try fixture.text("mailbox_ids", messageID: MessageID("html-1")), "inbox")
    }

    /// Stores HTML-only messages indexed before search read HTML text: the projection holds
    /// no body text for them, as a database from before v72 does.
    private func storeUnindexedHTMLOnlyMail(_ fixture: CutoverStoreFixture, ids: [String]) throws {
        for (index, id) in ids.enumerated() {
            _ = try fixture.commit(fixture.message(
                id: MessageID(id), subject: "Receipt \(index)", preview: "", body: "",
                bodyHTML: "<p>Order <b>confirmation\(id)</b> 1234</p>"
            ))
        }
        try fixture.store.databasePool.write { database in
            try database.execute(sql: "UPDATE mail_search_documents SET body_text = ''")
        }
    }

    private func backfillMarker(_ fixture: CutoverStoreFixture) throws -> Row? {
        try fixture.store.databasePool.read { database in
            try Row.fetchOne(database, sql: "SELECT last_message_id, completed_at FROM mail_search_html_backfill WHERE singleton = 1")
        }
    }

    /// v72 only records that the backfill is due; rendering HTML at launch froze the main thread.
    func testTheHTMLBodyMigrationRendersNothing() throws {
        let fixture = try CutoverStoreFixture.make(committed: false)
        defer { fixture.removeArtifacts() }
        try storeUnindexedHTMLOnlyMail(fixture, ids: ["m1"])
        // A database from before v72.
        try fixture.store.databasePool.write { database in
            try database.execute(sql: "DROP TABLE mail_search_html_backfill")
            try database.execute(sql: "DELETE FROM grdb_migrations WHERE identifier LIKE 'v72-%'")
        }

        try fixture.store.migrate()

        XCTAssertEqual(try fixture.ftsMatch("confirmationm1"), [], "the migration renders no HTML")
        let marker = try XCTUnwrap(backfillMarker(fixture))
        XCTAssertNil(marker["completed_at"] as Double?, "the backfill is recorded as due")
    }

    /// v74 remakes a list preview stored as the markup of an HTML "plain-text" part.
    func testTheMarkupPreviewMigrationRemakesPreviewsFromTheStoredBody() throws {
        // Re-runs a pre-split migration: an unsplit store (P4-f0).
        let fixture = try CutoverStoreFixture.make(committed: false, coreStore: .none)
        defer { fixture.removeArtifacts() }
        let body = "<div style='font-size:16px'>\n<table><tr><td><p>Dein Kaffeeabo steht morgen an.</p></td></tr></table></div>"
        try fixture.store.databasePool.write { database in
            for (id, preview, text) in [
                ("markup", "<div style='font-size:16px'> <table><tr><td><p>Dein Kaff", body),
                ("link", "<https://example.com/> Hello", "<https://example.com/>\nHello"),
                ("plain", "Hello there", "Hello there"),
            ] {
                try database.executeAppMail(
                    sql: "INSERT INTO messages (id, from_email, subject, preview, body_text, smart_category) VALUES (?, 'a@example.com', 's', ?, ?, 'other')",
                    arguments: [id, preview, text]
                )
            }
            try database.execute(sql: "DELETE FROM grdb_migrations WHERE identifier LIKE 'v74-%'")
        }

        try fixture.store.migrate()

        let previews = try fixture.store.databasePool.read { database in
            try Row.fetchAll(database, sql: "SELECT id, preview FROM messages WHERE id IN ('markup', 'link', 'plain')")
                .reduce(into: [String: String]()) { $0[$1["id"]] = $1["preview"] }
        }
        XCTAssertEqual(previews, [
            "markup": "Dein Kaffeeabo steht morgen an.",
            "link": "Hello",
            "plain": "Hello there",
        ])
    }

    /// v75 remakes a list preview stored as the stylesheet opening a plain-text part.
    func testTheStylesheetPreviewMigrationRemakesPreviewsFromTheStoredBody() throws {
        // Re-runs a pre-split migration: an unsplit store (P4-f0).
        let fixture = try CutoverStoreFixture.make(committed: false, coreStore: .none)
        defer { fixture.removeArtifacts() }
        let body = "Coop\n\n.ExternalClass {\nwidth: 100%;\n}\n.ReadMsgBody {\nwidth: 100%;\n}\nEinkauf bewerten"
        try fixture.store.databasePool.write { database in
            for (id, preview, text) in [
                ("stylesheet", "Coop .ExternalClass { width: 100%; } .ReadMsgBody { wid", body),
                ("code", "return { a, b };", "return { a, b };"),
            ] {
                try database.executeAppMail(
                    sql: "INSERT INTO messages (id, from_email, subject, preview, body_text, smart_category) VALUES (?, 'a@example.com', 's', ?, ?, 'other')",
                    arguments: [id, preview, text]
                )
            }
            try database.execute(sql: "DELETE FROM grdb_migrations WHERE identifier LIKE 'v75-%'")
        }

        try fixture.store.migrate()

        let previews = try fixture.store.databasePool.read { database in
            try Row.fetchAll(database, sql: "SELECT id, preview FROM messages WHERE id IN ('stylesheet', 'code')")
                .reduce(into: [String: String]()) { $0[$1["id"]] = $1["preview"] }
        }
        XCTAssertEqual(previews, [
            "stylesheet": "Coop Einkauf bewerten",
            "code": "return { a, b };",
        ])
    }

    func testSQLiteStoreKeepsCanonicalSearchImplementationAlongsideLegacyCompatibilityAPI() throws {
        let repositoryRoot = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()
            .deletingLastPathComponent()
            .deletingLastPathComponent()
        let storeSource = try String(
            contentsOf: repositoryRoot.appendingPathComponent("Sources/PlainpostDB/SQLiteMailStore.swift"),
            encoding: .utf8
        )
        let canonicalServiceSource = try String(
            contentsOf: repositoryRoot.appendingPathComponent("Sources/PlainpostDB/CoreMailSearchService.swift"),
            encoding: .utf8
        )

        XCTAssertTrue(storeSource.contains("func searchMessages("))
        XCTAssertTrue(canonicalServiceSource.contains(
            "public func search(_ request: MailSearchRequest) async throws -> MailSearchResponse"
        ))
    }

    func testStoreRegistersV32AndV33ExactlyOnceAndRemovesLegacySearchTables() throws {
        let fixture = try CutoverStoreFixture.make()
        defer { fixture.removeArtifacts() }

        try fixture.store.migrate()

        XCTAssertEqual(
            try fixture.scalarSQL(
                "SELECT count(*) FROM grdb_migrations WHERE identifier = 'v32-unified-local-mail-search'"
            ),
            1
        )
        XCTAssertEqual(
            try fixture.scalarSQL(
                "SELECT count(*) FROM grdb_migrations WHERE identifier = 'v33-search-attachment-mime-metadata'"
            ),
            1
        )
        XCTAssertTrue(try fixture.tableExists("mail_search_documents"))
        XCTAssertEqual(
            try fixture.scalarSQL(
                "SELECT count(*) FROM pragma_table_info('mail_search_documents') WHERE name = 'attachment_metadata_json'"
            ),
            1
        )
        XCTAssertFalse(try fixture.tableExists("message_search_metadata"))
        XCTAssertFalse(try fixture.tableExists("message_fts"))
    }

    func testCacheAndIncomingCommitKeepProjectionAndFTSAtomic() throws {
        let fixture = try CutoverStoreFixture.make()
        defer { fixture.removeArtifacts() }

        try fixture.store.cacheMessageReliably(fixture.message(subject: "Cached project"))
        XCTAssertEqual(try fixture.text("subject"), "Cached project")
        XCTAssertEqual(try fixture.ftsMatch("cached"), [fixture.messageID.rawValue])

        _ = try fixture.commit(
            fixture.message(subject: "Incoming budget"),
            attachments: ["forecast.pdf"]
        )
        XCTAssertEqual(try fixture.text("subject"), "Incoming budget")
        XCTAssertEqual(try fixture.text("filenames"), "forecast.pdf")
        XCTAssertEqual(try fixture.scalar("has_documents"), 1)
        XCTAssertEqual(try fixture.ftsMatch("budget"), [fixture.messageID.rawValue])
        try fixture.assertProjectionParity()
    }

    func testMailboxReplacementRefreshesDisplacedAndNewOwnersAndInvalidatesBothScopedCursors() async throws {
        let fixture = try CutoverStoreFixture.make()
        defer { fixture.removeArtifacts() }
        let secondAccount = Account(
            id: AccountID("account-2"),
            displayName: "Second",
            email: EmailAddress("second@example.com"),
            imapHost: "imap.example.com",
            smtpHost: "smtp.example.com"
        )
        try fixture.store.cacheAccounts([secondAccount])
        let sharedMailboxID = MailboxID("shared-owner")
        try fixture.store.cacheMailboxes([
            Mailbox(
                id: sharedMailboxID,
                accountID: fixture.account.id,
                name: "Team Inbox",
                path: "Legacy",
                specialUse: "\\Inbox"
            ),
        ])
        let oldIDs = [MessageID("old-owner-1"), MessageID("old-owner-2")]
        let newIDs = [MessageID("new-owner-1"), MessageID("new-owner-2")]
        for (offset, messageID) in oldIDs.enumerated() {
            _ = try fixture.store.commitIncomingMessage(
                fixture.message(id: messageID, subject: "Owner project old \(offset)"),
                metadata: .init(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
                accountID: fixture.account.id,
                mailboxPath: "Legacy",
                uidValidity: 1,
                uid: 10 + offset,
                notificationEligible: false
            )
        }
        for (offset, messageID) in newIDs.enumerated() {
            _ = try fixture.store.commitIncomingMessage(
                fixture.message(id: messageID, subject: "Owner project new \(offset)"),
                metadata: .init(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
                accountID: secondAccount.id,
                mailboxPath: "Destination",
                uidValidity: 1,
                uid: 20 + offset,
                notificationEligible: false
            )
        }
        let service = CoreMailSearchService(store: fixture.store)
        let oldScope = MailSearchSelectionScope(accountIDs: [fixture.account.id])
        let newScope = MailSearchSelectionScope(accountIDs: [secondAccount.id])
        let oldPage = try await service.search(
            .init(query: "owner", scope: oldScope, mode: .messages, limit: 1)
        )
        let newPage = try await service.search(
            .init(query: "owner", scope: newScope, mode: .messages, limit: 1)
        )
        let oldCursor = try XCTUnwrap(oldPage.nextCursor)
        let newCursor = try XCTUnwrap(newPage.nextCursor)
        let oldRevision = try fixture.searchRevision(accountID: fixture.account.id)
        let newRevision = try fixture.searchRevision(accountID: secondAccount.id)

        try fixture.store.cacheMailboxes([
            Mailbox(
                id: sharedMailboxID,
                accountID: secondAccount.id,
                name: "Team Sent",
                path: "Destination",
                specialUse: "\\Sent"
            ),
        ])

        XCTAssertEqual(try fixture.text("mailbox_ids", messageID: oldIDs[0]), "")
        XCTAssertEqual(try fixture.text("mailbox_names", messageID: oldIDs[0]), "Legacy")
        XCTAssertEqual(try fixture.scalar("is_inbox", messageID: oldIDs[0]), 0)
        XCTAssertEqual(try fixture.scalar("is_sent", messageID: oldIDs[0]), 0)
        XCTAssertEqual(try fixture.text("mailbox_ids", messageID: newIDs[0]), sharedMailboxID.rawValue)
        XCTAssertEqual(try fixture.text("mailbox_names", messageID: newIDs[0]), "Team Sent")
        XCTAssertEqual(try fixture.scalar("is_inbox", messageID: newIDs[0]), 0)
        XCTAssertEqual(try fixture.scalar("is_sent", messageID: newIDs[0]), 1)
        XCTAssertGreaterThan(try fixture.searchRevision(accountID: fixture.account.id), oldRevision)
        XCTAssertGreaterThan(try fixture.searchRevision(accountID: secondAccount.id), newRevision)
        do {
            _ = try await service.search(
                .init(query: "owner", scope: oldScope, mode: .messages, limit: 1, cursor: oldCursor)
            )
            XCTFail("Expected the displaced mailbox owner's cursor to be stale.")
        } catch {
            XCTAssertEqual(error as? MailSearchError, .staleCursor)
        }
        do {
            _ = try await service.search(
                .init(query: "owner", scope: newScope, mode: .messages, limit: 1, cursor: newCursor)
            )
            XCTFail("Expected the replacement mailbox owner's cursor to be stale.")
        } catch {
            XCTAssertEqual(error as? MailSearchError, .staleCursor)
        }
    }

    func testCachedUIDReplacementRefreshesDisplacedAndNewMessageOwners() async throws {
        let fixture = try CutoverStoreFixture.make(committed: true)
        defer { fixture.removeArtifacts() }
        let replacementID = MessageID("uid-replacement-owner")
        try fixture.store.cacheMessageReliably(
            fixture.message(id: replacementID, subject: "Project UID replacement")
        )
        let service = CoreMailSearchService(store: fixture.store)
        let page = try await service.search(.init(query: "project", mode: .messages, limit: 1))
        let cursor = try XCTUnwrap(page.nextCursor)
        let revision = try fixture.searchRevision(accountID: fixture.account.id)

        try fixture.store.recordCachedUID(
            accountID: fixture.account.id,
            mailboxPath: "INBOX",
            uidValidity: 1,
            uid: 1,
            messageID: replacementID
        )

        XCTAssertEqual(try fixture.text("mailbox_ids"), "")
        XCTAssertEqual(try fixture.text("mailbox_names"), "")
        XCTAssertEqual(try fixture.scalar("is_inbox"), 0)
        XCTAssertEqual(try fixture.text("mailbox_ids", messageID: replacementID), "inbox")
        XCTAssertEqual(try fixture.text("mailbox_names", messageID: replacementID), "Inbox")
        XCTAssertEqual(try fixture.scalar("is_inbox", messageID: replacementID), 1)
        XCTAssertGreaterThan(try fixture.searchRevision(accountID: fixture.account.id), revision)
        do {
            _ = try await service.search(
                .init(query: "project", mode: .messages, limit: 1, cursor: cursor)
            )
            XCTFail("Expected the displaced UID owner's cursor to be stale.")
        } catch {
            XCTAssertEqual(error as? MailSearchError, .staleCursor)
        }
    }

    func testSentMailboxUpsertRefreshesMessagesAtDisplacedAndReplacementPaths() throws {
        let fixture = try CutoverStoreFixture.make()
        defer { fixture.removeArtifacts() }
        let sentMailboxID = MailboxID("mbx_\(fixture.account.id.rawValue)_sent")
        try fixture.store.cacheMailboxes([
            Mailbox(
                id: sentMailboxID,
                accountID: fixture.account.id,
                name: "Legacy Sent",
                path: "LegacySent",
                specialUse: "\\Sent"
            ),
        ])
        let displacedID = MessageID("sent-mailbox-displaced")
        let replacementID = MessageID("sent-mailbox-replacement")
        _ = try fixture.store.commitIncomingMessage(
            fixture.message(id: displacedID, subject: "Displaced Sent owner"),
            metadata: .init(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: fixture.account.id,
            mailboxPath: "LegacySent",
            uidValidity: 1,
            uid: 31,
            notificationEligible: false
        )
        _ = try fixture.store.commitIncomingMessage(
            fixture.message(id: replacementID, subject: "Replacement Sent owner"),
            metadata: .init(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: fixture.account.id,
            mailboxPath: "Sent",
            uidValidity: 1,
            uid: 32,
            notificationEligible: false
        )

        _ = try fixture.store.recordDirectSentMessage(
            draft: fixture.sentDraft(id: "direct-mailbox-replacement"),
            actor: fixture.actor
        )

        XCTAssertEqual(try fixture.text("mailbox_ids", messageID: displacedID), "")
        XCTAssertEqual(try fixture.text("mailbox_names", messageID: displacedID), "LegacySent")
        XCTAssertEqual(try fixture.scalar("is_sent", messageID: displacedID), 0)
        XCTAssertEqual(try fixture.text("mailbox_ids", messageID: replacementID), sentMailboxID.rawValue)
        XCTAssertEqual(try fixture.text("mailbox_names", messageID: replacementID), "Sent")
        XCTAssertEqual(try fixture.scalar("is_sent", messageID: replacementID), 1)
    }

    func testPostMigrationProjectionWriterNeverReadsLegacyMetadataTable() throws {
        let fixture = try CutoverStoreFixture.make()
        defer { fixture.removeArtifacts() }
        let messageID = MessageID("message-after-cutover")
        try fixture.store.databasePool.write { database in
            try database.execute(
                sql: "CREATE TABLE message_search_metadata (message_id TEXT PRIMARY KEY)"
            )
        }

        try fixture.store.cacheMessageReliably(
            fixture.message(id: messageID, subject: "Post-cutover write")
        )

        XCTAssertEqual(try fixture.text("subject", messageID: messageID), "Post-cutover write")
    }

    func testReadFlagAndLabelMutationsRefreshProjectionInsideWrite() throws {
        let fixture = try CutoverStoreFixture.make(committed: true)
        defer { fixture.removeArtifacts() }

        _ = try fixture.store.markSeen(fixture.messageID, seen: true, actor: fixture.actor)
        XCTAssertEqual(try fixture.scalar("is_seen"), 1)

        _ = try fixture.store.addLabel("Delegated", to: fixture.messageID, actor: fixture.actor)
        XCTAssertEqual(try fixture.scalar("is_delegated"), 1)
        XCTAssertEqual(try fixture.ftsMatch("delegated"), [fixture.messageID.rawValue])
        try fixture.assertProjectionParity()
    }

    func testMailboxMoveRefreshesCanonicalMembershipAndProjection() throws {
        let fixture = try CutoverStoreFixture.make(committed: true)
        defer { fixture.removeArtifacts() }

        _ = try fixture.store.moveMessage(fixture.messageID, toMailboxPath: "Archive", actor: fixture.actor)

        XCTAssertEqual(try fixture.membershipPath(), "Archive")
        XCTAssertEqual(try fixture.text("mailbox_names"), "Archive")
        XCTAssertEqual(try fixture.scalar("is_inbox"), 0)
        XCTAssertEqual(try fixture.ftsMatch("archive"), [fixture.messageID.rawValue])
        try fixture.assertProjectionParity()
    }

    func testMailboxMovePreservesUnrelatedMembershipsAndProjectsCanonicalRoles() throws {
        let fixture = try CutoverStoreFixture.make(committed: true)
        defer { fixture.removeArtifacts() }
        try fixture.store.cacheMailboxes([fixture.sentMailbox])
        try fixture.insertMembership(mailboxPath: "Archive", uid: 2)

        _ = try fixture.store.moveMessage(
            fixture.messageID,
            toMailboxPath: "Sent",
            actor: fixture.actor
        )

        XCTAssertEqual(try fixture.membershipPaths(), ["Archive", "Sent"])
        XCTAssertEqual(try fixture.text("mailbox_ids"), "archive sent")
        XCTAssertEqual(try fixture.text("mailbox_names"), "Archive Sent")
        XCTAssertEqual(try fixture.scalar("is_inbox"), 0)
        XCTAssertEqual(try fixture.scalar("is_sent"), 1)
    }

    func testMailboxMoveRemovesOnlySourceWhenDestinationMembershipAlreadyExists() throws {
        let fixture = try CutoverStoreFixture.make(committed: true)
        defer { fixture.removeArtifacts() }
        try fixture.insertMembership(mailboxPath: "Archive", uid: 1)

        _ = try fixture.store.moveMessage(
            fixture.messageID,
            toMailboxPath: "Archive",
            actor: fixture.actor
        )

        XCTAssertEqual(try fixture.membershipPaths(), ["Archive"])
        XCTAssertEqual(try fixture.membershipCount(), 1)
        XCTAssertEqual(try fixture.text("mailbox_ids"), "archive")
        XCTAssertEqual(try fixture.text("mailbox_names"), "Archive")
        XCTAssertEqual(try fixture.scalar("is_inbox"), 0)
    }

    func testMailboxMoveCreatesLocalFallbackWhenCanonicalSourceHasNoMembership() throws {
        let fixture = try CutoverStoreFixture.make()
        defer { fixture.removeArtifacts() }
        try fixture.store.cacheMessageReliably(fixture.message())

        _ = try fixture.store.moveMessage(
            fixture.messageID,
            toMailboxPath: "Archive",
            actor: fixture.actor
        )

        let membership = try fixture.onlyMembership()
        XCTAssertEqual(membership["account_id"] as String?, fixture.account.id.rawValue)
        XCTAssertEqual(membership["mailbox_path"] as String?, "Archive")
        XCTAssertEqual(membership["uid_validity"] as Int?, 0)
        XCTAssertLessThan(try XCTUnwrap(membership["uid"] as Int?), 0)
        XCTAssertEqual(try fixture.text("mailbox_ids"), "archive")
        XCTAssertEqual(try fixture.text("mailbox_names"), "Archive")
    }

    func testAttachmentAndThreadChangesRefreshProjection() throws {
        let fixture = try CutoverStoreFixture.make(committed: true)
        defer { fixture.removeArtifacts() }
        let replacementThread = MailThread(
            id: ThreadID("thread-replacement"),
            accountID: fixture.account.id,
            subjectNormalized: "replacement",
            participantEmails: [EmailAddress("new@example.com")]
        )
        try fixture.store.cacheThread(replacementThread)

        _ = try fixture.commit(
            fixture.message(subject: "Attachment update", threadID: replacementThread.id),
            attachments: ["photo.png", "brief.docx"]
        )

        XCTAssertEqual(try fixture.text("thread_id"), replacementThread.id.rawValue)
        XCTAssertEqual(try fixture.text("filenames"), "brief.docx photo.png")
        XCTAssertEqual(try fixture.scalar("has_attachments"), 1)
        XCTAssertEqual(try fixture.scalar("has_documents"), 1)
        try fixture.assertProjectionParity()
    }

    func testDeleteRefreshesProjectionAndExcludesHit() async throws {
        let fixture = try CutoverStoreFixture.make(committed: true)
        defer { fixture.removeArtifacts() }

        _ = try fixture.store.markDeleted(fixture.messageID, deleted: true, actor: fixture.actor)

        XCTAssertEqual(try fixture.scalar("is_deleted"), 1)
        let response = try await CoreMailSearchService(store: fixture.store).search(
            MailSearchRequest(query: "project", mode: .messages)
        )
        XCTAssertTrue(response.hits.isEmpty)
        try fixture.assertProjectionParity()
    }

    func testCacheMessageProjectionFailureThrowsAndRollsBackCanonicalMutation() throws {
        let fixture = try CutoverStoreFixture.make(committed: true)
        defer { fixture.removeArtifacts() }
        try fixture.store.databasePool.write { database in
            try database.execute(sql: "DROP TABLE mail_search_fts")
        }

        XCTAssertThrowsError(
            try fixture.store.cacheMessage(fixture.message(subject: "Must roll back"))
        )

        XCTAssertEqual(try fixture.canonicalSubject(), "Project launch")
    }

    func testCacheMailboxesProjectionFailureThrowsAndRollsBackCanonicalMailbox() throws {
        let fixture = try CutoverStoreFixture.make(committed: true)
        defer { fixture.removeArtifacts() }
        try fixture.store.databasePool.write { database in
            try database.execute(sql: "DROP TABLE mail_search_fts")
        }

        XCTAssertThrowsError(
            try fixture.store.cacheMailboxes([
                Mailbox(
                    id: MailboxID("inbox"),
                    accountID: fixture.account.id,
                    name: "Renamed Inbox",
                    path: "INBOX",
                    specialUse: "\\Inbox"
                ),
            ])
        )

        XCTAssertEqual(try fixture.mailboxName(id: MailboxID("inbox")), "Inbox")
    }

    func testLocalSentCopyPersistsAtomicallyAndIsMailboxScopedSearchableAfterReopen() async throws {
        let fixture = try CutoverStoreFixture.make()
        defer { fixture.removeArtifacts() }
        let draft = fixture.sentDraft(id: "sent-persisted")
        let requestID = SendRequestID("sent-persisted")

        let sent = try fixture.store.recordSentMessage(
            draft: draft,
            requestID: requestID,
            actor: fixture.actor
        )
        let reopened = try SQLiteMailStore(path: fixture.databaseURL.path)
        try reopened.migrate()
        let membership = try fixture.membershipRow(in: reopened, messageID: sent.id)

        XCTAssertEqual(membership?["account_id"] as String?, fixture.account.id.rawValue)
        XCTAssertEqual(membership?["mailbox_path"] as String?, fixture.account.sentMailbox)
        XCTAssertEqual(membership?["uid_validity"] as Int?, 0)
        XCTAssertLessThan(try XCTUnwrap(membership?["uid"] as Int?), 0)
        XCTAssertEqual(membership?["flags"] as String?, "\\Seen")
        let canonicalAccountID = try await reopened.databasePool.read { database in
            try String.fetchOne(
                database,
                sql: "SELECT account_id FROM messages WHERE id = ?",
                arguments: [sent.id.rawValue]
            )
        }
        XCTAssertEqual(canonicalAccountID, fixture.account.id.rawValue)
        XCTAssertTrue(reopened.auditEntries.contains {
            $0.action == "message.sent_copy" && $0.targetID == sent.id.rawValue
        })

        let attachmentProjection = try fixture.attachmentProjectionRow(in: reopened, messageID: sent.id)
        XCTAssertEqual(attachmentProjection?["filenames"] as String?, "misleading.pdf report")
        XCTAssertEqual(
            attachmentProjection?["attachment_metadata_json"] as String?,
            #"[{"filename":"misleading.pdf","mimeType":"image/png"},{"filename":"report","mimeType":"application/pdf"}]"#
        )
        XCTAssertEqual(attachmentProjection?["has_attachments"] as Int?, 1)
        XCTAssertEqual(attachmentProjection?["has_documents"] as Int?, 1)

        let service = CoreMailSearchService(store: reopened)
        let scope = MailSearchSelectionScope(
            accountIDs: [fixture.account.id],
            mailboxIDs: [MailboxID("mbx_\(fixture.account.id.rawValue)_sent")]
        )
        for query in ["in:sent", "filename:report", "filename:misleading", "has:attachment", "has:document"] {
            let response = try await service.search(
                MailSearchRequest(query: query, scope: scope, mode: .messages)
            )
            XCTAssertEqual(response.hits.map(\.id), [
                MailSearchStableIdentity.message(accountID: fixture.account.id, messageID: sent.id),
            ], query)
        }
    }

    func testLocalSentCopyProjectionFailureRollsBackEveryCanonicalWriteAndThrows() throws {
        let fixture = try CutoverStoreFixture.make()
        defer { fixture.removeArtifacts() }
        let draft = fixture.sentDraft(id: "sent-rollback")
        let requestID = SendRequestID("sent-rollback")
        let expectedMessageID = SQLiteMailStore.sentCopyID(draft)
        try fixture.store.databasePool.write { database in
            try database.execute(sql: "DROP TABLE mail_search_fts")
        }

        XCTAssertThrowsError(
            try fixture.store.recordSentMessage(
                draft: draft,
                requestID: requestID,
                actor: fixture.actor
            )
        )

        let counts = try fixture.store.databasePool.read { database in
            (
                try Int.fetchOne(
                    database,
                    sql: "SELECT count(*) FROM messages WHERE id = ?",
                    arguments: [expectedMessageID.rawValue]
                ) ?? -1,
                try Int.fetchOne(
                    database,
                    sql: "SELECT count(*) FROM mailboxes WHERE special_use = '\\Sent'"
                ) ?? -1,
                try Int.fetchOne(
                    database,
                    sql: "SELECT count(*) FROM mailbox_messages WHERE message_id = ?",
                    arguments: [expectedMessageID.rawValue]
                ) ?? -1,
                try Int.fetchOne(
                    database,
                    sql: "SELECT count(*) FROM audit_entries WHERE target_id = ?",
                    arguments: [expectedMessageID.rawValue]
                ) ?? -1
            )
        }
        XCTAssertEqual(counts.0, 0)
        XCTAssertEqual(counts.1, 0)
        XCTAssertEqual(counts.2, 0)
        XCTAssertEqual(counts.3, 0)
    }

    // MARK: - Bcc on stored messages

    private func bcc(_ fixture: CutoverStoreFixture, _ id: MessageID) throws -> [EmailAddress] {
        // An unsplit store (the migration tests) has no core to read through: its own tables.
        let store = fixture.store
        return try XCTUnwrap(store.coreStorePath == nil ? store.unsplitMessage(id: id) : store.messageSummary(id: id)).bcc
    }

    func testIncomingMailKeepsItsBccAndACopyWithoutOneNeverErasesIt() throws {
        let fixture = try CutoverStoreFixture.make()
        defer { fixture.removeArtifacts() }
        let id = MessageID("bcc-incoming")
        _ = try fixture.store.commitIncomingMessage(
            fixture.message(id: id, subject: "Sent with Bcc"),
            metadata: .init(to: [], cc: [], bcc: [EmailAddress("boss@example.com")], attachments: [], messageIdentifiers: []),
            accountID: fixture.account.id, mailboxPath: "Sent", uidValidity: 1, uid: 40, notificationEligible: false
        )
        XCTAssertEqual(try bcc(fixture, id), [EmailAddress("boss@example.com")])

        _ = try fixture.store.commitIncomingMessage(
            fixture.message(id: id, subject: "Sent with Bcc"),
            metadata: .init(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: fixture.account.id, mailboxPath: "Archive", uidValidity: 1, uid: 41, notificationEligible: false
        )
        XCTAssertEqual(try bcc(fixture, id), [EmailAddress("boss@example.com")], "a copy without the header keeps it")
    }

    func testPlainpostsOwnSentCopyRecordsItsBcc() throws {
        let fixture = try CutoverStoreFixture.make()
        defer { fixture.removeArtifacts() }
        let base = fixture.sentDraft(id: "bcc-send")
        let draft = Draft(
            id: base.id, accountID: base.accountID, from: base.from, to: base.to, cc: [],
            bcc: [EmailAddress("boss@example.com")], subject: base.subject, bodyPlain: base.bodyPlain,
            createdBy: base.createdBy, aiGenerated: false, sourceThreadID: base.sourceThreadID
        )
        let sent = try fixture.store.recordDirectSentMessage(draft: draft, actor: fixture.actor)
        XCTAssertEqual(try bcc(fixture, sent.id), [EmailAddress("boss@example.com")])
    }

    func testACachedMessageKeepsItsBcc() throws {
        let fixture = try CutoverStoreFixture.make()
        defer { fixture.removeArtifacts() }
        let id = MessageID("bcc-cached")
        try fixture.store.cacheMessage(fixture.message(id: id).withBcc([EmailAddress("boss@example.com")]))
        XCTAssertEqual(try bcc(fixture, id), [EmailAddress("boss@example.com")])
    }

    /// A display name in the index ("Big Boss <boss@example.com>") is not three addresses.
    func testTheBccBackfillReadsDisplayNamesAsOneAddress() throws {
        // Re-runs a pre-split migration: an unsplit store (P4-f0).
        let fixture = try CutoverStoreFixture.make(coreStore: .none)
        defer { fixture.removeArtifacts() }
        let id = MessageID("bcc-display")
        _ = try fixture.store.commitIncomingMessage(
            fixture.message(id: id, subject: "Old sent mail"),
            metadata: .init(
                to: [], cc: [], bcc: [EmailAddress("Big Boss <boss@example.com>"), EmailAddress("ann@example.com")],
                attachments: [], messageIdentifiers: []
            ),
            accountID: fixture.account.id, mailboxPath: "Sent", uidValidity: 1, uid: 43, notificationEligible: false
        )
        try fixture.store.databasePool.write { database in
            try database.execute(sql: "UPDATE messages SET bcc_emails = '' WHERE id = ?", arguments: [id.rawValue])
            try database.execute(sql: "DELETE FROM grdb_migrations WHERE identifier = 'v78-message-bcc'")
        }

        try fixture.store.migrate()

        XCTAssertEqual(Set(try bcc(fixture, id)), [EmailAddress("boss@example.com"), EmailAddress("ann@example.com")])
    }

    /// v78 fills the Bcc of messages stored before it from the search index, which kept it.
    func testTheBccMigrationBackfillsFromTheSearchIndex() throws {
        // Re-runs a pre-split migration: an unsplit store (P4-f0).
        let fixture = try CutoverStoreFixture.make(coreStore: .none)
        defer { fixture.removeArtifacts() }
        let id = MessageID("bcc-backfill")
        _ = try fixture.store.commitIncomingMessage(
            fixture.message(id: id, subject: "Old sent mail"),
            metadata: .init(
                to: [], cc: [], bcc: [EmailAddress("boss@example.com"), EmailAddress("ann@example.com")],
                attachments: [], messageIdentifiers: []
            ),
            accountID: fixture.account.id, mailboxPath: "Sent", uidValidity: 1, uid: 42, notificationEligible: false
        )
        try fixture.store.databasePool.write { database in
            try database.execute(sql: "UPDATE messages SET bcc_emails = '' WHERE id = ?", arguments: [id.rawValue])
            try database.execute(sql: "DELETE FROM grdb_migrations WHERE identifier = 'v78-message-bcc'")
        }

        try fixture.store.migrate()

        XCTAssertEqual(Set(try bcc(fixture, id)), [EmailAddress("boss@example.com"), EmailAddress("ann@example.com")])
    }
}

private final class CutoverStoreFixture {
    let store: SQLiteMailStore
    let databaseURL: URL
    let account = Account(
        id: AccountID("account"),
        displayName: "Personal",
        email: EmailAddress("me@example.com"),
        imapHost: "imap.example.com",
        smtpHost: "smtp.example.com"
    )
    let messageID = MessageID("message-1")
    let threadID = ThreadID("thread-1")
    let actor = Actor(
        id: "user",
        kind: .user,
        displayName: "User",
        permissions: .guiUser
    )

    private init(store: SQLiteMailStore, databaseURL: URL) {
        self.store = store
        self.databaseURL = databaseURL
    }

    static func make(committed: Bool = false, coreStore: SQLiteMailStore.CoreStoreAttachment = .automatic) throws -> CutoverStoreFixture {
        let databaseURL = SQLiteTestFiles.databaseURL("mail-search-cutover")
        let fixture = CutoverStoreFixture(
            store: try SQLiteMailStore(path: databaseURL.path, coreStore: coreStore),
            databaseURL: databaseURL
        )
        try fixture.store.migrate()
        try fixture.store.cacheAccounts([fixture.account])
        try fixture.store.cacheMailboxes([
            Mailbox(
                id: MailboxID("inbox"),
                accountID: fixture.account.id,
                name: "Inbox",
                path: "INBOX",
                specialUse: "\\Inbox"
            ),
            Mailbox(
                id: MailboxID("archive"),
                accountID: fixture.account.id,
                name: "Archive",
                path: "Archive",
                specialUse: nil
            ),
        ])
        try fixture.store.cacheThread(MailThread(
            id: fixture.threadID,
            accountID: fixture.account.id,
            subjectNormalized: "project launch",
            participantEmails: [EmailAddress("alex@example.com")]
        ))
        if committed { _ = try fixture.commit(fixture.message()) }
        return fixture
    }

    func message(
        id: MessageID? = nil,
        subject: String = "Project launch",
        threadID: ThreadID? = nil,
        preview: String = "Project body",
        body: String = "Project body",
        bodyHTML: String? = nil
    ) -> MessageSummary {
        MessageSummary(
            id: id ?? messageID,
            threadID: threadID ?? self.threadID,
            from: EmailAddress("alex@example.com"),
            fromDisplayName: "Alex",
            subject: subject,
            preview: preview,
            smartCategory: .personal,
            labels: [],
            isSeen: false,
            mailboxPath: "INBOX",
            isDeleted: false,
            body: body,
            bodyHTML: bodyHTML,
            sentAt: Date(timeIntervalSince1970: 1_720_000_000),
            to: [account.email]
        )
    }

    func sentDraft(id: String) -> Draft {
        Draft(
            id: DraftID(id),
            accountID: account.id,
            from: account.email,
            to: [EmailAddress("recipient@example.com")],
            cc: [],
            bcc: [],
            subject: "Sent project",
            bodyPlain: "The sent project body.",
            createdBy: actor.id,
            aiGenerated: false,
            sourceThreadID: threadID,
            attachments: [
                DraftAttachment(
                    id: "report",
                    filename: "report",
                    mimeType: "application/pdf",
                    data: Data("report".utf8)
                ),
                DraftAttachment(
                    id: "photo",
                    filename: "misleading.pdf",
                    mimeType: "image/png",
                    data: Data("photo".utf8)
                ),
            ]
        )
    }

    var sentMailbox: Mailbox {
        Mailbox(
            id: MailboxID("sent"),
            accountID: account.id,
            name: "Sent",
            path: "Sent",
            specialUse: "\\Sent"
        )
    }

    @discardableResult
    func commit(
        _ message: MessageSummary,
        attachments: [String] = []
    ) throws -> IncomingMessageCommitResult {
        try store.commitIncomingMessage(
            message,
            metadata: .init(
                to: message.to,
                cc: message.cc,
                bcc: [],
                attachments: attachments.map {
                    .init(filename: $0, mimeType: nil)
                },
                messageIdentifiers: ["<project@example.com>"]
            ),
            accountID: account.id,
            mailboxPath: "INBOX",
            uidValidity: 1,
            uid: message.id == messageID ? 1 : 2,
            notificationEligible: false
        )
    }

    func scalar(_ column: String, messageID: MessageID? = nil) throws -> Int {
        try store.databasePool.read { database in
            try Int.fetchOne(
                database,
                sql: "SELECT \(column) FROM mail_search_documents WHERE message_id = ?",
                arguments: [(messageID ?? self.messageID).rawValue]
            ) ?? -1
        }
    }

    func scalarSQL(_ sql: String) throws -> Int {
        try store.databasePool.read { try Int.fetchOne($0, sql: sql) ?? -1 }
    }

    func searchRevision(accountID: AccountID) throws -> Int64 {
        try store.databasePool.read { database in
            try Int64.fetchOne(
                database,
                sql: "SELECT revision FROM mail_search_state WHERE account_id = ?",
                arguments: [accountID.rawValue]
            ) ?? -1
        }
    }

    func text(_ column: String, messageID: MessageID? = nil) throws -> String {
        try store.databasePool.read { database in
            try String.fetchOne(
                database,
                sql: "SELECT \(column) FROM mail_search_documents WHERE message_id = ?",
                arguments: [(messageID ?? self.messageID).rawValue]
            ) ?? ""
        }
    }

    func ftsMatch(_ query: String) throws -> [String] {
        try store.databasePool.read { database in
            try String.fetchAll(
                database,
                sql: """
                    SELECT d.message_id
                    FROM mail_search_fts f
                    JOIN mail_search_documents d ON d.rowid = f.rowid
                    WHERE mail_search_fts MATCH ?
                    ORDER BY d.message_id
                    """,
                arguments: [query]
            )
        }
    }

    func mailboxName(id: MailboxID) throws -> String {
        try store.databasePool.read { database in
            try String.fetchOne(
                database,
                sql: "SELECT name FROM mailboxes WHERE id = ?",
                arguments: [id.rawValue]
            ) ?? ""
        }
    }

    func membershipPath() throws -> String {
        try store.databasePool.read { database in
            try String.fetchOne(
                database,
                sql: "SELECT mailbox_path FROM mailbox_messages WHERE message_id = ?",
                arguments: [messageID.rawValue]
            ) ?? ""
        }
    }

    func membershipPaths() throws -> [String] {
        try store.databasePool.read { database in
            try String.fetchAll(
                database,
                sql: """
                    SELECT mailbox_path FROM mailbox_messages
                    WHERE message_id = ? ORDER BY mailbox_path COLLATE NOCASE
                    """,
                arguments: [messageID.rawValue]
            )
        }
    }

    func membershipCount() throws -> Int {
        try store.databasePool.read { database in
            try Int.fetchOne(
                database,
                sql: "SELECT count(*) FROM mailbox_messages WHERE message_id = ?",
                arguments: [messageID.rawValue]
            ) ?? -1
        }
    }

    func onlyMembership() throws -> Row {
        try store.databasePool.read { database in
            try XCTUnwrap(Row.fetchOne(
                database,
                sql: """
                    SELECT account_id, mailbox_path, uid_validity, uid
                    FROM mailbox_messages WHERE message_id = ?
                    """,
                arguments: [messageID.rawValue]
            ))
        }
    }

    // Kept as a plain (non-async) throws helper so `Row.fetchOne` always resolves
    // to DatabasePool's synchronous `read` overload, even when called from an
    // `async` test — Row is not Sendable, so the async overload isn't usable here.
    func membershipRow(in targetStore: SQLiteMailStore, messageID: MessageID) throws -> Row? {
        try targetStore.databasePool.read { database in
            try Row.fetchOne(
                database,
                sql: """
                    SELECT account_id, mailbox_path, uid_validity, uid, flags
                    FROM mailbox_messages WHERE message_id = ?
                    """,
                arguments: [messageID.rawValue]
            )
        }
    }

    // See `membershipRow(in:messageID:)` for why this stays a non-async helper.
    func attachmentProjectionRow(in targetStore: SQLiteMailStore, messageID: MessageID) throws -> Row? {
        try targetStore.databasePool.read { database in
            try Row.fetchOne(
                database,
                sql: """
                    SELECT filenames, attachment_metadata_json, has_attachments, has_documents
                    FROM mail_search_documents WHERE message_id = ?
                    """,
                arguments: [messageID.rawValue]
            )
        }
    }

    func insertMembership(mailboxPath: String, uid: Int) throws {
        try store.databasePool.write { database in
            try database.execute(
                sql: """
                    INSERT INTO mailbox_messages (
                        account_id, mailbox_path, uid_validity, uid, message_id
                    ) VALUES (?, ?, 1, ?, ?)
                    """,
                arguments: [account.id.rawValue, mailboxPath, uid, messageID.rawValue]
            )
            try SQLiteMailSearchProjectionWriter.refresh(
                messageID: messageID,
                database: database
            )
        }
    }

    func canonicalSubject() throws -> String {
        try store.databasePool.read { database in
            try String.fetchOne(
                database,
                sql: "SELECT subject FROM messages WHERE id = ?",
                arguments: [messageID.rawValue]
            ) ?? ""
        }
    }

    func tableExists(_ name: String) throws -> Bool {
        try store.databasePool.read { try $0.tableExists(name) }
    }

    func assertProjectionParity() throws {
        let counts = try store.databasePool.read { database in
            (
                try Int.fetchOne(database, sql: "SELECT count(*) FROM mail_search_documents") ?? -1,
                try Int.fetchOne(database, sql: "SELECT count(*) FROM mail_search_fts_docsize") ?? -1
            )
        }
        XCTAssertEqual(counts.0, counts.1)
    }

    func removeArtifacts() {
        FileManager.default.removeSQLiteDatabase(at: databaseURL)
        try? FileManager.default.removeItem(at: URL(fileURLWithPath: databaseURL.path + "-shm"))
        try? FileManager.default.removeItem(at: URL(fileURLWithPath: databaseURL.path + "-wal"))
    }
}
