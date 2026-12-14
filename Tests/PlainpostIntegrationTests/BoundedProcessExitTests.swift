import Foundation
import PlainpostTestSupport
import XCTest

/// `Process.waitForExit(within:)`, the tests' bounded replacement for `waitUntilExit()` (issue #115).
final class BoundedProcessExitTests: XCTestCase {
    func testReturnsOnceTheChildExitsWithItsStatusReadable() async throws {
        let process = try Self.start("exit 7")
        try process.waitForExit(within: 10)
        XCTAssertFalse(process.isRunning)
        XCTAssertEqual(process.terminationStatus, 7)
    }

    func testKillsAndNamesAChildStillRunningAtTheDeadline() async throws {
        let process = try Self.start("trap '' TERM; exec /bin/sleep 30")
        let started = Date()
        XCTAssertThrowsError(try process.waitForExit(within: 0.2)) { error in
            guard let timeout = error as? ProcessExitTimeout else {
                return XCTFail("expected ProcessExitTimeout, got \(error)")
            }
            XCTAssertEqual(timeout.processIdentifier, process.processIdentifier)
            XCTAssertTrue(timeout.description.contains("sh (pid \(process.processIdentifier))"), timeout.description)
        }
        XCTAssertLessThan(Date().timeIntervalSince(started), 6)
        XCTAssertFalse(process.isRunning, "the child is killed and reaped")
        XCTAssertEqual(process.terminationReason, .uncaughtSignal)
    }

    func testExitedWithinReportsARunningChildWithoutTouchingIt() throws {
        let process = try Self.start("exec /bin/sleep 30")
        defer { try? process.waitForExit(within: 0) }
        XCTAssertFalse(process.exited(within: 0.05))
        XCTAssertTrue(process.isRunning)
    }

    /// No test or test helper waits with `waitUntilExit()` (docs/testing.md, "Hangs").
    func testNoTestSourceCallsWaitUntilExit() throws {
        let root = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent()
            .deletingLastPathComponent()
        var offenders: [String] = []
        for directory in ["Tests", "Sources/PlainpostTestSupport"] {
            let enumerator = FileManager.default.enumerator(at: root.appendingPathComponent(directory), includingPropertiesForKeys: nil)
            while let url = enumerator?.nextObject() as? URL {
                guard url.pathExtension == "swift" else { continue }
                let lines = try String(contentsOf: url, encoding: .utf8).split(separator: "\n", omittingEmptySubsequences: false)
                for (index, line) in lines.enumerated() {
                    let code = line.components(separatedBy: "//").first ?? ""
                    if code.contains(Self.forbiddenWait) {
                        offenders.append("\(url.path.dropFirst(root.path.count + 1)):\(index + 1)")
                    }
                }
            }
        }
        XCTAssertEqual(offenders, [], "use waitForExit(within:) (BoundedProcessExit.swift)")
    }

    /// Spelled in two parts so this file doesn't match itself.
    private static let forbiddenWait = "." + "waitUntilExit()"

    private static func start(_ script: String) throws -> Process {
        let process = Process()
        process.executableURL = URL(fileURLWithPath: "/bin/sh")
        process.arguments = ["-c", script]
        try process.run()
        return process
    }
}
