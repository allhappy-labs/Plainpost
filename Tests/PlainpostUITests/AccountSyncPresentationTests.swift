import XCTest
import PlainpostNodeTransport
@testable import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostOperations
@testable import PlainpostUI

final class AccountSyncPresentationTests: XCTestCase {
    func testKeepOnDeviceMapsStoredValuesToTheNearestOption() {
        XCTAssertEqual(KeepOnDeviceOption.current(downloadCompleteHistory: true, keepDays: 30), .allMail)
        // H1: Legacy count-based account (keepDays == nil) shows its real state instead of "1 month",
        // so picking "1 month" triggers a real switch to 30 days.
        let legacy = KeepOnDeviceOption.current(downloadCompleteHistory: false, keepDays: nil, recentMessageLimit: 100)
        XCTAssertEqual(legacy, .recentMessages(100))
        XCTAssertEqual(legacy.title, "Last 100")
        XCTAssertEqual(KeepOnDeviceOption.pickerOptions(current: legacy).map(\.title),
                       ["Last 100", "1 month", "3 months", "6 months", "1 year", "All mail"])
        XCTAssertEqual(KeepOnDeviceOption.pickerOptions(current: .oneMonth).map(\.title),
                       ["1 month", "3 months", "6 months", "1 year", "All mail"])

        XCTAssertEqual(KeepOnDeviceOption.current(downloadCompleteHistory: false, keepDays: 14), .oneMonth)
        XCTAssertEqual(KeepOnDeviceOption.current(downloadCompleteHistory: false, keepDays: 60), .oneMonth)
        XCTAssertEqual(KeepOnDeviceOption.current(downloadCompleteHistory: false, keepDays: 61), .threeMonths)
        XCTAssertEqual(KeepOnDeviceOption.current(downloadCompleteHistory: false, keepDays: 180), .sixMonths)
        XCTAssertEqual(KeepOnDeviceOption.current(downloadCompleteHistory: false, keepDays: 365), .oneYear)
        XCTAssertEqual(KeepOnDeviceOption.standardOptions.map(\.title),
                       ["1 month", "3 months", "6 months", "1 year", "All mail"])
        XCTAssertEqual(KeepOnDeviceOption.standardOptions.map(\.days), [30, 90, 180, 365, nil])

        // Changing keepDays triggers a sync pass when complete history is off.
        let before = MailSyncPreferences(accountID: AccountID("a"), downloadCompleteHistory: false, keepDays: 30)
        let after = MailSyncPreferences(accountID: AccountID("a"), downloadCompleteHistory: false, keepDays: 180)
        XCTAssertEqual(SyncPreferenceSync.after(saving: after, over: before), .syncNow)
    }

    func testMailboxNamesAreFriendly() {
        XCTAssertEqual(MailboxDisplayName.name(for: "INBOX"), "Inbox")
        XCTAssertEqual(MailboxDisplayName.name(for: "[Gmail]/Sent Mail"), "Sent Mail")
        XCTAssertEqual(MailboxDisplayName.name(for: "INBOX.Receipts"), "Receipts")
        XCTAssertEqual(MailboxDisplayName.name(for: "Archive"), "Archive")
    }

    // With no estimate yet the download shows no "0 of 0" count.
    func testDownloadProgressWithoutAnEstimateSaysDownloading() {
        XCTAssertEqual(DownloadProgressText.text(downloaded: 0, estimatedTotal: 0), "Downloading")
        XCTAssertEqual(DownloadProgressText.text(downloaded: 0, estimatedTotal: nil), "Downloading")
        XCTAssertEqual(DownloadProgressText.text(downloaded: 12, estimatedTotal: 40), "Downloading \(12.formatted()) of \(40.formatted())")
    }

