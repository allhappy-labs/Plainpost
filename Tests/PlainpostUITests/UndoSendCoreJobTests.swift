import Foundation
import PlainpostAccounts
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
@testable import PlainpostDB
import PlainpostProtocolTypes
import PlainpostSecrets
import PlainpostTestSupport
@testable import PlainpostUI
import XCTest
import PlainpostNodeSeeding

/// Undo Send on a Direct account through a real writer core, as both apps run it (P6-j2, decision 13): the store's
/// core writer installed (`CoreMailStoreWriter`: the iPhone's own core, the Mac app's over XPC to the service's),
/// `CoreUndoSendJobs` over the store, the core's job runner on its real clock, a plaintext loopback SMTP server.
@MainActor
final class UndoSendCoreJobTests: XCTestCase {
    private static let accountID = AccountID("acc_undo_core")
    private static let email = "undo@example.test"
    private static let password = "smtp-secret"
    private static let nodeID = "6f1c2a8e-4b7d-4c1e-9a3f-2d5e8b9c0a1f"

    private var core: PlainpostCore!
    private var store: SQLiteMailStore!
    private var smtp: LocalSMTPServer!

    override func setUp() async throws {
        smtp = LocalSMTPServer(username: Self.email, password: Self.password)
        try await smtp.start()
        let databaseURL = SQLiteTestFiles.databaseURL("undo-core")
        let directory = PlainpostCoreRuntime.dataDirectory(besideDatabase: databaseURL)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        let vault = InMemoryCredentialVault(records: [
            MailCredentialKeys.imapPassword(Self.accountID): Data(Self.password.utf8),
            MailCredentialKeys.smtpPassword(Self.accountID): Data(Self.password.utf8),
        ])
        let host = CoreSecretHost(vault: vault)
        PlainpostCoreRuntime.startForTesting()
        core = try PlainpostCore(
            configuration: .init(dataDirectory: directory, role: .writer, debugHooks: true),
            hostHandler: { request in
                guard let result = try await host.answer(request) else { throw CancellationError() }
                return result
            })
        try core.registerAccount(.init(
            accountID: Self.accountID.rawValue, email: Self.email, username: Self.email,
            servers: .init(imap: .init(host: "127.0.0.1", port: 1, security: .onThisMac),
                           smtp: .init(host: "127.0.0.1", port: Int(smtp.port), security: .onThisMac)),
            authKind: .password,
            secretRefs: .init(imapPassword: PlainpostCore.secretRef(Self.accountID, .imapPassword),
                              smtpPassword: PlainpostCore.secretRef(Self.accountID, .smtpPassword))))
        CoreMailStoreWriter.install(on: core)
        store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        let account = Account(id: Self.accountID, displayName: "Undo", email: EmailAddress(Self.email),
                              imapHost: "127.0.0.1", smtpHost: "127.0.0.1")
        try store.cacheAccountSetup(
            account: account,
            inbox: Mailbox(id: MailboxID("mbx_acc_undo_core_inbox"), accountID: account.id, name: "INBOX", path: "INBOX",
                           specialUse: "\\Inbox"),
            source: try AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                                          logicalMailboxID: nil, providerIdentity: nil, generation: 1))
        XCTAssertNotNil(store.coreMailWriter)
    }

    override func tearDown() async throws {
        if let core {
            CoreMailStoreWriter.uninstall(from: core)
            core.close()
        }
        smtp?.stop()
        store = nil
    }

    private func draft(_ id: String) throws -> Draft {
        let draft = Draft(id: DraftID(id), accountID: Self.accountID, from: EmailAddress(Self.email),
                          to: [EmailAddress("friend@example.test")], cc: [], bcc: [], subject: "Undo me \(id)",
                          bodyPlain: "Hi!", createdBy: "local-user", aiGenerated: false, sourceThreadID: nil)
        _ = try store.coreMailWriter?.saveDraft(draft, expectedHash: nil)
        return draft
    }

    private func coordinator(delay: Duration = .milliseconds(200)) -> UndoSendCoordinator {
        let coordinator = UndoSendCoordinator(
            sender: UnconfiguredDirectComposerSender(), delay: delay,
            nodeOutcomePolls: 40, nodeOutcomeInterval: .milliseconds(250))
        coordinator.directJobs = CoreUndoSendJobs(store: store)
        return coordinator
    }

    private func jobs() throws -> [CoreAPIV1.CoreJob] {
        try store.coreReads().jobs(.init(accountID: Self.accountID.rawValue))
    }

    private func waitUntil(timeout: Duration = .seconds(30), _ condition: @MainActor () async throws -> Bool) async throws {
        let deadline = ContinuousClock.now + timeout
        while ContinuousClock.now < deadline {
            if try await condition() { return }
            try await Task.sleep(for: .milliseconds(50))
        }
        XCTFail("Condition was not met within \(timeout).")
    }

    /// The happy path: Send schedules the core job, the window ends, the core sends it once and the snackbar says so.
    func testTheCoreSendsTheJobWhenTheWindowEnds() async throws {
        let draft = try draft("drf_core_sent")
        let subject = coordinator()
        let snapshot = ComposerRestoreSnapshot(savedDraft: draft, sourceMessageID: nil)
        XCTAssertTrue(subject.schedule(draft: draft, restoring: snapshot))
        try await waitUntil { (try self.jobs()).count == 1 }
        XCTAssertEqual(try jobs().first?.expectedSourceGeneration, 1, "fenced at the generation read at Send")
        try await waitUntil { subject.snackbarState == .sent }
        let accepted = await smtp.acceptedMessages()
        XCTAssertEqual(accepted.count, 1)
        XCTAssertEqual(try jobs().first?.state, .done)
    }

    /// Undo inside the window cancels the core's job: nothing is sent.
    func testUndoCancelsTheCoreJob() async throws {
        let draft = try draft("drf_core_undo")
        let subject = coordinator(delay: .seconds(5))
        let snapshot = ComposerRestoreSnapshot(savedDraft: draft, sourceMessageID: nil)
        subject.schedule(draft: draft, restoring: snapshot)
        try await waitUntil { (try self.jobs()).count == 1 }
        let restored = await subject.undo()
        XCTAssertEqual(restored, snapshot)
        XCTAssertTrue(try jobs().isEmpty, "the cancelled job is gone")
        try await Task.sleep(for: .seconds(1))
        let accepted = await smtp.acceptedMessages()
        XCTAssertTrue(accepted.isEmpty)
    }

    /// "Quit during the window": the coordinator is torn down mid-window (the app quit). The core still sends the
    /// message when the window ends, once.
    func testQuitDuringTheWindowTheCoreSendsOnce() async throws {
        let draft = try draft("drf_core_quit")
        weak var released: UndoSendCoordinator?
        do {
            let subject = coordinator(delay: .seconds(1))
            subject.schedule(draft: draft, restoring: ComposerRestoreSnapshot(savedDraft: draft, sourceMessageID: nil))
            try await waitUntil { (try self.jobs()).count == 1 }
            released = subject
        }
        try await waitUntil { released == nil }
        XCTAssertEqual(try jobs().first?.state, .scheduled, "torn down mid-window, and nothing cancelled the job")

        try await waitUntil { await self.smtp.acceptedMessages().count == 1 }
        try await waitUntil { (try self.jobs()).first?.state == .done }
        try await Task.sleep(for: .seconds(1))
        let accepted = await smtp.acceptedMessages()
        XCTAssertEqual(accepted.count, 1, "sent once")
        XCTAssertThrowsError(try store.draft(id: draft.id), "the sent draft leaves Drafts")

        // The next run finds nothing unfinished to adopt.
        XCTAssertTrue(CoreUndoSendJobs(store: store).unfinishedJobs().isEmpty)
    }

    /// "Account moved during the window": the account moved to a Sync Node after Send. The core's claim fails the
    /// job (`sourceChanged`), nothing is sent, the draft stays in Drafts, and the snackbar says why.
    func testAccountMovedDuringTheWindowFailsTheJobAndKeepsTheDraft() async throws {
        let draft = try draft("drf_core_moved")
        let subject = coordinator(delay: .seconds(1))
        let snapshot = ComposerRestoreSnapshot(savedDraft: draft, sourceMessageID: nil)
        subject.schedule(draft: draft, restoring: snapshot)
        try await waitUntil { (try self.jobs()).count == 1 }

        let source = try store.mailSource(accountID: Self.accountID)
        _ = try CoreNodeMirrorStore(core: core, appStore: store).replaceMailSource(
            source.nodeBacked(nodeID: Self.nodeID, logicalMailboxID: String(repeating: "A", count: 43),
                              providerIdentity: Self.email),
            expectedGeneration: source.generation)

        try await waitUntil { subject.hasFailedSend }
        XCTAssertEqual(subject.snackbarState, .failed(snapshot: snapshot, reason: UndoSendDirectJobFailure.sourceChanged.reason))
        let job = try XCTUnwrap(try jobs().first)
        XCTAssertEqual(job.state, .failed)
        XCTAssertEqual(job.failure, .sourceChanged)
        XCTAssertEqual(try store.draft(id: draft.id).id, draft.id, "the draft stays in Drafts")
        let accepted = await smtp.acceptedMessages()
        XCTAssertTrue(accepted.isEmpty)
    }

    /// The core's jobs that can't be read (the Mac service unreachable) read as `.unreadable`, kept and read
    /// again, never as gone (`.unknown`).
    func testAJobThatCannotBeReadIsUnreadableNotGone() async throws {
        let job = UndoSendNodeJob(accountID: Self.accountID, jobID: "undo-send-unread", draftID: DraftID("drf_unread"),
                                  setsReminder: false)
        let unread = CoreUndoSendJobs(store: store, readJobs: { _ in throw CoreReadBoundaryError.noCoreReader(function: "jobs") })
        let outcome = await unread.outcome(of: job)
        XCTAssertEqual(outcome, .unreadable)
        XCTAssertEqual(DirectJobHandoff.state(outcome), .waiting)
        // A listed store answers `.unknown` for a job it doesn't hold.
        let missing = await CoreUndoSendJobs(store: store).outcome(of: job)
        XCTAssertEqual(missing, .unknown)
    }

    /// A draft of an account the core doesn't send for (a Sync Node account) isn't a job.
    func testANodeAccountIsNotADirectJob() async throws {
        let draft = try draft("drf_core_node")
        let source = try store.mailSource(accountID: Self.accountID)
        _ = try CoreNodeMirrorStore(core: core, appStore: store).replaceMailSource(
            source.nodeBacked(nodeID: Self.nodeID, logicalMailboxID: String(repeating: "A", count: 43),
                              providerIdentity: Self.email),
            expectedGeneration: source.generation)
        XCTAssertNil(CoreUndoSendJobs(store: store).directSource(of: draft))
    }
}
