import Foundation
import PlainpostCoreBridge
import XCTest
import PlainpostCoreTestSupport
import PlainpostTestSupport
@testable import PlainpostAccountRuntime
import PlainpostCore
@testable import PlainpostDB
import PlainpostNodeTransport
@testable import PlainpostUI
import PlainpostNodeSeeding

/// The runtime's rule sync follows the session's `.rules` gate.
@MainActor
final class AppRuntimeRuleSyncTests: XCTestCase {
    /// Rules evaluate in the Go core, as in the apps. Without it they degrade to "no rule matched",
    /// and a test that a rule doesn't match (or doesn't silence) would pass without evaluating.
    override func setUp() async throws {
        try await super.setUp()
        PlainpostCoreRuntime.startForTesting()
    }

    private let nodeID = "30000000-0000-4000-8000-000000000003"
    private let account = Account(
        id: AccountID("acc_work"), displayName: "Work", email: EmailAddress("me@work.example"),
        imapHost: "imap.example", smtpHost: "smtp.example"
    )

    func testADirectOnlyUserSyncsNoRules() async throws {
        let (runtime, session) = try await makeRuntime()
        defer { Task { await runtime.shutdown() } }
        _ = session

        await runtime.requestUserRecordSync()

        XCTAssertEqual(try runtime.store.mailRules(effectiveFor: nil).map(\.id), ["local"])
        XCTAssertTrue(try runtime.store.coreUserRecordKinds().isEmpty, "no Node: Swift's kinds never reach the core")
    }

    /// The rules are the core's definitions and its sync (P6-u3): never a Swift (host) kind; the local rule waits in
    /// the core's outbox for the core's pass (`syncCoreUserRecords`). So are the existing-mail requests since #82:
    /// the host registers no `mail_rule_apply.v1`.
    func testRulesAreTheCoresSyncNotSwifts() async throws {
        let (runtime, session) = try await makeRuntime(nodeBacked: true)
        defer { Task { await runtime.shutdown() } }
        session.syncNodeFeatures = FakeSyncNodeFeatureGate([.rules: .available])

        await runtime.requestUserRecordSync()

        XCTAssertEqual(try runtime.store.mailRules(effectiveFor: nil).map(\.id), ["local"])
        let kinds = try runtime.store.coreUserRecordKinds()
        XCTAssertNotEqual(kinds[MailRuleRecordV1.kind]?.host, true)
        XCTAssertNotEqual(kinds[MailRuleApplyRecordV1.kind]?.host, true, "the core's kind (#82)")
        XCTAssertEqual(kinds[MailRuleRecordV1.kind]?.active, true)
        XCTAssertEqual(try runtime.store.coreUserRecordOutbox(kind: MailRuleRecordV1.kind).map(\.recordID), ["local"])
    }

    /// Without the rules capability the rules are registered inactive (the core leaves them out, and the existing-mail
    /// requests with them: that kind is active exactly when `mail_rule.v1` is, #82).
    func testTheRulesFollowTheRulesGate() async throws {
        let (runtime, session) = try await makeRuntime(nodeBacked: true)
        defer { Task { await runtime.shutdown() } }
        session.syncNodeFeatures = FakeSyncNodeFeatureGate([.rules: .hidden])

        await runtime.requestUserRecordSync()

        let kinds = try runtime.store.coreUserRecordKinds()
        XCTAssertEqual(kinds[MailRuleRecordV1.kind]?.active, false)
        XCTAssertNotEqual(kinds[MailRuleApplyRecordV1.kind]?.host, true)
    }

    /// Only a certain "no" takes a record kind out of sync. An offline launch (the Node's
    /// list never read) or a Node that is down keeps it in, so nothing starts over. The core says which (CR-8).
    func testOnlyACertainlyHiddenFeatureTakesARecordKindOutOfSync() throws {
        func syncs(_ answer: SyncNodeFeatureAnswer) -> Bool {
            PlainpostAppRuntime.recordKindSyncs(.rules, accounts: [account.id], gate: SyncNodeFeatureGate.answering { _, _ in answer })
        }
        XCTAssertTrue(syncs(.hidden(.connecting, definite: false)), "the list was never read (an offline launch)")
        XCTAssertTrue(syncs(.available))
        XCTAssertTrue(syncs(.fallback), "the Node is down")
        XCTAssertFalse(syncs(.hidden(.nodeLacksFeature, definite: true)), "the Node said it has no rules")
        XCTAssertFalse(syncs(.hidden(.direct, definite: true)), "a Direct account")
        XCTAssertFalse(PlainpostAppRuntime.recordKindSyncs(.rules, accounts: [], gate: HiddenSyncNodeFeatureGate()))
    }

    /// With no session alive (between sessions), the last answer stands rather than reading
    /// as "off", which would make the kind start over when a session comes back.
    func testTheLastAnswerStandsWhileNoSessionIsAlive() async throws {
        let (runtime, session) = try await makeRuntime(nodeBacked: true)
        defer { Task { await runtime.shutdown() } }
        session.syncNodeFeatures = FakeSyncNodeFeatureGate([.rules: .available, .templates: .available])
        XCTAssertTrue(runtime.userRecordKindSyncs(.rules))
        XCTAssertTrue(runtime.userRecordKindSyncs(.templates))

        runtime.userRecordSession = nil

        XCTAssertTrue(runtime.userRecordKindSyncs(.rules))
        XCTAssertTrue(runtime.userRecordKindSyncs(.templates))
    }

    /// A runtime with one account (Direct, or Node-backed) and a local rule, and a session. The background loop is
    /// stopped, so the test's own rounds are the only ones (one that started already is serialized by the pump).
    private func makeRuntime(nodeBacked: Bool = false) async throws -> (PlainpostAppRuntime, MailSession) {
        let url = SQLiteTestFiles.databaseURL("rule-sync-runtime")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        // Split first, as the Mac service does before the app opens it (the app's runtime never splits): seeded
        // sources are then the core's, where the store reads them (P5-r5).
        try SQLiteMailStore(path: url.path).migrate()
        let runtime = try PlainpostAppRuntime(
            configuration: PlainpostAppRuntimeConfiguration(databaseURL: url),
            notificationScheduler: NoopLocalNotificationScheduler()
        )
        runtime.userRecordLegacyDefaults = UserDefaults(suiteName: "rule-sync-runtime-\(UUID().uuidString)")!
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
        try runtime.store.saveMailRule(try MailRule.validated(
            id: "local", name: "Local", scope: .allAccounts,
            conditions: [.init(field: .from, operator: .emailIs, value: "a@x.com")], actions: [.markAsRead]
        ))
        let session = runtime.makeMailSession(
            composerPresentationPolicy: .embedded, commitDelay: .zero, deviceAccount: nil,
            initialDestination: .allInboxes, initialSelectedMessageID: nil, onAccountSetupConnected: { _ in },
            contactDirectory: nil
        )
        runtime.stopUserRecordSync()
        return (runtime, session)
    }
}
