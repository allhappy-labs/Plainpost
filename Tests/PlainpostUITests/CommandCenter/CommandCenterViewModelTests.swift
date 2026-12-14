import XCTest
import PlainpostCore
@testable import PlainpostUI

final class CommandCenterViewModelTests: XCTestCase {
    @MainActor
    func testDefaultCommandsCoverMVPCommandCenterSurface() {
        let viewModel = CommandCenterViewModel.preview()

        XCTAssertEqual(
            viewModel.commands.map(\.title),
            [
                "Search mail",
                "Go to Smart Inbox",
                "Go to Drafts",
                "Open settings",
                "Open agent approvals",
                "Create new draft",
                "Open AI index status"
            ]
        )
        XCTAssertEqual(viewModel.commands.first?.keyboardShortcut, "⌘F")
        XCTAssertEqual(viewModel.commands.first?.category, .search)
    }

    @MainActor
    func testDefaultCommandsExposeNativeMacShortcuts() {
        let shortcuts = Dictionary(
            uniqueKeysWithValues: CommandCenterViewModel.defaultCommands.map { ($0.id, $0.keyboardShortcut) }
        )

        XCTAssertEqual(shortcuts["search_mail"] ?? nil, "⌘F")
        XCTAssertEqual(shortcuts["go_smart_inbox"] ?? nil, "⌘1")
        XCTAssertEqual(shortcuts["open_approval_queue"] ?? nil, "⌘2")
        XCTAssertEqual(shortcuts["open_settings"] ?? nil, "⌘,")
        XCTAssertEqual(shortcuts["create_new_draft"] ?? nil, "⌘N")
    }

    @MainActor
    func testCommandFilteringIsCaseInsensitiveAndStable() {
        let viewModel = CommandCenterViewModel.preview()

        viewModel.query = "DRAFT"

        XCTAssertEqual(
            viewModel.filteredCommands.map(\.title),
            ["Go to Drafts", "Create new draft", "Search mail"]
        )
        XCTAssertEqual(viewModel.selectedCommandID, "go_drafts")
    }

    @MainActor
    func testKeyboardSelectionWrapsAndSubmitExecutesSelectedCommand() throws {
        let viewModel = CommandCenterViewModel.preview()

        viewModel.open()
        XCTAssertEqual(viewModel.selectedCommandID, "search_mail")

        viewModel.moveSelection(.up)
        XCTAssertEqual(viewModel.selectedCommandID, "open_ai_index_status")

        viewModel.moveSelection(.down)
        XCTAssertEqual(viewModel.selectedCommandID, "search_mail")

        let command = try viewModel.submitSelected()
        XCTAssertEqual(command.id, "search_mail")
        XCTAssertEqual(viewModel.lastExecutedCommandID, "search_mail")
        XCTAssertFalse(viewModel.isPresented)
    }

    @MainActor
    func testUnknownCommandQueryFallsBackToMailSearch() {
        let viewModel = CommandCenterViewModel.preview()

        viewModel.open()
        viewModel.query = "no matching command"

        XCTAssertEqual(viewModel.filteredCommands.map(\.id), ["search_mail"])
        XCTAssertEqual(viewModel.selectedCommandID, "search_mail")
        XCTAssertEqual(try? viewModel.submitSelected().id, "search_mail")
        XCTAssertEqual(viewModel.query, "no matching command")
    }

    @MainActor
    func testOpenExecuteAndCloseUpdatesLocalCommandState() {
        let viewModel = CommandCenterViewModel.preview()

        viewModel.open()
        XCTAssertTrue(viewModel.isPresented)

        try? viewModel.execute(commandID: "open_approval_queue")

        XCTAssertEqual(viewModel.lastExecutedCommandID, "open_approval_queue")
        XCTAssertEqual(viewModel.statusMessage, "Open agent approvals")
        XCTAssertFalse(viewModel.isPresented)

        viewModel.open()
        viewModel.close()
        XCTAssertFalse(viewModel.isPresented)
    }

    func testAppCommandNotificationRoundTripsThroughNotificationPayload() {
        let notification = Notification(
            name: .plainpostAppCommand,
            object: PlainpostAppCommand.commandCenter.rawValue
        )

        XCTAssertEqual(notification.plainpostAppCommand, .commandCenter)
    }

