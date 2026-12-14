import Foundation
import PlainpostCore
@testable import PlainpostDB
import PlainpostTestSupport
import XCTest

/// Reads Protocol/message-identity-v1 (all but node-mirror-v1.json, which PlainpostNodeMailModeTests'
/// `NodeMirrorIdentityVectorTests` reads): the message IDs `MailMessageIdentity` gives a synced message, the mailbox IDs of
/// `accountMailboxes`, the sent-copy IDs `SQLiteMailStore.recordSentMessage`/`recordDirectSentMessage` store (through a
/// real store), and `MailThreading`'s normalised subjects. The Go twins are
/// Services/PlainpostGo/core/mail/identity/vector_test.go and core/policy/threading/vector_test.go. thread-ids-v1.json
/// is Go only since P5-h2: Swift no longer computes thread IDs.
final class MessageIdentityVectorTests: XCTestCase {
    private static let family = "message-identity-v1"

    private struct IDInput: Decodable {
        let op: String
        let accountID: String?
        let rfcMessageID: String?
        let mailboxPath: String?
        let uidValidity: Int?
        let uid: Int?
        let requestID: String?
        let draftID: String?
        let listedPaths: [String]?
    }

    private struct SubjectInput: Decodable {
        let subject: String
    }

    func testVectorMessageIDs() throws {
        try run("message-ids-v1.json") { vector in
            let input = try vector.decodeInput(IDInput.self)
            return .object(["id": .string(try Self.id(input))])
        }
    }

    func testVectorNormalizedSubjects() throws {
        try run("normalized-subject-v1.json") { vector in
            let input = try vector.decodeInput(SubjectInput.self)
            return .object(["normalizedSubject": .string(MailThreading.normalizedSubject(input.subject))])
        }
    }

    private func run(_ file: String, _ body: @escaping (ProtocolVectorCase) throws -> ProtocolJSON) throws {
        let result = try ProtocolVectors.forEachCase(family: Self.family, file: file) { vector in
            try SwiftCapturedVectors.check(try body(vector), vector, family: Self.family, file: file)
        }
        XCTAssertGreaterThan(result.ran, 0)
        print("\(Self.family)/\(file): \(result.ran) case(s) run, \(result.skipped) pending skipped \(result.pendingIDs)")
    }

    private static func id(_ input: IDInput) throws -> String {
        func need<T>(_ value: T?, _ name: String) throws -> T {
            guard let value else { throw SwiftCapturedVectors.Unreadable(description: "op \(input.op) needs \(name)") }
            return value
        }
        switch input.op {
        case "canonical":
            return MailMessageIdentity.canonicalMessageID(
                accountID: AccountID(try need(input.accountID, "accountID")),
                rfcMessageID: try need(input.rfcMessageID, "rfcMessageID")
            )
        case "local":
            return MailMessageIdentity.localMessageID(
                accountID: AccountID(try need(input.accountID, "accountID")),
                mailboxPath: try need(input.mailboxPath, "mailboxPath"),
                uidValidity: try need(input.uidValidity, "uidValidity"), uid: try need(input.uid, "uid"),
                listedPaths: input.listedPaths
            )
        case "mailbox":
            let accountID = AccountID(try need(input.accountID, "accountID"))
            let path = try need(input.mailboxPath, "mailboxPath")
            // The whole listing (PRV-5) when the case gives one, plus the path; the path's row is the one whose exact
            // bytes match (Swift's == would match an NFD spelling too).
            let paths = (input.listedPaths ?? []) + [path]
            let listed = paths.map { Mailbox(id: MailboxID("listed"), accountID: accountID, name: $0, path: $0, specialUse: nil) }
            let rows = MailMessageIdentity.accountMailboxes(listed, accountID: accountID)
            guard let row = rows.first(where: { $0.path.utf8.elementsEqual(path.utf8) }) else {
                throw SwiftCapturedVectors.Unreadable(description: "no row for \(path)")
            }
            return row.id.rawValue
        case "sent", "directSent":
            return try sentID(
                accountID: AccountID(try need(input.accountID, "accountID")),
                requestID: input.op == "sent" ? try need(input.requestID, "requestID") : nil,
                draftID: try need(input.draftID, "draftID")
            )
        default:
            throw SwiftCapturedVectors.Unreadable(description: "unknown op \(input.op)")
        }
    }

    /// The ID a real store gives the sent copy.
    private static func sentID(accountID: AccountID, requestID: String?, draftID: String) throws -> String {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("message-identity-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let store = try SQLiteMailStore(path: directory.appendingPathComponent("mail.sqlite").path)
        try store.migrate()
        let account = Account(
            id: accountID, displayName: "Me", email: EmailAddress("me@example.com"),
            imapHost: "imap.example.com", smtpHost: "smtp.example.com"
        )
        try store.cacheAccounts([account])
        let draft = Draft(
            id: DraftID(draftID), accountID: accountID, from: account.email, to: [EmailAddress("you@example.com")],
            cc: [], bcc: [], subject: "Sent", bodyPlain: "Body", createdBy: "user", aiGenerated: false,
            sourceThreadID: nil
        )
        let actor = Actor(id: "user", kind: .user, displayName: "User", permissions: .guiUser)
        let sent = if let requestID {
            try store.recordSentMessage(draft: draft, requestID: SendRequestID(requestID), actor: actor)
        } else {
            try store.recordDirectSentMessage(draft: draft, actor: actor)
        }
        return sent.id.rawValue
    }
}
