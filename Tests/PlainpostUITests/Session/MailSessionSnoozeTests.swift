import XCTest
@testable import PlainpostCore
@testable import PlainpostUI
import PlainpostRuntimeTestSupport

@MainActor
final class MailSessionSnoozeTests: XCTestCase {
    private let node = AccountID("acc")
    private let direct = AccountID("acc_direct")

    private func model(gate: any SyncNodeFeatureGating) -> SnoozedMailModel {
        SnoozedMailModel(
            scheduling: FakeNodeSchedulingClient(),
            gate: gate,
            accounts: { [node] in [node] },
            target: { id, account in SnoozeTarget(messageID: id, accountID: account, subject: "Plans", sender: "Ada") }
        )
    }

    private func row(_ id: String, account: AccountID?) -> MessageRowModel {
        MessageRowModel(
            id: id, sender: "ada@example.test", senderDisplayName: "Ada Lovelace", subject: "Engine notes", preview: "",
            category: .personal, categoryLabel: "", isUnread: true, isPinned: false, dateLabel: "09:00", actions: [],
            accountID: account
        )
    }

    func testInstallingKeepsTheModel() {
        let session = MailSession.preview()
        let model = model(gate: FakeSyncNodeFeatureGate([.snooze: .available]))
        session.installSnoozedMail(model)
        XCTAssertTrue(session.snoozedMail === model)
    }

    func testRemindMenuEntryVisibleOnDirectAccount() throws {
        let session = MailSession.preview()
        let gate = PerAccountFeatureGate { _, _ in .hidden }
        session.installSnoozedMail(model(gate: gate), gate: gate)
        let entry = try XCTUnwrap(session.snoozeRowEntry(for: row("d1", account: direct)))
        XCTAssertEqual(entry.title, "Remind Me…")
        XCTAssertEqual(entry.systemImage, "clock")
        XCTAssertTrue(entry.isEnabled)
    }

    func testASnoozedRowOpensTheConversationAsThisDeviceKnowsIt() {
        let session = MailSession.preview()
        let row = SnoozedRow(jobID: "sjob-1", accountID: node, messageID: MessageID("node-m1"), subject: "Plans", sender: "Ada",
                             wakeAt: Date(timeIntervalSince1970: 1_792_400_000))
        XCTAssertEqual(session.snoozedConversationID(row), MessageID("node-m1"), "the same ID where nothing is linked")
        session.localMessageID = { id, account in account == AccountID("acc") && id == MessageID("node-m1") ? MessageID("m1") : id }
        XCTAssertEqual(session.snoozedConversationID(row), MessageID("m1"))
    }
}
