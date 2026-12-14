import PlainpostCore
import PlainpostDB
import XCTest
@testable import PlainpostUI

/// Both apps' wording of a sync's work and health (docs/plans/2026-11-20-sync-priority-and-health.md).
final class SyncStatusPresentationTests: XCTestCase {
    private static let us = Locale(identifier: "en_US")
    private let account = AccountID("acc")

    func testMailboxNames() {
        XCTAssertEqual(SyncStatusPresentation.mailboxName(path: "INBOX", name: "INBOX"), "Inbox")
        XCTAssertEqual(SyncStatusPresentation.mailboxName(path: "[Gmail]/Sent Mail", name: nil), "Sent Mail")
        XCTAssertEqual(SyncStatusPresentation.mailboxName(path: "INBOX.Archive", name: nil), "Archive")
        XCTAssertEqual(SyncStatusPresentation.mailboxName(path: "[Gmail]/Sent Mail", name: "Sent"), "Sent")
    }

    func testActivityLineNamesTheMailbox() {
        func line(_ activity: AccountSyncProgress.Activity?, _ completed: Int?, _ total: Int?, path: String = "[Gmail]/Sent Mail") -> String? {
            SyncStatusPresentation.activityLine(AccountSyncProgress(
                accountID: account, completed: completed, total: total, isFirstSync: false,
                mailboxPath: path, mailboxName: "Sent Mail", activity: activity), locale: Self.us)
        }
        XCTAssertEqual(line(.downloading, 200, 808), "Downloading Sent Mail · 200 of 808")
        XCTAssertEqual(line(.history, 1_200, 9_000), "Downloading Sent Mail history · 1,200 of 9,000")
        XCTAssertEqual(line(.downloading, nil, nil), "Downloading Sent Mail…")
        XCTAssertEqual(line(.checking, nil, nil, path: "INBOX"), "Checking Inbox…")
        XCTAssertNil(SyncStatusPresentation.activityLine(AccountSyncProgress(accountID: account, completed: 1, total: 2, isFirstSync: false)))
    }

    /// Only a failing health shows; a transient failure the core still retries shows nothing.
    func testOnlyAFailingHealthIsAProblem() throws {
        XCTAssertNil(SyncStatusPresentation.problem(AccountSyncHealth(accountID: account, state: .ok), accountTitle: "me@example.com"))
        XCTAssertNil(SyncStatusPresentation.problem(
            AccountSyncHealth(accountID: account, state: .retrying, failures: 2, problem: "offline", action: "retry", reason: "Offline."),
            accountTitle: "me@example.com"))
        let refused = try XCTUnwrap(SyncStatusPresentation.problem(AccountSyncHealth(
            accountID: account, state: .failing, since: Date(timeIntervalSince1970: 100), failures: 1, problem: "passwordRefused",
            action: "updatePassword", reason: "Gmail refused the app password for me@gmail.com."), accountTitle: "me@gmail.com"))
        XCTAssertEqual(refused.title, "Couldn't sync me@gmail.com")
        XCTAssertEqual(refused.message, "Gmail refused the app password for me@gmail.com. Update it in Settings.")
        XCTAssertTrue(refused.opensSettings)
        XCTAssertTrue(refused.alerts)
        XCTAssertEqual(refused.episode, "passwordRefused@100")
        let offline = try XCTUnwrap(SyncStatusPresentation.problem(AccountSyncHealth(
            accountID: account, state: .failing, since: Date(timeIntervalSince1970: 100), failures: 4, problem: "offline",
            action: "retry", reason: "Plainpost can't reach Gmail. Check your internet connection."), accountTitle: "me@gmail.com"))
        XCTAssertEqual(offline.message, "Plainpost can't reach Gmail. Check your internet connection. Plainpost keeps trying.")
        XCTAssertFalse(offline.alerts, "a connection that's down raises no notification")
        XCTAssertFalse(offline.opensSettings)
    }

