import XCTest
import GRDB
import PlainpostAccountProtocol
import PlainpostCore
import PlainpostProtocolTypes
@testable import PlainpostDB
@testable import PlainpostUI

@MainActor
final class NotificationNavigationTests: XCTestCase {
    func testNotificationResolutionReadsNoBodies() async throws {
        let runtime = try makeRuntime()
        try runtime.store.cacheAccounts([Self.account])
        try runtime.store.cacheMessageReliably(Self.message)
        let trace = ProjectionSQLTrace()
        try await trace.install(on: runtime.store)

        let destination = await runtime.resolveNotificationOpen(
            NotificationOpaqueIdentities.messageToken(for: Self.message.id.rawValue)
        )

        XCTAssertEqual(destination, .message(Self.message.id.rawValue))
        XCTAssertEqual(trace.bodyReads, 0)
        XCTAssertEqual(trace.mainThreadReads, 0, "the caller must suspend instead of waiting synchronously for SQLite")
        XCTAssertGreaterThan(trace.messageReads, 0)
        await runtime.shutdown()
    }

    func testUnknownNotificationTokenUsesBoundedMemory() async throws {
        for count in [10_000, 100_000] {
            let runtime = try makeRuntime()
            try runtime.store.cacheAccounts([Self.account])
            try await runtime.store.databasePool.write { database in
                try database.executeAppMail(sql: """
                    WITH RECURSIVE fixture(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM fixture WHERE n < ?)
                    INSERT INTO messages(id, from_email, subject, preview, body_text, smart_category)
                    SELECT printf('synthetic-%06d', n), 'sender@example.test', 'Synthetic', '',
                           'Synthetic body must never be read', 'personal' FROM fixture
                    """, arguments: [count])
            }
            let trace = ProjectionSQLTrace()
            try await trace.install(on: runtime.store)
            let destination = await runtime.resolveNotificationOpen("unknown-synthetic-token")
            XCTAssertEqual(destination, .allInboxes)
            XCTAssertEqual(trace.bodyReads, 0)
            XCTAssertEqual(trace.mainThreadReads, 0)
            XCTAssertEqual(trace.messageReads, (count + 255) / 256)
            XCTAssertEqual(trace.unboundedMessageReads, 0)
            print("TASK5_TRACE fixture=\(count) identity_batches=\(trace.messageReads) body_reads=\(trace.bodyReads) main_thread_sql=\(trace.mainThreadReads) unbounded_queries=\(trace.unboundedMessageReads)")

            let heartbeat = expectation(description: "MainActor runs while the waiting-intent SQL is held")
            let inboxTrace = ProjectionSQLTrace(trigger: ProjectionSQLTrace.waitingIntentTrigger) {
                let released = DispatchSemaphore(value: 0)
                Task { @MainActor in
                    heartbeat.fulfill()
                    released.signal()
                }
                XCTAssertEqual(released.wait(timeout: .now() + 5), .success,
                               "the waiting-intent read must not synchronously hold MainActor")
            }
            try await inboxTrace.install(on: runtime.store)
            let inbox = await runtime.makeInboxSelectionViewModelAsync(selectedMessageID: nil)
            await fulfillment(of: [heartbeat], timeout: 1)
            XCTAssertEqual(inbox.totalRowCount, count)
            XCTAssertFalse(inbox.classicRows.isEmpty)
            XCTAssertLessThanOrEqual(inbox.classicRows.count, 200)
            XCTAssertEqual(inboxTrace.bodyReads, 0)
            XCTAssertEqual(inboxTrace.mainThreadReads, 0)
            XCTAssertEqual(inboxTrace.waitingReads, 1)
            print("TASK5_INBOX_TRACE fixture=\(count) projected_rows=\(inbox.classicRows.count) waiting_queries=\(inboxTrace.waitingReads) body_reads=\(inboxTrace.bodyReads) main_thread_sql=\(inboxTrace.mainThreadReads) main_actor_heartbeat=1")
            await runtime.shutdown()
        }
    }

