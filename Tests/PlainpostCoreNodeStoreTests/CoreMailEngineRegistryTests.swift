import Foundation
import GRDB
import PlainpostCoreBridge
import PlainpostCoreTestSupport
import PlainpostProtocolTypes
import XCTest
@testable import PlainpostCore
@testable import PlainpostCoreNodeStore
@testable import PlainpostDB

/// The shared engine and the core's registry (core-account-registry CR-6, CR-10), both apps: the engine never
/// registers or removes an account (the core loads and keeps its registry), `AccountJanitor` removes what an account
/// the registry dropped left in the app DB (at the next open when its `AccountsChanged` was missed), and a registry the
/// core hasn't loaded deletes nothing. On macOS and the iOS simulator.
final class CoreMailEngineRegistryTests: XCTestCase {
    private var world: CoreReadInstallWorld!
    private var engine: CoreMailEngine!

    override func setUpWithError() throws {
        world = try CoreReadInstallWorld()
        engine = CoreMailEngine(core: world.writer, consumer: "registry-test")
        CoreMailStoreReader.install(on: world.writer)
    }

    override func tearDown() {
        engine = nil
        world?.close()
        world = nil
    }

    private var accountID: AccountID { CoreReadInstallWorld.accountID }

    /// The accounts with rows in the app DB's account-scoped tables.
    private func appRowIDs(_ store: SQLiteMailStore) throws -> [String] {
        try store.databasePool.read { database in
            try AccountScopedTables.all.flatMap { scoped in
                try String.fetchAll(database, sql: "SELECT DISTINCT \(scoped.column) FROM \(scoped.table) WHERE \(scoped.column) IS NOT NULL")
            }
        }.reduce(into: Set<String>()) { $0.insert($1) }.sorted()
    }

    /// One row in each simple account-scoped cache, and an account-owned job, for `accountID`.
    private func seedAccountScopedRows(_ store: SQLiteMailStore, accountID: AccountID) throws {
        try Self.seedAccountScopedRows(store, accountID: accountID)
    }

    private static func seedAccountScopedRows(_ store: SQLiteMailStore, accountID: AccountID) throws {
        let id = accountID.rawValue
        try store.databasePool.write { database in
            try database.execute(sql: """
                INSERT INTO thread_summaries (account_id, thread_key, version, text, provider_id, model_id, created_at)
                    VALUES (?, 'k', 'v', 'Summary', 'p', 'm', 0);
                INSERT INTO auto_drafts (message_id, account_id, thread_key, replies_json, provider_id, model_id, created_at)
                    VALUES ('m_' || ?, ?, 'k', '[]', 'p', 'm', 0);
                INSERT INTO message_translations (message_id, target_language_id, source_fingerprint, provider_id, model_id,
                    contract_version, body_kind, translated_body, created_at, updated_at, source_account_id)
                    VALUES ('m_' || ?, 'de', 'f', 'p', 'm', 'v1', 'plain', 'Hallo', 0, 0, ?);
                INSERT INTO mac_new_mail_deliveries (id, account_id, kind, state, event_count, first_provider_arrival_at,
                    expires_at, created_at, updated_at) VALUES ('d_' || ?, ?, 'individual', 'ready', 1, 0, 0, 0, 0);
                INSERT INTO mac_new_mail_events (id, account_id, message_id, state, provider_arrival_at, expires_at,
                    delivery_id, created_at, updated_at) VALUES ('e_' || ?, ?, 'm_' || ?, 'assigned', 0, 0, 'd_' || ?, 0, 0);
                """, arguments: [id, id, id, id, id, id, id, id, id, id, id])
        }
    }

    /// Waits up to 5 s for `condition`.
    private func eventually(_ condition: () throws -> Bool) async throws -> Bool {
        for _ in 0..<100 {
            if try condition() { return true }
            try await Task.sleep(for: .milliseconds(50))
        }
        return try condition()
    }

    /// The data-loss guard's Swift half: an account that became Node-backed keeps its registry row. The old registry
    /// loop removed it once it stopped syncing directly, and the switcher's next release then read the missing row
    /// as "not signed in here" and deleted the account with its mail and secrets.
    func testAnAccountThatBecameNodeBackedKeepsItsRegistryRow() async throws {
        let store = try world.store()
        await engine.prepare(store: store)
        XCTAssertEqual(try store.registryAccounts().map(\.accountID), [accountID.rawValue])
        try seedAccountScopedRows(store, accountID: accountID)

        CoreAttachSeedingForTesting.isOn = true
        let seeding = try world.store()
        let accountID = accountID
        try await seeding.databasePool.write { database in
            try database.execute(sql: """
                UPDATE \(SQLiteMailStore.coreSchemaName).account_mail_sources
                SET kind = 'node_backed', mode = 'node', node_id = 'a5be1f45-6473-4d29-bc58-18b63f13b1ea',
                    logical_mailbox_id = 'AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA',
                    provider_identity = 'reader@example.test', generation = 2
                WHERE account_id = ?
                """, arguments: [accountID.rawValue])
        }
        CoreAttachSeedingForTesting.isOn = false
        XCTAssertEqual(try store.mailSource(accountID: accountID).kind, .nodeBacked)

        engine.accountsChanged(store: store)
        await engine.prepare(store: store)
        MailStoreChangeSignal.post(scope: .accounts)
        let outcome1 = await CoreMailEngine.reconcileAccounts(store: store)
        XCTAssertEqual(outcome1, .cleaned([]))
        try await Task.sleep(for: .milliseconds(200))

        XCTAssertEqual(try store.registryAccounts().map(\.accountID), [accountID.rawValue],
                       "the Node-backed account's registry row stays")
        XCTAssertEqual(try appRowIDs(store), [accountID.rawValue])
        // The core refuses to drop it too (defence in depth).
        XCTAssertThrowsError(try world.writer.call(.removeAccount(.init(accountID: accountID.rawValue)))) { error in
            guard case PlainpostCore.CoreError.failed(let code, _) = error else { return XCTFail("\(error)") }
            XCTAssertEqual(code, .storeRefused)
        }
    }

