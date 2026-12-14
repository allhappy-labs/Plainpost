import CryptoKit
import Darwin
import Foundation
import GRDB
import PlainpostCore
import PlainpostCoreBridge
import PlainpostDB
import PlainpostProtocolTypes
import PlainpostTestSupport

enum MailSearchBenchmarkExitCode: Int32 {
    case success = 0
    case runtimeFailure = 1
    case budgetExceeded = 2
    case invalidArguments = 64
}

enum MailSearchBenchmarkConfigurationError: Error, CustomStringConvertible {
    case helpRequested
    case missingValue(String)
    case missingRequiredOption(String)
    case invalidValue(option: String, value: String)
    case unknownOption(String)

    var description: String {
        switch self {
        case .helpRequested:
            return MailSearchBenchmarkConfiguration.usage
        case .missingValue(let option):
            return "Missing value for \(option)."
        case .missingRequiredOption(let option):
            return "Missing required option \(option)."
        case .invalidValue(let option, let value):
            return "Invalid value '\(value)' for \(option)."
        case .unknownOption(let option):
            return "Unknown option \(option)."
        }
    }
}

struct MailSearchBenchmarkConfiguration: Equatable {
    let messageCount: Int
    let iterations: Int
    let warmupIterations: Int
    let outputJSON: URL
    let sourceDatabase: URL?
    let enforceBudgets: Bool
    let workingDirectory: URL?

    static let usage = """
        Usage: PlainpostSearchBenchmark --messages 10000|50000|100000 --iterations N \\
          --output-json PATH [--warmups N] [--source-db PATH] [--enforce-budgets]

        Searches run in the Go core (P5-S2b): a writer core makes the file, the dataset is loaded
        into it, and a reader core of this process answers every workload.
        --source-db names a core file (an installed app's Core/core-mail.sqlite). It is always
        opened read-only and copied with SQLite online backup; the reader core opens only the copy.
        """

    static func parse(arguments: [String]) throws -> Self {
        var messageCount: Int?
        var iterations = 30
        var warmupIterations = 3
        var outputJSON: URL?
        var sourceDatabase: URL?
        var enforceBudgets = false
        var workingDirectory: URL?
        var index = 0

        func value(after option: String) throws -> String {
            guard index + 1 < arguments.count else {
                throw MailSearchBenchmarkConfigurationError.missingValue(option)
            }
            return arguments[index + 1]
        }

        while index < arguments.count {
            let option = arguments[index]
            switch option {
            case "--help", "-h":
                throw MailSearchBenchmarkConfigurationError.helpRequested
            case "--messages":
                let rawValue = try value(after: option)
                guard let value = Int(rawValue),
                      MailSearchBenchmarkDataset.supportedMessageCounts.contains(value)
                else {
                    throw MailSearchBenchmarkConfigurationError.invalidValue(
                        option: option,
                        value: rawValue
                    )
                }
                messageCount = value
                index += 2
            case "--iterations":
                let rawValue = try value(after: option)
                guard let value = Int(rawValue), value > 0, value <= 1_000 else {
                    throw MailSearchBenchmarkConfigurationError.invalidValue(
                        option: option,
                        value: rawValue
                    )
                }
                iterations = value
                index += 2
            case "--warmups":
                let rawValue = try value(after: option)
                guard let value = Int(rawValue), value >= 0, value <= 1_000 else {
                    throw MailSearchBenchmarkConfigurationError.invalidValue(option: option, value: rawValue)
                }
                warmupIterations = value
                index += 2
            case "--output-json":
                outputJSON = URL(fileURLWithPath: try value(after: option)).standardizedFileURL
                index += 2
            case "--source-db":
                sourceDatabase = URL(fileURLWithPath: try value(after: option)).standardizedFileURL
                index += 2
            case "--enforce-budgets":
                enforceBudgets = true
                index += 1
            case "--working-directory":
                workingDirectory = URL(fileURLWithPath: try value(after: option), isDirectory: true)
                    .standardizedFileURL
                index += 2
            default:
                throw MailSearchBenchmarkConfigurationError.unknownOption(option)
            }
        }

        guard let messageCount else {
            throw MailSearchBenchmarkConfigurationError.missingRequiredOption("--messages")
        }
        guard let outputJSON else {
            throw MailSearchBenchmarkConfigurationError.missingRequiredOption("--output-json")
        }
        return Self(
            messageCount: messageCount,
            iterations: iterations,
            warmupIterations: warmupIterations,
            outputJSON: outputJSON,
            sourceDatabase: sourceDatabase,
            enforceBudgets: enforceBudgets,
            workingDirectory: workingDirectory
        )
    }
}

enum MailSearchBenchmarkPathSafetyError: Error, CustomStringConvertible, Equatable {
    case aliasesProtectedSource(String)

    var description: String {
        switch self {
        case let .aliasesProtectedSource(path):
            return "benchmark output aliases the read-only source: \(path)"
        }
    }
}

enum MailSearchBenchmarkPathSafety {
    private struct FileIdentity: Hashable {
        let device: UInt64
        let inode: UInt64
    }

