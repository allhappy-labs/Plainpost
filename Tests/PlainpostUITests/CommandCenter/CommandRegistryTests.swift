#if os(macOS)
import AppKit
import XCTest
import PlainpostCore
@testable import PlainpostUI

final class CommandRegistryTests: XCTestCase {
    private func context(
        conversation: Bool = false, selection: Int = 0, smart: Bool = true, undo: Bool = false,
        accounts: [CommandAccount] = [
            CommandAccount(scope: .account(AccountID("a")), name: "Work"),
            CommandAccount(scope: .account(AccountID("b")), name: "Home"),
        ]
    ) -> CommandContext {
        CommandContext(hasConversation: conversation, selectionCount: selection,
                       accounts: accounts, smartInboxEnabled: smart, canUndo: undo)
    }

    /// Everything ⌘K can list at once: a conversation, splits, a calendar, AI, labels, undo.
    private var fullContext: CommandContext {
        var ctx = splitContext()
        ctx.hasConversation = true
        ctx.canUndo = true
        ctx.mute = CommandMuteState(canMute: true, isMuted: false, sender: "news@shop.com", senderIsMuted: false)
        ctx.offersUnsubscribe = true
        ctx.offersGetMeToZero = true
        ctx.hasWritableCalendar = true
        ctx.aiAvailable = true
        ctx.labels = [CommandLabel(id: "l1", title: "Receipts")]
        return ctx
    }

    /// One family: every glyph is a real outline SF Symbol, none filled or a check-and-x composite.
    func testEveryCommandGlyphIsOneOutlineSymbol() {
        var muted = fullContext
        muted.mute = CommandMuteState(canMute: true, isMuted: true, sender: "news@shop.com", senderIsMuted: true)
        for command in CommandRegistry.commands(for: fullContext) + CommandRegistry.commands(for: muted) {
            XCTAssertNotNil(NSImage(systemSymbolName: command.systemImage, accessibilityDescription: nil), command.id)
            XCTAssertFalse(command.systemImage.contains(".fill"), "\(command.id): \(command.systemImage)")
            XCTAssertFalse(command.systemImage.contains("circle.badge"), "\(command.id): \(command.systemImage)")
        }
    }

    /// Sentence case: after the first word, only names (a mailbox, split, label, account, Ask)
    /// keep a capital.
    func testEveryCommandTitleIsInSentenceCase() {
        let names: Set<String> = ["Smart", "Inbox", "Inboxes", "All", "Starred", "Drafts", "Sent", "Done", "Reminders",
                                  "Muted", "Calendar", "Trash", "Important", "Newsletters", "Notifications", "Receipts",
                                  "Work", "Home", "Ask", "AI", "Approvals"]
        for command in CommandRegistry.commands(for: fullContext) {
            let words = command.title.split(separator: " ").dropFirst()
            for word in words where word.first?.isUppercase == true {
                XCTAssertTrue(names.contains(String(word.prefix { $0.isLetter })), "\(command.title)")
            }
        }
        XCTAssertEqual(command("mail.unarchive", fullContext)?.title, "Mark not done")
        XCTAssertEqual(command("split.getMeToZero", fullContext)?.title, "Get me to zero…")
    }

    /// One ellipsis character, never three periods, in every title ⌘K lists.
    func testEveryCommandTitleUsesTheEllipsisCharacter() {
        for command in CommandRegistry.commands(for: fullContext) {
            XCTAssertFalse(command.title.contains("..."), command.title)
        }
    }

    /// Calendar settings and Go to Calendar are different things: different glyphs.
    func testCalendarSettingsAndGoToCalendarHaveDistinctGlyphs() throws {
        let settings = try XCTUnwrap(command("calendar.settings", fullContext))
        let calendar = try XCTUnwrap(command("calendar.goTo", fullContext))
        XCTAssertNotEqual(settings.systemImage, calendar.systemImage)
        XCTAssertNotEqual(settings.systemImage, try XCTUnwrap(command("open_settings", fullContext)).systemImage)
    }

    func testGoToReminders() {
        XCTAssertEqual(command("go.reminders", context())?.keyboardShortcut, "G H")
        XCTAssertEqual(CommandRegistry.action(forID: "go.reminders"), .key(.go(.reminders)))
    }

    func testRefreshMailIsCommandR() {
        XCTAssertEqual(command("refresh_mail", context())?.keyboardShortcut, "⌘R")
        XCTAssertEqual(CommandRegistry.action(forID: "refresh_mail"), .refreshMail)
        XCTAssertTrue(PlainpostAppCommand.refreshMail.isWindowScoped, "only the key mailbox window syncs")
    }

