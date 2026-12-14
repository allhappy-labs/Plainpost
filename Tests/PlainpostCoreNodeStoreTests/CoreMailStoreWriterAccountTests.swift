import Foundation
import GRDB
import PlainpostCoreBridge
import PlainpostOperations
import PlainpostSecrets
import XCTest
@testable import PlainpostCore
@testable import PlainpostCoreNodeStore
@testable import PlainpostDB
import PlainpostNodeSeeding
import PlainpostProtocolTypes

/// P4-f1b: with the phone's `CoreMailStoreWriter` installed, `SQLiteMailStore`'s account setup,
/// sync preferences and account deletion write the moved tables through the writer core, and a
/// Sync Node account's read state goes through `CoreNodeMirrorStore`. The store attaches the core's
/// own file (`Core/core-mail.sqlite` beside the app DB, as the apps do), so each assertion reads
/// what the core wrote.
final class CoreMailStoreWriterAccountTests: XCTestCase {
    private var root: URL!
    private var core: PlainpostCore!
    private var store: SQLiteMailStore!
    /// The device's vault, which the core's `DeleteAccount` deletes the account's secrets from (CR-6).
    private let vault = InMemoryCredentialVault()

    private let account = Account(
        id: AccountID("acc_writer_accounts"), displayName: "Writer", email: EmailAddress("writer@example.test"),
        imapHost: "imap.example.test", smtpHost: "smtp.example.test"
    )
    private var inbox: Mailbox {
        Mailbox(id: MailboxID("mbx_\(account.id.rawValue)_inbox"), accountID: account.id, name: "INBOX", path: "INBOX", specialUse: "\\Inbox")
    }