    static func validate(
        sourceDatabase: URL,
        outputJSON: URL,
        workingDirectory: URL
    ) throws {
        let fileManager = FileManager.default
        let canonicalSource = sourceDatabase.standardizedFileURL.resolvingSymlinksInPath()
        let sourceSidecars = [
            canonicalSource,
            URL(fileURLWithPath: canonicalSource.path + "-wal"),
            URL(fileURLWithPath: canonicalSource.path + "-shm"),
        ]
        let destination = workingDirectory.standardizedFileURL
            .resolvingSymlinksInPath()
            .appendingPathComponent("production-copy", isDirectory: true)
            .appendingPathComponent("core-mail.sqlite")
        let destructiveTargets = [
            outputJSON,
            destination,
            URL(fileURLWithPath: destination.path + "-wal"),
            URL(fileURLWithPath: destination.path + "-shm"),
        ]

        let protectedPaths = Set(sourceSidecars.map {
            $0.standardizedFileURL.resolvingSymlinksInPath().path
        })
        let protectedIdentities = try Set(sourceSidecars.compactMap {
            try fileIdentity($0, fileManager: fileManager)
        })

        for target in destructiveTargets {
            let canonicalTarget = target.standardizedFileURL.resolvingSymlinksInPath()
            if protectedPaths.contains(canonicalTarget.path) {
                throw MailSearchBenchmarkPathSafetyError.aliasesProtectedSource(target.path)
            }
            if let identity = try fileIdentity(target, fileManager: fileManager),
               protectedIdentities.contains(identity) {
                throw MailSearchBenchmarkPathSafetyError.aliasesProtectedSource(target.path)
            }
        }
    }

    private static func fileIdentity(
        _ url: URL,
        fileManager: FileManager
    ) throws -> FileIdentity? {
        guard fileManager.fileExists(atPath: url.path) else { return nil }
        let attributes = try fileManager.attributesOfItem(atPath: url.path)
        guard let device = (attributes[.systemNumber] as? NSNumber)?.uint64Value,
              let inode = (attributes[.systemFileNumber] as? NSNumber)?.uint64Value else {
            return nil
        }
        return FileIdentity(device: device, inode: inode)
    }
}

enum MailSearchBenchmarkStatistics {
    static func percentile<T: BinaryFloatingPoint>(_ values: [T], _ percentile: Double) -> T? {
        guard !values.isEmpty, percentile.isFinite, percentile > 0, percentile <= 1 else {
            return nil
        }
        let sorted = values.sorted()
        let rank = max(1, Int(ceil(percentile * Double(sorted.count))))
        return sorted[rank - 1]
    }
}

struct MailSearchBenchmarkStorageRow: Codable, Equatable {
    let name: String
    let bytes: Int64
}

enum MailSearchBenchmarkStorageAccounting {
    static func databaseBytes(pageCount: Int64, pageSize: Int64) -> Int64 {
        pageCount * pageSize
    }

    static func searchStructureBytes(_ rows: [MailSearchBenchmarkStorageRow]) -> Int64 {
        rows.lazy
            .filter { row in
                row.name == "mail_search_documents"
                    || row.name.hasPrefix("mail_search_documents_")
                    || row.name == "mail_search_fts"
                    || row.name.hasPrefix("mail_search_fts_")
                    || row.name == "mail_search_state"
                    || row.name == "mail_search_maintenance"
            }
            .reduce(0) { $0 + $1.bytes }
    }
}

enum MailSearchBenchmarkRSS {
    static func currentResidentBytes() -> Int64? {
        var info = mach_task_basic_info()
        var count = mach_msg_type_number_t(
            MemoryLayout<mach_task_basic_info_data_t>.size / MemoryLayout<natural_t>.size
        )
        let result = withUnsafeMutablePointer(to: &info) { pointer in
            pointer.withMemoryRebound(to: integer_t.self, capacity: Int(count)) { rebound in
                task_info(mach_task_self_, task_flavor_t(MACH_TASK_BASIC_INFO), rebound, &count)
            }
        }
        guard result == KERN_SUCCESS else { return nil }
        return Int64(info.resident_size)
    }
}

struct MailSearchBenchmarkPeakRSSAccumulator {
    let baselineBytes: Int64
    private(set) var peakBytes: Int64

    init(baselineBytes: Int64) throws {
        guard baselineBytes > 0 else {
            throw MailSearchBenchmarkRuntimeError.invalidRSS
        }
        self.baselineBytes = baselineBytes
        self.peakBytes = baselineBytes
    }

    mutating func record(_ residentBytes: Int64) throws {
        guard residentBytes > 0 else {
            throw MailSearchBenchmarkRuntimeError.invalidRSS
        }
        peakBytes = max(peakBytes, residentBytes)
    }

    func summary(
        finalBytes: Int64,
        periodicSampleCount: Int,
        samplingIntervalNanoseconds: UInt64
    ) -> MailSearchBenchmarkRSSSummary {
        .init(
            baselineBytes: baselineBytes,
            peakBytes: peakBytes,
            finalBytes: finalBytes,
            peakDeltaBytes: max(0, peakBytes - baselineBytes),
            periodicSampleCount: periodicSampleCount,
            samplingIntervalNanoseconds: samplingIntervalNanoseconds
        )
    }
}

struct MailSearchBenchmarkPeakRSSSamplerConfiguration: Sendable {
    let samplingIntervalNanoseconds: UInt64
    let maximumPeriodicSamples: Int

    init(samplingIntervalNanoseconds: UInt64, maximumPeriodicSamples: Int) {
        self.samplingIntervalNanoseconds = max(1, samplingIntervalNanoseconds)
        self.maximumPeriodicSamples = max(1, maximumPeriodicSamples)
    }

    static let benchmark = Self(
        samplingIntervalNanoseconds: 1_000_000,
        maximumPeriodicSamples: 600_000
    )
}

struct MailSearchBenchmarkMeasuredValue<Value> {
    let value: Value
    let rss: MailSearchBenchmarkRSSSummary
}

private actor MailSearchBenchmarkPeakRSSReadiness {
    private var isReady = false
    private var waiter: CheckedContinuation<Void, Never>?

    func wait() async {
        guard !isReady else { return }
        await withCheckedContinuation { continuation in
            if isReady {
                continuation.resume()
            } else {
                precondition(waiter == nil)
                waiter = continuation
            }
        }
    }

    func signal() {
        guard !isReady else { return }
        isReady = true
        waiter?.resume()
        waiter = nil
    }
}

