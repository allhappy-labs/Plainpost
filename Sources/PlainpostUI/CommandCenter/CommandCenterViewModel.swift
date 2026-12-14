import Combine
import Foundation
import SwiftUI

public enum CommandCenterMoveDirection: Sendable {
    case up
    case down
}

public enum CommandCenterCategory: String, CaseIterable, Equatable, Sendable {
    case search
    case navigation
    case ai
    case mailAction
    case label
    case compose
    case maintenance
    // The Mac groups, in ⌘K's order.
    case actions
    case goTo
    case mailbox
    case accountsSettings
    case agent

    public var displayName: String {
        switch self {
        case .search:
            "Search"
        case .navigation:
            "Navigation"
        case .ai:
            "AI"
        case .mailAction:
            "Mail"
        case .label:
            "Labels"
        case .compose:
            "Compose"
        case .maintenance:
            "Maintenance"
        case .actions:
            "Actions"
        case .goTo:
            "Go to"
        case .mailbox:
            "Mailbox"
        case .accountsSettings:
            "Accounts & Settings"
        case .agent:
            "Agent"
        }
    }
}

public struct CommandCenterCommand: Equatable, Sendable, Identifiable {
    public let id: String
    public let title: String
    public let category: CommandCenterCategory
    public let systemImage: String
    public let keyboardShortcut: String?
    /// Words ⌘K also finds the command by ("split" for Go to <split>), ranked as its title is.
    public let keywords: [String]

    public init(
        id: String,
        title: String,
        category: CommandCenterCategory,
        systemImage: String,
        keyboardShortcut: String? = nil,
        keywords: [String] = []
    ) {
        self.id = id
        self.title = title
        self.category = category
        self.systemImage = systemImage
        self.keyboardShortcut = keyboardShortcut
        self.keywords = keywords
    }
}

/// A titled run of commands in the panel.
struct CommandCenterSection: Equatable, Identifiable {
    let title: String
    let commands: [CommandCenterCommand]
    var id: String { title }

    /// What ⌘K's list stacks for `sections`: each non-empty group's title, then its rows.
    static func listItems(_ sections: [CommandCenterSection]) -> [PlainpostPaletteMetrics.ListItem] {
        sections.filter { !$0.commands.isEmpty }.flatMap { section in
            [.header] + Array(repeating: .row, count: section.commands.count)
        }
    }

    /// The group a row names beside its title, only where it adds something: not where the
    /// section is that group, and not where the title says it already ("Go to Calendar" under
    /// Recent isn't "Go to", "Open settings" isn't "Accounts & Settings"). So Recent shows
    /// "Get me to zero…  Mailbox" but plain "Open settings".
    func subtitle(for command: CommandCenterCommand) -> String? {
        let group = command.category.displayName
        guard group != title else { return nil }
        let commandTitle = command.title.lowercased()
        if commandTitle.hasPrefix(group.lowercased()) { return nil }
        let titleWords = Set(Self.words(commandTitle))
        let named = Self.words(group.lowercased()).contains { $0.count > 3 && titleWords.contains($0) }
        return named ? nil : group
    }

    private static func words(_ text: String) -> [String] {
        text.split { !$0.isLetter }.map(String.init)
    }
}

public enum CommandCenterError: Error, Equatable, Sendable {
    case commandNotFound
    case noCommandSelected
}

@MainActor
public final class CommandCenterViewModel: ObservableObject {
    @Published public var query: String {
        didSet { synchronizeSelection() }
    }
    @Published public private(set) var isPresented: Bool
    @Published public private(set) var statusMessage: String?
    @Published public private(set) var lastExecutedCommandID: String?
    @Published public private(set) var selectedCommandID: String?

    @Published public var smartInboxEnabled = true {
        didSet { synchronizeSelection() }
    }
    /// Up to 5 executed command IDs, newest first. Stored under `recentsStorageKey`.
    @Published public private(set) var recentIDs: [String]