    func testCommandCenterListsRemindMeOnEveryAccount() {
        XCTAssertEqual(command("mail.snooze", context(conversation: true))?.title, "Remind me…")
        XCTAssertEqual(command("mail.snooze", context(selection: 3))?.keyboardShortcut, "H", "any selection size")
    }

    private func command(_ id: String, _ context: CommandContext) -> CommandCenterCommand? {
        CommandRegistry.commands(for: context).first { $0.id == id }
    }

    func testActionsOnlyWithAConversationOrSelection() {
        XCTAssertNil(command("mail.archive", context()))
        XCTAssertFalse(CommandRegistry.commands(for: context()).contains { $0.category == .actions })
        XCTAssertNotNil(command("mail.archive", context(conversation: true)))
        XCTAssertNotNil(command("mail.archive", context(selection: 2)))
    }

    func testCommandsListedWithShortcutB() {
        let open = command("calendar.newEventFromConversation", context(conversation: true))
        XCTAssertEqual(open?.title, "New event from conversation")
        XCTAssertEqual(open?.keyboardShortcut, "B")
        XCTAssertNotNil(command("calendar.newEventFromConversation", context(selection: 1)))
        XCTAssertNil(command("calendar.newEventFromConversation", context(selection: 2)), "one conversation")
        XCTAssertNil(command("calendar.newEventFromConversation", context()))
        XCTAssertEqual(CommandRegistry.action(forID: "calendar.newEventFromConversation"), .key(.newEventFromConversation))
        XCTAssertEqual(CommandRegistry.action(forID: "calendar.newEvent"), .newEvent)
        XCTAssertEqual(CommandRegistry.action(forID: "calendar.goTo"), .goToCalendar)
        XCTAssertEqual(CommandRegistry.action(forID: "calendar.settings"), .calendarSettings)
    }

    func testNewEventHiddenWithoutWritableCalendar() {
        var withCalendar = context()
        XCTAssertNil(command("calendar.newEvent", withCalendar))
        withCalendar.hasWritableCalendar = true
        XCTAssertEqual(command("calendar.newEvent", withCalendar)?.title, "New event")
        for id in ["calendar.goTo", "calendar.settings"] {
            XCTAssertNotNil(command(id, context()), "\(id) leads somewhere with or without a calendar")
        }
    }

    func testSummaryAndNewAskChatShowWithAIOn() {
        var on = context(conversation: true)
        on.aiAvailable = true
        XCTAssertEqual(command("read.summary", on)?.keyboardShortcut, "I")
        XCTAssertEqual(CommandRegistry.action(forID: "read.summary"), .key(.summary))
        XCTAssertEqual(command("ask.newChat", on)?.keyboardShortcut, "⇧⌘J")
        XCTAssertEqual(CommandRegistry.action(forID: "ask.newChat"), .newAskChat)
        XCTAssertNil(command("read.summary", context(conversation: true)), "AI off")
        XCTAssertNil(command("ask.newChat", context()), "AI off")
        var noConversation = context()
        noConversation.aiAvailable = true
        XCTAssertNil(command("read.summary", noConversation))
    }

    func testRemindNeedsSnooze() {
        XCTAssertEqual(command("mail.snooze", context(conversation: true))?.keyboardShortcut, "H")
    }

    func testReplyOnlyForTheOpenConversation() {
        XCTAssertNotNil(command("ui.compose_reply", context(conversation: true)))
        XCTAssertNil(command("ui.compose_reply", context(selection: 3)))
    }

    func testFocusedListRowIsAOneConversationTarget() {
        let focused = context(selection: 1)
        XCTAssertNotNil(command("mail.archive", focused))
        XCTAssertEqual(command("mail.snooze", focused)?.keyboardShortcut, "H")
    }

    func testUndoOnlyWhenSomethingCanBeUndone() {
        XCTAssertNil(command("action.undo", context()))
        XCTAssertEqual(command("action.undo", context(undo: true))?.keyboardShortcut, "Z")
    }

    func testEveryCommandShowsItsShortcut() {
        let ctx = context(conversation: true)
        XCTAssertEqual(command("mail.archive", ctx)?.keyboardShortcut, "E")
        XCTAssertEqual(command("go.done", ctx)?.keyboardShortcut, "G E")
        XCTAssertEqual(command("go.inbox", ctx)?.keyboardShortcut, "G I")
        XCTAssertEqual(command("search_mail", ctx)?.keyboardShortcut, "/")
        XCTAssertEqual(command("open_settings", ctx)?.keyboardShortcut, "⌘,")
        XCTAssertNil(command("open_approval_queue", ctx)?.keyboardShortcut)
        XCTAssertNotNil(command("open_approval_queue", ctx), "Agent approvals leave the menu bar")
    }

