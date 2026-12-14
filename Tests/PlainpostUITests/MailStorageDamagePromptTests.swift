import Foundation
import PlainpostCore
@testable import PlainpostUI
import Synchronization
import XCTest

/// STO-5's damaged-storage prompt, one model for both apps (the iPhone resets in process, the Mac through its
/// service): a core's `store_corrupt` asks to Reset Mail Storage once per session; a reset clears the damage and
/// re-arms the prompt; a reset that fails asks again with its reason.
@MainActor
final class MailStorageDamagePromptTests: XCTestCase {
    private func action(_ runs: ResetRuns, failing: (any Error)? = nil) -> MailStorageResetAction {
        MailStorageResetAction(heldLocation: "in ~/Core on this Mac, as core-mail.sqlite.held-…") { force in
            runs.append(force)
            if let failing { throw failing }
        }
    }

    func testDamageAsksOnceAndNotNowLeavesItForTheSession() {
        let monitor = MailStorageDamageMonitor()
        let prompt = MailStorageDamagePrompt(action: action(ResetRuns()), monitor: monitor)
        XCTAssertFalse(prompt.isPresented)
        monitor.report()
        prompt.damageReported()
        XCTAssertTrue(prompt.isPresented)
        XCTAssertEqual(prompt.displayMessage, MailStorageDamagePrompt.message(heldLocation: "in ~/Core on this Mac, as core-mail.sqlite.held-…"))
        XCTAssertTrue(prompt.displayMessage.contains("drafts, unsent and queued mail and labels are kept"))
        prompt.notNow()
        XCTAssertFalse(prompt.isPresented)
        monitor.report()
        prompt.damageReported()
        XCTAssertFalse(prompt.isPresented, "once per session")
        // Another prompt (a rebuilt view, the other window) doesn't ask again either.
        XCTAssertFalse(MailStorageDamagePrompt(action: action(ResetRuns()), monitor: monitor).isPresented)
    }

    func testDamageBeforeThePromptCameUpAsksAtOnce() {
        let monitor = MailStorageDamageMonitor()
        monitor.report()
        XCTAssertTrue(MailStorageDamagePrompt(action: action(ResetRuns()), monitor: monitor).isPresented)
    }

    func testTheNotificationAsks() async throws {
        let monitor = MailStorageDamageMonitor()
        let prompt = MailStorageDamagePrompt(action: action(ResetRuns()), monitor: monitor)
        monitor.report()
        for _ in 0..<50 where !prompt.isPresented { try await Task.sleep(for: .milliseconds(10)) }
        XCTAssertTrue(prompt.isPresented)
    }

    func testWithoutAResetItNeverAsks() {
        let monitor = MailStorageDamageMonitor()
        monitor.report()
        let prompt = MailStorageDamagePrompt(action: nil, monitor: monitor)
        prompt.damageReported()
        XCTAssertFalse(prompt.isPresented)
        XCTAssertTrue(monitor.claimPrompt(), "a prompt that can't reset doesn't use up the question")
    }

    func testResetRunsTheAppsResetClearsTheDamageAndReArms() async {
        let monitor = MailStorageDamageMonitor()
        let runs = ResetRuns()
        var afterReset = 0
        let prompt = MailStorageDamagePrompt(action: action(runs), monitor: monitor) { afterReset += 1 }
        monitor.report()
        prompt.damageReported()
        let task = prompt.reset()
        XCTAssertFalse(prompt.isPresented)
        XCTAssertTrue(prompt.isResetting)
        await task?.value
        XCTAssertEqual(runs.values, [false], "ResetStore, then CarryOverHeld: the app's reset, not forced")
        XCTAssertFalse(prompt.isResetting)
        XCTAssertNil(prompt.failure)
        XCTAssertFalse(monitor.isDamaged)
        XCTAssertEqual(afterReset, 1)
        // Damage to the new file asks again.
        monitor.report()
        prompt.damageReported()
        XCTAssertTrue(prompt.isPresented)
    }

    func testAFailedResetAsksAgainWithItsReason() async {
        let monitor = MailStorageDamageMonitor()
        let prompt = MailStorageDamagePrompt(
            action: action(ResetRuns(), failing: CocoaError(.fileWriteOutOfSpace)), monitor: monitor)
        monitor.report()
        prompt.damageReported()
        await prompt.reset()?.value
        XCTAssertTrue(prompt.isPresented)
        XCTAssertEqual(prompt.failure, MailStorageResetPrompt.failureLine(CocoaError(.fileWriteOutOfSpace)))
        XCTAssertEqual(prompt.displayMessage, prompt.failure)
        XCTAssertTrue(monitor.isDamaged, "still damaged: nothing was replaced")
        XCTAssertFalse(prompt.offersResetAnyway)
    }

    func testCalendarWritesUnderWayOfferResetAnyway() async {
        let monitor = MailStorageDamageMonitor()
        let runs = ResetRuns()
        let prompt = MailStorageDamagePrompt(action: action(runs, failing: MailStorageCalendarBusy(steps: 2)), monitor: monitor)
        monitor.report()
        prompt.damageReported()
        await prompt.reset()?.value
        XCTAssertTrue(prompt.isPresented)
        XCTAssertTrue(prompt.offersResetAnyway)
        XCTAssertEqual(prompt.failure, MailStorageResetPrompt.calendarBusyLine)
        await prompt.reset(force: true)?.value
        XCTAssertEqual(runs.values, [false, true])
    }
}

private final class ResetRuns: Sendable {
    private let forces = Mutex<[Bool]>([])
    var values: [Bool] { forces.withLock { $0 } }
    func append(_ force: Bool) { forces.withLock { $0.append(force) } }
}
