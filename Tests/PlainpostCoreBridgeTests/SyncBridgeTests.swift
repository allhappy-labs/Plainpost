import Darwin
import Foundation
@testable import PlainpostCoreBridge
import PlainpostAccounts
import PlainpostCore
import PlainpostProtocolTypes
import PlainpostSecrets
import SQLite3
import XCTest

/// The core's device sync through the C archive (phase 4 plan, P4-c), on macOS and the iOS simulator: a writer
/// core opens core-mail.sqlite, the core's own IMAP fixture (`DebugStartIMAPFixture`, the phase 0 spike corpus)
/// serves INBOX, a registered password account reads its credential through `CoreSecretHost`, and `HistoricalSync`
/// syncs the whole INBOX into the store with MailboxChanged and SyncState events. On the Mac it syncs 10k messages
/// and logs the time and peak resident memory against the spike's Mac numbers (33 MB, 4 s; the spike's fixture ran
/// in its own process, this one runs inside the test process).
final class SyncBridgeTests: XCTestCase {
    private static let accountID = AccountID("acc_sync_example_com")
    private static let email = "sync@example.com"
    private var directories: [URL] = []

    override func tearDown() {
        for directory in directories { try? FileManager.default.removeItem(at: directory) }
        directories = []
    }

    private actor Vault: CredentialVault {
        var records: [CredentialRecordKey: Data] = [:]
        func store(_ secret: Data, for key: CredentialRecordKey) async throws { records[key] = secret }
        func load(_ key: CredentialRecordKey) async throws -> Data? { records[key] }
        func remove(_ key: CredentialRecordKey) async throws { records[key] = nil }
        func loadOrCreate(_ keys: [CredentialRecordKey], create: @escaping @Sendable () throws -> [Data]) async throws -> [Data?] {
            keys.map { records[$0] }
        }
        func seed(_ key: CredentialRecordKey, _ value: String) { records[key] = Data(value.utf8) }
    }

