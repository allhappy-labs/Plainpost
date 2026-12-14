#if os(macOS)
import AppKit
#endif
import PlainpostCore
import SwiftUI
import XCTest
@_spi(DesignPreview) @testable import PlainpostUI

@MainActor
final class MailRightPanelTests: XCTestCase {
    func testToggleOpensClosedPanel() {
        XCTAssertTrue(MailRightPanelModel.toggled(isOpen: false))
        XCTAssertFalse(MailRightPanelModel.toggled(isOpen: true))
    }

    func testToggleDoesNotChangeSlot() {
        // `toggled` only flips the open state; it has no slot to change.
        let opened = MailRightPanelModel.openAsk()
        XCTAssertEqual(opened.slot, .ask)
        XCTAssertFalse(MailRightPanelModel.toggled(isOpen: opened.isOpen))
        XCTAssertEqual(opened.slot, .ask)
    }

    func testContactOfferedOnlyWithASenderInFocus() {
        XCTAssertEqual(MailRightPanelModel.slots(hasContact: true), [.contact, .ask])
        XCTAssertEqual(MailRightPanelModel.slots(hasContact: false), [.ask])
    }

    func testWithoutContactThePanelShowsAskAndKeepsTheChoice() {
        XCTAssertEqual(MailRightPanelModel.shown(.contact, hasContact: false), .ask)
        XCTAssertEqual(MailRightPanelModel.shown(.ask, hasContact: false), .ask)
        XCTAssertEqual(MailRightPanelModel.shown(.contact, hasContact: true), .contact)
        XCTAssertEqual(MailRightPanelModel.shown(.ask, hasContact: true), .ask)
    }

    func testAskShortcutOpensOnAsk() {
        XCTAssertTrue(MailRightPanelModel.openAsk().isOpen)
        XCTAssertEqual(MailRightPanelModel.openAsk().slot, .ask)
    }

    // MARK: The reader's context column

    func testContextColumnShowsBesideTheMailInAWideWorkArea() {
        typealias Column = MailContextColumn
        XCTAssertTrue(Column.shows(mailShown: true, workAreaWidth: 1_387, preferred: true))
        XCTAssertTrue(Column.shows(mailShown: true, workAreaWidth: 1_240, preferred: true), "from the threshold on")
        XCTAssertFalse(Column.shows(mailShown: true, workAreaWidth: 1_227, preferred: true), "a 1280 pt window: the list would go two-line")
        XCTAssertFalse(Column.shows(mailShown: true, workAreaWidth: 1_047, preferred: true), "a 1100 pt window")
        XCTAssertFalse(Column.shows(mailShown: false, workAreaWidth: 1_387, preferred: true), "search, Calendar, Settings")
        XCTAssertFalse(Column.shows(mailShown: true, workAreaWidth: 1_387, preferred: false), "closed is remembered")
        XCTAssertFalse(Column.fits(mailShown: true, workAreaWidth: .infinity), "not before the window is measured")
        XCTAssertEqual(Column.preferenceStorageKey, "Mail.readerContextColumn.shown")
    }

    func testOpenFloatingDrawerFoldsTheContextColumnAwayWithoutChangingThePreference() {
        typealias Column = MailContextColumn
        let rail = PlainpostTokens.Shell.railWidth
        XCTAssertEqual(Column.floatingDrawerPush, PlainpostTokens.Shell.drawerWidth - rail - 1)
        XCTAssertEqual(Column.workAreaWidth(windowWidth: 1_440, sidebarWidth: rail, floatingDrawerOpen: false), 1_387)
        let pushed = Column.workAreaWidth(windowWidth: 1_440, sidebarWidth: rail, floatingDrawerOpen: true)
        XCTAssertEqual(pushed, 1_440 - PlainpostTokens.Shell.drawerWidth, "the mail starts at the drawer's edge")
        XCTAssertFalse(Column.shows(mailShown: true, workAreaWidth: pushed, preferred: true),
                       "a 1440 pt window: the pushed mail has no room for the column, so it folds rather than clips")
        XCTAssertTrue(Column.shows(mailShown: true, workAreaWidth: 1_387, preferred: true), "back when the drawer closes")
        let wide = Column.workAreaWidth(windowWidth: 1_800, sidebarWidth: rail, floatingDrawerOpen: true)
        XCTAssertTrue(Column.shows(mailShown: true, workAreaWidth: wide, preferred: true), "a wide window keeps it beside the drawer")
    }

