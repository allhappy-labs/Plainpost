#if os(macOS)
import Foundation

enum MailKeyModifier: Hashable, Sendable {
    case shift, command, option, control, function
}

enum MailSpecialKey: Equatable, Sendable {
    case `return`, escape, upArrow, downArrow, tab
    /// ⌫ or ⌦: Trash, as # is.
    case delete
}

/// A key press reduced to what the resolver needs. `characters` are the key's characters
/// ignoring modifiers except Shift.
struct MailKeyEvent: Equatable, Sendable {
    var characters: String
    var modifiers: Set<MailKeyModifier> = []
    var isRepeat = false
    var specialKey: MailSpecialKey?
}

/// The window state single keys depend on. Any failing guard lets the key through.
struct MailKeyGuards: Equatable, Sendable {
    var keyWindowIsMailWindow: Bool
    var firstResponderIsText: Bool
    var firstResponderInWebView: Bool
    var hasSheet: Bool
    var paletteOpen: Bool
    var voiceOverRunning: Bool
    /// A popover floats over the window, whichever view has the keys.
    var hasPopover = false

    var allowsSingleKeys: Bool {
        keyWindowIsMailWindow && !firstResponderIsText && !firstResponderInWebView
            && !hasSheet && !paletteOpen && !voiceOverRunning && !hasPopover
    }

    /// Whatever floats over the list and takes its keys: the Command Center, the label and
    /// move palettes, the shortcut list, and the floating drawer (its Esc closes it).
    static func overlayOpen(
        commandCenter: Bool, commandSurfaces: Bool, movePalette: Bool, shortcutList: Bool, floatingDrawer: Bool,
        calendarForm: Bool = false
    ) -> Bool {
        commandCenter || commandSurfaces || movePalette || shortcutList || floatingDrawer || calendarForm
    }
}

/// Turns key presses into mail commands: plain single keys, the ⇧ keys, ↑/↓ and ⌘↑/⌘↓, ⌘A in the list,
/// Tab/⇧Tab between split tabs, and the G chord. Holds the chord's pending state, so the monitor owns one per window.
struct MailKeyMap {
    static let chordTimeout: TimeInterval = 1.5

    /// `.pass` = not ours, let it through; `.swallow` = consumed with no command (a chord
    /// prefix, or a bad chord second key).
    enum Outcome: Equatable {
        case command(MailKeyCommand), swallow, pass
    }

    private var chordStart: Date?

    private static let goKeys: [String: MailGoTarget] = [
        "i": .inbox, "s": .starred, "d": .drafts, "t": .sent, "e": .done, "m": .muted, "a": .allInboxes, "l": .labelPicker, "h": .reminders,
    ]
    /// The mail command keys come from the catalogue (`MailCommandCatalog`): each command's key runs its key path.
    private static let catalogueKeys: [(MailCommandKey, MailKeyCommand)] = MailCommandCatalog.commands.compactMap { command in
        guard let key = command.key, let keyCommand = MailKeyCommand(command: command.id) else { return nil }
        return (key, keyCommand)
    }
    private static func catalogue(shift: Bool) -> [String: MailKeyCommand] {
        var keys: [String: MailKeyCommand] = [:]
        for case let (.letter(character, shifted), command) in catalogueKeys where shifted == shift {
            keys[String(character)] = command
        }
        return keys
    }
    private static let plainKeys: [String: MailKeyCommand] = catalogue(shift: false).merging([
        "j": .next, "k": .previous, "x": .toggleSelect, "z": .undo,
        "c": .compose,
        "b": .newEventFromConversation,
    ]) { catalogue, _ in catalogue }
    private static let shiftedKeys: [String: MailKeyCommand] = catalogue(shift: true).merging([
        "j": .extendDown, "k": .extendUp, "z": .undo,
    ]) { catalogue, _ in catalogue }
    /// Matched with or without Shift: typed with Shift on a US layout, and "/" with Shift on
    /// others (⇧7 on German), so Shift is part of the character.
    private static let symbolKeys: [String: MailKeyCommand] = {
        var keys: [String: MailKeyCommand] = ["?": .shortcutList, "/": .search]
        for case let (.symbol(character), command) in catalogueKeys { keys[String(character)] = command }
        return keys
    }()

