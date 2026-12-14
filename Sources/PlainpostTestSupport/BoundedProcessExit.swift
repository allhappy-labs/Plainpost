#if os(macOS)
import Darwin
import Foundation

/// Bounded waits for a test's child process, in place of `Process.waitUntilExit()` (issue #115).
///
/// `waitUntilExit()` waits by running the calling thread's run loop. Called from an async test (a Swift concurrency
/// thread) it parked twice in `__CFRunLoopServiceMachPort` for good, at 0% CPU, after the child had exited and been
/// reaped: `PlainpostIntegrationTests` sat until the run's outer limit. These waits poll `isRunning` instead, which
/// Foundation clears once it has reaped the child (so `terminationStatus` is then valid), and give up at a deadline.
extension Process {
    /// The default bound for `waitForExit(within:)`: long enough for any child a test starts, short enough that a
    /// stuck one fails its test instead of the run.
    public static let testExitWaitLimit: TimeInterval = 120

    /// Waits up to `timeout` seconds for the process to exit, without the calling thread's run loop; true when it has.
    public func exited(within timeout: TimeInterval) -> Bool {
        let deadline = Date().addingTimeInterval(timeout)
        var pause: TimeInterval = 0.002
        while isRunning {
            if Date() >= deadline { return false }
            Thread.sleep(forTimeInterval: pause)
            pause = min(pause * 2, 0.05)
        }
        return true
    }

    /// `waitUntilExit()` with a bound and without the run loop. A process still running at the deadline is killed
    /// (SIGKILL, then up to 5 s to be reaped) and the wait throws `ProcessExitTimeout`, which names it; the same line
    /// goes to stderr, so a `try?` caller still leaves evidence.
    public func waitForExit(within timeout: TimeInterval = Process.testExitWaitLimit) throws {
        if exited(within: timeout) { return }
        let failure = ProcessExitTimeout(
            executable: executableURL?.lastPathComponent ?? "?", processIdentifier: processIdentifier, limit: timeout)
        FileHandle.standardError.write(Data("\(failure)\n".utf8))
        Darwin.kill(processIdentifier, SIGKILL)
        _ = exited(within: 5)
        throw failure
    }
}

/// A child process that was still running when a test's bounded wait ran out (`Process.waitForExit(within:)`).
public struct ProcessExitTimeout: Error, CustomStringConvertible, Equatable {
    public let executable: String
    public let processIdentifier: Int32
    public let limit: TimeInterval

    public var description: String {
        "\(executable) (pid \(processIdentifier)) was still running after \(limit) s; sent SIGKILL"
    }
}
#endif