    func testOpenedByHandWinsOverTheContextColumn() {
        typealias Model = MailRightPanelModel
        let ask = MailRightPanelState(isOpen: true, slot: .ask, prefersContextColumn: true)
        XCTAssertEqual(Model.presentation(ask, hasContact: true, contextColumn: true),
                       MailRightPanelPresentation(isPresented: true, slot: .ask, isContextColumn: false))
        let closed = MailRightPanelState(isOpen: false, slot: .ask, prefersContextColumn: true)
        XCTAssertEqual(Model.presentation(closed, hasContact: true, contextColumn: true),
                       MailRightPanelPresentation(isPresented: true, slot: .contact, isContextColumn: true),
                       "the column shows Contact whatever slot was chosen last")
        XCTAssertFalse(Model.presentation(closed, hasContact: true, contextColumn: false).isPresented)
    }

    func testClosingAskBringsTheColumnBackAndClosingContactIsRemembered() {
        typealias Model = MailRightPanelModel
        let ask = MailRightPanelState(isOpen: true, slot: .ask, prefersContextColumn: true)
        XCTAssertEqual(Model.closing(ask, shown: .ask),
                       MailRightPanelState(isOpen: false, slot: .ask, prefersContextColumn: true))
        let column = MailRightPanelState(isOpen: false, slot: .ask, prefersContextColumn: true)
        XCTAssertEqual(Model.closing(column, shown: .contact),
                       MailRightPanelState(isOpen: false, slot: .ask, prefersContextColumn: false))
    }

    func testToggleHidesTheColumnAndShowsItAgain() {
        typealias Model = MailRightPanelModel
        let column = MailRightPanelState(isOpen: false, slot: .ask, prefersContextColumn: true)
        let shown = Model.presentation(column, hasContact: true, contextColumn: true)
        let hidden = Model.toggling(column, presentation: shown, contextColumnFits: true)
        XCTAssertEqual(hidden, MailRightPanelState(isOpen: false, slot: .ask, prefersContextColumn: false))
        let again = Model.toggling(hidden, presentation: Model.presentation(hidden, hasContact: true, contextColumn: false),
                                   contextColumnFits: true)
        XCTAssertEqual(again, column, "⌘⌥0 in a wide reader brings the column back, not Ask")
        // Where the column doesn't fit, ⌘⌥0 opens and closes the panel and leaves the preference.
        let narrow = MailRightPanelState(isOpen: false, slot: .ask, prefersContextColumn: true)
        let opened = Model.toggling(narrow, presentation: Model.presentation(narrow, hasContact: false, contextColumn: false),
                                    contextColumnFits: false)
        XCTAssertEqual(opened, MailRightPanelState(isOpen: true, slot: .ask, prefersContextColumn: true))
        XCTAssertEqual(Model.toggling(opened, presentation: Model.presentation(opened, hasContact: false, contextColumn: false),
                                      contextColumnFits: false), narrow)
    }

    func testTabsRouteBetweenAskAndTheColumn() {
        typealias Model = MailRightPanelModel
        let column = MailRightPanelState(isOpen: false, slot: .contact, prefersContextColumn: true)
        let ask = Model.selecting(.ask, state: column, contextColumnFits: true)
        XCTAssertEqual(ask, MailRightPanelState(isOpen: true, slot: .ask, prefersContextColumn: true), "Ask opens by hand")
        XCTAssertEqual(Model.selecting(.contact, state: ask, contextColumnFits: true),
                       MailRightPanelState(isOpen: false, slot: .contact, prefersContextColumn: true),
                       "Contact hands the panel back to the column, so the list doesn't keep it")
        XCTAssertEqual(Model.selecting(.contact, state: ask, contextColumnFits: false),
                       MailRightPanelState(isOpen: true, slot: .contact, prefersContextColumn: true))
    }

    func testSlotRawValuesAreStable() {
        XCTAssertEqual(MailRightPanelSlot(rawValue: "contact"), .contact)
        XCTAssertEqual(MailRightPanelSlot(rawValue: "ask"), .ask)
    }

    func testNoConversationShowsPlaceholder() {
        XCTAssertTrue(strings(in: ContactPanelCard(pane: nil).body).contains("No conversation selected"))
    }

    func testCardTitleFallsBackToAddress() {
        let card = MailContactCard(name: " ", addresses: ["a@b.c"], organization: nil, jobTitle: nil, phoneNumbers: [])
        XCTAssertEqual(card.title, "a@b.c")
        XCTAssertNil(card.role)
    }

