import Foundation

/// The Go mail core's crash and fault files in its data directory (`Core/` beside the app database; Spec A9, FFI-3),
/// defined once for the bridge that writes and rotates them and for the diagnostics row both apps show.
///
/// Each opener of a directory has its own files, so it never collects, truncates or rotates another's: the writer
/// (the Mac service, the iPhone app) `core-crash.txt` and `core-faults.log`, the Mac app's reader
/// `core-crash-reader.txt` and `core-faults-reader.log`, and a third party with a tag (the Mac's `plainpost` CLI,
/// `Config.crashFileTag`) `core-crash-<tag>.txt` and `core-faults-<tag>.log`. A fatal Go error writes the traceback
/// to the crash file; the next open moves it to `<stem>-previous.txt`, and keeps the older ones as
/// `<stem>-previous-2.txt` … `-5.txt`.
public enum CoreDiagnosticFiles {
    /// How many crash reports an opener keeps (the newest, and four before it).
    public static let previousCrashesKept = 5

    /// One opener of a core directory.
    public struct Opener: Hashable, Sendable {
        public let isReader: Bool
        /// A third party's name (`Config.crashFileTag`): 1–16 lowercase letters and digits, starting with a letter;
        /// never `reader` or `previous`, which would name another opener's file.
        public let tag: String?

        public init(isReader: Bool, tag: String? = nil) {
            precondition(tag.map(CoreDiagnosticFiles.isValidTag) ?? true, "an invalid crash file tag: \(tag ?? "")")
            self.isReader = isReader
            self.tag = tag
        }

        var stem: String {
            if let tag { return "core-crash-\(tag)" }
            return isReader ? "core-crash-reader" : "core-crash"
        }

        /// The file the core points its crash output at (Go's `CrashFileName`).
        public var crashFileName: String { "\(stem).txt" }

        /// The bridge's fault log (one JSON object per line), rotated to `.1` past its limit.
        public var faultLogName: String {
            if let tag { return "core-faults-\(tag).log" }
            return isReader ? "core-faults-reader.log" : "core-faults.log"
        }

        /// The kept crash reports, newest first: `<stem>-previous.txt`, then `<stem>-previous-2.txt` ….
        public func previousCrashName(_ index: Int) -> String {
            index == 0 ? "\(stem)-previous.txt" : "\(stem)-previous-\(index + 1).txt"
        }
    }

    public static func isValidTag(_ tag: String) -> Bool {
        guard (1...16).contains(tag.count), tag != "reader", tag != "previous", let first = tag.unicodeScalars.first,
              ("a"..."z").contains(first) else { return false }
        return tag.unicodeScalars.allSatisfy { ("a"..."z").contains($0) || ("0"..."9").contains($0) }
    }

    /// The traceback a fatal Go error left in `opener`'s crash file at its last run, moved aside (rotating the
    /// older reports) so it's reported once; nil when the last run didn't crash.
    public static func collectCrash(in directory: URL, opener: Opener, fileManager: FileManager = .default) -> String? {
        let url = directory.appendingPathComponent(opener.crashFileName)
        guard let text = try? String(contentsOf: url, encoding: .utf8),
              !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else { return nil }
        let names = (0..<previousCrashesKept).map(opener.previousCrashName)
        try? fileManager.removeItem(at: directory.appendingPathComponent(names[names.count - 1]))
        for index in stride(from: names.count - 2, through: 0, by: -1) {
            try? fileManager.moveItem(
                at: directory.appendingPathComponent(names[index]), to: directory.appendingPathComponent(names[index + 1]))
        }
        try? fileManager.moveItem(at: url, to: directory.appendingPathComponent(names[0]))
        return text
    }

    /// What a directory holds for a diagnostics export.
    public struct Report: Equatable, Sendable {
        public struct Crash: Equatable, Sendable {
            public let url: URL
            /// When the core crashed (the report's modification time: the crash wrote it last).
            public let date: Date

