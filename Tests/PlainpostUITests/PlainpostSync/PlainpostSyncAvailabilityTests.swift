import Foundation
import XCTest
@testable import PlainpostUI

final class PlainpostSyncAvailabilityTests: XCTestCase {
    private func offered(_ info: [String: Any]?, env: [String: String] = [:]) -> Bool {
        PlainpostSyncAvailability.isTurnOnOffered(info: info, environment: env)
    }

    func testEraseMessageSaysReminder() {
        XCTAssertTrue(PlainpostSyncCopy.eraseMessage.hasPrefix("Mail with a reminder goes back"), PlainpostSyncCopy.eraseMessage)
        XCTAssertFalse(PlainpostSyncCopy.eraseMessage.lowercased().contains("snoozed"))
    }

    func testTheGateReadsTheBuildSetting() {
        XCTAssertTrue(offered(["PlainpostHostedSyncBeta": true]))
        XCTAssertTrue(offered(["PlainpostHostedSyncBeta": "YES"]))
        XCTAssertFalse(offered(["PlainpostHostedSyncBeta": "NO"]))
        XCTAssertFalse(offered(["PlainpostHostedSyncBeta": false]))
        XCTAssertFalse(offered(["PlainpostHostedSyncBeta": "$(PLAINPOST_HOSTED_SYNC_BETA)"]))
        XCTAssertFalse(offered([:]))
        XCTAssertFalse(offered(nil))
        XCTAssertFalse(offered([:], env: ["PLAINPOST_HOSTED_SYNC_BETA": "0"]))
        #if DEBUG
        XCTAssertTrue(offered([:], env: ["PLAINPOST_HOSTED_SYNC_BETA": "1"]))
        #else
        XCTAssertFalse(offered([:], env: ["PLAINPOST_HOSTED_SYNC_BETA": "1"]))
        #endif
    }

    func testTheJournalRoundTripsAndStartsEmpty() throws {
        let defaults = UserDefaults(suiteName: "plainpost-sync-journal-\(UUID().uuidString)")!
        let store = UserDefaultsPlainpostSyncJournalStore(defaults: defaults)
        XCTAssertEqual(store.load(), PlainpostSyncJournal())
        let journal = PlainpostSyncJournal(clientRequestID: UUID(), started: true, searchAnswered: true, accountsOffered: false, erasingTenantID: "t-1", appPasswordAccounts: ["a@x.com"], addAgainAccounts: ["b@x.com"])
        store.save(journal)
        XCTAssertEqual(store.load(), journal)
        XCTAssertEqual(UserDefaultsPlainpostSyncJournalStore.key, "plainpost.hostedSync.journal.v1")
        defaults.set(Data("not json".utf8), forKey: UserDefaultsPlainpostSyncJournalStore.key)
        XCTAssertEqual(store.load(), PlainpostSyncJournal())
    }

