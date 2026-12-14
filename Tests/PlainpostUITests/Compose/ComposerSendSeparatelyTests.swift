import Foundation
import XCTest
@testable import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostUI
import PlainpostRuntimeTestSupport

/// Send Separately: one draft per To/Cc recipient, scheduled behind one Undo window; the
/// composer stays on its own draft, and an Undo brings back the message as composed.
@MainActor
final class ComposerSendSeparatelyTests: XCTestCase {
    // MARK: Direct (a sync draft session)

    func testEachRecipientGetsItsOwnDraftAndTheFirstCarriesTheBcc() async throws {
        let session = FanOutDraftSession()
        let scheduler = BatchRecordingScheduler()
        let composer = makeComposer(session, scheduler: scheduler)
        XCTAssertTrue(composer.canSendSeparately)
        XCTAssertEqual(composer.separateRecipients, ["ada@x.test", "bob@x.test", "cy@x.test"],
                       "To then Cc, each address once")

        let scheduled = await composer.sendSeparately()
        XCTAssertTrue(scheduled)
        let drafts = scheduler.drafts
        XCTAssertEqual(drafts.map(\.id.rawValue), ["drf_1", "drf_2", "drf_3"])
        XCTAssertEqual(drafts.map { $0.to.map(\.rawValue) }, [["ada@x.test"], ["bob@x.test"], ["cy@x.test"]])
        XCTAssertEqual(drafts.map { $0.cc.count }, [0, 0, 0])
        XCTAssertEqual(drafts.map { $0.bcc.map(\.rawValue) }, [["boss@x.test"], [], []])
        XCTAssertEqual(Set(drafts.map(\.subject)), ["Plans"])
        XCTAssertEqual(Set(drafts.map(\.bodyPlain)), ["See you there"])
        XCTAssertEqual(session.storedIDs, ["drf_1", "drf_2", "drf_3"])
        XCTAssertEqual(composer.lastDraftID, "drf_1")
        XCTAssertEqual(composer.statusMessage, "Sending 3 messages in 5s")
        XCTAssertEqual(scheduler.snapshot?.to, "ada@x.test, Ada@x.test")
        XCTAssertEqual(scheduler.snapshot?.cc, "bob@x.test, cy@x.test")
        XCTAssertEqual(scheduler.snapshot?.bcc, "boss@x.test")
        XCTAssertEqual(scheduler.snapshot?.draftID, "drf_1")
        XCTAssertEqual(scheduler.snapshot?.fanOutDraftIDs, ["drf_2", "drf_3"])

        // The composer's session is its own draft again: the next save writes drf_1.
        XCTAssertEqual(session.currentID, "drf_1")
    }

    func testUndoRestoresTheComposedMessageDiscardsTheCopiesAndSendsNothing() async throws {
        let session = FanOutDraftSession()
        let sleeper = NodeTestSleeper()
        let sender = NodeTestSender()
        let coordinator = UndoSendCoordinator(sender: sender, sleep: { try await sleeper.sleep($0) })
        let composer = makeComposer(session, scheduler: coordinator)
        let sent = await composer.sendSeparately()
        XCTAssertTrue(sent)
        XCTAssertEqual(coordinator.batchSummary?.total, 3)

        let undone = await coordinator.undo()
        let restored = try XCTUnwrap(undone)
        composer.restore(from: restored)
        XCTAssertEqual(session.storedIDs, ["drf_1"], "the copies don't linger in Drafts")
        XCTAssertEqual(session.discarded, ["drf_2", "drf_3"])
        XCTAssertEqual(composer.to, "ada@x.test, Ada@x.test")
        XCTAssertEqual(composer.cc, "bob@x.test, cy@x.test")
        XCTAssertEqual(composer.bcc, "boss@x.test")
        XCTAssertEqual(composer.lastDraftID, "drf_1")
        XCTAssertTrue(composer.hasUnsavedChanges, "drf_1 was saved for Ada only; every recipient still needs saving")

        try await composer.saveDraft()
        XCTAssertEqual(session.storedIDs, ["drf_1"], "the composer is back on its own draft")
        XCTAssertEqual(session.stored("drf_1")?.cc.map(\.rawValue), ["bob@x.test", "cy@x.test"])
        await sleeper.resumeAll()
        for _ in 0..<20 { await Task.yield() }
        XCTAssertTrue(sender.drafts.isEmpty)
    }