            public init(url: URL, date: Date) {
                self.url = url
                self.date = date
            }
        }

        /// Every opener's kept crash reports, newest first.
        public var crashes: [Crash] = []
        /// Every opener's fault logs, rotated ones included.
        public var faultLogs: [URL] = []
        /// The faults those logs hold (one line each).
        public var faultCount = 0

        public init(crashes: [Crash] = [], faultLogs: [URL] = [], faultCount: Int = 0) {
            self.crashes = crashes
            self.faultLogs = faultLogs
            self.faultCount = faultCount
        }

        public var latestCrash: Date? { crashes.first?.date }
        public var isEmpty: Bool { crashes.isEmpty && faultLogs.isEmpty }
        public var files: [URL] { crashes.map(\.url) + faultLogs }
    }

    /// The kept crash reports and fault logs in `directory` (an empty report when it doesn't exist).
    public static func report(in directory: URL, fileManager: FileManager = .default) -> Report {
        let keys: [URLResourceKey] = [.contentModificationDateKey, .isRegularFileKey]
        guard let entries = try? fileManager.contentsOfDirectory(at: directory, includingPropertiesForKeys: keys) else {
            return Report()
        }
        var report = Report()
        for url in entries {
            let name = url.lastPathComponent
            guard (try? url.resourceValues(forKeys: [.isRegularFileKey]))?.isRegularFile == true else { continue }
            if name.hasPrefix("core-crash"), name.hasSuffix(".txt"), name.contains("-previous") {
                let date = (try? url.resourceValues(forKeys: [.contentModificationDateKey]))?.contentModificationDate ?? .distantPast
                report.crashes.append(.init(url: url, date: date))
            } else if name.hasPrefix("core-faults"), name.hasSuffix(".log") || name.hasSuffix(".log.1") {
                report.faultLogs.append(url)
                if let data = try? Data(contentsOf: url) {
                    report.faultCount += data.reduce(into: 0) { count, byte in if byte == 0x0A { count += 1 } }
                }
            }
        }
        report.crashes.sort { ($0.date, $0.url.lastPathComponent) > ($1.date, $1.url.lastPathComponent) }
        report.faultLogs.sort { $0.lastPathComponent < $1.lastPathComponent }
        return report
    }

    /// A zip of the report's files in `temporaryDirectory`, for the user to share (an explicit tap only). It
    /// replaces an earlier export of the same name.
    public static func archive(
        _ report: Report, in temporaryDirectory: URL = FileManager.default.temporaryDirectory, now: Date = Date(),
        fileManager: FileManager = .default
    ) throws -> URL {
        let formatter = DateFormatter()
        formatter.locale = Locale(identifier: "en_US_POSIX")
        formatter.dateFormat = "yyyy-MM-dd-HHmmss"
        let name = "Plainpost Mail Engine Diagnostics \(formatter.string(from: now))"
        let workspace = temporaryDirectory.appendingPathComponent("PlainpostCoreDiagnostics", isDirectory: true)
        let staging = workspace.appendingPathComponent(name, isDirectory: true)
        try? fileManager.removeItem(at: workspace)
        try fileManager.createDirectory(at: staging, withIntermediateDirectories: true)
        for file in report.files {
            try fileManager.copyItem(at: file, to: staging.appendingPathComponent(file.lastPathComponent))
        }
        let destination = workspace.appendingPathComponent("\(name).zip")
        var coordinationError: NSError?
        var copyError: (any Error)?
        // A directory read `.forUploading` is handed over as a zip of it.
        NSFileCoordinator().coordinate(readingItemAt: staging, options: .forUploading, error: &coordinationError) { zipped in
            do { try fileManager.copyItem(at: zipped, to: destination) } catch { copyError = error }
        }
        if let error = coordinationError ?? copyError { throw error }
        try? fileManager.removeItem(at: staging)
        return destination
    }
}