    func testStorageKeysAreStable() {
        XCTAssertEqual(MailRightPanelModel.openStorageKey, "Mail.rightPanel.open")
        XCTAssertEqual(MailRightPanelModel.slotStorageKey, "Mail.rightPanel.slot")
    }

    #if os(macOS)
    /// Hosted, so the slot's card is laid out: a Mirror walk over the panel's body never reaches
    /// the nested card's body.
    func testPanelOnContactWithoutSenderShowsPlaceholderAndSwitch() async throws {
        let hosted = AcceptanceHost(
            MailRightPanel(slot: .constant(.contact), contact: nil) { Text("ask body") },
            size: NSSize(width: 360, height: 500)
        )
        defer { hosted.close() }
        let shown = await hosted.waitFor(seconds: 4) { elements in
            elements.contains { HostedAX.identifier($0) == "rightPanel.contact.empty" }
        }
        XCTAssertTrue(shown, hosted.axDump().joined(separator: "\n"))
        XCTAssertTrue(hosted.texts(identifier: "rightPanel.contact.empty").contains(ContactPanelCard.emptyText))
        XCTAssertNotNil(hosted.element(identifier: "rightPanel.switch"))
        XCTAssertFalse(hosted.allTexts().contains("ask body"))
    }

    /// In Calendar (no sender can be in focus) the panel is Ask Mail alone, whatever slot was
    /// chosen last.
    func testPanelWithoutContactOfferedIsAskOnly() async throws {
        let hosted = AcceptanceHost(
            MailRightPanel(slot: .constant(.contact), offersContact: false, contact: nil) { Text("ask body") },
            size: NSSize(width: 360, height: 500)
        )
        defer { hosted.close() }
        let shown = await hosted.waitFor(seconds: 4) { _ in hosted.allTexts().contains("ask body") }
        XCTAssertTrue(shown, hosted.axDump().joined(separator: "\n"))
        XCTAssertNil(hosted.element(identifier: "rightPanel.slot.contact"))
        XCTAssertNil(hosted.element(identifier: "rightPanel.slot.ask"))
        XCTAssertNotNil(hosted.element(identifier: "rightPanel.askTitle"))
        XCTAssertTrue(hosted.allTexts().contains(MailRightPanel<Text>.askOnlyTitle))
        XCTAssertNil(hosted.element(identifier: "rightPanel.contact.empty"))
    }

    /// One header row everywhere: Calendar's lone "Ask Mail" sits exactly where the mail
    /// screens' Ask tab does, on the same line (the r8 panel saw it ~4 pt lower).
    func testAskOnlyTitleSitsExactlyWhereTheAskTabDoes() async throws {
        func headerItemFrame(offersContact: Bool, identifier: String) async throws -> NSRect {
            let hosted = AcceptanceHost(
                MailRightPanel(slot: .constant(.ask), offersContact: offersContact, contact: nil) { Text("ask body") },
                size: NSSize(width: 360, height: 500)
            )
            defer { hosted.close() }
            let shown = await hosted.waitFor(seconds: 4) { elements in
                elements.contains { HostedAX.identifier($0) == identifier }
            }
            XCTAssertTrue(shown, hosted.axDump().joined(separator: "\n"))
            let frame = try hosted.frame(identifier: identifier)
            let window = hosted.window.frame
            return NSRect(x: frame.minX - window.minX, y: window.maxY - frame.maxY, width: frame.width, height: frame.height)
        }
        let tab = try await headerItemFrame(offersContact: true, identifier: "rightPanel.slot.ask")
        let title = try await headerItemFrame(offersContact: false, identifier: "rightPanel.askTitle")
        // The tab's frame is its 28 pt button, the title's its text: same centre line, so the
        // same baseline in the same 13 pt semibold.
        XCTAssertEqual(title.midY, tab.midY, accuracy: 0.5, "same line in the window")
    }

