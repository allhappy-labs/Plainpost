import Foundation

/// Shared by the readers of the `source: swift` families (search-query-v1, reminder-date-v1, smart-inbox-rules-v1,
/// message-identity-v1, classifier-v1, draft-render-v1):
/// each reader turns today's Swift result into the family's neutral JSON and compares it with the case's `expect`.
///
/// With `PLAINPOST_VECTOR_CAPTURE=<directory>` set, `check` doesn't compare: it appends `{"id", "expect"}` lines to
/// `<directory>/<family>__<file>.jsonl`, which is how these fixtures were captured from the Swift code, and then fails
/// the case ("capture mode"), so a capture run can never pass as a check. A captured `expect` is read by hand before
/// it's committed; a behaviour change edits `expect` with the code (Protocol/README.md). Scripts/test-contracts.sh
/// unsets the variable.
public enum SwiftCapturedVectors {
    public static func check(_ actual: ProtocolJSON, _ vector: ProtocolVectorCase, family: String, file: String) throws {
        if let directory = ProcessInfo.processInfo.environment["PLAINPOST_VECTOR_CAPTURE"], !directory.isEmpty {
            let url = URL(fileURLWithPath: directory).appendingPathComponent("\(family)__\(file).jsonl")
            var line = try ProtocolJSON.object(["id": .string(vector.id), "expect": actual]).data()
            line.append(0x0A)
            if !FileManager.default.fileExists(atPath: url.path) {
                FileManager.default.createFile(atPath: url.path, contents: nil)
            }
            let handle = try FileHandle(forWritingTo: url)
            defer { try? handle.close() }
            try handle.seekToEnd()
            try handle.write(contentsOf: line)
            throw ProtocolVectorError.failed(
                caseID: vector.id,
                underlying: "capture mode: PLAINPOST_VECTOR_CAPTURE is set, so expect was written to \(url.path) and not compared"
            )
        }
        guard actual != vector.expect else { return }
        throw ProtocolVectorError.mismatch(
            caseID: vector.id, what: "expect", actual: try json(actual), expected: try json(vector.expect)
        )
    }

    public static func json(_ value: ProtocolJSON) throws -> String {
        String(decoding: try value.data(), as: UTF8.self)
    }

    /// An RFC 3339 UTC timestamp with whole seconds, as the vectors write `now` and every resolved time.
    public static func utc(_ date: Date) -> String {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime]
        formatter.timeZone = TimeZone(identifier: "UTC")
        return formatter.string(from: date)
    }

    /// `date` as RFC 3339 in `timeZone`, with its offset ("2026-11-08T08:00:00+01:00"), so a reader can see the wall
    /// clock a case resolved to.
    public static func local(_ date: Date, in timeZone: TimeZone) -> String {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime]
        formatter.timeZone = timeZone
        return formatter.string(from: date)
    }

    public struct Unreadable: Error, CustomStringConvertible {
        public let description: String

        public init(description: String) {
            self.description = description
        }
    }

    public static func date(_ text: String) throws -> Date {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime]
        guard let date = formatter.date(from: text) else { throw Unreadable(description: "not an RFC 3339 time: \(text)") }
        return date
    }

    public static func timeZone(_ identifier: String) throws -> TimeZone {
        guard let zone = TimeZone(identifier: identifier) else { throw Unreadable(description: "unknown time zone \(identifier)") }
        return zone
    }

    public static func gregorian(_ timeZone: TimeZone) -> Calendar {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = timeZone
        calendar.locale = Locale(identifier: "en_US_POSIX")
        return calendar
    }
}
