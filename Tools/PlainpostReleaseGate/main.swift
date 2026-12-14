import Foundation
import GRDB
import PlainpostCore
@testable import PlainpostDB
import PlainpostProtocolTypes

// P6-f's Release gate (phase 6 plan, decision 8): the app-DB code as a release build compiles it (no `DEBUG`), over
// the legacy app DBs `StoreSplitLegacyDatabaseTests` builds (releases v46 to v107, R4-F2) and exports when
// `PLAINPOST_RELEASE_GATE_FIXTURES` names a directory. A release build has no way to build them itself
// (`migrateForTesting` is DEBUG-only), so the DEBUG test run makes them and this checks them:
//
//   PLAINPOST_RELEASE_GATE_FIXTURES=<dir> swift test --filter StoreSplitLegacyDatabaseTests
//   swift build -c release -Xswiftc -enable-testing --product PlainpostReleaseGate
//   .build/release/PlainpostReleaseGate <dir>
//
// For each release's DB, on a copy: the release `migrate(splitsStore: true)` upgrades it and splits it (ImportPending
// and v109 on their scoped attach), every row the DEBUG upgrade kept arrives in the core file, and no app-DB
// connection has the core attached afterwards. Then a launch of the split store (a writer store and a reader store,
// the Mac service and app): `migrate()` with the search schema's `prepareDatabase`, no attach, the core's search
// tables intact, and the static reads inside an app-DB transaction (`coreReads(attachedTo:)`, the source fence) find
// the process's core reader with no attach. Exit status 0 when every check held.

#if DEBUG
FileHandle.standardError.write(Data("PlainpostReleaseGate checks release code: build it with -c release\n".utf8))
exit(2)
#else
struct GateFailure: Error, CustomStringConvertible {
    let description: String
}

nonisolated(unsafe) var failures: [String] = []

func check(_ condition: @autoclosure () throws -> Bool, _ message: @autoclosure () -> String) {
    do {
        if try !condition() { failures.append(message()) }
    } catch {
        failures.append("\(message()): \(error)")
    }
}

/// The schemas a store's connections have, reader and writer.
func schemas(_ store: SQLiteMailStore) throws -> (reader: [String], writer: [String]) {
    let sql = "SELECT name FROM pragma_database_list WHERE name <> 'temp' ORDER BY seq"
    return (
        try store.databasePool.read { try String.fetchAll($0, sql: sql) },
        try store.databasePool.write { try String.fetchAll($0, sql: sql) }
    )
}

/// A core reader that answers `MailSources` with one Direct account at generation 7, and counts its calls.
final class GateReader: CoreMailStoreReading, @unchecked Sendable {
    private let lock = NSLock()
    private var count = 0
    var calls: Int { lock.withLock { count } }

    func callRaw(_ request: Data) throws -> Data {
        lock.withLock { count += 1 }
        let envelope = try JSONDecoder().decode(CoreAPIV1.RequestEnvelope.self, from: request)
        guard case .mailSources = envelope.request else { throw GateFailure(description: "unexpected request") }
        let result = CoreAPIV1.Result.mailSourcesResult(.init(sources: [
            .init(accountID: "acct_gate", source: "direct", generation: 7),
        ]))
        return try JSONEncoder().encode(CoreAPIV1.ResponseEnvelope(ok: true, result: result))
    }

    func submitRaw(_ request: Data) async throws -> CoreAPIV1.ResponseEnvelope {
        try JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: callRaw(request))
    }
}

