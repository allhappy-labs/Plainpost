import XCTest
@testable import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostUI
import GRDB

@MainActor
final class RemindMeRouteTests: XCTestCase {
    private let account = AccountID("acc")
    private let email = "ada@example.test"

    private func resolve(_ answer: SyncNodeFeatureAnswer, hosted: Bool = false, feature: RemindMeFeature = .remindMe) -> RemindMeRoute {
        RemindMeRoute.resolve(feature: feature, answer: answer, accountEmail: email, isHosted: hosted)
    }

    func testAvailableOpensThePicker() {
        XCTAssertEqual(resolve(.available), .picker)
        XCTAssertTrue(resolve(.available).canRunNow)
        XCTAssertEqual(resolve(.availableOnDevice), .picker)
    }

    func testUnreachableIsAToast() {
        let route = resolve(.fallback)
        XCTAssertEqual(route, .toast("Plainpost Sync isn't reachable right now. Try again in a moment."))
        XCTAssertFalse(route.canRunNow)
    }

    func testFeatureListNeverReadIsAToast() {
        XCTAssertEqual(resolve(.hidden(.connecting, definite: false)), .toast("Plainpost Sync is still connecting."))
    }

    func testNodeWithoutTheCapabilityNeedsAnUpdate() {
        XCTAssertEqual(resolve(.hidden(.nodeLacksFeature, definite: true), feature: .sendLater), .serverNeedsUpdate(.sendLater))
    }

    func testDirectWithoutMembershipNeedsSync() {
        XCTAssertEqual(resolve(.hidden(.needsSync, definite: true)), .needsSync(.remindMe))
        XCTAssertEqual(resolve(.hidden(.needsSync, definite: true), feature: .followUps), .needsSync(.followUps))
    }

    func testDirectWithMembershipIsNotOnSync() {
        XCTAssertEqual(resolve(.hidden(.accountNotOnSync, definite: true), hosted: true), .accountNotOnSync(.remindMe, email: email, hosted: true))
        XCTAssertEqual(resolve(.hidden(.accountNotOnSync, definite: true)), .accountNotOnSync(.remindMe, email: email, hosted: false))
    }

    /// Not known isn't Direct: never the wrong sheet.
    func testUnknownSourcesOrMembershipAreNeverTheSheet() {
        XCTAssertEqual(resolve(.hidden(.checkFailed, definite: false)), .checkFailed)
        XCTAssertEqual(resolve(.hidden(.checkFailed, definite: true)), .checkFailed, "a Direct account whose memberships couldn't be read")
        XCTAssertEqual(resolve(.checkFailed), .checkFailed, "the core couldn't answer")
    }

    func testNoAccountForAnyMessageIsSaid() {
        let subject = session(accounts: [:], gate: PerAccountFeatureGate { _, _ in .available })
        subject.requestRemindMe([MessageID("x"), MessageID("y")])
        XCTAssertEqual(subject.needsPlainpostSync.toast?.title, "These conversations haven't synced yet. Try again in a moment.")
    }

    /// The inline variant names the account as the sheet does, by its address, never its name.
    func testTheRemindersViewNamesAnAccountByItsEmail() {
        let section = MailboxAccountSection(id: AccountID("a"), title: "Work", folders: [])
        XCTAssertEqual(MailSession.RemindersNeedsSync.accountName(section, email: "me@example.test"), "me@example.test")
        XCTAssertEqual(MailSession.RemindersNeedsSync.accountName(section, email: nil), "Work", "an account no longer listed")
    }

    func testTheSheetOpensThePhase2SettingsPages() {
        let account = Account(id: AccountID("direct"), displayName: "D", email: EmailAddress("d@example.test"), imapHost: "i", smtpHost: "s")
        let subject = session(accounts: ["d1": account], gate: PerAccountFeatureGate { _, _ in .hidden })
        var opened: [PlainpostSettingsDestination] = []
        subject.openSettingsDestination = { opened.append($0) }
        subject.requestRemindMe([MessageID("d1")])
        subject.needsPlainpostSync.useOwnServer()
        subject.needsPlainpostSync.notNow()
        subject.requestRemindMe([MessageID("d1")])
        subject.needsPlainpostSync.syncThisAccount()
        XCTAssertEqual(opened, [.section(.syncNode), .account(account.id)])
    }

    func testMixedSelectionShowsFirstBlockingRoute() {
        XCTAssertEqual(RemindMeRoute.combined([.picker, .needsSync(.remindMe), .toast("later")]), .needsSync(.remindMe))
        XCTAssertEqual(RemindMeRoute.combined([.picker, .picker]), .picker)
    }

    // MARK: The session's answer

    private func session(accounts: [String: Account], gate: any SyncNodeFeatureGating) -> MailSession {
        let session = MailSession.make(accountForMessage: { accounts[$0] })
        session.syncNodeFeatures = gate
        return session
    }

