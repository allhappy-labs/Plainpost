#if DEBUG
import Foundation
import PlainpostCoreBridge
import PlainpostDB
import PlainpostProtocolTypes

/// Every test store reads the moved tables through a real reader core (phase 5 plan, decision 5; P5-r0b), so
/// the suites prove the path release builds ship: there is no Swift SQL behind a core read to fall back on.
///
/// PlainpostDB can't link the core's bridge (A8), so it finds this class by name: under XCTest its DEBUG store
/// init looks up `PlainpostCoreTestReaderBootstrap` (`NSClassFromString`) and calls `install`, which registers a
/// factory opening a reader core on a test store's core directory (`<database>.core/`) at its first read. The
/// reader closes once no store attaches that file. A test target that reads mail depends on this target; one
/// that doesn't fails with `CoreReadBoundaryError.noCoreReader`, never silently on SQL.
@objc(PlainpostCoreTestReaderBootstrap)
public final class PlainpostCoreTestReaderBootstrap: NSObject, CoreTestReaderBootstrapping {
    public static func install() {
        CoreMailStoreReaders.installTestReaderFactory { dataDirectory in
            // A reader answers no host requests: no SecretStore port, nothing to sign in. The platform's reply bound
            // (issue 91: 32 MiB on the iPhone), so a test store's reads are refused where the phone's would be.
            let core = try PlainpostCore(configuration: .init(
                dataDirectory: dataDirectory, role: .reader, maxReplyBytes: PlainpostCoreRuntime.platformMaxReplyBytes
            ))
            return CoreMailStoreReaders.TestReader(reader: TestReaderCore(core: core), close: { core.close() })
        }
        // A test store's definitions writes (P6-u3): a writer core per write, closed after it.
        CoreMailStoreReaders.installTestWriterFactory { dataDirectory in
            let core = try PlainpostCore(configuration: .init(
                dataDirectory: dataDirectory, role: .writer, maxReplyBytes: PlainpostCoreRuntime.platformMaxReplyBytes
            ))
            return CoreMailStoreReaders.TestReader(reader: TestReaderCore(core: core), close: { core.close() })
        }
    }
}

/// A test reader core's two transports, as the apps' readers have them.
private struct TestReaderCore: CoreMailStoreReading {
    let core: PlainpostCore

    func callRaw(_ request: Data) throws -> Data {
        try core.callRaw(request)
    }

    func submitRaw(_ request: Data) async throws -> CoreAPIV1.ResponseEnvelope {
        try await core.submitRaw(request)
    }

    func submitRawJSON(_ request: Data) async throws -> CoreRawResponse {
        CoreRawResponse(data: try await core.submitRawEvent(request), form: .callResultEvent)
    }
}
#endif