    func testASaveFailureMidwayDiscardsTheCopiesAndSchedulesNothing() async throws {
        let session = FanOutDraftSession(failingSave: 3)
        let scheduler = BatchRecordingScheduler()
        let composer = makeComposer(session, scheduler: scheduler)

        let scheduled = await composer.sendSeparately()
        XCTAssertFalse(scheduled)
        XCTAssertTrue(scheduler.drafts.isEmpty)
        XCTAssertEqual(session.discarded, ["drf_2"])
        XCTAssertEqual(session.storedIDs, ["drf_1"])
        XCTAssertEqual(session.stored("drf_1")?.to.map(\.rawValue), ["ada@x.test", "Ada@x.test"],
                       "the composer's draft is saved back with every recipient")
        XCTAssertEqual(session.stored("drf_1")?.cc.count, 2)
        XCTAssertEqual(composer.lastDraftID, "drf_1")
        XCTAssertFalse(composer.isSendScheduled)
        XCTAssertEqual(composer.statusMessage, "Couldn't save")
    }

    func testARefusedScheduleCleansUp() async throws {
        let session = FanOutDraftSession()
        let scheduler = BatchRecordingScheduler()
        scheduler.accepts = false
        let composer = makeComposer(session, scheduler: scheduler)
        let sent = await composer.sendSeparately()
        XCTAssertFalse(sent)
        XCTAssertEqual(session.storedIDs, ["drf_1"])
        XCTAssertFalse(composer.isSendScheduled)
    }

    func testAComposerWithoutDraftSessionsCantSendSeparately() {
        let composer = ComposerViewModel(
            composer: PlainDraftHandler(), sendScheduler: BatchRecordingScheduler(),
            to: "ada@x.test, bob@x.test", subject: "Plans", bodyPlain: "Body")
        XCTAssertTrue(composer.canSend)
        XCTAssertFalse(composer.canSendSeparately)
    }

    func testOneRecipientCantSendSeparately() {
        let composer = ComposerViewModel(
            composer: FanOutDraftSession(), sendScheduler: BatchRecordingScheduler(),
            to: "ada@x.test, ADA@x.test", bcc: "boss@x.test", subject: "Plans", bodyPlain: "Body")
        XCTAssertFalse(composer.canSendSeparately, "Bcc isn't split, and a repeated address is one recipient")
    }

    func testNamedRecipientsCanSendAndTheDraftCarriesTheirAddresses() async throws {
        let session = FanOutDraftSession()
        let scheduler = BatchRecordingScheduler()
        let composer = ComposerViewModel(
            composer: session, sendScheduler: scheduler,
            to: "Bob <bob@x.test>, \"Doe, Jane\" <Jane@y.test>", subject: "Plans", bodyPlain: "Body")
        XCTAssertTrue(composer.canSend, "Name <address> is a valid recipient")

        let sent = try await composer.send()
        XCTAssertTrue(sent)
        XCTAssertEqual(scheduler.drafts.first?.to.map(\.rawValue), ["bob@x.test", "Jane@y.test"],
                       "The envelope gets the bare address; a quoted comma doesn't split the name")
    }

    func testNamedRecipientsCanSendSeparately() async {
        let session = FanOutDraftSession()
        let scheduler = BatchRecordingScheduler()
        let composer = ComposerViewModel(
            composer: session, sendScheduler: scheduler,
            to: "Bob <bob@x.test>", cc: "Cy <cy@z.test>, BOB@x.test", subject: "Plans", bodyPlain: "Body")
        XCTAssertTrue(composer.canSendSeparately)
        XCTAssertEqual(composer.separateRecipients, ["Bob <bob@x.test>", "Cy <cy@z.test>"])

        let scheduled = await composer.sendSeparately()
        XCTAssertTrue(scheduled)
        XCTAssertEqual(scheduler.drafts.map { $0.to.map(\.rawValue) }, [["bob@x.test"], ["cy@z.test"]])
        XCTAssertEqual(scheduler.drafts.map(\.recipientNames), [["bob@x.test": "Bob"], ["cy@z.test": "Cy"]],
                       "each separate message names its recipient")
    }

