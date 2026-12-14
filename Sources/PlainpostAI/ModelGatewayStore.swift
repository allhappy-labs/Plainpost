import Foundation

/// Where the gateway keeps usage records: on this device only (owner decision O3 A). A durable
/// core table replaces this later (design §7, slice 13).
public protocol ModelUsageStore: Sendable {
    func append(_ usage: ModelUsage) async
    /// The kept records, oldest first.
    func records() async -> [ModelUsage]
    /// Forgets every record.
    func removeAll() async
}

/// Keeps records in memory, newest `limit` of them (tests, previews).
public actor InMemoryModelUsageStore: ModelUsageStore {
    private var kept: [ModelUsage] = []
    private let limit: Int

    public init(limit: Int = 1_000) { self.limit = max(1, limit) }

    public func append(_ usage: ModelUsage) {
        kept.append(usage)
        if kept.count > limit { kept.removeFirst(kept.count - limit) }
    }

    public func records() -> [ModelUsage] { kept }

    public func removeAll() { kept = [] }
}

/// Keeps records as JSON lines in one file, trimmed to the newest `limit` once it holds twice
/// that many. No prompt, reply or mail is ever written: only the fields of `ModelUsage`.
public actor FileModelUsageStore: ModelUsageStore {
    public nonisolated let fileURL: URL
    private let limit: Int
    private var lineCount: Int?

    public init(fileURL: URL, limit: Int = 5_000) {
        self.fileURL = fileURL
        self.limit = max(1, limit)
    }

    /// This device's store, in Application Support. While tests run (XCTest is loaded) it is a
    /// file in the temporary directory instead, so no test writes the device's records.
    public static var device: FileModelUsageStore {
        if NSClassFromString("XCTestCase") != nil {
            return FileModelUsageStore(fileURL: FileManager.default.temporaryDirectory
                .appendingPathComponent("PlainpostTestModelUsage-\(ProcessInfo.processInfo.processIdentifier)", isDirectory: true)
                .appendingPathComponent("usage.jsonl"))
        }
        let base = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask)[0]
        return FileModelUsageStore(fileURL: base.appendingPathComponent("Plainpost/ModelUsage/usage.jsonl"))
    }

    private static let encoder: JSONEncoder = {
        let encoder = JSONEncoder()
        encoder.dateEncodingStrategy = .iso8601
        encoder.outputFormatting = [.sortedKeys]
        return encoder
    }()

    private static let decoder: JSONDecoder = {
        let decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .iso8601
        return decoder
    }()

    public func append(_ usage: ModelUsage) {
        guard var line = try? Self.encoder.encode(usage) else { return }
        line.append(0x0A)
        let manager = FileManager.default
        if !manager.fileExists(atPath: fileURL.path) {
            try? manager.createDirectory(at: fileURL.deletingLastPathComponent(), withIntermediateDirectories: true)
            guard manager.createFile(atPath: fileURL.path, contents: line) else { return }
            lineCount = 1
            return
        }
        guard let handle = try? FileHandle(forWritingTo: fileURL) else { return }
        defer { try? handle.close() }
        guard (try? handle.seekToEnd()) != nil, (try? handle.write(contentsOf: line)) != nil else { return }
        let count = (lineCount ?? countLines()) + 1
        lineCount = count
        if count >= limit * 2 { trim() }
    }

    public func records() -> [ModelUsage] {
        guard let data = try? Data(contentsOf: fileURL) else { return [] }
        return data.split(separator: 0x0A).compactMap { try? Self.decoder.decode(ModelUsage.self, from: Data($0)) }
    }

    public func removeAll() {
        try? FileManager.default.removeItem(at: fileURL)
        lineCount = 0
    }

    private func countLines() -> Int {
        guard let data = try? Data(contentsOf: fileURL) else { return 0 }
        return data.reduce(0) { $1 == 0x0A ? $0 + 1 : $0 }
    }

    /// Keeps the newest `limit` lines.
    private func trim() {
        guard let data = try? Data(contentsOf: fileURL) else { return }
        let lines = data.split(separator: 0x0A).suffix(limit)
        var kept = Data()
        for line in lines { kept.append(contentsOf: line); kept.append(0x0A) }
        guard (try? kept.write(to: fileURL, options: .atomic)) != nil else { return }
        lineCount = lines.count
    }
}
