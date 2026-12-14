import Foundation
@testable import PlainpostCoreBridge
import PlainpostAccounts
import PlainpostCore
import PlainpostProtocolTypes
import PlainpostSecrets
import SQLite3
import XCTest

/// Mail actions, drafts and sending through the C archive (phase 4 plan, P4-d2), on macOS and the iOS simulator:
/// the core's IMAP fixture (with its SMTP listener) serves INBOX, a registered password account syncs, each inbox
/// action runs against the fixture, and a draft saved from a Swift `Draft` (same content hash, same payload
/// encoding, same rendered bytes as Swift's `DraftRenderer`) is sent through the fixture's SMTP with its Sent copy.
final class MailBridgeTests: XCTestCase {
    private static let accountID = AccountID("acc_mail_example_com")
    private static let email = "mail@example.com"
    private var directories: [URL] = []

    override func tearDown() {
        for directory in directories { try? FileManager.default.removeItem(at: directory) }
        directories = []
    }

    private actor Vault: CredentialVault {
        var records: [CredentialRecordKey: Data] = [:]
        func store(_ secret: Data, for key: CredentialRecordKey) async throws { records[key] = secret }
        func load(_ key: CredentialRecordKey) async throws -> Data? { records[key] }
        func remove(_ key: CredentialRecordKey) async throws { records[key] = nil }
        func loadOrCreate(_ keys: [CredentialRecordKey], create: @escaping @Sendable () throws -> [Data]) async throws -> [Data?] {
            keys.map { records[$0] }
        }
        func seed(_ key: CredentialRecordKey, _ value: String) { records[key] = Data(value.utf8) }
    }

    private struct World {
        let core: PlainpostCore
        let directory: URL
        let certificate: String
    }

