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

/// A Direct account's Remind Me through a real writer core, as both apps run it (P6-d1s, decision 19): the store's
/// core writer installed (`CoreMailStoreWriter`: the iPhone's own core, the Mac app's over XPC to the service's),
/// `CoreDirectReminderJobs` over the store.
@MainActor
final class DirectReminderCoreJobTests: XCTestCase {
    private static let accountID = AccountID("acc_remind_core")
    private static let email = "remind@example.test"
    private static let login = " Login@Alias.example.test "

    private var core: PlainpostCore!
    private var store: SQLiteMailStore!

    override func setUp() async throws {
        let databaseURL = SQLiteTestFiles.databaseURL("remind-core")
        let directory = PlainpostCoreRuntime.dataDirectory(besideDatabase: databaseURL)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        let host = CoreSecretHost(vault: InMemoryCredentialVault(records: [:]))
        PlainpostCoreRuntime.startForTesting()
        core = try PlainpostCore(
            configuration: .init(dataDirectory: directory, role: .writer),
            hostHandler: { request in
                guard let result = try await host.answer(request) else { throw CancellationError() }
                return result
            })
        CoreMailStoreWriter.install(on: core)
        // The account and a stored Inbox message, as a sync left them: written through a test seeding attach.
        CoreAttachSeedingForTesting.isOn = true
        let seed = try SQLiteMailStore(path: databaseURL.path)
        try seed.migrate()
        XCTAssertTrue(seed.coreStoreSeeding)
        // Its login is an address of its own (an alias it sends as): a message from it is never a reply.
        let account = Account(id: Self.accountID, displayName: "Remind", email: EmailAddress(Self.email), username: Self.login,
                              imapHost: "127.0.0.1", smtpHost: "127.0.0.1")
        try seed.cacheAccountSetup(
            account: account,
            inbox: Mailbox(id: MailboxID("mbx_acc_remind_core_inbox"), accountID: account.id, name: "INBOX", path: "INBOX",
                           specialUse: "\\Inbox"),
            source: try AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                                          logicalMailboxID: nil, providerIdentity: nil, generation: 1))
        _ = try seed.commitIncomingMessage(
            MessageSummary(id: MessageID("m-plans"), threadID: nil, from: EmailAddress("ada@example.test"), fromDisplayName: "Ada",
                           subject: "Plans", preview: "Saturday?", smartCategory: .personal, labels: [], isSeen: true,
                           mailboxPath: "INBOX", isDeleted: false, body: "Saturday?", sentAt: Date().addingTimeInterval(-3_600)),
            metadata: .init(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: Self.accountID, mailboxPath: "INBOX", uidValidity: 1, uid: 1, notificationEligible: false)
        CoreAttachSeedingForTesting.isOn = false
        store = try SQLiteMailStore(path: databaseURL.path)
        XCTAssertFalse(store.coreStoreSeeding)
        XCTAssertNotNil(store.coreMailWriter)
    }

    override func tearDown() async throws {
        CoreAttachSeedingForTesting.isOn = false
        if let core {
            CoreMailStoreWriter.uninstall(from: core)
            core.close()
        }
        store = nil
    }

    /// The jobs as the runtime installs them: on the device where the core says the account's Remind Me runs there.
    private func makeJobs() -> CoreDirectReminderJobs {
        let gate = SyncNodeFeatureGate(answers: SyncNodeFeatureGate.coreAnswers(store: store))
        return CoreDirectReminderJobs(store: store) { gate.availability(of: .snooze, for: $0) == .availableOnDevice }
    }

    private func target(_ id: String = "m-plans") -> SnoozeTarget {
        SnoozeTarget(messageID: MessageID(id), accountID: Self.accountID, subject: "Plans", sender: "Ada")
    }

    func testScheduleListsCancelAndAnswersEachEnd() async throws {
        let jobs = makeJobs()
        XCTAssertTrue(jobs.runsOnDevice(Self.accountID), "the core runs a Direct account's Remind Me on this device")

        let due = Date(timeIntervalSince1970: (Date().timeIntervalSince1970 + 7_200).rounded())
        let reminder = try await jobs.schedule(jobID: "snooze-1", target: target(), dueAt: due, mode: .standard)
        XCTAssertEqual(reminder.jobID, "snooze-1")
        XCTAssertEqual(reminder.dueAt.timeIntervalSince1970, due.timeIntervalSince1970, accuracy: 1)
        let replay = try await jobs.schedule(jobID: "snooze-1", target: target(), dueAt: due, mode: .standard)
        XCTAssertEqual(replay.jobID, "snooze-1", "a replay answers the stored job")

        let listed = try jobs.reminders(accountID: Self.accountID)
        XCTAssertEqual(listed.map(\.jobID), ["snooze-1"])
        XCTAssertEqual(listed.first?.messageID, MessageID("m-plans"))
        XCTAssertEqual(listed.first?.mode, .standard)
        XCTAssertEqual(try jobs.reminders(accountID: nil).map(\.jobID), ["snooze-1"])

        let cancelled = await jobs.cancel(jobID: "snooze-1")
        XCTAssertEqual(cancelled, .cancelled)
        XCTAssertTrue(try jobs.reminders(accountID: Self.accountID).isEmpty)
        let again = await jobs.cancel(jobID: "snooze-1")
        XCTAssertEqual(again, .ended)
    }