    // A folder sync that hasn't counted its messages yet shows no "0 of 0".
    func testAccountSyncProgressWithoutATotalSaysDownloading() {
        XCTAssertEqual(
            AccountSetupViewModel.syncProgressMessage(
                .syncingMailbox(path: "INBOX", phase: "recent-import", completed: 0, total: 0)
            ),
            "Downloading"
        )
        XCTAssertEqual(
            AccountSetupViewModel.syncProgressMessage(
                .syncingMailbox(path: "INBOX", phase: "recent-import", completed: 3, total: 40)
            ),
            "Downloading \(3.formatted()) of \(40.formatted()) messages"
        )
        XCTAssertEqual(AccountSetupViewModel.syncProgressMessage(.downloading(completed: 0, total: 0)), "No messages yet")
    }

    // The banner names the button it points at: Sign in again.
    @MainActor
    func testReauthorizationBannerAsksToSignInAgain() {
        for microsoft in [false, true] {
            let body = AccountReauthorizationPresentation.defaultMessage(microsoft: microsoft)
            XCTAssertTrue(body.hasSuffix("until you sign in again."), body)
            XCTAssertFalse(body.localizedCaseInsensitiveContains("reauthorize"), body)
        }
    }

    // A password account whose saved sign-in was set aside asks for its password again.
    @MainActor
    func testPasswordBannerAsksForThePasswordAgain() {
        let title = AccountReauthorizationPresentation.passwordTitle
        let body = AccountReauthorizationPresentation.passwordMessage
        XCTAssertEqual(title, "Enter your password again")
        XCTAssertTrue(body.hasSuffix("until you enter it again."), body)
        for jargon in ["reauthorize", "vault", "keychain", "credential"] {
            XCTAssertFalse(body.localizedCaseInsensitiveContains(jargon), body)
        }
    }

    // The account page's sign-in-again section: one step for each reason, the Microsoft one only where this build can
    // sign in with Microsoft, and the step waits while a sign-in is under way.
    func testReauthorizationOffersTheStepThatFixesIt() {
        typealias P = AccountReauthorizationPresentation
        let password = P.presentation(needsPasswordAgain: true, isGoogleOAuth: true, microsoftMessage: nil,
                                      microsoftSignInAvailable: true, isSigningIn: false)
        XCTAssertEqual(password.title, P.passwordTitle)
        XCTAssertEqual(password.action?.action, .changePassword)
        XCTAssertEqual(password.action?.title, AccountSignInPresenter.enterPasswordTitle)

        let google = P.presentation(needsPasswordAgain: false, isGoogleOAuth: true, microsoftMessage: nil,
                                    microsoftSignInAvailable: true, isSigningIn: false)
        XCTAssertEqual(google.title, P.googleTitle)
        XCTAssertEqual(google.action?.action, .useAppPassword)

        let microsoft = P.presentation(needsPasswordAgain: false, isGoogleOAuth: false, microsoftMessage: nil,
                                       microsoftSignInAvailable: true, isSigningIn: false)
        XCTAssertEqual(microsoft.message, P.defaultMessage(microsoft: true))
        XCTAssertEqual(microsoft.action?.title, AccountSignInPresenter.signInAgainTitle)
        XCTAssertEqual(microsoft.action?.isWorking, false)

        let waiting = P.presentation(needsPasswordAgain: false, isGoogleOAuth: false, microsoftMessage: "Denied.",
                                     microsoftSignInAvailable: true, isSigningIn: true)
        XCTAssertEqual(waiting.message, "Denied.")
        XCTAssertEqual(waiting.action?.title, AccountSignInPresenter.waitingForMicrosoftTitle)
        XCTAssertEqual(waiting.action?.isWorking, true)

        XCTAssertNil(P.presentation(needsPasswordAgain: false, isGoogleOAuth: false, microsoftMessage: nil,
                                    microsoftSignInAvailable: false, isSigningIn: false).action)

        // Under the section, the Sign-in row names the method and neither repeats the warning nor the step.
        let row = AccountSignInPresenter.presentation(
            provider: .gmail, method: .googleOAuth, state: .reauthorizationRequired, microsoftSignInAvailable: true)
        XCTAssertEqual(row.buttons.map(\.action), [.useAppPassword])
        let under = row.underReauthorization(google)
        XCTAssertEqual(under.method, row.method)
        XCTAssertNil(under.detail)
        XCTAssertTrue(under.buttons.isEmpty)
    }

