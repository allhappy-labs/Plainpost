import Foundation
import PlainpostCore
import PlainpostCoreBridge
@testable import PlainpostDB
import PlainpostProtocolTypes
@testable import PlainpostUI
import XCTest

/// Scroll past the window (phase 3) against a real writer core, on macOS and the iOS simulator: a windowed account's
/// folder (`DebugSeedMailbox.olderMail`) read through `CoreInboxProjectionSource` ends at its edge with older mail
/// available; the list's `LoadOlderMail` goes to the core, which, with no Sync Node client to page from, records the
/// failure; the list reads its window again and shows the failed row, which a scroll leaves alone inside the
/// core's 30 s and a tap retries. Starred and an Unread only folder end at their views' edges the same way.
@MainActor
final class OlderMailCoreTests: XCTestCase {
    private var world: CoreStoreTestWorld?
    private var directory: URL?

    override func tearDown() async throws {
        world?.removeFiles()
        if let directory { try? FileManager.default.removeItem(at: directory) }
    }

    private static func message(
        _ id: String, sentAt: Double, isSeen: Bool = true, isFlagged: Bool = false
    ) -> CoreAPIV1.MailboxListMessage {
        .init(id: id, threadID: "t-\(id)", from: "a@x.test", subject: "S", preview: "preview of \(id)",
              smartCategory: "personal", smartPriority: "normal", smartRequiresAction: false, labels: [],
              isSeen: isSeen, isFlagged: isFlagged, mailboxPath: "Archive", isDeleted: false, sentAt: sentAt,
              accountID: "acct")
    }

    /// A store and source over the test world, its seed applied.
    private func seeded(_ seed: CoreAPIV1.DebugSeedMailbox) throws -> (CoreStoreTestWorld, CoreInboxProjectionSource) {
        let world = try CoreStoreTestWorld()
        self.world = world
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("older-mail-\(UUID().uuidString)")
        self.directory = directory
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        let store = try SQLiteMailStore(path: directory.appendingPathComponent("app.sqlite").path, coreStorePath: world.corePath)
        try store.migrate()
        _ = try world.core.coreCall(.debugSeedMailbox(seed))
        return (world, CoreInboxProjectionSource(store: store, core: world.client))
    }

    private static func submitting(_ core: PlainpostCore, recording queries: @escaping (CoreAPIV1.MailboxQuery) -> Void) -> OlderMailLoad {
        { query, force in
            queries(query)
            guard case .loadOlderMailResult(let result) = try await core.submit(.loadOlderMail(.init(query: query, force: force)))
            else { return nil }
            return result
        }
    }

    /// Device views page too: Starred of a windowed account waits at the view's edge (the window's floor) and its
    /// footer's load reaches the core with the Starred query, which records the failure (no Sync Node client).
    func testStarredOfAWindowedAccountEndsAtItsViewsEdge() async throws {
        let (world, source) = try seeded(.init(
            messages: [Self.message("s1", sentAt: 1_795_000_300, isFlagged: true),
                       Self.message("s2", sentAt: 1_795_000_200, isFlagged: true)],
            olderMail: [.init(accountID: "acct", cut: 1_795_000_250)]
        ))
        let model = FolderRowsModel()
        await model.loadStarred { account, cursor, limit in
            try source.starredRows(accountID: account, excludedPaths: [:], after: cursor, limit: limit)
        }
        XCTAssertEqual(model.rows.map(\.id), ["s1"], "s2 waits below the Starred view's edge")
        XCTAssertEqual(model.older?.state, .available)
        XCTAssertEqual(model.older?.query.list, .flagged)
        XCTAssertEqual(model.olderMailFooter(isOffline: false), .loading)

        var queries: [CoreAPIV1.MailboxQuery] = []
        await model.loadOlderMail(force: false, isOffline: false, using: Self.submitting(world.core) { queries.append($0) })
        XCTAssertEqual(queries.map(\.list), [.flagged])
        XCTAssertEqual(model.older?.state, .failed, "no Sync Node client to page from: the core records the view's failure")
        XCTAssertEqual(model.olderMailFooter(isOffline: false), .failed)
    }

