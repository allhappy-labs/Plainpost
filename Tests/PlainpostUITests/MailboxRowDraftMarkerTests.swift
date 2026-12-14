import GRDB
import PlainpostCore
import PlainpostDB
import PlainpostTestSupport
@testable import PlainpostUI
import XCTest

/// "Draft" on a row whose conversation has an unsent reply.
@MainActor
final class MailboxRowDraftMarkerTests: XCTestCase {
    private func listMessage(_ id: String, thread: String?) -> MailboxListMessage {
        MailboxListMessage(id: MessageID(id), threadID: thread.map { ThreadID($0) }, from: EmailAddress("a@x.example"),
                           subject: "S", preview: "P", smartCategory: .personal)
    }

    private func row(_ id: String, thread: String?) throws -> MessageRowModel {
        try XCTUnwrap(MessageRowModel.threadedRows(from: [listMessage(id, thread: thread)]).first)
    }

    private final class Drafts: @unchecked Sendable {
        private let lock = NSLock()
        private var _refs: [ReplyDraftRef] = []
        var refs: [ReplyDraftRef] {
            get { lock.withLock { _refs } }
            set { lock.withLock { _refs = newValue } }
        }
    }

    private func settled(_ markers: ReplyDraftMarkers, is expected: Set<String>, file: StaticString = #filePath, line: UInt = #line) async {
        for _ in 0..<400 where markers.threadIDs != expected {
            try? await Task.sleep(for: .milliseconds(5))
        }
        XCTAssertEqual(markers.threadIDs, expected, file: file, line: line)
    }

    func testRowShowsDraftForSavedReplyAndParkedDraft() async throws {
        let drafts = Drafts()
        drafts.refs = [ReplyDraftRef(draftID: "d1", threadID: "t1")]
        let markers = ReplyDraftMarkers(load: { drafts.refs })
        await settled(markers, is: ["t1"])
        let saved = try row("m1", thread: "t1")
        let other = try row("m2", thread: "t2")
        let threadless = try row("m3", thread: nil)

        XCTAssertTrue(saved.showsReplyDraft(in: markers.threadIDs))
        XCTAssertFalse(other.showsReplyDraft(in: markers.threadIDs))
        // A parked reply is keyed by its thread, or by the message of a thread-less one.
        let parked = ReplyDraftMarkers.keys(saved: [], parked: ["t2", "m3"])
        XCTAssertTrue(other.showsReplyDraft(in: parked))
        XCTAssertTrue(threadless.showsReplyDraft(in: parked))
        XCTAssertFalse(saved.showsReplyDraft(in: parked))
    }

    func testRowKeepsItsThreadThroughItsCopies() throws {
        let unread = try row("m1", thread: "t1").replacing(isUnread: true)
        XCTAssertTrue(unread.showsReplyDraft(in: ["t1"]))
        XCTAssertTrue(MailRowContent.conversation(unread, replyDraftKeys: ["t1"], autoDraftKeys: []).accessibilityValue.contains("Draft"), "VoiceOver hears the marker")
        XCTAssertFalse(MailRowContent.conversation(unread, replyDraftKeys: [], autoDraftKeys: []).accessibilityValue.contains("Draft"))
    }

    func testASavedDraftTurnsTheMarkerOn() async throws {
        let drafts = Drafts()
        let center = NotificationCenter()
        let markers = ReplyDraftMarkers(load: { drafts.refs }, center: center)
        await settled(markers, is: [])
        drafts.refs = [ReplyDraftRef(draftID: "d1", threadID: "t1")]
        ComposeDraftEvents.postSaved("d1", center: center)
        await settled(markers, is: ["t1"])
    }