private final class MailSearchBenchmarkPeakRSSState: @unchecked Sendable {
    private let lock = NSLock()
    private var accumulator: MailSearchBenchmarkPeakRSSAccumulator
    private var periodicSamples = 0
    private var samplingFailed = false
    private var samplingWindowExhausted = false

    init(baselineBytes: Int64) throws {
        accumulator = try MailSearchBenchmarkPeakRSSAccumulator(baselineBytes: baselineBytes)
    }

    func recordPeriodic(_ residentBytes: Int64?) {
        lock.lock()
        defer { lock.unlock() }
        guard let residentBytes else {
            samplingFailed = true
            return
        }
        do {
            try accumulator.record(residentBytes)
            periodicSamples += 1
        } catch {
            samplingFailed = true
        }
    }

    func recordSamplingWindowExhausted() {
        lock.withLock {
            samplingWindowExhausted = true
        }
    }

    func finish(
        finalBytes: Int64?,
        samplingIntervalNanoseconds: UInt64
    ) throws -> MailSearchBenchmarkRSSSummary {
        lock.lock()
        defer { lock.unlock() }
        guard !samplingFailed, let finalBytes, finalBytes > 0 else {
            throw MailSearchBenchmarkRuntimeError.invalidRSS
        }
        guard !samplingWindowExhausted else {
            throw MailSearchBenchmarkRuntimeError.rssSamplingWindowExceeded
        }
        try accumulator.record(finalBytes)
        return accumulator.summary(
            finalBytes: finalBytes,
            periodicSampleCount: periodicSamples,
            samplingIntervalNanoseconds: samplingIntervalNanoseconds
        )
    }
}

struct MailSearchBenchmarkPeakRSSSampler: Sendable {
    private let configuration: MailSearchBenchmarkPeakRSSSamplerConfiguration
    private let sampleRSS: @Sendable () -> Int64?

    init(
        configuration: MailSearchBenchmarkPeakRSSSamplerConfiguration = .benchmark,
        sampleRSS: @escaping @Sendable () -> Int64? = MailSearchBenchmarkRSS.currentResidentBytes
    ) {
        self.configuration = configuration
        self.sampleRSS = sampleRSS
    }

    func measure<Value>(
        operation: () async throws -> Value
    ) async throws -> MailSearchBenchmarkMeasuredValue<Value> {
        guard let baselineBytes = sampleRSS() else {
            throw MailSearchBenchmarkRuntimeError.invalidRSS
        }
        let state = try MailSearchBenchmarkPeakRSSState(baselineBytes: baselineBytes)
        let readiness = MailSearchBenchmarkPeakRSSReadiness()
        let samplingTask = Task {
            for sampleIndex in 0 ..< configuration.maximumPeriodicSamples {
                guard !Task.isCancelled else { return }
                state.recordPeriodic(sampleRSS())
                if sampleIndex == 0 {
                    await readiness.signal()
                }
                guard sampleIndex + 1 < configuration.maximumPeriodicSamples else {
                    guard !Task.isCancelled else { return }
                    state.recordSamplingWindowExhausted()
                    return
                }
                do {
                    try await Task.sleep(nanoseconds: configuration.samplingIntervalNanoseconds)
                } catch {
                    return
                }
            }
        }
        await readiness.wait()

        do {
            let value = try await operation()
            samplingTask.cancel()
            await samplingTask.value
            let summary = try state.finish(
                finalBytes: sampleRSS(),
                samplingIntervalNanoseconds: configuration.samplingIntervalNanoseconds
            )
            return .init(value: value, rss: summary)
        } catch {
            samplingTask.cancel()
            await samplingTask.value
            throw error
        }
    }
}

struct MailSearchBenchmarkBudget: Codable, Equatable {
    let structuredP95Milliseconds: Double
    let messageP95Milliseconds: Double
    let conversationP95Milliseconds: Double
    let coldFirstPageMilliseconds: Double
    let cancellationMilliseconds: Double
    let rssPeakDeltaBytes: Int64
    let searchStructureBytes: Int64

    static let tenThousand = Self(
        structuredP95Milliseconds: 75,
        messageP95Milliseconds: 250,
        conversationP95Milliseconds: 400,
        coldFirstPageMilliseconds: 1_000,
        cancellationMilliseconds: 100,
        rssPeakDeltaBytes: 25 * 1_024 * 1_024,
        searchStructureBytes: 106_900_000
    )
}

struct MailSearchBenchmarkBudgetMeasurements: Codable, Equatable {
    let structuredP95Milliseconds: Double
    let messageP95Milliseconds: Double
    let conversationP95Milliseconds: Double
    let coldFirstPageMilliseconds: Double
    let cancellationMilliseconds: Double
    let rssPeakDeltaBytes: Int64
    let searchStructureBytes: Int64
}

struct MailSearchBenchmarkBudgetEvaluation: Codable, Equatable {
    let violations: [String]
    let exitCode: Int32

    static func evaluate(
        measurements: MailSearchBenchmarkBudgetMeasurements,
        budget: MailSearchBenchmarkBudget
    ) -> Self {
        var violations: [String] = []
        if measurements.structuredP95Milliseconds > budget.structuredP95Milliseconds {
            violations.append("structured_p95_milliseconds")
        }
        if measurements.messageP95Milliseconds > budget.messageP95Milliseconds {
            violations.append("message_p95_milliseconds")
        }
        if measurements.conversationP95Milliseconds > budget.conversationP95Milliseconds {
            violations.append("conversation_p95_milliseconds")
        }
        if measurements.coldFirstPageMilliseconds >= budget.coldFirstPageMilliseconds {
            violations.append("cold_first_page_milliseconds")
        }
        if measurements.cancellationMilliseconds > budget.cancellationMilliseconds {
            violations.append("cancellation_milliseconds")
        }
        if measurements.rssPeakDeltaBytes >= budget.rssPeakDeltaBytes {
            violations.append("rss_peak_delta_bytes")
        }
        if measurements.searchStructureBytes > budget.searchStructureBytes {
            violations.append("search_structure_bytes")
        }
        return Self(
            violations: violations,
            exitCode: violations.isEmpty
                ? MailSearchBenchmarkExitCode.success.rawValue
                : MailSearchBenchmarkExitCode.budgetExceeded.rawValue
        )
    }
}

