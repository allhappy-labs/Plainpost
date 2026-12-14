import Foundation
import PlainpostCore
import PlainpostDB
@testable import PlainpostUI
import SQLite3
import XCTest

/// The iPhone's compose extras stay off the iPad, which shows neither the card nor the row.
@MainActor
final class MobileComposeParityHostedTests: XCTestCase {
    /// "After marking Done" does nothing on the iPad, which keeps General for Appearance.
    func testIPadGeneralHasNoAfterDone() {
        XCTAssertTrue(GeneralSettingsPage.showsAfterDone(isPhone: true))
        XCTAssertFalse(GeneralSettingsPage.showsAfterDone(isPhone: false))
    }

    /// Setup's words name the device in hand: an iPad isn't an iPhone.
    func testSetupNamesTheIPad() {
        XCTAssertEqual(OnboardingCopy.deviceWord(isPad: true), "this iPad")
        XCTAssertEqual(OnboardingCopy.deviceWord(isPad: false), "this iPhone")
        XCTAssertEqual(OnboardingCopy.thisDevice, "this iPhone", "on the iPhone simulator")
    }

    func testIPadSettingsHaveNoSignatures() {
        XCTAssertTrue(PlainpostSettingsGroup.mailSections(isPhone: true).contains(.signatures))
        XCTAssertFalse(PlainpostSettingsGroup.mailSections(isPhone: false).contains(.signatures))
    }

    /// With the toggle off nothing is queued; on, the same mail is. The second half shows the test
    /// can fail.
    func testAutoDraftsToggleOffRunsNothing() async throws {
        let store = try makeStore()
        let suite = "auto-drafts-hosted-\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        addTeardownBlock { defaults.removePersistentDomain(forName: suite) }
        var queued: [MessageID] = []
        let coordinator = AutoDraftCoordinator(
            store: store, settings: { AutoDraftSettings.load(from: defaults) },
            provider: { (id: "foundation", isAvailable: true) }, isLowPowerMode: { false },
            enqueue: { ids, _ in queued += ids }
        )
        await coordinator.run()
        XCTAssertEqual(queued, [], "off by default: nothing queued")
        defaults.set(true, forKey: AutoDraftSettings.enabledKey)
        await coordinator.run()
        XCTAssertEqual(queued, [MessageID("m1")])
    }

    /// A hosted test store reads the moved tables through a real reader core on its own core directory
    /// (P5-r0b): the host app installs the factory when its core starts under XCTest
    /// (`IOSCoreMailEngine.installTestReaders`), since this bundle can't link `PlainpostCoreTestSupport`.
    func testAHostedTestStoreReadsThroughAReaderCore() throws {
        let store = try makeStore()
        // The message has no membership or thread row: an every-account read returns it alone.
        XCTAssertEqual(try store.coreReads().threadDetail(messageID: MessageID("m1"), scope: .all).map(\.subject), ["S"])
        XCTAssertNil(CoreMailStoreReaders.installedReader(forCoreFile: try XCTUnwrap(store.coreStorePath)),
                     "the host's test reader, not an install")
    }

    /// One account and one Inbox message that needs an answer, written straight to the file.
    private func makeStore() throws -> SQLiteMailStore {
        let url = FileManager.default.temporaryDirectory.appendingPathComponent("auto-draft-hosted-\(UUID().uuidString).sqlite")
        addTeardownBlock { try? FileManager.default.removeItem(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        var database: OpaquePointer?
        XCTAssertEqual(sqlite3_open(url.path, &database), SQLITE_OK)
        defer { sqlite3_close(database) }
        // The split store's messages are in its core file (P4-f0), its account in the core's registry (CR-10).
        let core = SQLiteMailStore.testCoreStorePath(forDatabaseAt: url.path).replacingOccurrences(of: "'", with: "''")
        XCTAssertEqual(sqlite3_exec(database, "ATTACH DATABASE '\(core)' AS core", nil, nil, nil), SQLITE_OK)
        let sent = Int(Date().timeIntervalSince1970) - 3_600
        let sql = """
            INSERT INTO core.core_accounts(account_id, email, display_name, username, auth_kind, imap_host, imap_port,
                imap_security, smtp_host, smtp_port, smtp_security, created_at, updated_at)
            VALUES ('acc', 'me@x.example', 'Me', 'me@x.example', 'password', 'imap', 993, 'ssl', 'smtp', 587, 'startTLS', 0, 0);
            INSERT INTO messages(id, account_id, thread_id, from_email, subject, preview, smart_category,
                smart_requires_action, mailbox_path, sent_at)
            VALUES ('m1', 'acc', 't1', 'anna@x.example', 'S', '', 'personal', 1, 'INBOX', \(sent));
            INSERT INTO message_bodies(message_id, body_text) VALUES ('m1', 'B');
            """
        XCTAssertEqual(sqlite3_exec(database, sql, nil, nil, nil), SQLITE_OK, String(cString: sqlite3_errmsg(database)))
        return store
    }
}

/// The pieces the iPhone now shares with the Mac, checked on the iPhone build: the row's chips,
/// a Drafts row's names, the drawer's Not Sent and a label change's Undo text.
@MainActor
final class MobileSharedMailListTests: XCTestCase {
    func testChipsDraftsAndNotSentReadAsBefore() {
        let chips = MailRowLabelChips(["Work", "Receipts", "Travel"])
        XCTAssertEqual(chips.shown, ["Work", "Receipts"])
        XCTAssertEqual(chips.overflowText, "+1")
        let draft = Draft(
            id: DraftID("drf_ios"), accountID: AccountID("acc"), from: EmailAddress("me@example.com"),
            to: [EmailAddress("ada@example.com")], cc: [], bcc: [], subject: "Plans", bodyPlain: "Friday?",
            createdBy: "local-user", aiGenerated: false, sourceThreadID: nil, recipientNames: ["ada@example.com": "Ada Lovelace"]
        )
        let content = MailRowContent.draft(draft, problem: .notSent(reason: nil))
        XCTAssertEqual(content.title, "Ada Lovelace")
        XCTAssertEqual(content.note?.identifier, "draft.send-problem")
        let rows = MobileDrawerModel(.init(notSentCount: 1)).mailboxes.map(\.id)
        XCTAssertEqual(rows, ["inbox", "starred", "notSent", "done", "reminders", "muted"])
        XCTAssertEqual(MailLabelChange(labelID: "w", title: "Work", selected: true, changed: ["a"]).toastTitle, "Labeled Work")
        XCTAssertEqual(MailSelectionAction.remindMe.title, "Remind Me")
        XCTAssertEqual(MailSelectionAction.done.systemImage, "checkmark")
    }
}