    func testANamedRecipientWithABadAddressStillCantSend() {
        let composer = ComposerViewModel(
            composer: FanOutDraftSession(), sendScheduler: BatchRecordingScheduler(),
            to: "Bob <bob>", subject: "Plans", bodyPlain: "Body")
        XCTAssertFalse(composer.canSend)
    }

    /// Several addresses in one comma-free piece: every one is a recipient, as the chips show
    /// them; none is silently dropped.
    func testEveryAddressInOnePieceIsARecipient() {
        XCTAssertEqual(ComposerDraftBuilder.parseRecipients("Ann <a@x.test> b@y.test").map(\.rawValue),
                       ["a@x.test", "b@y.test"])
        XCTAssertEqual(ComposerDraftBuilder.parseRecipients("Ann <a@x.test> Bob <b@y.test>").map(\.rawValue),
                       ["a@x.test", "b@y.test"])
        XCTAssertEqual(ComposerDraftBuilder.parseRecipients("a@x.test b@y.test; Cy <c@z.test>").map(\.rawValue),
                       ["a@x.test", "b@y.test", "c@z.test"])
        XCTAssertEqual(ComposerDraftBuilder.parseRecipients("\"ann@x.test\" <ann@x.test>").map(\.rawValue),
                       ["ann@x.test"], "a quoted address as the name is the name, not a second recipient")
        for text in ["Ann <a@x.test> b@y.test", "Ann <a@x.test> Bob <b@y.test>", "\"Doe, Jane\" <j@y.test>, k@z.test",
                     "Ann <a@x.test> extra words", "Ann <>"] {
            XCTAssertEqual(ComposerDraftBuilder.parseRecipients(text).map(\.rawValue),
                           RecipientTokenModel.prefilled(text).tokens.map(\.address),
                           "the draft and the chips read \(text) alike")
        }
    }

    /// Text left over in a piece is never trimmed away: it stays a recipient that isn't an
    /// address, so Send waits.
    func testLeftoverTextInAPieceBlocksSend() {
        for text in ["Ann <a@x.test> extra", "Ann <>", "<a@x.test> Bob"] {
            let composer = ComposerViewModel(
                composer: FanOutDraftSession(), sendScheduler: BatchRecordingScheduler(),
                to: text, subject: "Plans", bodyPlain: "Body")
            XCTAssertFalse(composer.canSend, text)
        }
        let both = ComposerViewModel(
            composer: FanOutDraftSession(), sendScheduler: BatchRecordingScheduler(),
            to: "Ann <a@x.test> b@y.test", subject: "Plans", bodyPlain: "Body")
        XCTAssertTrue(both.canSend)
        XCTAssertEqual(both.separateRecipients, ["Ann <a@x.test>", "b@y.test"])
    }

    /// A Bcc address that also gets its own To message isn't Bcc'd on message 1 too.
    func testABccRecipientWithItsOwnMessageIsLeftOffTheFirstBcc() async {
        let scheduler = BatchRecordingScheduler()
        let composer = ComposerViewModel(
            composer: FanOutDraftSession(), sendScheduler: scheduler,
            to: "ada@x.test", cc: "Bob <bob@x.test>", bcc: "BOB@x.test, boss@x.test, Ada <ada@x.test>",
            subject: "Plans", bodyPlain: "Body")
        let scheduled = await composer.sendSeparately()
        XCTAssertTrue(scheduled)
        XCTAssertEqual(scheduler.drafts.map { $0.to.map(\.rawValue) }, [["ada@x.test"], ["bob@x.test"]])
        XCTAssertEqual(scheduler.drafts.map { $0.bcc.map(\.rawValue) }, [["boss@x.test"], []])
        XCTAssertEqual(scheduler.snapshot?.bcc, "BOB@x.test, boss@x.test, Ada <ada@x.test>", "Undo brings back the Bcc as written")
    }