    func testNotificationReadFailureFailsClosedEvenForKnownAccountToken() async throws {
        let runtime = try makeRuntime()
        try runtime.store.cacheAccounts([Self.account])
        // Every copy: the app DB's and, with the core's file attached (P4-f0), the core's.
        try await runtime.store.databasePool.write {
            try $0.execute(sql: "DROP TABLE IF EXISTS main.messages; DROP TABLE IF EXISTS core.messages")
        }
        let destination = await runtime.resolveNotificationOpen(
            NotificationOpaqueIdentities.accountInboxToken(for: Self.account.id.rawValue)
        )
        XCTAssertEqual(destination, .allInboxes)
        await runtime.shutdown()
    }

    func testRemovedSelectedAccountCannotResolveAnOrphanMessage() async throws {
        let configuration = configuration()
        let runtime = try PlainpostAppRuntime(
            configuration: PlainpostAppRuntimeConfiguration(databaseURL: configuration.databaseURL, selectedAccountID: Self.account.id),
            notificationScheduler: NoopLocalNotificationScheduler()
        )
        try runtime.store.cacheAccounts([Self.account])
        try runtime.store.cacheMessageReliably(Self.message)
        let accountID = Self.account.id.rawValue
        try await runtime.store.databasePool.write { database in
            try database.execute(sql: "UPDATE messages SET account_id = ?", arguments: [accountID])
            // Removed: the core's registry row (the account list, CR-6; the app DB has none since v117, CR-10).
            try database.execute(sql: "DELETE FROM core.core_accounts")
        }
        let destination = await runtime.resolveNotificationOpen(NotificationOpaqueIdentities.messageToken(
            for: Self.message.id.rawValue, accountID: Self.account.id.rawValue, sourceKind: "direct", sourceGeneration: 0
        ))
        XCTAssertEqual(destination, .allInboxes)
        await runtime.shutdown()
        try? FileManager.default.removeItem(at: configuration.databaseURL.deletingLastPathComponent())
    }

    func testKnownOpaqueTokenResolvesToLocalMessage() {
        XCTAssertEqual(
            PlainpostNotificationOpenDestination.resolve(
                token: "opaque-sha256-token",
                deepLinkMapping: ["opaque-sha256-token": "message-42"]
            ),
            .message("message-42")
        )
    }

    func testUnknownOrUnsafeTokenFallsBackToAllInboxes() {
        XCTAssertEqual(
            PlainpostNotificationOpenDestination.resolve(
                token: "not-local",
                deepLinkMapping: [:]
            ),
            .allInboxes
        )
        XCTAssertEqual(
            PlainpostNotificationOpenDestination.resolve(
                token: "message\n-token",
                deepLinkMapping: ["message\n-token": "message-42"]
            ),
            .allInboxes
        )
    }

    func testMessageIdentityIsOpaqueAndNotTheMessageIdentifier() {
        let token = NotificationOpaqueIdentities.messageToken(for: "message-42")
        XCTAssertFalse(token.isEmpty)
        XCTAssertNotEqual(token, "message-42")
        XCTAssertEqual(token, NotificationOpaqueIdentities.messageToken(for: "message-42"))
    }

    func testKnownAccountInboxTokenResolvesToAccountInbox() {
        XCTAssertEqual(
            PlainpostNotificationOpenDestination.resolve(
                token: "opaque-account-token",
                messageMapping: [:],
                accountInboxMapping: ["opaque-account-token": "account-7"]
            ),
            .accountInbox("account-7")
        )
    }

    func testAccountInboxScopeFiltersRowsAndExposesTheSelectedAccount() {
        let base = InboxViewModel.preview()
        let selectedID = try! XCTUnwrap(base.classicRows.first?.id)
        let scope = PlainpostNotificationInboxScope(
            accountID: "account-7",
            messageIDs: [selectedID],
            accountIdentity: MailboxAccountIdentity(
                displayName: "Work",
                email: "work@example.com"
            )
        )

        let scoped = scope.apply(to: base)

        XCTAssertEqual(scoped.classicRows.map(\.id), [selectedID])
        XCTAssertEqual(scoped.totalRowCount, 1)
        XCTAssertEqual(scoped.accountIdentity?.email, "work@example.com")
    }

