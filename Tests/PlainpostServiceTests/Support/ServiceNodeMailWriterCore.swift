import Foundation
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostDB
import PlainpostNodeSeeding
import PlainpostProtocolTypes

/// The service's Node mail writer for a composition test (R4 M6): a writer core in `Core/` beside
/// the test's database, opened before the app DB as the service opens it, and
/// `CoreNodeMirrorStore` on it, as `PlainpostServiceComposition` makes `nodeMailWriter`. The test's
/// store attaches the core's file as its seeding store (`CoreStoreSeeding`), so fixtures still seed
/// through it.
final class ServiceNodeMailWriterCore: @unchecked Sendable {
    let core: PlainpostCore
    let corePath: String

    init(besideDatabase databaseURL: URL) throws {
        let coreFile = SQLiteMailStore.coreStoreURL(besideDatabase: databaseURL)
        try FileManager.default.createDirectory(at: coreFile.deletingLastPathComponent(), withIntermediateDirectories: true)
        core = try PlainpostCore(configuration: .init(dataDirectory: coreFile.deletingLastPathComponent(), role: .writer, debugHooks: true))
        corePath = coreFile.path
        // The core creates its file on its first store op; this one writes nothing.
        let response = try core.callRaw(Data(#"{"request":{"kind":"ApplyMirrorBatch","ops":[{"kind":"ScheduleMirrorAuditRetry","accountID":"-","nodeMessageIDs":["-"],"at":0}]}}"#.utf8))
        guard String(decoding: response, as: UTF8.self).contains(#""ok":true"#) else {
            core.close()
            throw NSError(domain: "ServiceNodeMailWriterCore", code: 1,
                          userInfo: [NSLocalizedDescriptionKey: String(decoding: response, as: UTF8.self)])
        }
    }

    /// The app DB at `databaseURL`, attaching this core's file.
    func openStore(at databaseURL: URL) throws -> SQLiteMailStore {
        let store = try SQLiteMailStore(path: databaseURL.path, coreStore: .file(corePath))
        try store.migrate()
        return store
    }

    func writer(for store: SQLiteMailStore) -> CoreNodeMirrorStore {
        CoreNodeMirrorStore(core: core, appStore: store)
    }

    func close() { core.close() }
}
