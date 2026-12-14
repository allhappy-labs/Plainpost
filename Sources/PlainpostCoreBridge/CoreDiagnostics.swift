import Foundation
import os
import PlainpostCore
import PlainpostProtocolTypes
import Synchronization

/// Where the core's faults go (Spec A9): the unified log, a bounded list in memory, and the opener's
/// fault log (one JSON object per line) in the core's data directory, so a fault survives the
/// process for the diagnostics export both apps offer (Settings › Advanced › Mail Engine, FFI-3). A
/// fatal Go error can't be caught in-process: its traceback is in the opener's crash file, which the
/// next open reports and moves aside, keeping the last five (`CoreDiagnosticFiles`).
///
/// Each opener has its own fault log, as it has its own crash file: on the Mac the app's reader and
/// the service's writer share the data directory, and each process appends to and rotates only
/// its own file (`core-faults.log`, `core-faults-reader.log`); the `plainpost` CLI, a reader on the
/// app's directory, names its own (`Configuration.crashFileTag`).
public final class CoreDiagnostics: Sendable {
    static let logger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "core")
    static let faultLogLimit = 256 * 1024
    static let recentLimit = 32

    public let dataDirectory: URL
    public let role: CoreAPIV1.CoreRole
    /// This opener's files (its role, and its `crashFileTag`).
    public let opener: CoreDiagnosticFiles.Opener
    private let recent = Mutex<[CoreAPIV1.CoreFault]>([])
    private let dropped = Atomic<Int>(0)
    private let writing = Mutex(())

    init(dataDirectory: URL, role: CoreAPIV1.CoreRole, crashFileTag: String? = nil) {
        self.dataDirectory = dataDirectory
        self.role = role
        opener = Self.opener(role: role, crashFileTag: crashFileTag)
    }

    static func opener(role: CoreAPIV1.CoreRole, crashFileTag: String?) -> CoreDiagnosticFiles.Opener {
        CoreDiagnosticFiles.Opener(isReader: role == .reader, tag: crashFileTag)
    }

    /// The faults this process's core reported, oldest first (at most 32).
    public var recentFaults: [CoreAPIV1.CoreFault] { recent.withLock { $0 } }

    /// Events `PlainpostCore.events` dropped: only log events past the buffer's bound for them (the router wrote
    /// each to the unified log first), or anything past its runaway bound (`CoreEventBuffer`).
    public var droppedEventCount: Int { dropped.load(ordering: .relaxed) }

    public var faultLogURL: URL { dataDirectory.appendingPathComponent(opener.faultLogName) }

    static func faultLogURL(in directory: URL, opener: CoreDiagnosticFiles.Opener) -> URL {
        directory.appendingPathComponent(opener.faultLogName)
    }

    func record(_ fault: CoreAPIV1.CoreFault) {
        Self.logger.fault("Core fault at \(fault.site, privacy: .public): \(fault.message, privacy: .public)\n\(fault.stack, privacy: .public)")
        recent.withLock { faults in
            faults.append(fault)
            if faults.count > Self.recentLimit { faults.removeFirst(faults.count - Self.recentLimit) }
        }
        guard let line = try? JSONEncoder().encode(FaultLine(at: Date(), fault: fault)) else { return }
        writing.withLock { _ in Self.append(line, to: faultLogURL) }
    }

    func noteDroppedEvent() {
        if dropped.add(1, ordering: .relaxed).newValue == 1 {
            Self.logger.error("The core's event stream dropped an event: its consumer is far behind.")
        }
    }

    /// A core that didn't open (`PlainpostCoreRuntime.startOrPauseRules`): the unified log, and a
    /// line in the role's fault log when the directory can take one.
    static func recordOpenFailure(
        _ error: any Error, dataDirectory: URL, role: CoreAPIV1.CoreRole, crashFileTag: String? = nil
    ) {
        let detail = (error as? LocalizedError)?.errorDescription ?? String(describing: error)
        logger.fault("The Plainpost core didn't open in \(dataDirectory.path, privacy: .public) as the \(role.rawValue, privacy: .public): \(detail, privacy: .public). Mail rules are paused until it opens.")
        let fault = CoreAPIV1.CoreFault(site: "pp_core_open", message: detail, stack: "")
        guard let line = try? JSONEncoder().encode(FaultLine(at: Date(), fault: fault)) else { return }
        append(line, to: faultLogURL(in: dataDirectory, opener: opener(role: role, crashFileTag: crashFileTag)))
    }

    /// Appends one line with O_APPEND (so a write never lands mid-line), rotating the file to
    /// `.1` once it's over the limit. Only this role's process writes the file.
    private static func append(_ line: Data, to url: URL) {
        var line = line
        line.append(0x0A)
        if let size = try? FileManager.default.attributesOfItem(atPath: url.path)[.size] as? Int, size > faultLogLimit {
            try? FileManager.default.removeItem(at: url.appendingPathExtension("1"))
            try? FileManager.default.moveItem(at: url, to: url.appendingPathExtension("1"))
        }
        let descriptor = open(url.path, O_WRONLY | O_APPEND | O_CREAT | O_CLOEXEC, 0o600)
        guard descriptor >= 0 else { return }
        defer { close(descriptor) }
        _ = line.withUnsafeBytes { write(descriptor, $0.baseAddress, $0.count) }
    }

    static func log(_ event: CoreAPIV1.LogEvent) {
        switch event.level {
        case .error: logger.error("\(event.message, privacy: .public)")
        case .warning: logger.warning("\(event.message, privacy: .public)")
        case .info: logger.info("\(event.message, privacy: .public)")
        default: logger.debug("\(event.message, privacy: .public)")
        }
    }

    /// The traceback a fatal Go error left at this opener's last run, moved aside (the last five are kept) so
    /// it's reported once.
    func collectPreviousCrash() -> String? {
        guard let text = CoreDiagnosticFiles.collectCrash(in: dataDirectory, opener: opener) else { return nil }
        Self.logger.fault("The Plainpost core crashed during its last run (\(self.opener.previousCrashName(0), privacy: .public)):\n\(text, privacy: .public)")
        return text
    }

    private struct FaultLine: Encodable {
        let at: Date
        let fault: CoreAPIV1.CoreFault
    }
}