    override func setUpWithError() throws {
        root = FileManager.default.temporaryDirectory.appendingPathComponent("cmw-\(UUID().uuidString.prefix(8))", isDirectory: true)
        let directory = root.appendingPathComponent("Core", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        let secrets = CoreSecretHost(vault: vault)
        core = try PlainpostCore(
            configuration: .init(dataDirectory: directory, role: .writer, debugHooks: true),
            hostHandler: { request in
                guard let result = try await secrets.answer(request) else { throw CancellationError() }
                return result
            })
        // A Node op that writes nothing makes sure the core's file is there before the store attaches it.
        _ = try core.callRaw(Data(#"{"request":{"kind":"ApplyMirrorBatch","ops":[{"kind":"ScheduleMirrorAuditRetry","accountID":"-","nodeMessageIDs":["-"],"at":0}]}}"#.utf8))
        // It seeds moved tables through the store: a test seeding attach (P4-f3).
        CoreAttachSeedingForTesting.isOn = true
        defer { CoreAttachSeedingForTesting.isOn = false }
        store = try SQLiteMailStore(path: root.appendingPathComponent("p.sqlite").path)
        try store.migrate()
        CoreMailStoreWriter.install(on: core)
        XCTAssertNotNil(store.coreMailWriter)
    }

    override func tearDownWithError() throws {
        if let core {
            CoreMailStoreWriter.uninstall(from: core)
            core.close()
        }
        store = nil
        if let root { try? FileManager.default.removeItem(at: root) }
    }

    /// Reads the core's own file, not through the app DB's attach.
    private func coreCount(_ sql: String) throws -> Int {
        let path = root.appendingPathComponent("Core/core-mail.sqlite").path
        var configuration = Configuration()
        configuration.readonly = true
        return try DatabaseQueue(path: path, configuration: configuration).read { try Int.fetchOne($0, sql: sql) ?? -1 }
    }

    private func coreChangeKinds() throws -> [String] {
        let path = root.appendingPathComponent("Core/core-mail.sqlite").path
        var configuration = Configuration()
        configuration.readonly = true
        return try DatabaseQueue(path: path, configuration: configuration).read {
            try String.fetchAll($0, sql: "SELECT kind FROM core_changes ORDER BY seq")
        }
    }

    private func setUpAccount() throws {
        try store.cacheAccountSetup(account: account, inbox: inbox, source: try AccountMailSource(
            accountID: account.id, kind: .direct, mode: nil, nodeID: nil, logicalMailboxID: nil, providerIdentity: nil, generation: 1))
    }

    func testAccountSetupPublishesTheInboxAndDirectSourceInTheCore() throws {
        try setUpAccount()
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM account_mail_sources WHERE account_id = 'acc_writer_accounts' AND kind = 'direct' AND generation = 1"), 1)
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM mailboxes WHERE id = 'mbx_acc_writer_accounts_inbox' AND special_use = '\\Inbox'"), 1)
        XCTAssertEqual(store.accounts.map(\.id), [account.id])
        XCTAssertEqual(try store.mailSource(accountID: account.id).kind, .direct)
        XCTAssertTrue(try coreChangeKinds().contains("accounts"))
        // Published once: with a writer the core's `CacheAccountSetup` decides (CR-10), and a second setup of the same
        // account keeps the source it wrote first.
        try setUpAccount()
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM account_mail_sources WHERE account_id = 'acc_writer_accounts' AND kind = 'direct' AND generation = 1"), 1)
        XCTAssertEqual(store.accounts.map(\.id), [account.id])
        // An OAuth account's method lands in the core's registry with it.
        let oauth = Account(id: AccountID("acc_writer_oauth"), displayName: "O", email: EmailAddress("o@gmail.com"),
                            imapHost: "imap.gmail.com", smtpHost: "smtp.gmail.com")
        try store.cacheOAuthAccountSetup(
            account: oauth,
            inbox: Mailbox(id: MailboxID("mbx_acc_writer_oauth_inbox"), accountID: oauth.id, name: "INBOX", path: "INBOX", specialUse: "\\Inbox"),
            source: .direct(oauth.id).withGeneration1(), authentication: .googleOAuth)
        XCTAssertEqual(try store.accountAuthentication(accountID: oauth.id).method, .googleOAuth)
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM account_mail_sources WHERE account_id = 'acc_writer_oauth'"), 1)
    }

    func testSyncPreferencesAreWrittenByTheCore() throws {
        try setUpAccount()
        var preferences = try store.syncPreferences(accountID: account.id)
        preferences.downloadCompleteHistory = true
        preferences.recentMessageLimit = 400
        try store.saveSyncPreferences(preferences)
        try store.saveMailboxSyncPreference(MailboxSyncPreference(accountID: account.id, mailboxPath: "Archive", mode: .off))
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM sync_preferences WHERE download_complete_history = 1 AND recent_message_limit = 400"), 1)
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM mailbox_sync_preferences WHERE mailbox_path = 'Archive' AND mode = 'off'"), 1)
        XCTAssertEqual(try store.syncPreferences(accountID: account.id), preferences)
        XCTAssertEqual(try store.mailboxSyncPreferences(accountID: account.id).map(\.mode), [.off])
    }

    func testDirectAccountDeletionPurgesTheCoreFirstThenTheAppDB() async throws {
        try setUpAccount()
        try store.saveSyncPreferences(MailSyncPreferences(accountID: account.id, downloadCompleteHistory: true))
        // Seeded through the attach (test-only): a message with a copy, and a Swift-owned row keyed on it.
        try await store.databasePool.write { database in
            try database.execute(sql: """
                INSERT INTO messages (id, from_email, subject, preview, smart_category, account_id, mailbox_path)
                VALUES ('msg_writer_1', 'a@example.test', 's', 'p', 'personal', 'acc_writer_accounts', 'INBOX');
                INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id)
                VALUES ('acc_writer_accounts', 'INBOX', 1, 1, 'msg_writer_1');
                INSERT INTO message_translations (message_id, target_language_id, source_fingerprint, provider_id, model_id,
                    contract_version, body_kind, translated_body, created_at, updated_at)
                VALUES ('msg_writer_1', 'de', 'f', 'p', 'm', '1', 'text', 'b', 0, 0);
                """)
        }
        try await store.deleteDirectAccountData(accountID: account.id, expectedSourceGeneration: 1, credentials: vault)

        for table in ["messages", "mailbox_messages", "mailboxes", "account_mail_sources", "sync_preferences"] {
            XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM \(table)"), 0, table)
        }
        XCTAssertTrue(try coreChangeKinds().contains("removed"))
        XCTAssertEqual(store.accounts, [])
        try await store.databasePool.read { database in
            XCTAssertEqual(try Int.fetchOne(database, sql: "SELECT COUNT(*) FROM message_translations"), 0)
        }
        // The core recorded the deletion and finished it (CR-10: no app-DB intent).
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM core_account_deletions"), 0)
        // No Swift trigger cascades into the core's file (P4-f3): the purge did it.
        try await store.databasePool.write { database in
            XCTAssertEqual(try Int.fetchOne(database, sql: "SELECT COUNT(*) FROM temp.sqlite_master WHERE type = 'trigger'"), 0)
        }
    }

    func testAStaleSourceGenerationKeepsTheAccountAndItsMail() async throws {
        try setUpAccount()
        try await vault.store(Data("secret".utf8), for: CredentialRecordKey(rawValue: "account:\(account.id.rawValue):imap-password"))
        do {
            try await store.deleteDirectAccountData(accountID: account.id, expectedSourceGeneration: 7, credentials: vault)
            XCTFail("deleted under a stale generation")
        } catch {
            XCTAssertEqual(error as? NodeMailModeStoreError, .generationConflict)
        }
        XCTAssertEqual(store.accounts.map(\.id), [account.id])
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM account_mail_sources"), 1)
        let restored = try await vault.load(CredentialRecordKey(rawValue: "account:\(account.id.rawValue):imap-password"))
        XCTAssertNotNil(restored)
    }

    // MARK: Deletion resumes from the stored core part (P4-f2)

    private func appCount(_ sql: String, in store: SQLiteMailStore? = nil) throws -> Int {
        try (store ?? self.store).databasePool.read { try Int.fetchOne($0, sql: sql) ?? -1 }
    }

    /// A store on the same files whose deletion stops once the core part committed.
    private func storeFailingAfterThePurge() throws -> SQLiteMailStore {
        // It seeds moved tables through the store: a test seeding attach (P4-f3).
        CoreAttachSeedingForTesting.isOn = true
        defer { CoreAttachSeedingForTesting.isOn = false }
        let failing = try SQLiteMailStore(path: root.appendingPathComponent("p.sqlite").path, accountDeletionFailpoint: { phase in
            if phase == .afterCorePurgeBeforeSQLiteCommit { throw PlainpostError.validationFailed("injected after the purge") }
        })
        XCTAssertNotNil(failing.coreMailWriter)
        return failing
    }

    /// Records the core calls a deletion makes, over the real writer.
    private func installRecordingWriter() -> RecordingCoreMailWriter {
        let recording = RecordingCoreMailWriter(CoreMailStoreWriter(core: core))
        CoreMailStoreWriters.install(recording, forCoreFile: CoreMailStoreWriter.coreFile(of: core))
        return recording
    }

    func testRecoveryAfterTheSwiftPartFailedFinishesFromTheStoredPurge() async throws {
        try setUpAccount()
        let other = Account(id: AccountID("acc_writer_other"), displayName: "Other", email: EmailAddress("other@example.test"),
                            imapHost: "imap.example.test", smtpHost: "smtp.example.test")
        try store.cacheAccountSetup(
            account: other,
            inbox: Mailbox(id: MailboxID("mbx_acc_writer_other_inbox"), accountID: other.id, name: "INBOX", path: "INBOX", specialUse: "\\Inbox"),
            source: try AccountMailSource.direct(other.id).withGeneration1())
        let now = Date(timeIntervalSince1970: 1_800_000_000)
        try store.saveMailLabel(try MailLabelDefinition.validated(
            id: "lbl_writer_bills", title: "Bills", description: "Invoices", isSmartInboxEnabled: true,
            scope: .account(account.id), createdAt: now, updatedAt: now))
        try store.applyInboxSplitChoices(InboxSplitCatalog.defaultChoices.union([InboxSplitID("label.lbl_writer_bills")]), now: now)
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM mail_labels WHERE id = 'lbl_writer_bills'"), 1)
        // The splits are the core's definitions (P6-u3).
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM core_inbox_splits WHERE id = 'label.lbl_writer_bills'"), 1)
        // Seeded through the attach (test-only): a message only this account has (a translation keyed on
        // it), one the other account holds too (this account's Auto Draft on it), and the label's sync rows.
        try await store.databasePool.write { database in
            try database.execute(sql: """
                INSERT INTO messages (id, from_email, subject, preview, smart_category, account_id, mailbox_path)
                VALUES ('msg_writer_gone', 'a@example.test', 's', 'p', 'personal', 'acc_writer_accounts', 'INBOX'),
                       ('msg_writer_shared', 'b@example.test', 's', 'p', 'personal', 'acc_writer_accounts', 'INBOX');
                INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id)
                VALUES ('acc_writer_accounts', 'INBOX', 1, 1, 'msg_writer_gone'),
                       ('acc_writer_accounts', 'INBOX', 1, 2, 'msg_writer_shared'),
                       ('acc_writer_other', 'INBOX', 1, 9, 'msg_writer_shared');
                INSERT INTO message_translations (message_id, target_language_id, source_fingerprint, provider_id, model_id,
                    contract_version, body_kind, translated_body, created_at, updated_at)
                VALUES ('msg_writer_gone', 'de', 'f', 'p', 'm', '1', 'text', 'b', 0, 0);
                INSERT INTO auto_drafts (message_id, account_id, thread_key, replies_json, provider_id, model_id, created_at)
                VALUES ('msg_writer_shared', 'acc_writer_accounts', 't', '[]', 'p', 'm', 0);
                INSERT OR REPLACE INTO user_record_remote (kind, record_id, revision, deleted, undecodable_payload)
                VALUES ('mail_label.v1', 'lbl_writer_bills', 3, 0, NULL), ('inbox_split.v1', 'label.lbl_writer_bills', 4, 0, NULL);
                """)
        }
        let recording = installRecordingWriter()
        let imap = CredentialRecordKey(rawValue: "account:\(account.id.rawValue):imap-password")
        try await vault.store(Data("secret".utf8), for: imap)

        do {
            try await storeFailingAfterThePurge().deleteDirectAccountData(accountID: account.id, expectedSourceGeneration: 1, credentials: vault)
            XCTFail("the injected failure didn't stop the Swift part")
        } catch is AccountDeletionCleanupPendingError {}
        XCTAssertEqual(recording.calls, ["purge", "deleteAccount"], "the core part runs first and deletes the account")
        // The core part is done and stored; the Swift part isn't.
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM account_mail_sources WHERE account_id = 'acc_writer_accounts'"), 0)
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM mail_labels WHERE id = 'lbl_writer_bills'"), 0)
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM messages WHERE id = 'msg_writer_shared' AND account_id = 'acc_writer_other'"), 1)
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM core_inbox_splits WHERE id = 'label.lbl_writer_bills'"), 0,
                       "the purge took the label's split (no tab for a purged label)")
        // The registry lost it with the core's part (CR-6: `DeleteAccount`); the app DB's rows are what's left.
        XCTAssertEqual(store.accounts.map(\.id), [other.id])
        let removedCredential = try await vault.load(imap)
        XCTAssertNil(removedCredential)
        XCTAssertEqual(try appCount("SELECT COUNT(*) FROM auto_drafts"), 1, "the app DB's part didn't run")

        // The next `AccountsChanged` or open (CR-10): the janitor finishes the app DB's part from the registry alone,
        // and the change log's `removed` entries take what keyed on the purged messages.
        let cleaned = await AccountJanitor(store: store).run()
        XCTAssertEqual(cleaned, .cleaned([account.id]))
        try CoreChangeReplayer(store: store, log: CoreChangeLogClient(core: core), consumer: "deletion-test", trimsLog: false,
                               postSignal: { _ in }).replay()
        XCTAssertEqual(recording.calls, ["purge", "deleteAccount"], "the core's part isn't run again")
        XCTAssertEqual(store.accounts.map(\.id), [other.id])
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM core_inbox_splits WHERE id = 'label.lbl_writer_bills'"), 0, "no tab for a purged label")
        XCTAssertEqual(try appCount("SELECT COUNT(*) FROM auto_drafts"), 0, "the kept message loses the deleted account's Auto Draft")
        XCTAssertEqual(try appCount("SELECT COUNT(*) FROM message_translations"), 0)
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM messages WHERE id = 'msg_writer_shared'"), 1)
        let outcome1 = await AccountJanitor(store: store).run()
        XCTAssertEqual(outcome1, .cleaned([]), "nothing is left")
    }

    func testANodeAccountsDeletionTheAppDBPartMissedIsFinishedByTheJanitor() async throws {
        let nodeAccount = Account(id: AccountID("acc_writer_node"), displayName: "Node", email: EmailAddress("node@example.test"),
                                  imapHost: "imap.gmail.com", smtpHost: "smtp.gmail.com")
        let logical = String(repeating: "B", count: 42) + "A"
        _ = try CoreNodeMirrorStore(core: core, appStore: store).createNodeBackedAccount(
            nodeAccount, source: AccountMailSource.direct(nodeAccount.id).nodeBacked(
                nodeID: "30000000-0000-4000-8000-000000000802", logicalMailboxID: logical, providerIdentity: "node@example.test"))
        XCTAssertEqual(try store.mailSource(accountID: nodeAccount.id).kind, .nodeBacked)
        try await store.databasePool.write { database in
            try database.execute(sql: """
                INSERT INTO thread_summaries (account_id, thread_key, version, text, provider_id, model_id, created_at)
                VALUES ('acc_writer_node', 'k', 'v', 'Summary', 'p', 'm', 0)
                """)
        }
        do {
            try await storeFailingAfterThePurge().deleteNodeBackedAccountData(
                accountID: nodeAccount.id, expectedSourceGeneration: 1, credentials: vault)
            XCTFail("the injected failure didn't stop the Swift part")
        } catch is AccountDeletionCleanupPendingError {}
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM account_mail_sources"), 0, "the source went with the purge")
        XCTAssertEqual(store.accounts, [], "the registry row went with the core's part (CR-6)")
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM core_reminder_removed_mailboxes WHERE logical_mailbox_id = '\(logical)'"), 1,
                       "the core's purge remembers the Node mailbox")

        // The phone's launch recovery is the janitor now.
        let outcome2 = await AccountJanitor(store: store).run()
        XCTAssertEqual(outcome2, .cleaned([nodeAccount.id]))
        XCTAssertEqual(try appCount("SELECT COUNT(*) FROM thread_summaries"), 0)
        XCTAssertEqual(store.accounts, [])
    }

    func testRemovingANodeAccountTheCoreAlreadyDeletedIsRefused() async throws {
        let nodeAccount = Account(id: AccountID("acc_writer_node"), displayName: "Node", email: EmailAddress("node@example.test"),
                                  imapHost: "imap.gmail.com", smtpHost: "smtp.gmail.com")
        let logical = String(repeating: "C", count: 42) + "A"
        _ = try CoreNodeMirrorStore(core: core, appStore: store).createNodeBackedAccount(
            nodeAccount, source: AccountMailSource.direct(nodeAccount.id).nodeBacked(
                nodeID: "30000000-0000-4000-8000-000000000803", logicalMailboxID: logical, providerIdentity: "node@example.test"))
        do {
            try await storeFailingAfterThePurge().deleteNodeBackedAccountData(
                accountID: nodeAccount.id, expectedSourceGeneration: 1, credentials: vault)
            XCTFail("the injected failure didn't stop the Swift part")
        } catch is AccountDeletionCleanupPendingError {}
        // The account is gone from the registry and its source with it: a second removal has nothing to remove.
        do {
            try await store.deleteNodeBackedAccountData(accountID: nodeAccount.id, expectedSourceGeneration: 1, credentials: vault)
            XCTFail("a removal of an account the registry doesn't have went through")
        } catch {}
        XCTAssertEqual(store.accounts, [])
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM core_reminder_removed_mailboxes WHERE logical_mailbox_id = '\(logical)'"), 1)
    }

    func testNodeAccountReadStateGoesThroughTheCore() throws {
        try setUpAccount()
        try store.databasePool.write { database in
            try database.execute(sql: """
                INSERT INTO messages (id, from_email, subject, preview, smart_category, account_id, mailbox_path)
                VALUES ('msg_writer_seen', 'a@example.test', 's', 'p', 'personal', 'acc_writer_accounts', 'INBOX');
                INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id)
                VALUES ('acc_writer_accounts', 'INBOX', 1, 5, 'msg_writer_seen');
                """)
        }
        let writer = CoreNodeMirrorStore(core: core, appStore: store)
        let user = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)
        try writer.recordDesiredSeen(messageID: MessageID("msg_writer_seen"), seen: true, actor: user)
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM messages m JOIN message_seen_intents i ON i.message_id = m.id WHERE m.is_seen = 1 AND i.desired_seen = 1"), 1)
        XCTAssertThrowsError(try writer.recordDesiredSeen(messageID: MessageID("msg_missing"), seen: true, actor: user)) {
            guard case PlainpostError.notFound = $0 else { return XCTFail("\($0)") }
        }
        XCTAssertTrue(try writer.withdrawSeenIntent(messageID: MessageID("msg_writer_seen"), desiredSeen: true))
    }
}