enum MailSearchBenchmarkOutcome {
    static func passed(
        enforcePerformanceBudgets: Bool,
        performanceViolations: [String],
        correctnessViolations: [String]
    ) -> Bool {
        correctnessViolations.isEmpty
            && (!enforcePerformanceBudgets || performanceViolations.isEmpty)
    }

    static func exitCode(
        enforcePerformanceBudgets: Bool,
        performanceViolations: [String],
        correctnessViolations: [String]
    ) -> Int32 {
        if !correctnessViolations.isEmpty {
            return MailSearchBenchmarkExitCode.runtimeFailure.rawValue
        }
        if enforcePerformanceBudgets, !performanceViolations.isEmpty {
            return MailSearchBenchmarkExitCode.budgetExceeded.rawValue
        }
        return MailSearchBenchmarkExitCode.success.rawValue
    }

    static func productionStorageViolations(
        searchStructureBytes: Int64,
        baselineBytes: Int64
    ) -> [String] {
        searchStructureBytes > baselineBytes
            ? ["production_search_structure_bytes"]
            : []
    }
}

struct MailSearchBenchmarkLatencySummary: Codable {
    let warmupIterations: Int
    let p50Milliseconds: Double
    let p95Milliseconds: Double
    let samplesMilliseconds: [Double]
}

struct MailSearchBenchmarkStorageSummary: Codable {
    let databaseBytes: Int64
    let searchStructureBytes: Int64
    let oldSearchBaselineBytes: Int64
    let rows: [MailSearchBenchmarkStorageRow]
}

struct MailSearchBenchmarkRSSSummary: Codable {
    let baselineBytes: Int64
    let peakBytes: Int64
    let finalBytes: Int64
    let peakDeltaBytes: Int64
    let periodicSampleCount: Int
    let samplingIntervalNanoseconds: UInt64
}

struct MailSearchBenchmarkDatasetSummary: Codable {
    let requestedMessages: Int
    let actualMessages: Int
    let threads: Int
    let accounts: Int
    let mailboxes: Int
    let deterministicSeed: UInt64?
    let coverage: [String]
    let source: String
}

struct MailSearchBenchmarkFileSnapshot: Codable, Equatable {
    let path: String
    let exists: Bool
    let bytes: Int64
    let modificationNanoseconds: Int64?
    let sha256: String?
}

struct MailSearchBenchmarkSourceSnapshot: Codable, Equatable {
    let database: MailSearchBenchmarkFileSnapshot
    let wal: MailSearchBenchmarkFileSnapshot
}

struct MailSearchBenchmarkCancellationSummary: Codable {
    let milliseconds: Double
    let cancellationObserved: Bool
}

struct MailSearchBenchmarkHardware: Codable {
    let model: String
    let architecture: String
    let operatingSystem: String
    let processorCount: Int
    let physicalMemoryBytes: UInt64
    let buildConfiguration: String
}

/// Dedicated wrapper-provided provenance only; never capture the entire environment.
struct MailSearchBenchmarkProvenance: Codable {
    let sourceSHA: String?
    let dirtyPaths: [String]?
    let toolchain: String?
    let cacheIdentity: String?
    let commandArguments: [String]

    static func capture(environment: [String: String] = ProcessInfo.processInfo.environment) -> Self {
        func stringArray(_ name: String) -> [String]? {
            guard let value = environment[name], let data = value.data(using: .utf8) else { return nil }
            return try? JSONDecoder().decode([String].self, from: data)
        }
        return Self(
            sourceSHA: environment["PLAINPOST_BENCH_SOURCE_SHA"],
            dirtyPaths: stringArray("PLAINPOST_BENCH_DIRTY_PATHS"),
            toolchain: environment["PLAINPOST_BENCH_TOOLCHAIN"],
            cacheIdentity: environment["PLAINPOST_BENCH_CACHE_IDENTITY"],
            commandArguments: stringArray("PLAINPOST_BENCH_COMMAND_ARGUMENTS") ?? []
        )
    }
}

struct MailSearchBenchmarkProductionCopySummary: Codable {
    let sourcePath: String
    let sourceBefore: MailSearchBenchmarkSourceSnapshot
    let sourceAfter: MailSearchBenchmarkSourceSnapshot
    let sourceUnchanged: Bool
    let copyBytes: Int64
    let ftsIntegrityValidationPassed: Bool
}

struct MailSearchBenchmarkResult: Codable {
    let provenance: MailSearchBenchmarkProvenance
    let formatVersion: Int
    /// What searched: `core` (the Go engine through a reader core's ABI, P5-S2b).
    let engine: String
    let generatedAt: Date
    let hardware: MailSearchBenchmarkHardware
    let dataset: MailSearchBenchmarkDatasetSummary
    /// The reader core's open, recorded apart: the apps hold theirs open, so the cold first page doesn't count it
    /// (decision 17).
    let readerOpenMilliseconds: Double
    let coldFirstPageMilliseconds: Double
    let warm: [String: MailSearchBenchmarkLatencySummary]
    let cancellation: MailSearchBenchmarkCancellationSummary
    let rss: MailSearchBenchmarkRSSSummary
    let storage: MailSearchBenchmarkStorageSummary
    let productionCopy: MailSearchBenchmarkProductionCopySummary?
    let budget: MailSearchBenchmarkBudget
    let budgetsEnforced: Bool
    let performanceBudgetViolations: [String]
    let correctnessViolations: [String]
    let passed: Bool
}