    func testFolderStatusIsPlainLanguage() {
        func status(_ phase: MailboxSyncPhase, _ downloaded: Int, _ total: Int?, error: String? = nil) -> MailboxSyncStatus {
            MailboxSyncStatus(accountID: AccountID("a"), mailboxPath: "INBOX", phase: phase, downloaded: downloaded,
                              estimatedTotal: total, complete: false, lastError: error, updatedAt: Date())
        }
        XCTAssertEqual(MailboxSyncStatusText.text(status(.backfill, 1200, 5000)), "Downloading \(1200.formatted()) of \(5000.formatted())")
        XCTAssertEqual(MailboxSyncStatusText.text(status(.recentImport, 3, nil)), "Downloading")
        XCTAssertEqual(MailboxSyncStatusText.text(status(.failed, 0, nil, error: "IMAP NO [ALERT] x")), "Couldn't sync this folder")
        XCTAssertNil(MailboxSyncStatusText.text(status(.idle, 10, 10)))
    }

    @MainActor
    func testAccountSyncStatusNeverNamesADeviceOrAPath() {
        let model = AccountSetupViewModel.connectedPreview()
        XCTAssertFalse(model.syncStatusMessage.contains("iPhone"))
        XCTAssertFalse(model.syncStatusMessage.contains("Mac"))
        XCTAssertFalse(model.syncStatusMessage.contains("INBOX"))
        XCTAssertEqual(model.syncStatusMessage, "Up to date")
    }

    // The engine's syncs (feed refresh, instant updates) never pass through the settings model,
    // so its mailbox sync state, not the model's own sync, says the account has synced.
    func testDirectAccountStatusFollowsTheEnginesMailboxSync() {
        let now = Date(timeIntervalSinceReferenceDate: 800_000_000)
        func mailbox(_ path: String, ago: TimeInterval, error: String? = nil) -> MailboxSyncStatus {
            MailboxSyncStatus(accountID: AccountID("a"), mailboxPath: path, phase: .incremental, downloaded: 10,
                              estimatedTotal: 10, complete: true, lastError: error, updatedAt: now.addingTimeInterval(-ago))
        }
        func status(error: String? = nil, progress: IMAPSyncProgress? = nil, _ mailboxes: [MailboxSyncStatus],
                    syncedThisSession: Bool = false) -> String {
            DirectAccountSyncStatus.text(lastSyncError: error, progress: progress, mailboxStatuses: mailboxes,
                                         syncedThisSession: syncedThisSession, now: now)
        }
        XCTAssertEqual(status([]), "Not synced yet")
        XCTAssertEqual(status([], syncedThisSession: true), "Up to date")
        XCTAssertEqual(status([mailbox("INBOX", ago: 10)]), "Synced just now")
        // The newest error-free folder counts; a failing folder's later attempt doesn't.
        XCTAssertEqual(status([mailbox("INBOX", ago: 10, error: "x"), mailbox("Sent", ago: 600)]),
                       SyncNodeAccountSyncStatus.syncedText(now.addingTimeInterval(-600), now: now))
        XCTAssertEqual(status([mailbox("INBOX", ago: 10, error: "IMAP NO")]), "Couldn't sync")
        XCTAssertEqual(status(progress: .connecting, [mailbox("INBOX", ago: 10)]), "Connecting…")
        XCTAssertEqual(status(error: "Couldn't connect", progress: .connecting, [mailbox("INBOX", ago: 10)]),
                       "Couldn't connect")
    }