    mutating func resolve(
        _ event: MailKeyEvent, focus: MailKeyFocus, guards: MailKeyGuards,
        isSendPending: Bool, hasSelection: Bool = false, showsSplitTabs: Bool = false, canUndoReminder: Bool = false, now: Date
    ) -> Outcome {
        guard guards.allowsSingleKeys else { chordStart = nil; return .pass }
        let key = event.characters.lowercased()
        // Z undoes a pending send in any focus, before a mail action.
        let isZ = event.specialKey == nil && key == "z"
        guard focus != .none || (isSendPending && isZ) else { chordStart = nil; return .pass }

        let held = event.modifiers
        guard held.isDisjoint(with: [.command, .option, .control, .function]) else {
            chordStart = nil
            guard !event.isRepeat, focus != .utility, focus != .specialList, focus != .calendar else { return .pass }
            if Self.isTopBottom(event) { return .command(event.specialKey == .upArrow ? .top : .bottom) }
            // ⌘A selects the list's rows only while the list has the keys; a text field, a web
            // view or the reader keeps the system's Select All (the guards above let it through).
            if focus == .list, event.modifiers == [.command], event.specialKey == nil, key == "a" {
                return .command(.selectAll)
            }
            return .pass
        }
        if event.isRepeat {
            // Holding G while its chord waits: the repeats are part of the G.
            if chordStart != nil, event.specialKey == nil, key == "g" { return .swallow }
            if focus == .calendar { return Self.resolveCalendar(event, key: key, isSendPending: isSendPending) }
            // Held J/K and ↑/↓ keep moving; a held Tab keeps stepping through the splits.
            let isJK = event.specialKey == nil && (key == "j" || key == "k")
            guard isJK || Self.isArrow(event) || event.specialKey == .tab else { return .pass }
            return resolveKey(event, key: key, focus: focus, hasSelection: hasSelection, showsSplitTabs: showsSplitTabs)
        }

        if let start = chordStart {
            chordStart = nil
            if now.timeIntervalSince(start) <= Self.chordTimeout {
                guard event.specialKey == nil, held.isEmpty, let target = Self.goKeys[key] else { return .swallow }
                return .command(.go(target))
            }
        }
        if event.specialKey == nil, held.isEmpty, key == "g" {
            chordStart = now
            return .swallow
        }
        if focus == .calendar { return Self.resolveCalendar(event, key: key, isSendPending: isSendPending) }
        // Agent Approvals, AI Index Status, Reminders, Scheduled: the G chord, and Z for a pending
        // send or the reminder batch whose toast is up. Reminders and Agent Approvals add J/K, ↑/↓ and ↩ (`resolveKey`).
        if focus == .utility || focus == .specialList, isZ {
            return isSendPending || canUndoReminder ? .command(.undo) : .pass
        }
        if focus == .utility { return .pass }
        return resolveKey(event, key: key, focus: focus, hasSelection: hasSelection, showsSplitTabs: showsSplitTabs)
    }

    private static let calendarKeys: [String: CalendarKeyCommand] = [
        "c": .newEvent, "t": .today, "j": .next, "k": .previous,
        "d": .mode(.day), "3": .mode(.threeDay), "w": .mode(.week), "m": .mode(.month), "a": .mode(.agenda),
    ]

    /// The week view's keys. Held J and K keep turning the weeks.
    private static func resolveCalendar(_ event: MailKeyEvent, key: String, isSendPending: Bool) -> Outcome {
        guard event.modifiers.isEmpty else { return .pass }
        if event.specialKey == .return { return event.isRepeat ? .pass : .command(.calendar(.openSelected)) }
        guard event.specialKey == nil else { return .pass }
        if key == "z" { return isSendPending && !event.isRepeat ? .command(.undo) : .pass }
        guard let command = calendarKeys[key], !event.isRepeat || key == "j" || key == "k" else { return .pass }
        return .command(.calendar(command))
    }

    private static func isArrow(_ event: MailKeyEvent) -> Bool {
        event.specialKey == .upArrow || event.specialKey == .downArrow
    }

    /// ⌘↑ and ⌘↓: only Command held (arrow keys also carry fn, which the monitor drops).
    private static func isTopBottom(_ event: MailKeyEvent) -> Bool {
        event.modifiers == [.command] && (event.specialKey == .upArrow || event.specialKey == .downArrow)
    }

    private func resolveKey(
        _ event: MailKeyEvent, key: String, focus: MailKeyFocus, hasSelection: Bool, showsSplitTabs: Bool
    ) -> Outcome {
        let shifted = event.modifiers.contains(.shift)
        if focus == .specialList {
            if shifted { return .pass }
            if event.specialKey == .return { return .command(.open) }
            if event.specialKey == .downArrow || (event.specialKey == nil && key == "j") { return .command(.next) }
            if event.specialKey == .upArrow || (event.specialKey == nil && key == "k") { return .command(.previous) }
            return .pass
        }
        // Tab and ⇧Tab step through the split tabs, only on a list that shows them; anywhere
        // else Tab moves the keyboard focus as usual.
        if event.specialKey == .tab {
            guard focus == .list, showsSplitTabs else { return .pass }
            return .command(shifted ? .previousSplit : .nextSplit)
        }
        // ↑/↓ in the list move the focused row as J/K do, ⇧↑/⇧↓ extend the selection as ⇧J/⇧K,
        // whichever view has the keyboard; in the reader they scroll the message.
        if focus == .list, Self.isArrow(event) {
            let down = event.specialKey == .downArrow
            if shifted { return .command(down ? .extendDown : .extendUp) }
            return .command(down ? .next : .previous)
        }
        if let special = event.specialKey {
            guard !shifted, focus.actsOnMail else { return .pass }
            switch special {
            case .return: return .command(focus == .list ? .open : .replyAll)
            // Esc goes back from the reader, or clears the list's selection. With neither it
            // passes, so the floating drawer's Close Folders and the system still get it.
            case .escape: return focus == .reader || hasSelection ? .command(.back) : .pass
            // ⌫ and ⌦ trash, as # does (Mail's key); a held one doesn't keep trashing.
            case .delete: return .command(.trash)
            case .upArrow, .downArrow, .tab: return .pass
            }
        }
        if let command = Self.symbolKeys[key] { return focus.actsOnMail ? .command(command) : .pass }
        let command = shifted ? Self.shiftedKeys[key] : Self.plainKeys[key]
        if let command {
            if !focus.actsOnMail { return command == .undo ? .command(.undo) : .pass }
            return .command(command)
        }
        if focus == .reader, !shifted {
            if key == "n" { return .command(.nextMessage) }
            if key == "p" { return .command(.previousMessage) }
        }
        return .pass
    }
}
#endif
