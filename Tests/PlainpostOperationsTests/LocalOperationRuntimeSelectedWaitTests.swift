import Foundation
import XCTest
@testable import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostOperations
@testable import PlainpostOperationRuntime
import PlainpostSecrets
import PlainpostTestSupport

final class LocalOperationRuntimeSelectedWaitTests: XCTestCase {
    func testCancellingForegroundObserverDoesNotCancelAdmittedDurableDelivery() async throws {
        let fixture = try AdmissionFixture()
        defer { fixture.remove() }
        let runtime = fixture.runtime()
        // Remove unrelated queued work from this observer-only scenario.
        for job in fixture.jobs.dropFirst() { try fixture.store.requestJobCancellation(id: job.id) }
        let worker = Task { try await runtime.processNextJob() }
        await fixture.provider.waitUntilHeld()
        let admitted = try fixture.store.job(id: fixture.jobs[0].id)
        let observer = Task { try await runtime.runUntilTerminal(jobID: admitted.id) }
        observer.cancel()
        do {
            _ = try await observer.value
            XCTFail("The foreground observer must stop waiting.")
        } catch { XCTAssertTrue(error is CancellationError) }
        let stillRunning = try fixture.store.job(id: admitted.id)
        XCTAssertEqual(stillRunning.state, .running)
        XCTAssertEqual(stillRunning.leaseToken, admitted.leaseToken)
        XCTAssertEqual(stillRunning.attempt, 1)
        XCTAssertFalse(stillRunning.cancellationRequested)
        await fixture.provider.release()
        let completed = try await worker.value
        XCTAssertEqual(completed?.state, .completed)
        XCTAssertEqual(completed?.attempt, 1)
        let calls = await fixture.provider.calls
        XCTAssertEqual(calls, [admitted.id])
    }
}
