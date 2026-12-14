import Foundation
import GRDB
import XCTest
import PlainpostCoreBridge
@testable import PlainpostCoreNodeStore
@testable import PlainpostDB
import PlainpostProtocolTypes

/// Reset Mail Storage end to end on a real writer core in a temp dir (R4-F4), the shared `MailStorageReset` both
/// apps run (the iPhone in process, the Mac service for its app).
///
/// - A blocked split (`coreAlreadyLive`): an older app DB with mail of its own beside a core that has run. After the
///   reset the split proceeds into the new, empty core file (the app DB's moved tables imported), and what the old
///   core held comes back over it: a draft only the core had, and the core's newer copy of a draft both had.
/// - "Mail can't start": the core didn't open; it opens with a new file (`Configuration.resetStore`) over a split
///   app DB, and its drafts come back.
final class MailStorageResetTests: XCTestCase {
    private var root: URL!
    private var cores: [PlainpostCore] = []

    override func setUpWithError() throws {
        root = FileManager.default.temporaryDirectory.appendingPathComponent("mail-reset-\(UUID().uuidString.prefix(8))", isDirectory: true)
        try FileManager.default.createDirectory(at: coreDirectory, withIntermediateDirectories: true)
    }

    override func tearDown() {
        cores.forEach { $0.close() }
        cores = []
        if let root { try? FileManager.default.removeItem(at: root) }
        super.tearDown()
    }

    private var coreDirectory: URL { root.appendingPathComponent("Core", isDirectory: true) }
    private var databasePath: String { root.appendingPathComponent("p.sqlite").path }

    private func openCore(resetStore: Bool = false) throws -> PlainpostCore {
        let core = try PlainpostCore(configuration: .init(dataDirectory: coreDirectory, role: .writer, resetStore: resetStore))
        cores.append(core)
        return core
    }

