import Foundation
import XCTest
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostAccounts
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostNodeSeeding
import PlainpostDB
import PlainpostNodeMailMode
import PlainpostNodeTransport
import PlainpostProtocolTypes
import SQLite3
@testable import PlainpostSecrets
@testable import PlainpostService

/// The service's host of the core's Node client (P6-h2) over a real writer core: it starts the client for this Mac's
/// Node-account membership (none: no client), restarts it when the membership changes, and stops it.
final class ServiceNodeClientTests: XCTestCase {
    private var directory: URL!

    override func setUp() async throws {
        directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("plainpost-service-node-client-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
    }

    override func tearDown() async throws {
        try? FileManager.default.removeItem(at: directory)
    }

    private struct Fixture {
        let writerCore: ServiceNodeMailWriterCore
        let store: SQLiteMailStore
        let client: ServiceNodeClient
        let nodeAccounts: NodeAccountStore
        let credentials: AccountCredentialStore
    }

    private func makeFixture() throws -> Fixture {
        let databaseURL = directory.appendingPathComponent("plainpost.sqlite")
        let writerCore = try ServiceNodeMailWriterCore(besideDatabase: databaseURL)
        let store = try writerCore.openStore(at: databaseURL)
        let credentials = AccountCredentialStore(secretStore: InMemoryAccountSecretStore(), service: "ServiceNodeClientTests.\(UUID().uuidString)",
                                                 accessGroup: PlainpostAccountSharedKeychain.accessGroup)
        let endpointStore = try SyncNodeEndpointStore(secretStore: InMemoryAccountSecretStore(), accessGroup: PlainpostAccountSharedKeychain.accessGroup)
        let nodeAccounts = credentials.makeNodeAccountStore()
        let runtime = NodeAccountBrokerRuntime(credentials: credentials, endpointStore: endpointStore, platform: .macos, nodeAccounts: nodeAccounts)
        let client = ServiceNodeClient(
            core: writerCore.core, runtime: runtime, credentials: credentials, endpointStore: endpointStore, store: store,
            defaults: UserDefaults(suiteName: "ServiceNodeClientTests.\(UUID().uuidString)")!,
            interval: .seconds(3600), trustInterval: .seconds(3600))
        return Fixture(writerCore: writerCore, store: store, client: client, nodeAccounts: nodeAccounts, credentials: credentials)
    }

    private func membership(removed: Bool = false) throws -> NodeAccountMembership {
        try NodeAccountMembership(
            accountID: PlainpostAccountID("6f0c1a2b-3c4d-4e5f-8a9b-0c1d2e3f4a5b"),
            deviceID: AccountDeviceID("7a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"), platform: .macos,
            nodeID: AccountDeviceID("8b2c3d4e-5f6a-4b7c-9d8e-0f1a2b3c4d5e"), nodeSigningKeyDigest: Data(repeating: 7, count: 32),
            trustEpoch: AccountTrustEpoch(wire: "1"), label: "Mac", removed: removed)
    }

    func testADirectMacRunsNoClientAndAMemberRunsOneForItsNodeAccount() async throws {
        let fixture = try makeFixture()
        defer { fixture.writerCore.close() }
        await fixture.client.start()
        var facade = await fixture.client.facade
        XCTAssertNil(facade, "no membership: no Node client")
        XCTAssertNil(fixture.client.currentNodeAccountID())

        try fixture.nodeAccounts.saveMembership(try membership())
        await fixture.client.setVault(open: true, lockdown: false)
        await fixture.client.sessionChanged()
        facade = await fixture.client.facade
        XCTAssertEqual(facade?.client.nodeAccountID, "6f0c1a2b-3c4d-4e5f-8a9b-0c1d2e3f4a5b", "custody's key is the membership's account")
        XCTAssertEqual(facade?.config, .mac(membership: "6f0c1a2b-3c4d-4e5f-8a9b-0c1d2e3f4a5b"))
        let host = try XCTUnwrap(facade?.client.host)
        let startedAgain = try await host.start(ServiceNodeClient.clientMemberships([try membership()]))
        XCTAssertFalse(startedAgain.changed, "the core's client already runs with the Mac's config")

        await fixture.client.stop()
        let stopped = await fixture.client.facade
        XCTAssertNil(stopped)
        let stoppedAgain = try await host.stop()
        XCTAssertFalse(stoppedAgain, "the service stopped the core's client")
    }

    /// A Mac with only Direct accounts runs no Node client, but the core's intent router still holds Direct changes
    /// while the vault is closed: the service told it "closed" at launch (before the unlock) and dropped every later
    /// state, so the person's reads, archives and deletes never left and reads stayed unread until the next launch.
    func testTheVaultStateReachesTheCoreWithoutANodeAccount() async throws {
        let databaseURL = directory.appendingPathComponent("plainpost.sqlite")
        let writerCore = try ServiceNodeMailWriterCore(besideDatabase: databaseURL)
        defer { writerCore.close() }
        let store = try writerCore.openStore(at: databaseURL)
        let credentials = AccountCredentialStore(secretStore: InMemoryAccountSecretStore(), service: "ServiceNodeClientTests.\(UUID().uuidString)",
                                                 accessGroup: PlainpostAccountSharedKeychain.accessGroup)
        let endpointStore = try SyncNodeEndpointStore(secretStore: InMemoryAccountSecretStore(), accessGroup: PlainpostAccountSharedKeychain.accessGroup)
        let runtime = NodeAccountBrokerRuntime(credentials: credentials, endpointStore: endpointStore, platform: .macos,
                                               nodeAccounts: credentials.makeNodeAccountStore())
        let sent = VaultSends()
        let client = ServiceNodeClient(
            core: writerCore.core, runtime: runtime, credentials: credentials, endpointStore: endpointStore, store: store,
            defaults: UserDefaults(suiteName: "ServiceNodeClientTests.\(UUID().uuidString)")!,
            interval: .seconds(3600), trustInterval: .seconds(3600),
            sendVault: { host, open, lockdown in
                await sent.append(open, lockdown)
                try await host.setVaultOpen(open, lockdown: lockdown)
            })
        // The launch order: the vault state before the unlock, then the client, then the unlock.
        await client.setVault(open: false, lockdown: false)
        await client.start()
        let facade = await client.facade
        XCTAssertNil(facade, "a Direct Mac runs no Node client")
        await client.setVault(open: true, lockdown: false)
        let last = await sent.last
        XCTAssertEqual(last?.open, true, "the unlock reaches the core")
        await client.setVault(open: false, lockdown: true)
        let locked = await sent.last
        XCTAssertEqual(locked?.open, false, "so does a lock")
        XCTAssertEqual(locked?.lockdown, true)
        await client.stop()
    }

    /// Issue #3 M4: a trust monitor that couldn't be made when the client started (the device identity didn't read)
    /// is made on the next ask, so this Mac still observes its trust changing; before, it stayed nil until the
    /// membership changed.
    func testATrustMonitorThatCouldntBeMadeAtStartIsMadeOnTheNextAsk() async throws {
        let fixture = try makeFixture()
        defer { fixture.writerCore.close() }
        try fixture.nodeAccounts.saveMembership(try membership())
        await fixture.client.start()
        let none = await fixture.client.trustMonitor
        XCTAssertNil(none, "no device identity yet: no monitor")

        _ = try fixture.credentials.loadOrCreateDeviceIdentity()
        let monitor = await fixture.client.trustMonitor
        XCTAssertNotNil(monitor, "the identity reads now: the monitor is made")
        let same = await fixture.client.trustMonitor
        XCTAssertTrue(monitor === same, "one monitor a membership")
        await fixture.client.stop()
    }

    func testARemovedMembershipStopsTheClient() async throws {
        let fixture = try makeFixture()
        defer { fixture.writerCore.close() }
        try fixture.nodeAccounts.saveMembership(try membership())
        await fixture.client.start()
        let running = await fixture.client.facade
        let host = try XCTUnwrap(running?.client.host)
        try fixture.nodeAccounts.markRemoved(accountID: try membership().accountID, deviceID: try membership().deviceID)
        await fixture.client.refresh()
        let facade = await fixture.client.facade
        XCTAssertNil(facade, "a removed device runs no client")
        let stoppedAgain = try await host.stop()
        XCTAssertFalse(stoppedAgain, "the service stopped the core's client")
        await fixture.client.stop()
    }

    /// Several memberships (TF-11): the one client runs for the active (oldest live) membership; when that one ends,
    /// the next refresh runs it for the live one left.
    func testTheClientRunsForTheActiveMembershipAndMovesWhenItEnds() async throws {
        let fixture = try makeFixture()
        defer { fixture.writerCore.close() }
        let team = try NodeAccountMembership(
            accountID: PlainpostAccountID("9c3d4e5f-6a7b-4c8d-9e0f-1a2b3c4d5e6f"),
            deviceID: AccountDeviceID("0d1e2f3a-4b5c-4d6e-8f7a-8b9c0d1e2f3a"), platform: .macos,
            nodeID: AccountDeviceID("1e2f3a4b-5c6d-4e7f-8a9b-0c1d2e3f4a5b"), nodeSigningKeyDigest: Data(repeating: 8, count: 32),
            trustEpoch: AccountTrustEpoch(wire: "1"), label: "Mac")
        try fixture.nodeAccounts.saveMembership(try membership())
        try fixture.nodeAccounts.saveMembership(team)
        await fixture.client.start()
        var facade = await fixture.client.facade
        XCTAssertEqual(facade?.client.nodeAccountID, "6f0c1a2b-3c4d-4e5f-8a9b-0c1d2e3f4a5b")
        // #76: the core runs a client for each live membership, not only the active one.
        let host = try XCTUnwrap(facade?.client.host)
        let both = try await host.start(ServiceNodeClient.clientMemberships([try membership(), team]))
        XCTAssertFalse(both.changed, "both memberships' clients already run")

        try fixture.nodeAccounts.markRemoved(accountID: try membership().accountID, deviceID: try membership().deviceID)
        await fixture.client.refresh()
        facade = await fixture.client.facade
        XCTAssertEqual(facade?.client.nodeAccountID, team.accountID.rawValue, "the live membership left")
        XCTAssertEqual(facade?.config, .mac(membership: team.accountID.rawValue))
        let teamOnly = try await host.start(ServiceNodeClient.clientMemberships([team]))
        XCTAssertFalse(teamOnly.changed, "the ended membership's client stopped; the team's runs")
        await fixture.client.stop()
    }

    /// #76: the app's broker request about one logical mailbox (a scheduled job, a held draft) goes to the membership
    /// whose Node serves that mailbox's account; one naming none, or a Node no live membership names, gets nil (the
    /// active membership's).
    func testARequestAboutOneMailboxGoesToTheMembershipWhoseNodeServesIt() async throws {
        let fixture = try makeFixture()
        defer { fixture.writerCore.close() }
        let team = try NodeAccountMembership(
            accountID: PlainpostAccountID("9c3d4e5f-6a7b-4c8d-9e0f-1a2b3c4d5e6f"),
            deviceID: AccountDeviceID("0d1e2f3a-4b5c-4d6e-8f7a-8b9c0d1e2f3a"), platform: .macos,
            nodeID: AccountDeviceID("1e2f3a4b-5c6d-4e7f-8a9b-0c1d2e3f4a5b"), nodeSigningKeyDigest: Data(repeating: 8, count: 32),
            trustEpoch: AccountTrustEpoch(wire: "1"), label: "Mac")
        try fixture.nodeAccounts.saveMembership(try membership())
        try fixture.nodeAccounts.saveMembership(team)
        let account = Account(id: AccountID("acc-team"), displayName: "Team", email: EmailAddress("t@example.test"),
                              imapHost: "imap.example.test", smtpHost: "smtp.example.test")
        try fixture.store.cacheAccounts([account])
        let logical = String(repeating: "B", count: 42) + "A"
        let current = try fixture.store.mailSource(accountID: account.id)
        _ = try CoreNodeMirrorStore(core: fixture.writerCore.core, appStore: fixture.store).replaceMailSource(
            current.nodeBacked(nodeID: team.nodeID.rawValue.lowercased(), logicalMailboxID: logical, providerIdentity: account.email.rawValue),
            expectedGeneration: current.generation)
        func body(_ logical: String) -> Data { Data(#"{"kind":"node-sync.scheduled-jobs-read-request.v1","jobKind":"send_later","logicalMailboxID":"\#(logical)"}"#.utf8) }

        XCTAssertEqual(fixture.client.nodeAccountID(servingLogicalMailboxIn: body(logical)), team.accountID.rawValue)
        XCTAssertNil(fixture.client.nodeAccountID(servingLogicalMailboxIn: body(String(repeating: "C", count: 42) + "A")), "no account here has it")
        XCTAssertNil(fixture.client.nodeAccountID(servingLogicalMailboxIn: Data()), "a request about no mailbox")
        try fixture.nodeAccounts.markRemoved(accountID: team.accountID, deviceID: team.deviceID)
        XCTAssertNil(fixture.client.nodeAccountID(servingLogicalMailboxIn: body(logical)), "that membership ended")
    }

    /// The Mac's half of the owner's iPhone losing its membership (2026-11-12): a membership that is gone with
    /// nobody choosing to leave releases nothing on the minute's check, and says so; Stop Using's recorded leave
    /// releases them. The real writer core answers the release, with the switch host the service installs.
    func testAMissingMembershipKeepsTheNodeBackedAccountsUntilThePersonLeaves() async throws {
        let databaseURL = directory.appendingPathComponent("missing.sqlite")
        let coreFile = SQLiteMailStore.coreStoreURL(besideDatabase: databaseURL)
        try FileManager.default.createDirectory(at: coreFile.deletingLastPathComponent(), withIntermediateDirectories: true)
        let core = try PlainpostCore(
            configuration: .init(dataDirectory: coreFile.deletingLastPathComponent(), role: .writer, debugHooks: true),
            hostHandler: { request in try await CoreHostRequests.answer(request) })
        defer { core.close() }
        _ = try core.callRaw(Data(#"{"request":{"kind":"ApplyMirrorBatch","ops":[{"kind":"ScheduleMirrorAuditRetry","accountID":"-","nodeMessageIDs":["-"],"at":0}]}}"#.utf8))
        CoreMailStoreWriter.install(on: core)
        let store = try SQLiteMailStore(path: databaseURL.path, coreStore: .file(coreFile.path))
        try store.migrate()
        let account = Account(id: AccountID("acc-node"), displayName: "Node", email: EmailAddress("n@example.test"),
                              imapHost: "imap.example.test", smtpHost: "smtp.example.test")
        try store.cacheAccounts([account])
        let current = try store.mailSource(accountID: account.id)
        _ = try CoreNodeMirrorStore(core: core, appStore: store).replaceMailSource(
            current.nodeBacked(nodeID: try membership().nodeID.rawValue.lowercased(), logicalMailboxID: String(repeating: "A", count: 43),
                               providerIdentity: account.email.rawValue),
            expectedGeneration: current.generation)
        CoreNodeSwitchHost.install(CoreNodeSwitchHost(moving: { false }))
        // The service's vault answers the core's secret requests (the release's SecretProbe and SecretDelete, CR-5).
        PlainpostCoreRuntime.installCredentialVault(InMemoryCredentialVault())
        defer {
            CoreNodeSwitchHost.install(nil)
            PlainpostCoreRuntime.installCredentialVault(nil)
        }
        let credentials = AccountCredentialStore(secretStore: InMemoryAccountSecretStore(), service: "ServiceNodeClientTests.\(UUID().uuidString)",
                                                 accessGroup: PlainpostAccountSharedKeychain.accessGroup)
        let endpointStore = try SyncNodeEndpointStore(secretStore: InMemoryAccountSecretStore(), accessGroup: PlainpostAccountSharedKeychain.accessGroup)
        let nodeAccounts = credentials.makeNodeAccountStore()
        let runtime = NodeAccountBrokerRuntime(credentials: credentials, endpointStore: endpointStore, platform: .macos, nodeAccounts: nodeAccounts)
        let client = ServiceNodeClient(
            core: core, runtime: runtime, credentials: credentials, endpointStore: endpointStore, store: store,
            defaults: UserDefaults(suiteName: "ServiceNodeClientTests.\(UUID().uuidString)")!,
            interval: .seconds(3600), trustInterval: .seconds(3600))
        func kind() throws -> AccountMailSourceKind? { try store.mailSources().first { $0.accountID == account.id }?.kind }

        try nodeAccounts.saveMembership(try membership())
        await client.start()
        XCTAssertEqual(try kind(), .nodeBacked)

        // The item goes, as on the owner's iPhone (no Stop Using): the minute's check keeps the account.
        try nodeAccounts.removeAllMemberships()
        await client.refresh()
        XCTAssertEqual(try kind(), .nodeBacked, "a missing membership releases nothing")
        XCTAssertEqual(try nodeAccounts.loadMissingMembership()?.nodeBackedAccounts, 1)
        await client.refresh()
        XCTAssertEqual(try kind(), .nodeBacked)

        // The person chooses Stop Using: the leave is recorded.
        try nodeAccounts.recordLeave()
        try nodeAccounts.removeAllMemberships()
        // The accounts and their sources don't read now (the core's reads fail, CR-6): no release, and the leave is
        // kept (a read error is never "nothing Node-backed", which would forget it and show "no details" after a
        // Stop Using).
        CoreMailStoreReaders.install(CoreCallReader { _ in throw CocoaError(.fileReadUnknown) }, forCoreFile: coreFile)
        await client.refresh()
        XCTAssertTrue(try nodeAccounts.hasLeft(), "the Stop Using record survives a read that failed")
        CoreMailStoreReaders.uninstall(forCoreFile: coreFile)
        XCTAssertEqual(try kind(), .nodeBacked)

        // It reads again: the next check releases.
        await client.refresh()
        XCTAssertNotEqual(try kind(), .nodeBacked, "released (removed here: it was never signed in on this Mac)")
        XCTAssertFalse(try nodeAccounts.hasLeft(), "the release finished, so the leave is done")
        XCTAssertNil(try nodeAccounts.loadMissingMembership())
        await client.stop()
    }

    /// Reconnect from the setup page, the Mac's half: an older build released the Node's accounts to Direct when the
    /// membership went. Reconnect saves the membership and calls `sessionChanged`; the service starts the core's
    /// client, whose switcher (over the switch host the service installs, `installNodeHostPorts`) switches each
    /// Direct account the Node lists back in place with its mail kept. One the Node doesn't list stays Direct. A real
    /// writer core; the Node's wire answered in process (the core's debug route), its custody a fresh one.
    func testAfterReconnectTheDirectAccountsTheNodeListsGoBackToItWithTheirMailKept() async throws {
        let databaseURL = directory.appendingPathComponent("reconnect.sqlite")
        let coreFile = SQLiteMailStore.coreStoreURL(besideDatabase: databaseURL)
        try FileManager.default.createDirectory(at: coreFile.deletingLastPathComponent(), withIntermediateDirectories: true)
        let core = try PlainpostCore(
            configuration: .init(dataDirectory: coreFile.deletingLastPathComponent(), role: .writer, debugHooks: true),
            hostHandler: { request in try await CoreHostRequests.answer(request) })
        _ = try core.callRaw(Data(#"{"request":{"kind":"ApplyMirrorBatch","ops":[{"kind":"ScheduleMirrorAuditRetry","accountID":"-","nodeMessageIDs":["-"],"at":0}]}}"#.utf8))
        let store = try SQLiteMailStore(path: databaseURL.path, coreStore: .file(coreFile.path))
        try store.migrate()
        let onNode = Account(id: AccountID("acc-on-node"), displayName: "On the Node", email: EmailAddress("olha@gmail.com"),
                             imapHost: "imap.gmail.com", smtpHost: "smtp.gmail.com")
        let directOnly = Account(id: AccountID("acc-direct-only"), displayName: "Here only", email: EmailAddress("olha@example.test"),
                                 imapHost: "imap.example.test", smtpHost: "smtp.example.test")
        // The accounts are the core's registry (CR-6), which its switcher reads: with the engine's writer installed
        // first, seeding registers them with the running core (a raw row would wait for the next open).
        let engine = CoreMailEngine(core: core, consumer: "reconnect-mac-test")
        try store.cacheAccounts([onNode, directOnly])
        for account in [onNode, directOnly] {
            let thread = ThreadID("thr-\(account.id.rawValue)")
            try store.cacheThread(MailThread(id: thread, accountID: account.id, subjectNormalized: "harbour tour", participantEmails: []))
            try store.cacheMessage(MessageSummary(
                id: MessageID("msg-\(account.id.rawValue)"), threadID: thread, from: EmailAddress("tours@example.test"),
                subject: "Harbour tour", preview: "Your tour starts at the north pier.", smartCategory: .personal,
                sentAt: Date(timeIntervalSince1970: 1_794_000_000)))
        }
        func kind(_ account: Account) throws -> AccountMailSourceKind {
            try store.mailSources().first { $0.accountID == account.id }?.kind ?? .direct
        }
        XCTAssertEqual(try store.registryAccounts().map(\.accountID).sorted(), [directOnly.id.rawValue, onNode.id.rawValue].sorted())

        let membership = try membership()
        let credentials = AccountCredentialStore(secretStore: InMemoryAccountSecretStore(), service: "ServiceNodeClientTests.\(UUID().uuidString)",
                                                 accessGroup: PlainpostAccountSharedKeychain.accessGroup)
        let endpointStore = try SyncNodeEndpointStore(secretStore: InMemoryAccountSecretStore(), accessGroup: PlainpostAccountSharedKeychain.accessGroup)
        let nodeAccounts = credentials.makeNodeAccountStore()
        let runtime = NodeAccountBrokerRuntime(credentials: credentials, endpointStore: endpointStore, platform: .macos, nodeAccounts: nodeAccounts)
        // The service's own host ports (custody, facts, the switch's accounts and move flag) ...
        PlainpostServiceComposition.installNodeHostPorts(
            runtime: runtime, credentials: credentials, endpointStore: endpointStore, moving: MovingAccounts())
        // ... with custody of a session at the fixture Node in place of a real one.
        let endpoint = "https://reconnect-mac.example.ts.net:443"
        let reference = try SyncNodeEndpointReference(
            accountID: membership.accountID, nodeID: membership.nodeID, trustEpoch: membership.trustEpoch,
            endpointCiphertext: Data(repeating: 1, count: 48))
        let sessions = try SyncNodeEndpointStore(secretStore: InMemoryAccountSecretStore(), service: "reconnect-mac-fixture")
        let clientID = try AccountDeviceID("1e1e1e1e-1e1e-4e1e-8e1e-1e1e1e1e1e1f")
        try sessions.save(reference: reference, session: try SyncNodeStoredSession.joined(), clientID: clientID)
        let custody = try NodeSessionCustody(reference: reference, clientID: clientID, endpoint: try NodeEndpointURL(endpoint),
                                             store: sessions, identity: try AccountDeviceIdentity.generate())
        CoreNodeSessionHost.install(CoreNodeSessionHost { nodeAccountID in
            guard nodeAccountID == membership.accountID.rawValue, (try? nodeAccounts.loadActiveMembership()) != nil else { return .none }
            return .init(admission: .readWrite(binding: "reconnect-mac/\(nodeAccountID)"), custody: custody)
        })
        let node = MacReconnectFixtureNode(identity: onNode.email.rawValue)
        CoreHostRequests.install(MacReconnectFixtureNode.family, MacReconnectFixtureNode.answer(node))
        _ = try await core.submit(.debugRouteNodeToHost(.init(host: "reconnect-mac.example.ts.net")))
        let client = ServiceNodeClient(
            core: core, runtime: runtime, credentials: credentials, endpointStore: endpointStore, store: store,
            defaults: UserDefaults(suiteName: "ServiceNodeClientTests.\(UUID().uuidString)")!,
            interval: .seconds(3600), trustInterval: .seconds(3600))
        defer {
            CoreHostRequests.install(MacReconnectFixtureNode.family, nil)
            CoreNodeSessionHost.install(nil)
            CoreNodeSwitchHost.install(nil)
            core.close()
        }
        // This Mac holds both accounts' sign-ins (the switcher reads them through SecretProbe): set here, not left to
        // whatever vault an earlier test installed in the process.
        PlainpostCoreRuntime.installCredentialVault(InMemoryCredentialVault(records: [
            MailCredentialKeys.imapPassword(onNode.id): Data("imap".utf8), MailCredentialKeys.smtpPassword(onNode.id): Data("smtp".utf8),
            MailCredentialKeys.imapPassword(directOnly.id): Data("imap".utf8), MailCredentialKeys.smtpPassword(directOnly.id): Data("smtp".utf8),
        ]))
        defer { PlainpostCoreRuntime.installCredentialVault(nil) }
        await client.setVault(open: true, lockdown: false)

        // No membership (the setup page): no client, nothing moves.
        await client.start()
        let none = await client.facade
        XCTAssertNil(none)
        XCTAssertEqual(try kind(onNode), .direct)

        // Reconnect saved the membership and said the session changed.
        try nodeAccounts.saveMembership(membership)
        await client.sessionChanged()
        for _ in 0..<300 where try kind(onNode) != .nodeBacked { try await Task.sleep(for: .milliseconds(50)) }
        await client.stop()

        let source = try XCTUnwrap(store.mailSources().first { $0.accountID == onNode.id })
        XCTAssertEqual(source.kind, .nodeBacked, "the account the Node lists is the Node's again")
        XCTAssertEqual(source.nodeID?.lowercased(), membership.nodeID.rawValue.lowercased())
        XCTAssertEqual(try kind(directOnly), .direct, "the Node doesn't list this one: it stays Direct")
        XCTAssertEqual(store.messages(accountID: onNode.id).map(\.id), [MessageID("msg-\(onNode.id.rawValue)")], "switched in place: its mail kept")
        XCTAssertEqual(store.messages(accountID: directOnly.id).count, 1)
        XCTAssertEqual(Set(store.accounts.map(\.id)), [onNode.id, directOnly.id], "no second account for the same address")
        let reads = await node.catalogReads
        XCTAssertGreaterThan(reads, 0)
        withExtendedLifetime(engine) {}
    }

    /// Decision 4's mayDispatch follows the service's vault lifecycle (the old supervisor's gate).
    func testTheRuntimeGateFollowsTheVaultLifecycle() async throws {
        let store = try SQLiteMailStore(path: directory.appendingPathComponent("gate.sqlite").path)
        try store.migrate()
        let operations = PlainpostServiceOperations(
            applicationSupportURL: directory, store: store,
            assembly: SQLiteCredentialVaultAssembly(store: store, provider: GateVaultKeyProvider()),
            backgroundJobWakeScheduler: GateNoopWakeScheduler(), mailMonitorFactory: { _ in GateNoopMailMonitor() },
            nodeMailWriter: store)
        let closed = await operations.runtimeIsOpen
        XCTAssertFalse(closed, "nothing dispatches before the runtime opens")
        await operations.reopenRuntimeConstruction()
        let open = await operations.runtimeIsOpen
        XCTAssertTrue(open)
        await operations.beginVaultLockdown()
        let locked = await operations.runtimeIsOpen
        XCTAssertFalse(locked, "a vault lockdown closes the gate")
    }
}

private actor VaultSends {
    private(set) var all: [(open: Bool, lockdown: Bool)] = []
    var last: (open: Bool, lockdown: Bool)? { all.last }
    func append(_ open: Bool, _ lockdown: Bool) { all.append((open, lockdown)) }
}

private struct GateVaultKeyProvider: VaultKeyProvider {
    func createIfMissing() async throws {}
    func load(interactive: Bool, prompt: String?) async throws -> Data? { Data(repeating: 0x44, count: 32) }
    func countMatchingItems() async throws -> Int { 1 }
}

private actor GateNoopMailMonitor: ServiceMailMonitoring {
    func start() {}
    func stop() {}
}

private actor GateNoopWakeScheduler: BackgroundJobWakeScheduling {
    func replaceWake(at date: Date?, action: @escaping @Sendable () async -> Void) {}
}

/// The reconnected Node for the Mac's test, answered through the core's debug route (`DebugNodeHTTP`, the family the
/// iPhone's fixture Node uses): one ready Gmail account; every other route is a 404, which the switch doesn't need.
private actor MacReconnectFixtureNode {
    static let family = CoreHostRequests.Family(
        name: "debugNodeHTTP", unavailable: "no fixture Node is installed in this process", answersConcurrently: true
    ) { request in
        if case .debugNodeHTTP = request { return true }
        return false
    }

    static func answer(_ node: MacReconnectFixtureNode) -> CoreHostRequests.Answer {
        { request in
            guard case .debugNodeHTTP(let http) = request, let body = Data(base64Encoded: http.body) else {
                throw CoreHostRequests.Unavailable(description: "not a DebugNodeHTTP request")
            }
            let (status, reply) = try await node.answer(method: http.method, path: http.path, body: body)
            return .debugNodeHTTPResult(.init(status: status, headers: [], body: reply.base64EncodedString()))
        }
    }

    private let identity: String
    private let logical = LogicalMailboxID(rawValue: Data(repeating: 6, count: 32))!
    private(set) var catalogReads = 0

    init(identity: String) { self.identity = identity }

    func answer(method: String, path: String, body: Data) throws -> (Int, Data) {
        guard method == "GET", path == "/v1/mail/accounts" else { return (404, Data()) }
        catalogReads += 1
        let account = try NodeSyncMailAccount(assignments: [
            NodeSyncDiscoveredMailbox(displayName: "Inbox", logicalMailboxID: logical, mailboxHandle: "INBOX", role: "inbox", authorityEpoch: "1"),
        ], logicalMailboxID: logical, primary: true, providerIdentity: identity, providerKind: "gmail", state: .ready)
        return (200, try NodeSyncMailModeCodec.encodeMailAccountsResult(NodeSyncMailAccountsResult(accounts: [account], primaryState: .available)))
    }
}