    @MainActor
    func testCommandCenterPanelExecutionCallbackReceivesSelectedCommand() {
        let viewModel = CommandCenterViewModel.preview()
        var executedCommand: CommandCenterCommand?
        let panel = CommandCenterPanel(viewModel: viewModel) { command in
            executedCommand = command
        }

        try? viewModel.execute(commandID: "open_settings")
        panel.onExecute(CommandCenterViewModel.defaultCommands.first { $0.id == "open_settings" }!)

        XCTAssertEqual(executedCommand?.id, "open_settings")
    }

    #if os(macOS)
    @MainActor private func macModel(_ suite: String = UUID().uuidString) -> CommandCenterViewModel {
        let defaults = UserDefaults(suiteName: suite)!
        defaults.removePersistentDomain(forName: suite)
        let model = CommandCenterViewModel(defaults: defaults)
        model.context = CommandContext(
            hasConversation: true, selectionCount: 0, accounts: [], smartInboxEnabled: true
        )
        return model
    }

    @MainActor
    func testRecentsFirstOnEmptyQuery() throws {
        let model = macModel()
        XCTAssertEqual(CommandCenterViewModel.recentsStorageKey, "Plainpost.commandCenter.recents")
        model.open()
        try model.execute(commandID: "go.drafts")
        try model.execute(commandID: "mail.flag")
        model.open()
        XCTAssertEqual(model.filteredCommands.prefix(2).map(\.id), ["mail.flag", "go.drafts"])
        XCTAssertEqual(model.sections.first?.title, "Recent")
        XCTAssertEqual(Set(model.filteredCommands.map(\.id)).count, model.filteredCommands.count)
        model.query = "star"
        XCTAssertNotEqual(model.sections.first?.title, "Recent")
    }

    @MainActor
    func testRecentsPersistAcrossInstances() throws {
        let suite = UUID().uuidString
        let defaults = UserDefaults(suiteName: suite)!
        defer { defaults.removePersistentDomain(forName: suite) }
        let first = CommandCenterViewModel(defaults: defaults)
        first.context = CommandContext(hasConversation: true, selectionCount: 0,
                                       accounts: [], smartInboxEnabled: true)
        try first.execute(commandID: "go.sent")
        try first.execute(commandID: "mail.flag")
        let second = CommandCenterViewModel(defaults: defaults)
        XCTAssertEqual(second.recentIDs, ["mail.flag", "go.sent"])
        XCTAssertEqual(defaults.stringArray(forKey: CommandCenterViewModel.recentsStorageKey), ["mail.flag", "go.sent"])
    }

    @MainActor
    func testRecentsAreCappedAtFiveAndSkipUnavailable() throws {
        let model = macModel()
        for id in ["go.inbox", "go.starred", "go.drafts", "go.sent", "go.done", "go.muted"] {
            try model.execute(commandID: id)
        }
        XCTAssertEqual(model.recentIDs, ["go.muted", "go.done", "go.sent", "go.drafts", "go.starred"])
        try model.execute(commandID: "mail.snooze")
        model.context = CommandContext(
            hasConversation: false, selectionCount: 0, accounts: [], smartInboxEnabled: true
        )
        XCTAssertFalse(model.filteredCommands.map(\.id).contains("mail.snooze"))
        XCTAssertEqual(model.sections.first?.title, "Recent")
        XCTAssertEqual(model.sections.first?.commands.first?.id, "go.muted")
    }

    /// "split" finds Go to <split> too, not only the commands with "Split" in their title.
    @MainActor
    func testSplitQueryListsGoToSplitCommands() {
        let model = macModel()
        model.context = CommandContext(
            hasConversation: false, selectionCount: 0, accounts: [], smartInboxEnabled: true,
            splitTabs: [InboxSplitTab(id: .important, title: "Important", unreadCount: 0),
                        InboxSplitTab(id: InboxSplitID("newsletters"), title: "Newsletters", unreadCount: 0)],
            showsSplits: true
        )
        model.query = "split"
        let ids = model.filteredCommands.map(\.id)
        XCTAssertTrue(ids.contains("goto.split.important"), "\(ids)")
        XCTAssertTrue(ids.contains("goto.split.newsletters"), "\(ids)")
        XCTAssertTrue(ids.contains("split.new"))
        XCTAssertFalse(ids.contains("go.drafts"))
    }

    @MainActor
    func testFuzzyQueryRanksWordStartsAndKeepsSearchLast() {
        let model = macModel()
        model.query = "md"
        XCTAssertEqual(model.filteredCommands.first?.id, "mail.archive")
        XCTAssertEqual(model.filteredCommands.last?.id, "search_mail")
        model.query = "zzzzqq"
        XCTAssertEqual(model.filteredCommands.map(\.id), ["search_mail"])
    }
    #endif
}
