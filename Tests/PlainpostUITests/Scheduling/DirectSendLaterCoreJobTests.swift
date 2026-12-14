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

/// A Direct account's Send Later through a real writer core (CR-12, core-account-registry design §3.1): the core
/// opened with the platform's `deviceJobs` (`PlainpostDevicePlatform`), the store's core writer installed (the Mac
/// app's over XPC to the service's core, whose job runner sends it with the app quit), the shared `ScheduledMailModel`
/// over `CoreScheduledMailClient`, the runner on its real clock, a plaintext loopback SMTP server.
@MainActor
final class DirectSendLaterCoreJobTests: XCTestCase {
    private static let accountID = AccountID("acc_send_later_core")
    private static let email = "later@example.test"
    private static let password = "smtp-secret"

    private var core: PlainpostCore?
    private var store: SQLiteMailStore!
    private var smtp: LocalSMTPServer!
    private var held: Set<DraftID> = []

    override func tearDown() async throws {
        if let core {
            CoreMailStoreWriter.uninstall(from: core)
            core.close()
        }
        smtp?.stop()
        store = nil
    }

    /// Opens the writer core as `platform`'s app does, with the account registered and a Direct source.
    private func open(_ platform: PlainpostDevicePlatform) async throws {
        smtp = LocalSMTPServer(username: Self.email, password: Self.password)
        try await smtp.start()
        let databaseURL = SQLiteTestFiles.databaseURL("send-later-core")
        let directory = PlainpostCoreRuntime.dataDirectory(besideDatabase: databaseURL)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        let host = CoreSecretHost(vault: InMemoryCredentialVault(records: [
            MailCredentialKeys.imapPassword(Self.accountID): Data(Self.password.utf8),
            MailCredentialKeys.smtpPassword(Self.accountID): Data(Self.password.utf8),
        ]))
        PlainpostCoreRuntime.startForTesting()
        let core = try PlainpostCore(
            configuration: .init(dataDirectory: directory, role: .writer, deviceJobs: platform.deviceJobs),
            hostHandler: { request in
                guard let result = try await host.answer(request) else { throw CancellationError() }
                return result
            })
        self.core = core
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
        let account = Account(id: Self.accountID, displayName: "Later", email: EmailAddress(Self.email),
                              imapHost: "127.0.0.1", smtpHost: "127.0.0.1")
        try store.cacheAccountSetup(
            account: account,
            inbox: Mailbox(id: MailboxID("mbx_acc_send_later_core_inbox"), accountID: account.id, name: "INBOX", path: "INBOX",
                           specialUse: "\\Inbox"),
            source: try AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                                          logicalMailboxID: nil, providerIdentity: nil, generation: 1))
    }

    /// The core's answers, from the core this test opened with the platform's row (in an app, every core it opens
    /// has the same row: the test process's shared reader core has this build's).
    private func gate() throws -> SyncNodeFeatureGate {
        let reads = CoreReadClient(reader: CoreMailStoreReader(core: try XCTUnwrap(core)))
        return SyncNodeFeatureGate(answers: { accountID, membership in
            try reads.featureAvailability(accountIDs: [accountID], features: SyncNodeFeature.allCases.map(\.coreFeature),
                                          membership: membership)
        })
    }

    private func draft(_ id: String) throws -> Draft {
        let draft = Draft(id: DraftID(id), accountID: Self.accountID, from: EmailAddress(Self.email),
                          to: [EmailAddress("friend@example.test")], cc: [], bcc: [], subject: "Later \(id)",
                          bodyPlain: "Hi!", createdBy: "local-user", aiGenerated: false, sourceThreadID: nil)
        _ = try XCTUnwrap(store.coreMailWriter).saveDraft(draft, expectedHash: nil)
        return draft
    }

    /// The model as the runtime installs it, over the store: a Direct account's Send Later never reaches a Node.
    private func model(gate: SyncNodeFeatureGate) throws -> ScheduledMailModel {
        let writer = try XCTUnwrap(store.coreMailWriter)
        let store = store!
        let drafts = HeldLocalDrafts(
            draft: { id in try? store.draft(id: id) },
            held: { [unowned self] in held.compactMap { try? store.draft(id: $0) }.filter { $0.scheduledSendAt != nil } },
            save: { [unowned self] draft in
                held.insert(draft.id)
                _ = try writer.saveDraft(draft, expectedHash: nil)
            },
            discard: { draft in try writer.deleteDraft(draft.id, expectedHash: nil) },
            snapshot: { ComposerRestoreSnapshot(savedDraft: $0, sourceMessageID: nil) })
        return ScheduledMailModel(
            service: ScheduledSendService(scheduling: CoreScheduledMailClient(store: store), uploader: NoNodeDraftUploader()),
            gate: gate, accounts: { [Self.accountID] }, localDrafts: drafts, sentMessageID: { _, _ in nil })
    }

    private func jobs() throws -> [CoreAPIV1.CoreJob] {
        try store.coreReads().jobs(.init(accountID: Self.accountID.rawValue)).filter { $0.jobKind == .directSendLater }
    }

    private func waitUntil(timeout: Duration = .seconds(30), _ condition: @MainActor () async throws -> Bool) async throws {
        let deadline = ContinuousClock.now + timeout
        while ContinuousClock.now < deadline {
            if try await condition() { return }
            try await Task.sleep(for: .milliseconds(50))
        }
        XCTFail("Condition was not met within \(timeout).")
    }

    #if os(macOS)
    /// The Mac: the core runs the Send Later itself. It is listed "From this Mac", sent once at its time by the core's
    /// runner (the service's, with nothing of the app's involved), and its held copy settles as sent.
    func testTheMacSendsADirectSendLaterOnceFromItsCore() async throws {
        try await open(.mac)
        let gate = try gate()
        XCTAssertEqual(gate.availability(of: .scheduledSend, for: Self.accountID), .availableOnDevice)
        XCTAssertEqual(gate.availability(of: .followUp, for: Self.accountID), .availableOnDevice)
        let subject = try model(gate: gate)
        let draft = try draft("drf_later_mac")
        let dueAt = Date().addingTimeInterval(3).rounded()

        let receipt = try await subject.schedule(draft, at: dueAt)
        XCTAssertEqual(receipt.draftID, draft.id)
        let job = try XCTUnwrap(try jobs().first)
        XCTAssertEqual(job.state, .scheduled)
        XCTAssertEqual(job.undoSend?.draftID, draft.id.rawValue)
        XCTAssertEqual(subject.scheduled.map(\.jobID), [receipt.jobID])
        let row = try XCTUnwrap(subject.scheduled.first)
        XCTAssertTrue(row.isOnDevice)
        XCTAssertEqual(row.origin, "From this Mac")
        XCTAssertEqual(row.subject, "Later drf_later_mac", "read from the stored draft the job holds")
        XCTAssertEqual(row.recipients, "friend@example.test")
        XCTAssertNotNil(try store.draft(id: draft.id).scheduledSendAt, "held out of Drafts until it goes")

        // The model is gone (the app quit): the core sends it at its time, once.
        try await waitUntil { await self.smtp.acceptedMessages().count == 1 }
        try await waitUntil { (try self.jobs()).first?.state == .done }
        try await Task.sleep(for: .seconds(1.5))
        let accepted = await smtp.acceptedMessages()
        XCTAssertEqual(accepted.count, 1, "sent once")
        XCTAssertThrowsError(try store.draft(id: draft.id), "the sent draft leaves Drafts")

        await subject.reload()
        XCTAssertTrue(subject.scheduled.isEmpty)
        XCTAssertNil(subject.sendOutcomes[draft.id]?.problem, "a sent message leaves no Not Sent mark")
    }

    /// Cancel on a row this device sends: the core's job goes, nothing is sent, the draft is back in Drafts.
    func testCancellingADeviceSendLaterReturnsTheDraft() async throws {
        try await open(.mac)
        let subject = try model(gate: try gate())
        let draft = try draft("drf_later_cancel")
        _ = try await subject.schedule(draft, at: Date().addingTimeInterval(600))
        let row = try XCTUnwrap(subject.scheduled.first)
        await subject.cancel(row)
        XCTAssertTrue(subject.scheduled.isEmpty)
        XCTAssertNil(try store.draft(id: draft.id).scheduledSendAt, "back in Drafts")
        XCTAssertNotEqual(try jobs().first?.state, .scheduled)
        let accepted = await smtp.acceptedMessages()
        XCTAssertTrue(accepted.isEmpty)
    }

    /// Edit in place (#96): the edit is saved through the store's core writer with the job named, which keeps the job
    /// (its ID and time) and moves its pin, so at its time the core sends the edit, once, not `draftChanged`.
    func testAnEditedDeviceSendLaterSendsTheEditAtItsTime() async throws {
        try await open(.mac)
        let subject = try model(gate: try gate())
        let draft = try draft("drf_later_edit")
        let dueAt = Date().addingTimeInterval(4).rounded()
        let receipt = try await subject.schedule(draft, at: dueAt)
        let row = try XCTUnwrap(subject.scheduled.first)
        XCTAssertTrue(row.canEdit)
        let opened = await subject.openForEdit(row)
        XCTAssertNotNil(opened, subject.errorMessage ?? "")

        let edited = draft.replacingContent(subject: "Edited later", bodyMarkdown: "Edited at the last minute.")
            .scheduling(sendAt: dueAt, followUpAt: nil, followUpAlerts: nil)
        let actor = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)
        try store.createDirectDraft(edited, actor: actor, expectedDirectSourceGeneration: 1,
                                    revision: DraftRevisionCheck(sendLaterJobID: row.jobID))
        try await subject.saveEdit(edited, jobID: row.jobID)
        XCTAssertEqual(subject.scheduled.map(\.jobID), [receipt.jobID], "the same job, still scheduled")
        XCTAssertEqual(subject.scheduled.first?.subject, "Edited later")

        try await waitUntil { await self.smtp.acceptedMessages().count == 1 }
        try await waitUntil { (try self.jobs()).first?.state == .done }
        let accepted = await smtp.acceptedMessages()
        XCTAssertEqual(accepted.count, 1)
        XCTAssertTrue(accepted.first.map { $0.data.contains("Edited at the last minute.") } ?? false,
                      "the edit went out")
        XCTAssertNil(try jobs().first?.failure)
    }

    /// A Send Later with a follow-up (Alert Me on): both are this core's jobs, and the follow-up's alert is what the
    /// notifier reads from them (`DeviceJobAlerts`), with the sender's address the core tells replies by.
    func testADeviceSendLaterWithAFollowUpIsTwoCoreJobsAndOneAlert() async throws {
        try await open(.mac)
        let subject = try model(gate: try gate())
        let sendAt = Date().addingTimeInterval(600)
        let followUpAt = sendAt.addingTimeInterval(86_400)
        let draft = try draft("drf_later_follow").scheduling(sendAt: nil, followUpAt: followUpAt, followUpAlerts: true)
        let receipt = try await subject.schedule(draft, at: sendAt)
        let followUpJobID = try XCTUnwrap(receipt.followUpJobID)
        XCTAssertNil(receipt.reminderProblem)
        let all = try store.coreReads().jobs(.init(accountID: Self.accountID.rawValue))
        let followUp = try XCTUnwrap(all.first { $0.jobID == followUpJobID })
        XCTAssertEqual(followUp.jobKind, .directFollowUp)
        XCTAssertEqual(followUp.followUp?.from, Self.email)
        let alerts = DeviceJobAlerts(jobs: all) { _ in nil }
        XCTAssertEqual(alerts.followUps.map(\.jobID), [followUpJobID])
        XCTAssertEqual(alerts.followUps.first?.recipients, ["friend@example.test"])
        XCTAssertEqual(alerts.followUps.first?.dueAt.timeIntervalSince1970 ?? 0, followUpAt.timeIntervalSince1970, accuracy: 1)
    }
    #endif

    /// The iPhone declares no device jobs: a Direct account's Send Later and follow-ups answer needsSync (the sheet),
    /// and the core refuses a schedule that reaches it anyway, holding nothing.
    func testTheIPhoneLeavesADirectSendLaterToPlainpostSync() async throws {
        try await open(.iPhone)
        let gate = try gate()
        let answer = gate.answer(of: .scheduledSend, for: Self.accountID)
        XCTAssertEqual(answer.availability, .hidden)
        XCTAssertEqual(answer.reason, .needsSync)
        XCTAssertEqual(gate.answer(of: .followUp, for: Self.accountID).reason, .needsSync)
        let draft = try draft("drf_later_phone")
        do {
            try await CoreScheduledMailClient(store: store).schedule(
                jobID: "send-phone", content: .send(ScheduledSendPayload(draft: draft)), dueAt: Date().addingTimeInterval(600),
                accountID: Self.accountID)
            XCTFail("the iPhone's core keeps no Send Later")
        } catch let error as ScheduledMailError {
            XCTAssertEqual(error, .needsSync)
        }
        XCTAssertTrue(try jobs().isEmpty)
    }
}

/// A Direct account's Send Later uploads nothing: any call here is a bug.
private struct NoNodeDraftUploader: NodeDraftUploading {
    func upload(_ draft: Draft, baseRevision: String?) async throws -> NodeDraftUploadOutcome {
        XCTFail("a device Send Later never uploads its draft to a Node")
        return .failed("no Node")
    }
}

private extension Date {
    func rounded() -> Date { Date(timeIntervalSince1970: timeIntervalSince1970.rounded(.up)) }
}