    func testRuntimeResolvesLocalMessageAndAccountInboxTokens() async throws {
        let runtime = try makeRuntime()
        let account = Self.account
        try runtime.store.cacheAccounts([account])
        _ = try runtime.store.commitIncomingMessage(
            Self.message,
            metadata: IncomingMessageSearchMetadata(
                to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []
            ),
            accountID: account.id,
            mailboxPath: "INBOX",
            uidValidity: 1,
            uid: 1,
            notificationEligible: false
        )

        let messageDestination = await runtime.resolveNotificationOpen(
            NotificationOpaqueIdentities.messageToken(for: Self.message.id.rawValue)
        )
        let accountDestination = await runtime.resolveNotificationOpen(
            NotificationOpaqueIdentities.accountInboxToken(for: account.id.rawValue)
        )

        XCTAssertEqual(messageDestination, .message(Self.message.id.rawValue))
        XCTAssertEqual(accountDestination, .accountInbox(account.id.rawValue))
        await runtime.shutdown()
    }

    func testForegroundPresentationIsQuietOnlyForRelevantVisibleMail() {
        let messageToken = "message-token"
        let accountToken = "account-token"
        let context = PlainpostNotificationAttentionContext(
            visibleMessageToken: messageToken,
            visibleAccountInboxTokens: [accountToken]
        )

        for token in [messageToken, accountToken] {
            XCTAssertEqual(
                PlainpostNotificationPresentationPolicy.resolve(
                    isApplicationActive: true,
                    openToken: token,
                    contexts: [context],
                    playsSound: true
                ),
                .init(showsBanner: false, addsToList: true, playsSound: false, updatesBadge: false)
            )
        }

        for isActive in [true, false] {
            XCTAssertEqual(
                PlainpostNotificationPresentationPolicy.resolve(
                    isApplicationActive: isActive,
                    openToken: "unrelated",
                    contexts: [context],
                    playsSound: true
                ),
                .init(showsBanner: true, addsToList: true, playsSound: true, updatesBadge: false)
            )
        }
    }

    func testLaunchTimeTapWaitsForRuntimeThenPublishesDestination() async throws {
        let runtime = try makeRuntime()
        try runtime.store.cacheAccounts([Self.account])
        let token = NotificationOpaqueIdentities.accountInboxToken(
            for: Self.account.id.rawValue
        )
        let model = PlainpostApplicationModel(
            makeRuntime: { runtime },
            monitor: { _ in },
            initializeImmediately: false
        )

        model.requestNotificationOpen(token: token)
        XCTAssertNil(model.notificationOpenRequest)
        model.start()

        // By time, not by yields: the runtime starts off the main actor, later under load.
        let end = Date().addingTimeInterval(10)
        while model.notificationOpenRequest == nil, Date() < end {
            try? await Task.sleep(for: .milliseconds(5))
        }
        XCTAssertEqual(
            model.notificationOpenRequest?.destination,
            .accountInbox(Self.account.id.rawValue)
        )
        await model.shutdown()
    }

    func testRuntimeStartsAndJoinsDeliveryOnlyForReadWriteAccess() async throws {
        let delivery = RecordingMacNewMailDelivery()
        let runtime = try PlainpostAppRuntime(
            configuration: configuration(),
            notificationScheduler: NoopLocalNotificationScheduler(),
            macNewMailDeliveryFactory: { _ in delivery }
        )

        await runtime.startNewMailAlerts()
        await runtime.shutdown()

        var calls = await delivery.calls()
        XCTAssertEqual(calls.starts, 1)
        XCTAssertEqual(calls.stops, 1)

        let readOnlyDelivery = RecordingMacNewMailDelivery()
        let readOnly = try PlainpostAppRuntime(
            configuration: runtime.configuration,
            notificationScheduler: NoopLocalNotificationScheduler(),
            accountAccess: .cachedReadOnly,
            macNewMailDeliveryFactory: { _ in readOnlyDelivery }
        )
        await readOnly.startNewMailAlerts()
        await readOnly.shutdown()
        calls = await readOnlyDelivery.calls()
        XCTAssertEqual(calls.starts, 0)
        XCTAssertEqual(calls.stops, 0)
    }

    private func makeRuntime() throws -> PlainpostAppRuntime {
        try PlainpostAppRuntime(
            configuration: configuration(),
            notificationScheduler: NoopLocalNotificationScheduler()
        )
    }

