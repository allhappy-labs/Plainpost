import PlainpostCore
import SwiftUI
import XCTest
#if os(macOS)
import AppKit
#endif
@_spi(DesignPreview) @testable import PlainpostUI

final class MailUndoToastTests: XCTestCase {
    func testTitles() {
        XCTAssertEqual(MailUndoToastModel.make(action: .archive, count: 1, folderName: nil).title, "Done")
        XCTAssertEqual(MailUndoToastModel.make(action: .archive, count: 12, folderName: nil).title, "12 Done")
        XCTAssertEqual(MailUndoToastModel.make(action: .delete, count: 1, folderName: nil).title, "Moved to Trash")
        XCTAssertEqual(MailUndoToastModel.make(action: .move(to: "Work"), count: 1, folderName: "Work").title, "Moved to Work")
    }

    func testSpamNotDoneAndFallbackTitles() {
        XCTAssertEqual(
            MailUndoToastModel.make(action: .markAsJunk(junkPath: "Junk"), count: 1, folderName: nil).title,
            "Marked as spam"
        )
        XCTAssertEqual(
            MailUndoToastModel.make(action: .move(to: "INBOX"), count: 1, folderName: "Inbox", notDone: true).title,
            "Not done"
        )
        XCTAssertEqual(
            MailUndoToastModel.make(action: .move(to: "Lists/Work"), count: 1, folderName: nil).title,
            "Moved to Work", "without a folder name the path's last component names it"
        )
    }

    func testTheAnnouncementOffersUndo() {
        XCTAssertEqual(MailUndoToastModel.make(action: .archive, count: 1, folderName: nil).announcement, "Done. Undo available.")
    }

    // MARK: Wiring

    @MainActor
    private func controller(core: FakeMailIntentCore, performed: @escaping (String) -> Void) -> MessageActionController {
        let mailbox = MailboxController(
            destination: .allInboxes, selectedMessageID: nil,
            navigation: MailboxWorkspaceNavigationState(initialContext: .mailbox(destination: .allInboxes))
        )
        return MessageActionController(
            mailbox: mailbox, refreshBus: MailboxRefreshBus(), commitDelay: .seconds(8),
            performIntent: { action, id, _, intent in
                performed(id)
                return .succeeded(core.record(action, id, intent, result: .init(messageID: MessageID(id), action: action)))
            },
            intents: core, reproject: {}, reportFailure: { _ in }
        )
    }

    /// Waits until the ledger's Undo has had its answer.
    @MainActor
    private func settle(_ actions: MessageActionController) async {
        await actions.waitForStartedActions()
        for _ in 0..<40 { await Task.yield() }
    }

    /// The toast's lifetime is the action's undo window; going (by itself or dismissed) only hides it, and the
    /// change, already in the core, stays undoable with Z. Its Undo cancels the change inside the window.
    @MainActor
    func testToastDismissHidesAndUndoCancels() async throws {
        let core = FakeMailIntentCore()
        var performed: [String] = []
        let actions = controller(core: core, performed: { performed.append($0) })

        actions.perform(.archive, messageID: "m1")
        let first = try XCTUnwrap(actions.ledger.toast)
        XCTAssertEqual(first.model.title, "Done")
        XCTAssertEqual(first.model.lifetime, .seconds(8))
        let presenter = PlainpostToastPresenter()
        presenter.sleep = { _ in try? await Task.sleep(for: .seconds(3600)) }
        presenter.show(MailToasts.ledger(first, ledger: actions.ledger))
        presenter.dismiss()
        XCTAssertNil(actions.ledger.toast)
        await settle(actions)
        XCTAssertEqual(performed, ["m1"], "in the core at once, window or not")
        XCTAssertTrue(actions.ledger.canUndo, "dismissing the toast leaves the entry on the stack")

        actions.perform(.archive, messageID: "m2")
        await settle(actions)
        let second = try XCTUnwrap(actions.ledger.toast)
        presenter.show(MailToasts.ledger(second, ledger: actions.ledger))
        presenter.performAction()
        await settle(actions)
        XCTAssertEqual(core.cancelled, ["m2"], "Undo inside the window cancels the change in the core")
    }

    /// A newer action takes the toast; the older stays on the stack, and Z undoes the newest first.
    @MainActor
    func testANewerActionTakesTheToastAndZUndoesNewestFirst() async throws {
        let core = FakeMailIntentCore()
        let actions = controller(core: core, performed: { _ in })
        actions.perform(.archive, messageID: "m1")
        await settle(actions)
        actions.perform(.archive, messageID: "m2")
        await settle(actions)
        XCTAssertEqual(actions.ledger.entries.count, 2)
        XCTAssertEqual(core.cancelled, [], "nothing is committed or dropped when a toast is replaced")
        actions.ledger.undoNewest()
        await settle(actions)
        XCTAssertEqual(core.cancelled, ["m2"])
        actions.ledger.undoNewest()
        await settle(actions)
        XCTAssertEqual(core.undoRequests, ["entry-2", "entry-1"], "newest first")
    }

