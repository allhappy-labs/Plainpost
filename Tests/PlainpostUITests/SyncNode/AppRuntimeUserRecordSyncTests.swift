import Foundation
import PlainpostTestSupport
@testable import PlainpostAccountRuntime
import PlainpostCore
@testable import PlainpostDB
import PlainpostNodeTransport
@testable import PlainpostUI
import XCTest
import PlainpostCoreTestSupport
import PlainpostNodeSeeding
import GRDB

@MainActor
final class AppRuntimeUserRecordSyncTests: XCTestCase {
    /// A registered consumer's kind reaches the core as Swift's (a host kind), active, and its waiting change is queued
    /// there under its own operation ID (P6-u4).
    func testTheRuntimeRegistersItsConsumersWithTheCoreAndQueuesTheirChanges() async throws {
        let (runtime, _) = try await makeSplitRuntime(nodeBacked: true)
        defer { Task { await runtime.shutdown() } }
        let consumer = UIRecordingConsumer(pending: [NodeUserRecordChange(operationID: "op-1", recordID: "r1", payload: Data(#"{"v":1}"#.utf8))])
        runtime.userRecordPump.register(consumer)

        await runtime.requestUserRecordSync()

        XCTAssertEqual(try runtime.store.coreUserRecordKinds()[UIRecordingConsumer.recordKind]?.host, true)
        XCTAssertEqual(try runtime.store.coreUserRecordKinds()[UIRecordingConsumer.recordKind]?.active, true)
        let queued = try runtime.store.coreUserRecordOutbox(kind: UIRecordingConsumer.recordKind)
        XCTAssertEqual(queued.map(\.operationID), ["op-1"])
        XCTAssertEqual(queued.first?.payload, Data(#"{"v":1}"#.utf8))
        // Again: the same change, nothing more.
        await runtime.requestUserRecordSync()
        XCTAssertEqual(try runtime.store.coreUserRecordOutbox(kind: UIRecordingConsumer.recordKind).map(\.operationID), ["op-1"])
    }

    func testADirectOnlyUserSyncsNothing() async throws {
        let (runtime, _) = try await makeSplitRuntime(nodeBacked: false)
        defer { Task { await runtime.shutdown() } }
        runtime.userRecordPump.register(UIRecordingConsumer(pending: [NodeUserRecordChange(operationID: "op-1", recordID: "r1", payload: Data("{}".utf8))]))
        await runtime.requestUserRecordSync()
        XCTAssertTrue(try runtime.store.coreUserRecordKinds().isEmpty)
    }

    /// Label definitions and the writer profile have no capability: with a Node account they sync though the Node
    /// offers neither rules nor templates; Direct-only, never. Splits and sender overrides are the core's sync
    /// (P6-u3): never Swift's.
    func testSplitKindsRegisterWithoutCapabilityGate() async throws {
        let splitKinds: Set<String> = [MailLabelRecordV1.kind, WriterProfile.recordKind]
        for nodeBacked in [true, false] {
            let (runtime, session) = try await makeSplitRuntime(nodeBacked: nodeBacked)
            defer { Task { await runtime.shutdown() } }
            session.syncNodeFeatures = FakeSyncNodeFeatureGate([:])
            try runtime.store.saveMailLabel(try MailLabelDefinition.validated(
                id: "work", title: "Work", description: "My job", isSmartInboxEnabled: true, scope: .allAccounts
            ))
            try runtime.store.setSenderSplitOverride(address: "anna@x.com", target: .important, now: Date())
            try runtime.store.moveInboxSplit(id: InboxSplitID("updates"), toIndex: 0, now: Date())
            try runtime.store.saveWriterProfile(WriterProfile(name: "Sam", updatedAt: Date()))

            await runtime.requestUserRecordSync()

            let kinds = try queuedHostKinds(runtime)
            XCTAssertEqual(kinds.intersection(splitKinds), nodeBacked ? splitKinds : [], "nodeBacked: \(nodeBacked)")
            XCTAssertFalse(kinds.contains("mail_rule.v1") || kinds.contains("template.v1"))
            let registered = try runtime.store.coreUserRecordKinds()
            XCTAssertNotEqual(registered[InboxSplitRecordV1.kind]?.host, true, "the core's")
            XCTAssertNotEqual(registered[SenderSplitRecordV1.kind]?.host, true, "the core's")
        }
    }

    /// Opening a returned reminder, or Done, Trash or Spam from either device's shared paths, is
    /// seen everywhere: one record queued for the Node (the core's outbox, P6-u3), and the tag gone here.
    func testOpeningOrActingOnAReturnedReminderSendsItsSeenRecord() async throws {
        let (runtime, session) = try await makeSplitRuntime(nodeBacked: true)
        defer { Task { await runtime.shutdown() } }
        let account = AccountID("acc_work")
        func returned(_ id: String) throws -> MessageID {
            try runtime.store.databasePool.write { database in
                try database.execute(
                    sql: """
                        INSERT INTO messages(id, account_id, from_email, subject, preview, smart_category, is_seen, is_deleted, sent_at, to_emails, cc_emails, mailbox_path, rfc_message_id)
                        VALUES (?, 'acc_work', 'ada@x.test', 'Plans', '', 'personal', 0, 0, 1, '', '', 'INBOX', ?)
                        """,
                    arguments: [id, "<\(id)@x.test>"]
                )
            }
            try runtime.store.applyReminderReturn(ReminderReturn(
                jobID: "job-\(id)", mailboxID: "", threadID: "", rfcMessageIDs: ["<\(id)@x.test>"], subject: "Plans", sender: "Ada", returnedAt: Date()
            ), accountID: account)
            return MessageID(id)
        }
        let opened = try returned("opened")
        let done = try returned("done")
        let starred = try returned("starred")

        session.mailbox.openMessage(opened.rawValue, from: .mailbox(destination: .smartInbox))
        XCTAssertFalse(try runtime.store.isReturnedReminder(opened))

        // The Mac and iPhone shells take `didCommit` for their folder rows when they appear.
        var folderRowsSaw: [String] = []
        session.actions.didCommit = { id, _ in folderRowsSaw.append(id) }
        session.actions.notifyCommit(done.rawValue, .archive)
        XCTAssertEqual(folderRowsSaw, [done.rawValue], "the view's closure still runs")
        XCTAssertFalse(try runtime.store.isReturnedReminder(done))

        session.actions.notifyCommit(starred.rawValue, .flag)
        XCTAssertTrue(try runtime.store.isReturnedReminder(starred), "a star isn't acting on the conversation")

        await runtime.requestUserRecordSync()
        let registered = try runtime.store.coreUserRecordKinds()
        XCTAssertNotEqual(registered[ReminderSeenRecordV1.kind]?.host, true, "the core's sync")
        XCTAssertNotEqual(registered[ReminderReturnRecordV1.kind]?.host, true, "the core's sync")
        XCTAssertEqual(try runtime.store.coreUserRecordOutbox(kind: ReminderSeenRecordV1.kind).count, 2)
        XCTAssertEqual(try runtime.store.coreUserRecordOutbox(kind: ReminderReturnRecordV1.kind).count, 0, "only the Node writes a return")
    }

    /// Calendar preferences and event links have no capability either: with a Node account
    /// they sync whatever the Node offers; Direct-only, never.
    func testRuntimeRegistersCalendarKindsOnlyWithNodeAccount() async throws {
        let calendarKinds: Set<String> = [CalendarPreferences.recordKind, CalendarEventLink.recordKind]
        for nodeBacked in [true, false] {
            let (runtime, session) = try await makeSplitRuntime(nodeBacked: nodeBacked)
            defer { Task { await runtime.shutdown() } }
            session.syncNodeFeatures = FakeSyncNodeFeatureGate([:])
            let now = Date(timeIntervalSince1970: 1_800_000_000)
            try runtime.store.saveCalendarPreferences(CalendarPreferences(zoomLink: "", lastCalendarID: "cal", lastMeeting: .none, updatedAt: now))
            try runtime.store.saveCalendarEventLink(CalendarEventLink(eventID: "event", messageID: "<m@x>", accountID: "acc_work", subject: "Hi", createdAt: now))

            await runtime.requestUserRecordSync()

            XCTAssertEqual(try queuedHostKinds(runtime).intersection(calendarKinds), nodeBacked ? calendarKinds : [], "nodeBacked: \(nodeBacked)")
        }
    }

    /// Signatures and their defaults sync like the writer profile: no capability, with a Node
    /// account only.
    func testSignatureKindsRegisterWithoutCapabilityGate() async throws {
        let signatureKinds: Set<String> = [MailSignatureRecordV1.kind, SignatureDefaultsRecordV1.kind]
        for nodeBacked in [true, false] {
            let (runtime, session) = try await makeSplitRuntime(nodeBacked: nodeBacked)
            defer { Task { await runtime.shutdown() } }
            session.syncNodeFeatures = FakeSyncNodeFeatureGate([:])
            try runtime.store.saveMailSignature(try MailSignature.validated(id: "sig_a", name: "Work", bodyMarkdown: "Sam", updatedAt: Date()))
            try runtime.store.setSignatureDefaults(accountAddress: "me@work.example", newMail: "sig_a", reply: nil, now: Date())

            await runtime.requestUserRecordSync()

            XCTAssertEqual(try queuedHostKinds(runtime).intersection(signatureKinds), nodeBacked ? signatureKinds : [], "nodeBacked: \(nodeBacked)")
        }
    }

    /// The host kinds with a change waiting in the core's outbox.
    private func queuedHostKinds(_ runtime: PlainpostAppRuntime) throws -> Set<String> {
        Set(try runtime.store.coreUserRecordKinds().filter { $0.value.host }.keys.filter {
            !(try runtime.store.coreUserRecordOutbox(kind: $0)).isEmpty
        })
    }

    /// A runtime with one account (Node-backed or Direct) and a session; the background loop is stopped, so the
    /// test's own rounds are the only ones (one that started already is serialized by the pump).
    private func makeSplitRuntime(nodeBacked: Bool) async throws -> (PlainpostAppRuntime, MailSession) {
        let account = Account(
            id: AccountID("acc_work"), displayName: "Work", email: EmailAddress("me@work.example"),
            imapHost: "imap.example", smtpHost: "smtp.example"
        )
        let nodeID = "30000000-0000-4000-8000-000000000003"
        let url = SQLiteTestFiles.databaseURL("split-sync-runtime")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        // Split as the Mac service splits it, so the mail the tests write lands in the core's file, which the
        // reminder lookups read through the core (P5-T2a).
        try SQLiteMailStore(path: url.path).migrate(splitsStore: true)
        let runtime = try PlainpostAppRuntime(
            configuration: PlainpostAppRuntimeConfiguration(databaseURL: url),
            notificationScheduler: NoopLocalNotificationScheduler()
        )
        runtime.userRecordLegacyDefaults = UserDefaults(suiteName: "split-sync-runtime-\(UUID().uuidString)")!
        if nodeBacked {
            let inbox = Mailbox(id: MailboxID("acc_work-inbox"), accountID: account.id, name: "Inbox", path: "INBOX", specialUse: "\\Inbox")
            try runtime.store.cacheAccountSetup(account: account, inbox: inbox, source: try AccountMailSource(
                accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                logicalMailboxID: nil, providerIdentity: nil, generation: 1
            ))
            try runtime.store.replaceMailSource(
                try runtime.store.mailSource(accountID: account.id).nodeBacked(
                    nodeID: nodeID, logicalMailboxID: String(repeating: "A", count: 43), providerIdentity: "me@work.example"
                ),
                expectedGeneration: 1
            )
        } else {
            try runtime.store.cacheAccounts([account])
        }
        let session = runtime.makeMailSession(
            composerPresentationPolicy: .embedded, commitDelay: .zero, deviceAccount: nil,
            initialDestination: .allInboxes, initialSelectedMessageID: nil, onAccountSetupConnected: { _ in },
            contactDirectory: nil
        )
        runtime.stopUserRecordSync()
        return (runtime, session)
    }
}

private actor UIRecordingConsumer: NodeUserRecordConsumer {
    static let recordKind = "test_kind.v1"
    nonisolated let kind = UIRecordingConsumer.recordKind
    private let pending: [NodeUserRecordChange]
    init(pending: [NodeUserRecordChange]) { self.pending = pending }
    func pendingChanges() async throws -> [NodeUserRecordChange] { pending }
    func acknowledge(operationIDs: [String]) async throws {}
    func applyRemote(_ records: [NodeUserRecord]) async throws {}
    func initialUpload() async throws -> [NodeUserRecordChange] { [] }
}
