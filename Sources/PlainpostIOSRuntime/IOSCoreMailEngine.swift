import Foundation
import os
import PlainpostAccounts
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostDB
import PlainpostProtocolTypes
import PlainpostUI

/// The iPhone's mail engine: its in-process writer core (phase 4 plan, P4-f1; spec A5), the
/// `DeviceMailEngine` the device-wide runtime drives. The engine itself is shared with the Mac
/// service (`CoreMailEngine`, PlainpostCoreNodeStore): the registry's app-DB mirror (the core keeps the accounts
/// itself, CR-6; and its rules, CR-9), the one event consumer and the change-log replay (consumer `ios-app`). The
/// phone adds only its scheduling: foreground and
/// pull-to-refresh passes, BGTasks (`RunFor`) and the scene-phase lifecycle.
///
/// Its replay posts each replay's `MailChangeSet` in process (client-runtime design §3.2 item 3; the replayer's
/// default, `MailStoreChangeSignal.post(_:)`), as the Mac app's follower does for the service's log.
///
/// One per process, like its core (`shared(core:)`); runtimes come and go and hand it their store.
///
/// The phone reads the moved tables through the same writer core (phase 5 plan, decision 5; P5-r0b):
/// `installReader(on:)` installs it for its file as soon as the core opens, before launch routing's first read
/// (`MobileLocalMailLaunchModel.startWriterCore`), and the engine installs it again.
public final class IOSCoreMailEngine: DeviceMailEngine, @unchecked Sendable {
    public let engine: CoreMailEngine
    public var core: PlainpostCore { engine.core }

    private static let instance = OSAllocatedUnfairLock<IOSCoreMailEngine?>(initialState: nil)

    /// The process's engine on its writer core: the first call makes it, later ones get it.
    public static func shared(core: PlainpostCore) -> IOSCoreMailEngine {
        instance.withLock { current in
            if let current, current.core === core { return current }
            let engine = IOSCoreMailEngine(core: core)
            current = engine
            return engine
        }
    }

    /// The engine `shared` made, if any.
    public static var current: IOSCoreMailEngine? { instance.withLock { $0 } }

    init(core: PlainpostCore) {
        engine = CoreMailEngine(core: core, consumer: "ios-app")
        // What the views follow (jobs late or failed, reminders, the calendar, the Node client's status): the
        // runtime hears it in process as the Mac app hears it from the service (`ServiceCoreEventForwarding`), a
        // sync's per-page states thinned out the same way (`CoreViewEventCoalescer`).
        let views = CoreViewEventCoalescer { CoreChangeSignal.post($0) }
        engine.observeEvents { views.handle($0) }
        Self.installReader(on: core)
    }

    /// The phone's reader of the moved tables: its writer core, for the core's own file, so every store
    /// attaching that file reads through it (`SQLiteMailStore.coreReads()`). Installed when the core opens and
    /// by the engine; installing the same core again changes nothing.
    public static func installReader(on core: PlainpostCore) {
        CoreMailStoreReader.install(on: core)
    }

    #if DEBUG
    /// UI fixtures (DEBUG): runs `seed` with the phone's writer core as the store writer of its file, so the writes
    /// the core owns (rules, splits and the other definitions: P6-u3) go through it, as the real app's do. The Mac's
    /// seeded store does the same around its seed (`PlainpostDebugSeededStore.seedThroughWriterCore`). The writer is
    /// removed afterwards, as the runtime installs its own (`CoreMailEngine`) when it starts.
    public static func seedingThroughWriter<T>(_ seed: () throws -> T) throws -> T {
        guard let core = PlainpostCoreRuntime.current else {
            throw PlainpostError.validationFailed("The UI fixture's writer core is not running.")
        }
        CoreMailStoreWriter.install(on: core)
        defer { CoreMailStoreWriter.uninstall(from: core) }
        return try seed()
    }

