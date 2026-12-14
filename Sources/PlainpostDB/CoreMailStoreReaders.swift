import Foundation

/// The cores this process reads the moved tables through, by the core file they read (phase 5 plan, decision
/// 5; P5-r0b). The registry is process-wide: a process installs once, before its first core read, and every
/// store attaching that file reads through it (`SQLiteMailStore.coreReads()`), whichever store instance it is.
///
/// - The iPhone: its writer core, when it opens (`IOSCoreMailEngine.installReader`).
/// - The Mac app: its reader core of the service's file (`PlainpostAppCore`).
/// - The Mac service: its writer core, once its mail runs on it (`PlainpostServiceComposition.production`).
/// - The CLI: a reader core of its own (`Sources/plainpost/main.swift`).
/// - The DEBUG seeded Mac app: the core it seeds and runs on (`DebugSeededStore.swift`).
/// - Tests, DEBUG under XCTest: a reader core per test core directory, from the test bootstrap
///   (`PlainpostCoreTestSupport`), unless the test installed one itself.
public enum CoreMailStoreReaders {
    /// A `pp_core_call` round trip: a core-api-v1 request envelope in, a response envelope out.
    public typealias Transport = @Sendable (Data) throws -> Data

    private static let lock = NSLock()
    nonisolated(unsafe) private static var readers: [String: any CoreMailStoreReading] = [:]

    /// Installs `reader` for the core file at `coreFile` (`<dataDirectory>/core-mail.sqlite`).
    public static func install(_ reader: any CoreMailStoreReading, forCoreFile coreFile: URL) {
        let key = CoreFileKeys.key(coreFile.path)
        lock.withLock { readers[key] = reader }
    }

    /// Installs a call-only reader (`CoreCallReader`: its submits run the call).
    public static func install(_ transport: @escaping Transport, forCoreFile coreFile: URL) {
        install(CoreCallReader(transport), forCoreFile: coreFile)
    }

    /// Removes the reader for `coreFile`.
    public static func uninstall(forCoreFile coreFile: URL) {
        let key = CoreFileKeys.key(coreFile.path)
        lock.withLock { readers[key] = nil }
    }

    /// Removes the reader for `coreFile` only while `isOwn` says the installed one is the caller's: a core going
    /// away leaves a newer core's reader for the same file in place.
    public static func uninstall(forCoreFile coreFile: URL, where isOwn: (any CoreMailStoreReading) -> Bool) {
        let key = CoreFileKeys.key(coreFile.path)
        lock.withLock {
            if let installed = readers[key], isOwn(installed) { readers[key] = nil }
        }
    }

    /// The reader the process installed for the core file at `path`, if any (never a test bootstrap's).
    public static func installedReader(forCoreFile path: String) -> (any CoreMailStoreReading)? {
        let key = CoreFileKeys.key(path)
        return lock.withLock { readers[key] }
    }

    /// The reader for the core file at `path`: the process's install; else, DEBUG under XCTest, the test
    /// bootstrap's reader core for the file, opened on the first read while a store attaching it lives. Nil
    /// without either. Throws only a test reader core's open failure.
    public static func reader(forCoreFile path: String) throws -> (any CoreMailStoreReading)? {
        if let installed = installedReader(forCoreFile: path) { return installed }
        #if DEBUG
        return try TestCoreReaders.reader(forCoreFile: path)
        #else
        return nil
        #endif
    }
}

/// A core file's registry key: its path standardized with symlinks resolved (`/var` and `/private/var` are one
/// file), as `CoreMailStoreWriters` keys it. Remembered per path, since a read looks its reader up every time.
enum CoreFileKeys {
    private static let lock = NSLock()
    nonisolated(unsafe) private static var keys: [String: String] = [:]

    static func key(_ path: String) -> String {
        if let key = lock.withLock({ keys[path] }) { return key }
        let key = CoreMailStoreWriters.normalized(path)
        lock.withLock {
            if keys.count >= 4096 { keys.removeAll(keepingCapacity: true) }
            keys[path] = key
        }
        return key
    }
}

extension SQLiteMailStore {
    /// The call transport of the reader the process installed for this store's core file (never a test
    /// bootstrap's): the Mac's runtime reads lists, threads and the reader through the app's reader core
    /// (`CoreInboxProjectionSource`, P4-f2). Without one this is nil, and those reads go to `coreReads()`, which
    /// throws `noCoreReader`: nothing reads over the attach.
    public var coreReadTransport: CoreMailStoreReaders.Transport? {
        guard let coreStorePath, let reader = CoreMailStoreReaders.installedReader(forCoreFile: coreStorePath) else {
            return nil
        }
        return { try reader.callRaw($0) }
    }
}

