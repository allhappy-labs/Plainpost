import Foundation
import PlainpostCore
@testable import PlainpostUI
import XCTest

/// Settings › Advanced › Mail Engine (FFI-3), the same presenter on the Mac and the iPhone: "the mail engine crashed
/// last time" until the user dismisses it, the last crash after that, and the export only when there's a report. A
/// crash from before the running build (an update or a reinstall over old data) is history, never new.
@MainActor
final class MailEngineDiagnosticsPresentationTests: XCTestCase {
    private let crash = Date(timeIntervalSince1970: 1_800_000_000)

    private func report(crashAt date: Date?, faults: Int = 0) -> CoreDiagnosticFiles.Report {
        let crashes = date.map { [CoreDiagnosticFiles.Report.Crash(url: URL(fileURLWithPath: "/core-crash-previous.txt"), date: $0)] } ?? []
        let logs = faults > 0 ? [URL(fileURLWithPath: "/core-faults.log")] : []
        return CoreDiagnosticFiles.Report(crashes: crashes, faultLogs: logs, faultCount: faults)
    }

    func testANewCrashIsCalledOutUntilDismissed() {
        let fresh = MailEngineDiagnosticsPresentation.make(report: report(crashAt: crash), acknowledgedCrash: nil, runningBuild: nil)
        XCTAssertEqual(fresh.status, .crashed(crash))
        XCTAssertTrue(fresh.canShare)
        let seen = MailEngineDiagnosticsPresentation.make(report: report(crashAt: crash), acknowledgedCrash: crash, runningBuild: nil)
        XCTAssertEqual(seen.status, .lastCrash(crash))
        let newer = MailEngineDiagnosticsPresentation.make(
            report: report(crashAt: crash.addingTimeInterval(60)), acknowledgedCrash: crash, runningBuild: nil)
        XCTAssertEqual(newer.status, .crashed(crash.addingTimeInterval(60)), "a later crash is new again")
    }

    func testAnEarlierBuildsCrashIsListedButNotNew() {
        // The owner's iPhone, 2026-11-23: a build installed over old data showed the previous build's Nov 17 crash
        // as "the mail engine crashed … Plainpost restarted it".
        let earlier = MailEngineDiagnosticsPresentation.make(
            report: report(crashAt: crash), acknowledgedCrash: nil, runningBuild: crash.addingTimeInterval(6 * 86_400))
        XCTAssertEqual(earlier.status, .lastCrash(crash))
        XCTAssertTrue(earlier.canShare, "its report can still be shared")
        let thisBuild = MailEngineDiagnosticsPresentation.make(
            report: report(crashAt: crash), acknowledgedCrash: nil, runningBuild: crash.addingTimeInterval(-60))
        XCTAssertEqual(thisBuild.status, .crashed(crash), "a crash since this build was made is new")
        let seen = MailEngineDiagnosticsPresentation.make(
            report: report(crashAt: crash), acknowledgedCrash: crash, runningBuild: crash.addingTimeInterval(-60))
        XCTAssertEqual(seen.status, .lastCrash(crash))
    }

    func testTheRunningBuildDateIsTheExecutablesUnlessItsInTheFuture() throws {
        let file = FileManager.default.temporaryDirectory.appendingPathComponent("build-date-\(UUID().uuidString)")
        try Data([0x01]).write(to: file)
        defer { try? FileManager.default.removeItem(at: file) }
        try FileManager.default.setAttributes([.modificationDate: crash], ofItemAtPath: file.path)
        XCTAssertEqual(
            MailEngineDiagnosticsPresentation.runningBuildDate(executable: file, now: crash.addingTimeInterval(1)), crash)
        XCTAssertNil(
            MailEngineDiagnosticsPresentation.runningBuildDate(executable: file, now: crash.addingTimeInterval(-1)),
            "a clock behind the file's date: every crash counts as this build's")
        XCTAssertNil(MailEngineDiagnosticsPresentation.runningBuildDate(
            executable: file.appendingPathExtension("missing"), now: crash))
        XCTAssertNil(MailEngineDiagnosticsPresentation.runningBuildDate(executable: nil, now: crash))
    }

    func testNoCrashesAndRecoveredErrors() {
        let quiet = MailEngineDiagnosticsPresentation.make(report: report(crashAt: nil), acknowledgedCrash: nil, runningBuild: nil)
        XCTAssertEqual(quiet.status, .noCrashes)
        XCTAssertFalse(quiet.canShare, "nothing to share")
        let faulted = MailEngineDiagnosticsPresentation.make(report: report(crashAt: nil, faults: 3), acknowledgedCrash: nil, runningBuild: nil)
        XCTAssertEqual(faulted.recoveredErrors, 3)
        XCTAssertTrue(faulted.canShare)
    }

    func testTheModelReadsTheDirectoryAndRemembersADismissal() async throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("mail-engine-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let file = directory.appendingPathComponent("core-crash-previous.txt")
        try "goroutine 1 [running]:\n".write(to: file, atomically: true, encoding: .utf8)
        try FileManager.default.setAttributes([.modificationDate: crash], ofItemAtPath: file.path)
        let suite = "MailEngineDiagnosticsPresentationTests-\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }

        let model = MailEngineDiagnosticsModel(directory: directory, defaults: defaults, runningBuild: crash.addingTimeInterval(-3600))
        await model.refresh()
        XCTAssertEqual(model.presentation.status, .crashed(crash))
        model.dismissCrash()
        XCTAssertEqual(model.presentation.status, .lastCrash(crash))
        let reopened = MailEngineDiagnosticsModel(directory: directory, defaults: defaults, runningBuild: crash.addingTimeInterval(-3600))
        await reopened.refresh()
        XCTAssertEqual(reopened.presentation.status, .lastCrash(crash), "the dismissal outlives the page")

        let freshSuite = "\(suite)-fresh"
        let freshDefaults = try XCTUnwrap(UserDefaults(suiteName: freshSuite))
        defer { freshDefaults.removePersistentDomain(forName: freshSuite) }
        let updated = MailEngineDiagnosticsModel(
            directory: directory, defaults: freshDefaults, runningBuild: crash.addingTimeInterval(60))
        await updated.refresh()
        XCTAssertEqual(updated.presentation.status, .lastCrash(crash), "a newer build over the same data, nothing dismissed")
    }
}
