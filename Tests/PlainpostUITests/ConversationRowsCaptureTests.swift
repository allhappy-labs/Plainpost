import Foundation
import PlainpostTestSupport
import XCTest
@testable import PlainpostCore
@testable import PlainpostUI

/// Captures what the apps show today for a mailbox list: `MessageRowModel.threadedRows`, the Swift grouping that
/// turns a page of messages into conversation rows (`InboxProjectionRepository`). The client-runtime design (section 4,
/// slice C1) moves that grouping into the Go core, so these are its vectors first: the rows the core must answer match
/// what this answers now. The cases are `Protocol/core-api-v1/fixtures/calls-pages.json`'s that carry `seed.messages`;
/// the core can't answer them yet, so they are pending there for the call readers and this test reads them itself.
///
/// - A case with `expect.result.rows`: the seeded messages, in list order, give exactly those rows.
/// - A case with `expect.result.pages` (`pageThrough`): the pages' row IDs, joined, are the unpaged rows' IDs, every
///   page but the last holds `query.limit` rows, and the last holds 1…limit (an exact fit has no empty page after it).
///
/// To refresh a case's rows after a deliberate change to `threadedRows`, run with `PLAINPOST_PAGES_CAPTURE=<file>`: the
/// test writes `{caseID: rows}` there instead of comparing, and the fixture's generator merges it in. The row members
/// are `MessageRowModel`'s, without its date label (it depends on the clock), actions and wait flag.
final class ConversationRowsCaptureTests: XCTestCase {
    private struct WireMessage: Decodable {
        let id: String
        let threadID: String?
        let from: String
        let fromDisplayName: String?
        let subject: String
        let preview: String
        let smartCategory: String
        let smartPriority: String
        let smartRequiresAction: Bool
        let smartConfidence: Double?
        let labels: [String]
        let isSeen: Bool
        let isFlagged: Bool
        let mailboxPath: String
        let isDeleted: Bool
        let sentAt: Double?
        let accountID: String?
        let returnedReminderAt: Double?

        var message: MailboxListMessage {
            MailboxListMessage(
                id: MessageID(id), threadID: threadID.map { ThreadID($0) }, from: EmailAddress(from),
                fromDisplayName: fromDisplayName, subject: subject, preview: preview,
                smartCategory: SmartCategory(rawValue: smartCategory) ?? .unknown,
                smartPriority: SmartPriority(rawValue: smartPriority) ?? .normal,
                smartRequiresAction: smartRequiresAction, smartConfidence: smartConfidence, labels: labels,
                isSeen: isSeen, mailboxPath: mailboxPath, isDeleted: isDeleted,
                sentAt: sentAt.map { Date(timeIntervalSince1970: $0) }, accountID: accountID.map { AccountID($0) },
                isFlagged: isFlagged, returnedReminderAt: returnedReminderAt.map { Date(timeIntervalSince1970: $0) })
        }
    }

    private struct Query: Decodable {
        let list: String
        let splitID: String?
        let limit: Int
    }

    private struct Input: Decodable {
        struct Wrapper: Decodable {
            struct Seed: Decodable {
                let messages: [WireMessage]?
                /// Windowed accounts (scroll past the window): their lists leave rows below the edge out.
                let olderMail: [OlderMailSeed]?
            }
            struct OlderMailSeed: Decodable { let accountID: String }
            struct Request: Decodable {
                let query: Query?
                /// `MailboxRows.grouping` (#97): absent or `conversation` is `threadedRows`.
                let grouping: String?
            }
            let seed: Seed?
            let request: Request?
            let pageThrough: Bool?
        }
        let request: Wrapper
    }

    /// One conversation row as a vector writes it. Optional members are left out when absent.
    private struct Row: Codable, Equatable {
        var id: String
        var threadID: String?
        var accountID: String?
        var sender: String
        var senderDisplayName: String?
        var subject: String
        var preview: String
        var category: String
        var smartPriority: String
        var requiresAction: Bool
        var smartConfidence: Double?
        var isUnread: Bool
        var isPinned: Bool
        var hasEffectiveLabels: Bool
        var labelTitles: [String]
        var sentAt: Double?
        var isFlagged: Bool
        var returnedReminderAt: Double?
        var threadMessageCount: Int