    /// A missed `AccountsChanged` costs nothing: an account another process removed from the registry while no event
    /// reached this one loses its app-DB rows at the next open (the engine's `prepare`), and a live account's stay.
    func testAMissedAccountsChangedIsCleanedAtTheNextOpen() async throws {
        let store = try world.store()
        await engine.prepare(store: store)
        let kept = Account(id: AccountID("acc_kept_example_test"), displayName: "Kept", email: EmailAddress("kept@example.test"),
                           imapHost: "imap.example.test", smtpHost: "smtp.example.test")
        try CoreTestRegistry.register(kept, on: world.writer, imap: .ssl, smtp: .implicitTLS)
        try seedAccountScopedRows(store, accountID: accountID)
        try seedAccountScopedRows(store, accountID: kept.id)
        let outcome2 = await CoreMailEngine.reconcileAccounts(store: store)
        XCTAssertEqual(outcome2, .cleaned([]), "both accounts are live")
        XCTAssertEqual(try appRowIDs(store), [kept.id.rawValue, accountID.rawValue].sorted())

        // Another process deleted the first account from the registry; no event reaches this one.
        CoreAttachSeedingForTesting.isOn = true
        let seeding = try world.store()
        let accountID = accountID
        try await seeding.databasePool.write { database in
            try database.execute(sql: "DELETE FROM \(SQLiteMailStore.coreSchemaName).core_accounts WHERE account_id = ?",
                                 arguments: [accountID.rawValue])
        }
        CoreAttachSeedingForTesting.isOn = false
        XCTAssertEqual(try appRowIDs(store), [kept.id.rawValue, accountID.rawValue].sorted(), "nothing ran yet")

        // The next open.
        let reopened = CoreMailEngine(core: world.writer, consumer: "registry-test-reopened")
        await reopened.prepare(store: store)
        let kept2 = kept.id.rawValue
        let cleaned = try await eventually { try self.appRowIDs(store) == [kept2] }
        let left = try appRowIDs(store)
        XCTAssertTrue(cleaned, "the removed account's rows go at the next open: \(left)")
        let outcome3 = await CoreMailEngine.reconcileAccounts(store: store)
        XCTAssertEqual(outcome3, .cleaned([]), "nothing more to change")
    }

    /// An account added while a cleanup runs keeps its rows: the janitor reads the app DB before the registry. Its
    /// registry read here misses the new account, whose first rows land right after that read (the open's cleanup
    /// starved under load while the account was added); read the other way round, the account lost them.
    func testAnAccountAddedDuringACleanupKeepsItsRows() async throws {
        let store = try world.store()
        await engine.prepare(store: store)
        try seedAccountScopedRows(store, accountID: accountID)
        let added = AccountID("acc_added_example_test")
        let registry = try store.registryAccounts()
        XCTAssertEqual(registry.map(\.accountID), [accountID.rawValue])
        let racing = CoreCallReader { _ in
            try Self.seedAccountScopedRows(store, accountID: added)
            return try JSONEncoder().encode(CoreAPIV1.ResponseEnvelope(
                ok: true, result: .accountsResult(.init(loaded: true, accounts: registry))))
        }
        CoreMailStoreReaders.install(racing, forCoreFile: world.coreFile)
        let outcome = await AccountJanitor(store: store).run()
        CoreMailStoreReader.install(on: world.writer)
        XCTAssertEqual(outcome, .cleaned([]))
        XCTAssertEqual(try appRowIDs(store), [added.rawValue, accountID.rawValue].sorted(), "the added account's rows stay")
    }

    /// A registry the core can't read yet (`loaded: false`) is "unknown": the account list throws and the janitor
    /// deletes nothing, so neither onboarding nor an empty app DB follows a half-open core.
    func testARegistryTheCoreHasntLoadedIsUnknownAndDeletesNothing() async throws {
        let store = try world.store()
        await engine.prepare(store: store)
        try seedAccountScopedRows(store, accountID: accountID)
        try seedAccountScopedRows(store, accountID: AccountID("acc_gone_example_test"))
        let unloaded = CoreCallReader { _ in
            try JSONEncoder().encode(CoreAPIV1.ResponseEnvelope(
                ok: true, result: .accountsResult(.init(loaded: false, accounts: []))))
        }
        CoreMailStoreReaders.install(unloaded, forCoreFile: world.coreFile)
        defer { CoreMailStoreReader.install(on: world.writer) }
        XCTAssertThrowsError(try store.readAccounts()) { XCTAssertTrue($0 is AccountRegistryNotLoaded, "\($0)") }
        let outcome4 = await CoreMailEngine.reconcileAccounts(store: store)
        XCTAssertEqual(outcome4, .skipped)
        engine.accountsChanged(store: store)
        try await Task.sleep(for: .milliseconds(300))
        XCTAssertEqual(try appRowIDs(store), ["acc_gone_example_test", accountID.rawValue].sorted(), "every row stays")
    }
}
