import Combine
import Foundation
import XCTest
@testable import PlainpostAccounts
@testable import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostOperations
@testable import PlainpostUI

/// The account settings page re-reads sync status on a timer and on store signals. These pin
/// what keeps that from looping or stalling the main thread (the iPhone watchdog kill of
/// 2026-11-16: the page re-read on every re-render, and store writers waited on main).
final class AccountSettingsRefreshTests: XCTestCase {
    private static let account = Account(
        id: AccountID("acc_refresh"), displayName: "Work", email: EmailAddress("me@example.com"),
        imapHost: "imap.example.com", imapPort: 993, smtpHost: "smtp.example.com", smtpPort: 587
    )

    private static func status(downloaded: Int) -> MailboxSyncStatus {
        MailboxSyncStatus(
            accountID: account.id, mailboxPath: "INBOX", phase: .idle, downloaded: downloaded,
            estimatedTotal: downloaded, complete: true, lastError: nil,
            updatedAt: Date(timeIntervalSinceReferenceDate: 800_000_000)
        )
    }

    /// What the store answers next.
    private final class Reads: @unchecked Sendable {
        private let lock = NSLock()
        private var value: [MailboxSyncStatus]
        init(_ value: [MailboxSyncStatus]) { self.value = value }
        var current: [MailboxSyncStatus] {
            get { lock.withLock { value } }
            set { lock.withLock { value = newValue } }
        }
    }

    @MainActor
    private func makeModel(reads: Reads) -> AccountSetupViewModel {
        return AccountSetupViewModel(
            setup: UnusedAccountSetup(),
            status: .connected(accountID: Self.account.id.rawValue),
            account: Self.account,
            accounts: [Self.account],
            mailboxSyncStatuses: [Self.status(downloaded: 10)],
            accountMailboxStatusProvider: { _ in reads.current }
        )
    }

    // An unchanged read publishes nothing, so the page doesn't re-render into another read.
    @MainActor
    func testUnchangedSyncStatusReadPublishesNothing() {
        let reads = Reads([Self.status(downloaded: 10)])
        let model = makeModel(reads: reads)
        var publishes = 0
        let subscription = model.objectWillChange.sink { publishes += 1 }
        defer { subscription.cancel() }

        model.refreshMailboxSyncStatuses()
        model.refreshMailboxSyncStatuses()
        XCTAssertEqual(publishes, 0)

        reads.current = [Self.status(downloaded: 11)]
        model.refreshMailboxSyncStatuses()
        XCTAssertEqual(publishes, 1)
        XCTAssertEqual(model.mailboxSyncStatuses, [Self.status(downloaded: 11)])
    }

    // A Smart Inbox batch posts `.operations` once per job claim: the page re-reads once per burst,
    // and never for another scope.
    @MainActor
    func testOperationChangeBurstReReadsOnce() async throws {
        let changes = PassthroughSubject<MailStoreChangeScope, Never>()
        var deliveries = 0
        let subscription = MailStoreChangeSignal.operationChangesPublisher(changes, interval: .milliseconds(100))
            .sink { deliveries += 1 }
        defer { subscription.cancel() }

        for _ in 0..<20 { changes.send(.operations) }
        changes.send(.mailbox)
        changes.send(.accounts)
        let deadline = ContinuousClock.now + .seconds(20)
        while deliveries == 0, ContinuousClock.now < deadline { try await Task.sleep(for: .milliseconds(20)) }
        try await Task.sleep(for: .milliseconds(300))
        XCTAssertEqual(deliveries, 1)

        changes.send(.mailbox)
        try await Task.sleep(for: .milliseconds(300))
        XCTAssertEqual(deliveries, 1)
    }

    // A store write posts its change from the writer's thread; the monitor must not make that
    // post wait for the main thread, or a busy main thread stalls every write.
    @MainActor
    func testBackgroundStoreChangePostDoesNotWaitForTheMainThread() async throws {
        let center = NotificationCenter()
        let monitor = MailStoreChangeMonitor(notificationCenter: center, observeDistributedNotifications: false)
        let posted = DispatchSemaphore(value: 0)

        DispatchQueue.global().async {
            center.post(
                name: MailStoreChangeSignal.notificationName, object: nil,
                userInfo: [MailStoreChangeSignal.scopeUserInfoKey: MailStoreChangeScope.operations.rawValue]
            )
            posted.signal()
        }
        // The main thread stays blocked: a main-queue observer would hold the post until this times out.
        XCTAssertEqual(posted.wait(timeout: .now() + 5), .success)

        let deadline = ContinuousClock.now + .seconds(20)
        while monitor.operationRevision == 0, ContinuousClock.now < deadline { try await Task.sleep(for: .milliseconds(10)) }
        XCTAssertEqual(monitor.operationRevision, 1)
    }
}

/// These tests never add or sync an account.
private struct UnusedAccountSetup: AccountSetupHandling {
    func addAccount(
        _ request: AccountSetupRequest,
        progress: @escaping @Sendable (AccountSetupProgress) async -> Void
    ) async throws -> AccountSetupResult {
        throw CancellationError()
    }

    func syncInbox(
        for account: Account,
        progress: @escaping @Sendable (IMAPSyncProgress) async -> Void
    ) async throws -> IMAPSyncResult {
        throw CancellationError()
    }
}