/// A prepared core file: its directory (a core's data directory) and what it holds.
struct MailSearchBenchmarkPreparedFile {
    let directory: URL
    let file: URL
    let dataset: MailSearchBenchmarkDatasetSummary
    let productionCopy: MailSearchBenchmarkProductionCopySummary?
}

struct MailSearchBenchmarkSyntheticCounts: Equatable {
    let messages: Int
    let threads: Int
    let accounts: Int
    let mailboxes: Int
    let projections: Int
    let ftsRows: Int
    let coverage: Set<MailSearchBenchmarkDatasetCoverage>
    let generatorMatchesModel: Bool
}

/// The benchmark's own connection to its core file (decision 17, P5-S2b): it loads the dataset's SQL into the file
/// the writer core made and checks what landed, then reads the file's storage. Searches never use it: they go
/// through the reader core.
enum MailSearchBenchmarkSyntheticDatabase {
    static func populate(
        file: DatabaseQueue,
        dataset: MailSearchBenchmarkDataset
    ) throws -> MailSearchBenchmarkSyntheticCounts {
        try file.write { database in
            try database.execute(sql: dataset.coreFileSQL)
        }
        return try check(file: file, dataset: dataset)
    }

    static func check(
        file: DatabaseQueue,
        dataset: MailSearchBenchmarkDataset
    ) throws -> MailSearchBenchmarkSyntheticCounts {
        try file.read { database in
            guard let row = try Row.fetchOne(database, sql: MailSearchBenchmarkDataset.checkSQL) else {
                throw MailSearchBenchmarkRuntimeError.validation("The dataset check returned no row.")
            }
            let coverage = Set(MailSearchBenchmarkDatasetCoverage.allCases.filter { (row[$0.rawValue] as Int?) == 1 })
            let sentinels = Set([0, min(137, dataset.messageCount - 1), dataset.messageCount - 1])
            let generatorMatchesModel = try sentinels.allSatisfy { index in
                guard let stored = try Row.fetchOne(
                    database, sql: MailSearchBenchmarkDataset.sampleSQL,
                    arguments: [MailSearchBenchmarkDataset.messageID(at: index)]
                ) else { return false }
                let expected = dataset.sample(at: index)
                let filenames: String = stored["filenames"]
                return stored["subject"] == expected.subject
                    && stored["body_text"] == expected.body
                    && stored["mailbox_path"] == expected.mailboxPath
                    && abs((stored["sent_at"] as Double) - expected.sentAt) < 0.001
                    && stored["rfc_message_id"] == expected.messageIdentifier
                    && (filenames.isEmpty ? nil : filenames) == expected.attachmentFilename
            }
            return .init(
                messages: row["messages"], threads: row["threads"], accounts: row["accounts"],
                mailboxes: row["mailboxes"], projections: row["projections"], ftsRows: row["fts_rows"],
                coverage: coverage, generatorMatchesModel: generatorMatchesModel
            )
        }
    }
}

enum MailSearchBenchmarkRuntimeError: Error, CustomStringConvertible {
    case missingSource(String)
    case invalidSourceSnapshot
    case sourceChanged
    case invalidRSS
    case rssSamplingWindowExceeded
    case emptyMeasurements
    case validation(String)

    var description: String {
        switch self {
        case .missingSource(let path): return "Source core file does not exist: \(path)"
        case .invalidSourceSnapshot: return "Could not snapshot source database metadata and checksum."
        case .sourceChanged: return "Source database or WAL changed during disposable-copy verification."
        case .invalidRSS: return "Could not sample Darwin task RSS."
        case .rssSamplingWindowExceeded:
            return "Peak RSS sampling window ended before the benchmark operation completed."
        case .emptyMeasurements: return "No benchmark measurements were recorded."
        case .validation(let reason): return reason
        }
    }
}

/// A reader core's two transports for `CoreMailSearchService`. The workloads `call` (as the CLI does; phase 5
/// plan, decision 3): its submit runs the call on the calling task. The cancellation probe submits, as the apps do,
/// so a cancelled task cancels the query in the core.
struct MailSearchBenchmarkReader: CoreMailStoreReading {
    let core: PlainpostCore
    let submits: Bool

    func callRaw(_ request: Data) throws -> Data {
        try core.callRaw(request)
    }

    func submitRaw(_ request: Data) async throws -> CoreAPIV1.ResponseEnvelope {
        if submits { return try await core.submitRaw(request) }
        return try JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: core.callRaw(request))
    }

    func submitRawJSON(_ request: Data) async throws -> CoreRawResponse {
        if submits { return CoreRawResponse(data: try await core.submitRawEvent(request), form: .callResultEvent) }
        return CoreRawResponse(data: try core.callRaw(request), form: .envelope)
    }
}