    // The Status follows the core's sync health, as the mailbox rows and the alerts do: quiet
    // while the core retries, the core's own reason once it is failing (docs/plans/2026-11-20-
    // sync-priority-and-health.md, #51).
    func testDirectAccountStatusFollowsTheCoresSyncHealth() {
        let now = Date(timeIntervalSinceReferenceDate: 800_000_000)
        let account = AccountID("a")
        func mailbox(ago: TimeInterval, error: String? = nil) -> MailboxSyncStatus {
            MailboxSyncStatus(accountID: account, mailboxPath: "INBOX", phase: .incremental, downloaded: 10,
                              estimatedTotal: 10, complete: true, lastError: error, updatedAt: now.addingTimeInterval(-ago))
        }
        func status(health: AccountSyncHealth?, hostPassError: String? = nil, error: String? = nil,
                    _ mailboxes: [MailboxSyncStatus], syncedThisSession: Bool = false) -> String {
            DirectAccountSyncStatus.text(lastSyncError: error, hostPassError: hostPassError, health: health,
                                         accountTitle: "me@example.com", progress: nil, mailboxStatuses: mailboxes,
                                         syncedThisSession: syncedThisSession, now: now)
        }
        let failing = AccountSyncHealth(
            accountID: account, state: .failing, since: now, failures: 3, problem: "authentication",
            action: "updatePassword", reason: "Gmail refused the app password for me@example.com.")
        let retrying = AccountSyncHealth(accountID: account, state: .retrying, since: now, failures: 1, problem: "other", action: "retry")
        let offline = AccountSyncHealth(accountID: account, state: .retrying, since: now, failures: 1, problem: "offline", action: "retry")
        let ok = AccountSyncHealth(accountID: account, state: .ok)
        let failedFolder = [mailbox(ago: 10, error: "IMAP NO")]

        // Failing: the core's reason, with what to do, ahead of the host's own words.
        XCTAssertEqual(status(health: failing, hostPassError: "Inbox sync failed.", failedFolder),
                       "Gmail refused the app password for me@example.com. Update it in Settings.")
        // A refused certificate is failing at once, with the core's sentence.
        let certificate = AccountSyncHealth(
            accountID: account, state: .failing, since: now, failures: 1, problem: "certificate",
            action: "checkServerSettings", reason: "Plainpost didn't connect to Example: its certificate isn't trusted.")
        XCTAssertEqual(status(health: certificate, failedFolder),
                       "Plainpost didn't connect to Example: its certificate isn't trusted. Check the account's server settings in Settings.")
        // Retrying: quiet, even with a failed pass and a folder error on record.
        XCTAssertEqual(status(health: retrying, hostPassError: "Inbox sync failed.", failedFolder), "Not updated yet · Plainpost will retry")
        XCTAssertEqual(status(health: offline, hostPassError: "Inbox sync failed.", failedFolder), "Offline · Plainpost will retry")
        // Retrying with an earlier good sync keeps saying so.
        XCTAssertEqual(status(health: retrying, hostPassError: "Inbox sync failed.", [mailbox(ago: 600), mailbox(ago: 10, error: "x")]),
                       SyncNodeAccountSyncStatus.syncedText(now.addingTimeInterval(-600), now: now))
        // Healthy: a stale folder error or host pass error is not a failure.
        XCTAssertEqual(status(health: ok, hostPassError: "Inbox sync failed.", failedFolder, syncedThisSession: true), "Up to date")
        // No health for the account (a pass that failed before the core ran it): the host's words stand in.
        XCTAssertEqual(status(health: nil, hostPassError: "Inbox sync failed.", failedFolder), "Inbox sync failed.")
        XCTAssertEqual(status(health: nil, failedFolder), "Couldn't sync")
        // A save error is the page's own, whatever the core says.
        XCTAssertEqual(status(health: ok, error: "Sync preferences could not be saved.", []), "Sync preferences could not be saved.")
    }

    func testNodeAccountStatusIsPlainLanguage() {
        XCTAssertEqual(NodeAccountSettingsPage.status(.ready), "On your own server")
        XCTAssertEqual(NodeAccountSettingsPage.status(.degraded), "Still syncing")
        XCTAssertEqual(NodeAccountSettingsPage.status(.authenticationRequired), "Needs sign-in")
        XCTAssertEqual(NodeAccountSettingsPage.status(.unknown), "Problem", "a state a newer Plainpost Sync reports is never Ready")
    }

    func testHistoryDownloadAppliesOnlyToTheHostsSelectedAccount() {
        let page = AccountID("page")
        XCTAssertTrue(AccountHistoryDownloadScope.appliesToPage(pageAccountID: page, hostAccountID: page))
        XCTAssertFalse(AccountHistoryDownloadScope.appliesToPage(pageAccountID: page, hostAccountID: AccountID("other")))
        XCTAssertFalse(AccountHistoryDownloadScope.appliesToPage(pageAccountID: page, hostAccountID: nil))
    }

