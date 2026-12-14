#if os(macOS)
import XCTest
import PlainpostTestSupport
@testable import PlainpostCore
import PlainpostCoreBridge
import PlainpostDB
@testable import PlainpostUI
import PlainpostCoreTestSupport
import GRDB

@MainActor
final class ReminderReturnNotifierTests: XCTestCase {
    private actor Recorder: LocalNotificationScheduling {
        private(set) var sent: [PlainpostNotification] = []
        private(set) var attempts = 0
        var failures = 0
        func failNext(_ count: Int) { failures = count }
        func schedule(_ notification: PlainpostNotification) async throws {
            attempts += 1
            if failures > 0 {
                failures -= 1
                throw LocalNotificationError.authorizationDenied
            }
            sent.append(notification)
        }
    }

    private let now = Date(timeIntervalSince1970: 1_800_000_000)
    private let account = AccountID("a")

    private func new(returnedAgo seconds: TimeInterval, subject: String = "Plans") -> NewReminderReturn {
        NewReminderReturn(
            value: ReminderReturn(jobID: "j1", mailboxID: "", threadID: "", rfcMessageIDs: ["<m@x>"], subject: subject, sender: "Ada",
                                  returnedAt: now.addingTimeInterval(-seconds)),
            accountID: account, messageID: MessageID("m1"), senderAddress: "ada@x.test"
        )
    }

    private func notifier(
        _ recorder: Recorder, policy: InboxNotificationPolicy = .default, preview: Bool = true,
        silenced: @escaping (NewReminderReturn) -> Bool = { _ in false }
    ) -> ReminderReturnNotifier {
        ReminderReturnNotifier(
            scheduler: recorder, policy: { _ in policy }, previewEnabled: { preview }, isSilenced: silenced,
            userInfo: { ["plainpost.openToken": "token-\($0.rawValue)"] }
        )
    }

    func testNotifiesRecentReturn() async {
        let recorder = Recorder()
        await notifier(recorder).notify(newReturns: [new(returnedAgo: 60)], now: now)
        let sent = await recorder.sent
        XCTAssertEqual(sent.count, 1)
        XCTAssertEqual(sent.first?.id, "reminder-return-j1")
        XCTAssertEqual(sent.first?.title, "Reminder")
        XCTAssertEqual(sent.first?.body, "Ada: Plans")
        XCTAssertEqual(sent.first?.userInfo, ["plainpost.openToken": "token-m1"], "opens the conversation like a new-mail alert")
    }

    func testAPreviewOffAlertHidesSenderAndSubject() async {
        let recorder = Recorder()
        await notifier(recorder, preview: false).notify(newReturns: [new(returnedAgo: 60)], now: now)
        let sent = await recorder.sent
        XCTAssertEqual(sent.first?.title, "Reminder")
        XCTAssertEqual(sent.first?.body, "Open Plainpost to view it.")
    }

    func testAnEmptySubjectSaysNoSubject() async {
        let recorder = Recorder()
        await notifier(recorder).notify(newReturns: [new(returnedAgo: 60, subject: "  ")], now: now)
        let sent = await recorder.sent
        XCTAssertEqual(sent.first?.body, "Ada: (No subject)")
    }

    func testAFailedPostIsNotSettledAndRetriesWithoutAStorm() async {
        let recorder = Recorder()
        await recorder.failNext(1)
        let subject = notifier(recorder)
        var settled = await subject.notify(newReturns: [new(returnedAgo: 60)], now: now)
        XCTAssertEqual(settled, [], "kept for a retry")
        settled = await subject.notify(newReturns: [new(returnedAgo: 60)], now: now.addingTimeInterval(5))
        XCTAssertEqual(settled, [])
        let attempts = await recorder.attempts
        XCTAssertEqual(attempts, 1, "store changes come often: not again yet")
        settled = await subject.notify(newReturns: [new(returnedAgo: 60)], now: now.addingTimeInterval(61))
        XCTAssertEqual(settled, ["j1"])
        let sent = await recorder.sent
        XCTAssertEqual(sent.count, 1)
    }

    /// With no store change after it, a failed post still goes again at its time.
    func testAFailedPostRetriesOnItsOwnTimer() async {
        let recorder = Recorder()
        await recorder.failNext(1)
        let subject = ReminderReturnNotifier(
            scheduler: recorder, policy: { _ in .default }, previewEnabled: { true }, isSilenced: { _ in false },
            userInfo: { _ in [:] }, retryInterval: 0.05
        )
        let returned = NewReminderReturn(
            value: ReminderReturn(jobID: "j1", mailboxID: "", threadID: "", rfcMessageIDs: ["<m@x>"], subject: "Plans", sender: "Ada", returnedAt: Date()),
            accountID: account, messageID: MessageID("m1"), senderAddress: "ada@x.test"
        )
        var settled: [String] = []
        await subject.deliver(read: { settled.contains("j1") ? [] : [returned] }, settle: { settled += $0 })
        XCTAssertEqual(settled, [])
        let end = Date().addingTimeInterval(5)
        while settled.isEmpty, Date() < end { try? await Task.sleep(for: .milliseconds(10)) }
        XCTAssertEqual(settled, ["j1"])
        let sent = await recorder.sent
        XCTAssertEqual(sent.count, 1)
    }

