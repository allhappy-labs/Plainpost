import Darwin
import Foundation

/// A test process's own folder in the temp directory, `<temp>/ppt/<pid>-<id>/`, for everything a test process leaves
/// on disk: the test stores (`SQLiteTestFiles`, PlainpostTestSupport), the test stores' core-schema template
/// (`TestCoreStoreTemplate`, PlainpostDB) and the per-process writer core (`PlainpostCoreRuntime.startForTesting()`).
///
/// It is made on first use and removed when the process exits. A test process that died before exiting (crashed,
/// killed, or an iOS test host torn down without `exit`) never ran that cleanup: its folder goes with the next test
/// process's first use, once its pid is gone. A folder whose process still runs (another test run's, in any
/// worktree) stays.
///
/// The temp directory is `FileManager.default.temporaryDirectory`: Foundation on macOS ignores `TMPDIR`, so a
/// `Scripts/swift-test-isolated.sh` run's Swift files land here too, and on iOS it is the test host's container.
/// Nothing in an app's own run uses it: only tests and test hooks call this.
public enum TestProcessFolder {
    /// The directory every test process's folder sits in. Short: a runtime puts its Local API socket beside a test
    /// store (`<folder>/<n>/LocalAPI-v1.sock`), and a socket path has at most 103 bytes.
    public static var parentDirectory: URL {
        FileManager.default.temporaryDirectory.appendingPathComponent("ppt", isDirectory: true)
    }

    /// This process's folder, made on first use and removed when the process exits.
    public static var directory: URL { state.directory }

    private struct State: Sendable {
        let directory: URL
    }

    private static let state: State = {
        let parent = parentDirectory
        removeFoldersOfExitedProcesses(in: parent)
        let directory = parent.appendingPathComponent(
            "\(getpid())-\(UUID().uuidString.prefix(4).lowercased())", isDirectory: true
        )
        try? FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        atexit {
            try? FileManager.default.removeItem(at: TestProcessFolder.directory)
        }
        return State(directory: directory)
    }()

    /// Removes the folders (`<pid>-…`) of test processes that are gone.
    static func removeFoldersOfExitedProcesses(in parent: URL) {
        guard let names = try? FileManager.default.contentsOfDirectory(atPath: parent.path) else { return }
        for name in names {
            guard let pid = processID(ofFolderNamed: name) else { continue }
            if kill(pid, 0) == -1, errno == ESRCH {
                try? FileManager.default.removeItem(at: parent.appendingPathComponent(name, isDirectory: true))
            }
        }
    }

    /// The pid a folder's name (`<pid>-<id>`) starts with, if it has one.
    static func processID(ofFolderNamed name: String) -> pid_t? {
        guard let pid = name.split(separator: "-", maxSplits: 1).first.flatMap({ pid_t($0) }), pid > 0 else {
            return nil
        }
        return pid
    }
}