func checkRelease(_ fixture: URL, scratch: URL) throws {
    let release = fixture.lastPathComponent
    let manifest = try JSONDecoder().decode(
        [String: Int].self, from: Data(contentsOf: fixture.appendingPathComponent("expected.json"))
    )
    let directory = scratch.appendingPathComponent(release, isDirectory: true)
    let coreDirectory = directory.appendingPathComponent("Core", isDirectory: true)
    try FileManager.default.createDirectory(at: coreDirectory, withIntermediateDirectories: true)
    let appPath = directory.appendingPathComponent("Plainpost.sqlite").path
    let corePath = coreDirectory.appendingPathComponent("core-mail.sqlite").path
    try FileManager.default.copyItem(atPath: fixture.appendingPathComponent("Plainpost.sqlite").path, toPath: appPath)
    try FileManager.default.copyItem(atPath: fixture.appendingPathComponent("core-mail.sqlite").path, toPath: corePath)
    // The writer core has its file open while the apps migrate (it makes the file before the app DB opens): a
    // stand-in connection, idle, holds it open as a core would (its WAL index exists, as for every launch).
    let core = try DatabaseQueue(path: corePath)
    defer { try? core.close() }

    // The upgrade and the split, as the writer (the Mac service, the iPhone) runs them: `.automatic` finds the core
    // file beside the app DB, as the apps do.
    do {
        let writer = try SQLiteMailStore(path: appPath)
        check(writer.coreStorePath != nil, "\(release): the writer found its core file")
        try writer.migrate(splitsStore: true)
        let expected = manifest.values.reduce(0, +)
        if case .split(let imported) = writer.storeSplitOutcome {
            check(imported == expected, "\(release): imported \(imported) rows, expected \(expected)")
        } else {
            failures.append("\(release): split outcome \(writer.storeSplitOutcome)")
        }
        let attached = try schemas(writer)
        check(attached.reader == ["main"] && attached.writer == ["main"], "\(release): connections after the split \(attached)")
        try writer.databasePool.close()
    }
    try core.read { database in
        for (table, count) in manifest.sorted(by: { $0.key < $1.key }) {
            let found = try Int.fetchOne(database, sql: "SELECT count(*) FROM \"\(table)\"") ?? -1
            check(found == count, "\(release): core \(table) has \(found) rows, expected \(count)")
        }
    }

    // A launch of the split store: the writer's and a reader's `migrate()`, search's `prepareDatabase` included.
    let writer = try SQLiteMailStore(path: appPath)
    try writer.migrate(splitsStore: true)
    check(writer.storeSplitOutcome == .alreadySplit, "\(release): relaunch outcome \(writer.storeSplitOutcome)")
    let reader = try SQLiteMailStore(path: appPath, readOnly: true)
    check(try reader.storeSplitStatus() == .split, "\(release): the reader sees the split")
    try writer.databasePool.write { try SQLiteMailSearchSchema.prepareDatabase($0) }
    for store in [writer, reader] {
        let attached = try schemas(store)
        check(attached.reader == ["main"] && attached.writer == ["main"], "\(release): connections at launch \(attached)")
    }
    try core.read { database in
        let triggers = try Int.fetchOne(database, sql: """
            SELECT count(*) FROM sqlite_master WHERE type = 'trigger' AND tbl_name = 'mail_search_documents'
            """) ?? 0
        check(triggers == 3, "\(release): the core's search triggers (\(triggers))")
        check(try Int.fetchOne(database, sql: "SELECT count(*) FROM mail_search_documents") ==
              Int.fetchOne(database, sql: "SELECT count(*) FROM mail_search_fts"), "\(release): the core's search index")
    }

    // The static reads inside an app-DB transaction find the process's reader for the store's core file.
    let gateReader = GateReader()
    CoreMailStoreReaders.install(gateReader, forCoreFile: URL(fileURLWithPath: corePath))
    defer { CoreMailStoreReaders.uninstall(forCoreFile: URL(fileURLWithPath: corePath)) }
    let generation = try writer.databasePool.write { database in
        try SQLiteMailStore.sourceFence(database).generation(accountID: AccountID("acct_gate"))
    }
    check(generation == 7, "\(release): the source fence read \(String(describing: generation))")
    let readerGeneration = try reader.databasePool.read { database in
        try SQLiteMailStore.coreReads(attachedTo: database).mailSourceRow(accountID: AccountID("acct_gate"))?.generation
    }
    check(readerGeneration.map(Int64.init) == 7, "\(release): a reader connection's core read \(String(describing: readerGeneration))")
    check(gateReader.calls == 2, "\(release): core reads \(gateReader.calls)")
    try reader.databasePool.close()
    try writer.databasePool.close()
}

let arguments = CommandLine.arguments
guard arguments.count == 2 else {
    FileHandle.standardError.write(Data("usage: PlainpostReleaseGate <fixtures directory>\n".utf8))
    exit(2)
}
let fixtures = URL(fileURLWithPath: arguments[1], isDirectory: true)
let releases = try FileManager.default.contentsOfDirectory(at: fixtures, includingPropertiesForKeys: nil)
    .filter { $0.hasDirectoryPath }
    .sorted { $0.lastPathComponent < $1.lastPathComponent }
let scratch = FileManager.default.temporaryDirectory.appendingPathComponent("plainpost-release-gate-\(UUID().uuidString)")
defer { try? FileManager.default.removeItem(at: scratch) }
if releases.isEmpty { failures.append("no fixtures in \(fixtures.path)") }
for release in releases {
    do {
        try checkRelease(release, scratch: scratch)
        print("checked \(release.lastPathComponent)")
    } catch {
        failures.append("\(release.lastPathComponent): \(error)")
    }
}
if failures.isEmpty {
    print("PlainpostReleaseGate: \(releases.count) legacy DBs upgraded, split and relaunched in release; 0 failures")
} else {
    for failure in failures { print("FAIL \(failure)") }
    print("PlainpostReleaseGate: \(failures.count) failures")
    try? FileManager.default.removeItem(at: scratch)
    exit(1)
}
#endif