    func testIfNoReplyIsADirectRemindJob() async throws {
        let jobs = makeJobs()
        let due = Date().addingTimeInterval(3_600)
        _ = try await jobs.schedule(jobID: "remind-1", target: target(), dueAt: due, mode: .ifNoReply)
        let job = try XCTUnwrap(store.coreReads().jobs(.init(accountID: Self.accountID.rawValue)).first { $0.jobID == "remind-1" })
        XCTAssertEqual(job.jobKind, .directRemind)
        XCTAssertEqual(try jobs.reminders(accountID: Self.accountID).first?.mode, .ifNoReply)
        // Every address the account sends as goes with it, so a reply from the alias doesn't count as theirs.
        XCTAssertEqual(jobs.ownAddresses(Self.accountID), [Self.email, "login@alias.example.test"])
    }

    func testOwnAddressesAreTheAddressAndALoginThatIsOne() {
        func own(_ email: String, _ username: String?) -> [String] {
            CoreDirectReminderJobs.ownAddresses(of: Account(id: Self.accountID, displayName: "R", email: EmailAddress(email),
                                                            username: username, imapHost: "h", smtpHost: "h"))
        }
        XCTAssertEqual(own("Me@Example.test", nil), ["me@example.test"], "the login defaults to the address: once")
        XCTAssertEqual(own("me@example.test", "ME@example.test"), ["me@example.test"])
        XCTAssertEqual(own("me@example.test", "Login@Fastmail.test"), ["me@example.test", "login@fastmail.test"])
        XCTAssertEqual(own("me@example.test", "jdoe"), ["me@example.test"], "a login that isn't an address")
        XCTAssertEqual(own("me@example.test", "DOMAIN\\j doe@x"), ["me@example.test"])
    }

    /// The routed request (CR-8): the core picks the device job and fences it at the account's source generation.
    func testTheRequestCarriesTheModeAndTheOwnAddresses() {
        let target = SnoozeTarget(messageID: MessageID("m"), accountID: Self.accountID, subject: "Plans", sender: "Ada", conversationKey: "c")
        let due = Date(timeIntervalSince1970: 1_800_000_000)
        let standard = CoreDirectReminderJobs.request(jobID: "j", target: target, dueAt: due, mode: .standard, ownAddresses: [Self.email])
        XCTAssertEqual(standard.scheduleKind, .snooze)
        XCTAssertEqual(standard.accountID, Self.accountID.rawValue)
        XCTAssertEqual(standard.dueAt, 1_800_000_000)
        XCTAssertEqual(standard.target.snooze, .init(messageID: "m", subject: "Plans", sender: "Ada", mode: .standard, conversationKey: "c",
                                                     ownAddresses: [Self.email]))
        for mode in [ReminderMode.ifNoReply, .regardless] {
            let remind = CoreDirectReminderJobs.request(jobID: "j", target: target, dueAt: due, mode: mode, ownAddresses: nil)
            XCTAssertEqual(remind.scheduleKind, .remind)
            XCTAssertEqual(remind.target.snooze?.mode?.rawValue, mode.rawValue)
        }
    }

    /// The device job is fenced at the account's source generation by the core itself, as Swift's fence was.
    func testTheCoreFencesTheDeviceJobAtTheSourceGeneration() async throws {
        let jobs = makeJobs()
        _ = try await jobs.schedule(jobID: "fenced", target: target(), dueAt: Date().addingTimeInterval(3_600), mode: .standard)
        let job = try XCTUnwrap(store.coreReads().jobs(.init(accountID: Self.accountID.rawValue)).first { $0.jobID == "fenced" })
        XCTAssertEqual(job.jobKind, .directSnooze)
        XCTAssertEqual(job.expectedSourceGeneration, 1)
    }

