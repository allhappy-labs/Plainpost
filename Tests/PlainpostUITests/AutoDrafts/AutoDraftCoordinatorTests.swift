import Foundation
import GRDB
import PlainpostCore
import PlainpostDB
import PlainpostOperations
import PlainpostTestSupport
@testable import PlainpostUI
import XCTest

/// What gets queued after a Smart Inbox pass. Nothing here reaches a provider.
@MainActor
final class AutoDraftCoordinatorTests: XCTestCase {
    private final class Queue { var ids: [MessageID] = []; var providers: Set<String> = [] }

    private func makeStore(messages: Int) throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("auto-draft-run")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.seedTestAccount("acc", displayName: "Me", email: "me@x.example")
        try store.databasePool.write { database in
            for index in 0..<messages {
                try database.executeAppMail(sql: """
                    INSERT INTO messages(id, account_id, thread_id, from_email, subject, preview, body_text, smart_category,
                        smart_requires_action, mailbox_path, sent_at)
                    VALUES (?, 'acc', ?, 'anna@x.example', 'S', '', 'B', 'personal', 1, 'INBOX', ?)
                    """, arguments: ["m\(index)", "t\(index)", Date().timeIntervalSince1970 - 3_600 - Double(index)])
            }
        }
        return store
    }

    private func coordinator(
        _ store: SQLiteMailStore, queue: Queue, provider: String = "openrouter", available: Bool = true,
        settings: AutoDraftSettings = .init(isEnabled: true, dailyCap: 30), lowPower: Bool = false, away: Bool = false,
        now: Date = Date()
    ) -> AutoDraftCoordinator {
        AutoDraftCoordinator(
            store: store, settings: { settings }, provider: { (id: provider, isAvailable: available) },
            isLowPowerMode: { lowPower },
            isAway: { away },
            enqueue: { ids, providerID in queue.ids += ids; queue.providers.insert(providerID) },
            now: { now }
        )
    }

    /// Review focus: the 31st eligible message that day gets no job, and isn't deferred.
    func testCapCountsAttemptsOnlyForPaidProviderAndResetsAtLocalMidnight() async throws {
        let store = try makeStore(messages: 31)
        let queue = Queue()
        await coordinator(store, queue: queue).run()
        XCTAssertEqual(queue.ids.count, 30)
        XCTAssertFalse(queue.ids.contains(MessageID("m30")), "newest first: the oldest is over the cap")
        XCTAssertEqual(try store.autoDraftCandidates(now: Date(), limit: 100).count, 30, "m30 is skipped for good")
        let tomorrow = try XCTUnwrap(Calendar.current.date(byAdding: .day, value: 1, to: Date()))
        XCTAssertTrue(try store.consumeAutoDraftBudget(day: AutoDraftBudget.day(for: Date(), calendar: .current), cap: 30))
        XCTAssertEqual(try store.autoDraftUsage(day: AutoDraftBudget.day(for: tomorrow, calendar: .current)), 0, "a new local day starts at 0")

    }

    func testFreeProviderIsNotCapped() async throws {
        let store = try makeStore(messages: 31)
        let queue = Queue()
        await coordinator(store, queue: queue, provider: "foundation", settings: .init(isEnabled: true, dailyCap: 0)).run()
        XCTAssertEqual(queue.ids.count, 31)
        XCTAssertEqual(queue.providers, ["foundation"])
        XCTAssertEqual(try store.autoDraftUsage(day: AutoDraftBudget.day(for: Date(), calendar: .current)), 0)
    }

    func testCapZeroQueuesNothing() async throws {
        let store = try makeStore(messages: 2)
        let queue = Queue()
        await coordinator(store, queue: queue, settings: .init(isEnabled: true, dailyCap: 0)).run()
        XCTAssertEqual(queue.ids, [])
        XCTAssertEqual(try store.autoDraftCandidates(now: Date(), limit: 10).count, 2, "not used up: the limit may be raised")
    }

    func testARunningJobCountsOnce() async throws {
        let store = try makeStore(messages: 3)
        let day = AutoDraftBudget.day(for: Date(), calendar: .current)
        XCTAssertTrue(try store.consumeAutoDraftBudget(day: day, cap: 2))
        let running = try store.enqueueJob(PlainpostJobRequest(
            kind: .aiOperation,
            payloadJSON: String(decoding: try JSONEncoder().encode(PlainpostAIOperationInput(operation: .autoDraft, recordID: "m0", providerID: "openrouter")), as: UTF8.self),
            idempotencyKey: SQLiteMailStore.autoDraftJobKeyPrefix + "m0"
        ))
        _ = try store.claimNextJob(allowedKinds: [.aiOperation])
        XCTAssertEqual(try store.job(id: running.id).state, .running)
        XCTAssertEqual(try store.unfinishedAutoDraftJobCount(), 0, "its call is already in today's count")
    }

    func testAProviderChangeDuringTheRunQueuesNothing() async throws {
        let store = try makeStore(messages: 1)
        let queue = Queue()
        var reads = 0
        let coordinator = AutoDraftCoordinator(
            store: store, settings: { .init(isEnabled: true, dailyCap: 30) },
            provider: { reads += 1; return (id: reads == 1 ? "foundation" : "off", isAvailable: true) },
            isLowPowerMode: { false },
            enqueue: { ids, providerID in queue.ids += ids; queue.providers.insert(providerID) }
        )
        await coordinator.run()
        XCTAssertEqual(queue.ids, [])
    }

    func testNothingQueuedWhenOffUnavailableToggledOffOrLowPower() async throws {
        let store = try makeStore(messages: 2)
        let queue = Queue()
        await coordinator(store, queue: queue, provider: "off").run()
        await coordinator(store, queue: queue, available: false).run()
        await coordinator(store, queue: queue, settings: .init(isEnabled: false, dailyCap: 30)).run()
        await coordinator(store, queue: queue, lowPower: true).run()
        XCTAssertEqual(queue.ids, [])
        XCTAssertEqual(try store.autoDraftCandidates(now: Date(), limit: 10).count, 2, "none of these used the messages up")
    }

    /// On the iPhone drafts are written only while the app is open: no AI in the background.
    func testNothingQueuedWhileTheAppIsAway() async throws {
        let store = try makeStore(messages: 2)
        let queue = Queue()
        await coordinator(store, queue: queue, away: true).run()
        XCTAssertEqual(queue.ids, [])
        await coordinator(store, queue: queue).run()
        XCTAssertEqual(queue.ids.count, 2, "back in the app, the same messages are queued")
    }

    /// Jobs queued before the iPhone app went to the background don't run there: they're
    /// cancelled, and the same messages are queued again once the app is back.
    func testGoingAwayCancelsQueuedJobsAndBackQueuesThemAgain() async throws {
        let store = try makeStore(messages: 2)
        for index in 0..<2 {
            let input = PlainpostAIOperationInput(operation: .autoDraft, recordID: "m\(index)", providerID: "openrouter", enqueueOnly: false)
            _ = try store.enqueueJob(PlainpostJobRequest(
                kind: .aiOperation, payloadJSON: String(decoding: try JSONEncoder().encode(input), as: UTF8.self),
                priority: 1, maxAttempts: 2, idempotencyKey: SQLiteMailStore.autoDraftJobKeyPrefix + "m\(index)"
            ))
        }
        let queue = Queue()
        let coordinator = coordinator(store, queue: queue)
        coordinator.appWentAway()
        XCTAssertEqual(try store.unfinishedAutoDraftJobCount(), 0, "nothing queued runs in the background")
        await coordinator.run()
        XCTAssertEqual(Set(queue.ids), [MessageID("m0"), MessageID("m1")], "back in the app, they're queued again")
    }

    /// Going away cancels only what hasn't started: a job already running finishes, and isn't
    /// paid for twice by being queued again.
    func testGoingAwayLeavesARunningJobAlone() async throws {
        let store = try makeStore(messages: 2)
        for index in 0..<2 {
            let input = PlainpostAIOperationInput(operation: .autoDraft, recordID: "m\(index)", providerID: "openrouter", enqueueOnly: false)
            _ = try store.enqueueJob(PlainpostJobRequest(
                kind: .aiOperation, payloadJSON: String(decoding: try JSONEncoder().encode(input), as: UTF8.self),
                priority: 1, maxAttempts: 2, idempotencyKey: SQLiteMailStore.autoDraftJobKeyPrefix + "m\(index)"
            ))
        }
        let running = try XCTUnwrap(try store.claimNextJob())
        coordinator(store, queue: Queue()).appWentAway()
        XCTAssertEqual(try store.unfinishedAutoDraftJobCount(), 0, "the queued one is cancelled")
        XCTAssertEqual(try store.job(id: running.id).state, .running, "the running job is left to finish")
    }

    /// Auto Drafts runs where its card shows: the Mac and the iPhone, not the iPad.
    func testAutoDraftsRunOnTheMacAndTheIPhoneOnly() {
        XCTAssertTrue(PlainpostAppRuntime.hasComposeParity(isMac: true, isPhone: false))
        XCTAssertTrue(PlainpostAppRuntime.hasComposeParity(isMac: false, isPhone: true))
        XCTAssertFalse(PlainpostAppRuntime.hasComposeParity(isMac: false, isPhone: false))
    }

    func testIsPaidOnlyForOpenRouter() {
        XCTAssertTrue(AIProviderSelection.isPaid("openrouter"))
        XCTAssertFalse(AIProviderSelection.isPaid("foundation"))
        XCTAssertFalse(AIProviderSelection.isPaid("off"))
    }

    func testChangingProviderTellsTheRuntime() throws {
        let name = "auto-draft-provider-\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: name))
        defer { defaults.removePersistentDomain(forName: name) }
        let model = AIProviderSettingsViewModel.production(
            preferenceStore: UserDefaultsAIProviderPreferenceStore(defaults: defaults), remoteStores: [:]
        )
        var changes = 0
        model.didChangeProvider = { changes += 1 }
        model.selectProvider("off")
        XCTAssertEqual(changes, 1)
        model.selectProvider("off")
        XCTAssertEqual(changes, 1)
    }
}