    /// A Send Separately that reached only some people comes back as Send Separately: Send
    /// gives each recipient left a message of their own, never one To with all of them.
    func testAPartlyFailedSendSeparatelyRestoresAsSendSeparately() async throws {
        let session = FanOutDraftSession()
        let scheduler = BatchRecordingScheduler()
        let composer = makeComposer(session, scheduler: scheduler)
        let partial = ComposerRestoreSnapshot(
            to: "bob@x.test, cy@x.test", cc: "", bcc: "", subject: "Plans", bodyMarkdown: "See you there",
            presentationMode: .newMessage, replyContext: nil, includesQuotedHistory: true, draftID: nil,
            sendsSeparately: true)
        composer.restore(from: partial)
        XCTAssertTrue(composer.sendsAsSeparateMessages)
        XCTAssertEqual(composer.sendActionTitle, "Send Separately")
        XCTAssertEqual(composer.restorationSnapshot.sendsSeparately, true, "a pop-out keeps it")

        let sent = await composer.performSendAction()
        XCTAssertTrue(sent)
        XCTAssertEqual(scheduler.drafts.map { $0.to.map(\.rawValue) }, [["bob@x.test"], ["cy@x.test"]])
    }

    func testSendAsOneMessageDropsTheRestoredChoice() async throws {
        let scheduler = BatchRecordingScheduler()
        let composer = makeComposer(FanOutDraftSession(), scheduler: scheduler)
        composer.restore(from: ComposerRestoreSnapshot(
            to: "bob@x.test, cy@x.test", cc: "", bcc: "", subject: "Plans", bodyMarkdown: "Body",
            presentationMode: .newMessage, replyContext: nil, includesQuotedHistory: true, sendsSeparately: true))
        composer.sendAsOneMessage()
        XCTAssertEqual(composer.sendActionTitle, "Send")
        let sent = await composer.performSendAction()
        XCTAssertTrue(sent)
        XCTAssertEqual(scheduler.drafts.map { $0.to.map(\.rawValue) }, [["bob@x.test", "cy@x.test"]])

        composer.restore(from: ComposerRestoreSnapshot(
            to: "bob@x.test", cc: "", bcc: "", subject: "Plans", bodyMarkdown: "Body",
            presentationMode: .newMessage, replyContext: nil, includesQuotedHistory: true, sendsSeparately: true))
        XCTAssertFalse(composer.sendsAsSeparateMessages, "one recipient left is an ordinary Send")
        XCTAssertEqual(composer.sendActionTitle, "Send")
    }

    // MARK: Sync Node (an async draft handler)

    func testANodeComposerFansOutAndItsRestoreDeletesTheCopiesOnTheNode() async throws {
        let mutations = FanOutMutations()
        let ids = FanOutIDs()
        let handler = NodeAuthorityComposerDraftHandler(
            accountID: AccountID("acc_node"), from: EmailAddress("me@x.test"),
            actor: Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser),
            mutations: mutations, idGenerator: { ids.next() })
        let scheduler = BatchRecordingScheduler()
        let composer = ComposerViewModel(
            composer: UnavailableComposerDraftHandler(), asyncComposer: handler, sendScheduler: scheduler,
            to: "ada@x.test", cc: "bob@x.test", bcc: "boss@x.test", subject: "Plans", bodyPlain: "See you there")
        XCTAssertTrue(composer.canSendSeparately)

        let sent = await composer.sendSeparately()
        XCTAssertTrue(sent)
        XCTAssertEqual(scheduler.drafts.map(\.id.rawValue), ["drf_1", "drf_2"])
        XCTAssertEqual(scheduler.drafts.map { $0.bcc.map(\.rawValue) }, [["boss@x.test"], []])
        XCTAssertEqual(composer.lastDraftID, "drf_1")