    private func configuration() -> PlainpostAppRuntimeConfiguration {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("pp-nav-\(UUID().uuidString.prefix(8))", isDirectory: true)
        addTeardownBlock { try? FileManager.default.removeItem(at: directory) }
        return PlainpostAppRuntimeConfiguration(
            databaseURL: directory.appendingPathComponent("Plainpost.sqlite")
        )
    }

    private static let account = Account(
        id: AccountID("acc-notification-navigation"),
        displayName: "Navigation",
        email: EmailAddress("me@example.com"),
        imapHost: "imap.example.com",
        smtpHost: "smtp.example.com"
    )

    private static let message = MessageSummary(
        id: MessageID("msg-notification-navigation"),
        threadID: nil,
        from: EmailAddress("sender@example.com"),
        subject: "Notification",
        preview: "Open me",
        smartCategory: .personal
    )
}

private actor RecordingMacNewMailDelivery: MacNewMailDelivering {
    private var startCount = 0
    private var stopCount = 0

    func start() async { startCount += 1 }
    func stop() async { stopCount += 1 }
    func deliverPending(maxWait: Duration) async {}

    func calls() -> (starts: Int, stops: Int) {
        (startCount, stopCount)
    }
}

/// Counts only; neither message contents nor SQL arguments leave the fixture.
final class ProjectionSQLTrace: @unchecked Sendable {
    private let lock = NSLock()
    private var bodies = 0
    private var mainReads = 0
    private var messages = 0
    private var unbounded = 0
    private var waiting = 0
    private var action: (@Sendable () -> Void)?
    private let trigger: String?

    /// Triggers on the core's waiting-intent read (`MailIntents` with `waitingForNode`).
    static let waitingIntentTrigger = "waitingForNode"

    init(trigger: String? = nil, action: (@Sendable () -> Void)? = nil) {
        self.trigger = trigger
        self.action = action
    }

    var bodyReads: Int { lock.withLock { bodies } }
    var mainThreadReads: Int { lock.withLock { mainReads } }
    var messageReads: Int { lock.withLock { messages } }
    var unboundedMessageReads: Int { lock.withLock { unbounded } }
    var waitingReads: Int { lock.withLock { waiting } }

    /// Traces every connection the store's pool reads through: the writer and each of its
    /// readers. A read lands on whichever reader is free, so tracing one reader saw the code
    /// under test only when it happened to get that one (the iPhone simulator often didn't).
    func install(on store: SQLiteMailStore) async throws {
        let pool = store.databasePool
        try await pool.writeWithoutTransaction { database in
            database.trace { [self] event in record(String(describing: event)) }
        }
        try await Task.detached { [self] in try traceEveryReader(of: pool) }.value
        // Since P5-r1 the message reads go to the store's core: record its requests too.
        RecordingCoreReader.install(on: store) { [self] kind, request in
            recordCore(kind, limited: kind == "Messages" || request["limit"] != nil,
                       waitingIntents: kind == "MailIntents" && request["waitingForNode"] != nil)
        }
    }

    /// A core request: the message reads (`Messages`, `MessagesQuery`) and the reader's open (`ConversationOpen`,
    /// plus a `MessageBody` per large body, since client-runtime C2) read bodies; `NotificationMessages` pages
    /// are bounded by their limit; a `MessagesQuery` without one is unbounded.
    /// A trigger on `body_text` fires on the core's body reads too, and one on `from messages` on its list reads
    /// (MailboxPage, MailboxCount, UnreadCounts: the GRDB list SQL until P5-r2). A `MailIntents` request with
    /// `waitingForNode` is the waiting-intent read (the GRDB `mail_intent_journal` SQL until P6-q); the
    /// `waitingForNode` trigger fires on it.
    private func recordCore(_ kind: String, limited: Bool, waitingIntents: Bool) {
        let callback = lock.withLock { () -> (@Sendable () -> Void)? in
            if Thread.isMainThread { mainReads += 1 }
            switch kind {
            case "Messages", "MessagesQuery":
                bodies += 1
                messages += 1
                if !limited { unbounded += 1 }
            case "ConversationOpen", "MessageBody":
                bodies += 1
            case "NotificationMessages", "MessageAccount":
                messages += 1
            default:
                break
            }
            if waitingIntents { waiting += 1 }
            let readsBodies = ["Messages", "MessagesQuery", "ThreadDetail", "ConversationOpen", "MessageBody"].contains(kind)
            let readsLists = ["MailboxPage", "MailboxCount", "UnreadCounts"].contains(kind)
            guard (trigger == "body_text" && readsBodies) || (trigger == "from messages" && readsLists)
                    || (trigger == Self.waitingIntentTrigger && waitingIntents) else { return nil }
            defer { action = nil }
            return action
        }
        callback?()
    }