    /// Z is the ledger's newest entry: a pending send, a reminder batch and a label change are host kinds on the same
    /// stack as the mail actions, so the newest of them is undone first and the others wait their turn.
    @MainActor
    func testZUndoesTheNewestOfASendAReminderALabelAndAMailAction() async throws {
        let core = FakeMailIntentCore()
        let actions = controller(core: core, performed: { _ in })
        var clock = Date()
        actions.ledger.now = { clock }
        var undone: [UndoLedger.HostKind] = []
        func register(_ kind: UndoLedger.HostKind) {
            clock += 1
            actions.ledger.registerHost(UndoLedger.HostAction(kind: kind) { undone.append(kind); return true }, title: kind.rawValue)
        }
        register(.undoSend)
        register(.snooze)
        clock += 1
        actions.perform(.archive, messageID: "m1")
        await settle(actions)
        register(.labels)

        actions.ledger.undoNewest()
        await settle(actions)
        XCTAssertEqual(undone, [.labels], "the label change is newest")
        actions.ledger.undoNewest()
        await settle(actions)
        XCTAssertEqual(core.cancelled, ["m1"], "then Done")
        actions.ledger.undoNewest()
        await settle(actions)
        actions.ledger.undoNewest()
        await settle(actions)
        XCTAssertEqual(undone, [.labels, .snooze, .undoSend], "then the reminder, then the send: newest first")
        XCTAssertFalse(actions.ledger.canUndo)
    }

    /// The hand-written priority between undo sources is gone: Z and ⌘K's Undo on the Mac ask the ledger alone.
    @MainActor
    func testTheMacAsksTheLedgerAloneForUndo() throws {
        let root = try String(contentsOf: URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Sources/PlainpostUI/PlainpostRootView.swift"), encoding: .utf8)
        XCTAssertTrue(root.contains("messageActions.ledger.undoNewest()"))
        XCTAssertTrue(root.contains("canUndo: messageActions.ledger.canUndo"))
        for gone in ["MailUndoWiring.undo(", "MailUndoWiring.canUndo(", "SenderMoveToastYields(", "labelUndo.", "moveToast"] {
            XCTAssertFalse(root.contains(gone), gone)
        }
    }

    /// ⌘K offers Undo for any open entry, a host kind's too.
    @MainActor
    func testCommandCenterOffersUndoForAHostEntry() {
        let ledger = UndoLedger(transport: nil)
        XCTAssertFalse(ledger.canUndo)
        ledger.registerHost(UndoLedger.HostAction(kind: .labels) { true }, title: "Labeled Work")
        XCTAssertTrue(ledger.canUndo)
    }

    #if os(macOS)
    /// Hosted: the window's toast slot renders the ledger's toast, its words and Undo, under `mail.toast.undo`.
    @MainActor
    func testHostedToastRendersTitleUnderItsIdentifier() async throws {
        typealias AX = HostedAX
        let ledger = UndoLedger(transport: FakeMailIntentCore())
        ledger.register(
            UndoLedger.LocalAction(operationIDs: ["op"], windowEndsAt: .distantFuture, undone: { _ in }),
            title: MailUndoToastModel.make(action: .archive, count: 1, folderName: nil), toastLifetime: .seconds(8)
        )
        let presenter = PlainpostToastPresenter()
        presenter.sleep = { _ in try? await Task.sleep(for: .seconds(3600)) }
        presenter.show(MailToasts.ledger(try XCTUnwrap(ledger.toast), ledger: ledger))
        // SwiftUI publishes its hosted AX tree only for assistive clients.
        _ = NSApplication.shared.perform(
            NSSelectorFromString("accessibilitySetValue:forAttribute:"),
            with: NSNumber(value: true), with: "AXEnhancedUserInterface"
        )
        let host = NSHostingView(rootView: PlainpostToastSlot(presenter: presenter).frame(width: 360, height: 80))
        let window = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 360, height: 80),
                              styleMask: [.titled], backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        window.contentView = host
        window.makeKeyAndOrderFront(nil)
        host.layoutSubtreeIfNeeded()
        defer { window.close() }
        for _ in 0..<10 { try await Task.sleep(for: .milliseconds(20)) }

        let elements = AX.elements(window)
        let toastElement = try XCTUnwrap(
            elements.first { AX.identifier($0) == MailUndoToastModel.identifier },
            "\(elements.map { "\(AX.identifier($0) ?? "-") \(AX.texts($0))" })"
        )
        let texts = AX.elements(toastElement).flatMap(AX.texts)
        XCTAssertTrue(texts.contains("Done"), "\(texts)")
        XCTAssertTrue(texts.contains("Undo"), "\(texts)")
        XCTAssertNotNil(elements.first { AX.identifier($0) == "mail.toast.undo.button" })
    }
    #endif

    @MainActor
    func testToastShowsTitleAndUndo() {
        let ledger = UndoLedger(transport: FakeMailIntentCore())
        let id = ledger.register(
            UndoLedger.LocalAction(operationIDs: ["op"], windowEndsAt: .distantFuture, undone: { _ in }),
            title: MailUndoToastModel.make(action: .archive, count: 1, folderName: nil), toastLifetime: .seconds(8)
        )
        let toast = MailToasts.ledger(try! XCTUnwrap(ledger.toast), ledger: ledger)
        XCTAssertEqual(MailUndoToastModel.identifier, "mail.toast.undo")
        XCTAssertEqual(toast.message, "Done")
        XCTAssertEqual(toast.action?.title, "Undo")
        toast.action?.action()
        XCTAssertEqual(ledger.entries.first { $0.id == id }?.state, .undoing)
    }
}