    /// Where the recents live in `UserDefaults`, as `@AppStorage` would read them.
    public static let recentsStorageKey = "Plainpost.commandCenter.recents"
    private static let recentsLimit = 5

    private let baseCommands: [CommandCenterCommand]
    private let defaults: UserDefaults

    #if os(macOS)
    /// What the Mac window can act on. Set, the commands come from `CommandRegistry`.
    var context: CommandContext? {
        didSet { if context != oldValue { synchronizeSelection() } }
    }

    /// Reads the window's context each time ⌘K opens.
    var contextProvider: (@MainActor () -> CommandContext?)?
    #endif

    public init(
        commands: [CommandCenterCommand] = CommandCenterViewModel.defaultCommands,
        defaults: UserDefaults = .standard
    ) {
        self.baseCommands = commands
        self.defaults = defaults
        self.recentIDs = defaults.stringArray(forKey: Self.recentsStorageKey) ?? []
        self.query = ""
        self.isPresented = false
        self.selectedCommandID = commands.first?.id
    }

    public var commands: [CommandCenterCommand] {
        #if os(macOS)
        if let context { return CommandRegistry.commands(for: context) }
        #endif
        return baseCommands
    }

    /// What the panel lists, in order: the Mac context's recents, then its groups with
    /// fuzzy-ranked rows and Search mail last; elsewhere the default groups, substring-filtered.
    var sections: [CommandCenterSection] {
        #if os(macOS)
        if context != nil { return macSections() }
        #endif
        let filtered = legacyFilteredCommands
        return CommandCenterCategory.allCases.compactMap { category in
            let inGroup = filtered.filter { $0.category == category }
            return inGroup.isEmpty ? nil : CommandCenterSection(title: category.displayName, commands: inGroup)
        }
    }

    public var filteredCommands: [CommandCenterCommand] {
        #if os(macOS)
        if context != nil { return macSections().flatMap(\.commands) }
        #endif
        return legacyFilteredCommands
    }

    #if os(macOS)
    private func macSections() -> [CommandCenterSection] {
        let all = commands
        let normalized = query.trimmingCharacters(in: .whitespacesAndNewlines)
        var sections: [CommandCenterSection] = []
        var recents: [CommandCenterCommand] = []
        if normalized.isEmpty {
            recents = recentIDs.compactMap { id in all.first { $0.id == id } }
            if !recents.isEmpty { sections.append(CommandCenterSection(title: "Recent", commands: recents)) }
        }
        let skipped = Set(recents.map(\.id))
        let order: [CommandCenterCategory] = [.actions, .goTo, .mailbox, .accountsSettings, .agent]
        for category in order {
            let scored: [(command: CommandCenterCommand, score: Int)] = all.compactMap { command in
                guard command.category == category, !skipped.contains(command.id),
                      let score = ([command.title] + command.keywords)
                        .compactMap({ FuzzyMatch.score(query: normalized, in: $0) }).max() else { return nil }
                return (command, score)
            }
            // Stable: equal scores keep the registry's order.
            let ranked = scored.enumerated().sorted { ($0.element.score, -$0.offset) > ($1.element.score, -$1.offset) }
            if !ranked.isEmpty {
                sections.append(CommandCenterSection(title: category.displayName, commands: ranked.map(\.element.command)))
            }
        }
        if let search = all.first(where: { $0.id == "search_mail" }), !skipped.contains(search.id) {
            sections.append(CommandCenterSection(title: search.category.displayName, commands: [search]))
        }
        return sections
    }
    #endif

    private var legacyFilteredCommands: [CommandCenterCommand] {
        let commands = commands.filter { smartInboxEnabled || $0.id != "go_smart_inbox" }
        let normalized = query.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        guard !normalized.isEmpty else {
            return commands
        }

        let matchingCommands = commands.filter { command in
            command.id != "search_mail"
                && (command.title.lowercased().contains(normalized)
                || command.category.displayName.lowercased().contains(normalized)
                )
        }
        let mailSearch = commands.first { $0.id == "search_mail" }
        return matchingCommands + [mailSearch].compactMap { $0 }
    }