    /// App-hosted tests (DEBUG, under XCTest): the host app installs the test reader factory itself, a reader
    /// core per test store's core directory (`<database>.core/`), as `PlainpostCoreTestSupport`'s bootstrap does
    /// for the SwiftPM test bundles, with the phone's reply bound (`PlainpostCoreRuntime.platformMaxReplyBytes`). The
    /// app-hosted bundle can't link that target: it would bring a second copy of
    /// the Go core into the host's process.
    public static func installTestReaders() {
        CoreMailStoreReaders.installTestReaderFactory { dataDirectory in
            let core = try PlainpostCore(configuration: .init(
                dataDirectory: dataDirectory, role: .reader, maxReplyBytes: PlainpostCoreRuntime.platformMaxReplyBytes
            ))
            return CoreMailStoreReaders.TestReader(reader: CoreMailStoreReader(core: core), close: { core.close() })
        }
        // A test store's definitions writes (P6-u3): a writer core per write, closed after it.
        CoreMailStoreReaders.installTestWriterFactory { dataDirectory in
            let core = try PlainpostCore(configuration: .init(
                dataDirectory: dataDirectory, role: .writer, maxReplyBytes: PlainpostCoreRuntime.platformMaxReplyBytes
            ))
            return CoreMailStoreReaders.TestReader(reader: CoreMailStoreReader(core: core), close: { core.close() })
        }
    }
    #endif

    public var readTransport: CoreReadClient.Transport { engine.readTransport }

    // MARK: DeviceMailEngine

    public func prepare(store: SQLiteMailStore) async { await engine.prepare(store: store) }
    public func accountsChanged(store: SQLiteMailStore) { engine.accountsChanged(store: store) }

    public func syncNow(accountID: AccountID, background: Bool) async throws {
        try await engine.syncNow(accountID: accountID, background: background)
    }

    func catchUp() { engine.catchUp() }

    public func historicalSync(accountID: AccountID) async throws {
        try await engine.historicalSync(accountID: accountID)
    }

    public func runFor(deadline: Duration) async throws {
        try await engine.runFor(deadline: deadline)
    }

    /// The scene phase and the BGTask windows, as one state for the core (`DeviceMailLifecycleGate`).
    private let lifecycleGate = DeviceMailLifecycleGate()

    public func lifecycle(_ state: DeviceMailLifecycle) {
        lifecycleGate.scene(state, apply: send)
    }

    public func beginBackgroundWindow() {
        lifecycleGate.beginWindow(apply: send)
    }

    public func endBackgroundWindow() async {
        lifecycleGate.endWindow(apply: send)
        await settleCheckpoint()
    }

    public func settleCheckpoint() async {
        guard lifecycleGate.isAway else { return }
        // `lifecycle(.suspending)` already stopped the passes and returned at once (the gate sent it,
        // in order); this waits for them to stop. The user's sends and actions are never waited for.
        _ = try? await core.checkpoint(wait: Self.checkpointWait)
        // Opened again while it waited: the checkpoint may have landed after the resume.
        if !lifecycleGate.isAway { core.lifecycle(.foreground) }
    }

    /// How long the app waits for the core to stop as it leaves: iOS gives a few seconds.
    static let checkpointWait: Duration = .seconds(1)

    private func send(_ state: DeviceMailLifecycle) {
        switch state {
        case .foreground: core.lifecycle(.foreground)
        case .background: core.lifecycle(.background)
        case .suspending: core.lifecycle(.suspending)
        }
    }

    /// Account setup's IMAP check (`VerifyIMAP` with the typed credential): INBOX's highest UID.
    public func verifyIMAP(host: String, port: UInt16, username: String, authentication: MailAuthentication) async throws -> Int? {
        try await engine.verifyIMAP(host: host, port: port, username: username, authentication: authentication)
    }

    static func recordNewMail(_ entries: [CoreChangeEntry], in store: SQLiteMailStore) {
        CoreMailEngine.recordNewMail(entries, in: store)
    }
}