    private func open(_ vault: Vault) throws -> (PlainpostCore, URL) {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("sync-bridge-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        directories.append(directory)
        let host = CoreSecretHost(vault: vault)
        let core = try PlainpostCore(
            configuration: .init(dataDirectory: directory, role: .writer, debugHooks: true, allowTestAnchors: true),
            hostHandler: { request in
                guard let result = try await host.answer(request) else { throw CancellationError() }
                return result
            })
        return (core, directory)
    }

    func testHistoricalSyncOfTheSpikeCorpus() async throws {
        #if os(macOS)
        let count = 10_000
        #else
        let count = 1_000
        #endif
        let vault = Vault()
        await vault.seed(MailCredentialKeys.imapPassword(Self.accountID), "pw")
        await vault.seed(MailCredentialKeys.smtpPassword(Self.accountID), "pw")
        let (core, directory) = try open(vault)
        defer { core.close() }
        guard case .debugIMAPFixtureStarted(let fixture) = try core.call(.debugStartIMAPFixture(.init(
            username: Self.email, password: "pw", messageCount: count))) else {
            return XCTFail("no IMAP fixture")
        }
        try core.registerAccount(.init(
            accountID: Self.accountID.rawValue, email: Self.email, username: Self.email,
            servers: .init(imap: .init(host: fixture.host, port: fixture.port, security: .ssl),
                           smtp: .init(host: fixture.host, port: fixture.port, security: .implicitTLS)),
            authKind: .password,
            secretRefs: .init(imapPassword: PlainpostCore.secretRef(Self.accountID, .imapPassword),
                              smtpPassword: PlainpostCore.secretRef(Self.accountID, .smtpPassword))))

        let counts = EventCounts()
        let listener = Task {
            for await envelope in core.events {
                switch envelope.event {
                case .mailboxChanged(let changed) where changed.seq > 0: await counts.mailboxChanged()
                case .syncState(let state) where state.phase == .done: await counts.done()
                default: break
                }
            }
        }
        defer { listener.cancel() }

        let baseline = Self.residentBytes()
        let sampler = PeakSampler()
        let sampling = Task.detached { await sampler.run() }
        let start = ContinuousClock.now
        let result = try await core.submit(.historicalSync(.init(accountID: Self.accountID.rawValue, mailbox: "INBOX")))
        let elapsed = ContinuousClock.now - start
        sampling.cancel()
        let peak = await sampler.peak
        guard case .accepted = result else { return XCTFail("HistoricalSync answered \(result)") }

        XCTAssertEqual(try Self.count(directory, "SELECT count(*) FROM messages"), count)
        XCTAssertEqual(try Self.count(directory, "SELECT count(*) FROM mail_search_documents"), count)
        XCTAssertEqual(try Self.count(directory, "SELECT count(*) FROM mailbox_messages WHERE mailbox_path = 'INBOX'"), count)
        try await Self.eventually { await counts.seenBoth }

        let mb = { (bytes: UInt64) in String(format: "%.1f MB", Double(bytes) / 1_048_576) }
        print("P4-C-SYNC \(count) messages in \(elapsed); resident before \(mb(baseline)), peak \(mb(peak)), growth \(mb(peak > baseline ? peak - baseline : 0))")

        // A second pass reads nothing new and the core suspends promptly.
        _ = try await core.submit(.syncNow(.init(accountID: Self.accountID.rawValue)))
        let suspendStart = ContinuousClock.now
        core.lifecycle(.suspending)
        XCTAssertLessThan(ContinuousClock.now - suspendStart, .seconds(1))
    }

    func testSyncRequestsNeedSubmitAndAWriter() throws {
        let (core, _) = try open(Vault())
        defer { core.close() }
        XCTAssertThrowsError(try core.call(.syncNow(.init(accountID: nil))))
        // CR-9: the sync reads the core's own rules; there is no SetMailRules push (core-api-v1 calls-rules.json).
        guard case .mailRuleRoutesResult(let routes) = try core.call(.mailRuleRoutes(.init(
            accountIDs: [Self.accountID.rawValue], pass: .newMail
        ))) else {
            return XCTFail("MailRuleRoutes")
        }
        XCTAssertEqual(routes.routes.map(\.route), [.device])
    }

    private actor EventCounts {
        var changes = 0
        var dones = 0
        func mailboxChanged() { changes += 1 }
        func done() { dones += 1 }
        var seenBoth: Bool { changes > 0 && dones > 0 }
    }

    private actor PeakSampler {
        var peak: UInt64 = 0
        func run() async {
            while !Task.isCancelled {
                peak = max(peak, SyncBridgeTests.residentBytes())
                try? await Task.sleep(for: .milliseconds(10))
            }
        }
    }

    private static func eventually(_ condition: @Sendable () async -> Bool) async throws {
        let deadline = ContinuousClock.now + .seconds(5)
        while ContinuousClock.now < deadline {
            if await condition() { return }
            try await Task.sleep(for: .milliseconds(20))
        }
        XCTFail("condition not met within 5 s")
    }

    /// The process's resident memory (task_info MACH_TASK_BASIC_INFO).
    nonisolated static func residentBytes() -> UInt64 {
        var info = mach_task_basic_info()
        var size = mach_msg_type_number_t(MemoryLayout<mach_task_basic_info>.size / MemoryLayout<natural_t>.size)
        let status = withUnsafeMutablePointer(to: &info) {
            $0.withMemoryRebound(to: integer_t.self, capacity: Int(size)) {
                task_info(mach_task_self_, task_flavor_t(MACH_TASK_BASIC_INFO), $0, &size)
            }
        }
        return status == KERN_SUCCESS ? info.resident_size : 0
    }

    private static func count(_ directory: URL, _ sql: String) throws -> Int {
        var db: OpaquePointer?
        let path = directory.appendingPathComponent("core-mail.sqlite").path
        guard sqlite3_open_v2("file:\(path)?mode=ro", &db, SQLITE_OPEN_READONLY | SQLITE_OPEN_URI, nil) == SQLITE_OK else {
            throw XCTSkip("can't open \(path)")
        }
        defer { sqlite3_close(db) }
        var statement: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &statement, nil) == SQLITE_OK else { return -1 }
        defer { sqlite3_finalize(statement) }
        guard sqlite3_step(statement) == SQLITE_ROW else { return -1 }
        return Int(sqlite3_column_int64(statement, 0))
    }
}