    /// The full pane: card, recent conversations, attachments and the sender actions, each
    /// under its id; tapping a conversation or an attachment asks the root view to open it.
    func testPaneShowsCardListsAndActions() async throws {
        let card = MailContactCard(name: "Ada Lovelace", addresses: ["ada@work.example", "ada@home.example"],
                                   organization: "Analytical Engines", jobTitle: "Mathematician",
                                   phoneNumbers: ["+44 20 7946 0000"])
        let row = MessageRowModel(id: "m1", sender: "ada@work.example", subject: "Notes on the engine", preview: "",
                                  category: .personal, categoryLabel: "", isUnread: false, isPinned: false,
                                  dateLabel: "Mon", actions: [])
        let file = MailAttachment(id: "f1", filename: "diagram.pdf", mimeType: "application/pdf",
                                  disposition: "attachment", byteCount: 2048, contentDigest: nil)
        let pane = ContactPaneModel(card: card, activity: ContactActivity(conversations: [row], attachments: [file]),
                                    senderMuted: true, canUnsubscribe: true)
        var opened: [String] = []
        var actions = ContactPaneActions()
        actions.openConversation = { opened.append("conversation:\($0.id)") }
        actions.openAttachment = { opened.append("attachment:\($0.id)") }
        actions.toggleMuteSender = { opened.append("mute") }
        actions.unsubscribe = { opened.append("unsubscribe") }
        let hosted = AcceptanceHost(
            MailRightPanel(slot: .constant(.contact), contact: pane, contactActions: actions) { Text("ask body") },
            size: NSSize(width: 360, height: 900)
        )
        defer { hosted.close() }
        let shown = await hosted.waitFor(seconds: 4) { elements in
            elements.contains { HostedAX.identifier($0) == "contact.unsubscribe" }
        }
        XCTAssertTrue(shown, hosted.axDump().joined(separator: "\n"))
        let texts = hosted.allTexts()
        for expected in ["Ada Lovelace", "Mathematician · Analytical Engines", "ada@work.example", "ada@home.example",
                         "+44 20 7946 0000", "Recent conversations", "Notes on the engine", "Links and files", "diagram.pdf",
                         ContactPanelCard.senderGroupTitle] {
            XCTAssertTrue(texts.contains { $0.contains(expected) }, "\(expected): \(texts)")
        }
        XCTAssertNotNil(hosted.element(identifier: "rightPanel.contact"))
        XCTAssertNotNil(hosted.element(identifier: "contact.conversations"))
        XCTAssertNotNil(hosted.element(identifier: "contact.attachments"))
        XCTAssertTrue(hosted.texts(identifier: "contact.muteSender").contains("Unmute sender"), hosted.axDump().joined(separator: "\n"))
        XCTAssertFalse(texts.contains("Show details from Contacts"))
        XCTAssertFalse(texts.contains("Show details from Contacts…"))
        try await hosted.press(identifier: "contact.muteSender")
        try await hosted.press(identifier: "contact.unsubscribe")
        try await hosted.press(identifier: "contact.conversation.m1")
        try await hosted.press(identifier: "contact.attachment.f1")
        XCTAssertEqual(opened, ["mute", "unsubscribe", "conversation:m1", "attachment:f1"])
    }

    /// The sender's split pin: "Always Important" and "Move to split…", only with splits in use
    /// and an action to set it. Turning the toggle on pins them to Important.
    func testPaneShowsSplitPinControls() async throws {
        let card = MailContactCard(name: "Shop", addresses: ["news@shop.com"], organization: nil, jobTitle: nil, phoneNumbers: [])
        let pane = ContactPaneModel(
            card: card, activity: .empty, senderMuted: false, canUnsubscribe: false, senderOverride: nil,
            splitChoices: [InboxSplitTab(id: .important, title: "Important", unreadCount: 0),
                           InboxSplitTab(id: InboxSplitID("newsletters"), title: "Newsletters", unreadCount: 0)]
        )
        var set: [SenderSplitTarget?] = []
        var actions = ContactPaneActions()
        actions.setSenderSplit = { set.append($0) }
        let hosted = AcceptanceHost(
            MailRightPanel(slot: .constant(.contact), contact: pane, contactActions: actions) { Text("ask body") },
            size: NSSize(width: 360, height: 700)
        )
        defer { hosted.close() }
        let shown = await hosted.waitFor(seconds: 4) { elements in
            ["contact.alwaysImportant", "contact.moveToSplit"].allSatisfy { id in
                elements.contains { HostedAX.identifier($0) == id }
            }
        }
        XCTAssertTrue(shown, hosted.axDump().joined(separator: "\n"))
        let toggle = try XCTUnwrap(hosted.element(identifier: "contact.alwaysImportant"))
        XCTAssertEqual(HostedAX.label(toggle), "Always Important")
        XCTAssertTrue(hosted.texts(identifier: "contact.moveToSplit").contains { $0.contains("Automatic") },
                      hosted.axDump().joined(separator: "\n"))
        try await hosted.press(identifier: "contact.alwaysImportant")
        XCTAssertEqual(set, [.important])

        let pinned = AcceptanceHost(
            MailRightPanel(slot: .constant(.contact), contact: ContactPaneModel(
                card: card, activity: .empty, senderMuted: false, canUnsubscribe: false,
                senderOverride: .split(InboxSplitID("newsletters")), splitChoices: pane.splitChoices
            ), contactActions: actions) { Text("ask body") },
            size: NSSize(width: 360, height: 700)
        )
        defer { pinned.close() }
        let pinnedShown = await pinned.waitFor(seconds: 4) { elements in
            elements.contains { HostedAX.identifier($0) == "contact.moveToSplit" }
        }
        XCTAssertTrue(pinnedShown)
        XCTAssertTrue(pinned.texts(identifier: "contact.moveToSplit").contains { $0.contains("Newsletters") },
                      pinned.axDump().joined(separator: "\n"))

        let withoutSplits = AcceptanceHost(
            MailRightPanel(slot: .constant(.contact), contact: ContactPaneModel(
                card: card, activity: .empty, senderMuted: false, canUnsubscribe: true
            ), contactActions: actions) { Text("ask body") },
            size: NSSize(width: 360, height: 700)
        )
        defer { withoutSplits.close() }
        _ = await withoutSplits.waitFor(seconds: 4) { elements in
            elements.contains { HostedAX.identifier($0) == "contact.unsubscribe" }
        }
        XCTAssertNil(withoutSplits.element(identifier: "contact.alwaysImportant"))
    }

