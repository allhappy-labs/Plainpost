import SwiftUI

/// How a conversation view gets each message's menu: its entries, and what to do when one is
/// chosen. `PlainpostRootView` and `MobileConversationScreen` build it from their `MailSession`.
@MainActor
struct MessageMenuProvider {
    let entries: @MainActor (ThreadMessageModel) -> [MessageMenuEntry]
    let perform: @MainActor (MessageMenuAction, ThreadMessageModel) -> Void
}

/// A message header's "…": that message's actions, from `MessageMenuModel`. The iPhone and
/// the Mac show this same view, so both list the same entries. Equatable on its visible entries
/// so unrelated parent redraws don't rebuild an open menu.
struct MessageActionsMenu: View, Equatable {
    let messageID: String
    let entries: [MessageMenuEntry]
    let perform: @MainActor (MessageMenuAction) -> Void

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.messageID == rhs.messageID && lhs.entries == rhs.entries
    }

    var body: some View {
        Menu {
            MessageMenuItems(entries: entries, perform: perform)
        } label: {
            #if os(iOS)
            Label("Message actions", systemImage: "ellipsis.circle")
                .labelStyle(.iconOnly)
            #else
            // The reader's quiet "…", the same glyph and grey as the conversation's More.
            PlainpostIconGlyph(systemImage: "ellipsis")
            #endif
        }
        #if os(iOS)
        .frame(minWidth: 44, minHeight: 44)
        .contentShape(Rectangle())
        #else
        .menuStyle(.button)
        .buttonStyle(.borderless)
        .menuIndicator(.hidden)
        .fixedSize()
        .plainpostIconControl(.tile)
        .help("Message actions")
        #endif
        .accessibilityLabel("Message actions")
        .accessibilityIdentifier("conversation.message.menu.\(messageID)")
    }
}

/// The entries, a divider between sections, and a submenu for an entry with children.
struct MessageMenuItems: View {
    let entries: [MessageMenuEntry]
    let perform: @MainActor (MessageMenuAction) -> Void

    var body: some View {
        ForEach(Array(entries.enumerated()), id: \.element.id) { index, entry in
            if index > 0, entries[index - 1].group != entry.group {
                Divider()
            }
            if entry.children.isEmpty {
                item(entry)
            } else {
                Menu {
                    ForEach(entry.children) { item($0) }
                } label: {
                    label(entry)
                }
                .disabled(!entry.isEnabled)
                .accessibilityIdentifier("message-menu.\(entry.id)")
            }
        }
    }

    private func item(_ entry: MessageMenuEntry) -> some View {
        Button {
            if let action = entry.action { perform(action) }
        } label: {
            label(entry)
        }
        .disabled(!entry.isEnabled)
        .accessibilityIdentifier("message-menu.\(entry.id)")
    }

    private func label(_ entry: MessageMenuEntry) -> some View {
        MessageMenuEntryLabel(entry: entry)
    }
}

/// A menu entry's label: its title, with the reason as its subtitle while it's disabled. A
/// native menu item reads its second `Text` as the subtitle and its `Image` as the icon; a
/// `Label` wrapping the two drops the subtitle. The message menu and the list rows' Snooze…
/// on iPhone and Mac all use it.
struct MessageMenuEntryLabel: View {
    let entry: MessageMenuEntry
    /// The iPhone list's swipe and leading actions show no icon.
    var showsIcon = true

    var body: some View {
        if let reason = entry.disabledReason {
            Text(entry.title)
            Text(reason)
            if showsIcon { Image(systemName: entry.systemImage) }
        } else if showsIcon {
            Label(entry.title, systemImage: entry.systemImage)
        } else {
            Text(entry.title)
        }
    }
}