    /// The same drafts Drafts lists: this device's, answering a thread, not held for Send Later.
    func testStoreListsTheThreadsOfSavedRepliesOnly() throws {
        let url = SQLiteTestFiles.databaseURL("reply-drafts")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let actor = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)
        func draft(_ id: String, thread: String?) throws -> Draft {
            try ComposerDraftBuilder.makeDraft(
                input: ComposerDraftInput(to: "a@x.example", cc: "", bcc: "", subject: "S", bodyPlain: "Hi", sourceThreadID: thread.map { ThreadID($0) }),
                id: DraftID(id), accountID: AccountID("acc"), from: EmailAddress("me@x.example"), actor: actor
            )
        }
        _ = try store.createDraft(try draft("drf_reply", thread: "t1"), actor: actor)
        _ = try store.createDraft(try draft("drf_new", thread: nil), actor: actor)
        _ = try store.createDraft(
            try draft("drf_later", thread: "t2").scheduling(sendAt: Date(), followUpAt: nil, followUpAlerts: nil), actor: actor
        )
        let found = try store.replyDraftThreads(requiredIDPrefix: "drf_", requiredCreatorID: "local-user")
        XCTAssertEqual(found.map(\.draftID), ["drf_reply"])
        XCTAssertEqual(found.map(\.threadID), ["t1"])
    }

    /// A reply to a message with no thread names that message, the key its row has.
    func testAThreadlessReplyNamesTheMessageItAnswers() throws {
        let url = SQLiteTestFiles.databaseURL("reply-drafts")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let actor = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)
        try store.databasePool.write { database in
            try database.executeAppMail(sql: """
                INSERT INTO messages(id, account_id, from_email, subject, preview, body_text, smart_category, rfc_message_id)
                VALUES ('m9', 'acc', 'a@x.example', 'S', '', '', 'personal', '<m9@x>')
                """)
        }
        let draft = try ComposerDraftBuilder.makeDraft(
            input: ComposerDraftInput(to: "a@x.example", cc: "", bcc: "", subject: "S", bodyPlain: "Hi", inReplyTo: "<m9@x>"),
            id: DraftID("drf_loose"), accountID: AccountID("acc"), from: EmailAddress("me@x.example"), actor: actor
        )
        _ = try store.createDraft(draft, actor: actor)
        let found = try store.replyDraftThreads(requiredIDPrefix: "drf_", requiredCreatorID: "local-user")
        XCTAssertEqual(found.map(\.threadID), ["m9"])
    }

    /// Two accounts can hold the same Message-ID (one list mail, both mailboxes): the reply's row
    /// is the one in the draft's account.
    func testAThreadlessReplyNamesTheMessageInItsOwnAccount() throws {
        let url = SQLiteTestFiles.databaseURL("reply-drafts")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let actor = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)
        try store.databasePool.write { database in
            try database.executeAppMail(sql: """
                INSERT INTO messages(id, account_id, from_email, subject, preview, body_text, smart_category, rfc_message_id)
                VALUES ('a-other', 'other', 'a@x.example', 'S', '', '', 'personal', '<same@x>'),
                       ('z-mine', 'acc', 'a@x.example', 'S', '', '', 'personal', '<same@x>')
                """)
        }
        let draft = try ComposerDraftBuilder.makeDraft(
            input: ComposerDraftInput(to: "a@x.example", cc: "", bcc: "", subject: "S", bodyPlain: "Hi", inReplyTo: "<same@x>"),
            id: DraftID("drf_loose"), accountID: AccountID("acc"), from: EmailAddress("me@x.example"), actor: actor
        )
        _ = try store.createDraft(draft, actor: actor)
        let found = try store.replyDraftThreads(requiredIDPrefix: "drf_", requiredCreatorID: "local-user")
        XCTAssertEqual(found.map(\.threadID), ["z-mine"])
    }

    func testAStoreChangeReadsAgain() async {
        let drafts = Drafts()
        drafts.refs = [ReplyDraftRef(draftID: "d1", threadID: "t1")]
        let center = NotificationCenter()
        let markers = ReplyDraftMarkers(load: { drafts.refs }, center: center)
        await settled(markers, is: ["t1"])
        drafts.refs = []
        // From any thread, as sync posts it.
        await Task.detached { center.post(name: MailStoreChangeSignal.notificationName, object: nil) }.value
        await settled(markers, is: [])
    }

    func testEveryFanOutDraftEndsItsMarker() async {
        let drafts = Drafts()
        drafts.refs = [ReplyDraftRef(draftID: "d1", threadID: "t1"), ReplyDraftRef(draftID: "d2", threadID: "t2")]
        let center = NotificationCenter()
        let markers = ReplyDraftMarkers(load: { drafts.refs }, center: center)
        await settled(markers, is: ["t1", "t2"])
        ComposeDraftEvents.postEnded(["d1", "d2"], by: nil, center: center)
        await settled(markers, is: [])
    }

    func testRowNoDraftAfterSend() async throws {
        let drafts = Drafts()
        drafts.refs = [ReplyDraftRef(draftID: "d1", threadID: "t1")]
        let center = NotificationCenter()
        let markers = ReplyDraftMarkers(load: { drafts.refs }, center: center)
        await settled(markers, is: ["t1"])
        // Send is under way: the draft still sits in the store until Undo Send's time is up.
        ComposeDraftEvents.postEnded("d1", by: nil, center: center)
        XCTAssertTrue(markers.threadIDs.isEmpty, "a sent reply is no draft, even while Undo is offered")
        // Undo Send gives it back.
        ComposeDraftEvents.postSaved("d1", center: center)
        await settled(markers, is: ["t1"])
    }
}