/// The real writer, with the deletion's core calls recorded in order.
private final class RecordingCoreMailWriter: CoreMailStoreWriting, @unchecked Sendable {
    private let base: CoreMailStoreWriter
    private let lock = NSLock()
    private var recorded: [String] = []
    var calls: [String] { lock.withLock { recorded } }

    init(_ base: CoreMailStoreWriter) { self.base = base }
    private func record(_ call: String) { lock.withLock { recorded.append(call) } }

    func saveDraft(_ draft: Draft, expectedHash: String?, expectedSourceGeneration: Int64?) throws -> String {
        try base.saveDraft(draft, expectedHash: expectedHash, expectedSourceGeneration: expectedSourceGeneration)
    }
    func deleteDraft(_ id: DraftID, expectedHash: String?) throws { try base.deleteDraft(id, expectedHash: expectedHash) }
    func denySend(requestID: SendRequestID, actorID: String) throws { try base.denySend(requestID: requestID, actorID: actorID) }
    func cancelSendRequest(requestID: SendRequestID, actorID: String) throws {
        try base.cancelSendRequest(requestID: requestID, actorID: actorID)
    }
    func claimRoutedSend(requestID: SendRequestID, actorID: String, currentDraftHash: String, deliveryOperationID: String) throws {
        try base.claimRoutedSend(
            requestID: requestID, actorID: actorID, currentDraftHash: currentDraftHash, deliveryOperationID: deliveryOperationID
        )
    }
    func settleRoutedSend(requestID: SendRequestID, to status: SendRequestStatus, deliveryOperationID: String?) throws -> Bool {
        try base.settleRoutedSend(requestID: requestID, to: status, deliveryOperationID: deliveryOperationID)
    }
    func requestSend(draftID: DraftID, actor: Actor, reason: String?) throws -> SendRequestID {
        try base.requestSend(draftID: draftID, actor: actor, reason: reason)
    }
    func deliverApprovedSend(requestID: SendRequestID, actorID: String, sentMailbox: String?) async throws -> CoreApprovedDelivery {
        try await base.deliverApprovedSend(requestID: requestID, actorID: actorID, sentMailbox: sentMailbox)
    }
    func setClassification(messageID: MessageID, category: String, priority: String?, requiresAction: Bool?, confidence: Double?) throws -> Bool {
        try base.setClassification(messageID: messageID, category: category, priority: priority, requiresAction: requiresAction, confidence: confidence)
    }
    func setAILabels(messageID: MessageID, labelIDs: [String]) throws -> [String] { try base.setAILabels(messageID: messageID, labelIDs: labelIDs) }
    func markAutoDone(messageID: MessageID, labelID: String, accountID: AccountID) throws -> Bool {
        try base.markAutoDone(messageID: messageID, labelID: labelID, accountID: accountID)
    }
    func setMessageLabel(messageID: MessageID, labelID: String, add: Bool, expectedSource: CoreExpectedSource?) throws {
        try base.setMessageLabel(messageID: messageID, labelID: labelID, add: add, expectedSource: expectedSource)
    }
    func writeMailLabels(_ ops: [CoreMailLabelOp], expectedSource: CoreExpectedSource?) throws {
        try base.writeMailLabels(ops, expectedSource: expectedSource)
    }
    func recordRuleActions(_ request: CoreRuleActionsRequest) throws -> CoreRecordedRuleActions { try base.recordRuleActions(request) }
    func cacheAccountSetup(accountID: AccountID, inbox: Mailbox, directSource: Bool) throws {
        try base.cacheAccountSetup(accountID: accountID, inbox: inbox, directSource: directSource)
    }
    func saveSyncPreferences(_ preferences: MailSyncPreferences) throws { try base.saveSyncPreferences(preferences) }
    func saveMailboxSyncPreference(_ preference: MailboxSyncPreference) throws { try base.saveMailboxSyncPreference(preference) }
    func purgeAccountMail(accountID: AccountID, expectedDirectSourceGeneration: Int64?, expectedNodeSourceGeneration: Int64?) throws -> CoreAccountMailPurge {
        record("purge")
        return try base.purgeAccountMail(accountID: accountID, expectedDirectSourceGeneration: expectedDirectSourceGeneration,
                                         expectedNodeSourceGeneration: expectedNodeSourceGeneration)
    }
    func addAccount(_ request: CoreAPIV1.AddAccount) async throws -> CoreAPIV1.AccountAdded { try await base.addAccount(request) }
    func updateAccount(_ request: CoreAPIV1.UpdateAccount) async throws { try await base.updateAccount(request) }
    func deleteAccount(accountID: AccountID) async throws -> CoreAccountMailPurge {
        record("deleteAccount")
        return try await base.deleteAccount(accountID: accountID)
    }
    func seedRegistryAccount(_ account: Account, authentication: AccountAuthenticationMethod, state: AccountAuthenticationState) throws {
        try base.seedRegistryAccount(account, authentication: authentication, state: state)
    }
}

private extension AccountMailSource {
    func withGeneration1() throws -> AccountMailSource {
        try AccountMailSource(accountID: accountID, kind: .direct, mode: nil, nodeID: nil, logicalMailboxID: nil,
                              providerIdentity: nil, generation: 1)
    }
}