    func testCopyIsTheSpecsWords() {
        typealias C = PlainpostSyncCopy
        XCTAssertEqual(C.explainer, "Plainpost Sync keeps a copy of your mail on Plainpost\u{2019}s servers in the EU so it can work while your devices are off.")
        XCTAssertEqual(C.inviteInvalid, "That invite code doesn\u{2019}t work.")
        XCTAssertEqual(C.unreachable, "Couldn\u{2019}t reach Plainpost Sync.")
        XCTAssertEqual(C.setupDidntFinish, "Setting up didn\u{2019}t finish.")
        XCTAssertEqual(C.stages, ["Signing in", "Setting up Plainpost Sync", "Connecting your accounts", "Ready"])
        XCTAssertEqual(C.recoveryBeta, "If you lose all your devices you\u{2019}ll need to start over; your mail stays in your email account.")
        XCTAssertEqual(C.searchOff, "Off: search inside messages uses Gmail\u{2019}s or your mail server\u{2019}s own search, plus this device.")
        XCTAssertEqual(C.accountSuspended, "Plainpost Sync is turned off for this account. Email support@plainpost.dev.")
        XCTAssertEqual(C.supportEmailURL.absoluteString, "mailto:support@plainpost.dev")
        XCTAssertEqual(C.alreadyOn(platform: .iPhone), "Plainpost Sync is already on for your Apple ID. Open Plainpost on your Mac or other iPhone to add this iPhone.")
        XCTAssertEqual(C.alreadyOn(platform: .mac), "Plainpost Sync is already on for your Apple ID. Open Plainpost on your iPhone or other Mac to add this Mac.")
        XCTAssertEqual(C.staysOnDevice(email: "a@x.com", platform: .mac), "a@x.com stays on this Mac for now.")
        XCTAssertEqual(C.eraseFailed, "Erasing didn\u{2019}t finish. Try again.")
        XCTAssertEqual(C.privacyURL.absoluteString, "https://plainpost.dev/privacy")
        XCTAssertEqual(C.appPasswordsURL.absoluteString, "https://myaccount.google.com/apppasswords")
        XCTAssertEqual(C.twoStepVerificationURL.absoluteString, "https://myaccount.google.com/signinoptions/twosv")
        let date = Date(timeIntervalSince1970: 1_800_000_000)
        XCTAssertEqual(C.startOverBanner(erasesAt: date), "Someone chose Start over for your Plainpost Sync. It will be erased on \(date.formatted(date: .long, time: .omitted)).")
        // Every string: no ASCII apostrophe, no internal names.
        var strings = C.stages + [
            C.explainer, C.turnOn, C.notNow, C.signInCancelled, C.inviteTitle, C.inviteInvalid, C.unreachable, C.setupDidntFinish, C.tryAgain,
            C.finishConnecting, C.appPasswordRejected, C.cantUseYet, C.outlookNotSetUp, C.askAdminTitle, C.askAdminMessage, C.shareAdminLink, C.gmailStep, C.openAppPasswords, C.turnItOnFirst, C.organizationBlocks,
            C.appPasswordPrompt, C.appPasswordLocalCheck, C.signInAlertNote, C.calendarNote, C.revokeAppPassword, C.recoveryBeta,
            C.searchTitle, C.searchDefault, C.searchOn, C.searchOff, C.searchLater, C.ready, C.syncingMail, C.paused, C.renew, C.updatePayment, C.dismissBanner, C.accessLapsed, C.pausedDetail(erasesAt: nil), C.pausedDetail(erasesAt: date), C.grace(pausesAt: date), C.accountSuspended,
            C.eraseFinishing, C.eraseDone, C.eraseTitle, C.eraseMessage, C.eraseFailed, C.downloadFailed,
            C.startOverOffer, C.startOverButton, C.startOverTitle, C.startOverMessage, C.startOverFailed, C.keepMyData, C.startOverCancelled, C.keepFailed,
            C.schedulingLimitReached, C.sendingLimitReached,
            C.startOverScheduled(erasesAt: date), C.startOverBanner(erasesAt: date),
            C.needsAppPassword(email: "a@x.com"), C.addAgain(email: "a@x.com"),
        ]
        for platform in [C.Platform.iPhone, .mac] {
            strings += [C.alreadyOn(platform: platform), C.turnOnAgain(platform: platform), C.staysOnDevice(email: "a@x.com", platform: platform)]
        }
        for text in strings {
            XCTAssertFalse(text.contains("'"), text)
            for word in ["Node", "Central", "tenant", "cell", "Sync Control", "OpenBao", "trust"] {
                XCTAssertNil(text.range(of: "\\b\(word)\\b", options: [.regularExpression, .caseInsensitive]), "\(word) in \(text)")
            }
        }
        XCTAssertEqual(C.searchTitle, "Search inside messages")
        XCTAssertEqual(C.ready, "Remind Me and Send Later are on.")
        XCTAssertEqual(C.eraseFinishing, "Finishing up: returning snoozed mail to your inbox.")
        XCTAssertEqual(C.eraseDone, "Your messages are deleted now. Backup copies are deleted within 30 days.")
    }

    func testTheSendingLimitReasonHasItsOwnWordsForSchedulingAndSending() {
        typealias C = PlainpostSyncCopy
        XCTAssertEqual(C.sendingLimitMessage(reason: "sending_limit_reached", context: .scheduling), "You\u{2019}ve scheduled as many messages as Plainpost Sync allows today. Try again tomorrow.")
        XCTAssertEqual(C.sendingLimitMessage(reason: "sending_limit_reached", context: .sending), "This message has more recipients than Plainpost Sync allows.")
        XCTAssertNil(C.sendingLimitMessage(reason: "something_else", context: .sending))
    }
}