    func testStatusRanksFailureThenThisAccountsHostProgressThenSyncStatus() {
        let page = AccountID("page")
        func status(error: String? = nil, host: String? = "Downloading", hostAccount: AccountID?) -> String {
            AccountHistoryDownloadScope.status(
                lastSyncError: error, hostStatus: host, pageAccountID: page,
                hostAccountID: hostAccount, syncStatusMessage: "Up to date"
            )
        }
        XCTAssertEqual(status(error: "Couldn't connect", hostAccount: page), "Couldn't connect")
        XCTAssertEqual(status(hostAccount: page), "Downloading")
        XCTAssertEqual(status(hostAccount: AccountID("other")), "Up to date")
        XCTAssertEqual(status(host: nil, hostAccount: page), "Up to date")
    }

    // A Sync Node account's Status is the Node's word, never this device's "Not synced yet".
    func testSyncNodeAccountStatusFollowsTheNode() {
        let now = Date(timeIntervalSinceReferenceDate: 800_000_000)
        let wording = NodeWording.current
        XCTAssertEqual(SyncNodeAccountSyncStatus.text(lastSyncError: nil, health: .ready, lastSyncedAt: nil, now: now, wording: wording),
                       SyncNodeAccountHealth.ready.title(wording))
        XCTAssertEqual(SyncNodeAccountSyncStatus.text(lastSyncError: nil, health: nil, lastSyncedAt: now.addingTimeInterval(-20), now: now),
                       "Synced just now")
        let twoMinutes = SyncNodeAccountSyncStatus.text(lastSyncError: nil, health: .ready, lastSyncedAt: now.addingTimeInterval(-120), now: now)
        XCTAssertTrue(twoMinutes.hasPrefix("Synced "), twoMinutes)
        XCTAssertTrue(twoMinutes.contains("2"), twoMinutes)
        // A Node problem outranks the last pass; a sync error outranks both.
        XCTAssertEqual(SyncNodeAccountSyncStatus.text(lastSyncError: nil, health: .cantSync, lastSyncedAt: now, now: now, wording: wording),
                       SyncNodeAccountHealth.cantSync.title(wording))
        XCTAssertEqual(SyncNodeAccountSyncStatus.text(lastSyncError: nil, health: .stillSyncing, lastSyncedAt: now, now: now, wording: wording),
                       "Still syncing")
        XCTAssertEqual(SyncNodeAccountSyncStatus.text(lastSyncError: "Couldn’t sync", health: .needsSignIn, lastSyncedAt: now, now: now),
                       "Couldn’t sync")
    }

    func testSyncNodeFoldersFooterSaysTheyAreThisDevicesBackup() {
        let footer = AccountFoldersPage.syncNodeFooter(.current)
        XCTAssertTrue(footer.contains("only while"), footer)
        XCTAssertTrue(footer.contains(ThisDevice.name), footer)
    }

    // A folder whose download finished keeps its phase until the next sync: it's done, not
    // "Downloading 415 of 415" (the iPhone showed this for days).
    func testFinishedFolderDownloadShowsNoProgress() {
        func status(_ phase: MailboxSyncPhase, complete: Bool, error: String? = nil) -> MailboxSyncStatus {
            MailboxSyncStatus(accountID: AccountID("a"), mailboxPath: "INBOX", phase: phase, downloaded: 415,
                              estimatedTotal: 415, complete: complete, lastError: error, updatedAt: Date())
        }
        XCTAssertNil(MailboxSyncStatusText.text(status(.backfill, complete: true)))
        XCTAssertNil(MailboxSyncStatusText.text(status(.recentImport, complete: true)))
        XCTAssertEqual(MailboxSyncStatusText.text(status(.backfill, complete: false)), DownloadProgressText.text(downloaded: 415, estimatedTotal: 415))
        XCTAssertEqual(MailboxSyncStatusText.text(status(.backfill, complete: true, error: "x")), "Couldn't sync this folder")
    }
}
