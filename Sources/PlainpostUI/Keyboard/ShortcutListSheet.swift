#if os(macOS)
import SwiftUI

/// ?: every mailbox key, in the spec's groups (Move, Act, Write, Go to, Other).
struct ShortcutListSheet: View {
    struct Group: Identifiable, Equatable {
        let title: String
        let shortcuts: [ShortcutHint]
        var id: String { title }
    }

    static let groups: [Group] = [
        Group(title: "Move", shortcuts: [
            ShortcutHint(keys: "J ↓", title: "Next conversation"),
            ShortcutHint(keys: "K ↑", title: "Previous conversation"),
            ShortcutHint(keys: "N", title: "Next message"),
            ShortcutHint(keys: "P", title: "Previous message"),
            ShortcutHint(keys: "↩", title: "Open"),
            ShortcutHint(keys: "Esc", title: "Back"),
            ShortcutHint(keys: "⌘↑", title: "Top"),
            ShortcutHint(keys: "⌘↓", title: "Bottom"),
            ShortcutHint(keys: "Tab ⇧Tab", title: "Next/previous split"),
        ]),
        Group(title: "Act", shortcuts: [
            ShortcutHint(keys: "E", title: "Done"),
            ShortcutHint(keys: "⇧E", title: "Not done"),
            ShortcutHint(keys: "⇧M", title: "Mute"),
            ShortcutHint(keys: "⌘U", title: "Unsubscribe"),
            ShortcutHint(keys: "H", title: "Remind Me"),
            ShortcutHint(keys: "B", title: "New event"),
            ShortcutHint(keys: "S", title: "Star"),
            ShortcutHint(keys: "U", title: "Read or unread"),
            ShortcutHint(keys: "⌫ #", title: "Trash"),
            ShortcutHint(keys: "!", title: "Spam"),
            ShortcutHint(keys: "L", title: "Label"),
            ShortcutHint(keys: "V", title: "Move"),
            ShortcutHint(keys: "X", title: "Select"),
            ShortcutHint(keys: "⇧J ⇧K", title: "Extend selection"),
            ShortcutHint(keys: "⌘A", title: "Select all"),
            ShortcutHint(keys: "Z", title: "Undo"),
            ShortcutHint(keys: "I", title: "Summary"),
        ]),
        Group(title: "Write", shortcuts: [
            ShortcutHint(keys: "C", title: "Compose"),
            ShortcutHint(keys: "R", title: "Reply"),
            ShortcutHint(keys: "↩", title: "Reply all, in a conversation"),
            ShortcutHint(keys: "F", title: "Forward"),
            ShortcutHint(keys: "⌘↩", title: "Send, in compose"),
            ShortcutHint(keys: "⇧⌘↩", title: "Send & Done, in compose"),
        ]),
        Group(title: "Go to", shortcuts: [
            ShortcutHint(keys: "G I", title: "Inbox"),
            ShortcutHint(keys: "G S", title: "Starred"),
            ShortcutHint(keys: "G D", title: "Drafts"),
            ShortcutHint(keys: "G T", title: "Sent"),
            ShortcutHint(keys: "G E", title: "Done"),
            ShortcutHint(keys: "G H", title: "Reminders"),
            ShortcutHint(keys: "G M", title: "Muted"),
            ShortcutHint(keys: "G A", title: "All Inboxes"),
            ShortcutHint(keys: "G L", title: "Go to label"),
        ]),
        Group(title: "Other", shortcuts: [
            ShortcutHint(keys: "/", title: "Search"),
            ShortcutHint(keys: "⌘K", title: "Command"),
            ShortcutHint(keys: "⌘R", title: "Refresh mail"),
            ShortcutHint(keys: "?", title: "Shortcut list"),
            ShortcutHint(keys: "⌃0–9", title: "Account"),
        ]),
    ]

    let close: () -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            Text("Keyboard Shortcuts")
                .font(PlainpostTokens.Typography.sheetTitle)
            HStack(alignment: .top, spacing: 28) {
                column(Self.groups.filter { ["Move", "Write"].contains($0.title) })
                column(Self.groups.filter { $0.title == "Act" })
                column(Self.groups.filter { ["Go to", "Other"].contains($0.title) })
            }
            HStack {
                Text("Single keys work while the list or a conversation has focus, never while typing.")
                    .font(.caption)
                    .foregroundStyle(.secondary)
                Spacer()
                Button("Done", action: close)
                    .keyboardShortcut(.defaultAction)
            }
        }
        .padding(24)
        .frame(width: 720)
        .onExitCommand(perform: close)
        .accessibilityIdentifier("shortcuts.sheet")
    }

    private func column(_ groups: [Group]) -> some View {
        VStack(alignment: .leading, spacing: 18) {
            ForEach(groups) { group in
                VStack(alignment: .leading, spacing: 6) {
                    Text(group.title)
                        .font(.headline)
                    ForEach(group.shortcuts, id: \.keys) { shortcut in
                        HStack(spacing: 10) {
                            Text(shortcut.keys)
                                .font(.system(.body, design: .rounded).weight(.semibold))
                                .frame(minWidth: 52, alignment: .leading)
                            Text(shortcut.title)
                                .foregroundStyle(.secondary)
                        }
                        .accessibilityElement(children: .combine)
                    }
                }
            }
        }
        .frame(maxWidth: .infinity, alignment: .topLeading)
    }
}
#endif