        init(_ row: MessageRowModel) {
            id = row.id
            threadID = row.threadID
            accountID = row.accountID?.rawValue
            sender = row.sender
            senderDisplayName = row.senderDisplayName
            subject = row.subject
            preview = row.preview
            category = row.category.rawValue
            smartPriority = row.smartPriority.rawValue
            requiresAction = row.requiresAction
            smartConfidence = row.smartConfidence
            isUnread = row.isUnread
            isPinned = row.isPinned
            hasEffectiveLabels = row.hasEffectiveLabels
            labelTitles = row.labelTitles
            sentAt = row.sentAt?.timeIntervalSince1970
            isFlagged = row.isFlagged
            returnedReminderAt = row.returnedReminderAt?.timeIntervalSince1970
            threadMessageCount = row.threadMessageCount
        }
    }

    private struct Expect: Decodable {
        struct Result: Decodable {
            let rows: [Row]?
            let pages: [[String]]?
        }
        let result: Result?
    }

    func testThreadedRowsMatchTheCapturedConversationRows() throws {
        let vectors = try ProtocolVectors.load(family: "core-api-v1", file: "calls-pages.json")
        let capturePath = ProcessInfo.processInfo.environment["PLAINPOST_PAGES_CAPTURE"]
        var captured: [String: [Row]] = [:]
        var checked = 0
        for vector in vectors.cases {
            let input = try vector.decodeInput(Input.self)
            guard let messages = input.request.seed?.messages else { continue }
            let query = try XCTUnwrap(input.request.request?.query, "[\(vector.id)] a seeded case needs a query")
            // A label, muted or contact row is its conversation's newest matching message (C3, P1), not `threadedRows`
            // of the seed: the call readers check those cases against the core.
            if ["label", "muted", "contact"].contains(query.list) { continue }
            // A windowed account's list ends at its edge (the core's cut, phase 2): the call readers check those.
            if input.request.seed?.olderMail?.isEmpty == false { continue }
            // A row by message or by newest (#97: Sent, a folder, Starred) is one message alone, not `threadedRows`.
            if let grouping = input.request.request?.grouping, grouping != "conversation" { continue }
            // The repository's rule: only the Important split lists returned reminders first.
            let rows = MessageRowModel.threadedRows(
                pinningReturnedReminders: query.splitID == "important", from: messages.map(\.message)
            ).map(Row.init)
            captured[vector.id] = rows
            if capturePath != nil { continue }
            let expect = try vector.decodeExpect(Expect.self)
            if let wanted = expect.result?.rows {
                XCTAssertEqual(rows, wanted, "[\(vector.id)] rows")
                checked += 1
            } else if let pages = expect.result?.pages {
                XCTAssertEqual(pages.flatMap { $0 }, rows.map(\.id), "[\(vector.id)] the pages joined are the unpaged rows")
                XCTAssertTrue(input.request.pageThrough == true, "[\(vector.id)] a paged case is pageThrough")
                for (index, page) in pages.enumerated() {
                    let isLast = index == pages.count - 1
                    if isLast { XCTAssertTrue((1...query.limit).contains(page.count), "[\(vector.id)] the last page") }
                    else { XCTAssertEqual(page.count, query.limit, "[\(vector.id)] page \(index + 1) is full") }
                }
                checked += 1
            }
        }
        if let path = capturePath {
            let encoder = JSONEncoder()
            encoder.outputFormatting = [.sortedKeys, .prettyPrinted]
            try encoder.encode(captured).write(to: URL(fileURLWithPath: path))
            return
        }
        XCTAssertGreaterThanOrEqual(checked, 12, "the rows and paged cases of calls-pages.json")
    }

    /// The grouping facts the rows vectors pin, stated once without a fixture: a conversation is one row whichever way
    /// its messages are listed, so the rows of a page don't depend on the order the store returned them in, except for
    /// the order of labels (the list's order) and of ties.
    func testRowsDoNotDependOnTheListOrderBeyondLabels() throws {
        let vectors = try ProtocolVectors.load(family: "core-api-v1", file: "calls-pages.json")
        let vector = try XCTUnwrap(vectors.cases.first { $0.id == "pages-keyset-pages-concatenate-to-the-unpaged-list" })
        let messages = try XCTUnwrap(try vector.decodeInput(Input.self).request.seed?.messages).map(\.message)
        let forward = MessageRowModel.threadedRows(from: messages).map(Row.init)
        let backward = MessageRowModel.threadedRows(from: messages.reversed()).map(Row.init)
        XCTAssertEqual(forward, backward)
    }
}
