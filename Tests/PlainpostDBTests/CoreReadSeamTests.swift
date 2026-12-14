import Foundation
import PlainpostCore
@testable import PlainpostDB
import PlainpostProtocolTypes
import PlainpostTestSupport
import XCTest

/// Decision 5 of the phase 5 plan (P5-r0b): one read seam. A store's reads of the moved tables go to the core
/// installed for its core file (`CoreMailStoreReaders`), and under XCTest every test store has one without the
/// test doing anything: its own core file sits in `<database>.core/`, and the test bootstrap
/// (`PlainpostCoreTestSupport`, which this target depends on) opens a real reader core on that directory. Without a
/// reader a core read throws `noCoreReader`, in every build. On macOS and the iOS simulator.
final class CoreReadSeamTests: XCTestCase {
    private var databaseURL: URL!
    private let account = Account(
        id: AccountID("acc_seam_example_test"), displayName: "Seam", email: EmailAddress("seam@example.test"),
        imapHost: "imap.example.test", smtpHost: "smtp.example.test"
    )

    override func setUp() {
        databaseURL = SQLiteTestFiles.databaseURL("core-read-seam")
    }

    override func tearDown() {
        TestCoreReaders.suspended = false
        FileManager.default.removeSQLiteDatabase(at: databaseURL)
    }

