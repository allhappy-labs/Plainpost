import Foundation
import GRDB
import PlainpostProtocolTypes

/// A core this process reads the moved tables through (phase 5 plan, decision 5; P5-r0b): the read twin of
/// `CoreMailStoreWriting`. Every read of a table the core owns goes to the core installed for the store's core
/// file (`CoreMailStoreReaders`), as `CoreReadClient` requests; there is no GRDB fallback.
///
/// PlainpostDB doesn't link the core's bridge (Spec A8): the process that opened the core installs it. The
/// iPhone installs its writer core, the Mac app its reader core, the Mac service its writer core, the CLI a
/// reader core of its own, the DEBUG seeded Mac app the core it opened, and tests (under XCTest) a reader core
/// per test core directory (`PlainpostCoreTestSupport`). `PlainpostCore` answers both requirements as they are.
public protocol CoreMailStoreReading: Sendable {
    /// `pp_core_call`: a core-api-v1 request envelope in, its response envelope out, synchronously. Reads are
    /// local and bounded, so a call never waits on the network.
    func callRaw(_ request: Data) throws -> Data
    /// `pp_core_submit`: the same request, answered by the core's `CallResult`. Cancelling the calling task ends
    /// the wait with `CancellationError` and cancels the read in the core (`CancelSubmit`; decision 3), so a long
    /// read (search) never holds the core after its caller gave up.
    func submitRaw(_ request: Data) async throws -> CoreAPIV1.ResponseEnvelope
    /// `submitRaw` answered as JSON, undecoded, for a caller with its own decoder (search's page, P5-S2c): the
    /// response envelope, or the bridge's CallResult event carrying it. Cancellation is `submitRaw`'s.
    func submitRawJSON(_ request: Data) async throws -> CoreRawResponse
}

extension CoreMailStoreReading {
    /// A reader with no raw transport re-encodes its decoded response.
    public func submitRawJSON(_ request: Data) async throws -> CoreRawResponse {
        CoreRawResponse(data: try JSONEncoder().encode(await submitRaw(request)), form: .envelope)
    }
}

/// A response's JSON as a transport got it (P5-S2c).
public struct CoreRawResponse: Sendable {
    public enum Form: Sendable {
        /// The response envelope itself (`pp_core_call`'s answer).
        case envelope
        /// The CallResult event that carries it (`pp_core_submit`'s answer through the bridge):
        /// `{"seq":…,"event":{"kind":"CallResult","callID":…,"response":{…}}}`.
        case callResultEvent
    }

    public let data: Data
    public let form: Form

    public init(data: Data, form: Form) {
        self.data = data
        self.form = form
    }
}

/// A reader with only a call transport (a raw `pp_core_call` round trip, a test's scripted core): a submit
/// runs the same call, after checking its task wasn't cancelled.
public struct CoreCallReader: CoreMailStoreReading {
    public let transport: @Sendable (Data) throws -> Data

    public init(_ transport: @escaping @Sendable (Data) throws -> Data) {
        self.transport = transport
    }

    public func callRaw(_ request: Data) throws -> Data {
        try transport(request)
    }

    public func submitRaw(_ request: Data) async throws -> CoreAPIV1.ResponseEnvelope {
        try Task.checkCancellation()
        let raw = try transport(request)
        do {
            return try JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: raw)
        } catch {
            throw CoreReadClient.ReadError.undecodable(String(describing: error))
        }
    }

    public func submitRawJSON(_ request: Data) async throws -> CoreRawResponse {
        try Task.checkCancellation()
        return CoreRawResponse(data: try transport(request), form: .envelope)
    }
}

/// A read of a table the core owns with no core to answer it (decision 5): the store attaches no core file, or
/// the process installed no reader for it. It throws in every build, never falling back to SQL, so a host or a
/// test target that misses its install fails loudly.
public enum CoreReadBoundaryError: Error, Equatable, Sendable, CustomStringConvertible {
    /// `function` reads mail the core owns, and no reader is installed for this store's core file.
    case noCoreReader(function: String)

    public var description: String {
        switch self {
        case .noCoreReader(let function):
            return "\(function) reads mail the core owns, and no core reader is installed for this store"
        }
    }
}

extension SQLiteMailStore {
    /// The reader for this store's core file: the process's install, or (DEBUG, under XCTest) the test
    /// bootstrap's reader core for the file (`CoreMailStoreReaders.reader(forCoreFile:)`). Nil without one, or
    /// when a test reader core didn't open (`coreReads()` throws why).
    public var coreMailReader: (any CoreMailStoreReading)? {
        guard let coreStorePath else { return nil }
        return try? CoreMailStoreReaders.reader(forCoreFile: coreStorePath)
    }

    /// The core's reads for this store (decision 5): every read of a moved table goes through it. Throws
    /// `CoreReadBoundaryError.noCoreReader` (naming `function`) when the store attaches no core file or no
    /// reader is installed for it, and a test reader core's open failure as it is.
    public func coreReads(_ function: String = #function) throws -> CoreReadClient {
        if let coreStorePath, let reader = try CoreMailStoreReaders.reader(forCoreFile: coreStorePath) {
            return CoreReadClient(reader: reader)
        }
        #if DEBUG
        // A test's unsplit store (`coreStore: .none`, the moved tables in `main`) reads through a reader the test
        // installed for its app DB file (the Node store tests' transplant), as `coreReads(attachedTo:)` does;
        // release has no such reader.
        if coreStorePath == nil, let installed = CoreMailStoreReaders.installedReader(forCoreFile: databasePool.path) {
            return CoreReadClient(reader: installed)
        }
        #endif
        throw CoreReadBoundaryError.noCoreReader(function: function)
    }
}

#if DEBUG
/// The test bootstrap PlainpostDB looks up under XCTest (decision 5): `PlainpostCoreTestSupport`'s
/// `@objc(PlainpostCoreTestReaderBootstrap)` class, which links the bridge. Its `install` registers the factory
/// that opens a reader core per test core directory (`CoreMailStoreReaders.installTestReaderFactory`). A test
/// target that reads mail depends on that target; one that doesn't fails with `noCoreReader`.
@objc public protocol CoreTestReaderBootstrapping {
    static func install()
}
#endif
