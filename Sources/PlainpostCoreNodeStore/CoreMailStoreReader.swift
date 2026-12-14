import Foundation
import PlainpostCoreBridge
import PlainpostDB
import PlainpostProtocolTypes

/// `CoreMailStoreReading` on a core of this process (phase 5 plan, decision 5; P5-r0b), the read twin of
/// `CoreMailStoreWriter`: every store attaching the core's file reads the moved tables through it. A call is
/// `pp_core_call`; a submit is `pp_core_submit`, cancelled with its task (decision 3). A reader core and a
/// writer core answer reads alike (a writer's run on its read-only connections).
///
/// The hosts install it for their core once it opens: the iPhone's writer core (`IOSCoreMailEngine`), the
/// Mac app's reader core (`PlainpostAppCore`), the Mac service's writer core (`PlainpostServiceComposition`),
/// the CLI's own reader core (`plainpost`) and the DEBUG seeded Mac app's core.
public struct CoreMailStoreReader: CoreMailStoreReading {
    public let core: PlainpostCore

    public init(core: PlainpostCore) {
        self.core = core
    }

    public func callRaw(_ request: Data) throws -> Data {
        try core.callRaw(request)
    }

    public func submitRaw(_ request: Data) async throws -> CoreAPIV1.ResponseEnvelope {
        try await core.submitRaw(request)
    }

    public func submitRawJSON(_ request: Data) async throws -> CoreRawResponse {
        CoreRawResponse(data: try await core.submitRawEvent(request), form: .callResultEvent)
    }

    /// Installs a reader on `core` for its own file (`<data directory>/core-mail.sqlite`).
    public static func install(on core: PlainpostCore) {
        CoreMailStoreReaders.install(CoreMailStoreReader(core: core), forCoreFile: CoreMailStoreWriter.coreFile(of: core))
    }

    /// Removes the reader `install(on: core)` installed, and only that one: a reader another core installed for
    /// the same file since stays.
    public static func uninstall(from core: PlainpostCore) {
        CoreMailStoreReaders.uninstall(forCoreFile: CoreMailStoreWriter.coreFile(of: core)) { installed in
            (installed as? CoreMailStoreReader)?.core === core
        }
    }

    /// Whether the reader installed for `core`'s file is `core`'s own.
    public static func isInstalled(on core: PlainpostCore) -> Bool {
        let installed = CoreMailStoreReaders.installedReader(forCoreFile: CoreMailStoreWriter.coreFile(of: core).path)
        return (installed as? CoreMailStoreReader)?.core === core
    }
}