    /// Change Time's old job when its cancel isn't answered (here: no writer for a moment): kept out of the list
    /// (and so out of the alerts' reconcile), and cancelled by the next retry.
    func testASupersededJobWithoutAnAnswerIsLeftOutAndCancelledLater() async throws {
        let jobs = makeJobs()
        _ = try await jobs.schedule(jobID: "old", target: target(), dueAt: Date().addingTimeInterval(3_600), mode: .standard)
        _ = try await jobs.schedule(jobID: "new", target: target(), dueAt: Date().addingTimeInterval(7_200), mode: .standard)
        CoreMailStoreWriter.uninstall(from: core)
        let unanswered = await jobs.supersede(jobID: "old")
        XCTAssertEqual(unanswered, .noAnswer)
        await jobs.retrySuperseded()
        XCTAssertEqual(try jobs.reminders(accountID: nil).map(\.jobID), ["new"], "still on in the core, not listed")
        CoreMailStoreWriter.install(on: core)
        await jobs.retrySuperseded()
        let ended = await jobs.cancel(jobID: "old")
        XCTAssertEqual(ended, .ended, "the retry cancelled it")
        XCTAssertEqual(try jobs.reminders(accountID: nil).map(\.jobID), ["new"])
        let replaced = await jobs.supersede(jobID: "new")
        XCTAssertEqual(replaced, .cancelled)
        XCTAssertTrue(try jobs.reminders(accountID: nil).isEmpty)
    }

    /// The routed client over the store's real writer core (CR-8), as both apps install it: a Direct account's Remind Me
    /// is this device's job and is listed back; its Send Later and follow-ups, on a core whose platform declares no device
    /// jobs (the iPhone; the Mac's until CR-12), need Plainpost Sync and write nothing.
    func testTheRoutedClientOverTheRealCore() async throws {
        let client = CoreScheduledMailClient(store: store)
        try await client.schedule(jobID: "routed-1", content: .snooze(SnoozePayload(messageID: "m-plans", subject: "Plans", sender: "Ada",
                                                                                     manual: false)),
                                  dueAt: Date().addingTimeInterval(3_600), accountID: Self.accountID)
        let listed = try await client.jobs(kind: .snoozeReturn, accountID: Self.accountID)
        XCTAssertEqual(listed.map(\.jobID), ["routed-1"])
        XCTAssertEqual(listed.first?.content.snooze?.messageID, "m-plans")
        // This build's platform row (CR-12): the Mac runs a Direct Send Later itself (a draft it doesn't store is
        // refused as such), the iPhone leaves it to Plainpost Sync (DirectSendLaterCoreJobTests opens each row).
        let onDevice = PlainpostDevicePlatform.current.runs(.sendLater)
        do {
            try await client.schedule(jobID: "sl-1", content: .send(ScheduledSendPayload(draftID: "drf_a", to: [], subject: "")),
                                      dueAt: Date().addingTimeInterval(3_600), accountID: Self.accountID)
            XCTFail(onDevice ? "a Send Later of a draft that isn't stored" : "Send Later on a Direct account without device jobs")
        } catch {
            if onDevice {
                XCTAssertNotEqual(error as? ScheduledMailError, .needsSync)
            } else {
                XCTAssertEqual(error as? ScheduledMailError, .needsSync)
            }
        }
        let gate = SyncNodeFeatureGate(answers: SyncNodeFeatureGate.coreAnswers(store: store))
        let expected: SyncNodeFeatureAnswer = onDevice ? .init(availability: .availableOnDevice) : .hidden(.needsSync, definite: true)
        XCTAssertEqual(gate.answer(of: .scheduledSend, for: Self.accountID), expected)
        XCTAssertEqual(gate.answer(of: .followUp, for: Self.accountID), expected)
        try await client.cancel(jobID: "routed-1", kind: .snoozeReturn, accountID: Self.accountID)
        let after = try await client.jobs(kind: .snoozeReturn, accountID: Self.accountID)
        XCTAssertTrue(after.isEmpty)
    }

    func testRefusalsAreTold() async throws {
        let jobs = makeJobs()
        do {
            _ = try await jobs.schedule(jobID: "snooze-x", target: target("m-missing"), dueAt: Date().addingTimeInterval(3_600), mode: .standard)
            XCTFail("a message not stored")
        } catch {
            XCTAssertEqual(error, .notStored)
        }
        do {
            _ = try await jobs.schedule(jobID: "snooze-y", target: target(), dueAt: Date().addingTimeInterval(-60), mode: .standard)
            XCTFail("a time already passed")
        } catch {
            XCTAssertEqual(error, .refused)
        }
        XCTAssertTrue(try jobs.reminders(accountID: Self.accountID).isEmpty)
    }
}