enum MailSearchBenchmarkRunner {
    static func run(configuration: MailSearchBenchmarkConfiguration) async throws -> MailSearchBenchmarkResult {
        let fileManager = FileManager.default
        let ownsWorkingDirectory = configuration.workingDirectory == nil
        let workingDirectory = configuration.workingDirectory
            ?? fileManager.temporaryDirectory.appendingPathComponent(
                "plainpost-search-benchmark-\(UUID().uuidString.lowercased())",
                isDirectory: true
            )
        if let source = configuration.sourceDatabase {
            try MailSearchBenchmarkPathSafety.validate(
                sourceDatabase: source,
                outputJSON: configuration.outputJSON,
                workingDirectory: workingDirectory
            )
        }
        try fileManager.createDirectory(at: workingDirectory, withIntermediateDirectories: true)
        defer {
            if ownsWorkingDirectory {
                try? fileManager.removeItem(at: workingDirectory)
            }
        }

        let prepared = if let source = configuration.sourceDatabase {
            try prepareProductionCopy(source: source, workingDirectory: workingDirectory)
        } else {
            try prepareSynthetic(messageCount: configuration.messageCount, workingDirectory: workingDirectory)
        }

        let openStart = DispatchTime.now().uptimeNanoseconds
        let core = try PlainpostCore(configuration: .init(dataDirectory: prepared.directory, role: .reader))
        let readerOpenMilliseconds = elapsedMilliseconds(since: openStart)
        defer { core.close() }
        let now = MailSearchBenchmarkDataset.fixedAnchor
        func service(submits: Bool) -> CoreMailSearchService {
            let reader = MailSearchBenchmarkReader(core: core, submits: submits)
            return CoreMailSearchService(reader: { reader }, now: { now }, timeZone: { TimeZone(identifier: "UTC")! })
        }
        let calls = service(submits: false)
        let submits = service(submits: true)

        let sampledOperations = try await MailSearchBenchmarkPeakRSSSampler().measure {
            let coldStart = DispatchTime.now().uptimeNanoseconds
            _ = try await calls.search(.init(query: "project", mode: .messages, limit: 50))
            let coldMilliseconds = elapsedMilliseconds(since: coldStart)

            var warm: [String: MailSearchBenchmarkLatencySummary] = [:]
            for workload in MailSearchBenchmarkDataset.workloads {
                let request = MailSearchRequest(
                    query: workload.query, mode: workload.conversations ? .conversations : .messages, limit: 50
                )
                warm[workload.name] = try await measure(
                    iterations: configuration.iterations, warmupIterations: configuration.warmupIterations
                ) {
                    _ = try await calls.search(request)
                }
            }
            warm["paged_message"] = try await measure(
                iterations: configuration.iterations, warmupIterations: configuration.warmupIterations
            ) {
                let first = try await calls.search(.init(query: "project", mode: .messages, limit: 25))
                if let cursor = first.nextCursor {
                    _ = try await calls.search(.init(query: "project", mode: .messages, limit: 25, cursor: cursor))
                }
            }
            let cancellation = await measureCancellation(service: submits)
            return (coldMilliseconds, warm, cancellation)
        }
        let (coldMilliseconds, warm, cancellation) = sampledOperations.value
        let rss = sampledOperations.rss
        let storage = try storageSummary(file: try DatabaseQueue(path: prepared.file.path, configuration: readOnly()))

        guard let structured = warm["structured"],
              let message = warm["message_common"],
              let conversation = warm["conversation_common"]
        else {
            throw MailSearchBenchmarkRuntimeError.emptyMeasurements
        }
        let evaluation = MailSearchBenchmarkBudgetEvaluation.evaluate(
            measurements: .init(
                structuredP95Milliseconds: structured.p95Milliseconds,
                messageP95Milliseconds: message.p95Milliseconds,
                conversationP95Milliseconds: conversation.p95Milliseconds,
                coldFirstPageMilliseconds: coldMilliseconds,
                cancellationMilliseconds: cancellation.milliseconds,
                rssPeakDeltaBytes: rss.peakDeltaBytes,
                searchStructureBytes: storage.searchStructureBytes
            ),
            budget: .tenThousand
        )
        let performanceViolations = evaluation.violations
        var correctnessViolations: [String] = []
        if !cancellation.cancellationObserved {
            correctnessViolations.append("cancellation_not_observed")
        }
        if let copy = prepared.productionCopy {
            if !copy.sourceUnchanged { correctnessViolations.append("source_changed") }
            if !copy.ftsIntegrityValidationPassed { correctnessViolations.append("fts_integrity_validation") }
            correctnessViolations.append(contentsOf:
                MailSearchBenchmarkOutcome.productionStorageViolations(
                    searchStructureBytes: storage.searchStructureBytes,
                    baselineBytes: MailSearchBenchmarkBudget.tenThousand.searchStructureBytes
                )
            )
        }
        correctnessViolations = Array(Set(correctnessViolations)).sorted()
        let passed = MailSearchBenchmarkOutcome.passed(
            enforcePerformanceBudgets: configuration.enforceBudgets,
            performanceViolations: performanceViolations,
            correctnessViolations: correctnessViolations
        )

        return MailSearchBenchmarkResult(
            provenance: .capture(),
            formatVersion: 5,
            engine: "core",
            generatedAt: Date(),
            hardware: hardware(),
            dataset: prepared.dataset,
            readerOpenMilliseconds: readerOpenMilliseconds,
            coldFirstPageMilliseconds: coldMilliseconds,
            warm: warm,
            cancellation: cancellation,
            rss: rss,
            storage: storage,
            productionCopy: prepared.productionCopy,
            budget: .tenThousand,
            budgetsEnforced: configuration.enforceBudgets,
            performanceBudgetViolations: performanceViolations,
            correctnessViolations: correctnessViolations,
            passed: passed
        )
    }