    /// Unread only reaches the core: the folder read with unreadOnly answers its unread mail's edge, and the load
    /// carries the flag.
    func testUnreadOnlyFolderLoadsWithItsUnreadEdge() async throws {
        let (world, source) = try seeded(.init(
            messages: [Self.message("u1", sentAt: 1_795_000_300, isSeen: false),
                       Self.message("u2", sentAt: 1_795_000_200, isSeen: false)],
            olderMail: [.init(accountID: "acct", cut: 1_795_000_250)]
        ))
        let folder = MailFolderRef(accountID: AccountID("acct"), path: "Archive", name: "Archive")
        let model = FolderRowsModel()
        await model.load(folder, unreadOnly: true) { account, path, unreadOnly, cursor, limit in
            try source.folderRows(accountID: account, path: path, unreadOnly: unreadOnly, after: cursor, limit: limit)
        }
        XCTAssertEqual(model.rows.map(\.id), ["u1"], "u2 waits below the folder's unread edge")
        XCTAssertEqual(model.older?.state, .available)
        XCTAssertEqual(model.older?.query.unreadOnly, true)

        var queries: [CoreAPIV1.MailboxQuery] = []
        await model.loadOlderMail(force: false, isOffline: false, using: Self.submitting(world.core) { queries.append($0) })
        XCTAssertEqual(queries.map(\.unreadOnly), [true])
        XCTAssertEqual(model.older?.state, .failed)
    }

    func testAWindowedFolderEndsAtItsEdgeAndItsLoadReachesTheCore() async throws {
        let world = try CoreStoreTestWorld()
        self.world = world
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("older-mail-\(UUID().uuidString)")
        self.directory = directory
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        let store = try SQLiteMailStore(path: directory.appendingPathComponent("app.sqlite").path, coreStorePath: world.corePath)
        try store.migrate()
        _ = try world.core.coreCall(.debugSeedMailbox(.init(
            messages: [Self.message("x1", sentAt: 1_795_000_300), Self.message("x2", sentAt: 1_795_000_200)],
            olderMail: [.init(accountID: "acct", cut: 1_795_000_250)]
        )))
        let source = CoreInboxProjectionSource(store: store, core: world.client)
        let folder = MailFolderRef(accountID: AccountID("acct"), path: "Archive", name: "Archive")
        let model = FolderRowsModel()
        await model.load(folder) { account, path, unreadOnly, cursor, limit in
            try source.folderRows(accountID: account, path: path, unreadOnly: unreadOnly, after: cursor, limit: limit)
        }
        XCTAssertEqual(model.rows.map(\.id), ["x1"], "x2 waits below the window's edge")
        XCTAssertEqual(model.older?.state, .available)
        XCTAssertEqual(model.older?.query.path, "Archive")
        XCTAssertEqual(model.olderMailFooter(isOffline: false), .loading)

        var forces: [Bool] = []
        let core = world.core
        let load: OlderMailLoad = { query, force in
            forces.append(force)
            guard case .loadOlderMailResult(let result) = try await core.submit(.loadOlderMail(.init(query: query, force: force)))
            else { return nil }
            return result
        }
        await model.loadOlderMail(force: false, isOffline: false, using: load)
        XCTAssertEqual(forces, [false])
        XCTAssertEqual(model.rows.map(\.id), ["x1"])
        XCTAssertEqual(model.older?.state, .failed, "no Sync Node client to page from: the core records a failure")
        let retryAfter = try XCTUnwrap(model.older?.retryAfter)
        XCTAssertEqual(model.olderMailFooter(isOffline: false), .failed)

        await model.loadOlderMail(force: false, isOffline: false, now: retryAfter - 1, using: load)
        XCTAssertEqual(forces, [false], "inside the core's 30 s a scroll doesn't ask")
        await model.loadOlderMail(force: true, isOffline: false, now: retryAfter - 1, using: load)
        XCTAssertEqual(forces, [false, true], "Try Again asks at once")
        XCTAssertEqual(model.olderMailFooter(isOffline: false), .failed)
    }
}