        composer.restore(from: try XCTUnwrap(scheduler.snapshot))
        await composer.fanOutDiscard?.value
        let deleted = await mutations.deleted
        XCTAssertEqual(deleted, ["drf_2"])
        try await composer.saveDraft()
        let lastSaved = await mutations.saved.last
        XCTAssertEqual(lastSaved?.id.rawValue, "drf_1", "the session stays on the composer's draft")
        XCTAssertEqual(lastSaved?.cc.map(\.rawValue), ["bob@x.test"])
    }

    func testANodeSaveFailureMidwayDeletesTheCopiesOnTheNode() async throws {
        let mutations = FanOutMutations(failingSave: 3)
        let ids = FanOutIDs()
        let handler = NodeAuthorityComposerDraftHandler(
            accountID: AccountID("acc_node"), from: EmailAddress("me@x.test"),
            actor: Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser),
            mutations: mutations, idGenerator: { ids.next() })
        let scheduler = BatchRecordingScheduler()
        let composer = ComposerViewModel(
            composer: UnavailableComposerDraftHandler(), asyncComposer: handler, sendScheduler: scheduler,
            to: "ada@x.test, bob@x.test, cy@x.test", subject: "Plans", bodyPlain: "Body")
        let sent = await composer.sendSeparately()
        XCTAssertFalse(sent)
        XCTAssertTrue(scheduler.drafts.isEmpty)
        let deleted = await mutations.deleted
        XCTAssertEqual(deleted, ["drf_2"])
        let lastSaved = await mutations.saved.last
        XCTAssertEqual(lastSaved?.id.rawValue, "drf_1")
        XCTAssertEqual(lastSaved?.to.count, 3)
        XCTAssertEqual(composer.statusMessage, ComposerViewModel.sendSeparatelyFailedStatus)
    }

    // MARK: Mac (the runtime's per-account draft handler)

    func testTheMacComposerFansOutAndUndoDiscardsTheCopies() async throws {
        let saved = UserDefaults.standard.string(forKey: ComposerFromAccountPreference.key)
        defer { UserDefaults.standard.set(saved, forKey: ComposerFromAccountPreference.key) }
        let fixture = try TwoDirectAccountsFixture(testCase: self)
        let sleeper = NodeTestSleeper()
        let runtime = try PlainpostAppRuntime(
            configuration: PlainpostAppRuntimeConfiguration(
                databaseURL: fixture.databaseURL, serviceClient: RuntimeServiceClientFake()),
            notificationScheduler: NoopLocalNotificationScheduler(),
            undoSendSleep: { try await sleeper.sleep($0) }
        )
        defer { Task { await runtime.shutdown() } }
        let composer = runtime.makeComposerViewModel()
        composer.prepareNewMessage()
        composer.selectFromAccount(fixture.second.id)
        composer.to = "ada@x.test, bob@x.test"
        composer.cc = "cy@x.test"
        composer.bcc = "boss@x.test"
        composer.subject = "Plans"
        composer.bodyMarkdown = "See you there"
        XCTAssertTrue(composer.canSendSeparately)

        let sent = await composer.sendSeparately()
        XCTAssertTrue(sent)
        let store = try fixture.store()
        let firstID = try XCTUnwrap(composer.lastDraftID)
        let snapshot = try XCTUnwrap({ () -> ComposerRestoreSnapshot? in
            if case let .pending(snapshot, _) = (composer.sendScheduler as? UndoSendCoordinator)?.snackbarState { return snapshot }
            return nil
        }())
        let fanOut = try XCTUnwrap(snapshot.fanOutDraftIDs)
        XCTAssertEqual(fanOut.count, 2)
        XCTAssertEqual(Set(fanOut + [firstID]).count, 3, "distinct drafts")
        let first = try store.draft(id: DraftID(firstID))
        XCTAssertEqual(first.to.map(\.rawValue), ["ada@x.test"])
        XCTAssertEqual(first.bcc.map(\.rawValue), ["boss@x.test"])
        XCTAssertEqual(first.accountID, fixture.second.id)
        for id in fanOut {
            let copy = try store.draft(id: DraftID(id))
            XCTAssertTrue(copy.cc.isEmpty && copy.bcc.isEmpty)
            XCTAssertEqual(copy.accountID, fixture.second.id)
        }

        let coordinator = try XCTUnwrap(composer.sendScheduler as? UndoSendCoordinator)
        let undone = await coordinator.undo()
        let restored = try XCTUnwrap(undone)
        composer.restore(from: restored)
        for id in fanOut {
            XCTAssertThrowsError(try store.draft(id: DraftID(id)), "the copies are gone from Drafts")
        }
        XCTAssertEqual(composer.lastDraftID, firstID)
        XCTAssertEqual(composer.to, "ada@x.test, bob@x.test")
        try await composer.saveDraft()
        XCTAssertEqual(try store.draft(id: DraftID(firstID)).cc.map(\.rawValue), ["cy@x.test"],
                       "saved back to the composer's own draft")
    }

    // MARK: Helpers

    private func makeComposer(_ session: FanOutDraftSession, scheduler: any ComposerSendScheduling) -> ComposerViewModel {
        ComposerViewModel(
            composer: session, sendScheduler: scheduler,
            to: "ada@x.test, Ada@x.test", cc: "bob@x.test, cy@x.test", bcc: "boss@x.test",
            subject: "Plans", bodyPlain: "See you there")
    }
}