    func testGroupsInOrderWithSearchLast() {
        let commands = CommandRegistry.commands(for: context(conversation: true))
        var seen: [CommandCenterCategory] = []
        for command in commands where seen.last != command.category { seen.append(command.category) }
        XCTAssertEqual(seen, [.actions, .goTo, .mailbox, .accountsSettings, .agent, .search])
        XCTAssertEqual(commands.last?.id, "search_mail")
        XCTAssertEqual(Set(commands.map(\.id)).count, commands.count)
    }

    func testAccountsGroup() {
        let ctx = context()
        XCTAssertEqual(command("account.account:a", ctx)?.title, "Switch to Work")
        XCTAssertEqual(command("account.account:a", ctx)?.keyboardShortcut, "⌃1")
        XCTAssertEqual(command("account.account:b", ctx)?.keyboardShortcut, "⌃2")
        XCTAssertEqual(command("account.all", ctx)?.keyboardShortcut, "⌃0")
        XCTAssertEqual(command("add_account", ctx)?.title, "Add account")
    }

    func testSmartInboxHiddenWhenDisabled() {
        XCTAssertNotNil(command("go_smart_inbox", context()))
        XCTAssertNil(command("go_smart_inbox", context(smart: false)))
    }

    func testMuteAndMuteSenderWithTheirShortcut() {
        var ctx = context(conversation: true)
        ctx.mute = CommandMuteState(canMute: true, isMuted: false, sender: "news@shop.com", senderIsMuted: false)
        XCTAssertEqual(command("mail.mute", ctx)?.title, "Mute")
        XCTAssertEqual(command("mail.mute", ctx)?.keyboardShortcut, "⇧M")
        XCTAssertEqual(command("action.muteSender", ctx)?.title, "Mute sender")
        XCTAssertNil(command("action.muteSender", ctx)?.keyboardShortcut)

        ctx.mute = CommandMuteState(canMute: true, isMuted: true, sender: "news@shop.com", senderIsMuted: true)
        XCTAssertEqual(command("mail.unmute", ctx)?.title, "Unmute")
        XCTAssertEqual(command("mail.unmute", ctx)?.keyboardShortcut, "⇧M")
        XCTAssertEqual(command("action.muteSender", ctx)?.title, "Unmute sender")
    }

    func testCommandUShortcutShown() {
        var ctx = context(conversation: true)
        XCTAssertNil(command("action.unsubscribe", ctx), "shown only when Unsubscribe is offered")
        ctx.offersUnsubscribe = true
        XCTAssertEqual(command("action.unsubscribe", ctx)?.title, "Unsubscribe")
        XCTAssertEqual(command("action.unsubscribe", ctx)?.keyboardShortcut, "⌘U")
        var bulk = context(selection: 2)
        bulk.offersUnsubscribe = true
        XCTAssertNil(command("action.unsubscribe", bulk), "one conversation at a time")
        XCTAssertEqual(CommandRegistry.action(forID: "action.unsubscribe"), .unsubscribe)
        XCTAssertEqual(
            ShortcutListSheet.groups.first { $0.title == "Act" }?.shortcuts.first { $0.keys == "⌘U" }?.title,
            "Unsubscribe"
        )
    }

    func testMuteNeedsOneConversationWithARoot() {
        var ctx = context(conversation: true)
        XCTAssertNil(command("mail.mute", ctx), "no mute state: nothing to mute")
        ctx.mute = CommandMuteState(canMute: false, isMuted: false, sender: nil, senderIsMuted: false)
        XCTAssertNil(command("mail.mute", ctx), "a conversation without a root Message-ID can't be muted")
        XCTAssertNil(command("action.muteSender", ctx))
        var bulk = context(selection: 3)
        bulk.mute = CommandMuteState(canMute: true, isMuted: false, sender: "a@x.com", senderIsMuted: false)
        XCTAssertNil(command("mail.mute", bulk), "⇧M acts on one conversation")
        XCTAssertNil(command("action.muteSender", bulk))
    }

    // MARK: - Splits

    private let tabs = [
        InboxSplitTab(id: .important, title: "Important", unreadCount: 3),
        InboxSplitTab(id: .all, title: "All", unreadCount: 5),
        InboxSplitTab(id: InboxSplitID("notifications"), title: "Notifications", unreadCount: 0),
        InboxSplitTab(id: InboxSplitID("newsletters"), title: "Newsletters", unreadCount: 2),
    ]

    private func splitContext(
        selection: Int = 1, sender: String? = "news@shop.com", override: SenderSplitTarget? = nil, showsSplits: Bool = true
    ) -> CommandContext {
        var ctx = context(selection: selection)
        ctx.splitTabs = tabs
        ctx.focusedSender = sender
        ctx.senderOverride = override
        ctx.showsSplits = showsSplits
        return ctx
    }

    private func moveIDs(_ context: CommandContext) -> [String] {
        CommandRegistry.commands(for: context).map(\.id).filter { $0.hasPrefix("action.moveTo") }
    }