    private func world(messages: Int = 6) async throws -> World {
        let vault = Vault()
        await vault.seed(MailCredentialKeys.imapPassword(Self.accountID), "pw")
        await vault.seed(MailCredentialKeys.smtpPassword(Self.accountID), "pw")
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("mail-bridge-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        directories.append(directory)
        let host = CoreSecretHost(vault: vault)
        let core = try PlainpostCore(
            configuration: .init(dataDirectory: directory, role: .writer, debugHooks: true, allowTestAnchors: true),
            hostHandler: { request in
                guard let result = try await host.answer(request) else { throw CancellationError() }
                return result
            })
        guard case .debugIMAPFixtureStarted(let fixture) = try core.call(.debugStartIMAPFixture(.init(
            username: Self.email, password: "pw", messageCount: messages))),
            let smtpPort = fixture.smtpPort, let certificate = fixture.certificateDER else {
            throw XCTSkip("no IMAP fixture")
        }
        try core.registerAccount(.init(
            accountID: Self.accountID.rawValue, email: Self.email, username: Self.email,
            servers: .init(imap: .init(host: fixture.host, port: fixture.port, security: .ssl),
                           smtp: .init(host: fixture.host, port: smtpPort, security: .startTLS)),
            authKind: .password,
            secretRefs: .init(imapPassword: PlainpostCore.secretRef(Self.accountID, .imapPassword),
                              smtpPassword: PlainpostCore.secretRef(Self.accountID, .smtpPassword))))
        guard case .accepted = try await core.submit(.syncNow(.init(accountID: Self.accountID.rawValue))) else {
            throw XCTSkip("sync")
        }
        return World(core: core, directory: directory, certificate: certificate)
    }

    func testEachInboxActionAgainstTheFixture() async throws {
        let w = try await world()
        defer { w.core.close() }
        let ids = try Self.strings(w.directory, "SELECT message_id FROM mailbox_messages WHERE mailbox_path = 'INBOX' ORDER BY uid")
        XCTAssertEqual(ids.count, 6)
        func act(_ id: String, _ action: CoreAPIV1.MailboxActionAction, destination: String? = nil, shownIn: String? = nil) async throws -> CoreAPIV1.MailboxActionResult {
            try await w.core.mailboxAction(.init(accountID: Self.accountID.rawValue, messageID: id, action: action, destination: destination, shownIn: shownIn))
        }

        let read = try await act(ids[0], .markRead)
        XCTAssertEqual(read.seen, true)
        XCTAssertEqual(try Self.count(w.directory, "SELECT is_seen FROM messages WHERE id = '\(ids[0])'"), 1)
        _ = try await act(ids[0], .markUnread)
        XCTAssertEqual(try Self.count(w.directory, "SELECT is_seen FROM messages WHERE id = '\(ids[0])'"), 0)

        _ = try await act(ids[1], .flag)
        XCTAssertEqual(try Self.count(w.directory, "SELECT is_flagged FROM messages WHERE id = '\(ids[1])'"), 1)
        _ = try await act(ids[1], .unflag)
        XCTAssertEqual(try Self.count(w.directory, "SELECT is_flagged FROM messages WHERE id = '\(ids[1])'"), 0)

        let archived = try await act(ids[2], .archive)
        XCTAssertEqual(archived.mailboxPath, "Archive")
        XCTAssertEqual(try Self.count(w.directory, "SELECT count(*) FROM mailbox_messages WHERE message_id = '\(ids[2])' AND mailbox_path = 'Archive'"), 1)

        let deleted = try await act(ids[3], .delete)
        XCTAssertEqual(deleted.deleteOutcome, .movedToTrash)
        XCTAssertEqual(deleted.mailboxPath, "Trash")

        let junk = try await act(ids[4], .markAsJunk)
        XCTAssertEqual(junk.mailboxPath, "Junk")

        let moved = try await act(ids[5], .move, destination: "Archive")
        XCTAssertEqual(moved.mailboxPath, "Archive")

        do {
            _ = try await act(ids[0], .deletePermanently)
            XCTFail("a permanent delete outside Trash went through")
        } catch PlainpostCore.CoreError.failed(let code, let message) {
            XCTAssertEqual(code, .mailRefused)
            XCTAssertEqual(message, "Only a message in Trash can be deleted permanently.")
        }
        // A sync of the server agrees: Archive holds two, Trash and Junk one each, INBOX two.
        _ = try await w.core.submit(.syncNow(.init(accountID: Self.accountID.rawValue)))
        XCTAssertEqual(try Self.count(w.directory, "SELECT count(*) FROM mailbox_messages WHERE mailbox_path = 'INBOX'"), 2)
        XCTAssertEqual(try Self.count(w.directory, "SELECT count(*) FROM mailbox_messages WHERE mailbox_path = 'Archive' AND uid_validity > 0"), 2)

        try w.core.setClassification(messageID: MessageID(ids[0]), category: "updates", priority: "high", requiresAction: true, confidence: 0.5)
        XCTAssertEqual(try Self.strings(w.directory, "SELECT smart_priority FROM messages WHERE id = '\(ids[0])'"), ["high"])
        XCTAssertTrue(try w.core.markAutoDone(messageID: MessageID(ids[2]), labelID: "lbl", accountID: Self.accountID))
        XCTAssertFalse(try w.core.markAutoDone(messageID: MessageID(ids[2]), labelID: "lbl", accountID: Self.accountID))
    }

    /// Draft revisions (#37): a save names its revision, a save from a stale one throws the conflict with the
    /// revision found, and keep my version moves the base the next server save checks.
    func testDraftRevisionConflictsCrossTheBridge() async throws {
        let w = try await world(messages: 1)
        defer { w.core.close() }
        func makeDraft(_ body: String) -> Draft {
            Draft(
                id: DraftID("drf_revision"), accountID: Self.accountID, from: EmailAddress(Self.email),
                to: [EmailAddress("friend@example.com")], cc: [], bcc: [], subject: "Revisions", bodyPlain: body,
                createdBy: "user", aiGenerated: false, sourceThreadID: nil)
        }
        XCTAssertEqual(try w.core.saveDraft(makeDraft("One"), baseRevision: 0).revision, 1)
        let draft = makeDraft("Two")
        XCTAssertEqual(try w.core.saveDraft(draft, baseRevision: 1).revision, 2)
        do {
            _ = try w.core.saveDraft(draft, baseRevision: 1)
            XCTFail("a save from a stale revision went through")
        } catch let conflict as DraftRevisionConflict {
            XCTAssertEqual(conflict, DraftRevisionConflict(location: .local, current: 2))
        }
        // A plain hash conflict stays what it was.
        XCTAssertThrowsError(try w.core.saveDraft(draft, expectedHash: String(repeating: "0", count: 64))) { error in
            guard case PlainpostCore.CoreError.failed(.draftConflict, _) = error else { return XCTFail("\(error)") }
        }
        try w.core.keepMyDraftVersion(draft, over: 9)
        XCTAssertEqual(try Self.count(w.directory, "SELECT base_revision FROM drafts WHERE id = 'drf_revision'"), 9)

        let response = try JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: Data(
            #"{"ok":false,"error":{"code":"draft_conflict","message":"changed","draftConflict":{"location":"server","current":7}}}"#.utf8))
        XCTAssertThrowsError(try PlainpostCore.result(of: response)) { error in
            XCTAssertEqual(error as? DraftRevisionConflict, DraftRevisionConflict(location: .server, current: 7))
        }
    }

    func testDraftParityAndSendWithTheSentCopy() async throws {
        let w = try await world(messages: 1)
        defer { w.core.close() }
        let draft = Draft(
            id: DraftID("drf_bridge"), accountID: Self.accountID, from: EmailAddress(Self.email),
            to: [EmailAddress("friend@example.com")], cc: [], bcc: [EmailAddress("blind@example.com")],
            subject: "Grüße from the bridge", bodyPlain: "Hello!", bodyMarkdown: "**Hello!**", createdBy: "user", aiGenerated: false,
            sourceThreadID: nil, attachments: [DraftAttachment(id: "a1", filename: "note.txt", mimeType: "text/plain", data: Data("hi".utf8))],
            followUpAt: Date(timeIntervalSinceReferenceDate: 815_000_000.5), recipientNames: ["friend@example.com": "Friend"])

        // The core keeps Swift's hash and Swift's encoding, and renders the same bytes as DraftRenderer.
        let hash = try w.core.saveDraft(draft)
        XCTAssertEqual(hash, draft.contentHash)
        let payload = try Self.strings(w.directory, "SELECT payload_json FROM drafts WHERE id = 'drf_bridge'")
        XCTAssertEqual(try JSONDecoder().decode(Draft.self, from: Data(payload[0].utf8)), draft)
        let date = DraftRenderer.stableSaveDateHeader
        let rendered = try w.core.renderDraft(draft, dateHeader: date)
        let swift = try DraftRenderer(dateHeader: date).render(draft)
        XCTAssertEqual(rendered.headers, swift.headers)
        XCTAssertEqual(rendered.body, swift.body)
        XCTAssertEqual(rendered.envelopeRecipients, swift.envelopeRecipients.map(\.rawValue))

        do {
            _ = try w.core.saveDraft(draft, expectedHash: String(repeating: "0", count: 64))
            XCTFail("a stale save went through")
        } catch PlainpostCore.CoreError.failed(let code, _) {
            XCTAssertEqual(code, .draftConflict)
        }

        let sent = try await w.core.sendDraft(.init(draftID: "drf_bridge", expectedHash: hash, trustAnchorsDER: [w.certificate]))
        XCTAssertTrue(sent.remoteSentCopyAppended)
        XCTAssertFalse(sent.viaGraph)
        XCTAssertEqual(try Self.count(w.directory, "SELECT count(*) FROM drafts"), 0)
        XCTAssertEqual(try Self.strings(w.directory, "SELECT state FROM direct_send_intents WHERE draft_id = 'drf_bridge'"), ["sent"])
        XCTAssertEqual(try Self.count(w.directory, "SELECT count(*) FROM messages WHERE id = '\(sent.messageID)' AND mailbox_path = 'Sent'"), 1)
        // The fixture's Sent folder has the appended copy: a sync gives the local copy its server key.
        _ = try await w.core.submit(.syncNow(.init(accountID: Self.accountID.rawValue)))
        XCTAssertEqual(try Self.count(w.directory, "SELECT count(*) FROM mailbox_messages WHERE message_id = '\(sent.messageID)' AND mailbox_path = 'Sent' AND uid_validity > 0"), 1)

        do {
            _ = try await w.core.sendDraft(.init(draftID: "drf_bridge", expectedHash: hash))
            XCTFail("sent twice")
        } catch PlainpostCore.CoreError.failed(let code, _) {
            XCTAssertEqual(code, .notFound)
        }
    }

    /// P4-d3: the browser reply through the core. `RequestSend` writes the pending request Swift's approval queue
    /// reads (Swift decodes the core's payload), `DeliverApprovedSend` under the key sends it, and a retry with the
    /// key answers the delivery as its receipt without sending again.
    func testBrowserReplyRequestThenDeliver() async throws {
        let w = try await world(messages: 1)
        defer { w.core.close() }
        let browser = Actor(id: "browser-extension-user", kind: .user, displayName: "Plainpost Browser Extension", permissions: .guiUser)
        let draft = Draft(
            id: DraftID("drf_browser_bridge"), accountID: Self.accountID, from: EmailAddress(Self.email),
            to: [EmailAddress("friend@example.com")], cc: [], bcc: [], subject: "Re: Plans", bodyPlain: "Sounds good.",
            createdBy: browser.id, aiGenerated: false, sourceThreadID: nil)
        let hash = try w.core.saveDraft(draft)
        let reason = "Direct reply authorized in Plainpost browser extension"
        let requested = try w.core.requestSend(
            draftID: draft.id, actor: browser, reason: reason, expectedHash: hash,
            idempotencyKey: "browser-send:bridge-1", requiredDraftIDPrefix: "drf_browser_")
        XCTAssertNil(requested.receipt)
        XCTAssertEqual(requested.request.id, "srq_drf_browser_bridge")
        // Swift's policy and the core agree, and Swift reads the row the core wrote.
        let swift = try SendRequestPolicy().requestSend(draft: draft, actor: browser, reason: reason)
        let payload = try Self.strings(w.directory, "SELECT payload_json FROM send_requests WHERE id = 'srq_drf_browser_bridge'")
        let stored = try JSONDecoder().decode(SendRequest.self, from: Data(payload[0].utf8))
        XCTAssertEqual(stored.status, .pending)
        XCTAssertEqual(stored.riskFlags, swift.riskFlags)
        XCTAssertEqual(stored.riskScore, swift.riskScore)
        XCTAssertEqual(stored.requestedDraftHash, draft.contentHash)
        XCTAssertEqual(stored.reason, reason)
        XCTAssertEqual(stored.expiresAt!.timeIntervalSinceNow, SendRequestPolicy.approvalLifetime, accuracy: 120)

        let sent = try await w.core.deliverApprovedSend(.init(
            requestID: requested.request.id, actorID: browser.id, idempotencyKey: "browser-send:bridge-1", trustAnchorsDER: [w.certificate]))
        XCTAssertEqual(sent.messageID, MailMessageIdentity.canonicalMessageID(accountID: draft.accountID, rfcMessageID: "<drf_browser_bridge@plainpost.local>"))
        let after = try Self.strings(w.directory, "SELECT payload_json FROM send_requests WHERE id = 'srq_drf_browser_bridge'")
        XCTAssertEqual(try JSONDecoder().decode(SendRequest.self, from: Data(after[0].utf8)).status, .sent)

        let retry = try w.core.requestSend(
            draftID: draft.id, actor: browser, reason: reason, expectedHash: hash,
            idempotencyKey: "browser-send:bridge-1", requiredDraftIDPrefix: "drf_browser_")
        XCTAssertEqual(retry.receipt?.state, .completed)
        XCTAssertEqual(retry.request.status, "sent")
        do {
            _ = try w.core.requestSend(draftID: draft.id, actor: browser, reason: nil)
            XCTFail("a sent request was reopened")
        } catch PlainpostCore.CoreError.failed(let code, let message) {
            XCTAssertEqual(code, .mailRefused)
            XCTAssertEqual(message, SQLiteMailStoreTexts.inProgress)
        }
        do {
            let agent = Actor(id: "agent", kind: .mcpAgent, displayName: "Agent", permissions: .agentRequested(readBody: true, createDrafts: true, requestSend: false))
            _ = try w.core.requestSend(draftID: draft.id, actor: agent, reason: nil)
            XCTFail("an actor without requestSend asked")
        } catch PlainpostCore.CoreError.failed(let code, _) {
            XCTAssertEqual(code, .forbidden)
        }
    }

    /// P4-d3: a draft's server copy. The core APPENDs it to Drafts and records the UID in the draft (Swift reads
    /// it back); a resave replaces the copy, and discarding the draft erases it from the server.
    func testServerDraftSyncReplaceAndDiscard() async throws {
        let w = try await world(messages: 1)
        defer { w.core.close() }
        var draft = Draft(
            id: DraftID("drf_server_bridge"), accountID: Self.accountID, from: EmailAddress(Self.email),
            to: [EmailAddress("friend@example.com")], cc: [], bcc: [], subject: "Draft", bodyPlain: "First.",
            createdBy: "user", aiGenerated: false, sourceThreadID: nil)
        let hash = try w.core.saveDraft(draft)
        let first = try await w.core.syncDraftToServer(draft.id)
        XCTAssertEqual(first.mailbox, "Drafts")
        XCTAssertEqual(first.contentHash, hash)
        let firstUID = try XCTUnwrap(first.serverDraftUID)
        let payload = try Self.strings(w.directory, "SELECT payload_json FROM drafts WHERE id = 'drf_server_bridge'")
        let stored = try JSONDecoder().decode(Draft.self, from: Data(payload[0].utf8))
        XCTAssertEqual(stored.serverDraftUID, Int(firstUID))
        XCTAssertEqual(stored.serverDraftMailboxID, "Drafts")
        XCTAssertEqual(stored.contentHash, hash)

        draft = stored.applying(DraftPatch(bodyPlain: "Second."))
        try w.core.saveDraft(draft, expectedHash: hash)
        let second = try await w.core.syncDraftToServer(draft.id)
        XCTAssertNotEqual(second.serverDraftUID, firstUID)
        try await Self.waitFor(w.directory, "SELECT count(*) FROM core_mutations WHERE kind = 'serverDraftErase' AND state = 'completed'", 1)
        _ = try await w.core.submit(.syncNow(.init(accountID: Self.accountID.rawValue)))
        XCTAssertEqual(try Self.count(w.directory, "SELECT count(*) FROM mailbox_messages WHERE mailbox_path = 'Drafts' AND uid_validity > 0"), 1)

        try w.core.deleteDraft(draft.id)
        try await Self.waitFor(w.directory, "SELECT count(*) FROM core_mutations WHERE kind = 'serverDraftErase' AND state = 'completed'", 2)
        _ = try await w.core.submit(.syncNow(.init(accountID: Self.accountID.rawValue)))
        XCTAssertEqual(try Self.count(w.directory, "SELECT count(*) FROM mailbox_messages WHERE mailbox_path = 'Drafts' AND uid_validity > 0"), 0)
    }

    private enum SQLiteMailStoreTexts {
        static let inProgress = "This message was already approved or sent. Check Sent before asking to send it again."
    }

    private static func waitFor(_ directory: URL, _ sql: String, _ value: Int) async throws {
        for _ in 0..<200 {
            if try count(directory, sql) == value { return }
            try await Task.sleep(for: .milliseconds(25))
        }
        XCTFail("\(sql) never reached \(value)")
    }

    private static func open(_ directory: URL) throws -> OpaquePointer? {
        var db: OpaquePointer?
        let path = directory.appendingPathComponent("core-mail.sqlite").path
        guard sqlite3_open_v2("file:\(path)?mode=ro", &db, SQLITE_OPEN_READONLY | SQLITE_OPEN_URI, nil) == SQLITE_OK else {
            throw XCTSkip("can't open \(path)")
        }
        return db
    }

    private static func count(_ directory: URL, _ sql: String) throws -> Int {
        let db = try open(directory)
        defer { sqlite3_close(db) }
        var statement: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &statement, nil) == SQLITE_OK else { return -1 }
        defer { sqlite3_finalize(statement) }
        guard sqlite3_step(statement) == SQLITE_ROW else { return -1 }
        return Int(sqlite3_column_int64(statement, 0))
    }

    private static func strings(_ directory: URL, _ sql: String) throws -> [String] {
        let db = try open(directory)
        defer { sqlite3_close(db) }
        var statement: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &statement, nil) == SQLITE_OK else { return [] }
        defer { sqlite3_finalize(statement) }
        var out: [String] = []
        while sqlite3_step(statement) == SQLITE_ROW {
            out.append(String(cString: sqlite3_column_text(statement, 0)))
        }
        return out
    }
}
