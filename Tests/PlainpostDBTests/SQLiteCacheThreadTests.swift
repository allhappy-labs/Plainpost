import XCTest
import PlainpostCore
@testable import PlainpostDB
import PlainpostTestSupport

/// `cacheThread` runs once per synced message, so it looks the thread up by id rather than
/// reading every thread; what it stores is unchanged.
final class SQLiteCacheThreadTests: XCTestCase {
    func testCachingAThreadAgainMergesItsParticipantsAndTakesTheNewSubject() throws {
        let url = SQLiteTestFiles.databaseURL("plainpost-cache-thread")
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let account = PlainpostFixtures.personalAccount
        try store.cacheAccounts([account])
        let threadID = ThreadID("thread_cache_merge")
        let other = MailThread(
            id: ThreadID("thread_cache_other"),
            accountID: account.id,
            subjectNormalized: "other",
            participantEmails: [EmailAddress("zed@example.com")]
        )
        try store.cacheThread(other)

        try store.cacheThread(MailThread(
            id: threadID,
            accountID: account.id,
            subjectNormalized: "plans",
            participantEmails: [EmailAddress("carol@example.com"), EmailAddress("Bob@example.com")]
        ))
        try store.cacheThread(MailThread(
            id: threadID,
            accountID: account.id,
            subjectNormalized: "plans for friday",
            participantEmails: [EmailAddress("alice@example.com"), EmailAddress("carol@example.com")]
        ))

        let merged = try XCTUnwrap(store.thread(id: threadID))
        XCTAssertEqual(merged.subjectNormalized, "plans for friday")
        XCTAssertEqual(
            merged.participantEmails,
            [EmailAddress("alice@example.com"), EmailAddress("Bob@example.com"), EmailAddress("carol@example.com")],
            "the union of both, each once, sorted case-insensitively"
        )
        XCTAssertEqual(try store.thread(id: other.id), other, "another thread is left alone")
        XCTAssertEqual(store.threads.map(\.id), [threadID, other.id])
    }

    func testCachingANewThreadStoresItAsGiven() throws {
        let url = SQLiteTestFiles.databaseURL("plainpost-cache-thread")
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let account = PlainpostFixtures.personalAccount
        try store.cacheAccounts([account])
        let thread = MailThread(
            id: ThreadID("thread_cache_new"),
            accountID: account.id,
            subjectNormalized: "new",
            participantEmails: [EmailAddress("alice@example.com")]
        )

        try store.cacheThread(thread)

        XCTAssertEqual(try store.thread(id: thread.id), thread)
    }
}