    func testMoveCommandsListEverySplitButCurrentTarget() {
        XCTAssertEqual(moveIDs(splitContext()), [
            "action.moveToImportant", "action.moveToSplit.notifications", "action.moveToSplit.newsletters",
        ])
        XCTAssertEqual(command("action.moveToImportant", splitContext())?.title, "Move to Important")
        XCTAssertEqual(command("action.moveToSplit.newsletters", splitContext())?.title, "Move to split › Newsletters")
        XCTAssertEqual(command("action.moveToSplit.newsletters", splitContext())?.category, .actions)
        XCTAssertEqual(moveIDs(splitContext(override: .split(InboxSplitID("newsletters")))), [
            "action.moveToImportant", "action.moveToSplit.notifications",
        ])
        XCTAssertEqual(moveIDs(splitContext(override: .important)), [
            "action.moveToSplit.notifications", "action.moveToSplit.newsletters",
        ])
    }

    func testMoveCommandsNeedASender() {
        XCTAssertEqual(moveIDs(splitContext(sender: nil)), [])
        XCTAssertEqual(moveIDs(splitContext(selection: 3)), [], "a sender for one conversation")
        XCTAssertEqual(moveIDs(splitContext(selection: 0)), [], "nothing focused or open")
        XCTAssertEqual(moveIDs(splitContext(showsSplits: false)), [])
    }

    func testGoToSplitCommandsForEveryTab() {
        let commands = CommandRegistry.commands(for: splitContext(selection: 0, sender: nil))
        let goTo = commands.filter { $0.id.hasPrefix("goto.split.") }
        XCTAssertEqual(goTo.map(\.id), [
            "goto.split.important", "goto.split.all", "goto.split.notifications", "goto.split.newsletters",
        ])
        XCTAssertEqual(goTo.map(\.title), ["Go to Important", "Go to All", "Go to Notifications", "Go to Newsletters"])
        XCTAssertTrue(goTo.allSatisfy { $0.category == .goTo })
        XCTAssertEqual(commands.first { $0.id == "split.new" }?.title, "New split…")
        XCTAssertEqual(commands.first { $0.id == "split.settings" }?.title, "Split settings")
        let hidden = CommandRegistry.commands(for: splitContext(showsSplits: false)).map(\.id)
        XCTAssertFalse(hidden.contains { $0.hasPrefix("goto.split.") || $0.hasPrefix("split.") })
    }

    func testActionForIDParsesSplitSuffix() {
        XCTAssertEqual(CommandRegistry.action(forID: "action.moveToImportant"), .moveSender(.important))
        XCTAssertEqual(
            CommandRegistry.action(forID: "action.moveToSplit.label.trips"),
            .moveSender(.split(InboxSplitID("label.trips")))
        )
        XCTAssertEqual(CommandRegistry.action(forID: "goto.split.important"), .goToSplit(.important))
        XCTAssertEqual(CommandRegistry.action(forID: "goto.split.all"), .goToSplit(.all))
        XCTAssertNotEqual(CommandRegistry.action(forID: "action.moveToSplit.all"), .moveSender(.split(.all)),
                          "All is never a sender's pin")
        XCTAssertEqual(CommandRegistry.action(forID: "goto.split.filter.x-1"), .goToSplit(InboxSplitID("filter.x-1")))
        XCTAssertEqual(CommandRegistry.action(forID: "split.new"), .newSplit)
        XCTAssertEqual(CommandRegistry.action(forID: "split.settings"), .splitSettings)
        XCTAssertEqual(CommandRegistry.action(forID: "split.getMeToZero"), .getMeToZero)
        XCTAssertNil(CommandRegistry.action(forID: "action.moveToSplit."))
        XCTAssertNil(CommandRegistry.action(forID: "action.moveToSplit.important"), "Important has its own command")
        XCTAssertNil(CommandRegistry.action(forID: "goto.split."))
    }

    func testActionMapping() {
        XCTAssertEqual(CommandRegistry.action(forID: "mail.mute"), .key(.mute))
        XCTAssertEqual(CommandRegistry.action(forID: "action.muteSender"), .muteSender)
        XCTAssertEqual(CommandRegistry.action(forID: "mail.archive"), .key(.done))
        XCTAssertEqual(CommandRegistry.action(forID: "go.done"), .key(.go(.done)))
        XCTAssertEqual(CommandRegistry.action(forID: "account.all"), .account(.all))
        XCTAssertEqual(CommandRegistry.action(forID: "account.account:a"), .account(.account(AccountID("a"))))
        XCTAssertEqual(CommandRegistry.action(forID: "add_account"), .addAccount)
        XCTAssertNil(CommandRegistry.action(forID: "nope"))
    }
}
#endif
