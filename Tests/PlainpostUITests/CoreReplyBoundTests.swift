import Foundation
@testable import PlainpostAI
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostCoreTestSupport
import PlainpostDB
import PlainpostNodeSeeding
import PlainpostProtocolTypes
import PlainpostTestSupport
@testable import PlainpostUI
import XCTest

/// #91 (AR-13 P3): the largest replies the iPhone reads from its core, on a large store shaped like a real phone's
/// mail: newsletters with marketing HTML, personal mail, a long conversation with quoted history and a few very large
/// HTML messages. Each reader runs as the app runs it (Ask Mail's list and answer reads, a thread summary's and the
/// agent's conversation read, the conversation open, a list page, search, the AI's whole-message and Smart Inbox
/// reads); the test records the largest reply per request, prints them and fails if any reader is refused under the
/// iPhone's bound (`PlainpostCoreRuntime.iPhoneMaxReplyBytes`, 32 MiB), which its reader core runs with on the Mac
/// too. Run on the iOS simulator (`Scripts/test-shared-ios.sh`), the same core answers as on the Mac. The numbers
/// before and after the budgeted body reads (issue 91) are in docs/plans/2026-11-21-core-api-cursors-design.md, P3.
final class CoreReplyBoundTests: XCTestCase {
    private static let account = Account(
        id: AccountID("acc_reply_bound"), displayName: "Reader", email: EmailAddress("reader@example.test"),
        imapHost: "imap.example.test", smtpHost: "smtp.example.test"
    )
    private static let newsletters = 300
    private static let personal = 600
    private static let conversation = 150
    private static let oversized = 4

    private var databaseURL: URL!

    override func setUp() {
        databaseURL = SQLiteTestFiles.databaseURL("core-reply-bound")
    }

    override func tearDown() {
        FileManager.default.removeSQLiteDatabase(at: databaseURL)
    }

    /// Marketing HTML as newsletters send it: nested tables with inline styles, about `bytes` long.
    private static func newsletterHTML(_ index: Int, bytes: Int) -> String {
        let block = """
        <tr><td style="padding:16px 24px;font-family:Helvetica,Arial,sans-serif;font-size:15px;line-height:22px;color:#333333;">\
        <table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0"><tr>\
        <td width="120" valign="top"><a href="https://news.example/item/\(index)?utm_source=newsletter&amp;utm_medium=email">\
        <img src="https://cdn.news.example/img/\(index).jpg" width="120" height="80" alt="Offer \(index)" style="display:block;border:0;"></a></td>\
        <td style="padding-left:12px;"><h3 style="margin:0 0 6px 0;font-size:17px;">This week's offer &amp; picks</h3>\
        <p style="margin:0;">Save on everything you love — limited time only. Shop the collection &gt; and see what's new.</p></td>\
        </tr></table></td></tr>
        """
        var html = "<!DOCTYPE html><html><head><meta charset=\"utf-8\"><style>body{margin:0}</style></head><body><table width=\"100%\">"
        while html.utf8.count < bytes { html += block }
        return html + "</table></body></html>"
    }

