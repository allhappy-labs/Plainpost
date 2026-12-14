import Foundation
import GRDB
import XCTest
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostDB

/// The calendar preferences (v105) and event-to-email links (v106), and their user records.
final class CalendarPreferencesStoreTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_800_000_000)
    private let preferencesKind = CalendarPreferences.recordKind
    private let linkKind = CalendarEventLink.recordKind
    private let accountA = Account(id: AccountID("acc-a"), displayName: "A", email: EmailAddress("a@a.example"), imapHost: "i", smtpHost: "s")
    private let accountB = Account(id: AccountID("acc-b"), displayName: "B", email: EmailAddress("b@b.example"), imapHost: "i", smtpHost: "s")

    private func preferences(_ zoom: String = "https://zoom.us/j/1", calendar: String = "cal") -> CalendarPreferences {
        CalendarPreferences(zoomLink: zoom, lastCalendarID: calendar, lastMeeting: .zoom, updatedAt: now)
    }
    private func link(_ event: String = "event-1", account: AccountID? = nil, message: String = "<m@x.com>") -> CalendarEventLink {
        CalendarEventLink(eventID: event, messageID: message, accountID: (account ?? accountA.id).rawValue, subject: "Budget", createdAt: now)
    }
    private func remote(_ value: CalendarPreferences, revision: Int64) throws -> UserRecordRemote {
        UserRecordRemote(recordID: CalendarPreferences.recordID, revision: revision, payload: try CalendarPreferencesRecordV1.encode(value), deleted: false)
    }
    private func remoteZoom(_ link: String, revision: Int64) throws -> UserRecordRemote {
        UserRecordRemote(recordID: CalendarPreferences.zoomRecordID, revision: revision, payload: try CalendarPreferencesRecordV1.encodeZoomLink(link, updatedAt: now), deleted: false)
    }
    private func remote(_ value: CalendarEventLink, revision: Int64) throws -> UserRecordRemote {
        UserRecordRemote(recordID: value.recordID, revision: revision, payload: try CalendarEventLinkRecordV1.encode(value), deleted: false)
    }
    private func acknowledgeAll(_ store: SQLiteMailStore, kind: String) throws {
        try store.acknowledgeUserRecordChanges(kind: kind, operationIDs: try store.userRecordPendingChanges(kind: kind).map(\.operationID))
    }

    func testPreferencesRoundTripAndDefaults() throws {
        let store = try makeStore()
        let defaults = try store.calendarPreferences()
        XCTAssertEqual(defaults.zoomLink, "")
        XCTAssertEqual(defaults.lastCalendarID, "")
        XCTAssertEqual(defaults.lastMeeting, .none)
        XCTAssertEqual(try store.userRecordPendingChanges(kind: preferencesKind), [], "reading queues nothing")
        try store.saveCalendarPreferences(preferences())
        XCTAssertEqual(try store.calendarPreferences(), preferences())
    }

    func testSaveQueuesOneOutboxChange() throws {
        let store = try makeStore()
        try store.saveCalendarPreferences(preferences("https://zoom.us/j/1"))
        try store.saveCalendarPreferences(preferences("https://zoom.us/j/2"))
        let pending = try store.userRecordPendingChanges(kind: preferencesKind)
        XCTAssertEqual(Set(pending.map(\.recordID)), [CalendarPreferences.recordID, CalendarPreferences.zoomRecordID], "one waiting change each, the newest")
        let zoom = try XCTUnwrap(pending.first { $0.recordID == CalendarPreferences.zoomRecordID }?.payload)
        XCTAssertEqual(try CalendarPreferencesRecordV1.decodeZoomLink(zoom), "https://zoom.us/j/2")

        try store.cacheAccounts([accountA])
        try store.saveCalendarEventLink(link())
        try store.saveCalendarEventLink(link())
        XCTAssertEqual(try store.userRecordPendingChanges(kind: linkKind).map(\.recordID), [link().recordID])
        XCTAssertEqual(try store.calendarEventLink(eventID: "event-1"), link())
        XCTAssertNil(try store.calendarEventLink(eventID: "other"))
    }

    func testRemotePreferencesApplyLastWriteWins() throws {
        let store = try makeStore()
        XCTAssertTrue(try store.applyRemoteUserRecords(kind: preferencesKind, [
            try remote(preferences(calendar: "newer"), revision: 2), try remote(preferences(calendar: "older"), revision: 1),
        ]))
        XCTAssertEqual(try store.calendarPreferences().lastCalendarID, "newer", "the highest revision is the last write")
        XCTAssertFalse(try store.applyRemoteUserRecords(kind: preferencesKind, [try remote(preferences(calendar: "stale"), revision: 2)]))
        XCTAssertEqual(try store.calendarPreferences().lastCalendarID, "newer")
        XCTAssertEqual(try store.userRecordPendingChanges(kind: preferencesKind), [], "a pull is never pushed back")

        XCTAssertTrue(try store.applyRemoteUserRecords(kind: preferencesKind, [
            UserRecordRemote(recordID: CalendarPreferences.recordID, revision: 3, payload: nil, deleted: true),
        ]))
        XCTAssertEqual(try store.calendarPreferences().lastCalendarID, "", "a tombstone goes back to defaults")
    }

    /// A device that saves its last-used calendar touches only that record, and a stale one
    /// arriving later can't take the Zoom link back.
    func testZoomLinkAndLastUsedChoicesSyncSeparately() throws {
        let store = try makeStore()
        try store.saveCalendarPreferences(preferences("https://zoom.us/j/1", calendar: "a"))
        try acknowledgeAll(store, kind: preferencesKind)
        try store.saveCalendarPreferences(preferences("https://zoom.us/j/1", calendar: "b"))
        XCTAssertEqual(try store.userRecordPendingChanges(kind: preferencesKind).map(\.recordID), [CalendarPreferences.recordID])
        try acknowledgeAll(store, kind: preferencesKind)

        XCTAssertTrue(try store.applyRemoteUserRecords(kind: preferencesKind, [try remoteZoom("https://zoom.us/j/new", revision: 5)]))
        XCTAssertTrue(try store.applyRemoteUserRecords(kind: preferencesKind, [try remote(preferences("https://zoom.us/j/stale", calendar: "c"), revision: 6)]))
        let result = try store.calendarPreferences()
        XCTAssertEqual(result.zoomLink, "https://zoom.us/j/new")
        XCTAssertEqual(result.lastCalendarID, "c")
    }

    func testDeletingALinkQueuesATombstone() throws {
        let store = try makeStore()
        try store.cacheAccounts([accountA])
        try store.saveCalendarEventLink(link())
        try acknowledgeAll(store, kind: linkKind)
        try store.deleteCalendarEventLink(eventID: "event-1")
        XCTAssertNil(try store.calendarEventLink(eventID: "event-1"))
        let pending = try XCTUnwrap(try store.userRecordPendingChanges(kind: linkKind).first)
        XCTAssertEqual(pending.recordID, link().recordID)
        XCTAssertNil(pending.payload, "a tombstone")
        try store.deleteCalendarEventLink(eventID: "never-there")
        XCTAssertEqual(try store.userRecordPendingChanges(kind: linkKind).count, 1)
    }

    func testLocalUnacknowledgedChangeIsNotOverwritten() throws {
        let store = try makeStore()
        try store.saveCalendarPreferences(preferences(calendar: "mine"))
        XCTAssertFalse(try store.applyRemoteUserRecords(kind: preferencesKind, [try remote(preferences(calendar: "theirs"), revision: 1)]))
        XCTAssertEqual(try store.calendarPreferences().lastCalendarID, "mine")
        try acknowledgeAll(store, kind: preferencesKind)
        XCTAssertTrue(try store.applyRemoteUserRecords(kind: preferencesKind, [try remote(preferences(calendar: "theirs"), revision: 2)]))
        XCTAssertEqual(try store.calendarPreferences().lastCalendarID, "theirs")
    }

    func testDefaultCalendarAloneQueuesTheChoicesRecord() throws {
        let store = try makeStore()
        try store.saveCalendarPreferences(CalendarPreferences(defaultCalendarID: "home", updatedAt: now))
        XCTAssertEqual(try store.calendarPreferences().defaultCalendarID, "home")
    }

    func testEventLinkRecordIDMatchesPattern() throws {
        let store = try makeStore()
        try store.cacheAccounts([accountA])
        try store.saveCalendarEventLink(link())
        let recordID = try XCTUnwrap(try store.userRecordPendingChanges(kind: linkKind).first?.recordID)
        XCTAssertNotNil(recordID.range(of: "^e_[0-9a-f]{62}$", options: .regularExpression), recordID)

        // A pulled record whose ID doesn't name its event is kept, not applied.
        var wrong = try remote(link("event-2"), revision: 1)
        wrong = UserRecordRemote(recordID: link("event-3").recordID, revision: 1, payload: wrong.payload, deleted: false)
        XCTAssertFalse(try store.applyRemoteUserRecords(kind: linkKind, [wrong]))
        XCTAssertNil(try store.calendarEventLink(eventID: "event-2"))
    }

    func testEventLinkResolvesWithinItsAccount() throws {
        let store = try makeStore()
        try store.cacheAccounts([accountA, accountB])
        try commit(store, "a1", rfc: "<shared@x.com>", account: accountA.id, uid: 1, at: 100)
        try commit(store, "b1", rfc: "<shared@x.com>", account: accountB.id, uid: 2, at: 200)
        try commit(store, "b2", rfc: "<only-b@x.com>", account: accountB.id, uid: 3, at: 300)
        try commit(store, "a3", rfc: "<gone@x.com>", account: accountA.id, uid: 4, at: 400, deleted: true)
        // The same Message-ID under both spellings: the newer copy wins, whichever spelling the link has.
        try commit(store, "a5", rfc: "<both@x.com>", account: accountA.id, uid: 5, at: 600)
        try commit(store, "a6", rfc: "both@x.com", account: accountA.id, uid: 6, at: 500)

        let a = accountA.id.rawValue, b = accountB.id.rawValue
        XCTAssertEqual(try store.localMessageID(forRFCMessageID: "<shared@x.com>", accountID: a)?.messageID, MessageID("a1"), "the link's account, not the newest copy")
        XCTAssertEqual(try store.localMessageID(forRFCMessageID: "<shared@x.com>", accountID: b)?.messageID, MessageID("b1"))
        XCTAssertEqual(try store.localMessageID(forRFCMessageID: "<only-b@x.com>", accountID: b)?.messageID, MessageID("b2"))
        XCTAssertEqual(try store.localMessageID(forRFCMessageID: "only-b@x.com", accountID: b)?.messageID, MessageID("b2"), "with or without brackets")
        XCTAssertNil(try store.localMessageID(forRFCMessageID: "<only-b@x.com>", accountID: a), "not in the link's account: no button")
        XCTAssertNil(try store.localMessageID(forRFCMessageID: "<gone@x.com>", accountID: a), "a deleted message isn't live")
        XCTAssertNil(try store.localMessageID(forRFCMessageID: "<nothing@x.com>", accountID: a))
        XCTAssertNil(try store.localMessageID(forRFCMessageID: "  ", accountID: a))
        XCTAssertEqual(try store.localMessageID(forRFCMessageID: "both@x.com", accountID: a)?.messageID, MessageID("a5"))
        XCTAssertEqual(try store.localMessageID(forRFCMessageID: "<both@x.com>", accountID: a)?.messageID, MessageID("a5"))
    }

    func testRemoteEventLinkAppliesAndTombstoneRemoves() throws {
        let store = try makeStore()
        try store.cacheAccounts([accountA])
        XCTAssertTrue(try store.applyRemoteUserRecords(kind: linkKind, [try remote(link(), revision: 1)]))
        XCTAssertEqual(try store.calendarEventLink(eventID: "event-1"), link())
        XCTAssertEqual(try store.userRecordPendingChanges(kind: linkKind), [])
        XCTAssertTrue(try store.applyRemoteUserRecords(kind: linkKind, [
            UserRecordRemote(recordID: link().recordID, revision: 2, payload: nil, deleted: true),
        ]))
        XCTAssertNil(try store.calendarEventLink(eventID: "event-1"))
    }

    func testUndecodableRecordKept() throws {
        let store = try makeStore()
        let future = Data(#"{"kind":"calendar_preferences.v1","lastMeeting":"teams"}"#.utf8)
        XCTAssertFalse(try store.applyRemoteUserRecords(kind: preferencesKind, [
            UserRecordRemote(recordID: CalendarPreferences.recordID, revision: 1, payload: future, deleted: false),
        ]))
        XCTAssertEqual(try store.calendarPreferences().lastCalendarID, "")
        XCTAssertEqual(try parked(store, kind: preferencesKind), [String(decoding: future, as: UTF8.self)])

        // Also a record under any other ID than the one row's.
        XCTAssertFalse(try store.applyRemoteUserRecords(kind: preferencesKind, [
            UserRecordRemote(recordID: "other", revision: 1, payload: try CalendarPreferencesRecordV1.encode(preferences()), deleted: false),
        ]))
        XCTAssertEqual(try store.calendarPreferences().zoomLink, "")
    }

    func testInitialUploadSendsLocalRecordsOnce() throws {
        let store = try makeStore()
        try store.cacheAccounts([accountA])
        XCTAssertEqual(try store.prepareUserRecordInitialUpload(kind: preferencesKind), [])
        XCTAssertEqual(try store.prepareUserRecordInitialUpload(kind: linkKind), [])
        try store.saveCalendarPreferences(preferences())
        try store.saveCalendarEventLink(link())
        try acknowledgeAll(store, kind: preferencesKind)
        try acknowledgeAll(store, kind: linkKind)
        XCTAssertEqual(Set(try store.prepareUserRecordInitialUpload(kind: preferencesKind).map(\.recordID)), [CalendarPreferences.recordID, CalendarPreferences.zoomRecordID])
        XCTAssertEqual(try store.prepareUserRecordInitialUpload(kind: linkKind).map(\.recordID), [link().recordID])
    }

    // MARK: - Account deletion

    func testDeletingAnAccountForgetsItsLinksAndKeepsPreferences() throws {
        let store = try makeStore()
        try store.cacheAccounts([accountA, accountB])
        try store.saveCalendarPreferences(preferences())
        try store.saveCalendarEventLink(link("waiting"))
        XCTAssertTrue(try store.applyRemoteUserRecords(kind: linkKind, [try remote(link("pulled"), revision: 1)]))
        try store.saveCalendarEventLink(link("other", account: accountB.id))

        try store.deleteAccountData(accountID: accountA.id)

        XCTAssertNil(try store.calendarEventLink(eventID: "waiting"))
        XCTAssertNil(try store.calendarEventLink(eventID: "pulled"))
        XCTAssertEqual(try store.userRecordPendingChanges(kind: linkKind).map(\.recordID), [link("other").recordID], "nothing of the account waits to go out")
        XCTAssertEqual(try store.calendarEventLink(eventID: "other")?.accountID, accountB.id.rawValue)
        XCTAssertEqual(try store.calendarPreferences(), preferences(), "they name no account")
    }

    func testAccountThatComesBackPullsItsLinksAgainAndAMissingAccountsLinkStaysParked() throws {
        let store = try makeStore()
        try store.cacheAccounts([accountA, accountB])
        XCTAssertTrue(try store.applyRemoteUserRecords(kind: linkKind, [try remote(link(), revision: 1)]))
        try store.deleteAccountData(accountID: accountA.id)
        XCTAssertFalse(try store.takeUserRecordRepullIfAccountAdded(kind: linkKind), "no account added yet")

        // The Node sends it again while the account is gone: this device holds nothing usable.
        XCTAssertFalse(try store.applyRemoteUserRecords(kind: linkKind, [try remote(link(), revision: 2)]))
        XCTAssertNil(try store.calendarEventLink(eventID: "event-1"))
        XCTAssertEqual(try rawRemoteRows(store, kind: linkKind), [], "nothing of the link stays here, not even its Message-ID")

        try store.cacheAccounts([accountA, accountB])
        XCTAssertTrue(try store.takeUserRecordRepullIfAccountAdded(kind: linkKind))
        XCTAssertFalse(try store.takeUserRecordRepullIfAccountAdded(kind: linkKind), "once")
        // The repull brings it, at the revision already seen.
        XCTAssertTrue(try store.applyRemoteUserRecords(kind: linkKind, [try remote(link(), revision: 2)]))
        XCTAssertEqual(try store.calendarEventLink(eventID: "event-1"), link())
    }

    /// A link for an account this device never had stores nothing either, and is pulled again
    /// once an account is added.
    func testLinkOfAnAccountNeverHereStoresNothingAndAsksForARepull() throws {
        let store = try makeStore()
        try store.cacheAccounts([accountB])
        XCTAssertFalse(try store.applyRemoteUserRecords(kind: linkKind, [try remote(link(), revision: 1)]))
        XCTAssertEqual(try rawRemoteRows(store, kind: linkKind), [])
        try store.cacheAccounts([accountA, accountB])
        XCTAssertTrue(try store.takeUserRecordRepullIfAccountAdded(kind: linkKind))
    }

    func testDeletingAnAccountWithoutLinksAsksForNoRepull() throws {
        let store = try makeStore()
        try store.cacheAccounts([accountA, accountB])
        try store.deleteAccountData(accountID: accountA.id)
        try store.cacheAccounts([accountA, accountB])
        XCTAssertFalse(try store.takeUserRecordRepullIfAccountAdded(kind: linkKind))
    }

    func testMigrationsDoNotDependOnOtherPhasesOrder() throws {
        // Every migration has its own migrator, keyed by name: names this build doesn't know
        // (another branch's v95-v103) or a later number applied first change nothing here.
        let url = SQLiteTestFiles.databaseURL("calendar-prefs")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let first = try SQLiteMailStore(path: url.path)
        try first.migrate()
        try first.saveCalendarPreferences(preferences())
        try first.writeForTesting(sql: """
            INSERT INTO grdb_migrations (identifier) VALUES ('v103-from-another-branch');
            DELETE FROM grdb_migrations WHERE identifier = 'v106-calendar-event-links';
            DROP TABLE calendar_event_links;
            """)
        let reopened = try SQLiteMailStore(path: url.path)
        try reopened.migrate()
        try reopened.cacheAccounts([accountA])
        try reopened.saveCalendarEventLink(link())
        XCTAssertEqual(try reopened.calendarEventLink(eventID: "event-1"), link(), "v106 ran after v105, beside an unknown name")
        XCTAssertEqual(try reopened.calendarPreferences(), preferences())
    }

    // MARK: - Helpers

    private func rawRemoteRows(_ store: SQLiteMailStore, kind: String) throws -> [String] {
        try store.readForTesting(sql: "SELECT record_id FROM user_record_remote WHERE kind = '\(kind)'")
    }

    private func parked(_ store: SQLiteMailStore, kind: String) throws -> [String] {
        try store.readForTesting(sql: "SELECT undecodable_payload FROM user_record_remote WHERE kind = '\(kind)' AND undecodable_payload IS NOT NULL")
    }

    private func commit(_ store: SQLiteMailStore, _ id: String, rfc: String, account: AccountID, uid: Int, at: Double, deleted: Bool = false) throws {
        _ = try store.commitIncomingMessage(
            MessageSummary(id: MessageID(id), threadID: nil, from: EmailAddress("s@x.com"), subject: "s", preview: "p",
                           smartCategory: .personal, labels: [], isSeen: true, mailboxPath: "INBOX", isDeleted: deleted,
                           body: "b", sentAt: Date(timeIntervalSince1970: at), rfcMessageID: rfc),
            metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: account, mailboxPath: "INBOX", uidValidity: 1, uid: uid, notificationDisposition: .ineligible
        )
    }

    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("calendar-prefs")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        return store
    }
}

private extension SQLiteMailStore {
    func writeForTesting(sql: String) throws {
        try databasePool.write { try $0.execute(sql: sql) }
    }
    func readForTesting(sql: String) throws -> [String] {
        try databasePool.read { try String.fetchAll($0, sql: sql) }
    }
}