    /// Without Contacts access the card shows the mail's name and address and offers to ask.
    func testPaneWithoutContactsAccessOffersContacts() async throws {
        let pane = ContactPaneModel(
            card: MailContactCard(name: "Ada", addresses: ["ada@example.com"], organization: nil, jobTitle: nil, phoneNumbers: []),
            activity: .empty, senderMuted: false, canUnsubscribe: false
        )
        var asked = false
        var actions = ContactPaneActions()
        actions.contactsAccess = (.ask, { asked = true })
        let hosted = AcceptanceHost(
            MailRightPanel(slot: .constant(.contact), contact: pane, contactActions: actions) { Text("ask body") },
            size: NSSize(width: 360, height: 700)
        )
        defer { hosted.close() }
        let shown = await hosted.waitFor(seconds: 4) { elements in
            elements.contains { HostedAX.identifier($0) == "contact.showContactsDetails" }
        }
        XCTAssertTrue(shown, hosted.axDump().joined(separator: "\n"))
        XCTAssertNil(hosted.element(identifier: "contact.unsubscribe"))
        XCTAssertNil(hosted.element(identifier: "contact.muteSender"), "no Mute sender without the action")
        try await hosted.press(identifier: "contact.showContactsDetails")
        XCTAssertTrue(asked)
    }

    /// Denied or restricted: the card offers System Settings instead.
    func testPaneWithDeniedContactsOffersSystemSettings() async throws {
        let pane = ContactPaneModel(
            card: MailContactCard(name: "Ada", addresses: ["ada@example.com"], organization: nil, jobTitle: nil, phoneNumbers: []),
            activity: .empty, senderMuted: false, canUnsubscribe: false
        )
        var opened = false
        var actions = ContactPaneActions()
        actions.contactsAccess = (.openSettings, { opened = true })
        let hosted = AcceptanceHost(
            MailRightPanel(slot: .constant(.contact), contact: pane, contactActions: actions) { Text("ask body") },
            size: NSSize(width: 360, height: 700)
        )
        defer { hosted.close() }
        let shown = await hosted.waitFor(seconds: 4) { elements in
            elements.contains { HostedAX.identifier($0) == "contact.openContactsSettings" }
        }
        XCTAssertTrue(shown, hosted.axDump().joined(separator: "\n"))
        XCTAssertTrue(hosted.texts(identifier: "contact.openContactsSettings").contains("Show details from Contacts…"))
        XCTAssertNil(hosted.element(identifier: "contact.showContactsDetails"))
        try await hosted.press(identifier: "contact.openContactsSettings")
        XCTAssertTrue(opened)
    }
    #endif

    private func strings(in value: Any) -> [String] {
        if let string = value as? String { return [string] }
        return Mirror(reflecting: value).children.flatMap { strings(in: $0.value) }
    }
}
