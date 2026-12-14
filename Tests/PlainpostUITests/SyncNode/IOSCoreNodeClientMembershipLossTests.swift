#if DEBUG
import Foundation
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
@testable import PlainpostDB
import PlainpostIOSRuntime
import PlainpostNodeMailMode
import PlainpostNodeSeeding
import PlainpostSecrets
import SQLite3
import XCTest
import PlainpostProtocolTypes

/// The iPhone's half of the owner's iPhone losing its Sync Node membership (2026-11-12): its production Node client
/// over a real writer core. Every start used to release every Node-backed account the moment the membership read as
/// absent; now only a leave the person chose does, and an absent membership is kept and recorded.
final class IOSCoreNodeClientMembershipLossTests: XCTestCase {
    func testAMissingMembershipKeepsTheNodeBackedAccountsUntilThePersonLeaves() async throws {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("ios-node-membership-loss-\(UUID().uuidString.prefix(8))", isDirectory: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let url = directory.appendingPathComponent("plainpost.sqlite")
        let coreFile = SQLiteMailStore.coreStoreURL(besideDatabase: url)
        try FileManager.default.createDirectory(at: coreFile.deletingLastPathComponent(), withIntermediateDirectories: true)
        let core = try PlainpostCore(
            configuration: .init(dataDirectory: coreFile.deletingLastPathComponent(), role: .writer, debugHooks: true),
            hostHandler: { request in try await CoreHostRequests.answer(request) })
        defer { core.close() }
        _ = try core.callRaw(Data(#"{"request":{"kind":"ApplyMirrorBatch","ops":[{"kind":"ScheduleMirrorAuditRetry","accountID":"-","nodeMessageIDs":["-"],"at":0}]}}"#.utf8))
        CoreMailStoreWriter.install(on: core)
        let store = try SQLiteMailStore(path: url.path, coreStore: .file(coreFile.path))
        try store.migrate()
        let account = Account(id: AccountID("acc-node"), displayName: "Node", email: EmailAddress("node@example.test"),
                              imapHost: "imap.example.test", smtpHost: "smtp.example.test")
        try store.cacheAccounts([account])
        let membership = try NodeAccountMembership(
            accountID: PlainpostAccountID("6f0c1a2b-3c4d-4e5f-8a9b-0c1d2e3f4a5b"), deviceID: AccountDeviceID("7a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"),
            platform: .ios, nodeID: AccountDeviceID("8b2c3d4e-5f6a-4b7c-9d8e-0f1a2b3c4d5e"), nodeSigningKeyDigest: Data(repeating: 7, count: 32),
            trustEpoch: AccountTrustEpoch(wire: "1"), label: "iPhone")
        let current = try store.mailSource(accountID: account.id)
        _ = try CoreNodeMirrorStore(core: core, appStore: store).replaceMailSource(
            current.nodeBacked(nodeID: membership.nodeID.rawValue.lowercased(), logicalMailboxID: String(repeating: "A", count: 43),
                               providerIdentity: account.email.rawValue),
            expectedGeneration: current.generation)
        let credentials = AccountCredentialStore(secretStore: InMemoryAccountSecretStore(), service: "IOSCoreNodeClientMembershipLossTests.\(UUID().uuidString)")
        let nodeAccounts = credentials.makeNodeAccountStore()
        let endpointStore = try SyncNodeEndpointStore(secretStore: InMemoryAccountSecretStore())
        let client = IOSCoreNodeClient.production(credentials: credentials, endpointStore: endpointStore)
        client.attach(core: core, store: store, moving: { false }, observeEvents: nil)
        // The app's vault answers the core's secret requests (the release's SecretProbe and SecretDelete, CR-5).
        PlainpostCoreRuntime.installCredentialVault(InMemoryCredentialVault())
        defer { PlainpostCoreRuntime.installCredentialVault(nil) }
        func kind() throws -> AccountMailSourceKind? { try store.mailSources().first { $0.accountID == account.id }?.kind }

        try nodeAccounts.saveMembership(membership)
        try await client.start()
        try await client.stop()
        XCTAssertEqual(try kind(), .nodeBacked)
        // The Sync Node page's membership list reads the addresses this iPhone has through each Node (TF-11).
        XCTAssertEqual(client.addressesByNode()?[membership.nodeID.rawValue.lowercased()], ["node@example.test"])

        // The membership goes from the Keychain with nobody choosing Stop Using, then the app starts again.
        try nodeAccounts.removeAllMemberships()
        try await client.start()
        XCTAssertEqual(try kind(), .nodeBacked, "a missing membership releases nothing")
        XCTAssertEqual(try nodeAccounts.loadMissingMembership()?.nodeBackedAccounts, 1, "and is recorded for the page and the banner")
        await client.releaseAccountsOfFormerNode()
        XCTAssertEqual(try kind(), .nodeBacked)

        // Stop Using: the leave is recorded before the membership goes.
        try nodeAccounts.recordLeave()
        try nodeAccounts.removeAllMemberships()
        // The accounts and their sources don't read now (the core's reads fail, CR-6): no release, and the leave is
        // kept (a read error is never "nothing Node-backed", which would forget it and show "no details" after a
        // Stop Using).
        CoreMailStoreReaders.install(CoreCallReader { _ in throw CocoaError(.fileReadUnknown) }, forCoreFile: coreFile)
        await client.releaseAccountsOfFormerNode()
        XCTAssertTrue(try nodeAccounts.hasLeft(), "the Stop Using record survives a read that failed")
        CoreMailStoreReaders.uninstall(forCoreFile: coreFile)
        XCTAssertEqual(try kind(), .nodeBacked)

        // It reads again: the release follows.
        await client.releaseAccountsOfFormerNode()
        XCTAssertNotEqual(try kind(), .nodeBacked, "released (removed here: it was never signed in on this iPhone)")
        XCTAssertFalse(try nodeAccounts.hasLeft())
    }

    /// Several memberships (TF-11): the iPhone's one client serves the active (oldest live) membership, the session
    /// host answers each by its own Node account ID, and the next live one takes over once the first ends.
    func testTheClientServesTheActiveMembershipOfSeveral() throws {
        let credentials = AccountCredentialStore(secretStore: InMemoryAccountSecretStore(), service: "IOSCoreNodeClientMembershipLossTests.\(UUID().uuidString)")
        let nodeAccounts = credentials.makeNodeAccountStore()
        let client = IOSCoreNodeClient.production(credentials: credentials, endpointStore: try SyncNodeEndpointStore(secretStore: InMemoryAccountSecretStore()))
        let personal = try NodeAccountMembership(
            accountID: PlainpostAccountID("6f0c1a2b-3c4d-4e5f-8a9b-0c1d2e3f4a5b"), deviceID: AccountDeviceID("7a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"),
            platform: .ios, nodeID: AccountDeviceID("8b2c3d4e-5f6a-4b7c-9d8e-0f1a2b3c4d5e"), nodeSigningKeyDigest: Data(repeating: 7, count: 32),
            trustEpoch: AccountTrustEpoch(wire: "1"), label: "iPhone")
        let team = try NodeAccountMembership(
            accountID: PlainpostAccountID("9c3d4e5f-6a7b-4c8d-9e0f-1a2b3c4d5e6f"), deviceID: AccountDeviceID("0d1e2f3a-4b5c-4d6e-8f7a-8b9c0d1e2f3a"),
            platform: .ios, nodeID: AccountDeviceID("1e2f3a4b-5c6d-4e7f-8a9b-0c1d2e3f4a5b"), nodeSigningKeyDigest: Data(repeating: 8, count: 32),
            trustEpoch: AccountTrustEpoch(wire: "1"), label: "iPhone")
        try nodeAccounts.saveMembership(personal)
        try nodeAccounts.saveMembership(team)
        XCTAssertEqual(client.sessions.nodeAccountID(), personal.accountID.rawValue)
        XCTAssertEqual(client.sessions.nodeID(), personal.nodeID.rawValue)
        // The session host's lookup: each membership by its own Node account ID, none for another.
        XCTAssertEqual(client.nodeAccount?.readMembership(nodeAccountID: team.accountID.rawValue), .member(team))
        XCTAssertEqual(client.nodeAccount?.readMembership(nodeAccountID: "00000000-0000-4000-8000-000000000000"), NodeAccountBrokerRuntime.MembershipRead.none)

        try nodeAccounts.markRemoved(accountID: personal.accountID, deviceID: personal.deviceID)
        XCTAssertEqual(client.sessions.nodeAccountID(), team.accountID.rawValue)
        XCTAssertEqual(client.sessions.nodeID(), team.nodeID.rawValue)
    }

    /// A newly found missing membership tells the page at once (`.accounts`), on both hosts.
    func testANewlyMissingMembershipIsAnnouncedOnce() {
        let credentials = AccountCredentialStore(secretStore: InMemoryAccountSecretStore(), service: "IOSCoreNodeClientMembershipLossTests.\(UUID().uuidString)")
        let runtime = NodeAccountBrokerRuntime(credentials: credentials, endpointStore: try! SyncNodeEndpointStore(secretStore: InMemoryAccountSecretStore()), platform: .ios)
        let fired = Counter()
        runtime.membershipMissing.set { fired.add() }
        let expectation = expectation(description: "decided")
        Task {
            _ = await runtime.formerNodeRelease(nodeBackedAccounts: 1)
            _ = await runtime.formerNodeRelease(nodeBackedAccounts: 1)
            expectation.fulfill()
        }
        wait(for: [expectation], timeout: 10)
        XCTAssertEqual(fired.value, 1)
    }

    private final class Counter: @unchecked Sendable {
        private let lock = NSLock()
        private var count = 0
        func add() { lock.withLock { count += 1 } }
        var value: Int { lock.withLock { count } }
    }
}
#endif