    func testABlockedSenderGetsNoAlert() async {
        let recorder = Recorder()
        let settled = await notifier(recorder, silenced: { $0.senderAddress == "ada@x.test" })
            .notify(newReturns: [new(returnedAgo: 60)], now: now)
        XCTAssertEqual(settled, ["j1"], "never asked again")
        let attempts = await recorder.attempts
        XCTAssertEqual(attempts, 0)
    }

    func testSkipsOldReturn() async {
        let recorder = Recorder()
        await notifier(recorder).notify(newReturns: [new(returnedAgo: 601)], now: now)
        let sent = await recorder.sent
        XCTAssertEqual(sent, [])
    }

    func testSkipsWhenPolicyNone() async {
        let recorder = Recorder()
        await notifier(recorder, policy: .none).notify(newReturns: [new(returnedAgo: 60)], now: now)
        var sent = await recorder.sent
        XCTAssertEqual(sent, [])
        await notifier(recorder, policy: .important).notify(newReturns: [new(returnedAgo: 60)], now: now)
        sent = await recorder.sent
        XCTAssertEqual(sent.count, 1, "a returned reminder is Important")
    }

    private func storeWithMessage(from sender: String) throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("notifier")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.seedTestAccount("acc", displayName: "A", email: "me@a.test")
        try store.databasePool.write { database in
            try database.execute(sql: """
                INSERT INTO messages(id, account_id, from_email, subject, preview, smart_category, is_seen, is_deleted, sent_at, to_emails, cc_emails, mailbox_path, rfc_message_id)
                VALUES ('m1', 'acc', ?, 'Plans', '', 'personal', 0, 0, 1, '', '', 'INBOX', '<m1@x.test>')
                """, arguments: [sender])
        }
        return store
    }

    func testAMuteRuleSilencesTheAlertLikeNewMail() throws {
        PlainpostCoreRuntime.startForTesting()
        XCTAssertEqual(MailRuleEvaluation.availability, .available)
        let store = try storeWithMessage(from: "quiet@x.test")
        let id = AccountID("acc")
        XCTAssertFalse(ReminderReturnNotifier.rulesSilence(MessageID("m1"), accountID: id, in: store), "no rule yet")
        try store.saveMailRule(TestMailRules.mute(.sender(address: "someone-else@x.test"), now: now))
        XCTAssertFalse(ReminderReturnNotifier.rulesSilence(MessageID("m1"), accountID: id, in: store), "another sender's mute isn't this one's")
        try store.saveMailRule(TestMailRules.mute(.sender(address: "quiet@x.test"), now: now))
        XCTAssertTrue(ReminderReturnNotifier.rulesSilence(MessageID("m1"), accountID: id, in: store), "muted")
        XCTAssertTrue(ReminderReturnNotifier.rulesSilence(MessageID("gone"), accountID: id, in: store), "a message the store doesn't have stays quiet")
    }

    /// With no mail core (it didn't start) or one that fails, a reminder's alert goes out as if no
    /// rule matched, even for a muted sender, and Rules & Labels says rules are paused.
    func testWithoutTheCoreTheAlertIsDeliveredAndRulesArePaused() throws {
        let store = try storeWithMessage(from: "quiet@x.test")
        let id = AccountID("acc")
        try store.saveMailRule(TestMailRules.mute(.sender(address: "quiet@x.test"), now: now))

        MailRuleEvaluation.resetForTesting()
        addTeardownBlock { PlainpostCoreRuntime.startForTesting() }
        XCTAssertFalse(ReminderReturnNotifier.rulesSilence(MessageID("m1"), accountID: id, in: store), "no core: not silenced")
        XCTAssertEqual(MailRulesStatus.current?.message, MailRulesStatus.coreDidNotStartMessage)

        PlainpostCoreRuntime.startForTesting()
        XCTAssertNil(MailRulesStatus.current)
        XCTAssertFalse(
            ReminderReturnNotifier.rulesSilence(MessageID("m1"), accountID: id, in: store, evaluator: FailingRuleEvaluator()),
            "a failing evaluator: not silenced"
        )
        XCTAssertEqual(MailRulesStatus.current?.message, MailRulesStatus.evaluationFailedMessage)
        XCTAssertTrue(ReminderReturnNotifier.rulesSilence(MessageID("m1"), accountID: id, in: store), "the core answers again: muted")
        XCTAssertNil(MailRulesStatus.current, "a good evaluation clears the pause")
    }
}
#endif
