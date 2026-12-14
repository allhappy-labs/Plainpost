import Foundation
import GRDB
import XCTest
@testable import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostOperationRuntime
import PlainpostOperations
import PlainpostSecrets
import PlainpostServiceIPC
@testable import PlainpostService
import PlainpostNodeSeeding

/// A Sync Node account never takes a Direct path in the service. (The Swift IDLE supervisor,
/// scheduled sync and mailbox jobs these tests also gated are gone, P4-g: the core gates its own.)
final class DirectSyncGatingTests: XCTestCase {
    func testServiceDirectPathsRefuseNodeModeAccounts() async throws {
        let harness = try await DirectSyncGatingHarness(accounts: ["acc-node"])
        defer { harness.cleanup() }
        try harness.markNodeBacked("acc-node", mode: .node)
        let draft = try harness.createDraft(account: "acc-node")
        await harness.operations.reopenRuntimeConstruction()

        // Task 16: a Node-backed account's draft save and send go to the
        // mail-intent router; without one they cannot be routed and never
        // fall back to the direct path.
        await XCTAssertThrowsErrorAsync(try await harness.operations.syncDraftToServer(
            draftID: draft.id.rawValue, mailbox: "Drafts")) {
            XCTAssertEqual($0 as? PlainpostServiceClientError, .nodeSession(.unavailable))
        }
        await XCTAssertThrowsErrorAsync(try await harness.operations.perform(.deliverDirectDraft(
            PlainpostDirectDraftDeliveryPayload(draftID: draft.id.rawValue, expectedHash: draft.contentHash, actorID: "local-user")))) {
            XCTAssertEqual($0 as? PlainpostServiceClientError, .nodeSession(.unavailable))
        }

        // A realtime signal for a Node-mode account syncs nothing here.
        try await harness.operations.handleRealtimeMailSignal(accountID: AccountID("acc-node"))
        await harness.operations.beginVaultLockdown()
    }
}

private final class DirectSyncGatingHarness: @unchecked Sendable {
    let directory: URL
    let store: SQLiteMailStore
    let operations: PlainpostServiceOperations

    init(accounts: [String]) async throws {
        directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("plainpost-direct-sync-gating-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        store = try SQLiteMailStore(path: directory.appendingPathComponent("plainpost.sqlite").path)
        try store.migrate()
        try store.cacheAccounts(accounts.map { id in
            Account(
                id: AccountID(id), displayName: id, email: EmailAddress("\(id)@example.test"),
                username: "\(id)@example.test", imapHost: "imap.\(id).example.test", smtpHost: "smtp.\(id).example.test")
        })
        let assembly = SQLiteCredentialVaultAssembly(store: store, provider: GatingVaultKeyProvider())
        try await assembly.unlockForeground(prompt: "Test-only in-memory vault unlock")
        operations = PlainpostServiceOperations(
            applicationSupportURL: directory,
            store: store,
            assembly: assembly,
            backgroundJobWakeScheduler: NoopBackgroundJobWakeScheduler(),
            mailMonitorFactory: { _ in GatingNoopMailMonitor() }, nodeMailWriter: store
        )
    }

    func cleanup() {
        try? FileManager.default.removeItem(at: directory)
    }

    func markNodeBacked(_ accountID: String, mode: NodeBackedMode) throws {
        let current = try store.mailSource(accountID: AccountID(accountID))
        var next = current.kind == .nodeBacked ? current : try store.replaceMailSource(
            current.nodeBacked(
                nodeID: "30000000-0000-4000-8000-000000000801",
                logicalMailboxID: String(repeating: "A", count: 43),
                providerIdentity: "\(accountID)@example.test"),
            expectedGeneration: current.generation)
        if next.mode != mode {
            next = try store.replaceMailSource(next.withMode(mode), expectedGeneration: next.generation)
        }
    }

    func createDraft(account: String) throws -> Draft {
        try store.createDraft(
            Draft(
                id: DraftID("drf_gating_\(account)"), accountID: AccountID(account),
                from: EmailAddress("\(account)@example.test"), to: [EmailAddress("to@example.test")],
                cc: [], bcc: [], subject: "Gating", bodyPlain: "Body", createdBy: "local-user",
                aiGenerated: false, sourceThreadID: nil),
            actor: Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser))
    }
}

private actor GatingVaultKeyProvider: VaultKeyProvider {
    private let key = Data(repeating: 0x53, count: 32)
    func createIfMissing() async throws {}
    func load(interactive: Bool, prompt: String?) async throws -> Data? { key }
    func countMatchingItems() async throws -> Int { 1 }
}

private actor GatingNoopMailMonitor: ServiceMailMonitoring {
    func start() {}
    func stop() {}
}

private actor NoopBackgroundJobWakeScheduler: BackgroundJobWakeScheduling {
    func replaceWake(at date: Date?, action: @escaping @Sendable () async -> Void) {}
}

private func XCTAssertThrowsErrorAsync<T>(
    _ expression: @autoclosure () async throws -> T,
    file: StaticString = #filePath,
    line: UInt = #line,
    _ handler: (any Error) -> Void = { _ in }
) async {
    do {
        _ = try await expression()
        XCTFail("Expected an error", file: file, line: line)
    } catch {
        handler(error)
    }
}
