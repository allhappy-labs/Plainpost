#if DEBUG
import Foundation
import PlainpostProtocolTypes

extension PlainpostCoreRuntime {
    /// DEBUG only (P7-seed): the seeded apps' calendar core, on both apps. A writer core with debug hooks in
    /// `directory` (emptied first, so every launch starts from the seed), apart from the process's mail core
    /// (`current`): the seeded Mac's mail core is a reader, and the iPhone's mail core stays as the installed app opens
    /// it. Its calendar is `DebugSeedCalendar`'s fixture only; nothing else is registered on it. `calendarChanged` gets
    /// the core's `CalendarChanged` events, in order (the host posts them as the installed apps do). The core stays
    /// open for the process.
    public static func openSeededCalendarCore(
        directory: URL, calendarChanged: @escaping @Sendable (CoreAPIV1.CalendarChanged) -> Void
    ) throws -> PlainpostCore {
        try seededCalendarCore.withLock { open in
            if let open { return open }
            try? FileManager.default.removeItem(at: directory)
            try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
            let core = try PlainpostCore(configuration: .init(dataDirectory: directory, role: .writer, debugHooks: true))
            Task.detached(priority: .utility) {
                for await envelope in core.events {
                    if case .calendarChanged(let changed) = envelope.event { calendarChanged(changed) }
                }
            }
            core.lifecycle(.foreground)
            open = core
            return core
        }
    }

    private static let seededCalendarCore = SeededCalendarCoreBox<PlainpostCore?>(nil)
}

/// A value behind a lock (the seeded calendar core, opened once per process).
private final class SeededCalendarCoreBox<Value>: @unchecked Sendable {
    private let lock = NSLock()
    private var value: Value
    init(_ value: Value) { self.value = value }
    func withLock<T>(_ body: (inout Value) throws -> T) rethrows -> T {
        lock.lock()
        defer { lock.unlock() }
        return try body(&value)
    }
}
#endif