    public func open() {
        #if os(macOS)
        if let contextProvider { context = contextProvider() }
        #endif
        query = ""
        selectedCommandID = filteredCommands.first?.id
        isPresented = true
    }

    /// Opens on `query`, as if typed.
    func open(query: String) {
        open()
        self.query = query
        selectedCommandID = filteredCommands.first?.id
    }

    public func close() {
        isPresented = false
    }

    public func select(commandID: String) {
        guard filteredCommands.contains(where: { $0.id == commandID }) else {
            return
        }
        selectedCommandID = commandID
    }

    public func moveSelection(_ direction: CommandCenterMoveDirection) {
        let availableCommands = filteredCommands
        guard !availableCommands.isEmpty else {
            selectedCommandID = nil
            return
        }

        guard let selectedCommandID,
              let currentIndex = availableCommands.firstIndex(where: { $0.id == selectedCommandID }) else {
            self.selectedCommandID = availableCommands.first?.id
            return
        }

        switch direction {
        case .down:
            self.selectedCommandID = availableCommands[(currentIndex + 1) % availableCommands.count].id
        case .up:
            self.selectedCommandID = availableCommands[(currentIndex - 1 + availableCommands.count) % availableCommands.count].id
        }
    }

    @discardableResult
    public func submitSelected() throws -> CommandCenterCommand {
        guard let selectedCommandID else {
            throw CommandCenterError.noCommandSelected
        }
        guard let command = commands.first(where: { $0.id == selectedCommandID }) else {
            throw CommandCenterError.commandNotFound
        }
        try execute(commandID: selectedCommandID)
        return command
    }

    public func execute(commandID: String) throws {
        guard smartInboxEnabled || commandID != "go_smart_inbox" else {
            throw CommandCenterError.commandNotFound
        }
        guard let command = commands.first(where: { $0.id == commandID }) else {
            throw CommandCenterError.commandNotFound
        }
        lastExecutedCommandID = command.id
        recordRecent(command.id)
        statusMessage = command.title
        close()
    }

    private func recordRecent(_ id: String) {
        #if os(macOS)
        guard context != nil else { return }
        recentIDs = Array(([id] + recentIDs.filter { $0 != id }).prefix(Self.recentsLimit))
        defaults.set(recentIDs, forKey: Self.recentsStorageKey)
        #endif
    }

    private func synchronizeSelection() {
        let availableCommands = filteredCommands
        guard !availableCommands.isEmpty else {
            selectedCommandID = nil
            return
        }
        selectedCommandID = availableCommands.first?.id
    }

    public static func preview() -> CommandCenterViewModel {
        CommandCenterViewModel()
    }

    public static let defaultCommands: [CommandCenterCommand] = [
        CommandCenterCommand(id: "search_mail", title: "Search mail", category: .search, systemImage: "magnifyingglass", keyboardShortcut: "⌘F"),
        CommandCenterCommand(id: "go_smart_inbox", title: "Go to Smart Inbox", category: .navigation, systemImage: "tray.full", keyboardShortcut: "⌘1"),
        CommandCenterCommand(id: "go_drafts", title: "Go to Drafts", category: .navigation, systemImage: "doc.text"),
        CommandCenterCommand(id: "open_settings", title: "Open settings", category: .navigation, systemImage: "gearshape", keyboardShortcut: "⌘,"),
        CommandCenterCommand(id: "open_approval_queue", title: "Open agent approvals", category: .navigation, systemImage: "checkmark.seal", keyboardShortcut: "⌘2"),
        CommandCenterCommand(id: "create_new_draft", title: "Create new draft", category: .compose, systemImage: "square.and.pencil", keyboardShortcut: "⌘N"),
        CommandCenterCommand(id: "open_ai_index_status", title: "Open AI index status", category: .navigation, systemImage: "chart.bar")
    ]
}
