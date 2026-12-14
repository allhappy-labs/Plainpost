import Foundation
import SwiftUI

/// A key combination of a compose command, as SwiftUI binds it and as the palette shows it.
struct ComposeShortcut: Equatable, Sendable {
    /// The key: a character, or Return.
    enum Key: Equatable, Sendable {
        case character(Character)
        case `return`
    }

    let key: Key
    let shift: Bool
    var option = false

    var keyEquivalent: KeyEquivalent {
        switch key {
        case let .character(character): KeyEquivalent(character)
        case .return: .return
        }
    }

    var modifiers: EventModifiers {
        var modifiers: EventModifiers = [.command]
        if shift { modifiers.insert(.shift) }
        if option { modifiers.insert(.option) }
        return modifiers
    }

    /// "⇧⌘H", "⌘;", "⇧⌘↩", "⌥⌘↩".
    var label: String {
        let key = switch key {
        case let .character(character): String(character).uppercased()
        case .return: "↩"
        }
        return (option ? "⌥" : "") + (shift ? "⇧" : "") + "⌘" + key
    }
}

/// What compose can do from its ⌘K palette (and, for most, its own shortcut).
enum ComposeCommand: String, CaseIterable, Identifiable, Sendable {
    case remindMe, sendLater, insertSnippet, addCc, addBcc, changeFrom, attach, ai, sendSeparately, sendAndDone, popOut, discard

    var id: String { rawValue }

    var title: String {
        switch self {
        case .remindMe: "Remind Me"
        case .sendLater: "Send Later"
        case .insertSnippet: "Insert Snippet"
        case .addCc: "Add Cc"
        case .addBcc: "Add Bcc"
        case .changeFrom: "Change From"
        case .attach: "Attach Files"
        case .ai: "AI"
        case .sendSeparately: "Send Separately"
        case .sendAndDone: "Send & Done"
        case .popOut: "Open in Window"
        case .discard: "Discard Draft"
        }
    }

    var symbol: String {
        switch self {
        case .remindMe: "bell"
        case .sendLater: "clock"
        case .insertSnippet: "text.insert"
        case .addCc: "person.badge.plus"
        case .addBcc: "eye.slash"
        case .changeFrom: "person.crop.circle"
        case .attach: "paperclip"
        case .ai: "sparkles"
        case .sendSeparately: "person.2"
        case .sendAndDone: "checkmark.circle"
        case .popOut: "macwindow.on.rectangle"
        case .discard: "trash"
        }
    }

    /// Other words a search finds it by.
    var keywords: [String] {
        switch self {
        case .remindMe: ["reminder", "follow", "up", "nudge"]
        case .sendLater: ["schedule", "delay"]
        case .insertSnippet: ["template", "snippets"]
        case .addCc: ["copy", "carbon"]
        case .addBcc: ["blind", "copy"]
        case .changeFrom: ["account", "sender", "identity"]
        case .attach: ["file", "attachment", "add"]
        case .ai: ["write", "rewrite", "shorter", "formal", "grammar", "translate"]
        case .sendSeparately: ["each", "individually", "split"]
        case .sendAndDone: ["archive", "finish"]
        case .popOut: ["pop", "out", "window", "detach"]
        case .discard: ["delete", "remove", "trash"]
        }
    }

    /// The shortcut table. Send Separately has none. ⇧⌘↩ is Send & Done (spec §5.9), so Open
    /// in Window is ⌥⌘↩.
    var shortcut: ComposeShortcut? {
        switch self {
        case .remindMe: ComposeShortcut(key: .character("h"), shift: true)
        case .sendLater: ComposeShortcut(key: .character("l"), shift: true)
        case .insertSnippet: ComposeShortcut(key: .character(";"), shift: false)
        case .addCc: ComposeShortcut(key: .character("c"), shift: true)
        case .addBcc: ComposeShortcut(key: .character("b"), shift: true)
        case .changeFrom: ComposeShortcut(key: .character("f"), shift: true)
        case .attach: ComposeShortcut(key: .character("a"), shift: true)
        case .ai: ComposeShortcut(key: .character("j"), shift: false)
        case .sendSeparately: nil
        case .sendAndDone: ComposeShortcut(key: .return, shift: true)
        case .popOut: ComposeShortcut(key: .return, shift: false, option: true)
        case .discard: ComposeShortcut(key: .character(","), shift: true)
        }
    }

