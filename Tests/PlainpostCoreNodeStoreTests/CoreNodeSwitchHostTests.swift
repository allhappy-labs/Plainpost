import Foundation
import GRDB
import PlainpostAccounts
import PlainpostCoreBridge
import PlainpostNodeMailMode
import PlainpostProtocolTypes
import PlainpostSecrets
import PlainpostTestSupport
import Synchronization
import XCTest
@testable import PlainpostCore
@testable import PlainpostCoreNodeStore
@testable import PlainpostDB

/// The switch's host request (P6-sw) and the vault's SecretProbe the core's switcher reads (CR-5), and a move's switch
/// half and the pending switches' cut-over through a real writer core. Shared by both apps.
final class CoreNodeSwitchHostTests: XCTestCase {
    private var url: URL!
    private var store: SQLiteMailStore!
    private var transplant: CoreTransplant!

    /// A vault whose reads of one account's secrets fail, as a locked keychain's do.
    private actor LockedFor: CredentialVault {
        let locked: AccountID
        let inner: InMemoryCredentialVault

        init(locked: AccountID, inner: InMemoryCredentialVault) {
            self.locked = locked
            self.inner = inner
        }

        func store(_ secret: Data, for key: CredentialRecordKey) async throws { try await inner.store(secret, for: key) }
        func remove(_ key: CredentialRecordKey) async throws { try await inner.remove(key) }
        func load(_ key: CredentialRecordKey) async throws -> Data? {
            if key == MailCredentialKeys.imapPassword(locked) { throw CredentialVaultError.locked }
            return try await inner.load(key)
        }
        func loadOrCreate(_ keys: [CredentialRecordKey], create: @escaping @Sendable () throws -> [Data]) async throws -> [Data?] {
            try await inner.loadOrCreate(keys, create: create)
        }
    }

    override func setUpWithError() throws {
        url = SQLiteTestFiles.databaseURL("node-switch-host")
        let url = url!
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        store = try CoreTransplant.appStore(path: url.path)
        try store.migrate()
        transplant = try CoreTransplant(store: store)
        // here: signed in here; away: a server but no saved password; locked: its password can't be read;
        // node: came through the Node (no server).
        for (id, host) in [("here", "imap.example.test"), ("away", "imap.example.test"), ("locked", "imap.example.test"), ("node", "")] {
            try store.seedRegistryAccount(
                Account(id: AccountID(id), displayName: id, email: EmailAddress("\(id)@example.test"), imapHost: host, smtpHost: "smtp"),
                origin: host.isEmpty ? .node : nil)
        }
    }

    private func host(moving: @escaping @Sendable () async -> Bool = { false }) -> CoreNodeSwitchHost {
        CoreNodeSwitchHost(moving: moving)
    }

    /// CR-5: the switcher's sign-in read is the vault's SecretProbe. A record the vault can't read throws (the core
    /// reads a failed probe as unreadable), so a locked keychain never reads as "not signed in here" (S1).
    func testTheVaultsProbeNeverReadsALockedRecordAsAbsent() async throws {
        let inner = InMemoryCredentialVault()
        try await inner.store(Data("secret".utf8), for: MailCredentialKeys.imapPassword(AccountID("here")))
        try await inner.store(Data("secret".utf8), for: MailCredentialKeys.imapPassword(AccountID("locked")))
        let vault = CoreSecretHost(vault: LockedFor(locked: AccountID("locked"), inner: inner))
        func probe(_ id: String) async throws -> CoreAPIV1.HostResult? {
            try await vault.answer(.secretProbe(.init(ref: .init(accountID: id, kind: .imapPassword))))
        }
        let here = try await probe("here")
        XCTAssertEqual(here, .secretProbeResult(.init(state: .present)))
        let away = try await probe("away")
        XCTAssertEqual(away, .secretProbeResult(.init(state: .absent)))
        do {
            _ = try await probe("locked")
            XCTFail("a locked record answered")
        } catch CredentialVaultError.locked {}
    }

    func testTheMovingFlagIsTheHostsAndTheFamilyRoutesThroughTheRegistry() async throws {
        let flag = Mutex(false)
        let host = host { flag.withLock { $0 } }
        CoreNodeSwitchHost.install(host)
        defer { CoreNodeSwitchHost.install(nil) }
        let idle = try await CoreHostRequests.answer(.nodeSwitchMoving(.init()))
        XCTAssertEqual(idle, .nodeSwitchMovingResult(.init(moving: false)))
        flag.withLock { $0 = true }
        let busy = try await CoreHostRequests.answer(.nodeSwitchMoving(.init()))
        XCTAssertEqual(busy, .nodeSwitchMovingResult(.init(moving: true)))
        CoreNodeSwitchHost.install(nil)
        do {
            _ = try await CoreHostRequests.answer(.nodeSwitchMoving(.init()))
            XCTFail("answered with nothing installed")
        } catch is CoreHostRequests.Unavailable {}
    }

    /// Before the Node client installs the core's lane (P6-h0) the core answers node_unavailable: the move's switch
    /// waits rather than failing.
    func testAMoveThroughACoreWithoutItsNodeSideWaits() async throws {
        let outcome = await NodeAccountMove.attach(AccountID("here"), email: "here@example.test", nodeAccountID: "member-1",
                                                   core: CoreNodeAccountAttach.core(transplant.core))
        XCTAssertEqual(outcome, .switchPending)
    }

    /// The cut-over: Swift's stored switches reach the core's store (its diagnosis lists them) and the defaults key
    /// goes; a second import adds nothing.
    func testSwiftsPendingSwitchesMoveIntoTheCoreOnce() async throws {
        let suite = "node-switch-import-\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let pending = NodePendingSwitchStore(defaults: defaults, plainpostAccountID: "device")
        pending.record(AccountID("here"), at: Date(timeIntervalSince1970: 1_700_000_000))
        pending.record(AccountID("away"), at: Date(timeIntervalSince1970: 1_700_000_100))
        pending.setProblem(.init(message: "words", code: "pending.missing_on_node"), for: AccountID("away"))
        let core = transplant.core
        let submit: @Sendable (CoreAPIV1.Request) async throws -> CoreAPIV1.Result = { try await core.submit($0) }

        let imported = try await NodePendingSwitchImport.run(store: pending, plainpostAccountID: "device", submit: submit)
        XCTAssertEqual(imported, 2)
        XCTAssertTrue(pending.load().isEmpty)
        XCTAssertNil(defaults.data(forKey: "plainpost.sync-node.pending-switch.v1.device"))

        guard case .nodeSwitchDiagnosisResult(let diagnosis) = try await core.submit(.nodeSwitchDiagnosis(.init())) else {
            return XCTFail("no diagnosis")
        }
        let byID = Dictionary(uniqueKeysWithValues: diagnosis.pending.map { ($0.accountID, $0) })
        XCTAssertEqual(Set(byID.keys), ["here", "away"])
        XCTAssertEqual(byID["here"]?.recordedAt, 1_700_000_000)
        XCTAssertNil(byID["here"]?.problem)
        XCTAssertEqual(byID["away"]?.problem?.reason, .missingOnNode)

        // A repeat (a key left by a lost answer) adds nothing.
        pending.record(AccountID("here"), at: Date(timeIntervalSince1970: 1_700_000_500))
        let repeated = try await NodePendingSwitchImport.run(store: pending, plainpostAccountID: "device", submit: submit)
        XCTAssertEqual(repeated, 0)
        XCTAssertTrue(pending.load().isEmpty)
    }
}
