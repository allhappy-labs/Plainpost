import Foundation
import GRDB
import PlainpostCore
import PlainpostDB
import PlainpostTestSupport
@testable import PlainpostUI
import SwiftUI
import XCTest

@MainActor
final class AutoDraftCardModelTests: XCTestCase {
    private func makeStore(replies: [AutoDraftReply] = [
        AutoDraftReply(label: "Yes", body: "  Friday **works**.\n"), AutoDraftReply(label: "No", body: "I can't."),
    ], providerID: String = "openrouter") throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("auto-draft-card")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.seedTestAccount("acc", displayName: "Me", email: "me@x.example")
        try store.databasePool.write { database in
            try database.executeAppMail(sql: """
                INSERT INTO messages(id, account_id, thread_id, from_email, subject, preview, body_text, smart_category, smart_requires_action, mailbox_path, sent_at)
                VALUES ('m1', 'acc', 't1', 'anna@x.example', 'S', '', 'B', 'personal', 1, 'INBOX', ?)
                """, arguments: [Date().timeIntervalSince1970 - 60])
        }
        try store.saveAutoDraft(AutoDraft(
            messageID: MessageID("m1"), accountID: AccountID("acc"), threadKey: "t1",
            replies: replies,
            providerID: providerID, modelID: "m", createdAt: Date()
        ))
        return store
    }

    func testCardShowsChipsAndSwapsText() throws {
        let model = AutoDraftCardModel(store: try makeStore())
        model.show(messageID: "m1")
        XCTAssertEqual(model.draft?.replies.map(\.label), ["Yes", "No"])
        XCTAssertEqual(model.selectedBody, "  Friday **works**.\n", "as the model wrote it")
        model.select(1)
        XCTAssertEqual(model.selectedBody, "I can't.")
        model.moveSelection(by: 1)
        XCTAssertEqual(model.selectedIndex, 1, "stops at the end")
        model.moveSelection(by: -1)
        XCTAssertEqual(model.selectedIndex, 0)
        XCTAssertEqual(model.providerCaption, "by OpenRouter")
    }

    /// The caption names the vendor that wrote the draft.
    func testCaptionNamesEachVendor() throws {
        for (providerID, caption) in [("anthropic", "by Anthropic"), ("openai", "by OpenAI"), ("foundation", "by Apple Intelligence")] {
            let model = AutoDraftCardModel(store: try makeStore(providerID: providerID))
            model.show(messageID: "m1")
            XCTAssertEqual(model.providerCaption, caption)
        }
    }

    func testAnotherMessageShowsNoCard() throws {
        let model = AutoDraftCardModel(store: try makeStore())
        model.show(messageID: "other")
        XCTAssertNil(model.draft)
        XCTAssertNil(model.selectedBody)
    }

    func testEditKeepsTheDraftWhenTheComposerDidNotOpen() async throws {
        let store = try makeStore()
        let model = AutoDraftCardModel(store: store)
        model.show(messageID: "m1")
        try await model.edit { _ in false }
        XCTAssertNotNil(model.draft)
        XCTAssertNotNil(try store.autoDraft(messageID: MessageID("m1")))
    }

    func testEditOpensComposerPrefilledAndConsumes() async throws {
        let store = try makeStore()
        let model = AutoDraftCardModel(store: store)
        model.show(messageID: "m1")
        model.select(1)
        var opened: [String] = []
        try await model.edit { opened.append($0); return true }
        XCTAssertEqual(opened, ["I can't."])
        XCTAssertNil(model.draft)
        XCTAssertNil(try store.autoDraft(messageID: MessageID("m1")))
    }

    func testDiscardDismissesAndHides() throws {
        let store = try makeStore()
        let model = AutoDraftCardModel(store: store)
        model.show(messageID: "m1")
        try model.discard()
        XCTAssertNil(model.draft)
        XCTAssertEqual(try store.autoDraftFacts(messageID: MessageID("m1"), now: Date())?.dismissed, true)
    }

    /// A screen that leaves clears the card only while it still shows that screen's message: the
    /// conversation under it keeps its own.
    func testLeavingClearsOnlyItsOwnCard() throws {
        let store = try makeStore()
        let model = AutoDraftCardModel(store: store)
        model.show(messageID: "m1")
        model.hide(ifShowing: "other")
        XCTAssertNotNil(model.draft, "another screen's leaving keeps this card")
        model.hide(ifShowing: "m1")
        XCTAssertNil(model.draft)
    }

    func testCardGoesWhenTheStoreDropsIt() async throws {
        let store = try makeStore()
        let center = NotificationCenter.default
        let model = AutoDraftCardModel(store: store, center: center)
        model.show(messageID: "m1")
        try store.deleteAllAutoDrafts()
        for _ in 0..<200 where model.draft != nil { try await Task.sleep(for: .milliseconds(5)) }
        XCTAssertNil(model.draft)
    }

    func testCardHiddenWhileComposerOpen() {
        XCTAssertTrue(AutoDraftCardModel.showsCard(draftMessageID: "m", lastMessageID: "m", composerOpen: false, hasParkedDraft: false))
        XCTAssertFalse(AutoDraftCardModel.showsCard(draftMessageID: "m", lastMessageID: "m", composerOpen: true, hasParkedDraft: false))
        XCTAssertFalse(AutoDraftCardModel.showsCard(draftMessageID: "m", lastMessageID: "m", composerOpen: false, hasParkedDraft: true))
        XCTAssertFalse(AutoDraftCardModel.showsCard(draftMessageID: "m", lastMessageID: "n", composerOpen: false, hasParkedDraft: false))
        XCTAssertFalse(AutoDraftCardModel.showsCard(draftMessageID: nil, lastMessageID: nil, composerOpen: false, hasParkedDraft: false))
    }

    #if os(macOS)
    func testRAndReturnPrefillWhenCardShown() {
        func opens(_ command: MailKeyCommand, _ id: String = "m", shown: Bool = true) -> Bool {
            MailKeyDispatch.opensAutoDraft(command, messageID: id, lastMessageID: "m", cardShown: shown)
        }
        XCTAssertTrue(opens(.reply))
        XCTAssertTrue(opens(.replyAll))
        XCTAssertFalse(opens(.forward), "F is unaffected")
        XCTAssertFalse(opens(.reply, shown: false))
        XCTAssertFalse(opens(.reply, "older"), "an older selected message isn't answered with this text")
    }
    #endif

    /// The composer's slot comes first in `inlineComposerSlot`; here the source pins the rest.
    func testNoSendOnCard() throws {
        let source = try String(contentsOf: URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Sources/PlainpostUI/AutoDrafts/AutoDraftCard.swift"), encoding: .utf8)
        XCTAssertFalse(source.contains("Button(\"Send"))
        XCTAssertFalse(source.contains("autoDraft.send"))
    }

    func testRowShowsAutoDraftMarker() throws {
        let message = MailboxListMessage(id: MessageID("m1"), threadID: ThreadID("t1"), from: EmailAddress("a@x.example"),
                                         subject: "S", preview: "P", smartCategory: .personal)
        let row = try XCTUnwrap(MessageRowModel.threadedRows(from: [message]).first)
        XCTAssertTrue(row.showsAutoDraft(in: ["t1"], replyDraftKeys: []))
        XCTAssertFalse(row.showsAutoDraft(in: ["t1"], replyDraftKeys: ["t1"]), "Draft wins")
        XCTAssertFalse(row.showsAutoDraft(in: [], replyDraftKeys: []))
        XCTAssertTrue(MailRowContent.conversation(row, replyDraftKeys: [], autoDraftKeys: ["t1"]).accessibilityValue.contains("Auto Draft"))
    }

    func testMarkersFollowTheStore() async throws {
        let store = try makeStore()
        let markers = AutoDraftMarkers(load: { (try? store.autoDraftThreadKeys(accountFilter: .all)) ?? [] })
        for _ in 0..<200 where markers.keys.isEmpty { try await Task.sleep(for: .milliseconds(5)) }
        XCTAssertEqual(markers.keys, ["t1"])
        try store.consumeAutoDraft(messageID: MessageID("m1"))
        for _ in 0..<200 where !markers.keys.isEmpty { try await Task.sleep(for: .milliseconds(5)) }
        XCTAssertEqual(markers.keys, [])
    }

    /// Both apps' card: chips only with a choice, and the text capped at about six lines.
    func testChipsShowOnlyWithMoreThanOneReplyAndTheTextIsCapped() {
        XCTAssertFalse(AutoDraftCardModel.showsChips(replyCount: 1))
        XCTAssertTrue(AutoDraftCardModel.showsChips(replyCount: 2))
        XCTAssertFalse(AutoDraftCardModel.showsChips(replyCount: 0))
        XCTAssertEqual(AutoDraftCardModel.bodyMaxHeight, 132)
    }

    func testPlacementShowsTheCardForTheLastMessageWithNoReplyOpen() {
        XCTAssertTrue(AutoDraftCardPlacement(lastMessageID: "m1", composerOpen: false, hasParkedDraft: false).showsCard(draftMessageID: "m1"))
        XCTAssertFalse(AutoDraftCardPlacement(lastMessageID: "m2", composerOpen: false, hasParkedDraft: false).showsCard(draftMessageID: "m1"))
        XCTAssertFalse(AutoDraftCardPlacement(lastMessageID: "m1", composerOpen: true, hasParkedDraft: false).showsCard(draftMessageID: "m1"))
        XCTAssertFalse(AutoDraftCardPlacement(lastMessageID: "m1", composerOpen: false, hasParkedDraft: true).showsCard(draftMessageID: "m1"))
    }

    #if os(macOS)
    /// The Mac shows the iPhone's card: chips only with a choice, Edit in compose's violet.
    func testMacCardShowsChipsOnlyWithAChoice() async throws {
        let two = AutoDraftCardModel(store: try makeStore())
        two.show(messageID: "m1")
        let host = AcceptanceHost(AutoDraftCard(model: two, edit: {}).fixedSize(horizontal: false, vertical: true).padding(20).frame(maxHeight: .infinity, alignment: .top), size: NSSize(width: 560, height: 260))
        defer { host.close() }
        let chips = await host.waitFor(seconds: 4) { $0.contains { HostedAX.identifier($0) == "autoDraft.chip.1" } }
        XCTAssertTrue(chips, host.axDump().joined(separator: "\n"))
        Self.shot(host, "mac-autodraft-two")

        let long = String(repeating: "Thanks for the update, Friday works for me and I'll bring the slides. ", count: 12)
        let one = AutoDraftCardModel(store: try makeStore(replies: [AutoDraftReply(label: "Yes", body: long)]))
        one.show(messageID: "m1")
        let single = AcceptanceHost(AutoDraftCard(model: one, edit: {}).fixedSize(horizontal: false, vertical: true).padding(20).frame(maxHeight: .infinity, alignment: .top), size: NSSize(width: 560, height: 320))
        defer { single.close() }
        let body = await single.waitFor(seconds: 4) { $0.contains { HostedAX.identifier($0) == "autoDraft.body" } }
        XCTAssertTrue(body, single.axDump().joined(separator: "\n"))
        XCTAssertFalse(single.elements().contains { HostedAX.identifier($0) == "autoDraft.chip.0" }, "one reply: no chips")
        let height = try single.frame(identifier: "autoDraft.card").height
        XCTAssertLessThan(height, 132 + 120, "the text is capped and scrolls inside")
        Self.shot(single, "mac-autodraft-one")
    }

    @MainActor
    private static func shot(_ host: AcceptanceHost, _ name: String) {
        guard let folder = ProcessInfo.processInfo.environment["PLAINPOST_TEST_SHOTS"] else { return }
        let process = Process()
        process.executableURL = URL(fileURLWithPath: "/usr/sbin/screencapture")
        process.arguments = ["-x", "-o", "-l", "\(host.window.windowNumber)", "\(folder)/\(name).png"]
        try? process.run()
        try? process.waitForExit()
    }
    #endif
}
