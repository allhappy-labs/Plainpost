import Foundation
import GRDB
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostCoreTestSupport
@testable import PlainpostDB
@testable import PlainpostIOSRuntime
import PlainpostProtocolTypes
@testable import PlainpostUI
import XCTest

/// The iPhone's own engine wiring (`IOSCoreMailEngine`) over the core's registry (CR-6): the phone's accounts are the
/// core's `Accounts`, read through its writer core, and app-DB rows of an account the registry doesn't have go at the
/// next registry change (`AccountJanitor`, CR-10). On macOS and the iOS simulator.
final class IOSCoreMailEngineRegistryTests: XCTestCase {
    private var world: CoreReadInstallWorld!

    override func setUpWithError() throws {
        world = try CoreReadInstallWorld()
    }

    override func tearDown() {
        world?.close()
        world = nil
    }

    func testThePhonesAccountsAreTheCoresRegistry() async throws {
        let engine = IOSCoreMailEngine(core: world.writer)
        defer { withExtendedLifetime(engine) {} }
        let store = try world.store()
        let accountID = CoreReadInstallWorld.accountID
        await engine.prepare(store: store)
        XCTAssertEqual(try store.readDeviceDirectSyncAccounts().map(\.id), [accountID])
        // App-DB rows of an account the registry doesn't have (CR-10: the app DB keeps no accounts of its own) are
        // not an account of the phone's, and `AccountJanitor` removes them at the next registry change.
        try await store.databasePool.write { database in
            for id in ["acc_app_db_only", accountID.rawValue] {
                try database.execute(sql: """
                    INSERT INTO thread_summaries (account_id, thread_key, version, text, provider_id, model_id, created_at)
                        VALUES (?, 'k', 'v', 'Summary', 'p', 'm', 0)
                    """, arguments: [id])
            }
        }
        XCTAssertEqual(try store.readAccounts().map(\.id), [accountID])
        engine.accountsChanged(store: store)
        let outcome = await CoreMailEngine.reconcileAccounts(store: store)
        XCTAssertTrue([.cleaned([AccountID("acc_app_db_only")]), .cleaned([])].contains(outcome), "\(outcome)")
        let rows = try await store.databasePool.read {
            try String.fetchAll($0, sql: "SELECT DISTINCT account_id FROM thread_summaries ORDER BY account_id")
        }
        XCTAssertEqual(rows, [accountID.rawValue])
    }

    /// One source row the phone can't map leaves out only its own account (fail closed: it might be a Sync
    /// Node account), logged; the other accounts are still served and registered.
    func testAnUnmappableSourceRowLeavesOutOnlyItsAccount() throws {
        let good = CoreAPIV1.MailSourceRow(accountID: "acc_good", source: "direct", mode: nil, nodeID: nil,
                                           logicalMailboxID: nil, providerIdentity: nil, generation: 3)
        let bad = CoreAPIV1.MailSourceRow(accountID: "acc_bad", source: "not-a-source", mode: nil, nodeID: nil,
                                          logicalMailboxID: nil, providerIdentity: nil, generation: 1)
        let served = DeviceMailScope.served(rows: [bad, good], accountIDs: [AccountID("acc_good"), AccountID("acc_bad")])
        XCTAssertEqual(served.directSyncAccountIDs, [AccountID("acc_good")])
        XCTAssertEqual(served.generations, [AccountID("acc_good"): 3])
    }
}