    /// Opens every reader the pool allows at once, each held until all have arrived, so each
    /// one is a different connection, and traces it.
    private func traceEveryReader(of pool: DatabasePool) throws {
        let count = pool.configuration.maximumReaderCount
        let arrived = DispatchGroup(), finished = DispatchGroup()
        let failures = LockedCount()
        for _ in 0..<count { arrived.enter() }
        for _ in 0..<count {
            finished.enter()
            DispatchQueue.global().async { [self] in
                defer { finished.leave() }
                do {
                    try pool.read { database in
                        database.trace { [self] event in record(String(describing: event)) }
                        arrived.leave()
                        if arrived.wait(timeout: .now() + 10) == .timedOut { failures.increment() }
                    }
                } catch { failures.increment() }
            }
        }
        guard finished.wait(timeout: .now() + 20) == .success, failures.value == 0 else {
            throw TraceInstallError.readersUnavailable
        }
    }

    private enum TraceInstallError: Error { case readersUnavailable }

    private final class LockedCount: @unchecked Sendable {
        private let lock = NSLock()
        private var count = 0
        var value: Int { lock.withLock { count } }
        func increment() { lock.withLock { count += 1 } }
    }

    private func record(_ sql: String) {
        let sql = sql.lowercased()
        guard sql.contains("select") else { return }
        let callback = lock.withLock { () -> (@Sendable () -> Void)? in
            if sql.contains("body_text") || sql.contains("body_html") { bodies += 1 }
            if Thread.isMainThread { mainReads += 1 }
            if sql.contains("from mail_intent_journal") { waiting += 1 }
            if sql.contains("from messages") {
                messages += 1
                if !sql.contains("limit") { unbounded += 1 }
            }
            if let trigger, sql.contains(trigger) {
                defer { action = nil }
                return action
            }
            return nil
        }
        callback?()
    }
}

/// A core reader that reports each request (its kind and members) before passing it on: since P5-r1 the store's
/// message reads are core requests, which an app-DB SQL trace doesn't see.
struct RecordingCoreReader: CoreMailStoreReading {
    /// The core file's test reader core, looked up on every request: it closes and reopens with the stores on
    /// the file, so holding one would outlive it.
    let coreFile: String
    let record: @Sendable (_ kind: String, _ request: [String: Any]) -> Void

    private func inner() throws -> any CoreMailStoreReading {
        guard let reader = try TestCoreReaders.reader(forCoreFile: coreFile) else {
            throw CoreReadBoundaryError.noCoreReader(function: #function)
        }
        return reader
    }

    func callRaw(_ request: Data) throws -> Data {
        note(request)
        return try inner().callRaw(request)
    }

    func submitRaw(_ request: Data) async throws -> CoreAPIV1.ResponseEnvelope {
        note(request)
        return try await inner().submitRaw(request)
    }

    private func note(_ envelope: Data) {
        guard let object = try? JSONSerialization.jsonObject(with: envelope) as? [String: Any],
              let request = object["request"] as? [String: Any], let kind = request["kind"] as? String else { return }
        record(kind, request)
    }

    /// Installs a recorder for `store`'s core file, over its test reader core.
    static func install(on store: SQLiteMailStore, record: @escaping @Sendable (String, [String: Any]) -> Void) {
        guard let coreFile = store.coreStorePath else { return }
        CoreMailStoreReaders.install(RecordingCoreReader(coreFile: coreFile, record: record), forCoreFile: URL(fileURLWithPath: coreFile))
    }
}