/// Node mail mode's writers this process installed for a core file, made per store (P4-f2): the Mac app's
/// `CoreNodeHostMailWriter` over the XPC core channel, for its Node bulk hiding (`NodeBulkMailCoordinator`). The
/// iPhone passes its writer through its runtime dependencies instead.
public enum CoreNodeHostMailWriters {
    public typealias Factory = @Sendable (SQLiteMailStore) -> any NodeHostMailWriting

    private static let lock = NSLock()
    nonisolated(unsafe) private static var factories: [String: Factory] = [:]

    public static func install(_ factory: @escaping Factory, forCoreFile coreFile: URL) {
        let key = CoreMailStoreWriters.normalized(coreFile.path)
        lock.withLock { factories[key] = factory }
    }

    public static func uninstall(forCoreFile coreFile: URL) {
        let key = CoreMailStoreWriters.normalized(coreFile.path)
        lock.withLock { factories[key] = nil }
    }

    static func factory(forCoreFile path: String) -> Factory? {
        let key = CoreMailStoreWriters.normalized(path)
        return lock.withLock { factories[key] }
    }
}

extension SQLiteMailStore {
    /// A Node mirror writer over the process's installed channel for this store's core file, if any.
    public var coreNodeHostMailWriter: (any NodeHostMailWriting)? {
        guard let coreStorePath, let factory = CoreNodeHostMailWriters.factory(forCoreFile: coreStorePath) else { return nil }
        return factory(self)
    }
}

#if DEBUG
extension CoreMailStoreReaders {
    /// A reader core the test bootstrap opened for a test core directory, and how to close it.
    public struct TestReader: Sendable {
        public let reader: any CoreMailStoreReading
        public let close: @Sendable () -> Void

        public init(reader: any CoreMailStoreReading, close: @escaping @Sendable () -> Void) {
            self.reader = reader
            self.close = close
        }
    }

    /// Registers the factory that opens a reader core on a test core directory (`dataDirectory`, the folder of
    /// a `core-mail.sqlite`): `PlainpostCoreTestSupport`'s bootstrap calls it (decision 5). DEBUG only.
    public static func installTestReaderFactory(_ factory: @escaping @Sendable (_ dataDirectory: URL) throws -> TestReader) {
        TestCoreReaders.install(factory)
    }

    /// Registers the factory that opens a writer core on a test core directory for one definitions write (P6-u3):
    /// a test store with no installed writer writes its definitions through it, as the apps write through theirs.
    /// The core is closed after the write, so a test that opens its own writer core on the directory later finds
    /// the writer lock free. DEBUG only.
    public static func installTestWriterFactory(_ factory: @escaping @Sendable (_ dataDirectory: URL) throws -> TestReader) {
        TestCoreWriters.install(factory)
    }

    /// Whether the test reader core of the core file at `path` is open now.
    public static func testReaderIsOpen(forCoreFile path: String) -> Bool { TestCoreReaders.opens(forCoreFile: path) != nil }

    /// How many reader cores the test bootstrap opened for the core file at `path` since a store last attached
    /// it with none open (one while stores keep attaching it); nil while none is open.
    public static func testReaderOpens(forCoreFile path: String) -> Int? { TestCoreReaders.opens(forCoreFile: path) }
}

/// The test bootstrap's reader cores (decision 5, DEBUG under XCTest): one per test core file, opened on its
/// first read and closed once no store attaches the file any more. Each store's attach holds a `Lease` on its
/// file (`SQLiteMailStore.ResolvedCoreStore`), so a suite keeps a handful open, never one per test.
enum TestCoreReaders {
    private static let lock = NSLock()
    nonisolated(unsafe) private static var factory: (@Sendable (URL) throws -> CoreMailStoreReaders.TestReader)?
    nonisolated(unsafe) private static var entries: [String: Entry] = [:]
    nonisolated(unsafe) private static var suspendedValue = false

    private struct Entry {
        var leases: Int
        var opened: CoreMailStoreReaders.TestReader?
        var opens = 0
    }

    /// A store's hold on its core file's test reader: the reader closes when the last one goes.
    final class Lease: @unchecked Sendable {
        let key: String
        init(key: String) { self.key = key }
        deinit { TestCoreReaders.release(key) }
    }

    /// The bootstrap class `PlainpostCoreTestSupport` defines, which links the bridge.
    static let bootstrapClassName = "PlainpostCoreTestReaderBootstrap"

    static func install(_ factory: @escaping @Sendable (URL) throws -> CoreMailStoreReaders.TestReader) {
        lock.withLock { self.factory = factory }
    }