    /// The commands of `available` that `query` finds, in the palette's order. Every word of
    /// the query must start a word of the title or a keyword (ignoring case and accents), or,
    /// from three letters on, appear inside the title; titles the query starts come first. An
    /// empty query lists all.
    static func matching(_ query: String, in available: [ComposeCommand]) -> [ComposeCommand] {
        let words = query.split(whereSeparator: \.isWhitespace).map { fold(String($0)) }
        guard !words.isEmpty else { return available }
        let found = available.filter { command in
            let title = fold(command.title)
            let candidates = title.split(whereSeparator: { !$0.isLetter && !$0.isNumber }).map(String.init)
                + command.keywords.map(fold)
            return words.allSatisfy { word in
                candidates.contains { $0.hasPrefix(word) } || (word.count >= 3 && title.contains(word))
            }
        }
        let joined = words.joined(separator: " ")
        return found.filter { fold($0.title).hasPrefix(joined) } + found.filter { !fold($0.title).hasPrefix(joined) }
    }

    private static func fold(_ text: String) -> String {
        text.folding(options: [.caseInsensitive, .diacriticInsensitive], locale: nil)
    }
}

/// The palette's state: what's typed and which row is highlighted. Pure, so the arrows and
/// Return are tested without a view.
struct ComposeCommandPaletteState: Equatable {
    var query = ""
    var highlighted = 0

    func entries(_ available: [ComposeCommand]) -> [ComposeCommand] {
        ComposeCommand.matching(query, in: available)
    }

    mutating func setQuery(_ text: String) {
        query = text
        highlighted = 0
    }

    mutating func move(by offset: Int, in available: [ComposeCommand]) {
        let count = entries(available).count
        guard count > 0 else { return }
        highlighted = min(max(highlighted + offset, 0), count - 1)
    }

    /// What Return runs: the highlighted entry.
    func chosen(in available: [ComposeCommand]) -> ComposeCommand? {
        let entries = entries(available)
        guard !entries.isEmpty else { return nil }
        return entries[min(highlighted, entries.count - 1)]
    }
}

/// ⌘K while compose has focus: compose's own commands, filtered as you type, each with its
/// shortcut. ↑↓ move, Return runs the highlighted one, Escape closes. The Mac composer and,
/// with a hardware keyboard, the iPad and iPhone ones show it.
struct ComposeCommandPalette: View {
    let available: [ComposeCommand]
    let run: (ComposeCommand) -> Void
    let close: () -> Void
    /// The search field gaining and losing the keyboard; losing it (a click into the mailbox)
    /// closes the palette, so compose's shortcuts don't stay bound.
    var focusChanged: (Bool) -> Void = { _ in }
    @State private var state = ComposeCommandPaletteState()
    @FocusState private var isSearchFocused: Bool
    @State private var hadFocus = false

    var body: some View {
        let entries = state.entries(available)
        PlainpostPaletteSurface(width: 360) {
            VStack(spacing: 0) {
                SearchField(
                    "Compose commands",
                    text: Binding(get: { state.query }, set: { state.setQuery($0) }),
                    isFocused: $isSearchFocused,
                    accessibilityIdentifier: "compose.palette.search",
                    onSubmit: { runHighlighted() },
                    onMove: { state.move(by: $0, in: available) },
                    onEscape: close
                )
                if entries.isEmpty {
                    PlainpostPaletteEmpty(title: "No compose command matches.")
                        .frame(height: PlainpostPaletteMetrics.rowHeight * 2)
                        .accessibilityIdentifier("compose.palette.empty")
                } else {
                    VStack(spacing: 0) {
                        ForEach(Array(entries.enumerated()), id: \.element) { index, command in
                            row(command, highlighted: index == min(state.highlighted, entries.count - 1))
                        }
                    }
                    .padding(PlainpostPaletteMetrics.listPadding)
                }
            }
        }
        .onAppear { isSearchFocused = true }
        .onChange(of: isSearchFocused) { _, focused in
            focusChanged(focused)
            if focused {
                hadFocus = true
            } else if hadFocus {
                close()
            }
        }
        #if os(macOS)
        .onExitCommand(perform: close)
        #endif
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("compose.palette")
    }

    private func row(_ command: ComposeCommand, highlighted: Bool) -> some View {
        Button { run(command) } label: {
            PlainpostRow(systemImage: command.symbol, title: command.title, style: .palette, isSelected: highlighted) {
                if let shortcut = command.shortcut {
                    Keycap(shortcut.label, on: .overlay)
                }
            }
        }
        .buttonStyle(.plain)
        .accessibilityIdentifier("compose.palette.\(command.rawValue)")
    }

    private func runHighlighted() {
        guard let command = state.chosen(in: available) else { return }
        run(command)
    }
}