    private func saveDraft(_ core: PlainpostCore, id: String, subject: String) throws {
        let draft = #"{"id":"\#(id)","accountID":"acc","from":"a@example.com","to":["b@example.com"],"subject":"\#(subject)","bodyPlain":"x","createdBy":"user","aiGenerated":false}"#
        let response = try core.callRaw(Data(#"{"request":{"kind":"SaveDraft","draft":\#(draft)}}"#.utf8))
        XCTAssertTrue(String(decoding: response, as: UTF8.self).contains(#""ok":true"#), String(decoding: response, as: UTF8.self))
    }

    private static func epoch(_ core: PlainpostCore) throws -> String {
        guard case .changesSinceResult(let result) = try core.call(.changesSince(.init(seq: 0, limit: 1))) else {
            throw XCTSkip("no ChangesSince answer")
        }
        return result.epoch
    }

    /// The app DB's own storage update, as each app runs it (a store of its own, splitting).
    private func finishStorageUpdate() throws {
        let store = try SQLiteMailStore(path: databasePath)
        try store.migrate(splitsStore: true)
        if case .blocked(let block) = store.storeSplitOutcome { throw block }
    }

    /// Rows of the core's file beside the app DB, on a read-only connection of the test's own (a production store
    /// attaches nothing since P6-f). `sql` names the core's tables as `core.<table>`.
    private func coreRows(_ sql: String) throws -> [String] {
        var configuration = Configuration()
        configuration.readonly = true
        let queue = try DatabaseQueue(path: coreDirectory.appendingPathComponent("core-mail.sqlite").path, configuration: configuration)
        defer { try? queue.close() }
        return try queue.read { try String.fetchAll($0, sql: sql.replacingOccurrences(of: "core.", with: "main.")) }
    }

    private func heldFiles() -> [URL] {
        SQLiteMailStore.coreStoreFilesAside(coreStorePath: coreDirectory.appendingPathComponent("core-mail.sqlite").path)
    }

    func testAResetLetsABlockedSplitProceedAndBringsTheCoresDraftsBack() async throws {
        // The core ran: a draft only it has, and a newer copy of one the older app DB has too.
        let core = try openCore()
        try saveDraft(core, id: "drf_core", subject: "Only in the core")
        try saveDraft(core, id: "drf_both", subject: "Newer, from the core")

        // An older app DB with mail of its own (restored from a backup), not split yet.
        let older = try SQLiteMailStore(path: databasePath, coreStore: .none)
        try older.migrate()
        try await older.databasePool.write { database in
            try database.execute(sql: """
                INSERT INTO accounts (id, display_name, email, imap_host, smtp_host) VALUES ('acc', 'A', 'a@example.com', 'imap', 'smtp');
                INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, smart_category, sent_at)
                    VALUES ('m1', 'acc', 'thr_1', 'c@example.com', 'Quarterly plans', 'p', 'primary', 100);
                INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind)
                    VALUES ('drf_both', '{"subject":"Older, from the app DB"}', 'acc', 'account');
                INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind)
                    VALUES ('drf_app', '{"subject":"Only in the app DB"}', 'acc', 'account');
                """)
        }
        try older.databasePool.close()

        // Try Again can't clear it: the core already ran on its file.
        XCTAssertThrowsError(try finishStorageUpdate()) { error in
            XCTAssertEqual(error as? StoreSplitBlock, .coreAlreadyLive(table: "core_changes"))
        }

        let outcome = try await MailStorageReset.run(
            core: core, openWithReset: { XCTFail("the core is open"); return core },
            finishStorageUpdate: finishStorageUpdate)
        XCTAssertFalse(outcome.carryOverPending)
        XCTAssertTrue(heldFiles().isEmpty, "the held file is gone once its content came over")

        let store = try SQLiteMailStore(path: databasePath)
        try store.migrate(splitsStore: true)
        XCTAssertEqual(try store.storeSplitStatus(), .split)
        XCTAssertFalse(store.coreStoreCarryOverPending)
        // The app DB's mail came across into the new file.
        XCTAssertEqual(try coreRows("SELECT id FROM core.messages ORDER BY id"), ["m1"])
        // Every draft is there; the core's newer copy won.
        XCTAssertEqual(try coreRows("SELECT id FROM core.drafts ORDER BY id"), ["drf_app", "drf_both", "drf_core"])
        let both = try XCTUnwrap(try coreRows("SELECT payload_json FROM core.drafts WHERE id = 'drf_both'").first)
        XCTAssertTrue(both.contains("Newer, from the core"), both)
    }

    func testAResetAtOpenStartsANewFileAndKeepsTheDrafts() async throws {
        let first = try openCore()
        try saveDraft(first, id: "drf_keep", subject: "Keep me")
        try finishStorageUpdate()
        let epoch = try Self.epoch(first)
        first.close()
        cores.removeAll()

        // The core didn't open (here: it simply isn't open); Reset Mail Storage opens it with a new file.
        var reopened: PlainpostCore?
        let outcome = try await MailStorageReset.run(
            core: nil, openWithReset: { let core = try self.openCore(resetStore: true); reopened = core; return core },
            finishStorageUpdate: finishStorageUpdate)
        XCTAssertFalse(outcome.carryOverPending)
        let core = try XCTUnwrap(reopened)
        XCTAssertNotEqual(try Self.epoch(core), epoch, "a new file")
        XCTAssertEqual(try coreRows("SELECT id FROM core.drafts"), ["drf_keep"])
        XCTAssertTrue(heldFiles().isEmpty)
    }

    /// A process that ended between the reset and its carry-over: the next start's carry-over brings it back.
    func testAHeldFileComesOverAtTheNextStart() async throws {
        let core = try openCore()
        try saveDraft(core, id: "drf_late", subject: "Late")
        try finishStorageUpdate()
        try await core.resetStore()
        XCTAssertEqual(heldFiles().count, 1)
        XCTAssertTrue(try SQLiteMailStore(path: databasePath).coreStoreCarryOverPending)
        XCTAssertEqual(try coreRows("SELECT id FROM core.drafts"), [])

        XCTAssertFalse(MailStorageReset.carryOverHeld(core: core))
        XCTAssertEqual(try coreRows("SELECT id FROM core.drafts"), ["drf_late"])
        XCTAssertFalse(try SQLiteMailStore(path: databasePath).coreStoreCarryOverPending)
    }
}