    /// Asks the bootstrap to install its factory, if this process links it. Looked up on every test store's
    /// init until it is found: an app-hosted test bundle loads after its host made its first stores.
    static func bootstrapIfLinked() {
        if lock.withLock({ factory != nil }) { return }
        guard let bootstrap = NSClassFromString(bootstrapClassName) as? CoreTestReaderBootstrapping.Type else { return }
        bootstrap.install()
    }

    /// A hold on the test reader of the core file at `path`, for a store attaching it.
    static func lease(forCoreFile path: String) -> Lease {
        let key = CoreFileKeys.key(path)
        lock.withLock { entries[key, default: Entry(leases: 0, opened: nil)].leases += 1 }
        return Lease(key: key)
    }

    private static func release(_ key: String) {
        let closing: CoreMailStoreReaders.TestReader? = lock.withLock {
            guard var entry = entries[key] else { return nil }
            entry.leases -= 1
            guard entry.leases <= 0 else {
                entries[key] = entry
                return nil
            }
            entries[key] = nil
            return entry.opened
        }
        closing?.close()
    }

    /// The reader core for the core file at `path`, opened on first use: nil when no store attaching the file
    /// lives, no factory is installed, readers are suspended, or the file isn't a `core-mail.sqlite` (a core
    /// opens only that name in its directory).
    static func reader(forCoreFile path: String) throws -> (any CoreMailStoreReading)? {
        let key = CoreFileKeys.key(path)
        let found: (opened: (any CoreMailStoreReading)?, factory: (@Sendable (URL) throws -> CoreMailStoreReaders.TestReader)?)
        found = lock.withLock {
            guard !suspendedValue, let entry = entries[key] else { return (nil, nil) }
            if let opened = entry.opened { return (opened.reader, nil) }
            return (nil, factory)
        }
        if let opened = found.opened { return opened }
        let url = URL(fileURLWithPath: key)
        guard let factory = found.factory, url.lastPathComponent == "core-mail.sqlite" else { return nil }
        let made = try factory(url.deletingLastPathComponent())
        // Kept unless another read opened one meanwhile (that one answers) or the last store went (none does).
        let (answer, keptMade): ((any CoreMailStoreReading)?, Bool) = lock.withLock {
            guard var entry = entries[key] else { return (nil, false) }
            if let opened = entry.opened { return (opened.reader, false) }
            entry.opened = made
            entry.opens += 1
            entries[key] = entry
            return (made.reader, true)
        }
        if !keptMade { made.close() }
        return answer
    }

    /// How many readers opened for the file's current entry; nil while none is open.
    static func opens(forCoreFile path: String) -> Int? {
        let key = CoreFileKeys.key(path)
        return lock.withLock { entries[key].flatMap { $0.opened == nil ? nil : $0.opens } }
    }

    /// Tests of the boundary itself: while on, no test reader answers, as in a target without the bootstrap.
    static var suspended: Bool {
        get { lock.withLock { suspendedValue } }
        set { lock.withLock { suspendedValue = newValue } }
    }
}
#endif

#if DEBUG
/// The test bootstrap's writer cores for definitions writes (P6-u3, DEBUG under XCTest): one opened per write on a
/// test store's core directory and closed after it, one at a time in the process (the writer lock is per directory).
enum TestCoreWriters {
    private static let lock = NSLock()
    private static let writing = NSRecursiveLock()
    nonisolated(unsafe) private static var factory: (@Sendable (URL) throws -> CoreMailStoreReaders.TestReader)?

    static func install(_ factory: @escaping @Sendable (URL) throws -> CoreMailStoreReaders.TestReader) {
        lock.withLock { self.factory = factory }
    }

    static var isInstalled: Bool {
        TestCoreReaders.bootstrapIfLinked()
        return lock.withLock { factory != nil }
    }

    /// `body` with a writer core's call transport on the core file at `path`; nil without a factory, or for a file
    /// that isn't a `core-mail.sqlite`.
    static func withWriter<T>(forCoreFile path: String, _ body: (@escaping @Sendable (Data) throws -> Data) throws -> T) throws -> T? {
        TestCoreReaders.bootstrapIfLinked()
        guard let factory = lock.withLock({ factory }) else { return nil }
        let url = URL(fileURLWithPath: CoreFileKeys.key(path))
        guard url.lastPathComponent == "core-mail.sqlite" else { return nil }
        return try writing.withLock {
            let writer = try factory(url.deletingLastPathComponent())
            defer { writer.close() }
            let reader = writer.reader
            return try body { try reader.callRaw($0) }
        }
    }
}
#endif
