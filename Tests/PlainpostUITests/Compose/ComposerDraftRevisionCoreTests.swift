import Foundation
import GRDB
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
@testable import PlainpostDB
import PlainpostProtocolTypes
import PlainpostRuntimeTestSupport
import PlainpostSecrets
import PlainpostTestSupport
@testable import PlainpostUI
import XCTest

/// The composer's saves name the draft's revision (#37) through a real writer core, as both apps save: the Mac's
/// composer (`AccountComposerDraftHandler`, the service's core over XPC) and the iPhone's device-wide one
/// (`SelectedDirectComposerDraftHandler`, its own core). A save by anyone else since (another window, Ask Mail, the
/// CLI) is a conflict the composer shows, never overwritten; keep my version moves the draft's server base.
@MainActor
final class ComposerDraftRevisionCoreTests: XCTestCase {
    private static let accountID = AccountID("acc_revision_core")
    private static let email = "revision@example.test"

    private var core: PlainpostCore!
    private var databaseURL: URL!
    private var coreFile: URL!
    private var savedLastFrom: String?

    override func setUp() async throws {
        savedLastFrom = UserDefaults.standard.string(forKey: ComposerFromAccountPreference.key)
        UserDefaults.standard.removeObject(forKey: ComposerFromAccountPreference.key)
        databaseURL = SQLiteTestFiles.databaseURL("draft-revision-core")
        let directory = PlainpostCoreRuntime.dataDirectory(besideDatabase: databaseURL)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        PlainpostCoreRuntime.startForTesting()
        core = try PlainpostCore(configuration: .init(dataDirectory: directory, role: .writer, debugHooks: true))
        CoreMailStoreWriter.install(on: core)
        coreFile = CoreMailStoreWriter.coreFile(inDirectory: directory)
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        let account = Account(id: Self.accountID, displayName: "Revision", email: EmailAddress(Self.email),
                              imapHost: "imap.example.test", smtpHost: "smtp.example.test")
        try store.cacheAccountSetup(
            account: account,
            inbox: Mailbox(id: MailboxID("mbx_acc_revision_core_inbox"), accountID: account.id, name: "INBOX",
                           path: "INBOX", specialUse: "\\Inbox"),
            source: try AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                                          logicalMailboxID: nil, providerIdentity: nil, generation: 1))
        XCTAssertNotNil(store.coreMailWriter)
    }

    override func tearDown() async throws {
        UserDefaults.standard.set(savedLastFrom, forKey: ComposerFromAccountPreference.key)
        if let core {
            CoreMailStoreWriter.uninstall(from: core)
            core.close()
        }
        if let databaseURL { try? FileManager.default.removeItem(at: databaseURL) }
    }

    /// The Mac's runtime: no selected account and no iOS runtime dependencies.
    private func macRuntime() throws -> PlainpostAppRuntime {
        try PlainpostAppRuntime(
            configuration: PlainpostAppRuntimeConfiguration(databaseURL: databaseURL, serviceClient: RuntimeServiceClientFake()),
            notificationScheduler: NoopLocalNotificationScheduler())
    }

    /// The iPhone's device-wide runtime: Direct runtime dependencies and no selected account.
    private func deviceWideRuntime() throws -> PlainpostAppRuntime {
        try PlainpostAppRuntime(
            configuration: PlainpostAppRuntimeConfiguration(
                databaseURL: databaseURL, runtimeDependencies: InMemoryAppRuntimeDependencies(credentials: InMemoryCredentialVault())),
            notificationScheduler: NoopLocalNotificationScheduler())
    }

    private func store() throws -> SQLiteMailStore { try SQLiteMailStore(path: databaseURL.path) }

    /// The draft's core revision columns.
    private func revisions(_ draftID: String) throws -> (revision: Int64, base: Int64)? {
        var configuration = Configuration()
        configuration.readonly = true
        let queue = try DatabaseQueue(path: coreFile.path, configuration: configuration)
        return try queue.read { database in
            try Row.fetchOne(database, sql: "SELECT revision, base_revision FROM drafts WHERE id = ?", arguments: [draftID])
                .map { ($0["revision"], $0["base_revision"]) }
        }
    }

    /// Ask Mail (or another window) saves the draft the composer has open.
    private func saveElsewhere(_ draftID: String, body: String) throws {
        let store = try store()
        let draft = try store.draft(id: DraftID(draftID)).applying(DraftPatch(bodyPlain: body))
        _ = try XCTUnwrap(store.coreMailWriter).saveDraft(draft, expectedHash: nil)
    }

    private func composer(_ runtime: PlainpostAppRuntime) -> ComposerViewModel {
        let composer = runtime.makeComposerViewModel()
        composer.prepareNewMessage()
        composer.to = "friend@example.test"
        composer.subject = "Plans"
        return composer
    }

    func testTheMacComposerSeesASaveFromElsewhereAsAConflict() async throws {
        let runtime = try macRuntime()
        defer { Task { await runtime.shutdown() } }
        try await assertASaveFromElsewhereIsAConflict(composer(runtime))
    }

    func testTheDeviceWideComposerSeesASaveFromElsewhereAsAConflict() async throws {
        let runtime = try deviceWideRuntime()
        defer { Task { await runtime.shutdown() } }
        try await assertASaveFromElsewhereIsAConflict(composer(runtime))
    }

    private func assertASaveFromElsewhereIsAConflict(
        _ composer: ComposerViewModel, file: StaticString = #filePath, line: UInt = #line
    ) async throws {
        composer.bodyMarkdown = "First"
        try await composer.saveDraft()
        let draftID = try XCTUnwrap(composer.lastDraftID, file: file, line: line)
        XCTAssertEqual(try revisions(draftID)?.revision, 1, file: file, line: line)
        composer.bodyMarkdown = "Second"
        try await composer.saveDraft()
        XCTAssertEqual(try revisions(draftID)?.revision, 2, "the composer's own saves follow on", file: file, line: line)

        try saveElsewhere(draftID, body: "Ask Mail's")
        composer.bodyMarkdown = "Mine"
        do {
            try await composer.saveDraft()
            XCTFail("the save over another writer's succeeded", file: file, line: line)
        } catch let conflict as DraftRevisionConflict {
            XCTAssertEqual(conflict, DraftRevisionConflict(location: .local, current: 3), file: file, line: line)
        }
        XCTAssertEqual(composer.draftConflict?.conflict.location, .local, file: file, line: line)
        XCTAssertEqual(composer.statusMessage, "This draft changed in another window.", file: file, line: line)
        XCTAssertEqual(try store().draft(id: DraftID(draftID)).bodyPlain, "Ask Mail's", "nothing overwritten",
                       file: file, line: line)
        XCTAssertTrue(composer.canKeepMyDraftVersion, "the core-backed handler can keep mine", file: file, line: line)
        XCTAssertEqual(composer.draftConflict?.choices(canKeepMine: composer.canKeepMyDraftVersion), [.keepBoth],
                       file: file, line: line)

        await composer.resolveDraftConflict(.keepBoth)
        XCTAssertNil(composer.draftConflict, file: file, line: line)
        let kept = try XCTUnwrap(composer.lastDraftID, file: file, line: line)
        XCTAssertNotEqual(kept, draftID, file: file, line: line)
        XCTAssertEqual(try store().draft(id: DraftID(kept)).bodyPlain, "Mine", file: file, line: line)
        XCTAssertEqual(try store().draft(id: DraftID(draftID)).bodyPlain, "Ask Mail's", file: file, line: line)
        composer.bodyMarkdown = "Mine, again"
        try await composer.saveDraft()
        XCTAssertEqual(try revisions(kept)?.revision, 2, "the new draft's saves check its own revision",
                       file: file, line: line)
    }

    func testTheMacHandlerKeepsMyVersionOverTheConflictsRevision() async throws {
        let runtime = try macRuntime()
        defer { Task { await runtime.shutdown() } }
        try await assertKeepMineMovesTheServerBase(composer(runtime))
    }

    func testTheDeviceWideHandlerKeepsMyVersionOverTheConflictsRevision() async throws {
        let runtime = try deviceWideRuntime()
        defer { Task { await runtime.shutdown() } }
        try await assertKeepMineMovesTheServerBase(composer(runtime))
    }

    /// A server or Node conflict's keep mine (those reach compose once its saves go to the server): the composer's
    /// version is saved with the draft's base at the conflict's revision, and its next save follows on from it.
    private func assertKeepMineMovesTheServerBase(
        _ composer: ComposerViewModel, file: StaticString = #filePath, line: UInt = #line
    ) async throws {
        composer.bodyMarkdown = "First"
        try await composer.saveDraft()
        let draftID = try XCTUnwrap(composer.lastDraftID, file: file, line: line)
        let resolver = try XCTUnwrap(composer.composer as? any ComposerDraftConflictResolving, file: file, line: line)

        let kept = try await resolver.keepMyVersion(input: composer.input, draftID: draftID, over: 7)
        XCTAssertEqual(kept.id.rawValue, draftID, file: file, line: line)
        let after = try XCTUnwrap(try revisions(draftID), file: file, line: line)
        XCTAssertEqual(after.base, 7, "its next server save replaces revision 7, and only that", file: file, line: line)

        try saveElsewhere(draftID, body: "Elsewhere")
        composer.bodyMarkdown = "Mine"
        do {
            try await composer.saveDraft()
            XCTFail("the save after keep mine didn't check its revision", file: file, line: line)
        } catch let conflict as DraftRevisionConflict {
            XCTAssertEqual(conflict.location, .local, file: file, line: line)
        }
    }

    func testTheMacRestoredDraftsFirstSaveIsChecked() async throws {
        let runtime = try macRuntime()
        defer { Task { await runtime.shutdown() } }
        try await assertARestoredDraftsFirstSaveIsChecked(runtime)
    }

    func testTheDeviceWideRestoredDraftsFirstSaveIsChecked() async throws {
        let runtime = try deviceWideRuntime()
        defer { Task { await runtime.shutdown() } }
        try await assertARestoredDraftsFirstSaveIsChecked(runtime)
    }

    /// #77: a draft reopened in a new composer names the revision the Drafts read gave as its first save's base, so
    /// a save elsewhere since is a conflict offering Keep my version, and reopening it again saves.
    private func assertARestoredDraftsFirstSaveIsChecked(
        _ runtime: PlainpostAppRuntime, file: StaticString = #filePath, line: UInt = #line
    ) async throws {
        let first = composer(runtime)
        first.bodyMarkdown = "First"
        try await first.saveDraft()
        let draftID = try XCTUnwrap(first.lastDraftID, file: file, line: line)
        XCTAssertEqual(try store().draftRevision(id: DraftID(draftID)), 1, "the store names the draft's revision",
                       file: file, line: line)

        func reopen() throws -> ComposerViewModel {
            let reopened = runtime.makeComposerViewModel()
            reopened.prepareNewMessage()
            reopened.restore(from: ComposerRestoreSnapshot(
                savedDraft: try store().draft(id: DraftID(draftID)), sourceMessageID: nil))
            XCTAssertEqual(reopened.lastDraftID, draftID, file: file, line: line)
            return reopened
        }

        let second = try reopen()
        try saveElsewhere(draftID, body: "Ask Mail's")
        second.bodyMarkdown = "Mine"
        do {
            try await second.saveDraft()
            XCTFail("the restored draft's first save over another writer's succeeded", file: file, line: line)
        } catch let conflict as DraftRevisionConflict {
            XCTAssertEqual(conflict, DraftRevisionConflict(location: .local, current: 2), file: file, line: line)
        }
        XCTAssertEqual(second.draftConflict?.conflict.location, .local, file: file, line: line)
        XCTAssertTrue(second.canKeepMyDraftVersion, "keep my version is offered", file: file, line: line)
        XCTAssertEqual(try store().draft(id: DraftID(draftID)).bodyPlain, "Ask Mail's", "nothing overwritten",
                       file: file, line: line)

        let third = try reopen()
        third.bodyMarkdown = "Mine, reopened"
        try await third.saveDraft()
        XCTAssertEqual(try revisions(draftID)?.revision, 3, "reopened at the current revision, it saves",
                       file: file, line: line)
        third.bodyMarkdown = "And again"
        try await third.saveDraft()
        XCTAssertEqual(try revisions(draftID)?.revision, 4, "its own saves follow on", file: file, line: line)
    }
}