    /// A test store with one Inbox message, seeded through the store's DEBUG seeding attach.
    private func seededStore() throws -> SQLiteMailStore {
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        try store.cacheAccountSetup(
            account: account,
            inbox: Mailbox(id: MailboxID("mbx_seam_inbox"), accountID: account.id, name: "Inbox", path: "INBOX",
                           specialUse: "\\Inbox"),
            source: try AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                                          logicalMailboxID: nil, providerIdentity: nil, generation: 1)
        )
        _ = try store.commitIncomingMessage(
            MessageSummary(id: MessageID("msg_seam"), threadID: nil, from: EmailAddress("ada@example.test"),
                           fromDisplayName: "Ada", subject: "Through the reader core", preview: "Hello",
                           smartCategory: .personal),
            metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: account.id, mailboxPath: "INBOX", uidValidity: 1, uid: 1, notificationEligible: false
        )
        return store
    }

    func testATestStoresCoreFileHasADirectoryOfItsOwn() throws {
        let store = try SQLiteMailStore(path: databaseURL.path)
        let expected = databaseURL.path + ".core/core-mail.sqlite"
        XCTAssertEqual(store.coreStorePath, expected)
        XCTAssertEqual(SQLiteMailStore.testCoreStorePath(forDatabaseAt: databaseURL.path), expected)
        XCTAssertEqual(TestCoreStore.path(forDatabaseAt: databaseURL.path), expected)
        XCTAssertTrue(FileManager.default.fileExists(atPath: expected))
        FileManager.default.removeSQLiteDatabase(at: databaseURL)
        XCTAssertFalse(FileManager.default.fileExists(atPath: databaseURL.path + ".core"), "the directory goes with the database")
    }

    /// The gate: a test store reads a message through a real reader core, by call and by submit.
    func testATestStoreReadsAMessageThroughARealReaderCore() async throws {
        let store = try seededStore()
        XCTAssertNil(CoreMailStoreReaders.installedReader(forCoreFile: try XCTUnwrap(store.coreStorePath)),
                     "no host installed one: the test bootstrap's reader answers")
        let reads = try store.coreReads()
        XCTAssertEqual(try reads.messageAccount(MessageID("msg_seam")), account.id)
        let thread = try reads.threadDetail(messageID: MessageID("msg_seam"), scope: .all)
        XCTAssertEqual(thread.map(\.subject), ["Through the reader core"])
        XCTAssertEqual(thread.first?.mailboxPath, "INBOX")
        guard case .messageAccountResult(let submitted) = try await reads.submit(.messageAccount(.init(messageID: "msg_seam")))
        else { return XCTFail("not a MessageAccount result") }
        XCTAssertEqual(submitted.accountID, account.id.rawValue)
        // A reader core is read-only: a writer's command is refused there, not run.
        XCTAssertThrowsError(try reads.trimChangeLog(below: 1)) { error in
            XCTAssertEqual((error as? CoreReadClient.ReadError).flatMap {
                if case .failed(let code, _) = $0 { code } else { nil }
            }, "forbidden")
        }
    }

    /// Every store on the file reads through one reader core, a read-only one too.
    func testEveryStoreOnTheFileReadsThroughOneReaderCore() throws {
        let first = try seededStore()
        let coreFile = try XCTUnwrap(first.coreStorePath)
        XCTAssertNil(CoreMailStoreReaders.testReaderOpens(forCoreFile: coreFile), "opened on the first read, not before")
        _ = try first.coreReads().messageAccount(MessageID("msg_seam"))
        XCTAssertEqual(CoreMailStoreReaders.testReaderOpens(forCoreFile: coreFile), 1)
        let second = try SQLiteMailStore(path: databaseURL.path, readOnly: true)
        XCTAssertEqual(try second.coreReads().messageAccount(MessageID("msg_seam")), account.id)
        XCTAssertEqual(CoreMailStoreReaders.testReaderOpens(forCoreFile: coreFile), 1, "one reader core per core file")
        withExtendedLifetime(first) {}
    }

    /// The reader core closes once no store attaches its file: a suite keeps a handful open, never one per test.
    /// (A store's connections close on their own queues, just after the store goes.)
    func testTheReaderCoreClosesWithTheLastStoreOnItsFile() throws {
        var first: SQLiteMailStore? = try seededStore()
        let coreFile = try XCTUnwrap(first?.coreStorePath)
        var second: SQLiteMailStore? = try SQLiteMailStore(path: databaseURL.path)
        _ = try XCTUnwrap(first).coreReads().messageAccount(MessageID("msg_seam"))
        XCTAssertTrue(CoreMailStoreReaders.testReaderIsOpen(forCoreFile: coreFile))
        first = nil
        XCTAssertFalse(Self.eventually { !CoreMailStoreReaders.testReaderIsOpen(forCoreFile: coreFile) },
                       "the second store still reads through it")
        XCTAssertEqual(try XCTUnwrap(second).coreReads().messageAccount(MessageID("msg_seam")), account.id)
        XCTAssertEqual(CoreMailStoreReaders.testReaderOpens(forCoreFile: coreFile), 1)
        second = nil
        XCTAssertTrue(Self.eventually { !CoreMailStoreReaders.testReaderIsOpen(forCoreFile: coreFile) })
        // A store opened afterwards gets a reader core again.
        let reopened = try SQLiteMailStore(path: databaseURL.path)
        XCTAssertEqual(try reopened.coreReads().messageAccount(MessageID("msg_seam")), account.id)
        XCTAssertTrue(CoreMailStoreReaders.testReaderIsOpen(forCoreFile: coreFile))
    }

    /// Whether `condition` holds within half a second.
    private static func eventually(_ condition: () -> Bool) -> Bool {
        for _ in 0..<50 {
            if condition() { return true }
            Thread.sleep(forTimeInterval: 0.01)
        }
        return condition()
    }

    /// Without a reader, a read of a moved table throws in every build: never SQL behind it.
    func testWithoutAReaderACoreReadThrowsNoCoreReader() throws {
        let store = try seededStore()
        TestCoreReaders.suspended = true
        XCTAssertNil(store.coreMailReader)
        XCTAssertThrowsError(try store.coreReads()) {
            XCTAssertEqual($0 as? CoreReadBoundaryError, .noCoreReader(function: "testWithoutAReaderACoreReadThrowsNoCoreReader()"))
        }
        TestCoreReaders.suspended = false
        XCTAssertNotNil(store.coreMailReader)

        let unattached = try SQLiteMailStore(path: databaseURL.path + "-none", coreStore: .none)
        defer { FileManager.default.removeSQLiteDatabase(at: URL(fileURLWithPath: databaseURL.path + "-none")) }
        XCTAssertThrowsError(try unattached.coreReads("a read")) {
            XCTAssertEqual($0 as? CoreReadBoundaryError, .noCoreReader(function: "a read"))
        }
    }

    /// A reader the process installed for the file answers before the test bootstrap's; the Mac runtime's read
    /// source (`coreReadTransport`) sees only such installs.
    func testAnInstalledReaderAnswersBeforeTheTestReader() throws {
        let store = try seededStore()
        let coreFile = URL(fileURLWithPath: try XCTUnwrap(store.coreStorePath))
        XCTAssertNil(store.coreReadTransport, "the bootstrap's reader isn't a host's install")
        let recorder = RecordingReader()
        CoreMailStoreReaders.install(recorder, forCoreFile: coreFile)
        defer { CoreMailStoreReaders.uninstall(forCoreFile: coreFile) }
        XCTAssertNil(try store.coreReads().messageAccount(MessageID("msg_seam")), "the installed reader's answer")
        XCTAssertEqual(recorder.kinds, ["MessageAccount"])
        XCTAssertNotNil(store.coreReadTransport)

        CoreMailStoreReaders.uninstall(forCoreFile: coreFile)
        XCTAssertEqual(try store.coreReads().messageAccount(MessageID("msg_seam")), account.id)
        XCTAssertEqual(recorder.kinds, ["MessageAccount"], "back on the test reader core")
    }

    /// A call-only reader (a scripted test core, P4-f2's transport install) answers submits with its call, and a
    /// cancelled task's submit is never sent.
    /// STO-5: a reader core that read a damaged page answers `store_corrupt`: a call or a submit throws the typed
    /// `MailStorageDamaged` (the app offers Reset Mail Storage), not a failed read.
    func testADamagedStoreThrowsMailStorageDamaged() async throws {
        let client = CoreReadClient(transport: { _ in
            try JSONEncoder().encode(CoreAPIV1.ResponseEnvelope(
                ok: false, error: .init(code: .storeCorrupt, message: "database disk image is malformed")))
        })
        XCTAssertThrowsError(try client.call(.messageAccount(.init(messageID: "m")))) { error in
            XCTAssertEqual(error as? MailStorageDamaged, MailStorageDamaged(detail: "database disk image is malformed"))
        }
        do {
            _ = try await client.submit(.messageAccount(.init(messageID: "m")))
            XCTFail("a damaged store answered")
        } catch {
            XCTAssertTrue(MailStorageDamaged.isDamage(error))
        }
    }

    func testACallOnlyReaderAnswersSubmitsWithItsCall() async throws {
        let recorder = RecordingReader()
        let client = CoreReadClient(transport: { try recorder.callRaw($0) })
        guard case .messageAccountResult(let result) = try await client.submit(.messageAccount(.init(messageID: "m")))
        else { return XCTFail("not a MessageAccount result") }
        XCTAssertNil(result.accountID)
        let task = Task {
            withUnsafeCurrentTask { $0?.cancel() }
            return try await client.submit(.messageAccount(.init(messageID: "m")))
        }
        do {
            _ = try await task.value
            XCTFail("a cancelled submit answered")
        } catch is CancellationError {}
        XCTAssertEqual(recorder.kinds, ["MessageAccount"])
    }
}

/// A reader that answers `MessageAccount` with no account, recording each request's kind.
private final class RecordingReader: CoreMailStoreReading, @unchecked Sendable {
    private let lock = NSLock()
    private var recorded: [String] = []
    var kinds: [String] { lock.withLock { recorded } }

    func callRaw(_ request: Data) throws -> Data {
        let object = try JSONSerialization.jsonObject(with: request) as? [String: Any]
        let kind = (object?["request"] as? [String: Any])?["kind"] as? String ?? "?"
        lock.withLock { recorded.append(kind) }
        guard kind == "MessageAccount" else {
            return try JSONEncoder().encode(CoreAPIV1.ResponseEnvelope(
                ok: false, error: .init(code: .invalidRequest, message: "not scripted: \(kind)")))
        }
        return try JSONEncoder().encode(CoreAPIV1.ResponseEnvelope(ok: true, result: .messageAccountResult(.init(accountID: nil))))
    }

    func submitRaw(_ request: Data) async throws -> CoreAPIV1.ResponseEnvelope {
        try JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: callRaw(request))
    }
}