    private func seededStore() throws -> (SQLiteMailStore, conversationLast: MessageID) {
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        try store.cacheAccounts([Self.account])
        _ = try store.replaceMailSource(
            AccountMailSource(accountID: Self.account.id, kind: .direct, mode: nil, nodeID: nil, logicalMailboxID: nil,
                              providerIdentity: nil, generation: 1),
            expectedGeneration: 0
        )
        let base = Date(timeIntervalSince1970: 1_790_000_000)
        // Committed as a sync commits mail: the message, its INBOX copy and its search metadata.
        func cache(_ id: String, thread: String, from: String, subject: String, body: String, html: String?, category: SmartCategory,
                   at offset: Int) throws {
            _ = try store.commitIncomingMessage(
                MessageSummary(
                    id: MessageID(id), threadID: ThreadID(thread), from: EmailAddress(from), subject: subject,
                    preview: String(body.prefix(200)), body: body, bodyHTML: html, smartCategory: category,
                    sentAt: base.addingTimeInterval(Double(offset) * 60)),
                metadata: IncomingMessageSearchMetadata(to: [Self.account.email], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
                attachments: [], accountID: Self.account.id, mailboxPath: "INBOX", uidValidity: 1, uid: offset,
                notificationEligible: false)
        }
        func thread(_ id: String, subject: String) throws {
            try store.cacheThread(MailThread(id: ThreadID(id), accountID: Self.account.id, subjectNormalized: subject.lowercased(),
                                             participantEmails: [Self.account.email]))
        }
        var offset = 0
        for index in 0 ..< Self.newsletters {
            offset += 1
            try thread("thr_news_\(index)", subject: "Weekly offer \(index)")
            try cache("msg_news_\(String(format: "%04d", index))", thread: "thr_news_\(index)", from: "news\(index % 20)@shop.example",
                      subject: "Weekly offer \(index): newsletter picks", body: String(repeating: "Save on everything you love. ", count: 140),
                      html: Self.newsletterHTML(index, bytes: 90_000), category: .newsletter, at: offset)
        }
        for index in 0 ..< Self.personal {
            offset += 1
            try thread("thr_personal_\(index)", subject: "Plans \(index)")
            try cache("msg_personal_\(String(format: "%04d", index))", thread: "thr_personal_\(index)", from: "friend\(index % 50)@example.test",
                      subject: "Plans \(index)", body: String(repeating: "Are we still on for the offer we talked about? ", count: 60),
                      html: nil, category: .personal, at: offset)
        }
        // A long conversation whose replies quote the history, as mail clients do (up to ~40 KB of text each).
        try thread("thr_long", subject: "Project kickoff")
        var history = ""
        var last = MessageID("")
        for index in 0 ..< Self.conversation {
            offset += 1
            let reply = "Reply \(index): " + String(repeating: "Thanks, the offer and the timeline look right to me. ", count: 12)
            history = String((reply + "\n\n> " + history.replacingOccurrences(of: "\n", with: "\n> ")).prefix(40_000))
            last = MessageID("msg_long_\(String(format: "%04d", index))")
            try cache(last.rawValue, thread: "thr_long", from: index.isMultiple(of: 2) ? "maria@northwind.example" : Self.account.email.rawValue,
                      subject: index == 0 ? "Project kickoff" : "Re: Project kickoff", body: history,
                      html: "<div dir=\"ltr\">" + history.replacingOccurrences(of: "\n", with: "<br>") + "</div>", category: .personal, at: offset)
        }
        // A few newsletters with an inline image in the HTML (a data: URI), about 1.5 MB each.
        for index in 0 ..< Self.oversized {
            offset += 1
            try thread("thr_big_\(index)", subject: "Big offer \(index)")
            let image = "<img src=\"data:image/png;base64," + String(repeating: "iVBORw0KGgoAAAANSUhEUgAA", count: 62_500) + "\">"
            try cache("msg_big_\(index)", thread: "thr_big_\(index)", from: "promo@shop.example", subject: "Big offer \(index) newsletter",
                      body: "See the offer in your browser.", html: Self.newsletterHTML(index, bytes: 20_000) + image,
                      category: .newsletter, at: offset)
        }
        return (store, last)
    }

    /// The iPhone's core runs under a 32 MiB reply bound; the Mac's keeps the core's default.
    func testTheIPhoneCoreRunsUnderA32MiBReplyBound() {
        XCTAssertEqual(PlainpostCoreRuntime.iPhoneMaxReplyBytes, 32 * 1_048_576)
        #if os(iOS)
        XCTAssertEqual(PlainpostCoreRuntime.platformMaxReplyBytes, 32 * 1_048_576)
        #else
        XCTAssertNil(PlainpostCoreRuntime.platformMaxReplyBytes)
        #endif
        XCTAssertEqual(PlainpostCoreRuntime.startForTesting().configuration.maxReplyBytes, PlainpostCoreRuntime.platformMaxReplyBytes)
    }

    func testTheLargestRepliesTheIPhoneReads() async throws {
        let (store, conversationLast) = try seededStore()
        // The store reads through a reader core with the iPhone's bound, on either platform.
        let coreFile = URL(fileURLWithPath: try XCTUnwrap(store.coreStorePath))
        let bounded = try PlainpostCore(configuration: .init(
            dataDirectory: coreFile.deletingLastPathComponent(), role: .reader,
            maxReplyBytes: PlainpostCoreRuntime.iPhoneMaxReplyBytes
        ))
        CoreMailStoreReaders.install(CoreMailStoreReader(core: bounded), forCoreFile: coreFile)
        let recorder = try CoreRequestRecorder.install(on: store)
        defer {
            recorder.uninstall()
            bounded.close()
        }

        // Ask Mail: the list intent's filtered read (up to 1000 rows, no bodies), the same read with whole bodies (the
        // writing style's and the cards' reads, in budgeted pages), the answer intent's ranked search.
        _ = try store.filteredMailMessages(.init(categories: [.newsletter]), accountID: nil, limit: 1_000, bodies: false)
        _ = try store.filteredMailMessages(.none, accountID: nil, limit: 1_000, bodies: false)
        _ = try store.filteredMailMessages(.none, accountID: nil, limit: 1_000)
        _ = try store.rankedMailSearch(MailKnowledgeQuery(text: "newsletter offer", limit: 32))
        // A thread summary's and the agent's ReadThread conversation read; the AI's header and whole-message reads.
        let last = try XCTUnwrap(try store.wholeMessages(ids: [conversationLast]).first)
        _ = try store.conversationMessages(conversationKey: MailThreading.listGroupKey(for: last), accountID: nil)
        let headers = try store.messagesWithoutBodies(accountID: nil)
        _ = try store.wholeMessages(ids: headers.map(\.id))
        _ = try await SmartInboxRecategorizationService(provider: DeterministicAIProvider(), store: store).recategorizeMessages()
        // The conversation open (C2), a list page, search.
        let client = try store.coreReads()
        let opened = try client.openConversation(messageID: conversationLast, scope: .all)
        XCTAssertEqual(opened.messages.count, Self.conversation)
        _ = try client.mailboxRows(CoreReadClient.inboxQuery(accounts: .all, query: "", limit: 200), after: nil)
        _ = try await CoreMailSearchService(store: store).search(MailSearchRequest(query: "offer", limit: MailSearchRequest.maximumLimit))

        let replies = recorder.largestReplies.sorted { $0.value > $1.value }
        print("CoreReplyBoundTests largest replies (bytes):")
        for (request, bytes) in replies {
            print(String(format: "  %10d  %6.2f MiB  %@", bytes, Double(bytes) / 1_048_576, request))
        }
        print("CoreReplyBoundTests failures: \(recorder.failedReplies)")
        XCTAssertEqual(recorder.failedReplies, [:])
        for (request, bytes) in replies {
            XCTAssertLessThan(bytes, PlainpostCoreRuntime.iPhoneMaxReplyBytes, request)
        }
    }
}
