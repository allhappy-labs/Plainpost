import Foundation
import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostUI
import XCTest

/// Reset Mail Storage's offer, confirmation and flow (R4-F4), one model for both apps: the iPhone runs the reset in
/// process, the Mac through its service; both show it on the same blocking screen.
@MainActor
final class MailStorageResetPromptTests: XCTestCase {
    func testItIsOfferedWhereTryAgainCantHelp() {
        XCTAssertTrue(MailCantStartNotice.coreDidNotOpen(fault: "pp_core_open -4").offersStorageReset)
        XCTAssertTrue(MailCantStartNotice.coreDidNotOpen(fault: "x", isServiceSide: true).offersStorageReset)
        XCTAssertTrue(MailCantStartNotice.storageUpdateBlocked(.coreAlreadyLive(table: "core_changes")).offersStorageReset)
        XCTAssertTrue(MailCantStartNotice.storageUpdateBlocked(
            .importFailed(table: "drafts", reason: "copied 1 of 2 rows")).offersStorageReset)
        // Passes on Try Again: a busy database, another process's write.
        XCTAssertFalse(MailCantStartNotice.storageUpdateBlocked(
            .importFailed(table: "drafts", reason: "SQLITE_BUSY")).offersStorageReset)
        XCTAssertFalse(MailCantStartNotice.storageUpdateBlocked(.changedDuringImport(table: "messages")).offersStorageReset)
        // The Mac app waiting on its service, or a missing file: not the storage's fault.
        XCTAssertFalse(MailCantStartNotice(fault: "Plainpost Service hasn't created the mail storage file").offersStorageReset)
        XCTAssertFalse(MailCantStartNotice.from(CoreStoreAttachError.coreStoreMissing(databasePath: "/x"))?.offersStorageReset ?? true)
    }

    /// The Mac service's core fault, read from its startup report, offers it too.
    func testTheMacServicesCoreFaultOffersIt() throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("reset-prompt-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let path = directory.appendingPathComponent("app.sqlite").path
        let service = try SQLiteMailStore(path: path)
        try service.migrate(splitsStore: true)
        try service.recordWriterCoreStart(fault: "The mail storage can't be used")
        let app = try SQLiteMailStore(path: path)
        try app.migrate(splitsStore: false)
        XCTAssertThrowsError(try MailStoreStartupGate.check(app, writerIsThisProcess: false)) { error in
            let notice = error as? MailCantStartNotice
            XCTAssertEqual(notice?.isServiceSide, true)
            XCTAssertEqual(notice?.offersStorageReset, true)
        }
    }

    func testTheConfirmationSaysWhatIsKeptWhereAndWhatIsNot() {
        let message = MailStorageResetPrompt.confirmationMessage(heldLocation: "in ~/Library/Application Support/Plainpost/Core on this Mac")
        for words in ["downloaded again", "Drafts".lowercased(), "unsent", "labels", "never deleted",
                      "~/Library/Application Support/Plainpost/Core", "Not kept", "Smart Inbox"] {
            XCTAssertTrue(message.lowercased().contains(words.lowercased()), words)
        }
        #if os(macOS)
        let location = MailStorageResetAction.heldLocation(besideDatabase: URL(fileURLWithPath: "/tmp/p/Plainpost.sqlite"))
        XCTAssertTrue(location.contains("/tmp/p/Core"), location)
        XCTAssertTrue(location.contains("core-mail.sqlite.held-"), location)
        #else
        XCTAssertTrue(MailStorageResetAction.heldLocation(besideDatabase: URL(fileURLWithPath: "/x/p.sqlite")).contains("iPhone"))
        #endif
    }

    func testConfirmingRunsTheResetThenTriesAgain() async {
        let runs = Counter()
        var retries = 0
        let prompt = MailStorageResetPrompt(
            action: MailStorageResetAction(heldLocation: "here") { _ in await runs.increment() },
            afterReset: { retries += 1 })
        XCTAssertTrue(prompt.isAvailable)
        prompt.requestReset()
        XCTAssertTrue(prompt.isConfirming)
        await prompt.confirm()?.value
        let count = await runs.value
        XCTAssertEqual(count, 1)
        XCTAssertEqual(retries, 1)
        XCTAssertFalse(prompt.isConfirming)
        XCTAssertFalse(prompt.isResetting)
        XCTAssertNil(prompt.statusLine)
    }

    func testCancellingRunsNothing() {
        let prompt = MailStorageResetPrompt(
            action: MailStorageResetAction(heldLocation: "here") { _ in XCTFail("ran") }, afterReset: { XCTFail("retried") })
        prompt.requestReset()
        prompt.isConfirming = false
        XCTAssertFalse(prompt.isResetting)
    }

    func testAFailedResetStaysOnTheScreenWithItsReason() async {
        struct Busy: LocalizedError { var errorDescription: String? { "Another copy of Plainpost holds it." } }
        var retries = 0
        let prompt = MailStorageResetPrompt(
            action: MailStorageResetAction(heldLocation: "here") { _ in throw Busy() }, afterReset: { retries += 1 })
        prompt.requestReset()
        await prompt.confirm()?.value
        XCTAssertEqual(retries, 0)
        XCTAssertFalse(prompt.isResetting)
        XCTAssertEqual(prompt.failure, MailStorageResetPrompt.failureLine(Busy()))
        XCTAssertTrue(prompt.statusLine?.contains("Another copy of Plainpost holds it.") ?? false)
    }

    /// Phase 7 decision 6 (P7-u2): a reset that finds calendar writes still under way changes nothing and says so;
    /// Reset Anyway runs the same reset with `force`, then tries again.
    func testCalendarBusyOffersResetAnywayWhichForces() async {
        let forces = ForceLog()
        var retries = 0
        let prompt = MailStorageResetPrompt(
            action: MailStorageResetAction(heldLocation: "here") { force in
                await forces.append(force)
                if !force { throw MailStorageCalendarBusy(steps: 2) }
            },
            afterReset: { retries += 1 })
        XCTAssertNil(prompt.resetAnyway(), "nothing to force before a reset found calendar writes")
        await prompt.confirm()?.value
        XCTAssertTrue(prompt.offersResetAnyway)
        XCTAssertEqual(prompt.failure, MailStorageResetPrompt.calendarBusyLine)
        XCTAssertEqual(retries, 0)
        await prompt.resetAnyway()?.value
        let log = await forces.values
        XCTAssertEqual(log, [false, true])
        XCTAssertFalse(prompt.offersResetAnyway)
        XCTAssertNil(prompt.failure)
        XCTAssertEqual(retries, 1)
    }

    /// Another failure never offers Reset Anyway.
    func testOtherFailuresOfferNoResetAnyway() async {
        struct Broken: Error {}
        let prompt = MailStorageResetPrompt(action: MailStorageResetAction(heldLocation: "here") { _ in throw Broken() }, afterReset: {})
        await prompt.confirm()?.value
        XCTAssertFalse(prompt.offersResetAnyway)
        XCTAssertNil(prompt.resetAnyway())
    }

    func testWithoutAnActionNothingIsOffered() {
        let prompt = MailStorageResetPrompt(action: nil, afterReset: {})
        XCTAssertFalse(prompt.isAvailable)
        prompt.requestReset()
        XCTAssertFalse(prompt.isConfirming)
        XCTAssertNil(prompt.confirm())
    }
}

private actor ForceLog {
    private(set) var values: [Bool] = []
    func append(_ force: Bool) { values.append(force) }
}

private actor Counter {
    private(set) var value = 0
    func increment() { value += 1 }
}
