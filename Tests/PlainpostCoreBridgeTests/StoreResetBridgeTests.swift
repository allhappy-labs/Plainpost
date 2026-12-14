import Foundation
@testable import PlainpostCoreBridge
import PlainpostCore
import PlainpostProtocolTypes
import XCTest

/// Reset Mail Storage and the waited checkpoint through the C archive (R4), on macOS and the iOS simulator:
/// `resetStore()` swaps the writer's store for a new file (a new epoch, `StoreReset`), a second writer on the same
/// directory fails open with `openStoreUnusable`, `Configuration.resetStore` starts a new file at open, and
/// `checkpoint(wait:)` answers once the sync has stopped while `lifecycle` returns at once.
final class StoreResetBridgeTests: XCTestCase {
    private var directories: [URL] = []

    override func tearDown() {
        for directory in directories { try? FileManager.default.removeItem(at: directory) }
        directories = []
    }

    private func directory() throws -> URL {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("store-reset-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        directories.append(directory)
        return directory
    }

    private func epoch(_ core: PlainpostCore) throws -> String {
        guard case .changesSinceResult(let result) = try core.call(.changesSince(.init(seq: 0, limit: 1))) else {
            throw PlainpostCore.CoreError.undecodable("ChangesSince")
        }
        return result.epoch
    }

    func testResetStoreStartsANewFileAndAnnouncesIt() async throws {
        let core = try PlainpostCore(configuration: .init(dataDirectory: try directory(), role: .writer))
        defer { core.close() }
        let before = try epoch(core)
        let resetSeen = Task {
            for await envelope in core.events { if case .storeReset = envelope.event { return true } }
            return false
        }
        let outcome = try await core.resetStore()
        XCTAssertNotEqual(outcome.epoch, before)
        // The old file is held until the host's storage is ready (R4-F4), then carried over.
        XCTAssertTrue(outcome.carryOverPending)
        XCTAssertEqual(try epoch(core), outcome.epoch)
        let carried = try await core.carryOverHeld()
        XCTAssertEqual(carried.carried, 1)
        XCTAssertFalse(carried.carryOverPending)
        let seen = await withTaskGroup(of: Bool.self) { group in
            group.addTask { await resetSeen.value }
            group.addTask { try? await Task.sleep(for: .seconds(5)); return false }
            let first = await group.next() ?? false
            group.cancelAll()
            resetSeen.cancel()
            return first
        }
        XCTAssertTrue(seen, "no StoreReset after ResetStore")
    }

    func testASecondWriterIsRefusedAndResetStoreAtOpenStartsOver() throws {
        let directory = try directory()
        let first = try PlainpostCore(configuration: .init(dataDirectory: directory, role: .writer))
        let before = try epoch(first)
        XCTAssertThrowsError(try PlainpostCore(configuration: .init(dataDirectory: directory, role: .writer))) { error in
            XCTAssertEqual(error as? PlainpostCore.CoreError, .openFailed(PlainpostCore.openStoreUnusable))
        }
        first.close()
        let reset = try PlainpostCore(configuration: .init(dataDirectory: directory, role: .writer, resetStore: true))
        defer { reset.close() }
        XCTAssertNotEqual(try epoch(reset), before)
    }

    func testLifecycleReturnsAtOnceAndCheckpointWaits() async throws {
        let core = try PlainpostCore(configuration: .init(dataDirectory: try directory(), role: .writer))
        defer { core.close() }
        let started = ContinuousClock.now
        core.lifecycle(.suspending)
        XCTAssertLessThan(ContinuousClock.now - started, .milliseconds(200))
        let stopped = try await core.checkpoint(wait: .seconds(1))
        XCTAssertTrue(stopped)
        core.lifecycle(.foreground)
    }
}