    /// A persistent actionable failure is announced once per episode, not again on the next
    /// failed pass, after a relaunch, or from a second window at the same moment; a moment
    /// offline withdraws nothing; it is withdrawn once the account syncs, or when the account
    /// goes.
    func testSyncFailureAlertsAnnounceOncePerEpisode() async throws {
        let suite = "SyncStatusPresentationTests.\(UUID().uuidString)"
        defer { UserDefaults(suiteName: suite)?.removePersistentDomain(forName: suite) }
        let scheduler = AlertRecorder()
        let refused = AccountSyncHealth(accountID: account, state: .failing, since: Date(timeIntervalSince1970: 100), failures: 1,
                                        problem: "passwordRefused", action: "updatePassword", reason: "Gmail refused the app password.")
        let alerts = SyncFailureAlerts(scheduler: scheduler, suiteName: suite)
        let titles = [account: "me@gmail.com"]
        async let first: Void = alerts.reconcile([refused], titles: titles)
        async let second: Void = alerts.reconcile([refused], titles: titles)
        _ = await (first, second)
        await alerts.reconcile([refused], titles: [account: "me@gmail.com"])
        await SyncFailureAlerts(scheduler: scheduler, suiteName: suite).reconcile([refused], titles: [:])
        var scheduled = await scheduler.scheduled
        XCTAssertEqual(scheduled.map(\.id), ["sync-failed-acc"], "one alert per episode, across windows and relaunches")
        XCTAssertEqual(scheduled.first?.body, "Gmail refused the app password. Update it in Settings.")

        // Offline for long on another account: shown in the app, never announced; a retrying
        // health on the announced account withdraws nothing.
        let offline = AccountSyncHealth(accountID: AccountID("other"), state: .failing, since: Date(), failures: 5,
                                        problem: "offline", action: "retry", reason: "Offline.")
        let retrying = AccountSyncHealth(accountID: account, state: .retrying, since: Date(), failures: 1, problem: "offline")
        await alerts.reconcile([retrying, offline], titles: [:])
        scheduled = await scheduler.scheduled
        var withdrawn = await scheduler.withdrawn
        XCTAssertEqual(scheduled.count, 1)
        XCTAssertEqual(withdrawn, [])

        await alerts.reconcile([AccountSyncHealth(accountID: account, state: .ok), offline], titles: [:])
        withdrawn = await scheduler.withdrawn
        XCTAssertEqual(withdrawn, ["sync-failed-acc"])
        // A new episode later is announced again; the account's removal withdraws it.
        await alerts.reconcile([AccountSyncHealth(accountID: account, state: .failing, since: Date(timeIntervalSince1970: 900),
                                                  failures: 1, problem: "passwordRefused", action: "updatePassword", reason: "R.")],
                               titles: [:])
        scheduled = await scheduler.scheduled
        XCTAssertEqual(scheduled.count, 2)
        await alerts.reconcile([offline], titles: [:])
        withdrawn = await scheduler.withdrawn
        XCTAssertEqual(withdrawn, ["sync-failed-acc", "sync-failed-acc"])
    }

    func testRetryNote() {
        XCTAssertNil(SyncStatusPresentation.retryNote([AccountSyncHealth(accountID: account, state: .ok)]))
        XCTAssertEqual(SyncStatusPresentation.retryNote([AccountSyncHealth(accountID: account, state: .retrying, problem: "offline")]),
                       "Offline · Plainpost will retry")
        XCTAssertEqual(InboxStatusLine.phoneText(bulkCommit: nil, activities: [], retryNote: "Offline · Plainpost will retry"),
                       "Offline · Plainpost will retry")
        XCTAssertEqual(InboxStatusLine.macText(bulkCommit: nil, activities: [], fallback: "Auto Done", retryNote: "N"), "N")
    }

    /// The core's health replaces the generic failure rows: one failure, with its reason.
    @MainActor
    func testHealthFailureReplacesTheGenericRows() throws {
        let problem = try XCTUnwrap(SyncStatusPresentation.problem(AccountSyncHealth(
            accountID: account, state: .failing, since: Date(), failures: 1, problem: "passwordRefused", action: "updatePassword",
            reason: "Gmail refused the app password."), accountTitle: "me@gmail.com"))
        let host = MailActivity.hostSyncFailure(accountTitle: "me@gmail.com", message: "Mail sync failed.")
        let activities = MailActivityCoordinator.activities(
            smartInbox: nil, syncState: .failure(message: "Inbox sync failed."), isSyncing: false,
            host: [host], health: [MailActivity.healthFailure(problem)]
        )
        XCTAssertEqual(activities.map(\.id), ["sync-health-acc"])
        XCTAssertEqual(activities.first?.failureMessage, "Gmail refused the app password. Update it in Settings.")
        XCTAssertEqual(activities.first?.retry, true)
        // Without a health failure, the host's and Sync now's rows show as before.
        XCTAssertEqual(MailActivityCoordinator.activities(
            smartInbox: nil, syncState: .failure(message: "Inbox sync failed."), isSyncing: false, host: [host]
        ).map(\.id), [MailActivity.hostSyncFailureID, "sync-failure"])
    }
}

private actor AlertRecorder: LocalNotificationScheduling {
    private(set) var scheduled: [PlainpostNotification] = []
    private(set) var withdrawn: [String] = []
    func schedule(_ notification: PlainpostNotification) async throws { scheduled.append(notification) }
    func withdraw(ids: [String]) async { withdrawn += ids }
}