    static func write(_ result: MailSearchBenchmarkResult, to outputURL: URL) throws {
        try FileManager.default.createDirectory(
            at: outputURL.deletingLastPathComponent(),
            withIntermediateDirectories: true
        )
        let encoder = JSONEncoder()
        encoder.dateEncodingStrategy = .iso8601
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys, .withoutEscapingSlashes]
        var data = try encoder.encode(result)
        data.append(0x0A)
        try data.write(to: outputURL, options: .atomic)
    }

    private static func readOnly() -> Configuration {
        var configuration = Configuration()
        configuration.readonly = true
        configuration.busyMode = .timeout(30)
        return configuration
    }

    /// A writer core makes the core file (its schema, the cursor key, the repair marker), then closes; the
    /// benchmark's own connection loads the dataset into it (P5-S2b). The reader core opens it afterwards.
    static func prepareSynthetic(
        messageCount: Int,
        workingDirectory: URL
    ) throws -> MailSearchBenchmarkPreparedFile {
        let directory = workingDirectory.appendingPathComponent("synthetic-core", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        let writer = try PlainpostCore(configuration: .init(dataDirectory: directory, role: .writer))
        writer.close()
        let file = directory.appendingPathComponent("core-mail.sqlite")
        let dataset = MailSearchBenchmarkDataset(messageCount: messageCount)
        // The writer core's connections close on their own queues just after `close()`: wait out a lock they hold.
        var waiting = Configuration()
        waiting.busyMode = .timeout(30)
        let counts = try MailSearchBenchmarkSyntheticDatabase.populate(
            file: try DatabaseQueue(path: file.path, configuration: waiting), dataset: dataset
        )
        guard counts.messages == messageCount,
              counts.threads == dataset.threadCount,
              counts.accounts == dataset.accounts.count,
              counts.mailboxes == dataset.mailboxes.count,
              counts.projections == counts.messages,
              counts.ftsRows == counts.messages,
              counts.coverage == dataset.coverage,
              counts.generatorMatchesModel else {
            throw MailSearchBenchmarkRuntimeError.validation(
                "Synthetic SQL population does not match its deterministic dataset contract."
            )
        }
        return MailSearchBenchmarkPreparedFile(
            directory: directory,
            file: file,
            dataset: .init(
                requestedMessages: messageCount,
                actualMessages: counts.messages,
                threads: counts.threads,
                accounts: counts.accounts,
                mailboxes: counts.mailboxes,
                deterministicSeed: dataset.seed,
                coverage: counts.coverage.map(\.rawValue).sorted(),
                source: "synthetic"
            ),
            productionCopy: nil
        )
    }

    /// An installed app's core file, copied: the source is opened read-only and backed up into a disposable
    /// directory, and only the copy is searched. The source must be unchanged afterwards.
    private static func prepareProductionCopy(
        source: URL,
        workingDirectory: URL
    ) throws -> MailSearchBenchmarkPreparedFile {
        guard FileManager.default.fileExists(atPath: source.path) else {
            throw MailSearchBenchmarkRuntimeError.missingSource(source.path)
        }
        let sourceBefore = try sourceSnapshot(source)
        let directory = workingDirectory.appendingPathComponent("production-copy", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        let destination = directory.appendingPathComponent("core-mail.sqlite")
        do {
            let sourceQueue = try DatabaseQueue(path: source.path, configuration: readOnly())
            let destinationQueue = try DatabaseQueue(path: destination.path)
            try sourceQueue.backup(to: destinationQueue)
        }
        let sourceAfter = try sourceSnapshot(source)
        let copy = try DatabaseQueue(path: destination.path)
        let ftsIntegrity: Bool
        do {
            try copy.write { try SQLiteMailSearchSchema.validateFTSIntegrity($0) }
            ftsIntegrity = true
        } catch {
            ftsIntegrity = false
        }
        let check = try copy.read { database in
            try Row.fetchOne(database, sql: MailSearchBenchmarkDataset.checkSQL)
        }
        let copyBytes = (try? FileManager.default.attributesOfItem(atPath: destination.path)[.size] as? NSNumber)?
            .int64Value ?? 0
        let messages: Int = check?["messages"] ?? 0
        return MailSearchBenchmarkPreparedFile(
            directory: directory,
            file: destination,
            dataset: .init(
                requestedMessages: messages,
                actualMessages: messages,
                threads: check?["threads"] ?? 0,
                accounts: check?["accounts"] ?? 0,
                mailboxes: check?["mailboxes"] ?? 0,
                deterministicSeed: nil,
                coverage: [],
                source: "disposable-production-copy"
            ),
            productionCopy: .init(
                sourcePath: source.path,
                sourceBefore: sourceBefore,
                sourceAfter: sourceAfter,
                sourceUnchanged: sourceBefore == sourceAfter,
                copyBytes: copyBytes,
                ftsIntegrityValidationPassed: ftsIntegrity
            )
        )
    }

    static func measure(
        iterations: Int,
        warmupIterations: Int,
        operation: () async throws -> Void
    ) async throws -> MailSearchBenchmarkLatencySummary {
        for _ in 0 ..< warmupIterations {
            try await operation()
        }
        var samples: [Double] = []
        samples.reserveCapacity(iterations)
        for _ in 0 ..< iterations {
            let start = DispatchTime.now().uptimeNanoseconds
            try await operation()
            samples.append(elapsedMilliseconds(since: start))
        }
        guard let p50 = MailSearchBenchmarkStatistics.percentile(samples, 0.50),
              let p95 = MailSearchBenchmarkStatistics.percentile(samples, 0.95)
        else {
            throw MailSearchBenchmarkRuntimeError.emptyMeasurements
        }
        return .init(warmupIterations: warmupIterations, p50Milliseconds: p50, p95Milliseconds: p95, samplesMilliseconds: samples)
    }

    private static func measureCancellation(
        service: CoreMailSearchService
    ) async -> MailSearchBenchmarkCancellationSummary {
        let task = Task {
            try await service.search(
                .init(query: "project", mode: .conversations, limit: MailSearchRequest.maximumLimit)
            )
        }
        try? await Task.sleep(for: .milliseconds(1))
        let cancellationStart = DispatchTime.now().uptimeNanoseconds
        task.cancel()
        var observed = false
        do {
            _ = try await task.value
        } catch let error as MailSearchError {
            observed = error == .cancelled
        } catch is CancellationError {
            observed = true
        } catch {
            observed = false
        }
        return .init(
            milliseconds: elapsedMilliseconds(since: cancellationStart),
            cancellationObserved: observed
        )
    }

    private static func storageSummary(file: DatabaseQueue) throws -> MailSearchBenchmarkStorageSummary {
        try file.read { database in
            let rows = try Row.fetchAll(
                database,
                sql: "SELECT name, SUM(pgsize) AS bytes FROM dbstat GROUP BY name ORDER BY name"
            ).map { row in
                MailSearchBenchmarkStorageRow(name: row["name"], bytes: row["bytes"])
            }
            return .init(
                databaseBytes: try databaseBytes(database),
                searchStructureBytes: MailSearchBenchmarkStorageAccounting.searchStructureBytes(rows),
                oldSearchBaselineBytes: MailSearchBenchmarkBudget.tenThousand.searchStructureBytes,
                rows: rows
            )
        }
    }

    private static func databaseBytes(_ database: Database) throws -> Int64 {
        let pageCount = try Int64.fetchOne(database, sql: "PRAGMA page_count") ?? 0
        let pageSize = try Int64.fetchOne(database, sql: "PRAGMA page_size") ?? 0
        return MailSearchBenchmarkStorageAccounting.databaseBytes(
            pageCount: pageCount,
            pageSize: pageSize
        )
    }

    private static func sourceSnapshot(_ source: URL) throws -> MailSearchBenchmarkSourceSnapshot {
        MailSearchBenchmarkSourceSnapshot(
            database: try fileSnapshot(source),
            wal: try fileSnapshot(URL(fileURLWithPath: source.path + "-wal"))
        )
    }

    private static func fileSnapshot(_ url: URL) throws -> MailSearchBenchmarkFileSnapshot {
        let manager = FileManager.default
        guard manager.fileExists(atPath: url.path) else {
            return .init(path: url.path, exists: false, bytes: 0, modificationNanoseconds: nil, sha256: nil)
        }
        let attributes = try manager.attributesOfItem(atPath: url.path)
        let bytes = (attributes[.size] as? NSNumber)?.int64Value ?? 0
        let modificationNanoseconds = (attributes[.modificationDate] as? Date).map {
            Int64(($0.timeIntervalSince1970 * 1_000_000_000).rounded())
        }
        return .init(
            path: url.path,
            exists: true,
            bytes: bytes,
            modificationNanoseconds: modificationNanoseconds,
            sha256: try sha256(url)
        )
    }

    private static func sha256(_ url: URL) throws -> String {
        let handle = try FileHandle(forReadingFrom: url)
        defer { try? handle.close() }
        var hasher = SHA256()
        while true {
            let data = try handle.read(upToCount: 1_048_576) ?? Data()
            if data.isEmpty { break }
            hasher.update(data: data)
        }
        return hasher.finalize().map { String(format: "%02x", $0) }.joined()
    }

    private static func elapsedMilliseconds(since start: UInt64) -> Double {
        Double(DispatchTime.now().uptimeNanoseconds - start) / 1_000_000
    }

    private static func hardware() -> MailSearchBenchmarkHardware {
        var modelSize = 0
        sysctlbyname("hw.model", nil, &modelSize, nil, 0)
        var modelBuffer = [CChar](repeating: 0, count: max(modelSize, 1))
        sysctlbyname("hw.model", &modelBuffer, &modelSize, nil, 0)
        let modelBytes = modelBuffer.prefix { $0 != 0 }.map(UInt8.init(bitPattern:))
        let model = String(decoding: modelBytes, as: UTF8.self)
        #if arch(arm64)
        let architecture = "arm64"
        #elseif arch(x86_64)
        let architecture = "x86_64"
        #else
        let architecture = "unknown"
        #endif
        #if DEBUG
        let configuration = "debug"
        #else
        let configuration = "release"
        #endif
        return .init(
            model: model,
            architecture: architecture,
            operatingSystem: ProcessInfo.processInfo.operatingSystemVersionString,
            processorCount: ProcessInfo.processInfo.processorCount,
            physicalMemoryBytes: ProcessInfo.processInfo.physicalMemory,
            buildConfiguration: configuration
        )
    }
}

@main
enum PlainpostSearchBenchmarkMain {
    static func main() async {
        let configuration: MailSearchBenchmarkConfiguration
        do {
            configuration = try .parse(arguments: Array(CommandLine.arguments.dropFirst()))
        } catch MailSearchBenchmarkConfigurationError.helpRequested {
            print(MailSearchBenchmarkConfiguration.usage)
            Darwin.exit(MailSearchBenchmarkExitCode.success.rawValue)
        } catch {
            fputs("error: \(error)\n\(MailSearchBenchmarkConfiguration.usage)\n", stderr)
            Darwin.exit(MailSearchBenchmarkExitCode.invalidArguments.rawValue)
        }

        do {
            let result = try await MailSearchBenchmarkRunner.run(configuration: configuration)
            try MailSearchBenchmarkRunner.write(result, to: configuration.outputJSON)
            print("Wrote \(configuration.outputJSON.path)")
            let exitCode = MailSearchBenchmarkOutcome.exitCode(
                enforcePerformanceBudgets: configuration.enforceBudgets,
                performanceViolations: result.performanceBudgetViolations,
                correctnessViolations: result.correctnessViolations
            )
            if exitCode != MailSearchBenchmarkExitCode.success.rawValue {
                if !result.performanceBudgetViolations.isEmpty {
                    fputs(
                        "Performance budget violations: \(result.performanceBudgetViolations.joined(separator: ", "))\n",
                        stderr
                    )
                }
                if !result.correctnessViolations.isEmpty {
                    fputs(
                        "Correctness violations: \(result.correctnessViolations.joined(separator: ", "))\n",
                        stderr
                    )
                }
                Darwin.exit(exitCode)
            }
        } catch {
            fputs("error: \(error)\n", stderr)
            Darwin.exit(MailSearchBenchmarkExitCode.runtimeFailure.rawValue)
        }
    }
}