/// Records the batch the composer hands to the Undo window.
@MainActor
final class BatchRecordingScheduler: ComposerSendScheduling {
    var isSendPending = false
    var accepts = true
    private(set) var drafts: [Draft] = []
    private(set) var snapshot: ComposerRestoreSnapshot?

    func schedule(draft: Draft, restoring snapshot: ComposerRestoreSnapshot) -> Bool {
        schedule(drafts: [draft], restoring: snapshot)
    }

    func schedule(drafts: [Draft], restoring snapshot: ComposerRestoreSnapshot) -> Bool {
        guard accepts else { return false }
        self.drafts = drafts
        self.snapshot = snapshot
        return true
    }
}

/// One draft per session, like the runtime's handlers. Its discard always forgets the session's
/// draft, so the composer must put it back itself.
final class FanOutDraftSession: ComposerDraftSessionHandling, @unchecked Sendable {
    private let lock = NSLock()
    private var drafts: [String: Draft] = [:]
    private var discardedIDs: [String] = []
    private var saves = 0
    private var nextID = 0
    private let failingSave: Int?
    private let identity = ComposerDraftIdentity()

    init(failingSave: Int? = nil) { self.failingSave = failingSave }

    var storedIDs: [String] { lock.withLock { drafts.keys.sorted() } }
    var discarded: [String] { lock.withLock { discardedIDs } }
    func stored(_ id: String) -> Draft? { lock.withLock { drafts[id] } }
    var currentID: String {
        identity.current(orCreate: { DraftID("none") }).rawValue
    }

    func saveDraft(input: ComposerDraftInput) throws -> Draft {
        let id = identity.current(orCreate: { [self] in
            lock.withLock { nextID += 1; return DraftID("drf_\(nextID)") }
        })
        let attempt = lock.withLock { saves += 1; return saves }
        if attempt == failingSave { throw PlainpostError.validationFailed("Couldn't save") }
        let draft = try ComposerDraftBuilder.makeDraft(
            input: input, id: id, accountID: AccountID("acc_direct"), from: EmailAddress("me@x.test"),
            actor: Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser))
        lock.withLock { drafts[id.rawValue] = draft }
        return draft
    }

    func beginNewDraftSession() { identity.reset() }
    func restoreDraftSession(draftID: String, revision: Int64?) { identity.restore(DraftID(draftID), revision: revision) }
    func discardDraft(draftID: String) throws {
        lock.withLock {
            discardedIDs.append(draftID)
            drafts[draftID] = nil
        }
        identity.reset()
    }
}

private struct PlainDraftHandler: ComposerHandling {
    func saveDraft(input: ComposerDraftInput) throws -> Draft {
        try ComposerDraftBuilder.makeDraft(
            input: input, id: DraftID("drf_plain"), accountID: AccountID("acc"), from: EmailAddress("me@x.test"),
            actor: Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser))
    }
}

private final class FanOutIDs: @unchecked Sendable {
    private let lock = NSLock()
    private var value = 0
    func next() -> DraftID { lock.withLock { value += 1; return DraftID("drf_\(value)") } }
}

private actor FanOutMutations: MailMutationServing {
    private(set) var saved: [Draft] = []
    private(set) var deleted: [String] = []
    private var saves = 0
    private let failingSave: Int?

    init(failingSave: Int? = nil) { self.failingSave = failingSave }

    func apply(canonicalOperation: Data) async throws -> MailMutationResult {
        MailMutationResult(idempotencyKey: "unused", state: "applied")
    }

    func perform(_ intent: MailMutationIntent) async throws -> MailMutationResult {
        switch intent {
        case let .saveDraft(draft):
            saves += 1
            if saves == failingSave { throw URLError(.notConnectedToInternet) }
            saved.append(draft)
        case let .deleteDraft(id):
            deleted.append(id.rawValue)
        default:
            break
        }
        return MailMutationResult(idempotencyKey: "op", state: "applied")
    }

    func perform(_ intent: MailMutationIntent, idempotencyKey _: String) async throws -> MailMutationResult {
        try await perform(intent)
    }
}
