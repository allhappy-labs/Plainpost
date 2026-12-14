import SQLite3
import XCTest
@testable import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostOperations
import PlainpostTestSupport

final class DraftLifecycleTests: XCTestCase {
    func testCreateUpdateLookupDeleteDraftAuditsLifecycle() throws {
        let store = InMemoryMailStore()
        let actor = PlainpostFixtures.codexActor
        let created = try store.createDraft(PlainpostFixtures.replyDraft, actor: actor)
        let originalHash = created.contentHash

        let updated = try store.updateDraft(
            id: created.id,
            patch: DraftPatch(subject: "Re: Updated availability", bodyPlain: "Wednesday works better."),
            actor: actor
        )

        XCTAssertNotEqual(updated.contentHash, originalHash)
        XCTAssertEqual(updated.subject, "Re: Updated availability")
        XCTAssertEqual(updated.bodyPlain, "Wednesday works better.")
        XCTAssertEqual(try store.draft(id: created.id), updated)

        try store.deleteDraft(id: created.id, actor: actor)

        XCTAssertThrowsError(try store.draft(id: created.id)) { error in
            XCTAssertEqual(error as? PlainpostError, .notFound("Draft not found."))
        }
        XCTAssertEqual(store.auditEntries.map(\.action), ["draft.create", "draft.update", "draft.delete"])
    }

    /// A reply's mode (Reply All) is saved with the draft and survives the store, every copy
    /// the store makes of it (an update, a server-draft record, a schedule), and a Reply saves
    /// none, so its stored JSON and hash are as they always were.
    func testSQLiteDraftKeepsItsReplyMode() throws {
        let databaseURL = temporaryDatabaseURL()
        defer { try? FileManager.default.removeItem(at: databaseURL) }
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        let actor = PlainpostFixtures.codexActor
        let base = PlainpostFixtures.replyDraft
        let replyAll = Draft(
            id: DraftID("drf_reply_all"), accountID: base.accountID, from: base.from,
            to: base.to, cc: [EmailAddress("li@example.com")], bcc: [], subject: base.subject,
            bodyPlain: base.bodyPlain, createdBy: base.createdBy, aiGenerated: false,
            sourceThreadID: base.sourceThreadID, inReplyTo: "<m1@example.com>", repliesToAll: true
        )
        _ = try store.createDraft(replyAll, actor: actor)
        XCTAssertEqual(try store.draft(id: replyAll.id).repliesToAll, true)

        let updated = try store.updateDraft(id: replyAll.id, patch: DraftPatch(bodyPlain: "All of you."), actor: actor)
        XCTAssertTrue(updated.repliesToAll)
        XCTAssertTrue(try store.draft(id: replyAll.id).repliesToAll)
        XCTAssertTrue(updated.recordingServerDraft(uid: 7, mailboxID: "mbx").repliesToAll)
        XCTAssertTrue(updated.scheduling(sendAt: nil, followUpAt: nil, followUpAlerts: nil).repliesToAll)
        XCTAssertEqual(replyAll.contentHash, Draft(
            id: replyAll.id, accountID: replyAll.accountID, from: replyAll.from, to: replyAll.to, cc: replyAll.cc, bcc: [],
            subject: replyAll.subject, bodyPlain: replyAll.bodyPlain, createdBy: replyAll.createdBy, aiGenerated: false,
            sourceThreadID: replyAll.sourceThreadID, inReplyTo: replyAll.inReplyTo
        ).contentHash, "the mode isn't what's sent")

        _ = try store.createDraft(base, actor: actor)
        XCTAssertFalse(try store.draft(id: base.id).repliesToAll)
        let json = try XCTUnwrap(String(data: JSONEncoder().encode(base), encoding: .utf8))
        XCTAssertFalse(json.contains("repliesToAll"), "a Reply stores no mode")
        XCTAssertFalse(try JSONDecoder().decode(Draft.self, from: Data(json.utf8)).repliesToAll)
    }

    func testSQLiteJobRequestPersistsFutureAvailabilityAndCannotBeClaimedEarly() throws {
        let databaseURL = temporaryDatabaseURL()
        defer { try? FileManager.default.removeItem(at: databaseURL) }
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        let now = Date(timeIntervalSince1970: 2_000_000_000)
        let availableAt = now.addingTimeInterval(10)

        let job = try store.enqueueJob(
            PlainpostJobRequest(
                kind: .aiOperation,
                payloadJSON: plainpostTestAIOperationPayloadJSON,
                maxAttempts: 1,
                idempotencyKey: "device-send:availability-test",
                availableAt: availableAt
            )
        )

        XCTAssertEqual(job.availableAt, availableAt)
        XCTAssertNil(try store.claimNextJob(now: now.addingTimeInterval(9), leaseDuration: 60))
        XCTAssertEqual(
            try store.claimNextJob(now: availableAt, leaseDuration: 60)?.id,
            job.id
        )
    }

    func testSQLiteQueuedJobCancellationIsAtomicAndOnlySucceedsBeforeAvailability() throws {
        let databaseURL = temporaryDatabaseURL()
        defer { try? FileManager.default.removeItem(at: databaseURL) }
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        let now = Date(timeIntervalSince1970: 2_000_000_000)
        let availableAt = now.addingTimeInterval(10)
        let job = try store.enqueueJob(
            PlainpostJobRequest(
                kind: .aiOperation,
                payloadJSON: plainpostTestAIOperationPayloadJSON,
                maxAttempts: 1,
                idempotencyKey: "device-send:undo-test",
                availableAt: availableAt
            )
        )

        XCTAssertTrue(
            try store.cancelQueuedJobBeforeAvailability(
                id: job.id,
                now: now.addingTimeInterval(9)
            )
        )
        XCTAssertEqual(try store.job(id: job.id).state, .cancelled)

        let dueJob = try store.enqueueJob(
            PlainpostJobRequest(
                kind: .aiOperation,
                payloadJSON: plainpostTestAIOperationPayloadJSON,
                maxAttempts: 1,
                idempotencyKey: "device-send:undo-too-late-test",
                availableAt: availableAt
            )
        )
        XCTAssertFalse(
            try store.cancelQueuedJobBeforeAvailability(
                id: dueJob.id,
                now: availableAt
            )
        )
        XCTAssertEqual(try store.job(id: dueJob.id).state, .queued)
    }

    private func temporaryDatabaseURL() -> URL {
        SQLiteTestFiles.databaseURL("plainpost-draft-lifecycle")
    }
}