    func testTheSessionRoutesASelectionAccountByAccount() {
        let nodeAccount = Account(id: AccountID("node"), displayName: "N", email: EmailAddress("n@example.test"), imapHost: "i", smtpHost: "s")
        let directAccount = Account(id: AccountID("direct"), displayName: "D", email: EmailAddress("d@example.test"), imapHost: "i", smtpHost: "s")
        let gate = PerAccountFeatureGate { _, account in account == nodeAccount.id ? .available : .hidden }
        let subject = session(accounts: ["n1": nodeAccount, "n2": nodeAccount, "d1": directAccount], gate: gate)
        XCTAssertEqual(subject.remindMeRoute(for: [MessageID("n1"), MessageID("n2")]), .picker)
        XCTAssertEqual(subject.remindMeRoute(for: [MessageID("n1"), MessageID("d1")]), .needsSync(.remindMe))
    }

    func testARequestAvailableOpensThePickerForEveryConversation() {
        let nodeAccount = Account(id: AccountID("node"), displayName: "N", email: EmailAddress("n@example.test"), imapHost: "i", smtpHost: "s")
        let gate = PerAccountFeatureGate { _, _ in .available }
        let subject = session(accounts: ["n1": nodeAccount, "n2": nodeAccount], gate: gate)
        let model = SnoozedMailModel(
            scheduling: FakeNodeSchedulingClient(), gate: gate, accounts: { [nodeAccount.id] },
            target: { id, account in SnoozeTarget(messageID: id, accountID: account, subject: "Plans", sender: "Ada") }
        )
        subject.installSnoozedMail(model, gate: gate)
        subject.requestRemindMe([MessageID("n1"), MessageID("n2")])
        XCTAssertEqual(model.requestedTargets.map(\.messageID.rawValue), ["n1", "n2"])
    }

    /// Decision 19 (P6-d1s): Remind Me on a Direct account whose device runs it opens the picker, saying it
    /// comes back on this device; Send Later on the same account keeps the sheet.
    func testADirectAccountOnTheDeviceOpensThePickerNotTheSheet() {
        let directAccount = Account(id: AccountID("direct"), displayName: "D", email: EmailAddress("d@example.test"), imapHost: "i", smtpHost: "s")
        let jobs = FakeDirectReminderJobs(onDevice: [directAccount.id])
        // The core's answers for a Direct account on a device without a membership (feature-availability-v1).
        let gate = SyncNodeFeatureGate.answering { feature, account in
            feature == .snooze && jobs.runsOnDevice(account) ? .availableOnDevice : .hidden(.needsSync, definite: true)
        }
        let subject = session(accounts: ["d1": directAccount], gate: gate)
        let model = SnoozedMailModel(
            scheduling: FakeNodeSchedulingClient(), gate: gate, accounts: { [directAccount.id] },
            target: { id, account in SnoozeTarget(messageID: id, accountID: account, subject: "Plans", sender: "Ada") },
            direct: jobs
        )
        subject.installSnoozedMail(model, gate: gate)
        subject.requestRemindMe([MessageID("d1")])
        XCTAssertNil(subject.needsPlainpostSync.presented, "no Needs Plainpost Sync sheet")
        XCTAssertEqual(model.requestedTargets.map(\.messageID.rawValue), ["d1"])
        XCTAssertEqual(model.makePicker(for: model.requestedTargets).header, "Comes back on this device")
        XCTAssertNil(subject.remindersNeedsSyncContent, "the Reminders view lists this device's reminders")
        XCTAssertEqual(subject.remindMeRoute(for: [MessageID("d1")], feature: .sendLater), .needsSync(.sendLater), "Send Later keeps the sheet")
        XCTAssertEqual(subject.remindMeRoute(for: [MessageID("d1")], feature: .followUps), .needsSync(.followUps))
    }

    func testThePickerGetsTheAnchorsOfWhatAskedForIt() {
        let nodeAccount = Account(id: AccountID("node"), displayName: "N", email: EmailAddress("n@example.test"), imapHost: "i", smtpHost: "s")
        let gate = PerAccountFeatureGate { _, _ in .available }
        let subject = session(accounts: ["n1": nodeAccount], gate: gate)
        let model = SnoozedMailModel(
            scheduling: FakeNodeSchedulingClient(), gate: gate, accounts: { [nodeAccount.id] },
            target: { id, account in SnoozeTarget(messageID: id, accountID: account, subject: "Plans", sender: "Ada") }
        )
        subject.installSnoozedMail(model, gate: gate)
        subject.requestRemindMe([MessageID("n1")], anchors: [.conversationHeader, .row("n1")])
        XCTAssertEqual(model.requestedAnchors, [.conversationHeader, .row("n1")])
    }

    func testAnUnreachableRequestIsAToastAndNoPicker() {
        let nodeAccount = Account(id: AccountID("node"), displayName: "N", email: EmailAddress("n@example.test"), imapHost: "i", smtpHost: "s")
        let gate = PerAccountFeatureGate { _, _ in .unavailable(reason: "x") }
        let subject = session(accounts: ["n1": nodeAccount], gate: gate)
        let model = SnoozedMailModel(
            scheduling: FakeNodeSchedulingClient(), gate: gate, accounts: { [nodeAccount.id] },
            target: { id, account in SnoozeTarget(messageID: id, accountID: account, subject: "Plans", sender: "Ada") }
        )
        subject.installSnoozedMail(model, gate: gate)
        subject.requestRemindMe([MessageID("n1")])
        XCTAssertTrue(model.requestedTargets.isEmpty)
        XCTAssertEqual(subject.needsPlainpostSync.toast?.title, "Plainpost Sync isn't reachable right now. Try again in a moment.")
    }

    /// Review Focus 4 (§12): every button, on a real runtime's session and store, and nothing is
    /// scheduled, stored or remembered.
    func testNeedsSyncSheetNeverSchedulesOrStores() async throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString, isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let runtime = try PlainpostAppRuntime(
            configuration: PlainpostAppRuntimeConfiguration(databaseURL: directory.appendingPathComponent("mail.sqlite")),
            notificationScheduler: NoopLocalNotificationScheduler()
        )
        let account = Account(id: AccountID("direct"), displayName: "D", email: EmailAddress("d@example.test"), imapHost: "i", smtpHost: "s")
        try runtime.store.cacheAccountSetup(
            account: account,
            inbox: Mailbox(id: MailboxID("direct-inbox"), accountID: account.id, name: "Inbox", path: "INBOX", specialUse: "\\Inbox"),
            source: try AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil, logicalMailboxID: nil, providerIdentity: nil, generation: 1)
        )
        _ = try runtime.store.commitIncomingMessage(
            MessageSummary(id: MessageID("d1"), threadID: nil, from: EmailAddress("grace@example.test"), subject: "Plans", preview: "", smartCategory: .personal),
            metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: account.id, mailboxPath: "INBOX", uidValidity: 1, uid: 1, notificationEligible: false
        )
        let subject = runtime.makeMailSession(
            composerPresentationPolicy: .embedded, commitDelay: .zero, deviceAccount: nil,
            initialDestination: .allInboxes, initialSelectedMessageID: nil, onAccountSetupConnected: { _ in },
            contactDirectory: nil
        )
        let scheduling = FakeNodeSchedulingClient()
        let gate = PerAccountFeatureGate { _, _ in .hidden }
        subject.installSnoozedMail(SnoozedMailModel(
            scheduling: scheduling, gate: gate, accounts: { [account.id] },
            target: { id, account in SnoozeTarget(messageID: id, accountID: account, subject: "Plans", sender: "Ada") }
        ), gate: gate)
        subject.openSettingsDestination = { _ in }

        func snapshot() throws -> [String: String] {
            try runtime.store.databasePool.read { database in
                var tables: [String: String] = [:]
                for table in try String.fetchAll(database, sql: "SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'") {
                    tables[table] = try Row.fetchAll(database, sql: "SELECT * FROM \"\(table)\"").description
                }
                return tables
            }
        }
        // Whatever the new session writes as it starts is done first.
        try await Task.sleep(for: .milliseconds(300))
        let before = try snapshot()
        let defaultsBefore = UserDefaults.standard.dictionaryRepresentation().keys.sorted()
        let model = subject.needsPlainpostSync
        for press in [{ model.turnOn() }, { model.useOwnServer() }, { model.finishConnecting() }, { model.syncThisAccount() }, { model.notNow() }, { model.ok() }] as [() -> Void] {
            subject.requestRemindMe([MessageID("d1")])
            XCTAssertEqual(model.presented, .needsSync(.remindMe), "the sheet, each time")
            press()
            model.flowDidClose()
            model.notNow()
        }
        await Task.yield()
        let calls = await scheduling.calls
        XCTAssertEqual(calls, [], "no scheduler call")
        let after = try snapshot()
        XCTAssertEqual(before.keys.filter { before[$0] != after[$0] }, [], "no store change, no outbox entry")
        XCTAssertEqual(UserDefaults.standard.dictionaryRepresentation().keys.sorted(), defaultsBefore, "no defaults key")

        // The comparison can fail: a real write shows (an app-DB one: the returns are the core's since P6-u3).
        try runtime.store.saveWriterProfile(WriterProfile(name: "Control", updatedAt: Date()))
        XCTAssertNotEqual(try snapshot(), before)
    }
}
